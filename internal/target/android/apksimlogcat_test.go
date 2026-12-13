//go:build !windows

package android

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// engineLogLine is a line as the engine's log buffer formats one: the time,
// then "%5d %5d %c %-8s: %s".
func engineLogLine(stamp string, level byte, tag, msg string) string {
	return fmt.Sprintf("%s %5d %5d %c %-8s: %s\n", stamp, 4242, 4250, level, tag, msg)
}

const apksimTestLog = "12-12 23:04:01.100  4242  4250 I Probe   : created\n" +
	"12-12 23:04:02.200  4242  4250 D ActivityThread: resumed\n" +
	"12-12 23:04:03.300  4242  4251 W Probe   : slow frame\n" +
	"12-12 23:04:04.400  4242  4251 E DisplayProbe: density 420\n"

func readLogcat(t *testing.T, a *APKSim, q target.LogcatQuery) string {
	t.Helper()
	log, err := a.Logcat(context.Background(), q)
	if err != nil {
		t.Fatalf("Logcat(%+v): %v", q, err)
	}
	defer log.Close()
	if log.PID != 0 || log.Package != "" || log.Cut != "" {
		t.Errorf("Logcat(%+v) = pid %d, package %q, cut %q; the buffer names none", q, log.PID, log.Package, log.Cut)
	}
	b, err := io.ReadAll(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEngineLogLineIsTheTestLogsFormat(t *testing.T) {
	want := "12-12 23:04:01.100  4242  4250 I Probe   : created\n"
	if got := engineLogLine("12-12 23:04:01.100", 'I', "Probe", "created"); got != want {
		t.Fatalf("engineLogLine = %q, want %q", got, want)
	}
}

func TestAPKSimLogcatDumpsTheLastLines(t *testing.T) {
	a, srv := newTestAPKSim(t, func(int, string) string { return okReply(apksimTestLog) })
	if got := readLogcat(t, a, target.LogcatQuery{Lines: 500}); got != apksimTestLog {
		t.Errorf("dump = %q", got)
	}
	if got := srv.commands(); !slices.Equal(got, []string{"logcat -d -t 500"}) {
		t.Errorf("sent %q", got)
	}
}

func TestAPKSimLogcatFiltersTheWholeBufferOnTheHost(t *testing.T) {
	a, srv := newTestAPKSim(t, func(int, string) string { return okReply(apksimTestLog) })
	for _, c := range []struct {
		q    target.LogcatQuery
		want []string
	}{
		{target.LogcatQuery{Lines: 500, Tag: "probe"}, []string{"created", "slow frame"}},
		{target.LogcatQuery{Lines: 1, Tag: "Probe"}, []string{"slow frame"}},
		{target.LogcatQuery{Lines: 500, Text: "DENSITY"}, []string{"density 420"}},
		{target.LogcatQuery{Lines: 500, Tag: "Probe", Text: "frame"}, []string{"slow frame"}},
		{target.LogcatQuery{Lines: 500, Tag: "Probe; quit"}, nil},
	} {
		var got []string
		for _, l := range strings.Split(strings.TrimSuffix(readLogcat(t, a, c.q), "\n"), "\n") {
			if _, msg, ok := strings.Cut(l, ": "); ok {
				got = append(got, msg)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("tag %q text %q lines %d kept %q, want %q", c.q.Tag, c.q.Text, c.q.Lines, got, c.want)
		}
	}
	// A filter never reaches the engine: every read asked for the buffer.
	for _, cmd := range srv.commands() {
		if cmd != "logcat -d -t 20000" {
			t.Errorf("sent %q", cmd)
		}
	}
	if n := srv.conns.Load(); n != 1 {
		t.Errorf("%d control connections, want the one reused", n)
	}
}

func TestAPKSimLogcatWithoutACountIsTheWholeBuffer(t *testing.T) {
	a, srv := newTestAPKSim(t, func(int, string) string { return okReply(apksimTestLog) })
	if got := readLogcat(t, a, target.LogcatQuery{}); got != apksimTestLog {
		t.Errorf("dump = %q", got)
	}
	if got := srv.commands(); !slices.Equal(got, []string{"logcat -d -t 20000"}) {
		t.Errorf("sent %q", got)
	}
}

func TestAPKSimLogcatSinceDropsOlderLines(t *testing.T) {
	a, srv := newTestAPKSim(t, func(int, string) string {
		now := time.Now()
		return okReply(
			engineLogLine(now.Add(-2*time.Hour).Format(apksimLogStamp), 'I', "Probe", "old") +
				"--------- beginning of main\n" +
				engineLogLine(now.Add(-time.Minute).Format(apksimLogStamp), 'I', "Probe", "new") +
				engineLogLine(now.Format(apksimLogStamp), 'I', "Probe", "newest"))
	})
	got := readLogcat(t, a, target.LogcatQuery{Lines: 1, Since: time.Now().Add(-time.Hour)})
	if !strings.HasSuffix(got, ": newest\n") || strings.Count(got, "\n") != 1 {
		t.Errorf("since with one line = %q", got)
	}
	got = readLogcat(t, a, target.LogcatQuery{Lines: 500, Since: time.Now().Add(-time.Hour)})
	if strings.Contains(got, ": old\n") || !strings.Contains(got, ": new\n") || !strings.Contains(got, "beginning of main") {
		t.Errorf("since = %q", got)
	}
	for _, cmd := range srv.commands() {
		if cmd != "logcat -d -t 20000" {
			t.Errorf("sent %q", cmd)
		}
	}
}

func TestApksimLogTimeReadsTheHostsZoneAndPicksTheYear(t *testing.T) {
	zone := time.FixedZone("host", -5*3600)
	now := time.Date(2027, 1, 1, 0, 0, 30, 0, zone)
	for _, c := range []struct {
		line string
		want time.Time
	}{
		{"01-01 00:00:10.250  4242  4250 I Probe   : this year", time.Date(2027, 1, 1, 0, 0, 10, 250e6, zone)},
		{"12-31 23:59:59.999  4242  4250 I Probe   : last year", time.Date(2026, 12, 31, 23, 59, 59, 999e6, zone)},
		{"01-01 12:00:00.000  4242  4250 I Probe   : a clock ahead of loupe's", time.Date(2027, 1, 1, 12, 0, 0, 0, zone)},
	} {
		got, ok := apksimLogTime([]byte(c.line), now)
		if !ok || !got.Equal(c.want) {
			t.Errorf("%q = %v, %v; want %v", c.line, got, ok, c.want)
		}
	}
	for _, line := range []string{"", "--------- beginning of main", "12-31 23:59:59.999", "ab-cd 23:59:59.999  4242  4250 I Probe   : x"} {
		if got, ok := apksimLogTime([]byte(line), now); ok {
			t.Errorf("%q has a time %v", line, got)
		}
	}
}

func TestAPKSimLogcatRefusesWhatTheBufferCannotGive(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	for name, q := range map[string]target.LogcatQuery{
		"follow":     {Lines: 500, Follow: true},
		"format":     {Lines: 500, Format: ios.LogFormatNDJSON},
		"pid":        {Lines: 500, PID: 4242},
		"package":    {Lines: 500, Package: "dev.bmcreations.displayprobe"},
		"foreground": {Lines: 500, Foreground: true},
	} {
		if log, err := a.Logcat(context.Background(), q); !errors.Is(err, ios.ErrLogQueryUnsupported) {
			t.Errorf("%s: %v, %v; want ErrLogQueryUnsupported", name, log, err)
		}
	}
	if got := srv.commands(); len(got) != 0 {
		t.Errorf("a refused read sent %q", got)
	}
	if n := srv.conns.Load(); n != 0 {
		t.Errorf("a refused read opened %d control connections", n)
	}
}

func TestAPKSimLogcatSurfacesARefusalAndReadsAgain(t *testing.T) {
	a, srv := newTestAPKSim(t, func(n int, _ string) string {
		if n == 1 {
			return "ERR logcat: no log buffer in this process\n"
		}
		return okReply(apksimTestLog)
	})
	_, err := a.Logcat(context.Background(), target.LogcatQuery{Lines: 500})
	var re *ApksimReplyError
	if !errors.As(err, &re) || re.Line != "ERR logcat: no log buffer in this process" {
		t.Fatalf("Logcat = %v, want the engine's refusal", err)
	}
	if got := readLogcat(t, a, target.LogcatQuery{Lines: 500}); got != apksimTestLog {
		t.Errorf("dump after a refusal = %q", got)
	}
	if got := srv.commands(); !slices.Equal(got, []string{"logcat -d -t 500", "logcat -d -t 500"}) {
		t.Errorf("sent %q", got)
	}
}

func TestAPKSimLogcatNeedsARunningSimulator(t *testing.T) {
	a, srv := newTestAPKSim(t, okAll)
	a.proc.mu.Lock()
	a.proc.run = nil
	a.proc.mu.Unlock()
	if _, err := a.Logcat(context.Background(), target.LogcatQuery{Lines: 500}); !errors.Is(err, ErrApksimNotRunning) {
		t.Fatalf("Logcat while stopped: %v", err)
	}
	if got := srv.commands(); len(got) != 0 {
		t.Errorf("a stopped simulator was sent %q", got)
	}
}

// The simulator's adb entry does not have to be listed: the read does not go
// through adb.
func TestAPKSimLogcatDoesNotWaitForAdb(t *testing.T) {
	a, _ := newTestAPKSim(t, func(int, string) string { return okReply(apksimTestLog) })
	if st := a.proc.Status(); st.Listed {
		t.Fatalf("the test simulator is listed by adb: %+v", st)
	}
	if got := readLogcat(t, a, target.LogcatQuery{Lines: 500}); got != apksimTestLog {
		t.Errorf("dump = %q", got)
	}
}
