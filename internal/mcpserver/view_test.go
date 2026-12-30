package mcpserver

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
)

func TestBareViewerLinksNeverPair(t *testing.T) {
	fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/targets" {
			io.WriteString(w, `[{"id":"a"}]`)
			return true
		}
		return false
	}}
	cs, stop := connect(t, fake)
	defer stop()
	for _, tool := range []string{"targets", "claim", "boot"} {
		args := map[string]any{}
		target := ""
		if tool != "targets" {
			target = "sim:A & B"
			args["target"] = target
		}
		res := call(t, cs, tool, args)
		var out struct {
			ViewURL string
			Targets []struct{ ID string }
			OK      bool
		}
		if res.IsError || json.Unmarshal([]byte(text(res)), &out) != nil {
			t.Fatalf("bad %s result", tool)
		}
		u, err := url.Parse(out.ViewURL)
		if err != nil || u.Path != "/" || u.Fragment != "" || u.Query().Get("embed") != "1" || !strings.HasPrefix(u.Query().Get("follow"), "session:") || u.Query().Get("target") != target || strings.Contains(out.ViewURL, "tok") {
			t.Fatalf("bad bare %s link", tool)
		}
		if tool == "targets" && (len(out.Targets) != 1 || out.Targets[0].ID != "a") || tool != "targets" && !out.OK {
			t.Errorf("lost %s payload", tool)
		}
	}
	for _, req := range fake.requests() {
		if strings.Contains(req, "pair") || strings.Contains(req, "version") {
			t.Fatal("bare link attempted pairing")
		}
	}
}

func TestViewRequiresCapabilityAndRedactsErrors(t *testing.T) {
	for _, status := range []int{200, 401, 302} {
		fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/api/version" {
				t.Error("unexpected pairing or redirect")
			}
			w.Header().Set("Location", "/other")
			w.WriteHeader(status)
			io.WriteString(w, `{"error":"private-fixture"}`)
			return true
		}}
		cs, stop := connect(t, fake)
		res := call(t, cs, "view", map[string]any{})
		if !res.IsError || strings.Contains(text(res), "private-fixture") {
			t.Error("expected safe refusal")
		}
		if status == 200 && !strings.Contains(text(res), "embedOnlyCodes") {
			t.Error("missing upgrade message")
		}
		if !call(t, cs, "view", map[string]any{"follow": "session:"}).IsError {
			t.Error("empty session accepted")
		}
		stop()
		if len(fake.requests()) != 1 {
			t.Fatal("view made extra requests")
		}
	}
}

func TestViewReusesOnlyPendingCodes(t *testing.T) {
	var mu sync.Mutex
	minted, withdrawn := 0, 0
	pending := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer private-fixture" || r.URL.RawQuery != "" {
			t.Error("wrong request credentials")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/version":
			io.WriteString(w, `{"capabilities":["embedOnlyCodes"]}`)
		case "POST /api/pairings":
			var body httpapi.PairingRequest
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Label != "view:agent:s" || !body.EmbedOnly || body.TTLSeconds == nil || *body.TTLSeconds != 120 || body.CanPair || body.Agent {
				t.Error("wrong code request")
			}
			if pending != "" {
				t.Error("issued two live codes")
			}
			minted++
			pending = fmt.Sprintf("p%d", minted)
			json.NewEncoder(w).Encode(httpapi.PairingResponse{ID: pending, Code: fmt.Sprintf("CODE-%d", minted), ExpiresAt: time.Now().Add(120 * time.Second)})
		case "GET /api/pairings":
			json.NewEncoder(w).Encode([]httpapi.PairingInfo{{ID: pending}})
		case "DELETE /api/pairings/p2":
			withdrawn++
			pending = ""
		default:
			t.Error("unexpected route")
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL+"?token=private-fixture#private-fixture", "private-fixture", "agent")
	if err != nil {
		t.Fatal(err)
	}
	c.SetSession("s")
	check := func(n int) {
		b, err := c.view(t.Context(), viewIn{Target: "a&b"})
		var out struct {
			ViewURL   string
			ExpiresAt time.Time
		}
		if err != nil || json.Unmarshal(b, &out) != nil || strings.Contains(string(b), "private-fixture") || time.Until(out.ExpiresAt) < time.Minute {
			t.Error("invalid view result")
			return
		}
		u, err := url.Parse(out.ViewURL)
		if err != nil || u.Path != "/pair" || u.Query().Get("follow") != "session:s" || u.Query().Get("target") != "a&b" || u.Query().Get("embed") != "1" || u.Fragment != fmt.Sprintf("code=CODE-%d", n) {
			t.Error("wrong viewer link")
		}
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { check(1) })
	}
	wg.Wait()
	mu.Lock()
	pending = ""
	mu.Unlock()
	check(2)
	c.viewCode.ExpiresAt = time.Now().Add(29 * time.Second)
	check(3)
	mu.Lock()
	defer mu.Unlock()
	if minted != 3 || withdrawn != 1 {
		t.Errorf("minted %d withdrawn %d", minted, withdrawn)
	}
}

func TestViewerUsesLoopbackCertificateName(t *testing.T) {
	c, err := NewClient("https://localhost:12345", "dummy", "cli")
	if err != nil {
		t.Fatal(err)
	}
	c.SetSession("")
	c.rememberViewHost(&x509.Certificate{DNSNames: []string{"*.example.org", "mac.example.org"}})
	if got := c.viewer(viewIn{}, ""); got != "https://mac.example.org:12345/?embed=1&follow=active" {
		t.Error("wrong TLS host or no-session default")
	}
}
