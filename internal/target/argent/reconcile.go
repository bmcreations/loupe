package argent

import (
	"context"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
)

const (
	reconcileInterval = 30 * time.Second
	reconcileGrace    = time.Minute
)

func (p *Provider) detach(ctx context.Context, platform, targetID string, tgt *Target) {
	if platform == "android" {
		if validSerial(targetID) {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			p.disconnectADB(cctx, p.adbBin, targetID)
		}
		return
	}
	if tgt != nil {
		tgt.markClosed()
	}
	if targetID != "" && p.unregister != nil {
		p.unregister(targetID, "shutDown")
	}
}

// Only trust a complete list under the login that acquired the lease. A
// different daemon login can legitimately return an empty list.
func (p *Provider) reconcile(ctx context.Context, candidates []leaseItem) {
	defer p.reconciles.Done()
	defer func() {
		p.mu.Lock()
		p.reconciling = false
		p.mu.Unlock()
	}()

	st, err := p.readDaemonStatus(ctx)
	if err != nil || !st.LoggedIn || st.Principal == "" {
		return
	}
	listed, err := p.listLeases(ctx)
	if err != nil {
		return
	}
	after, err := p.readDaemonStatus(ctx)
	if err != nil || !after.LoggedIn || st.Principal != after.Principal {
		return
	}
	for _, old := range candidates {
		if old.principal != st.Principal || listed[old.Lease.LeaseID] {
			continue
		}
		p.mu.Lock()
		it := p.findLocked(old.Key)
		if p.closing || it == nil || it.State != cloud.StateActive || it.Lease.LeaseID != old.Lease.LeaseID {
			p.mu.Unlock()
			continue
		}
		tgt := p.targets[it.Key]
		delete(p.targets, it.Key)
		p.removeLocked(it.Key)
		_ = p.saveLocked()
		p.mu.Unlock()
		dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		p.detach(dctx, old.Platform, old.Target, tgt)
		cancel()
		p.record(map[string]any{"op": "terminated", "key": old.Key, "leaseId": old.Lease.LeaseID, "reason": "terminated"})
	}
}
