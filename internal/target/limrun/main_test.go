package limrun

import (
	"errors"
	"net/http"
	"os"
	"testing"
)

type noNetwork struct{}

// RoundTrip lets loopback servers through (httptest) and refuses every other
// host.
func (noNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return http.DefaultTransport.RoundTrip(r)
	}
	return nil, errors.New("limrun tests make no network calls")
}

// TestMain keeps every test off the network: the iOS keepAlive loop and the
// stream dialer would otherwise reach real Limrun hosts from a test that
// leaves the dialer at its default.
func TestMain(m *testing.M) {
	dialTransport = noNetwork{}
	os.Exit(m.Run())
}
