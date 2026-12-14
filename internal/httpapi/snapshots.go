package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// snapshotTimeout bounds one snapshot save or load (including iOS simulator
// stop/clone/reboot or Android emulator console save/load + stream reopen).
const snapshotTimeout = 90 * time.Second

// SnapshotsResponse is GET /api/snapshots's 200.
type SnapshotsResponse struct {
	Target       string                `json:"target"`
	Kind         string                `json:"kind"`
	MaxSnapshots int                   `json:"maxSnapshots"`
	TotalBytes   int64                 `json:"totalBytes"`
	Snapshots    []target.SnapshotInfo `json:"snapshots"`
}

// SnapshotSaveRequest is POST /api/snapshots's body.
type SnapshotSaveRequest struct {
	Name string `json:"name"`
	// App (optional, iOS Simulator only) snapshots only this bundle ID's Data
	// container via APFS CoW without shutting down or rebooting the simulator.
	App string `json:"app,omitempty"`
}

// SnapshotSaveResponse is POST /api/snapshots's 201.
type SnapshotSaveResponse struct {
	Target            string              `json:"target"`
	Snapshot          target.SnapshotInfo `json:"snapshot"`
	Evicted           []string            `json:"evicted,omitempty"`
	TookMs            int64               `json:"tookMs"`
	StreamReconnected bool                `json:"streamReconnected,omitempty"`
}

// SnapshotLoadResponse is POST /api/snapshots/{name}/load's 200.
type SnapshotLoadResponse struct {
	Target            string `json:"target"`
	Name              string `json:"name"`
	TookMs            int64  `json:"tookMs"`
	StreamReconnected bool   `json:"streamReconnected,omitempty"`
}

// handleSnapshots serves GET /api/snapshots?target= and POST /api/snapshots?target=.
func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	sn, ok := t.(target.Snapshotter)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{
			Error: fmt.Sprintf("%s does not support snapshots", t.ID()),
			Code:  ErrCodeNotSupported,
		})
		return
	}
	id := t.ID()

	if r.Method == http.MethodGet {
		list, err := sn.ListSnapshots(r.Context())
		if err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
			return
		}
		if list == nil {
			list = []target.SnapshotInfo{}
		}
		var total int64
		for _, item := range list {
			total += item.SizeBytes
		}
		writeJSON(w, http.StatusOK, SnapshotsResponse{
			Target:       id,
			Kind:         sn.SnapshotKind(),
			MaxSnapshots: sn.MaxSnapshots(),
			TotalBytes:   total,
			Snapshots:    list,
		})
		return
	}

	// POST /api/snapshots?target=
	var req SnapshotSaveRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid json body"})
		return
	}
	if err := target.ValidateSnapshotName(req.Name); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}

	c := s.inputCaller(r, id)
	if !s.arbitrate(w, r, id, "snapshotSave", c) {
		return
	}
	if s.recordings != nil {
		if m, busy := s.recordings.ActiveFor(id); busy && sn.SnapshotKind() == target.SnapshotKindDevice && req.App == "" {
			writeJSON(w, http.StatusConflict, ErrorResponse{
				Error: fmt.Sprintf("target %q is already recording as %s", id, m.ID),
				Code:  ErrCodeRecording,
				ID:    m.ID,
			})
			return
		}
	}

	began := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), snapshotTimeout)
	defer cancel()

	var res target.SnapshotSaveResult
	var err error
	reconnected := false
	saveOpts := target.SnapshotSaveOptions{App: req.App}

	// On iOS simulators, full-device SaveSnapshot stops and reboots a booted
	// simulator, so wrap in ResetStream if a live session is open. App-scoped
	// saves (req.App != "") and Android AVD VM saves leave the live stream intact.
	if sess, active := s.mgr.Session(id); active && sn.SnapshotKind() == target.SnapshotKindDevice && req.App == "" {
		err = sess.ResetStream(ctx, func(fnCtx context.Context) error {
			var saveErr error
			res, saveErr = sn.SaveSnapshot(fnCtx, req.Name, saveOpts)
			return saveErr
		})
		reconnected = err == nil
	} else {
		res, err = sn.SaveSnapshot(ctx, req.Name, saveOpts)
	}

	took := time.Since(began).Milliseconds()
	s.traceInputWith(r, id, "snapshotSave", c, err, map[string]any{
		"snapshot": req.Name, "kind": sn.SnapshotKind(), "tookMs": took, "reconnected": reconnected,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, SnapshotSaveResponse{
		Target:            id,
		Snapshot:          res.Snapshot,
		Evicted:           res.Evicted,
		TookMs:            took,
		StreamReconnected: reconnected,
	})
}

// handleSnapshotItem serves:
//   - POST /api/snapshots/{name}/load?target=
//   - DELETE /api/snapshots/{name}?target=
func (s *Server) handleSnapshotItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/snapshots/")
	if rest == "" {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "snapshot name required"})
		return
	}
	var rawName, action string
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rawName = rest[:i]
		action = rest[i+1:]
	} else {
		rawName = rest
	}
	name, err := url.PathUnescape(rawName)
	if err != nil || target.ValidateSnapshotName(name) != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("invalid snapshot name %q", rawName)})
		return
	}

	switch {
	case r.Method == http.MethodPost && action == "load":
		s.handleSnapshotLoad(w, r, name)
	case r.Method == http.MethodDelete && action == "":
		s.handleSnapshotDelete(w, r, name)
	default:
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "unknown snapshot route"})
	}
}

func (s *Server) handleSnapshotLoad(w http.ResponseWriter, r *http.Request, name string) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	sn, ok := t.(target.Snapshotter)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{
			Error: fmt.Sprintf("%s does not support snapshots", t.ID()),
			Code:  ErrCodeNotSupported,
		})
		return
	}
	id := t.ID()
	c := s.inputCaller(r, id)
	if !s.arbitrate(w, r, id, "snapshotLoad", c) {
		return
	}
	needsReset := sn.NeedsStreamReset(r.Context(), name)
	if s.recordings != nil && needsReset {
		if m, busy := s.recordings.ActiveFor(id); busy {
			writeJSON(w, http.StatusConflict, ErrorResponse{
				Error: fmt.Sprintf("target %q is already recording as %s", id, m.ID),
				Code:  ErrCodeRecording,
				ID:    m.ID,
			})
			return
		}
	}

	began := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), snapshotTimeout)
	defer cancel()

	var err error
	reconnected := false
	if sess, active := s.mgr.Session(id); active && needsReset {
		err = sess.ResetStream(ctx, func(fnCtx context.Context) error {
			return sn.LoadSnapshot(fnCtx, name)
		})
		reconnected = err == nil
	} else {
		err = sn.LoadSnapshot(ctx, name)
	}

	took := time.Since(began).Milliseconds()
	s.traceInputWith(r, id, "snapshotLoad", c, err, map[string]any{
		"snapshot": name, "kind": sn.SnapshotKind(), "tookMs": took, "reconnected": reconnected,
	})
	if err != nil {
		if errors.Is(err, target.ErrSnapshotNotFound) {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, SnapshotLoadResponse{
		Target:            id,
		Name:              name,
		TookMs:            took,
		StreamReconnected: reconnected,
	})
}

func (s *Server) handleSnapshotDelete(w http.ResponseWriter, r *http.Request, name string) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	sn, ok := t.(target.Snapshotter)
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, ErrorResponse{
			Error: fmt.Sprintf("%s does not support snapshots", t.ID()),
			Code:  ErrCodeNotSupported,
		})
		return
	}
	id := t.ID()
	c := s.inputCaller(r, id)
	if !s.arbitrate(w, r, id, "snapshotDelete", c) {
		return
	}

	began := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	err := sn.DeleteSnapshot(ctx, name)
	s.traceInputWith(r, id, "snapshotDelete", c, err, map[string]any{
		"snapshot": name, "kind": sn.SnapshotKind(), "tookMs": time.Since(began).Milliseconds(),
	})
	if err != nil {
		if errors.Is(err, target.ErrSnapshotNotFound) {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
