//go:build !windows

package android

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// These tests hand out console ports from 6300 up, outside adb's range, and
// keep their lock files in a temporary directory.

// freePairs returns the first even port from 6300 at which n pairs in a row
// accept nothing.
func freePairs(t *testing.T, n int) int {
	t.Helper()
	for p := 6300; p < 7000; p += 2 {
		free := true
		for q := p; q < p+2*n && free; q++ {
			free = probePort(context.Background(), q) == portFree
		}
		if free {
			return p
		}
	}
	t.Skip("no free ports between 6300 and 7000")
	return 0
}

// usePorts makes ReservePort hand out first..last for one test, with lock
// files in a directory of its own, and frees what the test left reserved.
func usePorts(t *testing.T, first, last int) string {
	t.Helper()
	// A directory lockPort makes: t.TempDir is open to other users, so it
	// would refuse that one.
	dir := filepath.Join(t.TempDir(), "locks")
	restore := FakePorts(first, last, dir)
	t.Cleanup(func() {
		for p := first; p <= last; p += 2 {
			ReleasePort(p)
		}
		restore()
	})
	return dir
}

// devicesADB is an adb whose `devices -l` prints rows, one "serial\tstate"
// each.
func devicesADB(t *testing.T, rows ...string) ADB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "adb")
	body := "List of devices attached\n"
	for _, r := range rows {
		body += r + "\n"
	}
	script := "#!/bin/sh\ncase \"$1\" in\n  devices) printf '%s' '" + body + "' ;;\nesac\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ADB{Path: path}
}

// failingADB is an adb whose server cannot be reached.
func failingADB(t *testing.T) ADB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "adb")
	script := "#!/bin/sh\nprintf 'adb: cannot connect to daemon\\n' >&2\nexit 1\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ADB{Path: path}
}

// listenOn accepts on port until the test ends.
func listenOn(t *testing.T, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Skipf("listen on %d: %v", port, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })
}

func serialOf(p int) string { return "emulator-" + strconv.Itoa(p) }

// R1. adb lists the serial of a stopped emulator offline for a moment after
// its adbd exits. With nothing listening on either port the pair is free.
func TestReservePortTakesAPairAdbStillListsOffline(t *testing.T) {
	p := freePairs(t, 1)
	usePorts(t, p, p)
	got, err := ReservePort(context.Background(), devicesADB(t, serialOf(p)+"\toffline"))
	if err != nil || got != p {
		t.Fatalf("ReservePort = %d, %v; want %d", got, err, p)
	}
}

// R2. An emulator that is still booting is offline too, but it listens.
func TestReservePortSkipsAnOfflinePairThatListens(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int
	}{{"console port", 0}, {"adb port", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			p := freePairs(t, 1)
			usePorts(t, p, p)
			listenOn(t, p+tc.offset)
			got, err := ReservePort(context.Background(), devicesADB(t, serialOf(p)+"\toffline"))
			if err == nil {
				t.Fatalf("ReservePort = %d; want no free port", got)
			}
		})
	}
}

// R3. A serial adb lists in any other state is taken, listening or not.
func TestReservePortSkipsAPairAdbListsReady(t *testing.T) {
	for _, state := range []string{"device", "unauthorized"} {
		t.Run(state, func(t *testing.T) {
			p := freePairs(t, 1)
			usePorts(t, p, p)
			got, err := ReservePort(context.Background(), devicesADB(t, serialOf(p)+"\t"+state))
			if err == nil {
				t.Fatalf("ReservePort = %d; want no free port", got)
			}
		})
	}
}

// R4. A full range says why each pair was taken.
func TestReservePortCountsWhyThePairsAreTaken(t *testing.T) {
	p := freePairs(t, 3)
	usePorts(t, p, p+4)
	adb := devicesADB(t, serialOf(p+4)+"\tdevice")
	if got, err := ReservePort(context.Background(), adb); err != nil || got != p {
		t.Fatalf("first ReservePort = %d, %v; want %d", got, err, p)
	}
	listenOn(t, p+3) // the adb port of the second pair
	_, err := ReservePort(context.Background(), adb)
	want := fmt.Sprintf("no free emulator console port between %d and %d: 1 reserved by this loupe, 1 in use on the host, 1 listed by adb", p, p+4)
	if err == nil || err.Error() != want {
		t.Fatalf("ReservePort error = %v\nwant %s", err, want)
	}
}

// R5. A listing that fails still leaves the listening check, and the error of
// a full range says the listing failed.
func TestReservePortWithoutAdbListing(t *testing.T) {
	p := freePairs(t, 1)
	usePorts(t, p, p)
	adb := failingADB(t)
	if got, err := ReservePort(context.Background(), adb); err != nil || got != p {
		t.Fatalf("ReservePort = %d, %v; want %d", got, err, p)
	}
	_, err := ReservePort(context.Background(), adb)
	if err == nil || !strings.Contains(err.Error(), "1 reserved by this loupe") || !strings.Contains(err.Error(), "adb listing failed: ") {
		t.Fatalf("ReservePort error = %v; want the count and the listing failure", err)
	}
}

// R6. Boots that reserve at once get a pair each until the range runs out.
func TestReservePortConcurrentBootsGetDistinctPairs(t *testing.T) {
	const n = 4
	p := freePairs(t, n)
	usePorts(t, p, p+2*(n-1))
	adb := devicesADB(t)
	got := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { got[i], errs[i] = ReservePort(context.Background(), adb) })
	}
	wg.Wait()
	seen := map[int]bool{}
	for i := range n {
		if errs[i] != nil || seen[got[i]] {
			t.Fatalf("ReservePort #%d = %d, %v; all got %v", i, got[i], errs[i], got)
		}
		seen[got[i]] = true
	}
	if extra, err := ReservePort(context.Background(), adb); err == nil {
		t.Fatalf("ReservePort past the range = %d; want an error", extra)
	}
}

// TestPortLockHelperProcess reserves a pair for
// TestReservePortSkipsAPairAnotherLoupeHolds and holds it until killed.
func TestPortLockHelperProcess(t *testing.T) {
	spec := os.Getenv("LOUPE_PORTLOCK_HELPER") // first,last,dir
	if spec == "" {
		t.Skip("run by TestReservePortSkipsAPairAnotherLoupeHolds only")
	}
	parts := strings.SplitN(spec, ",", 3)
	first, _ := strconv.Atoi(parts[0])
	last, _ := strconv.Atoi(parts[1])
	defer FakePorts(first, last, parts[2])()
	p, err := ReservePort(context.Background(), ADB{Path: "/nonexistent/loupe-test-adb"})
	if err != nil {
		fmt.Printf("error %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("reserved %d\n", p)
	time.Sleep(time.Hour)
}

// R10. Two loupes on one Mac share the lock directory: a pair one of them
// reserved is not handed out by the other, and is free again once the
// process that held it is gone.
func TestReservePortSkipsAPairAnotherLoupeHolds(t *testing.T) {
	p := freePairs(t, 2)
	dir := usePorts(t, p, p+2)
	theirs, kill := startLockHelper(t, p, p+2, dir)

	noADB := ADB{Path: "/nonexistent/loupe-test-adb"}
	mine, err := ReservePort(context.Background(), noADB)
	if err != nil || mine == theirs || (mine != p && mine != p+2) {
		t.Fatalf("ReservePort = %d, %v; the helper holds %d", mine, err, theirs)
	}
	_, err = ReservePort(context.Background(), noADB)
	if err == nil || !strings.Contains(err.Error(), "1 reserved by this loupe, 1 in use on the host") {
		t.Fatalf("ReservePort with both pairs held = %v", err)
	}

	kill()
	if got, err := ReservePort(context.Background(), noADB); err != nil || got != theirs {
		t.Fatalf("ReservePort after the helper died = %d, %v; want %d", got, err, theirs)
	}
}

// startLockHelper runs TestPortLockHelperProcess holding a pair of
// first..last in dir, and returns the port it reserved. The helper is killed
// at the end of the test, or earlier by calling kill.
func startLockHelper(t *testing.T, first, last int, dir string) (theirs int, kill func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPortLockHelperProcess$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("LOUPE_PORTLOCK_HELPER=%d,%d,%s", first, last, dir))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	kill = func() {
		once.Do(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
	}
	t.Cleanup(kill)
	line, err := bufio.NewReader(out).ReadString('\n')
	if _, serr := fmt.Sscanf(line, "reserved %d", &theirs); err != nil || serr != nil {
		t.Fatalf("helper said %q, %v", line, err)
	}
	return theirs, kill
}

// An adopted engine's pair whose lock another loupe holds is not claimed:
// that loupe runs the engine. Once it is gone the claim goes through.
func TestClaimPortRefusesAPairAnotherLoupeHolds(t *testing.T) {
	p := freePairs(t, 1)
	dir := usePorts(t, p, p)
	theirs, kill := startLockHelper(t, p, p, dir)
	if theirs != p {
		t.Fatalf("helper reserved %d; want %d", theirs, p)
	}
	if err := ClaimPort(p); err == nil || !strings.Contains(err.Error(), "another loupe holds its lock") || PortReserved(p) {
		t.Fatalf("ClaimPort(%d) = %v while another loupe holds its lock", p, err)
	}
	kill()
	if err := ClaimPort(p); err != nil || !PortReserved(p) {
		t.Fatalf("ClaimPort(%d) = %v after the other loupe was gone", p, err)
	}
}

// A boot cancelled before the search ends gets the cancel's cause and no
// pair, and leaves no lock behind.
func TestReservePortWithACancelledContext(t *testing.T) {
	p := freePairs(t, 2)
	dir := usePorts(t, p, p+2)
	stopped := errors.New("stopped while booting")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(stopped)
	got, err := ReservePort(ctx, devicesADB(t))
	if !errors.Is(err, stopped) {
		t.Fatalf("ReservePort = %d, %v; want the cancel's cause", got, err)
	}
	for _, q := range []int{p, p + 2} {
		if PortReserved(q) {
			t.Errorf("port %d reserved after a cancelled search", q)
		}
		lock, held, err := lockPort(dir, q)
		if err != nil || held {
			t.Errorf("lockPort(%d) after a cancelled search = held %v, %v", q, held, err)
		}
		if lock != nil {
			lock.Close()
		}
	}
}

// adb still listing when the boot's deadline passes ends the search, rather
// than handing out a pair chosen without the listing.
func TestReservePortWhenAdbOutlivesTheDeadline(t *testing.T) {
	p := freePairs(t, 1)
	usePorts(t, p, p)
	path := filepath.Join(t.TempDir(), "adb")
	// exec, so the kill on the deadline reaches sleep and no child keeps
	// the output pipe open.
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	got, err := ReservePort(ctx, ADB{Path: path})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReservePort = %d, %v; want the deadline", got, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("ReservePort took %s past a 100ms deadline", took)
	}
	if PortReserved(p) {
		t.Errorf("port %d reserved after the deadline", p)
	}
}

// A lock directory other users can open is refused, and so is every pair:
// without its lock another loupe could take the same one. The error says why.
func TestReservePortWithAnOpenLockDirectory(t *testing.T) {
	p := freePairs(t, 1)
	dir := usePorts(t, p, p)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { // past the umask
		t.Fatal(err)
	}
	if _, _, err := lockPort(dir, p); err == nil {
		t.Fatal("lockPort took a lock in a directory open to other users")
	}
	got, err := ReservePort(context.Background(), ADB{Path: "/nonexistent/loupe-test-adb"})
	if err == nil || !strings.Contains(err.Error(), "; 1 without a lock file: ") {
		t.Fatalf("ReservePort = %d, %v; want a refusal naming the lock file", got, err)
	}
	if PortReserved(p) {
		t.Errorf("port %d reserved without its lock", p)
	}
}

// Only a refused connection on both ports frees a pair. A dial that
// times out, or fails for another reason such as no file descriptors left,
// shows nothing, so its pair stays taken and its lock is dropped.
func TestReservePortFreesOnlyAPairThatRefuses(t *testing.T) {
	p := freePairs(t, 4)
	dir := usePorts(t, p, p+6)
	timeout := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
	emfile := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("socket", syscall.EMFILE)}
	fails := map[int]error{p: timeout, p + 3: emfile, p + 5: timeout}
	old := dialPort
	dialPort = func(ctx context.Context, port int) (net.Conn, error) {
		if err := fails[port]; err != nil {
			return nil, err
		}
		return old(ctx, port)
	}
	t.Cleanup(func() { dialPort = old })
	got, err := ReservePort(context.Background(), devicesADB(t))
	if err != nil || got != p+6 {
		t.Fatalf("ReservePort = %d, %v; want %d, the one pair that refused on both ports", got, err, p+6)
	}
	for _, q := range []int{p, p + 2, p + 4} {
		lock, held, err := lockPort(dir, q)
		if err != nil || held {
			t.Errorf("lockPort(%d) after an inconclusive probe = held %v, %v", q, held, err)
		}
		if lock != nil {
			lock.Close()
		}
	}
}

// Dials that do not answer stop the search once they have taken
// portProbeBudget between them. The pairs left are not handed out, and the
// error counts them.
func TestReservePortBoundsDialsThatDoNotAnswer(t *testing.T) {
	p := freePairs(t, 8)
	usePorts(t, p, p+14)
	oldDial, oldBudget := dialPort, portProbeBudget
	t.Cleanup(func() { dialPort, portProbeBudget = oldDial, oldBudget })
	portProbeBudget = 100 * time.Millisecond
	var dials atomic.Int32
	dialPort = func(ctx context.Context, port int) (net.Conn, error) {
		dials.Add(1)
		select {
		case <-time.After(60 * time.Millisecond):
		case <-ctx.Done():
		}
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
	}
	start := time.Now()
	got, err := ReservePort(context.Background(), devicesADB(t))
	took := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "; 8 did not answer the listening check") {
		t.Fatalf("ReservePort = %d, %v; want every pair counted as unanswered", got, err)
	}
	if n := dials.Load(); n != 2 {
		t.Errorf("%d dials; want 2, the ones that spent the budget", n)
	}
	if took > time.Second {
		t.Errorf("ReservePort took %s with a %s budget", took, portProbeBudget)
	}
	for q := p; q <= p+14; q += 2 {
		if PortReserved(q) {
			t.Errorf("port %d reserved after unanswered dials", q)
		}
	}
}

// A lock directory ClaimPort cannot use fails the claim with the lock error
// and reserves nothing.
func TestClaimPortFailsWithAnUnusableLockDirectory(t *testing.T) {
	p := freePairs(t, 1)
	dir := usePorts(t, p, p)
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ClaimPort(p); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Errorf("ClaimPort(%d) = %v; want the lock error", p, err)
	}
	if PortReserved(p) {
		t.Errorf("port %d reserved after a failed claim", p)
	}
}
