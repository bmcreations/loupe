package android

import (
	"context"
	"fmt"
	"sync"
)

// A first boot downloads the engine pack, which can take up to
// apksimFirstBootBound. Callers wait on it with their own deadlines, a boot
// request's wait or a viewer's /ws, and those end long before the download
// does. So the first boot runs on its own, bounded only by Boot's own timer,
// and a caller that gives up leaves it running for the next caller to join.
// Stop, Delete and turning apksim off still cancel it through Boot's cancel.

type apksimBootFlight struct {
	done chan struct{}
	err  error
}

// apksimBoots holds the detached boot in flight per process. It lives here
// rather than on ApksimProcess so the process code stays as it is.
var apksimBoots sync.Map // *ApksimProcess → *apksimBootFlight

// bootDetached boots p. While the engine pack is missing, the boot runs
// detached from ctx: when ctx ends first, bootDetached returns an error that
// wraps ctx.Err() and the boot goes on. Callers arriving during it wait on the
// same boot. booted runs once the detached boot succeeds, whether or not
// anyone still waits. With the pack on disk it is p.Boot(ctx).
func (p *ApksimProcess) bootDetached(ctx context.Context, booted func()) error {
	if p.rt.cfg.PackDir() != "" {
		return p.Boot(ctx)
	}
	f := &apksimBootFlight{done: make(chan struct{})}
	if v, loaded := apksimBoots.LoadOrStore(p, f); loaded {
		f = v.(*apksimBootFlight)
	} else {
		go func() {
			f.err = p.Boot(context.WithoutCancel(ctx))
			apksimBoots.CompareAndDelete(p, f)
			close(f.done)
			if f.err == nil && booted != nil {
				booted()
			}
		}()
	}
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return fmt.Errorf("apksim %s: still downloading the engine pack: %w", p.name, ctx.Err())
	}
}

// apksimBootInFlight reports whether a detached boot of p is running.
func apksimBootInFlight(p *ApksimProcess) bool {
	_, ok := apksimBoots.Load(p)
	return ok
}
