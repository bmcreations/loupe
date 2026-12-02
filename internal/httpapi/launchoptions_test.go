package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
)

// optionLaunchTarget is a launchTarget that also takes launch options. It
// refuses env, like a target that cannot set one.
type optionLaunchTarget struct {
	launchTarget
	gotOpts    []target.LaunchOptions
	relaunched bool
}

func (f *optionLaunchTarget) CheckLaunchOptions(o target.LaunchOptions) error {
	if len(o.Env) > 0 {
		return fmt.Errorf("%w: no env here", target.ErrBadLaunchOptions)
	}
	return o.Check()
}

func (f *optionLaunchTarget) LaunchWithOptions(ctx context.Context, pkg, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	f.gotOpts = append(f.gotOpts, o)
	return &target.LaunchResult{PID: 4343}, f.relaunched, nil
}

func newOptionLaunchServer(t *testing.T, f *optionLaunchTarget) *Server {
	t.Helper()
	m := NewManager(target.Options{})
	m.Register(f)
	return &Server{mgr: m, token: "secret"}
}

func TestLaunchActionPassesArgsAndRelaunch(t *testing.T) {
	f := &optionLaunchTarget{launchTarget: launchTarget{androidTarget: androidTarget{id: "dev1"}}, relaunched: true}
	w := serveOn(newOptionLaunchServer(t, f), http.MethodPost, "/api/input?target=dev1",
		`{"action":"launch","package":"com.example.app","args":["-flag","two words"],"relaunch":true}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	want := []target.LaunchOptions{{Args: []string{"-flag", "two words"}, Relaunch: true}}
	if !reflect.DeepEqual(f.gotOpts, want) {
		t.Errorf("options = %+v, want %+v", f.gotOpts, want)
	}
	if len(f.launched) != 0 {
		t.Errorf("plain Launch ran too: %v", f.launched)
	}
	var resp InputResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.PID != 4343 || !resp.Relaunched {
		t.Errorf("pid %d relaunched %v, want 4343 true", resp.PID, resp.Relaunched)
	}
}

func TestLaunchActionWithoutOptionsIsAPlainLaunch(t *testing.T) {
	f := &optionLaunchTarget{launchTarget: launchTarget{androidTarget: androidTarget{id: "dev1"}}}
	w := serveOn(newOptionLaunchServer(t, f), http.MethodPost, "/api/input?target=dev1",
		`{"action":"launch","package":"com.example.app","args":[],"env":{}}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	if len(f.launched) != 1 || len(f.gotOpts) != 0 {
		t.Errorf("launched %v, options %+v; want one plain launch", f.launched, f.gotOpts)
	}
}

// Options a target refuses, or a target that takes none, launch nothing.
func TestLaunchActionRefusesOptionsBeforeLaunching(t *testing.T) {
	for _, c := range []struct {
		name   string
		body   string
		status int
	}{
		{"target refuses env", `{"action":"launch","package":"com.example.app","env":{"APP_MODE":"bench"}}`, http.StatusBadRequest},
		{"bad arg", `{"action":"launch","package":"com.example.app","args":["a\u0000b"]}`, http.StatusBadRequest},
		{"args with an extension", `{"action":"launch","package":"com.example.app","with":["x"],"args":["-a"]}`, http.StatusBadRequest},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &optionLaunchTarget{launchTarget: launchTarget{androidTarget: androidTarget{id: "dev1"}}}
			w := serveOn(newOptionLaunchServer(t, f), http.MethodPost, "/api/input?target=dev1", c.body, nil)
			if w.Code != c.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.status, w.Body)
			}
			if len(f.launched) != 0 || len(f.gotOpts) != 0 {
				t.Errorf("launched %v, options %+v", f.launched, f.gotOpts)
			}
		})
	}
	t.Run("target takes no options", func(t *testing.T) {
		f := &launchTarget{androidTarget: androidTarget{id: "dev1"}}
		w := serveOn(newLaunchServer(t, f), http.MethodPost, "/api/input?target=dev1",
			`{"action":"launch","package":"com.example.app","relaunch":true}`, nil)
		if w.Code != http.StatusNotImplemented || len(f.launched) != 0 {
			t.Fatalf("status = %d, launched %v; want 501 and nothing launched", w.Code, f.launched)
		}
	})
	// Like a bad name, options the target cannot take are not a 409 a
	// retry after the person lets go would still fail.
	t.Run("before the hold", func(t *testing.T) {
		f := &launchTarget{androidTarget: androidTarget{id: "dev1"}}
		s, _ := heldLaunchSession(t, f)
		w := serveOn(s, http.MethodPost, "/api/input?target=dev1",
			`{"action":"launch","package":"com.example.app","relaunch":true}`, map[string]string{HeaderAgent: "claude"})
		if w.Code != http.StatusNotImplemented || len(f.launched) != 0 {
			t.Fatalf("status = %d, launched %v; want 501 and nothing launched: %s", w.Code, f.launched, w.Body)
		}
	})
}

func TestLaunchOptionsTraceKeepsValuesOut(t *testing.T) {
	rec := map[string]any{}
	launchOptionsTrace(rec, target.LaunchOptions{
		Args: []string{"--token", "s3cret-arg"},
		Env:  map[string]string{"B_TOKEN": "s3cret-env", "A_MODE": "bench"},
	}, true)
	b, _ := json.Marshal(rec)
	if strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "bench") {
		t.Errorf("trace carries a value: %s", b)
	}
	if rec["args"] != 2 || !reflect.DeepEqual(rec["envKeys"], []string{"A_MODE", "B_TOKEN"}) || rec["relaunched"] != true {
		t.Errorf("trace = %s", b)
	}
}
