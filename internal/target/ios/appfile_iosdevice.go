package ios

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// CheckAppFile implements target.AppFiler.
func (d *Device) CheckAppFile(bundle, rel string) error {
	if err := d.CheckLaunch(bundle, ""); err != nil {
		return err
	}
	return target.CheckAppPath(rel)
}

// PutAppFile implements target.AppFiler. devicectl makes the folders rel
// names.
func (d *Device) PutAppFile(ctx context.Context, bundle, rel, src string) error {
	if err := d.CheckAppFile(bundle, rel); err != nil {
		return err
	}
	return d.copyToApp(ctx, bundle, src, rel)
}

// GetAppFile implements target.AppFiler.
func (d *Device) GetAppFile(ctx context.Context, bundle, rel, dst string) error {
	if err := d.CheckAppFile(bundle, rel); err != nil {
		return err
	}
	d.mu.Lock()
	generation := d.appFileGeneration
	now := time.Now()
	for _, key := range []string{"", bundle} {
		if f := d.appFileFailures[key]; now.Before(f.until) {
			d.mu.Unlock()
			return CachedAppFileError{f.err}
		}
	}
	d.mu.Unlock()

	err := d.copyFromApp(ctx, bundle, rel, dst)
	if _, unreachable := errors.AsType[unreachableCopy](err); unreachable {
		bundle = "" // every bundle on this phone
	} else if !errors.Is(err, target.ErrAppNotInstalled) {
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	// An install or another successful call can overtake a slow copy.
	if ctx.Err() != nil || generation != d.appFileGeneration {
		return err
	}
	if d.appFileFailures == nil {
		d.appFileFailures = make(map[string]appFileFailure)
	}
	if len(d.appFileFailures) < maxAppFileFailures && !time.Now().Before(d.appFileFailures[bundle].until) {
		until := time.Now().Add(appFileFailureTTL)
		d.appFileFailures[bundle] = appFileFailure{err, until}
		// Missing phones stay in the manager even after their last poll.
		time.AfterFunc(appFileFailureTTL, func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.appFileFailures[bundle].until == until {
				delete(d.appFileFailures, bundle)
				if len(d.appFileFailures) == 0 {
					d.appFileFailures = nil
				}
			}
		})
	}
	return err
}

const appFileFailureTTL = 5 * time.Second
const maxAppFileFailures = 64 // per phone, even if every poll names a new bundle

type appFileFailure struct {
	err   error
	until time.Time
}

// CachedAppFileError marks a GET answered without running devicectl.
type CachedAppFileError struct{ error }

func (e CachedAppFileError) Unwrap() error { return e.error }

// ClearAppFileFailures lets the next GET try a phone that came back or
// answered another devicectl call.
func (d *Device) ClearAppFileFailures() {
	d.mu.Lock()
	d.appFileGeneration++
	d.appFileFailures = nil
	d.mu.Unlock()
}

type unreachableCopy struct{ error }

// copyError is a failed `devicectl device copy`, as ErrAppNotInstalled for
// an app with no container and fs.ErrNotExist for a file copied from that
// is not there. Those are the messages devicectl 651 printed for each.
func copyError(verb, bundle, rel string, out []byte, err error) error {
	s := strings.TrimSpace(string(out))
	switch {
	case strings.Contains(s, "ContainerLookupErrorDomain"):
		return fmt.Errorf("%w: %s", target.ErrAppNotInstalled, bundle)
	case verb == "from" && strings.Contains(s, "Failed to retrieve the file node"):
		return fmt.Errorf("%s in %s: %w", rel, bundle, fs.ErrNotExist)
	}
	failure := fmt.Errorf("devicectl copy %s %s: %v: %s", verb, bundle, err, s)
	if strings.HasPrefix(s, "ERROR: This device is not currently reachable.") {
		return unreachableCopy{failure}
	}
	return failure
}

var _ target.AppFiler = (*Device)(nil)
