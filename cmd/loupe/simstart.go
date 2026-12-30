package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// simLister lists simctl's simulators: ios.ListSimulators, or a test's fake.
type simLister func(context.Context) ([]ios.SimInfo, error)

// startSimulators lists simulators at startup once simcap is built and runs,
// and from then on keeps them in step: the 5s poller and the lookup's rescan
// hook start whether or not that first listing worked. Before #226 a failed
// first listing left the process with neither, and with no iOS in New
// device, until a restart.
//
// It returns the verified simcap path, empty when simcap is missing or fails
// its check (nothing is started then), and how many simulators the first
// listing registered.
func startSimulators(ctx context.Context, mgr *httpapi.Manager, simcapPath string,
	check func(context.Context, string) error, list simLister, log *simListLog) (string, int) {
	bin, err := filepath.Abs(simcapPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: simcap path: %v\n", err)
		return "", 0
	}
	if _, err := os.Stat(bin); err != nil {
		fmt.Printf("simulators: not listed, %s is not built (make simcap)\n", bin)
		return "", 0
	}
	if err := check(ctx, bin); err != nil {
		fmt.Printf("simulators: not listed, %v (make simcap)\n", err)
		return "", 0
	}
	registered := 0
	if sims, err := syncSimulators(ctx, mgr, bin, list, log); err == nil {
		for _, sim := range sims {
			fmt.Printf("target: %s (%s, iOS %s, %s)\n", ios.SimulatorID(sim.UDID), sim.Name, sim.OSVersion, sim.State)
		}
		registered = len(sims)
	}
	// A lookup of a sim: id not listed yet lists simctl once, so
	// `simctl create` then `boot sim:<udid>` does not wait on the poll.
	mgr.SetSimulatorRescan(func() { _, _ = syncSimulators(ctx, mgr, bin, list, log) })
	mgr.SetSimulatorSetChanged(ios.SimulatorSetChangedAt)
	go watchSimulators(ctx, mgr, bin, list, log)
	return bin, registered
}

// simListLogEvery is how often a run of failed listings that all fail the
// same way is reported again. The poller lists every 5s and GET /api/targets
// can rescan every 2s, so without it an outage writes up to 42 lines a minute.
const simListLogEvery = time.Minute

// simListLog reports failed simctl listings once per run of them: the first
// failure, any failure whose error differs from the last one printed, a
// reminder with the count once per simListLogEvery, and one line when a
// listing works again. The startup listing, the poller and the rescan hook
// share it from their own goroutines.
type simListLog struct {
	out, errOut io.Writer
	now         func() time.Time

	mu        sync.Mutex
	failures  int
	firstAt   time.Time
	lastErr   string
	printedAt time.Time
}

func newSimListLog() *simListLog {
	return &simListLog{out: os.Stdout, errOut: os.Stderr, now: time.Now}
}

func (l *simListLog) failed(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, msg := l.now(), err.Error()
	l.failures++
	switch {
	case l.failures == 1:
		l.firstAt = now
		fmt.Fprintf(l.errOut, "warning: iOS simulator listing failed: %s; retrying every %s\n", msg, simulatorPoll)
	case msg != l.lastErr:
		fmt.Fprintf(l.errOut, "warning: iOS simulator listing failed: %s (%d failed attempts so far)\n", msg, l.failures)
	case now.Sub(l.printedAt) >= simListLogEvery:
		fmt.Fprintf(l.errOut, "warning: iOS simulator listing still failing after %d failed attempts over %s: %s\n",
			l.failures, now.Sub(l.firstAt).Round(time.Second), msg)
	default:
		return
	}
	l.lastErr, l.printedAt = msg, now
}

func (l *simListLog) listed(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failures == 0 {
		return
	}
	fmt.Fprintf(l.out, "simulators: listing recovered after %d failed attempts over %s, %d listed\n",
		l.failures, l.now().Sub(l.firstAt).Round(time.Second), n)
	l.failures, l.lastErr = 0, ""
}
