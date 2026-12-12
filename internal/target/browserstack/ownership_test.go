package browserstack

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

// stateRow is one persisted manager row, as the manager writes it.
func stateRow(key string, res cloud.TunnelReservation, state any, pending *cloud.TunnelReservation) map[string]any {
	row := map[string]any{
		"key":       key,
		"res":       res,
		"state":     state,
		"startedAt": time.Now().Add(-time.Minute),
		"reqModel":  s23Name,
		"reqOS":     s23OS,
	}
	if pending != nil {
		row["pending"] = pending
	}
	return row
}

// crashScenario reserves a session, reconnects it into a replacement session
// (the device now runs sess-2), and returns what a crashed loupe left behind:
// the fake with its remote session still up, and the two reservations.
func crashScenario(t *testing.T) (cli *fakeCLI, state string, old, repl cloud.TunnelReservation) {
	t.Helper()
	cli = newFakeCLI(t)
	state = filepath.Join(t.TempDir(), "bs-state.json")
	first := newRigAt(t, cli, state)
	old, _, err := first.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	cli.expireOnReconnect = true
	_, r, err := first.drv.Reconnect(context.Background(), old)
	if err != nil || r == nil {
		t.Fatalf("Reconnect = %+v, %v", r, err)
	}
	if _, err := os.Stat(state + ".owners"); !os.IsNotExist(err) {
		t.Fatalf("the driver wrote a file beside the manager's state: %v", err)
	}
	resetAfterCrash(cli)
	return cli, state, old, *r
}

// Every persistence boundary of a reconnect leaves a state the manager reaps
// on the next start. Whatever rows survive, the device ends stopped, each row
// gets its own stop (none is skipped on a guess about which session owns the
// device), and no plain `stop` comes before them. The rows are released in
// both orders, by a fresh driver and by the manager.
func TestCrashAtEachReconnectBoundaryEndsTheDevice(t *testing.T) {
	type rows func(old, repl cloud.TunnelReservation) []map[string]any
	for _, tc := range []struct {
		name  string
		rows  rows
		stops int
		// owners, when set, is written as a leftover ownership file of the
		// earlier design. It must not be read.
		owners string
	}{
		{"replacement only recorded as pending", func(o, r cloud.TunnelReservation) []map[string]any {
			return []map[string]any{stateRow("row-1", o, cloud.StateActive, &r)}
		}, 2, ""},
		{"replacement adopted, old row still stopping", func(o, r cloud.TunnelReservation) []map[string]any {
			return []map[string]any{stateRow("row-1", r, cloud.StateActive, nil), stateRow("row-2", o, cloud.StateStopping, nil)}
		}, 2, ""},
		{"replacement adopted, old row gone", func(o, r cloud.TunnelReservation) []map[string]any {
			return []map[string]any{stateRow("row-1", r, cloud.StateActive, nil)}
		}, 1, ""},
		{"replacement never recorded", func(o, r cloud.TunnelReservation) []map[string]any {
			return []map[string]any{stateRow("row-1", o, cloud.StateActive, nil)}
		}, 1, ""},
		{"stale ownership file naming another session", func(o, r cloud.TunnelReservation) []map[string]any {
			return []map[string]any{stateRow("row-1", o, cloud.StateActive, nil)}
		}, 1, `{"` + s23ID + `":{"SessionID":"sess-9","At":"2026-12-01T00:00:00Z"}}`},
		{"garbage ownership file", func(o, r cloud.TunnelReservation) []map[string]any {
			return []map[string]any{stateRow("row-1", r, cloud.StateActive, nil)}
		}, 1, `{not json`},
	} {
		t.Run(tc.name+"/manager", func(t *testing.T) {
			cli, state, old, repl := crashScenario(t)
			writeRows(t, state, tc.rows(old, repl)...)
			if tc.owners != "" {
				if err := os.WriteFile(state+".owners", []byte(tc.owners), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mgr := newManager(t, cli, state)
			waitFor(t, "orphans released", drained(mgr))
			mgr.StopAll(context.Background())
			assertDeviceEnded(t, cli, tc.stops)
		})
		// Direct releases in each order, by a driver that remembers nothing.
		for _, order := range []string{"old first", "replacement first"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				cli, state, old, repl := crashScenario(t)
				var reaped []cloud.TunnelReservation
				for _, row := range tc.rows(old, repl) {
					reaped = append(reaped, row["res"].(cloud.TunnelReservation))
					if p, ok := row["pending"].(*cloud.TunnelReservation); ok {
						reaped = append(reaped, *p)
					}
				}
				slices.SortFunc(reaped, func(a, b cloud.TunnelReservation) int {
					if (a.SessionID == old.SessionID) == (order == "old first") {
						return -1
					}
					return 1
				})
				r := newRigAt(t, cli, state)
				for _, res := range reaped {
					if err := r.drv.Release(context.Background(), res); err != nil {
						t.Fatalf("Release(%s): %v", res.SessionID, err)
					}
				}
				assertDeviceEnded(t, cli, tc.stops)
			})
		}
	}
}

// writeRows writes the manager's state file with the given rows.
func writeRows(t *testing.T, path string, rows ...map[string]any) {
	t.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A second start for a device a live reservation owns is refused before
// connect runs: it would reattach to the first session.
func TestReserveRefusesDeviceAnotherReservationOwns(t *testing.T) {
	r := newRig(t)
	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	connects := len(r.cli.callsFor("connect"))

	req := s23Request()
	req.DeviceID = s23ID
	res, rec, err := r.reserve(req)
	if !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("Reserve = %+v, %v; want ErrConflict", res, err)
	}
	if res.SessionID != "" {
		t.Fatalf("returned %+v; the manager would release the first reservation's device", res)
	}
	if n := len(r.cli.callsFor("connect")); n != connects {
		t.Fatalf("connect ran again (%d calls, was %d)", n, connects)
	}
	if got := rec(); len(got) != 0 {
		t.Fatalf("recorded %+v for a refused start", got)
	}
	assertFirstSessionIntact(t, r, a)
}

// A model-only start that the CLI answers with the live session of the same
// device is refused after connect ran: nothing is recorded, nothing is
// returned for the manager to release, and the first session keeps its tunnel.
func TestReserveRefusesReattachToLiveSession(t *testing.T) {
	r := newRig(t)
	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	res, rec, err := r.reserve(s23Request())
	if !errors.Is(err, errDuplicateOwner) || !errors.Is(err, cloud.ErrConflict) {
		t.Fatalf("Reserve = %+v, %v; want errDuplicateOwner wrapping ErrConflict", res, err)
	}
	if res.SessionID != "" {
		t.Fatalf("returned %+v; the manager would release the first reservation's device", res)
	}
	if got := rec(); len(got) != 0 {
		t.Fatalf("recorded %+v for a refused start", got)
	}
	assertFirstSessionIntact(t, r, a)
}

func assertFirstSessionIntact(t *testing.T, r *rig, a cloud.TunnelReservation) {
	t.Helper()
	if n := len(r.cli.stopCalls()); n != 0 {
		t.Fatalf("a refused start stopped %v", sigs(r.cli.stopCalls()))
	}
	r.drv.mu.Lock()
	at := r.drv.tunnels[a.SessionID]
	r.drv.mu.Unlock()
	if at == nil {
		t.Fatal("the first reservation lost its tunnel")
	}
	h, err := r.drv.Connect(context.Background(), a)
	if err != nil || h.Serial == "" {
		t.Fatalf("Connect(first) = %+v, %v", h, err)
	}
	if err := r.drv.Release(context.Background(), a); err != nil {
		t.Fatalf("Release(first): %v", err)
	}
	if got, want := r.cli.stoppedDevices(), []string{s23ID + "/" + a.SessionID}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
	if n := deviceStops(r.cli); n != 1 {
		t.Fatalf("device stops = %d, want 1", n)
	}
}

// A banner with no hardware ID leaves the model as the only identity. Two
// sessions of one model must not share an owner key: each is released by its
// own session ID and neither is skipped as superseded by the other.
func TestTwoSameModelSessionsWithoutHardwareIDAreReleasedSeparately(t *testing.T) {
	r := newRig(t)
	r.cli.omitDeviceID = true
	r.cli.mu.Lock()
	r.cli.devices = append(r.cli.devices, fakeDevice{"R5CT99999", s23Name, s23OS})
	r.cli.mu.Unlock()

	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve A: %v", err)
	}
	b, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve B: %v", err)
	}
	if a.Metadata[metaKeyDeviceID] != "" || b.Metadata[metaKeyDeviceID] != "" {
		t.Fatalf("the banner named no device but the reservations do: %+v %+v", a.Metadata, b.Metadata)
	}
	if a.SessionID == b.SessionID {
		t.Fatalf("both reservations are session %s", a.SessionID)
	}
	if err := r.drv.Release(context.Background(), a); err != nil {
		t.Fatalf("Release A: %v", err)
	}
	if err := r.drv.Release(context.Background(), b); err != nil {
		t.Fatalf("Release B: %v", err)
	}
	if got := r.cli.sessionsSnapshot(); len(got) != 0 {
		t.Fatalf("sessions left: %v", got)
	}
	if n := deviceStops(r.cli); n != 2 {
		t.Fatalf("device stops = %d (%v), want one per session", n, sigs(r.cli.stopCalls()))
	}
}

// A synthetic session (the CLI printed no session ID) with no device ID can
// only be stopped by name, which ends whichever same-named device it picks.
// While another live session was requested under that name the release waits.
func TestNameOnlyReleaseWaitsWhileAnotherSessionSharesTheName(t *testing.T) {
	r := newRig(t)
	mk := func(id string) cloud.TunnelReservation {
		return cloud.TunnelReservation{
			SessionID: syntheticPrefix + id, Model: s23Name, OSVersion: s23OS,
			Metadata: map[string]string{metaKeySyntheticSessionID: "true"},
		}
	}
	a, b := mk("a"), mk("b")
	rec := liveRec{name: deviceNameFor(s23Name, s23OS)}
	for _, res := range []cloud.TunnelReservation{a, b} {
		if _, err := r.drv.own.claim(res.SessionID, rec, ""); err != nil {
			t.Fatal(err)
		}
	}
	r.cli.mu.Lock()
	r.cli.sessions[s23ID] = "sess-1"
	r.cli.mu.Unlock()

	if err := r.drv.Release(context.Background(), a); err == nil {
		t.Fatal("Release(a) stopped by a name another live session shares")
	}
	if n := len(r.cli.stopCalls()); n != 0 {
		t.Fatalf("stop issued: %v", sigs(r.cli.stopCalls()))
	}
	if err := r.drv.Release(context.Background(), b); err == nil {
		t.Fatal("Release(b) stopped by a name another live session shares")
	}
	// Once a is no longer live the name is unambiguous for b.
	r.drv.own.done(a.SessionID)
	if err := r.drv.Release(context.Background(), b); err != nil {
		t.Fatalf("Release(b): %v", err)
	}
	if n := deviceStops(r.cli); n != 1 {
		t.Fatalf("device stops = %v", sigs(r.cli.stopCalls()))
	}
}

// A release whose remote stop failed has not ended its session. It must keep
// its place on the orchestrator: dropping the last holder would issue a plain
// `stop`, ending every session and the orchestrator the retry needs.
func TestFailedRemoteReleaseDoesNotPlainStop(t *testing.T) {
	r := newRig(t)
	r.cli.mu.Lock()
	r.cli.devices = append(r.cli.devices, fakeDevice{"R5CT99999", s23Name, s23OS})
	r.cli.mu.Unlock()
	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve A: %v", err)
	}
	b, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve B: %v", err)
	}

	r.cli.mu.Lock()
	r.cli.stopText = "Error: backend unavailable"
	r.cli.mu.Unlock()
	if err := r.drv.Release(context.Background(), a); err == nil {
		t.Fatal("Release(a) succeeded though the stop failed")
	}
	r.cli.mu.Lock()
	r.cli.stopText = ""
	r.cli.mu.Unlock()
	// b is the only session left that is not stuck; ending it must not be
	// the last holder going away, so no plain stop.
	if err := r.drv.Release(context.Background(), b); err != nil {
		t.Fatalf("Release(b): %v", err)
	}
	if n := plainStops(r.cli); n != 0 {
		t.Fatalf("plain stop issued while a's release was still owed: %v", sigs(r.cli.stopCalls()))
	}
	if !r.cli.isOrchOn() {
		t.Fatal("the orchestrator went away before a's retry")
	}
	if err := r.drv.Release(context.Background(), a); err != nil {
		t.Fatalf("retry Release(a): %v", err)
	}
	if got := r.cli.sessionsSnapshot(); len(got) != 0 {
		t.Fatalf("sessions left: %v", got)
	}
	if n := plainStops(r.cli); n != 1 {
		t.Fatalf("plain stops = %d, want exactly the one after the last release", n)
	}
}

// The single-session case of the same rule.
func TestFailedRemoteReleaseKeepsOrchestratorForTheRetry(t *testing.T) {
	r := newRig(t)
	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	r.cli.mu.Lock()
	r.cli.stopText = "Error: backend unavailable"
	r.cli.mu.Unlock()
	if err := r.drv.Release(context.Background(), a); err == nil {
		t.Fatal("Release succeeded though the stop failed")
	}
	if n := plainStops(r.cli); n != 0 || !r.cli.isOrchOn() {
		t.Fatalf("after a failed release: plain stops = %d, orchestrator up = %v", n, r.cli.isOrchOn())
	}
	r.cli.mu.Lock()
	r.cli.stopText = ""
	r.cli.mu.Unlock()
	if err := r.drv.Release(context.Background(), a); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got, want := r.cli.stoppedDevices(), []string{s23ID + "/sess-1"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
	if n := plainStops(r.cli); n != 1 {
		t.Fatalf("plain stops = %d, want 1 after the retry", n)
	}
}

// A release that fails before it reaches the orchestrator holds nothing, so
// it must not drop a holder it never had.
func TestReleaseWithoutCredentialsIssuesNoStop(t *testing.T) {
	cli := newFakeCLI(t)
	cfg := driverConfig(cli, filepath.Join(t.TempDir(), "bs-state.json"))
	cfg.Getenv = emptyEnv
	d := fastDriver(NewDriver(cfg))
	res := cloud.TunnelReservation{SessionID: "sess-1", Metadata: map[string]string{metaKeyDeviceID: s23ID}}
	if err := d.Release(context.Background(), res); !errors.Is(err, cloud.ErrNotSignedIn) {
		t.Fatalf("Release = %v, want ErrNotSignedIn", err)
	}
	if n := len(cli.stopCalls()); n != 0 {
		t.Fatalf("stop issued: %v", sigs(cli.stopCalls()))
	}
}

// A record that fails leaves the session out of the registry, so a retry of
// the start is not refused as a duplicate of a session that was never saved.
func TestFailedRecordUndoesTheClaim(t *testing.T) {
	r := newRig(t)
	ctx := cloud.WithReservationRecorder(context.Background(), func(cloud.TunnelReservation) error {
		return errors.New("disk full")
	})
	res, err := r.drv.Reserve(ctx, s23Request())
	if err == nil {
		t.Fatalf("Reserve = %+v, want the record error", res)
	}
	if res.SessionID == "" {
		t.Fatal("no partial reservation: the manager could not release the session that connect started")
	}
	if r.drv.own.deviceLive(s23ID) {
		t.Fatal("a session whose record failed is still marked live")
	}
	if err := r.drv.Release(context.Background(), res); err != nil {
		t.Fatalf("Release(partial): %v", err)
	}
	if got, want := r.cli.stoppedDevices(), []string{s23ID + "/sess-1"}; !slices.Equal(got, want) {
		t.Fatalf("stopped = %v, want %v", got, want)
	}
}

// A reconnect answered with a session another live reservation owns returns
// no replacement, and old keeps its place.
func TestReconnectRefusesSessionAnotherReservationOwns(t *testing.T) {
	r := newRig(t)
	r.cli.mu.Lock()
	r.cli.devices = append(r.cli.devices, fakeDevice{"R5CT99999", s23Name, s23OS})
	r.cli.mu.Unlock()
	a, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve A: %v", err)
	}
	b, _, err := r.reserve(s23Request())
	if err != nil {
		t.Fatalf("Reserve B: %v", err)
	}
	// b reconnects by name; the fake answers with a's device and session.
	b.Metadata = map[string]string{}
	_, repl, err := r.drv.Reconnect(context.Background(), b)
	if !errors.Is(err, errDuplicateOwner) || repl != nil {
		t.Fatalf("Reconnect = %+v, %v; want errDuplicateOwner and no replacement", repl, err)
	}
	if n := len(r.cli.stopCalls()); n != 0 {
		t.Fatalf("stopped %v", sigs(r.cli.stopCalls()))
	}
	_ = a
}
