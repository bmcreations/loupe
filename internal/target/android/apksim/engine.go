package apksim

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
)

// apksimEngineName is the binary adbd starts for a simulator's first app. It
// runs detached, reparented to pid 1 in a process group of its own, so the
// signal a stop sends adbd's group never reaches it.
const apksimEngineName = "apksim_engine"

var (
	// apksimShmDir is where an engine leaves droidsim-shm-<pid>-<n>.
	apksimShmDir = "/tmp"
	// apksimReapPoll is how often a stop rereads the process table for the
	// engine it signalled.
	apksimReapPoll = 50 * time.Millisecond
	// apksimEngineKillWait bounds the wait for an engine sent SIGKILL to leave
	// the process table.
	apksimEngineKillWait = 2 * time.Second
)

// apksimEngineOf reports whether args is an engine started with config. Only
// the engine's own flags count: what follows `--` belongs to the app.
func apksimEngineOf(args []string, config string) bool {
	if len(args) == 0 || filepath.Base(args[0]) != apksimEngineName {
		return false
	}
	for i := 1; i < len(args) && args[i] != "--"; i++ {
		if args[i] == "--config" && i+1 < len(args) {
			return filepath.Clean(args[i+1]) == config
		}
		if v, ok := strings.CutPrefix(args[i], "--config="); ok {
			return filepath.Clean(v) == config
		}
	}
	return false
}

// engineConfig is the --config this simulator's engine runs with: the launcher
// file the CLI writes in the simulator's sandbox. No other simulator, and no
// other store's simulator of the same name, has this path.
func (p *Process) engineConfig() string {
	return filepath.Join(p.rt.cfg.Store.SandboxDir(p.name), "launcher.conf")
}

// apksimEngineScan is one reading of the process table.
type apksimEngineScan struct {
	own   []int        // this simulator's engines
	all   map[int]bool // every apksim_engine, whichever simulator's
	adbd  bool         // an adbd of this simulator runs
	adbds map[int]int  // pid to --port of each adbd of this simulator
}

// errStillRuns marks a reap that gave up with a process still running.
var errStillRuns = errors.New("still runs after SIGKILL")

func (p *Process) scanEngines() (apksimEngineScan, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ps, err := apksimProcesses(ctx)
	if err != nil {
		return apksimEngineScan{}, fmt.Errorf("apksim %s: read the process table: %w", p.name, err)
	}
	scan := apksimEngineScan{all: map[int]bool{}, adbds: map[int]int{}}
	config, instance, cli := p.engineConfig(), InstanceName(p.name), p.rt.cfg.CLI()
	for _, pr := range ps {
		inst, port, adbd := android.DroidsimAdbd(pr.args, cli)
		switch {
		case apksimEngineOf(pr.args, config):
			scan.own = append(scan.own, pr.pid)
			scan.all[pr.pid] = true
		case len(pr.args) > 0 && filepath.Base(pr.args[0]) == apksimEngineName:
			scan.all[pr.pid] = true
		case adbd && inst == instance:
			scan.adbd = true
			scan.adbds[pr.pid] = port
		}
	}
	return scan, nil
}

// signalEngine sends sig to this simulator's engine while run is still the
// simulator's run, and records the pids for the reap that follows. teardown
// reaps the engine before it clears the run, so an engine listed while the run
// is published belongs to that run and not to a later boot.
func (p *Process) signalEngine(run *apksimRun, sig syscall.Signal) {
	scan, err := p.scanEngines()
	if err != nil || p.current() != run {
		return
	}
	run.stopMu.Lock()
	run.engines = append(run.engines, scan.own...)
	run.stopMu.Unlock()
	for _, pid := range scan.own {
		_ = target.SignalPID(pid, sig)
	}
}

// reapEngine stops this simulator's detached engine: SIGTERM, SIGKILL once
// termBy has passed, and then the shared-memory file each stopped engine left,
// and each engine ownEngines listed under run that has exited since.
// Every signal goes to a pid the process table listed as this simulator's
// engine in the reading just before it. run, when not nil, is the run being
// torn down, whose stop may have sent an engine SIGTERM already. The same
// steps stop any adbd of this simulator on the adb port of a console port in
// pairs: the run's own pair when loupe launched it, since a launcher that got
// SIGTERM as it forked adbd exits and leaves that child running. With neither
// an engine nor such an adbd it returns at once. It fails with errStillRuns
// when one is still listed after SIGKILL.
//
// The caller holds opMu or has the run still published, so no boot of this
// simulator can start an engine or an adbd while it runs.
func (p *Process) reapEngine(termBy time.Time, run *apksimRun, pairs map[int]bool) error {
	seen := map[int]bool{}   // engines signalled, whose shared memory goes after
	termed := map[int]bool{} // adbds sent SIGTERM
	killed := false
	var giveUp time.Time
	for {
		scan, err := p.scanEngines()
		if err != nil {
			return err
		}
		var adbds []int
		for pid, port := range scan.adbds {
			if pairs[port-1] {
				adbds = append(adbds, pid)
			}
		}
		if len(scan.own) == 0 && len(adbds) == 0 {
			if run != nil {
				run.stopMu.Lock()
				for _, pid := range run.engines {
					seen[pid] = true
				}
				for pid := range run.listed {
					seen[pid] = true
				}
				run.stopMu.Unlock()
			}
			for pid := range seen {
				if !scan.all[pid] { // the pid is not another simulator's engine by now
					removeEngineShm(pid)
				}
			}
			return nil
		}
		now := time.Now()
		switch {
		case killed && now.After(giveUp):
			what := []string{}
			if len(scan.own) > 0 {
				what = append(what, fmt.Sprintf("engine %v", scan.own))
			}
			if len(adbds) > 0 {
				what = append(what, fmt.Sprintf("adbd %v", adbds))
			}
			return fmt.Errorf("apksim %s: %s %w", p.name, strings.Join(what, " and "), errStillRuns)
		case !killed && !now.Before(termBy):
			for _, pid := range scan.own {
				seen[pid] = true
				_ = target.SignalPID(pid, syscall.SIGKILL)
			}
			for _, pid := range adbds {
				_ = target.SignalPID(pid, syscall.SIGKILL)
			}
			killed, giveUp = true, now.Add(apksimEngineKillWait)
		case !killed:
			for _, pid := range scan.own {
				if !seen[pid] {
					seen[pid] = true
					_ = target.SignalPID(pid, syscall.SIGTERM)
				}
			}
			for _, pid := range adbds {
				if !termed[pid] {
					termed[pid] = true
					_ = target.SignalPID(pid, syscall.SIGTERM)
				}
			}
		}
		time.Sleep(apksimReapPoll)
	}
}

// reapOrphan stops an engine whose adbd is gone, which nothing else finds:
// adoption looks for adbd. An engine behind a running adbd that loupe has not
// adopted is left alone. An adbd of this simulator on a pair still withheld is
// one a run's reap could not see, on a pair this loupe still holds, so it is
// stopped with its engine. Next to an adbd of this simulator on any other
// pair, which engine is whose is not known, and it stops nothing and fails.
func (p *Process) reapOrphan() error {
	scan, err := p.scanEngines()
	if err != nil {
		return err
	}
	adbPorts := map[int]bool{}
	for _, port := range scan.adbds {
		adbPorts[port] = true
	}
	p.settleWithheld(adbPorts)
	p.mu.Lock()
	withheld := maps.Clone(p.withheld)
	p.mu.Unlock()
	if len(withheld) > 0 {
		for port := range adbPorts {
			if !withheld[port-1] {
				return fmt.Errorf("apksim %s: adbd still runs on withheld console port(s) %v, beside another adbd of this simulator on adb port %d; stopping neither", p.name, slices.Sorted(maps.Keys(withheld)), port)
			}
		}
		log.Printf("apksim %s: stopping adbd left running on withheld console port(s) %v", p.name, slices.Sorted(maps.Keys(withheld)))
		if err := p.reapEngine(time.Now().Add(apksimStopGrace), nil, withheld); err != nil {
			return err
		}
		p.settleWithheld(nil)
		return nil
	}
	if scan.adbd || len(scan.own) == 0 {
		return nil
	}
	log.Printf("apksim %s: stopping engine %v, left running with no adbd", p.name, scan.own)
	return p.reapEngine(time.Now().Add(apksimStopGrace), nil, nil)
}

// ownEngines lists this simulator's engines, as the preview reads them. An
// engine an earlier call listed under this run that no engine of any
// simulator now holds the pid of exited on its own, as a Back or a crash ends
// one, and no stop removed its shared-memory file: that file goes here. Only
// a pid the process table named as this simulator's engine counts.
func (p *Process) ownEngines() ([]int, error) {
	run := p.current()
	scan, err := p.scanEngines()
	if err != nil {
		return nil, err
	}
	if run == nil || p.current() != run {
		return scan.own, nil
	}
	now := map[int]bool{}
	for _, pid := range scan.own {
		now[pid] = true
	}
	var gone []int
	run.stopMu.Lock()
	for pid := range run.listed {
		// A pid another simulator's engine holds by now is not this one's.
		if !now[pid] && !scan.all[pid] {
			gone = append(gone, pid)
		}
	}
	run.listed = now
	run.stopMu.Unlock()
	for _, pid := range gone {
		removeEngineShm(pid)
	}
	return scan.own, nil
}

// removeEngineShm removes the shared-memory files the engine that ran as pid
// left, droidsim-shm-<pid>-<n>, and nothing else in the directory.
func removeEngineShm(pid int) {
	prefix := "droidsim-shm-" + strconv.Itoa(pid) + "-"
	entries, err := os.ReadDir(apksimShmDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		n, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || n == "" || strings.Trim(n, "0123456789") != "" || !e.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(apksimShmDir, e.Name())); err != nil && !os.IsNotExist(err) {
			log.Printf("apksim: remove %s: %v", e.Name(), err)
		}
	}
}
