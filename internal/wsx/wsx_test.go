package wsx

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

const sampleKey = "dGhlIHNhbXBsZSBub25jZQ=="

func handshake() *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/ws", nil)
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", sampleKey)
	return r
}

// hijackSpy is a connection Upgrade could take over, and must not when it
// refuses the request.
type hijackSpy struct {
	*httptest.ResponseRecorder
	http.Hijacker
}

func TestCheckHandshake(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*http.Request)
		ok   bool
	}{
		{"complete", func(*http.Request) {}, true},
		{"any case", func(r *http.Request) { r.Header.Set("Upgrade", "WebSocket"); r.Header.Set("Connection", "upgrade") }, true},
		{"Connection list", func(r *http.Request) { r.Header.Set("Connection", "keep-alive, Upgrade") }, true},
		{"Connection on two lines", func(r *http.Request) { r.Header["Connection"] = []string{"keep-alive", "Upgrade"} }, true},

		{"POST", func(r *http.Request) { r.Method = http.MethodPost }, false},
		{"HTTP/1.0", func(r *http.Request) { r.Proto, r.ProtoMinor = "HTTP/1.0", 0 }, false},
		{"no Upgrade", func(r *http.Request) { r.Header.Del("Upgrade") }, false},
		{"another Upgrade", func(r *http.Request) { r.Header.Set("Upgrade", "h2c") }, false},
		{"no Connection", func(r *http.Request) { r.Header.Del("Connection") }, false},
		{"Connection without upgrade", func(r *http.Request) { r.Header.Set("Connection", "keep-alive") }, false},
		{"no version", func(r *http.Request) { r.Header.Del("Sec-WebSocket-Version") }, false},
		{"version 8", func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "8") }, false},
		{"no key", func(r *http.Request) { r.Header.Del("Sec-WebSocket-Key") }, false},
		{"empty key", func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "") }, false},
		{"key not base64", func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "not base64 at all!!!!!!!") }, false},
		{"key of 5 bytes", func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "c2hvcnQ=") }, false},
		{"two keys", func(r *http.Request) { r.Header.Add("Sec-WebSocket-Key", sampleKey) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := handshake()
			tc.edit(r)
			before := r.Header.Clone()
			if err := CheckHandshake(r); (err == nil) != tc.ok {
				t.Fatalf("CheckHandshake = %v, want ok %v", err, tc.ok)
			}
			if !reflect.DeepEqual(r.Header, before) {
				t.Errorf("CheckHandshake changed the headers to %v", r.Header)
			}
			if tc.ok {
				return
			}
			// The nil Hijacker panics if Upgrade gets as far as calling it.
			w := hijackSpy{ResponseRecorder: httptest.NewRecorder()}
			if _, err := Upgrade(w, r); err == nil {
				t.Error("Upgrade took it")
			}
		})
	}
}
