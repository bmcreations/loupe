package ios

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// One test app per simulator. Only the selected launch gets the private socket.
// The camera's simulator-wide launch environment never includes this value.
type testConnection struct {
	sync.Mutex
	bundle, dir string
	pid         int
}

func (s *Simulator) testApps(ctx context.Context) []string {
	if !s.booted.Load() {
		return nil
	}
	apps, err := simListApps(ctx, s.UDID())
	if err != nil {
		return nil
	}
	var ids []string
	for _, a := range apps {
		ids = append(ids, a.BundleID)
	}
	slices.Sort(ids)
	return ids
}
func (c *testConnection) clear() {
	if c.dir != "" {
		_ = os.RemoveAll(c.dir)
	}
	c.bundle, c.dir, c.pid = "", "", 0
}

func (s *Simulator) launchTest(ctx context.Context, bundle string, end bool) error {
	c := &s.hardware
	c.Lock()
	defer c.Unlock()
	if !slices.Contains(s.testApps(ctx), bundle) {
		return target.ErrInputUnavailable
	}
	if end {
		if c.bundle != bundle {
			return target.ErrInputUnavailable
		}
		_, _, err := s.LaunchWithOptions(ctx, bundle, "", target.LaunchOptions{Relaunch: true})
		if err == nil {
			c.clear()
		}
		return err
	}
	lib, err := loupecamDylib(ctx)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("/tmp", "loupe-test-")
	if err != nil {
		return err
	}
	ext := target.LaunchExtension{Name: "hardware", Env: map[string]string{
		target.InsertLibrariesKey: lib,
		"LOUPE_TEST_SOCKET":       filepath.Join(dir, "input"),
		"LOUPE_TEST_BUNDLE":       bundle,
	}}
	result, err := s.LaunchWith(ctx, bundle, "", []target.LaunchExtension{ext})
	if err != nil {
		os.RemoveAll(dir)
		return err
	}
	c.clear()
	c.bundle, c.pid, c.dir = bundle, result.PID, dir
	for {
		if _, err := c.exchange(ctx, target.Sample{Action: "ready"}); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			c.clear()
			return ctx.Err()
		case <-time.After(80 * time.Millisecond):
		}
	}
}

func (s *Simulator) testApp(ctx context.Context) string {
	c := &s.hardware
	c.Lock()
	defer c.Unlock()
	if c.bundle == "" {
		return ""
	}
	if !alive(c.pid) {
		c.clear()
		return ""
	}
	if _, err := c.exchange(ctx, target.Sample{Action: "ready"}); err != nil {
		return ""
	}
	return c.bundle
}

func (s *Simulator) testSample(ctx context.Context, sample target.Sample) (target.SampleReply, error) {
	c := &s.hardware
	c.Lock()
	defer c.Unlock()
	if c.bundle == "" || sample.App != c.bundle || !alive(c.pid) {
		return target.SampleReply{}, target.ErrInputUnavailable
	}
	return c.exchange(ctx, sample)
}

func (c *testConnection) exchange(ctx context.Context, sample target.Sample) (target.SampleReply, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(c.dir, "input"))
	if err != nil {
		return target.SampleReply{}, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	if err = json.NewEncoder(conn).Encode(sample); err != nil {
		return target.SampleReply{}, err
	}
	var response struct {
		target.SampleReply
		PID int  `json:"pid"`
		OK  bool `json:"ok"`
	}
	if err = json.NewDecoder(io.LimitReader(conn, 16<<10)).Decode(&response); err != nil {
		return target.SampleReply{}, err
	}
	if !response.OK || response.PID != c.pid || len(response.PCM) > 8192 {
		return target.SampleReply{}, target.ErrInputUnavailable
	}
	return response.SampleReply, nil
}

// Physical devices only exchange mock test events with a cooperating debug
// fixture. The simulator's hardware events never reach a phone. Both files
// live in the selected development app's own data container.
const (
	phoneTestStatus = "Library/Caches/loupe-test-status.json"
	phoneTestReply  = "Library/Caches/loupe-test-reply.json"
)

type phoneTestSession struct {
	sync.Mutex
	app, run, consumed, owner string
	pid                       int
}

type phoneTestState = target.TestState

func (d *Device) activePhoneTest(ctx context.Context) (string, string) {
	c := &d.phoneTest
	c.Lock()
	defer c.Unlock()
	if c.app != "" {
		if live, err := d.runningPids(ctx); err == nil && live[c.pid] {
			return c.app, c.owner
		}
	}
	return "", ""
}

func (d *Device) launchPhoneTest(ctx context.Context, v target.Sample) error {
	if v.TestOwner == "" || !v.Valid() || !ValidBundleID(v.App) {
		return target.ErrInputUnavailable
	}
	c := &d.phoneTest
	c.Lock()
	defer c.Unlock()
	if v.Action == "endTest" && (c.app != v.App || c.owner != v.TestOwner) {
		return target.ErrInputUnavailable
	}
	apps, err := d.listedApps(ctx, "--require-container-access")
	if err != nil || !slices.Contains(cameraApps(apps), v.App) {
		return target.ErrInputUnavailable
	}
	opt := target.LaunchOptions{Relaunch: true}
	var token [16]byte
	rand.Read(token[:])
	run := hex.EncodeToString(token[:])
	if v.Action == "launchTest" {
		opt.Env = map[string]string{"LOUPE_DEBUG_TEST_RUN": run}
	}
	c.app, c.run, c.pid, c.consumed, c.owner = "", "", 0, "", ""
	res, _, err := d.LaunchWithOptions(ctx, v.App, "", opt)
	if err != nil || v.Action == "endTest" {
		return err
	}
	if res == nil || res.PID <= 0 {
		return target.ErrInputUnavailable
	}
	// An old marker from a prior launch never opts a new process into tests.
	ready, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	for {
		state, err := d.readTestState(ready, v.App, run, res.PID)
		if err == nil && state.Received == "" {
			c.app, c.run, c.pid, c.owner = v.App, run, res.PID, v.TestOwner
			return nil
		}
		select {
		case <-ready.Done():
			return target.ErrInputUnavailable
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (d *Device) readTestState(ctx context.Context, app, run string, pid int) (phoneTestState, error) {
	var state phoneTestState
	b, err := d.readFromApp(ctx, app, phoneTestStatus)
	if err != nil || len(b) > 1024 || json.Unmarshal(b, &state) != nil ||
		state.Run != run || state.PID != pid || (app == target.CheckoutApp && state.Order != target.CheckoutOrder) || (state.Request != "" && len(state.Request) != 36) {
		return phoneTestState{}, target.ErrInputUnavailable
	}
	return state, nil
}

func (d *Device) phoneTestSample(ctx context.Context, v target.Sample) (target.SampleReply, error) {
	if v.Automatic {
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		return d.checkout.Exchange(ctx, v, nil, func() ([]byte, error) {
			b, err := d.readFromApp(ctx, target.CheckoutApp, phoneTestStatus)
			if err != nil {
				return nil, err
			}
			var state target.TestState
			if len(b) > 1024 || json.Unmarshal(b, &state) != nil {
				return nil, target.ErrInputUnavailable
			}
			if state.Request != "" {
				live, err := d.runningPids(ctx)
				if err != nil || !live[state.PID] {
					return nil, target.ErrInputUnavailable
				}
			}
			return b, nil
		}, func(b []byte) error {
			dir, err := os.MkdirTemp("", "loupe-requestcheck-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			file := filepath.Join(dir, "reply.json")
			if err := os.WriteFile(file, b, 0600); err != nil {
				return err
			}
			return d.copyToApp(ctx, target.CheckoutApp, file, phoneTestReply)
		})
	}
	var empty target.SampleReply
	c := &d.phoneTest
	c.Lock()
	defer c.Unlock()
	if v.TestOwner == "" || c.owner != v.TestOwner || !v.Valid() || c.app == "" || c.app != v.App {
		return empty, target.ErrInputUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	state, err := d.readTestState(ctx, c.app, c.run, c.pid)
	if err != nil {
		return empty, err
	}
	if state.Request == "" || state.Request == c.consumed {
		if v.Action == "biometricStatus" {
			return empty, nil
		}
		return empty, target.ErrInputUnavailable
	}
	live, err := d.runningPids(ctx)
	if err != nil || !live[c.pid] {
		return empty, target.ErrInputUnavailable
	}
	if v.Action == "biometricStatus" {
		return target.SampleReply{RequestID: state.Request}, nil
	}
	if v.Action != "confirmBiometric" || v.RequestID != state.Request {
		return empty, target.ErrInputUnavailable
	}
	// A failed copy can have delivered the event. Never replay it, and only
	// report success after the test fixture has acknowledged this exact ID.
	dir, err := os.MkdirTemp("", "loupe-debug-test-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "reply.json")
	result := "simulatedMatch"
	if c.app == target.CheckoutApp {
		result = v.Decision
	}
	payload, err := json.Marshal(map[string]string{"run": c.run, "requestID": v.RequestID, "result": result})
	if err != nil {
		return empty, err
	}
	if err = os.WriteFile(file, payload, 0600); err != nil {
		return empty, err
	}
	c.consumed = v.RequestID
	// The checkout fixture can consume and delete the file before the USB
	// transfer finishes. Even on a copy error, check its receipt once sent.
	if err = d.copyToApp(ctx, c.app, file, phoneTestReply); err != nil && c.app != target.CheckoutApp {
		return empty, err
	}
	for {
		select {
		case <-ctx.Done():
			return empty, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
		ack, err := d.readTestState(ctx, c.app, c.run, c.pid)
		if err != nil {
			// The reply is already consumed. Only retry reading the receipt
			// for this exact launch, bounded by the request deadline.
			if c.app == target.CheckoutApp {
				continue
			}
			return empty, err
		}
		if ack.Received == v.RequestID && ack.Request != v.RequestID {
			return empty, nil
		}
		if ack.Request != v.RequestID {
			return empty, errors.New("test request ended")
		}
	}
}

func (s *Simulator) checkoutSample(ctx context.Context, v target.Sample) (target.SampleReply, error) {
	dir, err := s.appDataContainer(ctx, target.CheckoutApp)
	if err != nil {
		if v.Automatic && v.Action == "biometricStatus" {
			return target.SampleReply{}, nil
		}
		return target.SampleReply{}, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return target.SampleReply{}, err
	}
	defer root.Close()
	return s.checkout.Exchange(ctx, v, func(run string) error {
		_, _, err := s.LaunchWithOptions(ctx, target.CheckoutApp, "", target.LaunchOptions{Relaunch: true, Env: map[string]string{"LOUPE_DEBUG_TEST_RUN": run}})
		return err
	}, func() ([]byte, error) {
		f, err := root.Open(phoneTestStatus)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, 1025))
	}, func(b []byte) error {
		return root.WriteFile(phoneTestReply, b, 0600)
	})
}
