package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// GET /api/settings on a frozen simulator that will not thaw answers 502,
// not 200 with every row unsupported for a reason the caller cannot act on.
func TestSettingsOnASimulatorThatCannotThawAnswers502(t *testing.T) {
	m := NewManager(target.Options{})
	sim := bootedSim(t, m, "SIM-SETTINGS-STUCK")
	s := &Server{mgr: m, claims: newClaimBook(nil)}
	marker := freezeFile(t, "SIM-SETTINGS-STUCK", ".frozen")
	for _, f := range []string{psFail, marker} {
		if err := os.WriteFile(f, []byte(`{"root":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		os.Remove(psFail)
		os.Remove(marker)
	})

	w := httptest.NewRecorder()
	s.handleSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings?target="+sim.ID(), nil))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("settings on a stuck simulator: %d %s, want 502", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), ios.ErrNotThawed.Error()) {
		t.Errorf("body %s does not say the simulator did not thaw", w.Body.String())
	}
}
