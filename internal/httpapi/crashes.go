package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

const (
	defaultCrashLimit = 20
	maxCrashLimit     = 200
)

// CrashList is GET /api/crashes's answer. Warning is set when the device
// log could not be read: the crash reports are listed and the JS and Dart
// errors are not.
type CrashList struct {
	Target  string               `json:"target"`
	Crashes []target.CrashReport `json:"crashes"`
	Warning string               `json:"warning,omitempty"`
}

// crashQuery reads GET /api/crashes's parameters. since is parsed as
// /api/logcat's is.
func crashQuery(r *http.Request, now time.Time) (target.CrashQuery, error) {
	q := target.CrashQuery{Limit: defaultCrashLimit}
	v := r.URL.Query()
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxCrashLimit {
			return q, fmt.Errorf("limit %q: want 1 to %d", s, maxCrashLimit)
		}
		q.Limit = n
	}
	if s := v.Get("since"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			q.Since = now.Add(-d)
		} else if at, err := time.Parse(time.RFC3339Nano, s); err == nil {
			q.Since = at
		} else {
			return q, fmt.Errorf("since %q: want a duration such as 5m or an RFC 3339 time", s)
		}
	}
	return q, nil
}

// handleCrashes lists the target's crash reports, newest first: the last
// ?limit= of them (20 by default), or those since ?since=. A row is a
// summary; /api/crashes/{id} is the report itself. Reads are not
// arbitrated, and nothing of a report reaches the trace.
func (s *Server) handleCrashes(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		s.peerCrashes(w, r, pt)
		return
	}
	c, ok := t.(target.Crasher)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q has no crash reports", t.ID()),
		})
		return
	}
	q, err := crashQuery(r, time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	start := time.Now()
	list, err := c.Crashes(r.Context(), q)
	fields := map[string]any{"count": len(list), "tookMs": time.Since(start).Milliseconds()}
	var warning string
	if skipped := (*target.LogSkippedError)(nil); errors.As(err, &skipped) {
		warning, err = skipped.Error(), nil
		fields["warning"] = warning
	}
	s.traceInputWith(r, t.ID(), "crashes", inputCaller{}, err, fields)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	if list == nil {
		list = []target.CrashReport{}
	}
	writeJSON(w, http.StatusOK, CrashList{Target: t.ID(), Crashes: list, Warning: warning})
}

// handleCrash serves /api/crashes/{id}: the report as it was written. An
// .ips is two JSON documents, a header line and the body, so it goes out
// as text. A report of another target's process is 404 like a missing
// one, since the reports of every simulator and of the Mac share one
// directory.
func (s *Server) handleCrash(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/crashes/")
	if !target.ValidCrashID(id) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("%q is not a crash id", id)})
		return
	}
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	if pt, isPeer := t.(*target.PeerTarget); isPeer {
		s.peerCrash(w, r, pt, id)
		return
	}
	c, ok := t.(target.Crasher)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, ErrorResponse{
			Error: fmt.Sprintf("target %q has no crash reports", t.ID()),
		})
		return
	}
	raw, err := c.Crash(r.Context(), id)
	s.traceAgent(r, t.ID(), "crash", err)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, target.ErrCrashNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.Write(raw)
}

func (s *Server) peerCrashes(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget) {
	q := r.URL.Query()
	q.Del("target")
	ctx, cancel := context.WithTimeout(s.peerReadCtx(r.Context(), r, pt), peerCallTimeout)
	defer cancel()
	start := time.Now()
	status, out, retry, err := pt.Forward(ctx, http.MethodGet, "/api/crashes", q, nil)
	if err != nil {
		s.traceInputWith(r, pt.ID(), "crashes", inputCaller{}, err, map[string]any{"tookMs": time.Since(start).Milliseconds()})
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if status != http.StatusOK {
		s.traceInputWith(r, pt.ID(), "crashes", inputCaller{}, fmt.Errorf("owner answered %d", status), map[string]any{"tookMs": time.Since(start).Milliseconds()})
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(pt.HubID(out))
		return
	}
	var list CrashList
	if err := json.Unmarshal(out, &list); err != nil {
		s.traceInputWith(r, pt.ID(), "crashes", inputCaller{}, err, map[string]any{"tookMs": time.Since(start).Milliseconds()})
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: fmt.Sprintf("peer %s answered /api/crashes with invalid JSON: %v", pt.Server(), err)})
		return
	}
	list.Target = pt.ID()
	if list.Crashes == nil {
		list.Crashes = []target.CrashReport{}
	}
	fields := map[string]any{"count": len(list.Crashes), "tookMs": time.Since(start).Milliseconds()}
	if list.Warning != "" {
		fields["warning"] = list.Warning
	}
	s.traceInputWith(r, pt.ID(), "crashes", inputCaller{}, nil, fields)
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) peerCrash(w http.ResponseWriter, r *http.Request, pt *target.PeerTarget, crashID string) {
	ctx, cancel := context.WithTimeout(r.Context(), peerCallTimeout)
	defer cancel()
	hdr := peerForwardHeaders(target.PeerAs{
		Agent:   agentName(r.Header.Get(HeaderAgent)),
		Session: agentName(r.Header.Get(HeaderSession)),
	})
	path := "/api/crashes/" + url.PathEscape(crashID) + "?target=" + url.QueryEscape(pt.OwnerID())
	resp, err := s.peerStream(ctx, pt, http.MethodGet, path, hdr, nil, 0)
	if err != nil {
		s.traceAgent(r, pt.ID(), "crash", err)
		if !writeOwnerError(w, err) {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		}
		return
	}
	if resp.StatusCode != http.StatusOK {
		s.traceAgent(r, pt.ID(), "crash", fmt.Errorf("owner answered %d", resp.StatusCode))
		writePeerStreamError(w, pt, resp)
		return
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		s.traceAgent(r, pt.ID(), "crash", rerr)
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: rerr.Error(), Code: ErrCodeServerDown})
		return
	}
	s.traceAgent(r, pt.ID(), "crash", nil)
	h := w.Header()
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain; charset=utf-8"
	}
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(raw)
}
