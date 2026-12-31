package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

func (s *Server) returnBorrow(w http.ResponseWriter, r *http.Request, session string) {
	var q ReturnRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q) != nil || (q.ID == "") == (q.Target == "") {
		writeJSON(w, 400, ErrorResponse{Error: "return requires one id or target"})
		return
	}
	var b borrowRow
	find := func(rows *[]borrowRow) bool {
		for _, row := range *rows {
			if row.Session == session && (q.ID != "" && q.ID == row.ID || q.Target != "" && q.Target == row.Target && row.Finished.IsZero()) {
				b = row
			}
		}
		return false
	}
	if err := s.editBorrows(find); err != nil {
		writeJSON(w, 500, ErrorResponse{Error: err.Error()})
		return
	}
	if b.ID == "" {
		writeJSON(w, 404, ErrorResponse{Error: "unknown borrow"})
		return
	}
	q = ReturnRequest{ID: b.ID}
	unlock, err := s.borrowLock(b.ID, claimLockWait)
	if err != nil {
		writeJSON(w, 409, ErrorResponse{Error: "borrow still in progress", Code: ErrCodeBusy})
		return
	}
	defer unlock()
	if err := s.editBorrows(find); err != nil {
		writeJSON(w, 500, ErrorResponse{Error: err.Error()})
		return
	}
	if b.Finished.IsZero() {
		b.Outcome = "returned"
		if err := s.cleanupBorrow(&b); err != nil {
			writeJSON(w, 500, ErrorResponse{Error: err.Error()})
			return
		}
	}
	if b.Code == "cleanupPending" {
		writeJSON(w, 502, b.BorrowInfo)
		return
	}
	writeJSON(w, 200, b.BorrowInfo)
}

func (s *Server) cleanupBorrow(b *borrowRow) error {
	b.State = "returning"
	if err := s.saveBorrow(*b); err != nil {
		return err
	}
	err := s.endBorrow(b)
	// A new lease takes over an existing device. A delayed stop could
	// otherwise shut down a device the new holder decided to keep running.
	if !b.Disposable && errors.Is(err, errTargetClaimed) {
		b.Kept = append(b.Kept, "claimed by another lease: "+b.Target)
		err = nil
	}
	if err != nil {
		b.Code, b.Error = "cleanupPending", err.Error()
		// A new holder can legitimately keep a device for hours. Wait
		// for its lease without exhausting the failed-delete retries.
		if !errors.Is(err, errTargetClaimed) {
			b.Attempts++
		}
		b.RetryAt = time.Now().Add(time.Minute)
		if b.Attempts >= 10 {
			b.Warning = "automatic cleanup stopped after 10 attempts"
			log.Printf("borrow %s %s: %s: %v", b.ID, b.Target, b.Warning, err)
		}
	} else {
		switch b.Outcome {
		case "failed":
			b.finish("failed", b.FailureCode, b.FailureMessage)
		case "expired":
			b.finish("expired", "claimLapsed", "borrow ended before return")
		default:
			b.finish("returned", "", "")
		}
	}
	return s.saveBorrow(*b)
}

// Return replaces this exact lease with a stop reservation before removing
// anything. A sweep may never release a later grant, even to the same session.
func (s *Server) endBorrow(b *borrowRow) error {
	id := b.Target
	if id == "" {
		return nil
	}
	if !localBorrowID(id) {
		return errors.New("not a local virtual device")
	}
	if err := s.checkBorrowClaims(b, ""); err != nil {
		return err
	}
	opts := stopReserveOpts{wait: claimLockWait}
	if b.live(s) {
		opts.callerKey = callerKey(b.Agent, b.Session)
	}
	h, err := s.claims.holdStop(id, opts)
	if err != nil {
		return err
	}
	defer h.release()
	if err := s.checkBorrowClaims(b, h.token); err != nil {
		return err
	}
	if s.recordings != nil {
		if m, active := s.recordings.ActiveFor(id); active {
			if owner, _ := s.recordingOwners.Load(m.ID); owner == b.Session {
				if _, err := s.recordings.Stop(m.ID); err != nil {
					return err
				}
				b.Kept = append(b.Kept, "recording "+m.ID)
			}
		}
	}
	unlock := s.restores.lock(id)
	if e := s.restores.entry(id); e != nil && e.holder == callerKey(b.Agent, b.Session) {
		s.restores.setEntry(id, nil)
		b.NotRestored = append(b.NotRestored, s.restoreSettings(id, e)...)
	}
	if !b.Since.IsZero() {
		other, _, _, err := s.claims.releaseSince(id, b.Agent, b.Session, false, b.Since)
		if err != nil || other != nil {
			unlock()
			if err != nil {
				return err
			}
			return errTargetClaimed
		}
	}
	unlock()
	if !b.Disposable && !b.Booted {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), deviceLifeTimeout)
	defer cancel()
	if b.Disposable {
		owned, err := s.ownedBorrow(ctx, b)
		if err != nil {
			return err
		}
		if !owned {
			b.Kept = append(b.Kept, "identity changed or missing: "+id)
			return nil
		}
	}
	if s.claims.isHandsOff(id) {
		return errors.New("device is hands off")
	}
	if sess, ok := s.mgr.Session(id); ok {
		if allowed, _, _ := sess.AgentInput(b.Agent, b.Session); !allowed {
			return errors.New("device is held by a person")
		}
	}
	if s.recordings != nil {
		if _, active := s.recordings.ActiveFor(id); active {
			return errors.New("another session is recording")
		}
	}
	t, ok := s.mgr.TargetContext(ctx, id)
	if !ok || t.ID() != id {
		return fmt.Errorf("%s unavailable", id)
	}
	if !s.lifeBegin(id) {
		return errTargetStopping
	}
	defer s.lifeEnd(id)
	reason := "shutDown"
	if b.Disposable {
		reason = "deleted"
	}
	armed := s.mgr.EndSession(id, reason)
	success := false
	defer func() {
		if !success {
			s.mgr.ClearEnded(id, armed)
		}
	}()
	if err := h.renew(); err != nil {
		return err
	}
	if err := s.checkBorrowClaims(b, h.token); err != nil {
		return err
	}
	if s.claims.held(id) {
		return errTargetClaimed
	}
	if b.Disposable {
		if e, ok := t.(*android.Emulator); ok {
			err = e.DeleteBorrowed(ctx, b.Created, b.ID)
		} else if d, ok := t.(target.Deleter); ok {
			owned, e := s.ownedBorrow(ctx, b)
			if e != nil {
				return e
			}
			if !owned {
				return errors.New("device identity changed")
			}
			err = d.Delete(ctx)
		} else {
			return errors.New("cannot delete target")
		}
		if err != nil {
			return err
		}
		s.deviceDeleted(id)
	} else {
		st, ok := t.(target.Stopper)
		if !ok {
			return errors.New("cannot shut down target")
		}
		if err := st.Stop(ctx); err != nil {
			return err
		}
		s.mgr.FinishEnded(id, armed)
		s.desk.drop(id)
	}
	success = true
	return nil
}

// Ordinary claims tolerate an unwritable cache. Destructive cleanup requires
// a readable claims file and a stop reservation visible to the other servers.
func (s *Server) checkBorrowClaims(b *borrowRow, token string) error {
	f := s.claims.shared
	unlock, err := f.lock(claimLockWait)
	if err != nil {
		return err
	}
	defer unlock()
	var d claimData
	if err := readJSONFile(f.path, &d); err != nil {
		return err
	}
	for _, c := range d.Claims {
		if c.Target == b.Target && (c.Session != b.Session || !c.Since.Equal(b.Since)) && (time.Since(c.Seen) < claimLease || time.Now().Before(c.HoldUntil)) {
			return errTargetClaimed
		}
	}
	if token == "" {
		return nil
	}
	for _, stop := range d.Stops {
		if stop.Target == b.Target && stop.Token == token && time.Now().Before(stop.Until) {
			return nil
		}
	}
	return errStopLost
}
