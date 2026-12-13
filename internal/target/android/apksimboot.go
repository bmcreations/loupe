package android

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

// A first boot downloads the engine pack, which can take up to
// apksimFirstBootBound. Callers wait on it with their own deadlines, a boot
// request's wait or a viewer's /ws, and those end long before the download
// does. So the first boot runs on its own, bounded only by Boot's own timer,
// and a caller that gives up leaves it running for the next caller to join.
// Stop, Delete and turning apksim off still cancel it through Boot's cancel.

// apksimBootFlight is one detached boot, held in ApksimProcess.bootFlight
// while it runs.
type apksimBootFlight struct {
	done chan struct{}
	err  error // read after done is closed
}

// bootDetached boots p and returns once adb lists its serial as a device (see
// waitReady). While the engine pack is missing, the boot runs detached from
// ctx: when ctx ends first, bootDetached returns an error that wraps ctx.Err()
// and the boot goes on. Callers arriving during it wait on the same boot.
// booted runs once the boot succeeds, whether or not anyone still waits on a
// detached one.
func (p *ApksimProcess) bootDetached(ctx context.Context, booted func()) error {
	if p.rt.cfg.PackDir() != "" {
		err := p.bootReady(ctx)
		if err == nil && booted != nil {
			booted()
		}
		return err
	}
	p.mu.Lock()
	f := p.bootFlight
	if f == nil {
		f = &apksimBootFlight{done: make(chan struct{})}
		p.bootFlight = f
		go func() {
			f.err = p.bootReady(context.WithoutCancel(ctx))
			p.mu.Lock()
			p.bootFlight = nil
			p.mu.Unlock()
			close(f.done)
			if f.err == nil && booted != nil {
				booted()
			}
		}()
	}
	p.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		if p.Status().Stage == ApksimStageDownloadingPack {
			return fmt.Errorf("apksim %s: still downloading the engine pack: %w", p.name, ctx.Err())
		}
		return fmt.Errorf("apksim %s: still booting: %w", p.name, ctx.Err())
	}
}

// apksimBootInFlight reports whether a detached boot of p is running.
func apksimBootInFlight(p *ApksimProcess) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bootFlight != nil
}

// adbd prints its listening line before adb has connected to it: on the wear
// profile adb listed the serial as a device about 3 s after the line. Install
// and launch go through adb and are refused until then, so a boot that
// returned at the line was followed by "not listed by adb yet". A boot
// therefore also waits for a device sync that lists the serial as a device.
var (
	// apksimReadyBound is how long a boot waits for that after the listening
	// line. When it runs out the simulator is stopped and the boot fails.
	apksimReadyBound = 30 * time.Second
	// apksimSyncWait is how long a boot waits for a first device sync while
	// none has reached the runtime yet.
	apksimSyncWait = 10 * time.Second
)

// apksimReadyWait is one run's wait for adb, shared by every caller.
type apksimReadyWait struct {
	ready chan struct{} // closed by SyncSerial, under ApksimProcess.mu
	done  chan struct{} // closed when the wait is settled
	err   error         // written before done is closed
}

// settledOK reports whether the wait has settled without an error. A nil
// wait has not settled.
func (w *apksimReadyWait) settledOK() bool {
	if w == nil {
		return false
	}
	select {
	case <-w.done:
		return w.err == nil
	default:
		return false
	}
}

// sawSync records that the manager's device sync reaches this runtime. Its
// callers are OwnedSerial and SyncSerial, which only that sync calls: once
// per adb listing, and never in a loupe that runs without adb.
func (r *ApksimRuntime) sawSync() { r.syncOnce.Do(func() { close(r.synced) }) }

// bootReady is Boot followed by the wait for adb.
func (p *ApksimProcess) bootReady(ctx context.Context) error {
	if err := p.Boot(ctx); err != nil {
		return err
	}
	return p.waitReady(ctx)
}

// waitReady returns once a device sync has listed the run's serial as a
// device. The wait belongs to the run, not to a caller: when ctx ends first
// the caller gets an error that wraps ctx.Err(), the simulator keeps running
// and the wait keeps its bound. An adopted run does not wait, since adb
// connected to it under the loupe that started it.
func (p *ApksimProcess) waitReady(ctx context.Context) error {
	p.mu.Lock()
	run, serial := p.run, p.serial
	if run == nil {
		p.mu.Unlock()
		return fmt.Errorf("%w: %s stopped before adb listed it", ErrApksimNotRunning, p.name)
	}
	if run.adopted {
		p.mu.Unlock()
		return nil
	}
	w := run.readyWait
	if w == nil {
		w = &apksimReadyWait{ready: make(chan struct{}), done: make(chan struct{})}
		run.readyWait = w
		if run.adbReady {
			// adb listed it before the listening line was read.
			close(w.ready)
			close(w.done)
		} else {
			go p.settleReady(run, serial, w, apksimSyncWait, apksimReadyBound)
		}
	}
	p.mu.Unlock()
	select {
	case <-w.done:
		return w.err
	case <-ctx.Done():
		return fmt.Errorf("apksim %s: adb does not list %s as a device yet: %w", p.name, serial, ctx.Err())
	}
}

// settleReady ends a run's wait for adb: with nil once a sync lists the
// serial as a device, and with an error when the run stops first or
// apksimReadyBound runs out, which stops the simulator and its engine.
//
// The listing arrives only through the manager's device sync. Where no sync
// has ever reached the runtime, a boot waits apksimSyncWait for a first one
// and then returns as it did before there was a wait; later boots skip that
// wait until a sync does arrive.
func (p *ApksimProcess) settleReady(run *apksimRun, serial string, w *apksimReadyWait, syncWait, readyBound time.Duration) {
	defer close(w.done)
	rt := p.rt
	synced := rt.synced
	var unwired <-chan time.Time
	select {
	case <-synced:
		synced = nil
	default:
		if rt.noSync.Load() {
			return
		}
		t := time.NewTimer(syncWait)
		defer t.Stop()
		unwired = t.C
	}
	bound := time.NewTimer(readyBound)
	defer bound.Stop()
	for {
		select {
		case <-w.ready:
			return
		case <-run.tornDown:
			w.err = fmt.Errorf("%w: %s stopped before adb listed it", ErrApksimNotRunning, p.name)
			if last := p.Status().LastError; last != "" {
				w.err = fmt.Errorf("%w: %s", w.err, last)
			}
			return
		case <-synced:
			synced, unwired = nil, nil
		case <-unwired:
			select {
			case <-rt.synced: // both fired: a sync did arrive
				synced, unwired = nil, nil
				continue
			default:
			}
			if !rt.noSync.Swap(true) {
				log.Printf("apksim %s: no adb listing reached loupe in %s, so boots do not wait for adb", p.name, syncWait)
			}
			return
		case <-bound.C:
			w.err = fmt.Errorf("apksim %s: adb did not list %s as a device within %s of its listening line%s", p.name, serial, readyBound, tailSuffix(run.tail))
			if err := p.stopRun(run, w.err); err != nil {
				w.err = errors.Join(w.err, err)
			}
			return
		}
	}
}
