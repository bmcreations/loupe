package mcpserver

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAppStateClaimsAndConfirmation(t *testing.T) {
	var bodies []string
	f := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/privacy" || r.URL.Path == "/api/app/clear" {
			b, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(b))
			io.WriteString(w, "{}")
			return true
		}
		return false
	}}
	cs, stop := connect(t, f)
	defer stop()
	if !call(t, cs, "clear_app_data", map[string]any{"target": "sim:A", "package": "dev.one", "yes": false}).IsError || len(f.requests()) != 0 {
		t.Fatal(f.requests())
	}
	call(t, cs, "privacy", map[string]any{"target": "sim:A", "action": "grant", "service": "photos", "package": "dev.one"})
	call(t, cs, "clear_app_data", map[string]any{"target": "sim:A", "package": "dev.one", "yes": true})
	if got := strings.Join(f.requests(), " "); got != "POST /api/claims?target=sim%3AA POST /api/privacy?target=sim%3AA POST /api/app/clear?package=dev.one&target=sim%3AA" {
		t.Fatal(got)
	}
	if got := strings.Join(bodies, " "); got != `{"package":"dev.one","service":"photos","action":"grant"} {"confirm":"dev.one"}` {
		t.Fatal(got)
	}
}
