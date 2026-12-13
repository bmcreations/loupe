package apksim

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/ios"
)

// apksimLogBufferLines is how many lines the engine's log buffer keeps. Its
// --log-buffer-lines option changes that and loupe does not pass it. A read
// that asks for this many gets the whole buffer.
const apksimLogBufferLines = 20000

// logcat reads the engine's log buffer over the control connection, with
// `logcat -d -t N`.
//
// The buffer holds what the simulator's one process logged through Android's
// log calls, the app's lines and the framework's, as threadtime lines. It is
// the only log a held control connection leaves readable: `adb logcat` asks
// adbd, the engine takes one control connection at a time, and that one is
// loupe's.
//
// It refuses what the control connection cannot give, before sending
// anything. A follow would take the connection for itself: the engine answers
// `logcat -f` with a stream and stops reading commands on that connection.
// The buffer has one process in it, and no command names its package, so
// there is no pid, package or foreground app to narrow by.
//
// Only the line count goes into the command. A tag or text filter is applied
// here, to the whole buffer, so the count is of lines the filter kept.
func (a *Target) logcat(ctx context.Context, q target.LogcatQuery) (*target.Logcat, error) {
	switch {
	case q.Format != "":
		return nil, fmt.Errorf("%w: logcat has no %s format", ios.ErrLogQueryUnsupported, q.Format)
	case q.Follow:
		return nil, fmt.Errorf("%w: an apksim simulator's log is read as a dump; follow is not available", ios.ErrLogQueryUnsupported)
	case q.PID != 0 || q.Package != "" || q.Foreground:
		return nil, fmt.Errorf("%w: an apksim simulator's log is its one app process's; narrow it by tag or text", ios.ErrLogQueryUnsupported)
	}
	if a.proc.Status().State != "running" {
		return nil, fmt.Errorf("%w: %s", ErrNotRunning, a.name)
	}
	whole := q.Lines <= 0 || q.Filtered() || !q.Since.IsZero()
	n := q.Lines
	if whole {
		n = apksimLogBufferLines
	}
	raw, err := a.do(ctx, "logcat -d -t "+strconv.Itoa(n))
	if err != nil {
		return nil, err
	}
	if !q.Since.IsZero() {
		raw = apksimLogSince(raw, q.Since, time.Now())
	}
	log := target.FilterLog(io.NopCloser(bytes.NewReader(raw)), target.NewLogFilter(q, android.ParseThreadtime))
	if whole && q.Lines > 0 {
		lines, err := target.LastLines(log, q.Lines)
		if err != nil {
			return nil, err
		}
		log = io.NopCloser(bytes.NewReader(target.JoinLines(lines)))
	}
	return &target.Logcat{ReadCloser: log}, nil
}

// apksimLogSince drops the lines logged before since. A line with no time
// stays.
func apksimLogSince(raw []byte, since, now time.Time) []byte {
	out := make([]byte, 0, len(raw))
	r := bufio.NewReaderSize(bytes.NewReader(raw), 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if at, ok := apksimLogTime(line, now); !ok || !at.Before(since) {
			out = append(out, line...)
		}
		if err != nil {
			return out
		}
	}
}

// apksimLogStamp is the time that starts a line of the engine's log.
const apksimLogStamp = "01-02 15:04:05.000"

// apksimLogTime is when a line was logged. The engine stamps a line from the
// host's clock in the host's zone, with no year, so the year is now's, or the
// one before when that would put the line more than a day ahead of now.
func apksimLogTime(line []byte, now time.Time) (time.Time, bool) {
	if len(line) <= len(apksimLogStamp) || line[len(apksimLogStamp)] != ' ' {
		return time.Time{}, false
	}
	at, err := time.ParseInLocation(apksimLogStamp, string(line[:len(apksimLogStamp)]), now.Location())
	if err != nil {
		return time.Time{}, false
	}
	in := func(year int) time.Time {
		return time.Date(year, at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), at.Nanosecond(), now.Location())
	}
	if at = in(now.Year()); at.After(now.AddDate(0, 0, 1)) {
		at = in(now.Year() - 1)
	}
	return at, true
}
