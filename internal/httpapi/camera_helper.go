package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/bmcreations/loupe/internal/camfeed"
)

// CameraHelperRequest is POST /api/camera/helper's body: where Handset's
// loupe-camfeed is.
type CameraHelperRequest struct {
	Path string `json:"path"`
}

// CameraHelperResponse is POST /api/camera/helper's answer, and DELETE's: the
// helper loupe will start for the next camera feed, empty when none is
// registered.
type CameraHelperResponse struct {
	OK   bool   `json:"ok"`
	Path string `json:"path,omitempty"`
}

// registerCameraHelper and unregisterCameraHelper are vars so a test can see
// whether a refused request reached them.
var (
	registerCameraHelper   = camfeed.Register
	unregisterCameraHelper = camfeed.Unregister
)

// errCameraHelperBearer is the refusal for any credential but loupe's own
// token as a Bearer.
const errCameraHelperBearer = "the camera helper is set only with loupe's own token as Authorization: Bearer: not a session, a cookie, ?token= or a share, and never on a loupe run with -no-auth"

// handleCameraHelper registers Handset's loupe-camfeed, POST
// /api/camera/helper {"path": …}, or forgets it, DELETE. Handset posts it each
// time it connects, since a loupe outside Handset.app has no helper beside
// it. loupe checks the file and its signature (identifier
// dev.bmcreations.loupe.camfeed, Handset's team) before taking it, and again
// before each start.
//
// Both methods take loupe's own token as a Bearer and nothing else. The
// helper is a program loupe runs, so the route asks for the credential only
// the user's own processes can read from loupe's token file: a paired
// session, the cookie a browser attaches on its own, ?token= and a share are
// refused even though they reach the rest of the API. A loupe run with
// -no-auth has no token to present, so it refuses both methods.
//
// DELETE forgets the registration, so no later start runs that helper. It
// does not stop a helper already running: that one exits on the feed's idle
// timeout, which waits while a still is held until the feed is stopped.
func (s *Server) handleCameraHelper(w http.ResponseWriter, r *http.Request) {
	// The Authorization header itself, not credOf: the master cookie,
	// ?token= and -no-auth all arrive as the master credential.
	if s.token == "" || !s.tokenMatches(bearer(r)) {
		s.trace.Record(map[string]any{"kind": "agent", "action": "camera-helper", "method": r.Method, "outcome": "refused-credential", "ua": r.UserAgent()})
		writeJSON(w, http.StatusForbidden, ErrorResponse{Error: errCameraHelperBearer})
		return
	}
	if r.Method == http.MethodDelete {
		unregisterCameraHelper()
		s.trace.Record(map[string]any{"kind": "agent", "action": "camera-helper", "method": r.Method, "outcome": "unregistered", "ua": r.UserAgent()})
		writeJSON(w, http.StatusOK, CameraHelperResponse{OK: true})
		return
	}
	var req CameraHelperRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Path == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: `body must be {"path": "<absolute path to loupe-camfeed>"}`})
		return
	}
	if err := registerCameraHelper(req.Path); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, camfeed.ErrHelperSignature) {
			status = http.StatusUnprocessableEntity
		}
		s.trace.Record(map[string]any{"kind": "agent", "action": "camera-helper", "method": r.Method, "outcome": "refused", "ua": r.UserAgent()})
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
		return
	}
	s.trace.Record(map[string]any{"kind": "agent", "action": "camera-helper", "method": r.Method, "outcome": "registered", "ua": r.UserAgent()})
	writeJSON(w, http.StatusOK, CameraHelperResponse{OK: true, Path: req.Path})
}
