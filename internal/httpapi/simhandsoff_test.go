package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// A hands-off mark on one server reaches a second server's next pass at
// once, not at the next hold stamp: the route stamps the shared idle clock
// before it answers. The two managers share only the freeze directory, as
// two servers on one Mac do.
func TestHandsOffReachesAnotherServerBeforeItAnswers(t *testing.T) {
	frozen, _, _ := passActions(t)
	const udid = "SIM-HANDSOFF-PEER"
	mA, mB := NewManager(target.Options{}), NewManager(target.Options{})
	simA := bootedSim(t, mA, udid)
	bootedSim(t, mB, udid)
	idleSince(t, udid, 10*time.Minute)
	mA.SetSimulatorPause(5 * time.Minute)
	t.Cleanup(func() { mA.SetSimulatorPause(0) })
	// Keep the periodic stamp out of the way: only the route may stamp.
	old := simHoldStampEvery
	simHoldStampEvery = time.Hour
	t.Cleanup(func() { simHoldStampEvery = old })

	sB := &Server{mgr: mB, claims: newClaimBook(nil)}
	w := httptest.NewRecorder()
	sB.handleHandsOff(w, httptest.NewRequest(http.MethodPost, "/api/devices/handsoff?target="+simA.ID()+"&on=1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("hands-off: %d %s", w.Code, w.Body.String())
	}

	mA.pauseIdleSimulators(context.Background())
	if got := frozen(); len(got) != 0 {
		t.Errorf("the other server froze %v after the hands-off mark answered", got)
	}
}
