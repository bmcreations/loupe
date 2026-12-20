package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestPeerLaunchResponseValidation(t *testing.T) {
	var (
		mu          sync.Mutex
		ownerStatus int
		ownerBody   string
	)
	setOwner := func(status int, body string) {
		mu.Lock()
		ownerStatus = status
		ownerBody = body
		mu.Unlock()
	}

	ownerMux := http.NewServeMux()
	ownerMux.HandleFunc("/api/targets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"id":"sim:U1","kind":"simulator","label":"iPhone","available":true}]`)
	})
	ownerMux.HandleFunc("/api/input", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st, body := ownerStatus, ownerBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = io.WriteString(w, body)
	})

	ts := startTLS(t, "", testCert(t), ownerMux)
	h := newHub(t)
	if w := h.add(t, "mb", ts.URL, "tok"); w.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}

	const launchBody = `{"action":"launch","package":"com.example.app","relaunch":true}`

	t.Run("malformed or missing ok returns 502", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"empty", ""},
			{"non-json", "<html>error</html>"},
			{"truncated", `{"ok":true`},
			{"trailing garbage", `{"ok":true} junk`},
			{"null", `null`},
			{"array", `[]`},
			{"missing ok", `{}`},
			{"missing ok with fields", `{"pid":4242,"relaunched":true}`},
			{"null ok", `{"ok":null}`},
			{"string ok", `{"ok":"true"}`},
			{"string pid", `{"ok":true,"pid":"4242"}`},
			{"negative pid", `{"ok":true,"pid":-1}`},
			{"string relaunched", `{"ok":true,"relaunched":"true"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				setOwner(http.StatusOK, tc.body)
				w := h.do(http.MethodPost, "/api/input?target=mb/sim:U1", launchBody)
				if w.Code != http.StatusBadGateway {
					t.Fatalf("status = %d body=%s, want 502", w.Code, w.Body)
				}
				var er ErrorResponse
				if err := json.Unmarshal(w.Body.Bytes(), &er); err != nil || er.Error == "" {
					t.Fatalf("502 body = %q, want ErrorResponse with message (err=%v)", w.Body.String(), err)
				}
				if h.inputs.recent("mb/sim:U1", time.Now()) {
					t.Fatal("malformed launch response should not mark target as touched")
				}
			})
		}
	})

	t.Run("explicit ok false preserved without synthesizing true", func(t *testing.T) {
		cases := []struct {
			name           string
			body           string
			wantPID        int
			wantRelaunched bool
		}{
			{"bare false", `{"ok":false}`, 0, false},
			{"false with pid and relaunched", `{"ok":false,"pid":4242,"relaunched":true}`, 4242, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				setOwner(http.StatusOK, tc.body)
				w := h.do(http.MethodPost, "/api/input?target=mb/sim:U1", launchBody)
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d body=%s, want 200", w.Code, w.Body)
				}
				var raw struct {
					OK         *bool `json:"ok"`
					PID        int   `json:"pid"`
					Relaunched bool  `json:"relaunched"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
					t.Fatalf("unmarshal response %q: %v", w.Body.String(), err)
				}
				if raw.OK == nil || *raw.OK {
					t.Fatalf("response ok = %v (body=%s), want explicit false", raw.OK, w.Body.String())
				}
				if raw.PID != tc.wantPID || raw.Relaunched != tc.wantRelaunched {
					t.Fatalf("response pid=%d relaunched=%v, want pid=%d relaunched=%v", raw.PID, raw.Relaunched, tc.wantPID, tc.wantRelaunched)
				}
				if h.inputs.recent("mb/sim:U1", time.Now()) {
					t.Fatal("ok:false launch response should not mark target as touched")
				}
			})
		}
	})

	t.Run("valid ok true preserves pid and relaunched", func(t *testing.T) {
		cases := []struct {
			name           string
			body           string
			wantPID        int
			wantRelaunched bool
		}{
			{"minimal", `{"ok":true}`, 0, false},
			{"with pid and relaunched", `{"ok":true,"pid":4242,"relaunched":true}`, 4242, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				setOwner(http.StatusOK, tc.body)
				w := h.do(http.MethodPost, "/api/input?target=mb/sim:U1", launchBody)
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d body=%s, want 200", w.Code, w.Body)
				}
				var got InputResponse
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatalf("unmarshal response %q: %v", w.Body.String(), err)
				}
				if !got.OK || got.PID != tc.wantPID || got.Relaunched != tc.wantRelaunched {
					t.Fatalf("response = %+v, want ok=true pid=%d relaunched=%v", got, tc.wantPID, tc.wantRelaunched)
				}
				if !h.inputs.recent("mb/sim:U1", time.Now()) {
					t.Fatal("ok:true launch response should mark target as touched")
				}
			})
		}
	})

	t.Run("owner non-200 errors still pass through", func(t *testing.T) {
		setOwner(http.StatusNotFound, `{"error":"not installed","code":"notInstalled"}`)
		w := h.do(http.MethodPost, "/api/input?target=mb/sim:U1", launchBody)
		if w.Code != http.StatusNotFound || errCode(t, w) != ErrCodeNotInstalled {
			t.Fatalf("owner 404 = %d %s, want 404 notInstalled", w.Code, w.Body)
		}

		setOwner(http.StatusUnauthorized, `{"error":"revoked"}`)
		w = h.do(http.MethodPost, "/api/input?target=mb/sim:U1", launchBody)
		if w.Code != http.StatusBadGateway || errCode(t, w) != ErrCodePeerAuthFailed {
			t.Fatalf("owner 401 = %d %s, want 502 peerAuthFailed", w.Code, w.Body)
		}
	})
}
