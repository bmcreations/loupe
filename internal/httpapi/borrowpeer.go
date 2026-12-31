package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/bmcreations/loupe/internal/peer"
	"github.com/bmcreations/loupe/internal/target"
)

// Only an explicit server starts a remote job. Prefix its id as well as its
// target so polls and returns need neither a hub-side registry nor a current
// picker row (a queued create has no target yet).
func (s *Server) forwardBorrow(w http.ResponseWriter, r *http.Request, q BorrowRequest, ret ReturnRequest) bool {
	server := q.Server
	query := url.Values{}
	bad := func() bool {
		writeJSON(w, 400, ErrorResponse{Error: "choose one named peer and a matching id or target"})
		return true
	}
	var body []byte
	switch {
	case r.Method == "GET":
		server = r.URL.Query().Get("server")
		id := r.URL.Query().Get("id")
		if prefix, local, ok := strings.Cut(id, "/"); ok {
			if prefix == "" || local == "" || server != "" && server != prefix {
				return bad()
			}
			server, id = prefix, local
		}
		if server == "" {
			return false
		}
		if id != "" {
			if !localJobID(id) {
				return bad()
			}
			query.Set("id", id)
		}
	case r.URL.Path == "/api/return":
		prefix, local, ok := strings.Cut(cmpOr(ret.ID, ret.Target), "/")
		if !ok {
			return false
		}
		server = prefix
		if ret.ID != "" {
			if !localJobID(local) {
				return bad()
			}
			ret.ID = local
		} else {
			if !localBorrowID(local) {
				return bad()
			}
			ret.Target = local
		}
		body, _ = json.Marshal(ret)
	default:
		if server == "" {
			return false
		}
		q.Server = ""
		if q.Target != "" {
			q.Target = strings.TrimPrefix(q.Target, server+"/")
			if !localBorrowID(q.Target) {
				return bad()
			}
		}
		body, _ = json.Marshal(q)
	}
	if r.Header.Get(HeaderPeerHop) != "" {
		writeJSON(w, http.StatusLoopDetected, ErrorResponse{Error: "peer forwarding loop detected"})
		return true
	}
	if peer.ValidName(server) != nil || strings.EqualFold(server, "any") {
		return bad()
	}
	if s.peers == nil {
		writeOwnerError(w, target.ErrPeerDown)
		return true
	}
	if wait := r.URL.Query().Get("wait"); wait != "" && r.URL.Path == "/api/borrow" {
		query.Set("wait", wait)
	}
	path := r.URL.Path
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	s.callBorrowOwner(w, r, server, path, body, r.Method == "GET" && query.Get("id") == "")
	return true
}

func localJobID(id string) bool {
	return strings.HasPrefix(id, "bor_") && len(id) > 4 && !strings.Contains(id, "/")
}

func (s *Server) callBorrowOwner(w http.ResponseWriter, r *http.Request, server, path string, body []byte, list bool) {
	header := peerForwardHeaders(target.PeerAs{Agent: agentName(r.Header.Get(HeaderAgent)), Session: agentName(r.Header.Get(HeaderSession))})
	header.Set("Content-Type", "application/json")
	ctx, cancel := context.WithTimeout(r.Context(), peerCallTimeout)
	defer cancel()
	ver, err := callPeer(ctx, s.peers, server, target.PeerRequest{Method: "GET", Path: "/api/version", Header: header})
	var v VersionResponse
	var pe *target.PeerError
	if err != nil && !errors.As(err, &pe) {
		if !writeOwnerError(w, err) {
			writePeerError(w, err)
		}
		return
	}
	if err != nil || ver.Status != 200 || json.Unmarshal(ver.Body, &v) != nil || !slices.Contains(v.Capabilities, capBorrow) {
		writeJSON(w, 501, ErrorResponse{Error: "peer does not support borrowing: update loupe there"})
		return
	}
	rep, err := callPeer(ctx, s.peers, server, target.PeerRequest{Method: r.Method, Path: path, Header: header, Body: body})
	if err != nil {
		// A failed delete returns the job, including its ids, for polling.
		var job BorrowInfo
		if !errors.As(err, &pe) || pe.Status != 502 || json.Unmarshal(pe.Body, &job) != nil || job.Code != "cleanupPending" {
			if !writeOwnerError(w, err) {
				writePeerError(w, err)
			}
			return
		}
		rep = &target.PeerResponse{Status: pe.Status, Body: pe.Body}
	}

	jobs := make([]BorrowInfo, 1)
	if list {
		err = json.Unmarshal(rep.Body, &jobs)
	} else {
		err = json.Unmarshal(rep.Body, &jobs[0])
	}
	for i := range jobs {
		b := &jobs[i]
		if !localJobID(b.ID) || b.Target != "" && !localBorrowID(b.Target) {
			err = errors.New("invalid peer borrow")
			break
		}
		b.ID = peerRowID(server, b.ID)
		if b.Target != "" {
			b.Target = peerRowID(server, b.Target)
		}
	}
	if err != nil {
		writeJSON(w, 502, ErrorResponse{Error: "invalid borrow response from peer"})
		return
	}
	if list {
		writeJSON(w, rep.Status, jobs)
	} else {
		if jobs[0].State == "ready" || jobs[0].State == "returned" {
			s.peers.PollNow(server)
		}
		writeJSON(w, rep.Status, jobs[0])
	}
}
