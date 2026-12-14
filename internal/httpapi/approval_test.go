package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/peer"
)

func TestNearbyApproval(t *testing.T) {
	for _, approve := range []bool{true, false} {
		t.Run(fmt.Sprint(approve), func(t *testing.T) {
			owner, _ := pairingOwnerServer(t)
			h := owner.Handler()
			local := func(body, addr string) *httptest.ResponseRecorder {
				method := "GET"
				if body != "" {
					method = "POST"
				}
				req := httptest.NewRequest(method, "/api/pairings/approval", strings.NewReader(body))
				req.RemoteAddr = addr
				req.Header.Set("Authorization", "Bearer master-tok")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				return w
			}
			const loop = "127.0.0.1:1234"
			if w := local("", "192.168.1.55:1111"); w.Code != 403 {
				t.Fatal(w.Code)
			}
			if w := local("", loop); w.Code != 204 {
				t.Fatal(w.Code, w.Body.String())
			}
			ts := httptest.NewTLSServer(h)
			defer ts.Close()
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				u, _ := url.Parse(ts.URL)
				exchangeApproval(w, r, u, "Main Mac")
			}))
			defer hub.Close()
			client := &http.Client{Timeout: 5 * time.Second}
			resp, err := client.Get(hub.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			dec := json.NewDecoder(resp.Body)
			var first, second map[string]string
			if err := dec.Decode(&first); err != nil {
				t.Fatal(resp.Status, err)
			}
			var pending approval
			if err := json.Unmarshal(local("", loop).Body.Bytes(), &pending); err != nil {
				t.Fatal(err)
			}
			if len(first["digits"]) != 6 || first["digits"] != pending.Digits || pending.Label != "Main Mac" {
				t.Fatal("comparison mismatch")
			}
			if w := local(`{"id":"stale","approve":true}`, loop); w.Code != 410 {
				t.Fatal(w.Code)
			}
			before := len(owner.pairing.Codes())
			if w := local(fmt.Sprintf(`{"id":%q,"approve":%t}`, pending.ID, approve), loop); w.Code != 204 {
				t.Fatal(w.Code)
			}
			if err := dec.Decode(&second); err != nil {
				t.Fatal(err)
			}
			if approve {
				if second["code"] == "" || second["fingerprint"] != peer.Fingerprint(ts.Certificate()) {
					t.Fatal("missing code or wrong pin")
				}
				c := peer.NewClient(peer.Server{URL: ts.URL, Pin: second["fingerprint"]})
				defer c.Close()
				if _, _, err := c.Pair(t.Context(), second["code"], "Main Mac"); err != nil {
					t.Fatal(err)
				}
			} else if second["error"] != "declined" || second["code"] != "" || len(owner.pairing.Codes()) != before {
				t.Fatal("decline minted a code")
			}
			if w := local("", loop); w.Code != 204 {
				t.Fatal("request still pending")
			}
		})
	}
}
