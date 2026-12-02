package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
)

// The launch tool passes with through as given: left out stays left out,
// so the server carries every launch extension, and an empty list stays an
// empty list, so it carries none.
func TestLaunchToolWith(t *testing.T) {
	for _, c := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"left out", map[string]any{}, "<absent>"},
		{"empty", map[string]any{"with": []any{}}, "[]"},
		{"named", map[string]any{"with": []any{"liveswap"}}, `["liveswap"]`},
		{"none", map[string]any{"with": []any{"none"}}, `["none"]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]json.RawMessage
			fake := &fakeLoupe{handle: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost && r.URL.Path == "/api/input" {
					b, _ := io.ReadAll(r.Body)
					var m map[string]json.RawMessage
					_ = json.Unmarshal(b, &m)
					mu.Lock()
					bodies = append(bodies, m)
					mu.Unlock()
				}
				return false
			}}
			cs, stop := connect(t, fake)
			defer stop()
			args := map[string]any{"target": "avd:P", "package": "com.example.app"}
			for k, v := range c.args {
				args[k] = v
			}
			if res := call(t, cs, "launch", args); res.IsError {
				t.Fatalf("launch: %s", text(res))
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bodies) != 1 {
				t.Fatalf("posted %d inputs", len(bodies))
			}
			got := "<absent>"
			if raw, ok := bodies[0]["with"]; ok {
				got = string(raw)
			}
			if got != c.want {
				t.Errorf("with = %s, want %s", got, c.want)
			}
		})
	}
}
