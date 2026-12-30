package httpapi

import (
	"context"
	"errors"
	"slices"
	"time"
)

// errSessionEnded refuses a claim to a session barSession barred: a share
// that has ended.
var errSessionEnded = errors.New("this share has ended")

// Waiting in line for a claim.
//
// POST /api/claims?wait= blocks while another agent holds the target, and is
// granted the claim the moment it ends, inside the same lock that ended it, so
// no other claim lands in between. Waiters are served first come, first
// served, but only among this server's: they are requests running here, not
// entries in the shared file. A claim taken through another server ends where
// this server's lock does not see it, and a lapse is only noticed when
// something reads the book, so each wait also looks every claimWaitTick.

// wait is take for a caller that waits up to d in line when someone else
// holds id. It returns the claim when granted. Without one, holder is the
// claim at the end and reason says why: a waitEnd reason, or waitTimeout or
// waitHungUp from ctx and d. A wait that timed out or hung up keeps its place
// for claimWaitGrace, so the caller can wait again without losing its turn.
func (b *claimBook) wait(ctx context.Context, id, agent, session, link string, d time.Duration) (got, holder *ClaimInfo, reason string, err error) {
	b.mu.Lock()
	if b.handsOff[id] {
		b.mu.Unlock()
		return nil, nil, waitHandsOff, nil
	}
	b.mu.Unlock()
	got, holder, err = b.take(id, agent, session, link)
	if err != nil || got != nil {
		return got, nil, "", err
	}

	b.mu.Lock()
	if b.closing {
		b.mu.Unlock()
		return nil, holder, waitClosing, nil
	}
	// The share may have ended between take and joining the line.
	if b.barred[session] {
		b.mu.Unlock()
		return nil, nil, waitShareEnded, nil
	}
	q, place := b.enqueue(ctx, id, agent, session, link)
	b.trace(map[string]any{"action": "claimWait", "target": id, "agent": agent, "session": session, "place": place, "waitMs": d.Milliseconds()})
	// The claim may have ended between take and joining the line.
	if b.claims[id] == nil {
		_ = b.update(0, func() bool { return false })
	}
	b.mu.Unlock()

	timer := time.NewTimer(d)
	defer timer.Stop()
	tick := time.NewTicker(claimWaitTick)
	defer tick.Stop()
	for {
		select {
		case e := <-q.done:
			if e.got != nil {
				return e.got, nil, "", nil
			}
			return nil, b.holderInfo(id), e.reason, nil
		case <-ctx.Done():
			return b.leave(id, q, waitHungUp)
		case <-timer.C:
			return b.leave(id, q, waitTimeout)
		case <-tick.C:
			b.poll(id)
		}
	}
}

// enqueue puts the caller in id's line and returns its entry and place, 1 at
// the front. A caller already in line keeps its place: one whose earlier
// wait ended within claimWaitGrace takes it back, and one whose earlier wait
// still runs takes it over, ending that wait. Called with mu held.
func (b *claimBook) enqueue(ctx context.Context, id, agent, session, link string) (*queued, int) {
	b.prune(id)
	key := callerKey(agent, session)
	q := &queued{agent: agent, session: session, link: link, since: b.now(), ctx: ctx, done: make(chan waitEnd, 1)}
	line := b.queues[id]
	for i, old := range line {
		if old.key() != key {
			continue
		}
		if old.gone.IsZero() {
			old.done <- waitEnd{reason: waitReplaced}
		}
		q.since = old.since
		line[i] = q
		return q, i + 1
	}
	b.queues[id] = append(line, q)
	return q, len(b.queues[id])
}

// prune drops id's waiters whose grace has run out. Called with mu held.
func (b *claimBook) prune(id string) {
	now := b.now()
	line := slices.DeleteFunc(b.queues[id], func(q *queued) bool {
		return !q.gone.IsZero() && now.Sub(q.gone) >= claimWaitGrace
	})
	if len(line) == 0 {
		delete(b.queues, id)
		return
	}
	b.queues[id] = line
}

// grantWaiters gives each free target with a waiter to the first in line
// still waiting, and reports whether it granted any. A hands-off target goes
// to nobody, and one a server is stopping (reserveStop) to nobody until the
// stop ends: its waiters keep their places. Called with mu held and the files
// locked, from update.
func (b *claimBook) grantWaiters() bool {
	granted := false
	for id := range b.queues {
		b.prune(id)
		if b.claims[id] != nil || b.handsOff[id] || b.stoppingNow(id) {
			continue
		}
		line := b.queues[id]
		i := slices.IndexFunc(line, func(q *queued) bool { return q.gone.IsZero() && q.ctx.Err() == nil && !b.barred[q.session] })
		if i < 0 {
			continue
		}
		q := line[i]
		now := b.now()
		c := &claim{agent: q.agent, session: q.session, link: q.link, since: now, seen: now, via: b.self, gen: b.nextGrant()}
		b.claims[id] = c
		b.follow.notify()
		delete(b.lapsed, lapseKey{id, c.key()})
		b.queues[id] = slices.Delete(line, i, i+1)
		if len(b.queues[id]) == 0 {
			delete(b.queues, id)
		}
		b.trace(map[string]any{"action": "claimGranted", "target": id, "agent": q.agent, "session": q.session, "waitedMs": now.Sub(q.since).Milliseconds(), "after": b.freed[id]})
		delete(b.freed, id)
		got := b.info(id, c)
		got.grant = claimGrant{fresh: true, since: c.since, gen: c.gen}
		q.done <- waitEnd{got: got}
		granted = true
	}
	return granted
}

// endWaits ends every wait for id with reason, and empties its line. Called
// with mu held.
func (b *claimBook) endWaits(id, reason string) {
	for _, q := range b.queues[id] {
		if q.gone.IsZero() {
			q.done <- waitEnd{reason: reason}
			q.gone = b.now()
			b.trace(map[string]any{"action": "claimWaitEnded", "target": id, "agent": q.agent, "session": q.session, "reason": reason, "waitedMs": b.now().Sub(q.since).Milliseconds()})
		}
	}
	delete(b.queues, id)
}

// endWaitsBefore ends every wait for id that started at or before at with
// reason, leaving any newer wait in place. Called with mu held.
func (b *claimBook) endWaitsBefore(id string, at time.Time, reason string) {
	now := b.now()
	line := slices.DeleteFunc(b.queues[id], func(q *queued) bool {
		if q.since.After(at) {
			return false
		}
		if q.gone.IsZero() {
			q.done <- waitEnd{reason: reason}
			q.gone = now
			b.trace(map[string]any{"action": "claimWaitEnded", "target": id, "agent": q.agent, "session": q.session, "reason": reason, "waitedMs": now.Sub(q.since).Milliseconds()})
		}
		return true
	})
	if len(line) == 0 {
		delete(b.queues, id)
		return
	}
	b.queues[id] = line
}

// barSession bars session from every claim from now on, for a share that has
// ended: its waits end with waitShareEnded and leave their lines outright,
// with no grace, and take refuses it. Unlike release it needs no file lock,
// so it holds even while another server keeps the lock.
func (b *claimBook) barSession(session string) {
	if b == nil || session == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.barred[session] = true
	for id, line := range b.queues {
		line = slices.DeleteFunc(line, func(q *queued) bool {
			if q.session != session {
				return false
			}
			if q.gone.IsZero() {
				q.done <- waitEnd{reason: waitShareEnded}
				b.trace(map[string]any{"action": "claimWaitEnded", "target": id, "agent": q.agent, "session": q.session, "reason": waitShareEnded, "waitedMs": b.now().Sub(q.since).Milliseconds()})
			}
			return true
		})
		if len(line) == 0 {
			delete(b.queues, id)
		} else {
			b.queues[id] = line
		}
	}
}

// EndClaimWaits ends every wait, for a server shutting down: http.Server's
// Shutdown waits for running requests, and a wait could run for an hour.
func (s *Server) EndClaimWaits() {
	b := s.claims
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closing = true
	for id := range b.queues {
		b.endWaits(id, waitClosing)
	}
}

// poll is a wait's look for a claim that ended where this server's lock
// did not see it. It reads the files, and takes their lock only when the
// target looks free or run out, and then without waiting for it: a busy lock
// is tried again on the next tick.
func (b *claimBook) poll(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sync()
	if c := b.claims[id]; c == nil || c.runOut(b.now()) {
		_ = b.update(0, func() bool { return false })
	}
}

// leave ends q's wait for reason, keeping its place for claimWaitGrace. A
// grant that raced the end wins: the caller gets the claim. Its holder is
// the claim at the end.
func (b *claimBook) leave(id string, q *queued, reason string) (got, holder *ClaimInfo, why string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var h *ClaimInfo
	select {
	case e := <-q.done:
		if e.got != nil {
			return e.got, nil, "", nil
		}
		reason = e.reason
	default:
		q.gone = b.now()
		b.trace(map[string]any{"action": "claimWaitEnded", "target": id, "agent": q.agent, "session": q.session, "reason": reason, "waitedMs": q.gone.Sub(q.since).Milliseconds()})
	}
	if c := b.claims[id]; c != nil {
		h = b.info(id, c)
	}
	return nil, h, reason, nil
}

// holderInfo is id's claim as it stands, or nil.
func (b *claimBook) holderInfo(id string) *ClaimInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.claims[id]; c != nil {
		return b.info(id, c)
	}
	return nil
}

// waiters lists id's line for a ClaimInfo, or nil when nobody waits. A
// waiter in its grace still holds its place, so it is listed. Called with mu
// held.
func (b *claimBook) waiters(id string) []WaitingInfo {
	now := b.now()
	var out []WaitingInfo
	for _, q := range b.queues[id] {
		if !q.gone.IsZero() && now.Sub(q.gone) >= claimWaitGrace {
			continue
		}
		out = append(out, WaitingInfo{Agent: q.agent, Session: q.session, Since: q.since})
	}
	return out
}
