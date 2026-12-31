package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

type BorrowSpec struct {
	Platform string `json:"platform"`
	OS       string `json:"os,omitempty"`
	Device   string `json:"device,omitempty"`
}

type BorrowRequest struct {
	Target   string      `json:"target,omitempty"`
	Match    *BorrowSpec `json:"match,omitempty"`
	Create   *BorrowSpec `json:"create,omitempty"`
	Server   string      `json:"server,omitempty"`
	Snapshot string      `json:"snapshot,omitempty"`
	Link     string      `json:"link,omitempty"`
}

type ReturnRequest struct {
	ID     string `json:"id,omitempty"`
	Target string `json:"target,omitempty"`
}

type BorrowInfo struct {
	ID          string   `json:"id"`
	State       string   `json:"state"`
	Target      string   `json:"target"`
	Disposable  bool     `json:"disposable"`
	Position    int      `json:"position,omitempty"`
	Slim        bool     `json:"slim"`
	Error       string   `json:"error,omitempty"`
	Code        string   `json:"code,omitempty"`
	Warning     string   `json:"warning,omitempty"`
	NotRestored []string `json:"notRestored"`
	Kept        []string `json:"kept"`
}

// Created is proof from a successful create, never inferred from a name.
// Since distinguishes the original lease from a new claim by the same session.
type borrowRow struct {
	BorrowInfo
	Request                              BorrowRequest
	Agent, Session, Via                  string
	Name, Created                        string
	Since, Deadline, Finished, RetryAt   time.Time
	Booted, Creating                     bool
	Attempts                             int
	Outcome, FailureCode, FailureMessage string
}

func (b borrowRow) live(s *Server) bool {
	since, ok := s.claims.heldSince(b.Target, callerKey(b.Agent, b.Session))
	return ok && since.Equal(b.Since)
}

func (s *Server) borrowPath() string {
	if s.claims == nil || s.claims.shared == nil {
		return ""
	}
	return filepath.Join(filepath.Dir(s.claims.shared.path), "borrows.json")
}

// Registry transactions are short. A separate job lock protects long operations
// across processes and is automatically released if a server dies.
func (s *Server) editBorrows(edit func(*[]borrowRow) bool) error {
	f := claimFile{path: s.borrowPath()}
	if f.path == "" {
		return errors.New("borrow requires a shared claims file")
	}
	unlock, err := f.lock(claimLockWait)
	if err != nil {
		return err
	}
	defer unlock()
	var rows []borrowRow
	if err := readJSONFile(f.path, &rows); err != nil {
		return err
	}
	if edit(&rows) {
		return writeJSONFile(f.path, rows)
	}
	return nil
}

func (s *Server) saveBorrow(b borrowRow) error {
	return s.editBorrows(func(rows *[]borrowRow) bool {
		for i, r := range *rows {
			if r.ID == b.ID {
				(*rows)[i] = b
				return true
			}
		}
		return false
	})
}

func (s *Server) borrowLock(id string, wait time.Duration) (func(), error) {
	if !strings.HasPrefix(id, "bor_") || filepath.Base(id) != id {
		return nil, errors.New("invalid borrow id")
	}
	return (&claimFile{path: s.borrowPath() + "." + id}).lock(wait)
}

func localBorrowID(id string) bool {
	return (strings.HasPrefix(id, "sim:") || strings.HasPrefix(id, "avd:")) && len(id) > 4 && !strings.ContainsAny(id[4:], "/\\:")
}

func (s *Server) validateBorrow(ctx context.Context, q *BorrowRequest) error {
	if !validLink(q.Link) || q.Snapshot != "" && target.ValidateSnapshotName(q.Snapshot) != nil {
		return errors.New("invalid link or snapshot name")
	}
	switch {
	case q.Target != "" && q.Create == nil && q.Match == nil && localBorrowID(q.Target):
		return nil
	case q.Target == "" && q.Create == nil && q.Match != nil && (q.Match.Platform == "android" || q.Match.Platform == "ios"):
		return nil
	case q.Target == "" && q.Create != nil && q.Match == nil:
		return s.resolveCreate(ctx, q.Create)
	}
	return errors.New("choose one local sim: or avd: target, match or create")
}

func (s *Server) handleBorrow(w http.ResponseWriter, r *http.Request) {
	agent, session := agentName(r.Header.Get(HeaderAgent)), agentName(r.Header.Get(HeaderSession))
	bad := func(msg string) { writeJSON(w, 400, ErrorResponse{Error: msg}) }
	if agent == "" || session == "" {
		bad("X-Loupe-Agent and X-Loupe-Session required")
		return
	}
	var q BorrowRequest
	var ret ReturnRequest
	var wait time.Duration
	var err error
	if r.URL.Path != "/api/return" {
		limit := claimWaitMax
		if r.Method == "GET" {
			limit = 25 * time.Second
		}
		wait, err = parseWait(r.URL.Query().Get("wait"), 0, limit)
		if err != nil {
			bad(err.Error())
			return
		}
	}
	if r.Method == "POST" {
		if r.URL.Query().Has("server") {
			bad("set server in the borrow body and use prefixed ids for return")
			return
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if r.URL.Path == "/api/return" {
			if dec.Decode(&ret) != nil || (ret.ID == "") == (ret.Target == "") {
				bad("return requires one id or target")
				return
			}
		} else if err := dec.Decode(&q); err != nil {
			bad(err.Error())
			return
		}
	}
	sc := credOf(r).scope()
	if sc != nil && !s.scopedBorrow(r, sc, &q, ret) {
		s.outsideScope(w, r, sc)
		return
	}
	if s.forwardBorrow(w, r, q, ret) {
		return
	}
	if s.borrowPath() == "" {
		writeJSON(w, 501, ErrorResponse{Error: "shared claims unavailable"})
		return
	}
	if r.URL.Path == "/api/return" {
		s.returnBorrow(w, ret, session, sc)
		return
	}
	if r.Method == "GET" {
		s.pollBorrows(w, r, session, wait)
		return
	}
	if err := s.validateBorrow(r.Context(), &q); err != nil {
		bad(err.Error())
		return
	}
	b := borrowRow{BorrowInfo: BorrowInfo{ID: "bor_" + rand.Text(), State: "queued", Disposable: q.Create != nil, Kept: []string{}, NotRestored: []string{}}, Agent: agent, Session: session, Via: s.claims.self, Request: q}
	if sc != nil {
		b.Via = scopedBorrowVia + b.Via
	}
	if wait > 0 {
		b.Deadline = time.Now().Add(wait)
	}
	if b.Disposable {
		var suffix [4]byte
		rand.Read(suffix[:])
		b.Name = fmt.Sprintf("loupe-borrow-%x", suffix)
	}
	err = s.editBorrows(func(rows *[]borrowRow) bool {
		b.Position = 1
		for _, other := range *rows {
			if other.State == "queued" {
				b.Position++
			}
		}
		*rows = append(*rows, b)
		return true
	})
	if err != nil {
		writeJSON(w, 500, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, 202, b.BorrowInfo)
	s.sweepBorrows()
}

func (s *Server) pollBorrows(w http.ResponseWriter, r *http.Request, session string, wait time.Duration) {
	id := r.URL.Query().Get("id")
	deadline := time.Now().Add(wait)
	var initial []BorrowInfo
	for {
		list := []BorrowInfo{}
		err := s.editBorrows(func(rows *[]borrowRow) bool {
			for _, b := range *rows {
				if b.belongsTo(session, credOf(r).scope()) && (id == "" || id == b.ID) {
					list = append(list, b.BorrowInfo)
				}
			}
			return false
		})
		if err != nil {
			writeJSON(w, 500, ErrorResponse{Error: err.Error()})
			return
		}
		if id != "" && len(list) == 0 {
			writeJSON(w, 404, ErrorResponse{Error: "unknown borrow"})
			return
		}
		if initial == nil {
			initial = list
		}
		done := id != "" && slices.Contains([]string{"failed", "ready", "expired", "returned"}, list[0].State)
		if done || time.Until(deadline) <= 0 || !reflect.DeepEqual(list, initial) {
			if id != "" {
				writeJSON(w, 200, list[0])
			} else {
				writeJSON(w, 200, list)
			}
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(min(time.Until(deadline), 200*time.Millisecond)):
		}
	}
}

// RunBorrows runs after device discovery is configured, including on restart.
func (s *Server) RunBorrows(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		s.sweepBorrows()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

const disposableLimit = 4

func (s *Server) sweepBorrows() {
	if s.borrowPath() == "" {
		return
	}
	if _, err := os.Stat(s.borrowPath()); os.IsNotExist(err) {
		return
	}
	type job struct {
		b      borrowRow
		unlock func()
		fresh  bool
	}
	var jobs []job
	err := s.editBorrows(func(rows *[]borrowRow) bool {
		old := len(*rows)
		*rows = slices.DeleteFunc(*rows, func(b borrowRow) bool {
			if b.Finished.IsZero() || time.Since(b.Finished) < 24*time.Hour {
				return false
			}
			if filepath.Base(b.ID) == b.ID {
				_ = os.Remove(s.borrowPath() + "." + b.ID + ".lock")
			}
			return true
		})
		dirty := len(*rows) != old
		used, position := 0, 0
		reserved := map[string]bool{}
		for _, b := range *rows {
			if b.Finished.IsZero() && b.State != "queued" {
				if b.Disposable {
					used++
				}
				reserved[b.Target] = true
			}
		}
		for i := range *rows {
			b := &(*rows)[i]
			if !b.Finished.IsZero() || b.Attempts >= 10 || time.Now().Before(b.RetryAt) {
				continue
			}
			if b.State == "creating" && !b.Creating && b.Created == "" && strings.TrimPrefix(b.Via, scopedBorrowVia) != s.claims.self {
				continue
			}
			if b.State == "ready" && b.live(s) {
				continue
			}
			if b.State == "queued" {
				position++
				if b.Position != position {
					b.Position = position
					dirty = true
				}
				if strings.TrimPrefix(b.Via, scopedBorrowVia) != s.claims.self && (b.Deadline.IsZero() || time.Now().Before(b.Deadline)) {
					continue
				}
			}
			fresh := b.State == "queued"
			unlock, err := s.borrowLock(b.ID, 0)
			if err != nil {
				continue
			}
			if b.State == "queued" {
				if _, ok := s.borrowScope(b); !ok {
					b.finish("expired", "scopeEnded", "borrow scope ended")
				} else if !b.Deadline.IsZero() && time.Now().After(b.Deadline) {
					b.finish("expired", "waitExpired", "borrow wait expired")
				} else if b.Disposable {
					if used >= disposableLimit {
						unlock()
						continue
					}
					b.State = "creating"
					used++
				} else if s.assignBorrow(b, reserved) {
					reserved[b.Target] = true
				} else if b.Deadline.IsZero() {
					b.finish("failed", "unavailable", "no matching device is free")
				} else {
					unlock()
					continue
				}
				position--
				b.Position = 0
				dirty = true
				if !b.Finished.IsZero() {
					unlock()
					continue
				}
			}
			jobs = append(jobs, job{*b, unlock, fresh})
		}
		return dirty
	})
	if err != nil {
		log.Printf("borrow sweep: %v", err)
	}
	for _, j := range jobs {
		if err != nil {
			if j.fresh && !j.b.Since.IsZero() {
				_, _, _, _ = s.claims.releaseSince(j.b.Target, j.b.Agent, j.b.Session, false, j.b.Since)
			}
			j.unlock()
			continue
		}
		s.borrowWork.Go(func() {
			defer j.unlock()
			if err := s.runBorrow(&j.b, j.fresh); err != nil {
				log.Printf("borrow %s: %v", j.b.ID, err)
			}
		})
	}
}

func (b *borrowRow) finish(state, code, msg string) {
	b.State, b.Code, b.Error, b.Finished = state, code, msg, time.Now()
}

// Only a completed handover gets session-wide renewal. Polling an interrupted
// boot must not keep its abandoned claim alive forever.
func (book *claimBook) markBorrowed(b *borrowRow) error {
	book.mu.Lock()
	defer book.mu.Unlock()
	marked := false
	err := book.update(claimLockWait, func() bool {
		c := book.claims[b.Target]
		if c == nil || c.session != b.Session || !c.since.Equal(b.Since) {
			return false
		}
		c.borrowed, c.disposable = true, b.Disposable
		marked = true
		return true
	})
	if err == nil && !marked {
		return errors.New("borrow claim ended")
	}
	return err
}

func (book *claimBook) renewBorrows(session string) {
	book.mu.Lock()
	var ids []string
	for id, c := range book.claims {
		if c.borrowed && c.session == session {
			ids = append(ids, id)
		}
	}
	book.mu.Unlock()
	for _, id := range ids {
		book.seen(id, "", session)
	}
}
