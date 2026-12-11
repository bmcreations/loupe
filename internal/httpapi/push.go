package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// maxPushBytes is the limit simctl states for a payload and APNs sets for a
// regular remote notification.
const maxPushBytes = 4096

// pushTimeout covers the app probe and `simctl push`.
const pushTimeout = 10 * time.Second

// PushResponse is what POST /api/push answers on success. Bytes is the body
// length received. OK means simctl exited 0, not that a banner appeared.
type PushResponse struct {
	Target  string `json:"target"`
	OK      bool   `json:"ok"`
	Package string `json:"package"`
	Bytes   int    `json:"bytes"`
	TookMs  int64  `json:"tookMs"`
}

// handlePush delivers the request body, an APNs payload, to the app
// ?package= on an iOS simulator, as `xcrun simctl push` does. The body goes
// to simctl byte for byte. It is input, so it is claimed and held like a
// tap, and an X-Loupe-Viewer header makes it a person's.
//
// The trace names the package, the size and the outcome. The payload, the
// decoder's errors and simctl's output are never traced or logged: any of
// them can quote the payload. The query is read from the URL only, because
// parsing a form would consume a body sent as application/x-www-form-urlencoded.
func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	// Each refusal that no retry can change comes before arbitration, so a
	// hold never hides it.
	p, ok := t.(target.Pusher)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q cannot receive a push; only an iOS simulator can", t.ID()),
			Code:  ErrCodeUnsupported,
		})
		return
	}
	bad := func(msg string) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: msg})
	}
	bundle := r.URL.Query().Get("package")
	if bundle == "" {
		bad("missing ?package=, the app's bundle ID such as com.example.app")
		return
	}
	if !ios.ValidBundleID(bundle) {
		bad(fmt.Sprintf("?package= must be a bundle ID such as com.example.app, got %q", bundle))
		return
	}
	tooLarge := func() {
		writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{Error: fmt.Sprintf("payload is over %d bytes", maxPushBytes)})
	}
	if r.ContentLength > maxPushBytes {
		tooLarge()
		return
	}
	s.awake.Touch(agentAwake)

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPushBytes))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			tooLarge()
			return
		}
		bad("could not read the payload")
		return
	}
	if len(body) == 0 {
		bad("empty body; send the APNs payload as JSON")
		return
	}
	// The decoder's own errors quote the payload, so each failure gets a
	// fixed string.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		bad("payload is not a JSON object")
		return
	}
	if aps := bytes.TrimSpace(top["aps"]); len(aps) == 0 || aps[0] != '{' {
		bad(`payload has no "aps" object`)
		return
	}

	c := s.inputCaller(r, t.ID())
	if !s.arbitrate(w, r, t.ID(), "push", c) {
		return
	}
	acted := false
	defer func() {
		if !acted {
			s.agentFailed(t.ID(), "push", c)
		}
	}()
	trace := func(outcome string) {
		// err is nil on purpose: traceInputWith writes err.Error() into the
		// record, and simctl's can quote the payload.
		s.traceInputWith(r, t.ID(), "push", c, nil, map[string]any{
			"package": bundle, "bytes": len(body), "outcome": outcome,
			"tookMs": time.Since(began).Milliseconds(),
		})
	}

	ctx, cancel := context.WithTimeout(r.Context(), pushTimeout)
	defer cancel()
	err = p.Push(ctx, bundle, body)
	switch {
	case errors.Is(err, target.ErrAppNotInstalled):
		trace("notInstalled")
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error(), Code: ErrCodeNotInstalled})
		return
	case errors.Is(err, context.DeadlineExceeded):
		trace("timeout")
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: fmt.Sprintf("%stimed out after %s", strings.TrimSuffix(err.Error(), context.DeadlineExceeded.Error()), pushTimeout)})
		return
	case err != nil:
		trace("error")
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	trace("ok")
	acted = true
	s.agentActed(t.ID(), "push", c)
	writeJSON(w, http.StatusOK, PushResponse{Target: t.ID(), OK: true, Package: bundle, Bytes: len(body), TookMs: time.Since(began).Milliseconds()})
}
