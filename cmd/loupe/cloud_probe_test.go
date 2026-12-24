package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/httpapi"
)

func TestCloudProbeDisabled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/cloud/providers" {
			t.Errorf("unexpected request %v", r.URL)
		}
		fmt.Fprint(w, `{"providers":[{"id":"aws"}]}`)
	}))
	defer server.Close()
	var out strings.Builder
	code := runCloud([]string{"probe", "saucelabs", "--url", server.URL, "--token", "private-token", "--live"}, &out, &out)
	if code != 1 || !strings.Contains(out.String(), "Start loupe with LOUPE_EXPERIMENTAL_CLOUD=saucelabs (or -experimental-cloud=saucelabs) and re-run.") {
		t.Fatalf("exit %d: %s", code, out.String())
	}
}

func TestCloudProbe(t *testing.T) {
	const (
		base     = "/api/cloud/lab"
		token    = "local-token"
		scope    = "private & project"
		key      = "secret-key+&"
		targetID = "private-target?&"
	)
	for _, tc := range []struct {
		name          string
		args          []string
		exit, deletes int
		want          []string
	}{
		{"dry", nil, 0, 0, []string{"experimental=true", "cliInstalled=true", `cliVersion="2.3"`, "signedIn=true", `authMethod="cli"`, `region="west"`, "email=<redacted> org=<redacted> scopes=2", `cliUpgrade="upgrade now"`, `loginError="failed`, "models=3 available=2 platforms=android,ios", `model-1 platform=android osVersion="14"`}},
		{"live", []string{"--live", "--platform", "ANDROID"}, 0, 1, []string{"sessions: active", "transport=cloud cloud.provider=lab controlOnly=true", `buttons="home,back" state="device"`, "PNG 12x24", "nodes=3", "home accepted", "release: confirmed"}},
		{"unsupported", []string{"--live", "--device", "personal phone"}, 0, 1, []string{"ui: unsupported", "home accepted", "release: confirmed"}},
		{"missing", []string{"--live", "--device", "offline"}, 1, 0, []string{"no available device"}},
		{"failed", []string{"--live"}, 1, 1, []string{"sessions: failed", "release: confirmed"}},
		{"bad image", []string{"--live", "--device", "private-id"}, 1, 1, []string{"invalid PNG", "release: confirmed"}},
		{"input error", []string{"--live"}, 1, 1, []string{"input: HTTP 502", "release: confirmed"}},
		{"wrong target", []string{"--live"}, 1, 1, []string{"mismatched cloud decoration", "release: confirmed"}},
		{"timeout", []string{"--live", "--timeout", "500ms"}, 1, 2, []string{"deadline exceeded", "release: confirmed"}},
		{"stop error", []string{"--live"}, 1, 1, []string{"release unconfirmed", "may still be billing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts, polls, deletes, inputs, targets atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/cloud/providers", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"providers":[{"id":"lab","experimental":true}]}`)
			})
			mux.HandleFunc("GET "+base+"/account", func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(cloud.AccountStatus{
					CLIInstalled: true, CLIVersion: "2.3", SignedIn: true, AuthMethod: "cli", Region: "west",
					Email: "me@example.com", Org: "Private Company", Scopes: []string{"private-team", "xyz"},
					LoginURL: "https://example.com/?token=hidden", LoginCode: "private-code", CLIUpgrade: "upgrade now",
					LoginError: "failed Private Company private-team xyz accountId=short-account other@example.com 123456789012 arn:aws:devicefarm:region:123456789123:private-arn Authorization: Bearer sensitive-key apiKey=private-api https://server/path?sig=private-sig local-token private-code",
				})
			})
			mux.HandleFunc("GET "+base+"/catalog", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("scope") != scope {
					t.Errorf("wrong scope: %v", r.URL)
				}
				fmt.Fprint(w, `{"models":[{"id":"offline","platform":"android","osVersion":"14"},{"model":"private ios","platform":"ios","available":true},{"id":"private-id","model":"Personal Phone","platform":"android","api":35,"osVersion":"15","available":true}]}`)
			})
			mux.HandleFunc("POST "+base+"/sessions", func(w http.ResponseWriter, r *http.Request) {
				starts.Add(1)
				var req cloud.StartRequest
				want := cloud.StartRequest{Platform: "ios", Model: "private ios", Scope: scope}
				if tc.name == "live" || tc.name == "unsupported" || tc.name == "bad image" {
					want = cloud.StartRequest{Platform: "android", Model: "Personal Phone", API: 35, OSVersion: "15", DeviceID: "private-id", Scope: scope}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req != want {
					t.Errorf("start %+v, want %+v, err %v", req, want, err)
				}
				w.WriteHeader(202)
				json.NewEncoder(w).Encode(cloud.StartResponse{Key: key})
			})
			mux.HandleFunc("GET "+base+"/sessions", func(w http.ResponseWriter, r *http.Request) {
				state := cloud.StateActive
				n := polls.Add(1)
				if tc.name == "failed" {
					state = cloud.StateFailed
				}
				if tc.name == "timeout" || (tc.name == "live" && n == 1) {
					state = cloud.StateStarting
				}
				json.NewEncoder(w).Encode(httpapi.CloudSessionsResponse{Sessions: []cloud.Session{
					{Key: "unrelated", State: cloud.StateActive, Target: "unrelated"},
					{Key: key, State: state, Target: targetID, Error: "hidden-error"},
				}})
			})
			mux.HandleFunc("DELETE "+base+"/sessions", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("key") != key || r.URL.Query().Has("force") || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected delete %v", r.URL)
				}
				n := deletes.Add(1)
				if tc.name == "timeout" && n == 1 {
					http.Error(w, "starting", 409)
					return
				}
				if tc.name == "stop error" {
					http.Error(w, "hidden-error", 502)
					return
				}
				fmt.Fprint(w, `{"sessions":[{"key":"unrelated","state":"active"}]}`)
			})
			mux.HandleFunc("GET /api/targets", func(w http.ResponseWriter, r *http.Request) {
				if targets.Add(1) == 1 && tc.name == "live" {
					fmt.Fprint(w, "[]")
					return
				}
				provider := "lab"
				if tc.name == "wrong target" {
					provider = "other"
				}
				fmt.Fprintf(w, `[{"id":"unrelated"},{"id":%q,"transport":"cloud","cloud":{"provider":%q,"key":%q},"controlOnly":true,"buttons":["home","back"],"state":"device"}]`, targetID, provider, key)
			})
			mux.HandleFunc("GET /api/screenshot", func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "bad image" {
					fmt.Fprint(w, "hidden-error")
					return
				}
				if err := png.Encode(w, image.NewRGBA(image.Rect(0, 0, 12, 24))); err != nil {
					t.Error(err)
				}
			})
			mux.HandleFunc("GET /api/ui", func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "unsupported" {
					http.Error(w, "hidden-error", 501)
					return
				}
				fmt.Fprint(w, `{"nodes":[{"text":"private-ui","children":[{},{}]}]}`)
			})
			mux.HandleFunc("POST /api/input", func(w http.ResponseWriter, r *http.Request) {
				inputs.Add(1)
				var req httpapi.InputRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Action != "button" || req.Button != "home" {
					t.Error("expected Home button")
				}
				if tc.name == "input error" {
					http.Error(w, "hidden-error", 502)
					return
				}
				fmt.Fprint(w, "{}")
			})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("missing token")
				}
				if r.URL.Path == "/api/screenshot" || r.URL.Path == "/api/ui" || r.URL.Path == "/api/input" {
					if r.URL.Query().Get("target") != targetID {
						t.Errorf("wrong target %s", r.URL)
					}
				}
				mux.ServeHTTP(w, r)
			})
			server := httptest.NewTLSServer(handler)
			defer server.Close()
			t.Setenv("LOUPE_URL", server.URL)
			t.Setenv("LOUPE_TOKEN", token)
			var out strings.Builder
			code := runCloud(append([]string{"probe", "lab", "--scope", scope}, tc.args...), &out, &out)
			report := out.String()
			if code != tc.exit || int(deletes.Load()) != tc.deletes || int(starts.Load()) != min(1, tc.deletes) {
				t.Fatalf("exit=%d starts=%d deletes=%d\n%s", code, starts.Load(), deletes.Load(), report)
			}
			if tc.name == "wrong target" && inputs.Load() != 0 {
				t.Error("drove unrelated target")
			}
			if !strings.HasPrefix(report, "```text\n") || !strings.HasSuffix(report, "\n```\n") {
				t.Errorf("missing fence: %s", report)
			}
			for _, want := range tc.want {
				if !strings.Contains(report, want) {
					t.Errorf("missing %q in %s", want, report)
				}
			}
			for _, secret := range []string{token, scope, key, targetID, "private-", "private ios", "Personal Phone", "@", "Private Company", "xyz", "short-account", "hidden", "arn:", "123456789", "sensitive-key"} {
				if strings.Contains(report, secret) {
					t.Errorf("leaked %q in %s", secret, report)
				}
			}
		})
	}
}

func TestCloudProbeInterruptedDuringStart(t *testing.T) {
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			interrupt()
			fmt.Fprint(w, `{"key":"created"}`)
		case "DELETE":
			deleted.Store(r.URL.Query().Get("key") == "created")
			fmt.Fprint(w, `{"sessions":[{"key":"created","state":"ended"}]}`)
		default:
			t.Errorf("unexpected %s", r.Method)
		}
	}))
	defer server.Close()
	client, err := newAdminClient(server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	p := cloudProbe{client: client, out: io.Discard}
	if err := p.start(ctx, "/api/cloud/lab/sessions", cloud.StartRequest{}); err == nil || !deleted.Load() {
		t.Fatalf("interrupted start: %v deleted=%v", err, deleted.Load())
	}
}
