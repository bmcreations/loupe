package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/httpapi"
)

// launch's ready fields become /api/input's "ready", and without them the
// request carries none.
func TestLaunchSendsReadyOnlyWhenAsked(t *testing.T) {
	var bodies []httpapi.InputRequest
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if answerVersion(w, r, "launch-ready") {
			return true
		}
		if r.URL.Path != "/api/input" {
			return false
		}
		var in httpapi.InputRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		bodies = append(bodies, in)
		ready := readyAuto
		if in.Ready != nil && in.Ready.Expect != nil {
			ready = readyText
		}
		io.WriteString(w, `{"ok":true,"ready":`+ready+`}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()

	for _, args := range []map[string]any{
		{},
		{"ready": true},
		{"expect": "Wi-Fi"},
		{"ready_ms": 2000},
	} {
		args["target"], args["package"] = "sim:1", "com.example.app"
		if res := call(t, cs, "launch", args); res.IsError {
			t.Fatalf("%v: %s", args, text(res))
		}
	}
	if len(bodies) != 4 {
		t.Fatalf("launches = %d, want 4", len(bodies))
	}
	if bodies[0].Ready != nil {
		t.Errorf("plain launch sent ready %+v", bodies[0].Ready)
	}
	if q := bodies[1].Ready; q == nil || q.Expect != nil || q.Ms != nil {
		t.Errorf("ready: true sent %+v, want {}", q)
	}
	if q := bodies[2].Ready; q == nil || q.Expect == nil || *q.Expect != "Wi-Fi" {
		t.Errorf("expect sent %+v", q)
	}
	if q := bodies[3].Ready; q == nil || q.Ms == nil || *q.Ms != 2000 {
		t.Errorf("ready_ms sent %+v", q)
	}
}

func TestInstallSendsReadyInTheQuery(t *testing.T) {
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, []byte("PK\x03\x04x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var queries []url.Values
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if answerVersion(w, r, "launch-ready") {
			return true
		}
		if r.URL.Path != "/api/install" {
			return false
		}
		queries = append(queries, r.URL.Query())
		ready := readyAuto
		if r.URL.Query().Has("expect") {
			ready = readyText
		}
		io.WriteString(w, `{"ok":true,"launch":{"ok":true},"ready":`+ready+`}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	install := func(extra map[string]any) string {
		args := map[string]any{"target": "avd:P", "paths": []string{apk}}
		for k, v := range extra {
			args[k] = v
		}
		res := call(t, cs, "install", args)
		if res.IsError {
			return text(res)
		}
		return ""
	}

	if msg := install(map[string]any{"launch": true}); msg != "" {
		t.Fatal(msg)
	}
	if msg := install(map[string]any{"launch": true, "expect": "Wi-Fi & more", "ready_ms": 3000}); msg != "" {
		t.Fatal(msg)
	}
	// Refused here, before the build is uploaded.
	if msg := install(map[string]any{"ready": true}); !strings.Contains(msg, "set launch") {
		t.Errorf("ready without launch answered %q", msg)
	}
	if len(queries) != 2 {
		t.Fatalf("installs = %d, want 2", len(queries))
	}
	for _, k := range []string{"ready", "expect", "readyMs"} {
		if queries[0].Has(k) {
			t.Errorf("plain install sent ?%s=", k)
		}
	}
	if q := queries[1]; q.Get("ready") != "1" || q.Get("expect") != "Wi-Fi & more" || q.Get("readyMs") != "3000" {
		t.Errorf("query = %v", q)
	}
}

// A wait that failed leaves the app launched, and the agent has to know before
// it retries.
func TestAFailedReadyWaitSaysTheAppWasLaunched(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if answerVersion(w, r, "launch-ready") {
			return true
		}
		if r.URL.Path != "/api/input" {
			return false
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		io.WriteString(w, `{"error":"the app was not in front within 10000 ms of the launch","code":"notForeground","stage":"ready","launched":true,"front":"com.apple.springboard","samples":3,"tookMs":10004}`)
		return true
	}}
	cs, stop := connect(t, fake)
	defer stop()
	res := call(t, cs, "launch", map[string]any{"target": "sim:1", "package": "com.example.app", "ready": true})
	if !res.IsError {
		t.Fatalf("not an error: %s", text(res))
	}
	for _, s := range []string{"504", "notForeground", "was launched", "com.apple.springboard"} {
		if !strings.Contains(text(res), s) {
			t.Errorf("%q lacks %s", text(res), s)
		}
	}
}
