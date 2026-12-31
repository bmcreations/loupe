package httpapi

import (
	"context"
	"time"
)

// settleLoop samples until a run of passing samples has held for hold, or the
// deadline passes. /api/preview and a launch with ready share it, so what a run
// is and when one counts is decided here and nowhere else.
type settleLoop struct {
	interval, hold, deadline time.Duration
	// fromStart measures the hold to the deciding sample's start rather than
	// to the end of its reads, as /api/preview does.
	fromStart bool
	// noLate starts no sample once the deadline has passed. Without it a
	// sleep may carry the last sample past the deadline.
	noLate bool
	// began is what the deadline counts from: run's start when zero.
	began time.Time

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	// stop is asked before each sample and after an interrupted sleep.
	stop func() bool

	// The current run: holdAt is when its first sample's reads ended and key
	// is what its samples share. held is true once any run has started.
	holding bool
	holdAt  time.Time
	key     string
	held    bool
}

// sampled is what one sample found.
type sampled struct {
	// pass is every signal the sample was asked for reading true.
	pass bool
	// key is compared between passing samples: a different one starts the run
	// again.
	key string
	// blocked keeps a passing sample from settling while its run goes on.
	blocked bool
	// done ends the loop: the sample has the answer.
	done bool
}

type loopEnd int

const (
	loopSettled loopEnd = iota
	loopDeadline
	// loopStopped is stop or a sample ending the loop.
	loopStopped
)

// run returns how the loop ended and, for settled and deadline, how long after
// its start the last sample's reads ended. read sees every sample that did not
// end the loop, before the run is updated.
func (l *settleLoop) run(ctx context.Context, sample func(start time.Time) sampled, read func(end time.Time, since time.Duration)) (loopEnd, time.Duration) {
	began := l.began
	if began.IsZero() {
		began = l.now()
	}
	for {
		if l.stop() {
			return loopStopped, 0
		}
		start := l.now()
		s := sample(start)
		if s.done {
			return loopStopped, 0
		}
		// Times are from when the sample's reads completed, not when it
		// began.
		end := l.now()
		since := end.Sub(began)
		read(end, since)
		at := end
		if l.fromStart {
			at = start
		}
		switch {
		case !s.pass:
			l.holding = false
		case !l.holding || s.key != l.key:
			l.holding, l.holdAt, l.key, l.held = true, end, s.key, true
		case at.Sub(l.holdAt) >= l.hold:
			if !s.blocked && since <= l.deadline {
				return loopSettled, since
			}
		}
		if since >= l.deadline {
			return loopDeadline, since
		}
		pause := l.interval
		if l.noLate {
			pause = min(pause, l.deadline-since)
		}
		if err := l.sleep(ctx, pause); err != nil && l.stop() {
			return loopStopped, 0
		}
		if l.noLate && l.now().Sub(began) >= l.deadline {
			return loopDeadline, l.now().Sub(began)
		}
	}
}
