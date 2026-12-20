//go:build !windows

package apksim

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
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
	"github.com/bmcreations/loupe/internal/target/android"
)

// The fakes are this test binary, run through a script named for what it
// stands in for: `android` (the CLI and its engine) and `loupe-apksim-enc`.
// The script sets LOUPE_APKSIM_FAKE_ROLE and execs the binary with
// -test.run selecting TestApksimFakeProcess, so the fake's pid is the script's.
// Scenarios come from the environment the parent test sets.
//
//	LOUPE_APKSIM_FAKE_DIR      where fakes write their logs
//	LOUPE_APKSIM_FAKE_CLI      listen | wrongport | exit | stubborn | silent |
//	                           stalled | gated | nofirstapp | forkadbd
//	LOUPE_APKSIM_FAKE_BIND     set: the CLI accepts on its --port as it prints
//	                           its listening line
//	LOUPE_APKSIM_FAKE_CHILD    before | after: when forkadbd's child binds
//	LOUPE_APKSIM_FAKE_SOCK     the control socket the engine serves
//	LOUPE_APKSIM_FAKE_HEALTH   comma list of health replies, one per call, the
//	                           last repeated: frames:WxH, no_frames, no_ring,
//	                           producer_gone, bad_dir, or
//	                           no_frames:pid=P:fmt=N:small=N:replaced=N for a
//	                           live producer's counters
//	LOUPE_APKSIM_FAKE_STREAM   comma list, one per stream helper started:
//	                           wait | exit1 | exit6 | noheader, and
//	                           config-wait | config-exit1, which send a
//	                           parameter set at PTS 0 before the frames
//	LOUPE_APKSIM_FAKE_SIZE     the stream header's WxH
//	LOUPE_APKSIM_FAKE_CHECK    fail makes -check fail
//	LOUPE_APKSIM_FAKE_SNAPSHOT comma list, one per -snapshot call: a fakePNG
//	                           spec, or exitN; unset, -snapshot exits 4 with
//	                           no frame
//	LOUPE_APKSIM_FAKE_CAPS     what -caps prints; unset, every capability
//	                           loupe needs but idle, so a stream opens
//	                           only on a frame. A helper given -idle WxH
//	                           sends that size and two frames, then two more
//	                           on each 0x82, logged as "attach" in enc.log
//	LOUPE_APKSIM_FAKE_SCREENSHOT a fakePNG spec the engine's `screenshot`
//	                           answers with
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
	case "adbd":
		os.Exit(fakeLateAdbd(args))
	}
	os.Exit(99)
}

// fakeBind accepts on adb port port, as adbd does from its listening line.
func fakeBind(port int) {
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "bind %d: %v\n", port, err)
		os.Exit(5)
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
}

// fakeForkOnTerm is the launcher that forks adbd as SIGTERM arrives: the
// child misses the signal sent to the group and outlives the launcher. With
// LOUPE_APKSIM_FAKE_CHILD=before the child binds before the launcher exits,
// otherwise after. The child's pid goes to child.pid.
func fakeForkOnTerm(port int) int {
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	fakeLog("term.armed", "")
	<-term
	exe, err := os.Executable()
	if err != nil {
		return 6
	}
	child := exec.Command(exe, "-test.run=^TestApksimFakeProcess$", "--", "--port", strconv.Itoa(port))
	child.Env = append(os.Environ(), "LOUPE_APKSIM_FAKE_ROLE=adbd")
	if err := child.Start(); err != nil {
		return 7
	}
	fakeLog("child.pid", strconv.Itoa(child.Process.Pid))
	if os.Getenv("LOUPE_APKSIM_FAKE_CHILD") == "before" {
		bound := filepath.Join(os.Getenv("LOUPE_APKSIM_FAKE_DIR"), "child.bound")
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(bound); err == nil {
				break
			}
		}
	}
	return 0
}

// fakeLateAdbd is the adbd fakeForkOnTerm forks. After the launcher has
// exited it waits a moment before it binds.
func fakeLateAdbd(args []string) int {
	port, _ := strconv.Atoi(flagValue(args, "--port"))
	if os.Getenv("LOUPE_APKSIM_FAKE_CHILD") != "before" {
		time.Sleep(150 * time.Millisecond)
	}
	fakeBind(port)
	fakeLog("child.bound", "")
	for {
		time.Sleep(time.Hour)
	}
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
		if os.Getenv("LOUPE_APKSIM_FAKE_BIND") != "" {
			fakeBind(p)
		}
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
	case "stalled":
		// Serves its socket but never answers a request.
		fakeServe()
		listening(port, serial)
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
	case "nofirstapp":
		// adbd listens at once; the engine serves its socket only once the
		// test writes "go", as the first app would start it.
		listening(port, serial)
		gate := filepath.Join(os.Getenv("LOUPE_APKSIM_FAKE_DIR"), "go")
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		fakeServe()
	case "forkadbd":
		return fakeForkOnTerm(port)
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
					cmd := strings.TrimSpace(line)
					fakeLog("ctl.log", cmd)
					if os.Getenv("LOUPE_APKSIM_FAKE_CLI") == "stalled" {
						continue
					}
					if cmd == "screenshot" {
						if spec := os.Getenv("LOUPE_APKSIM_FAKE_SCREENSHOT"); spec != "" {
							png := fakePNG(spec)
							fmt.Fprintf(c, "OK %d\n", len(png))
							c.Write(png)
							continue
						}
					}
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
		if c := os.Getenv("LOUPE_APKSIM_FAKE_CAPS"); c != "" {
			fmt.Println(c)
			return 0
		}
		fmt.Println("health remove bitrate resize snapshot")
		return 0
	case has("-snapshot"):
		list := os.Getenv("LOUPE_APKSIM_FAKE_SNAPSHOT")
		if list == "" {
			list = "exit4"
		}
		mode := fakeNext(list, "snapshot.n")
		fakeLog("enc.log", "snapshot "+mode+" ring="+flagValue(args, "-ring")+" wait="+flagValue(args, "-wait"))
		if code, ok := strings.CutPrefix(mode, "exit"); ok {
			n, _ := strconv.Atoi(code)
			fmt.Fprintln(os.Stderr, "loupe-apksim-enc: error: snapshot "+mode)
			return n
		}
		os.Stdout.Write(fakePNG(mode))
		return 0
	case has("-check"):
		if os.Getenv("LOUPE_APKSIM_FAKE_CHECK") == "fail" {
			fmt.Fprintln(os.Stderr, "loupe-apksim-enc: error: no screen capture")
			return 1
		}
		return 0
	case has("-remove"):
		fakeLog("enc.log", "remove "+flagValue(args, "-ring"))
		// LOUPE_APKSIM_FAKE_REMOVE_GATE holds the removal until that file
		// exists, so a test can act while teardown is between its start and
		// unpublishing the run.
		if gate := os.Getenv("LOUPE_APKSIM_FAKE_REMOVE_GATE"); gate != "" {
			for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(gate); err == nil {
					break
				}
			}
		}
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
	case strings.HasPrefix(state, "no_frames:"):
		// no_frames:pid=P:fmt=N:small=N:replaced=N, a live producer's counters.
		h["state"], h["producer_alive"] = "no_frames", true
		keys := map[string]string{"pid": "producer_pid", "fmt": "ignored_format", "small": "ignored_small", "replaced": "rings_replaced"}
		for _, kv := range strings.Split(strings.TrimPrefix(state, "no_frames:"), ":") {
			k, v, _ := strings.Cut(kv, "=")
			n, _ := strconv.Atoi(v)
			h[keys[k]] = n
		}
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

// fakePNG draws "WxH:RRGGBB[:ROWS:RRGGBB]": a solid picture, the top ROWS rows
// in the second colour.
func fakePNG(spec string) []byte {
	parts := strings.Split(spec, ":")
	w, h := fakeSize(parts[0])
	rgb := func(s string) color.NRGBA {
		v, _ := strconv.ParseUint(s, 16, 32)
		return color.NRGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xff}
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	fill := rgb(parts[1])
	rows, top := 0, fill
	if len(parts) == 4 {
		rows, _ = strconv.Atoi(parts[2])
		top = rgb(parts[3])
	}
	for y := 0; y < h; y++ {
		c := fill
		if y < rows {
			c = top
		}
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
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
	idle := ""
	for i, a := range args {
		if a == "-idle" && i+1 < len(args) {
			idle = args[i+1]
		}
	}
	if idle != "" {
		w, h = fakeSize(idle) // the black picture's size, as the helper sends it
	}
	out := bufio.NewWriter(os.Stdout)
	name := make([]byte, 64)
	copy(name, "apksim")
	out.Write(name)
	var meta [12]byte
	copy(meta[0:4], "h264")
	binary.BigEndian.PutUint32(meta[4:], uint32(w))
	binary.BigEndian.PutUint32(meta[8:], uint32(h))
	out.Write(meta[:])
	mode, config := strings.CutPrefix(mode, "config-")
	if config {
		var ph [12]byte
		binary.BigEndian.PutUint64(ph[0:], 1<<63) // a parameter set, PTS 0
		binary.BigEndian.PutUint32(ph[8:], 4)
		out.Write(ph[:])
		out.Write([]byte{0, 0, 0, 0xff})
	}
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
	if idle != "" {
		// Read as the helper does, so 0x82 is seen when it arrives: log it
		// and send two more frames, as the engine's would follow.
		var in []byte
		b := make([]byte, 1)
		for {
			if n, err := os.Stdin.Read(b); n == 0 || err != nil {
				break
			}
			in = append(in, b[0])
			if b[0] == 0x82 {
				fakeLog("enc.log", "attach")
				for i := 2; i < 4; i++ {
					var ph [12]byte
					binary.BigEndian.PutUint64(ph[0:], uint64(i*1000)|1<<62)
					binary.BigEndian.PutUint32(ph[8:], 4)
					os.Stdout.Write(append(ph[:], 0, 0, 0, byte(i)))
				}
			}
		}
		fakeLog("stdin.log", fmt.Sprintf("%x", in))
		return 0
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

// flagValue returns the value of flag in args, as `flag v` or `flag=v`.
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
	}
	return ""
}

// TestMain keeps the port allocator of every test here off adb's range and
// off the lock files of a loupe running on this Mac.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "loupe-apksim-ports-")
	if err != nil {
		panic(err)
	}
	restore := android.FakePorts(6400, 6430, dir)
	code := m.Run()
	restore()
	os.RemoveAll(dir)
	os.Exit(code)
}

// realPorts makes boots in this test take their port from the real allocator,
// on a one-pair range at which nothing accepts, and returns its console port.
// adb lists what the file "devices" in the fake directory says, one
// "serial\tstate" row a line.
func (e *apksimTestEnv) realPorts(t *testing.T) int {
	t.Helper()
	port := 0
	for p := 6440; p < 7000 && port == 0; p += 2 {
		if !apksimAdbdAnswers(p) && !apksimAdbdAnswers(p+1) {
			port = p
		}
	}
	if port == 0 {
		t.Skip("no free pair between 6440 and 7000")
	}
	restore := android.FakePorts(port, port, filepath.Join(t.TempDir(), "locks"))
	apksimReservePort = android.ReservePort // newApksimTestEnv puts the fake back
	adb := filepath.Join(e.f.bin, "adb")
	script := fmt.Sprintf("#!/bin/sh\nprintf 'List of devices attached\\n'\ncat '%s' 2>/dev/null\nexit 0\n", filepath.Join(e.f.dir, "devices"))
	if err := os.WriteFile(adb, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e.rt.cfg.ADB = android.ADB{Path: adb}
	t.Cleanup(func() {
		android.ReleasePort(port)
		restore()
	})
	return port
}

// adbLists sets what the fake adb lists.
func (e *apksimTestEnv) adbLists(t *testing.T, rows ...string) {
	t.Helper()
	body := ""
	for _, r := range rows {
		body += r + "\n"
	}
	if err := os.WriteFile(filepath.Join(e.f.dir, "devices"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
