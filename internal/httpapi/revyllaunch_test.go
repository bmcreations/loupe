package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/revyl"
)

func TestExtensionTunnelURL(t *testing.T) {
	s := extServer()
	for _, u := range []string{
		"https://127.0.0.1:8123",
		"http://10.0.0.5:8123",
		"http://127.0.0.1",
		"http://127.0.0.1:0",
		"http://127.0.0.1:8123/api",
		"http://127.0.0.1:8123/?x=1",
	} {
		rec := extDo(s, http.MethodPost, "/api/extensions", `{"name":"liveswap","url":"http://127.0.0.1:1","tunnelUrl":"`+u+`"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "tunnelUrl") {
			t.Errorf("%s: status %d %s, want a 400 naming tunnelUrl", u, rec.Code, rec.Body)
		}
	}
	for _, u := range []string{"http://127.0.0.1:8123", "http://localhost:8123/", "http://[::1]:8123"} {
		rec := extDo(s, http.MethodPost, "/api/extensions", `{"name":"liveswap","url":"http://127.0.0.1:1","tunnelUrl":"`+u+`"}`)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d: %s", u, rec.Code, rec.Body)
			continue
		}
		e := s.exts.all["liveswap"]
		if e == nil || e.tunnel == nil || e.tunnel.Port() != "8123" {
			t.Errorf("%s: stored %+v", u, e)
		}
	}
}

// The tunnel hook hears of a port once no registration names it.
func TestExtensionTunnelDroppedHook(t *testing.T) {
	x := newExtensionRegistry()
	var dropped []int
	x.setTunnelDropped(func(p int) { dropped = append(dropped, p) })
	reg := func(name, tunnel string) {
		t.Helper()
		if _, err := x.register(ExtensionRequest{Name: name, URL: "http://127.0.0.1:1", TunnelURL: tunnel}); err != nil {
			t.Fatal(err)
		}
	}

	reg("a", "http://127.0.0.1:8123")
	reg("a", "http://127.0.0.1:8123") // a renewal
	if len(dropped) != 0 {
		t.Fatalf("renewal dropped %v", dropped)
	}
	reg("a", "http://127.0.0.1:9000") // a new port
	if !reflect.DeepEqual(dropped, []int{8123}) {
		t.Fatalf("port change dropped %v, want [8123]", dropped)
	}

	// Two registrations on one port: the port goes with the last.
	reg("b", "http://127.0.0.1:9000")
	x.remove("a")
	if !reflect.DeepEqual(dropped, []int{8123}) {
		t.Fatalf("removing a while b holds 9000 dropped %v", dropped)
	}
	x.remove("b")
	if !reflect.DeepEqual(dropped, []int{8123, 9000}) {
		t.Fatalf("removing b dropped %v, want [8123 9000]", dropped)
	}

	// Expiry, found by a sweep.
	now := time.Now()
	x.now = func() time.Time { return now }
	reg("c", "http://127.0.0.1:7000")
	now = now.Add(extensionTTL + time.Second)
	x.sweep()
	if !reflect.DeepEqual(dropped, []int{8123, 9000, 7000}) {
		t.Fatalf("expiry dropped %v", dropped)
	}
}

// revylInject is a Revyl iOS simulator: facts and LaunchWith, no running
// or debuggable checks.
func revylInject() *injectCore {
	return &injectCore{
		launchTarget: launchTarget{androidTarget: androidTarget{id: "dev1"}},
		facts:        target.LaunchFacts{Platform: target.LaunchRevylIOS, IOSVersion: "18.5"},
	}
}

const liveswapArgs = `{"args":["-LiveswapServer","http://127.0.0.1:8123","-LiveswapLaunch","l-1"],"tunnel":true}`

// newRevylServer registers ext as "a", with tunnelUrl when it is not empty.
func newRevylServer(t *testing.T, f target.Target, x *stubExtension, tunnel string) *Server {
	t.Helper()
	s := newInjectServer(t, f, nil, true)
	if _, err := s.exts.register(ExtensionRequest{Name: "a", URL: x.srv.URL + "/base", Launch: true, TunnelURL: tunnel}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRevylLaunchCarriesArgsAndTheTunnelPort(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, liveswapArgs)
	f := revylInject()
	s := newRevylServer(t, f, x, "http://127.0.0.1:8123")
	resp := launchAnswer(t, s, `,"with":["a"]`)
	if len(f.got) != 1 || len(f.got[0]) != 1 {
		t.Fatalf("LaunchWith got %+v", f.got)
	}
	e := f.got[0][0]
	if !e.Tunnel || e.TunnelPort != 8123 ||
		!reflect.DeepEqual(e.Args, []string{"-LiveswapServer", "http://127.0.0.1:8123", "-LiveswapLaunch", "l-1"}) {
		t.Fatalf("extension %+v", e)
	}
	if len(resp.With) != 1 || resp.With[0].Name != "a" || resp.With[0].Skipped != "" {
		t.Fatalf("with %+v", resp.With)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(x.bodies[0]), &body); err != nil {
		t.Fatal(err)
	}
	if body["platform"] != "revyl-ios" || body["iosVersion"] != "18.5" || body["package"] != "com.example.app" || body["target"] != "dev1" {
		t.Fatalf("launch-spec request %v", body)
	}
}

// The tunnel's port is the registered one, whatever the answer's args say.
func TestRevylTunnelPortIsTheRegisteredOne(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, `{"args":["-LiveswapServer","http://127.0.0.1:22"],"tunnel":true}`)
	f := revylInject()
	s := newRevylServer(t, f, x, "http://127.0.0.1:8123")
	launchAnswer(t, s, `,"with":["a"]`)
	if p := f.got[0][0].TunnelPort; p != 8123 {
		t.Fatalf("tunnel port %d, want the registered 8123", p)
	}
}

func TestRevylTunnelWithoutTunnelURL(t *testing.T) {
	const want = "tunnel: true needs a tunnelUrl at registration"
	t.Run("default skips", func(t *testing.T) {
		x := newStubExtension(t, http.StatusOK, liveswapArgs)
		f := revylInject()
		s := newRevylServer(t, f, x, "")
		resp := launchAnswer(t, s, "")
		if got := skipsOnly(t, resp.With); !strings.Contains(got["a"], want) {
			t.Errorf("with = %+v", resp.With)
		}
		if len(f.got) != 0 || len(f.launched) != 1 {
			t.Errorf("LaunchWith %v, plain %v", f.got, f.launched)
		}
	})
	t.Run("named is 502", func(t *testing.T) {
		x := newStubExtension(t, http.StatusOK, liveswapArgs)
		f := revylInject()
		s := newRevylServer(t, f, x, "")
		w := strictLaunch(s, "")
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		if len(f.got) != 0 || len(f.launched) != 0 {
			t.Errorf("LaunchWith %v, plain %v", f.got, f.launched)
		}
	})
}

// A tunnel that does not come up launches without the extensions by
// default, and fails a launch that named them.
func TestRevylTunnelFailure(t *testing.T) {
	tunnelErr := fmt.Errorf("%w: a: revyl device tunnel: not active after 1m0s", revyl.ErrTunnel)
	t.Run("default launches plain", func(t *testing.T) {
		x := newStubExtension(t, http.StatusOK, liveswapArgs)
		f := revylInject()
		f.err = tunnelErr
		s := newRevylServer(t, f, x, "http://127.0.0.1:8123")
		resp := launchAnswer(t, s, "")
		if len(f.got) != 1 || len(f.launched) != 1 {
			t.Fatalf("LaunchWith %v, plain %v", f.got, f.launched)
		}
		if got := skipsOnly(t, resp.With); !strings.Contains(got["a"], "not active") {
			t.Errorf("with = %+v", resp.With)
		}
	})
	t.Run("named is 502", func(t *testing.T) {
		x := newStubExtension(t, http.StatusOK, liveswapArgs)
		f := revylInject()
		f.err = tunnelErr
		s := newRevylServer(t, f, x, "http://127.0.0.1:8123")
		w := strictLaunch(s, "")
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "not active") {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		if len(f.launched) != 0 {
			t.Errorf("plain launch ran: %v", f.launched)
		}
	})
}

func TestRevylLaunchArgsAreChecked(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"a key without a dash", `{"args":["LiveswapServer","x"]}`, "must match"},
		{"an odd count", `{"args":["-LiveswapServer"]}`, "pairs"},
		{"a control character", `{"args":["-LiveswapServer","http://x\u0007"]}`, "control character"},
		{"a newline", `{"args":["-LiveswapServer","a\nb"]}`, "control character"},
		{"a value too long", `{"args":["-A","` + strings.Repeat("x", 1025) + `"]}`, "at most 1024"},
		{"too much in all", `{"args":[` + manyArgs(5, 1000) + `]}`, "at most 4096"},
		{"too many pairs", `{"args":[` + manyArgs(17, 1) + `]}`, "at most 16"},
		{"no args", `{"tunnel":true}`, "no args"},
		{"env", `{"args":["-A","b"],"env":{"A":"b"}}`, "not env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newStubExtension(t, http.StatusOK, tc.body)
			f := revylInject()
			s := newRevylServer(t, f, x, "http://127.0.0.1:8123")
			w := strictLaunch(s, "")
			if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("status %d: %s; want 502 containing %q", w.Code, w.Body, tc.want)
			}
			if len(f.got) != 0 || len(f.launched) != 0 {
				t.Errorf("LaunchWith %v, plain %v", f.got, f.launched)
			}
		})
	}
}

func manyArgs(pairs, valueLen int) string {
	var parts []string
	for i := range pairs {
		parts = append(parts, `"-K`+strconv.Itoa(i)+`"`, `"`+strings.Repeat("v", valueLen)+`"`)
	}
	return strings.Join(parts, ",")
}

// Args and a tunnel are for a Revyl iOS simulator only.
func TestArgsOnAndroidAreRefused(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, `{"args":["-A","b"]}`)
	f := androidInject()
	s := newRevylServer(t, f, x, "http://127.0.0.1:8123")
	w := strictLaunch(s, "")
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "Revyl iOS simulator only") {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
}

// A caller's own args leave every default extension out on Revyl too.
func TestRevylDefaultSkipsArgsEnv(t *testing.T) {
	x := newStubExtension(t, http.StatusOK, liveswapArgs)
	f := &revylOptions{injectCore: *revylInject()}
	s := newRevylServer(t, f, x, "http://127.0.0.1:8123")
	resp := launchAnswer(t, s, `,"args":["-Mine","1"]`)
	if got := skipsOnly(t, resp.With); got["a"] != skipArgsEnv {
		t.Errorf("with = %+v", resp.With)
	}
	if len(x.reqs) != 0 || len(f.got) != 0 || len(f.gotOpts) != 1 {
		t.Errorf("asked %d times, LaunchWith %v, options %v", len(x.reqs), f.got, f.gotOpts)
	}
}

// revylOptions is revylInject that takes launch options, as IOSTarget does.
type revylOptions struct {
	injectCore
	gotOpts []target.LaunchOptions
}

func (f *revylOptions) CheckLaunchOptions(o target.LaunchOptions) error { return o.Check() }

func (f *revylOptions) LaunchWithOptions(_ context.Context, pkg, activity string, o target.LaunchOptions) (*target.LaunchResult, bool, error) {
	f.gotOpts = append(f.gotOpts, o)
	return &target.LaunchResult{}, false, nil
}
