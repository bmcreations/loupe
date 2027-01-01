package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

type AppClearRequest struct {
	Confirm string `json:"confirm"`
}
type AppClearResponse struct {
	NotCleared []string `json:"notCleared"`
}
type PrivacyRequest struct {
	Package string `json:"package"`
	Service string `json:"service"`
	Action  string `json:"action"`
}
type PrivacyResponse struct {
	MayHaveTerminated bool     `json:"mayHaveTerminated"`
	NotRestored       []string `json:"notRestored"`
}

func appRequest(w http.ResponseWriter, r *http.Request, body any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSettingsBody))
	d.DisallowUnknownFields()
	if d.Decode(body) != nil || d.Decode(new(any)) != io.EOF || len(r.URL.Query()["target"]) != 1 {
		writeJSON(w, 400, ErrorResponse{Error: "expected one target and one JSON object"})
		return false
	}
	return true
}

func refuseAppTarget(w http.ResponseWriter, t target.Target) {
	switch t.(type) {
	case *ios.Device, *android.Device:
		writeJSON(w, 403, ErrorResponse{Code: "physicalDevice", Error: "physical devices are not supported"})
	default:
		writeJSON(w, 501, ErrorResponse{Code: "notSupported", Error: "unsupported target"})
	}
}

// A stale in-memory claim must not authorize erasure if the shared
// file became unreadable. Require the same lease in both places.
func (b *claimBook) appOwner(id, key string) (time.Time, bool) {
	since, held := b.heldSince(id, key)
	if !held {
		return time.Time{}, false
	}
	if f := b.fileFor(id); f != nil {
		var disk claimData
		if err := readJSONFile(f.path, &disk); err != nil {
			return time.Time{}, false
		}
		for _, c := range disk.Claims {
			if c.Target == id && callerKey(c.Agent, c.Session) == key && c.Since.Equal(since) {
				return since, true
			}
		}
		return time.Time{}, false
	}
	return since, true
}

// Serialize with release, restore and shutdown. Arbitration alone also
// allows unclaimed devices. These mutations need a live owner.
func (s *Server) appMutation(w http.ResponseWriter, r *http.Request, id, action string, run func(context.Context, string, time.Time) (any, error)) {
	unlock, err := s.restores.lock(id)
	if err != nil {
		writeJSON(w, 503, ErrorResponse{Error: err.Error()})
		return
	}
	defer unlock()
	c := s.inputCaller(r, id)
	if !s.arbitrate(w, r, id, action, c) {
		return
	}
	key := callerKey(c.agent, c.session)
	since, held := s.claims.appOwner(id, key)
	if !held || c.person || c.viewer != 0 {
		writeJSON(w, 409, ErrorResponse{Code: "claimRequired", Error: "claim this target first"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	res, err := run(ctx, key, since)
	s.traceInput(r, id, action, c, err)
	if err != nil {
		writeJSON(w, 502, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleAppClear(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	var clear func(context.Context, string) error
	pkg := r.URL.Query().Get("package")
	var valid bool
	res := AppClearResponse{NotCleared: []string{}}
	switch d := t.(type) {
	case *ios.Simulator:
		valid, clear = ios.ValidBundleID(pkg), d.ClearAppData
		res.NotCleared = []string{"keychain", "appGroups"}
	case *android.Emulator:
		valid, clear = android.ValidPackageName(pkg), d.ClearAppData
	default:
		refuseAppTarget(w, t)
		return
	}
	var req AppClearRequest
	if !appRequest(w, r, &req) {
		return
	}
	if !valid || len(r.URL.Query()["package"]) != 1 || req.Confirm != pkg {
		writeJSON(w, 400, ErrorResponse{Error: "confirm must exactly match one valid package"})
		return
	}
	s.appMutation(w, r, t.ID(), "app-clear", func(ctx context.Context, _ string, _ time.Time) (any, error) {
		return res, clear(ctx, pkg)
	})
}

func (s *Server) handlePrivacy(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	sim, ok := t.(*ios.Simulator)
	if !ok {
		refuseAppTarget(w, t)
		return
	}
	var req PrivacyRequest
	if !appRequest(w, r, &req) {
		return
	}
	if err := ios.CheckPrivacy(req.Package, req.Service, req.Action); err != nil {
		writeJSON(w, 400, ErrorResponse{Error: err.Error()})
		return
	}
	s.appMutation(w, r, t.ID(), "privacy", func(ctx context.Context, key string, since time.Time) (any, error) {
		return s.changePrivacy(ctx, sim, t.ID(), key, since, req)
	})
}

type privacyDevice interface {
	PrivacyState(context.Context, string, string) (string, error)
	SetPrivacy(context.Context, string, string, string) error
}

const privacyPrefix = "privacy."

func (s *Server) changePrivacy(ctx context.Context, d privacyDevice, id, key string, since time.Time, req PrivacyRequest) (PrivacyResponse, error) {
	res := PrivacyResponse{MayHaveTerminated: true, NotRestored: []string{}}
	e, err := s.settleSettingsLocked(id, false)
	var pending pendingSettings
	if err != nil && !errors.As(err, &pending) {
		return res, err
	}
	e.Holder, e.Since, e.Updated = key, since, time.Now()
	e.Rows = maps.Clone(e.Rows)
	if e.Rows == nil {
		e.Rows = map[string]settingsRow{}
	}
	previous := maps.Clone(e.Rows)
	services := ios.PrivacyKeys(req.Service)
	for _, service := range services {
		before, err := d.PrivacyState(ctx, req.Package, service)
		if err != nil {
			return res, err
		}
		sid := privacyPrefix + service
		k := rowKey(sid, req.Package)
		row, found := e.Rows[k]
		if !found || row.Last != before {
			row = settingsRow{ID: sid, Package: req.Package, Before: before}
		}
		row.Last = req.Action
		if req.Service == "contacts-limited" && req.Action == "grant" {
			row.Last = "limited"
		}
		if service == "location" {
			row.Last = "reset"
			res.NotRestored = append(res.NotRestored, service)
		}
		e.Rows[k] = row
	}
	if since, ok := s.claims.appOwner(id, e.Holder); !ok || !since.Equal(e.Since) {
		return res, errors.New("claim ended")
	}
	if err := s.restores.store(id, e); err != nil {
		return res, err
	}
	// Limit reset all to the decisions we saved. A blanket TCC reset
	// could also remove grants outside simctl's service list.
	for i, service := range services {
		if req.Service != "all" {
			service = req.Service
		}
		if err := d.SetPrivacy(ctx, req.Package, service, req.Action); err != nil {
			// A failed second write must not orphan a grant from the first.
			// Keep any change that actually landed, even after a timeout.
			check, cancel := context.WithTimeout(context.WithoutCancel(ctx), settingsRestoreTimeout)
			defer cancel()
			for j, name := range services[i:] {
				k := rowKey(privacyPrefix+name, req.Package)
				if j == 0 {
					state, readErr := d.PrivacyState(check, req.Package, name)
					if readErr != nil || state == e.Rows[k].Last {
						continue
					}
				}
				delete(e.Rows, k)
				if prior, ok := previous[k]; ok {
					e.Rows[k] = prior
				}
			}
			return res, errors.Join(err, s.restores.store(id, e))
		}
	}
	return res, nil
}

func restorePrivacy(ctx context.Context, d privacyDevice, row settingsRow) (bool, error) {
	service := strings.TrimPrefix(row.ID, privacyPrefix)
	before, ok := row.Before.(string)
	if !ok || service == "all" || ios.CheckPrivacy(row.Package, service, "reset") != nil {
		return false, target.ErrInvalidSetting
	}
	current, err := d.PrivacyState(ctx, row.Package, service)
	if errors.Is(err, ios.ErrUnsupportedPrivacyDecision) {
		// Loupe could not have written this decision. Keep the later edit.
		return false, nil
	}
	if err != nil || current != row.Last {
		return false, err
	}
	if before == "limited" && service == "contacts" {
		service, before = "contacts-limited", "grant"
	}
	return true, d.SetPrivacy(ctx, row.Package, service, before)
}
