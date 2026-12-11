package ios

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// pushFakes swaps both execs and counts how often each ran.
type pushFakes struct {
	probeErr, pushErr  error
	pushOut            string
	probes, pushes     int
	gotUDID, gotBundle string
	gotPayload         []byte
}

func fakePush(t *testing.T, f *pushFakes) {
	t.Helper()
	oldPush, oldProbe := simctlPush, simctlAppContainer
	t.Cleanup(func() { simctlPush, simctlAppContainer = oldPush, oldProbe })
	simctlAppContainer = func(ctx context.Context, udid, bundle string) error {
		f.probes++
		return f.probeErr
	}
	simctlPush = func(ctx context.Context, udid, bundle string, payload []byte) ([]byte, error) {
		f.pushes++
		f.gotUDID, f.gotBundle, f.gotPayload = udid, bundle, payload
		return []byte(f.pushOut), f.pushErr
	}
}

func pushSim(booted bool) *Simulator {
	s := NewSimulator(SimInfo{UDID: "PUSH-TEST-UDID", Name: "push sim"}, "")
	s.booted.Store(booted)
	return s
}

func exitErr(t *testing.T, code string) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+code).Run()
	if err == nil {
		t.Fatalf("exit %s ran clean", code)
	}
	return err
}

func TestPushPassesTheBundleAndPayloadThrough(t *testing.T) {
	f := &pushFakes{}
	fakePush(t, f)
	payload := []byte(`{"aps":{"alert":"a & b"}}`)
	if err := pushSim(true).Push(context.Background(), "com.example.app", payload); err != nil {
		t.Fatal(err)
	}
	if f.gotUDID != "PUSH-TEST-UDID" || f.gotBundle != "com.example.app" || string(f.gotPayload) != string(payload) {
		t.Errorf("simctl got %q %q %q; want the udid, the bundle on its own and the payload unchanged", f.gotUDID, f.gotBundle, f.gotPayload)
	}
	if f.probes != 1 || f.pushes != 1 {
		t.Errorf("probes %d pushes %d; want one each", f.probes, f.pushes)
	}
}

func TestPushNeedsABootedSimulator(t *testing.T) {
	f := &pushFakes{}
	fakePush(t, f)
	err := pushSim(false).Push(context.Background(), "com.example.app", []byte(`{"aps":{}}`))
	if err == nil || !strings.Contains(err.Error(), "is not booted") {
		t.Fatalf("err = %v; want a not-booted error", err)
	}
	if f.probes != 0 || f.pushes != 0 {
		t.Errorf("probes %d pushes %d; want neither run", f.probes, f.pushes)
	}
}

func TestPushOfAnAppTheSimulatorLacksIsNotInstalled(t *testing.T) {
	f := &pushFakes{}
	f.probeErr = exitErr(t, "2")
	fakePush(t, f)
	err := pushSim(true).Push(context.Background(), "dev.loupe.absent", []byte(`{"aps":{}}`))
	if !errors.Is(err, target.ErrAppNotInstalled) {
		t.Fatalf("err = %v; want ErrAppNotInstalled", err)
	}
	if f.pushes != 0 {
		t.Errorf("push ran %d times; want none", f.pushes)
	}
}

// Only exit 2 says the app is missing; any other probe result goes on to the
// push, which then answers for itself.
func TestPushGoesAheadWhenTheProbeFailsAnotherWay(t *testing.T) {
	f := &pushFakes{}
	f.probeErr = exitErr(t, "1")
	fakePush(t, f)
	if err := pushSim(true).Push(context.Background(), "com.example.app", []byte(`{"aps":{}}`)); err != nil {
		t.Fatal(err)
	}
	if f.pushes != 1 {
		t.Errorf("push ran %d times; want 1", f.pushes)
	}
}

func TestPushFailureCarriesSimctlsReason(t *testing.T) {
	f := &pushFakes{pushOut: "An error was encountered processing the command (domain=NSPOSIXErrorDomain, code=2):\nThe payload is bad\n"}
	f.pushErr = exitErr(t, "1")
	fakePush(t, f)
	err := pushSim(true).Push(context.Background(), "com.example.app", []byte(`{"aps":{}}`))
	if err == nil || err.Error() != "simctl push: The payload is bad" {
		t.Errorf("err = %v; want simctl's reason line", err)
	}

	f.pushOut = ""
	err = pushSim(true).Push(context.Background(), "com.example.app", []byte(`{"aps":{}}`))
	if err == nil || !strings.HasPrefix(err.Error(), "simctl push: exit status 1") {
		t.Errorf("err = %v; want the exec error when simctl printed nothing", err)
	}
}

func TestPushWrapsAContextError(t *testing.T) {
	f := &pushFakes{}
	f.pushErr = errors.New("signal: killed")
	fakePush(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := pushSim(true).Push(ctx, "com.example.app", []byte(`{"aps":{}}`))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v; want the context error wrapped", err)
	}
}

// A probe that eats the deadline must not read as a simctl push timeout:
// the push never ran.
func TestPushNamesTheAppLookupWhenItEatsTheDeadline(t *testing.T) {
	f := &pushFakes{}
	fakePush(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	simctlAppContainer = func(ctx context.Context, udid, bundle string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	err := pushSim(true).Push(ctx, "com.example.app", []byte(`{"aps":{}}`))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "app lookup: ") {
		t.Errorf("err = %v; want app lookup wrapping DeadlineExceeded", err)
	}
	if f.pushes != 0 {
		t.Errorf("push ran %d times; want none", f.pushes)
	}
}

func TestPushRefusesABadBundleID(t *testing.T) {
	for _, bundle := range []string{"", "a b", "x;rm -rf /", "$(id)", "-flag", strings.Repeat("a", 256)} {
		f := &pushFakes{}
		fakePush(t, f)
		if err := pushSim(true).Push(context.Background(), bundle, []byte(`{"aps":{}}`)); err == nil {
			t.Errorf("bundle %q: no error", bundle)
		}
		if f.probes != 0 || f.pushes != 0 {
			t.Errorf("bundle %q: probes %d pushes %d; want neither run", bundle, f.probes, f.pushes)
		}
	}
}
