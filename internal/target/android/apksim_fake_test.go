//go:build !windows

package android

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// The fakes are this test binary, run through a script named for what it
// stands in for: `android` (the CLI and its engine) and `loupe-apksim-enc`.
// The script sets LOUPE_APKSIM_FAKE_ROLE and execs the binary with
// -test.run selecting TestApksimFakeProcess, so the fake's pid is the script's.
// Scenarios come from the environment the parent test sets.
//
//	LOUPE_APKSIM_FAKE_DIR      where fakes write their logs
//	LOUPE_APKSIM_FAKE_CLI      listen | wrongport | exit | stubborn | silent | gated
//	LOUPE_APKSIM_FAKE_SOCK     the control socket the engine serves
//	LOUPE_APKSIM_FAKE_HEALTH   comma list of health replies, one per call, the
//	                           last repeated: frames:WxH, no_frames, no_ring,
//	                           producer_gone, bad_dir
//	LOUPE_APKSIM_FAKE_STREAM   comma list, one per stream helper started:
//	                           wait | exit1 | exit6 | noheader
//	LOUPE_APKSIM_FAKE_SIZE     the stream header's WxH
//	LOUPE_APKSIM_FAKE_CHECK    fail makes -check fail
func TestApksimFakeProcess(t *testing.T) {
	role := os.Getenv("LOUPE_APKSIM_FAKE_ROLE")
	if role == "" {
		t.Skip("run by the apksim fakes only")
	}
	args := flag.Args()
	switch role {
	case "cli":
		os.Exit(fakeApksimCLI(args))
	case "enc":
		os.Exit(fakeApksimEnc(args))
	}
	os.Exit(99)
}

func fakeLog(name, line string) {
	f, err := os.OpenFile(filepath.Join(os.Getenv("LOUPE_APKSIM_FAKE_DIR"), name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// fakeNext returns this call's entry of a comma list, counting calls in a file.
func fakeNext(list, counter string) string {
	items := strings.Split(list, ",")
	path := filepath.Join(os.Getenv("LOUPE_APKSIM_FAKE_DIR"), counter)
	n := 0
	if b, err := os.ReadFile(path); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	_ = os.WriteFile(path, []byte(strconv.Itoa(n+1)), 0o600)
	if n >= len(items) {
		n = len(items) - 1
	}
	return items[n]
}

func fakeApksimCLI(args []string) int {
	rec, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "args": args, "env": os.Environ()})
	fakeLog("cli.json", string(rec))
	port, _ := strconv.Atoi(flagValue(args, "--port"))
	listening := func(p int, serial string) {
		fmt.Printf("starting engine\nDROIDSIM-ADBD listening port=%d serial=%s\n", p, serial)
	}
	serial := "emulator-" + strconv.Itoa(port-1)
	switch os.Getenv("LOUPE_APKSIM_FAKE_CLI") {
	case "listen":
		fakeServe()
		listening(port, serial)
	case "wrongport":
		listening(port+2, serial)
	case "exit":
		fmt.Fprintln(os.Stderr, "engine: boom")
		return 3
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		fakeServe()
		listening(port, serial)
	case "silent":
	case "gated":
		// Listens only once the test has seen the serial published.
		gate := filepath.Join(os.Getenv("LOUPE_APKSIM_FAKE_DIR"), "go")
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		fakeServe()
		listening(port, serial)
	}
	for {
		time.Sleep(time.Hour)
	}
}

// fakeServe serves the control protocol on LOUPE_APKSIM_FAKE_SOCK: every
// command gets OK with an empty payload, and is logged.
func fakeServe() {
	sock := os.Getenv("LOUPE_APKSIM_FAKE_SOCK")
	if sock == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake listen:", err)
		os.Exit(7)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					fakeLog("ctl.log", strings.TrimSpace(line))
					fmt.Fprint(c, "OK 0\n")
				}
			}()
		}
	}()
}

func fakeApksimEnc(args []string) int {
	has := func(f string) bool {
		for _, a := range args {
			if a == f {
				return true
			}
		}
		return false
	}
	switch {
	case has("-caps"):
		fmt.Println("health remove bitrate resize")
		return 0
	case has("-check"):
		if os.Getenv("LOUPE_APKSIM_FAKE_CHECK") == "fail" {
			fmt.Fprintln(os.Stderr, "loupe-apksim-enc: error: no screen capture")
			return 1
		}
		return 0
	case has("-remove"):
		fakeLog("enc.log", "remove "+flagValue(args, "-ring"))
		return 0
	case has("-health"):
		return fakeHealth(args)
	}
	return fakeStream(args)
}

func fakeHealth(args []string) int {
	list := os.Getenv("LOUPE_APKSIM_FAKE_HEALTH")
	if list == "" {
		list = "frames:1080x2400"
	}
	state := fakeNext(list, "health.n")
	fakeLog("enc.log", "health "+state+" wait="+flagValue(args, "-wait"))
	h := map[string]any{"state": state, "ring": flagValue(args, "-ring")}
	code := 0
	switch {
	case strings.HasPrefix(state, "frames:"):
		w, hgt := fakeSize(strings.TrimPrefix(state, "frames:"))
		h["state"], h["ok"], h["frames"], h["width"], h["height"] = "frames", true, 3, w, hgt
	case state == "no_frames":
		code = 3
	case state == "no_ring":
		code = 4
	case state == "producer_gone":
		code = 6
	case state == "bad_dir":
		h["error"] = "instance dir is not 0700"
		code = 4
	}
	b, _ := json.Marshal(h)
	fmt.Println(string(b))
	return code
}

func fakeSize(s string) (int, int) {
	w, h, _ := strings.Cut(s, "x")
	wi, _ := strconv.Atoi(w)
	hi, _ := strconv.Atoi(h)
	return wi, hi
}

func fakeStream(args []string) int {
	list := os.Getenv("LOUPE_APKSIM_FAKE_STREAM")
	if list == "" {
		list = "wait"
	}
	mode := fakeNext(list, "stream.n")
	fakeLog("enc.log", "stream "+mode+" "+strings.Join(args, " "))
	if mode == "noheader" {
		fmt.Fprintln(os.Stderr, "loupe-apksim-enc: error: encoder failed to start")
		return 5
	}
	size := os.Getenv("LOUPE_APKSIM_FAKE_SIZE")
	if size == "" {
		size = "1080x2400"
	}
	w, h := fakeSize(size)
	out := bufio.NewWriter(os.Stdout)
	name := make([]byte, 64)
	copy(name, "apksim")
	out.Write(name)
	var meta [12]byte
	copy(meta[0:4], "h264")
	binary.BigEndian.PutUint32(meta[4:], uint32(w))
	binary.BigEndian.PutUint32(meta[8:], uint32(h))
	out.Write(meta[:])
	for i := 0; i < 2; i++ {
		var ph [12]byte
		binary.BigEndian.PutUint64(ph[0:], uint64(i*1000)|1<<62) // key frame
		binary.BigEndian.PutUint32(ph[8:], 4)
		out.Write(ph[:])
		out.Write([]byte{0, 0, 0, byte(i)})
	}
	out.Flush()
	switch mode {
	case "exit1":
		return 1
	case "exit6":
		fmt.Fprintln(os.Stderr, "loupe-apksim-enc: error: producer is gone")
		return 6
	}
	in, _ := io.ReadAll(os.Stdin)
	fakeLog("stdin.log", fmt.Sprintf("%x", in))
	return 0
}

// apksimFakes installs the fake android CLI and encoder for one test and
// returns the directory their logs go to.
type apksimFakes struct {
	dir  string // logs
	bin  string
	cli  string
	enc  string
	capl string
}

func newApksimFakes(t *testing.T) *apksimFakes {
	t.Helper()
	// A short root: a unix socket path is limited to 104 bytes on macOS.
	root, err := os.MkdirTemp("", "aks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	root, _ = filepath.EvalSymlinks(root)
	f := &apksimFakes{dir: filepath.Join(root, "log"), bin: filepath.Join(root, "bin")}
	for _, d := range []string{f.dir, f.bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := func(name, role string) string {
		p := filepath.Join(f.bin, name)
		body := fmt.Sprintf("#!/bin/sh\nLOUPE_APKSIM_FAKE_ROLE=%s exec '%s' -test.run='^TestApksimFakeProcess$' -- \"$@\"\n", role, exe)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	f.cli = script("android", "cli")
	f.enc = script(apksimEncName, "enc")
	f.capl = filepath.Join(f.bin, apksimCaptureName)
	if err := os.WriteFile(f.capl, []byte("not really a dylib"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOUPE_APKSIM_FAKE_DIR", f.dir)
	t.Setenv("LOUPE_APKSIM_ENC", f.enc)
	t.Setenv("LOUPE_APKSIM_CAPTURE", f.capl)
	return f
}

func (f *apksimFakes) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(f.dir, name))
	return string(b)
}

func (f *apksimFakes) lines(name string) []string {
	s := strings.TrimSpace(f.read(name))
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

type fakeCLIRecord struct {
	PID  int      `json:"pid"`
	Args []string `json:"args"`
	Env  []string `json:"env"`
}

func (f *apksimFakes) cliRecord(t *testing.T) fakeCLIRecord {
	t.Helper()
	var rec fakeCLIRecord
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := f.lines("cli.json")
		if len(lines) > 0 {
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
				t.Fatal(err)
			}
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake CLI never recorded its start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitGone waits for pid to exit; it fails the test after the bound.
func apksimWaitGone(t *testing.T, pid int, bound time.Duration) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still runs after %s", pid, bound)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// killOnCleanup kills pid's group at the end of the test if it still runs.
func killOnCleanup(t *testing.T, pid int) {
	t.Cleanup(func() {
		if pid > 0 && syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

// execFake starts a fake directly, as a previous loupe would have, in its own
// process group, killed at the end of the test.
func execFake(t *testing.T, path string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(path, args...)
	cmd.SysProcAttr = target.ProcGroupAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killOnCleanup(t, cmd.Process.Pid)
	return cmd
}

func apksimWaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
