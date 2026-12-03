package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// pullTimeout bounds one pull. Three 16 MB traces came off a phone over
// USB in a few seconds; a large folder over Wi-Fi takes minutes.
const pullTimeout = 10 * time.Minute

// handleFiles answers GET /api/files?target=<id>&path=<p>[&package=<app>]
// with a file a test left on the device, read-only. A file comes back as
// its bytes; a folder as a tar of the folders and regular files in it,
// each under the folder's own name, with links and anything else left
// out. Where a target may be read is the target's own rule
// (target.DeviceFiler): on Android an instrumentation or debuggable
// package's Android/media folder, on iOS a development app's container.
//
// Unlike the other reads, it is refused on a target marked hands off or
// claimed by another agent: it reaches into the device's storage, not
// only its screen. A person at the phone does not hold it off.
func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	app, p := q.Get("package"), q.Get("path")
	start := time.Now()
	trace := func(n int64, dir bool, skipped int, err error) {
		s.traceInputWith(r, t.ID(), "pull", inputCaller{}, err, map[string]any{
			"package": app, "path": p, "dir": dir, "bytes": n, "skipped": skipped,
			"ms": time.Since(start).Milliseconds(),
		})
	}
	refuse := func(status int, err error) {
		trace(0, false, 0, err)
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
	}

	df, ok := t.(target.DeviceFiler)
	if !ok {
		refuse(http.StatusNotImplemented, fmt.Errorf("pulling files is not supported on %s", t.Kind()))
		return
	}
	if p == "" && app == "" {
		refuse(http.StatusBadRequest, errors.New("missing ?path="))
		return
	}
	if err := df.CheckDevicePath(app, p); err != nil {
		refuse(http.StatusBadRequest, err)
		return
	}
	if !s.arbitrate(w, r, t.ID(), "pull", s.inputCaller(r, t.ID())) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), pullTimeout)
	defer cancel()
	f, err := df.OpenDeviceFile(ctx, app, p)
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, target.ErrPathOutOfScope):
			status = http.StatusForbidden
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, target.ErrAppNotInstalled):
			status = http.StatusNotFound
		}
		refuse(status, err)
		return
	}
	defer f.Body.Close()

	// The status goes out with the first byte, so a read that fails before
	// any (a file the device would not read, a folder it sent no tar for)
	// is still a clean JSON error.
	lw := &lazyWriter{w: w, start: func() {
		name := path.Base(f.Path)
		if f.Dir {
			w.Header().Set("Content-Type", "application/x-tar")
			name += ".tar"
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
		}
		w.Header().Set("X-Loupe-Path", f.Path)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		w.WriteHeader(http.StatusOK)
	}}
	var n int64
	skipped := 0
	if f.Dir {
		var st target.TarStats
		st, err = target.CopySafeTar(lw, f.Body, path.Base(f.Path))
		n, skipped = st.Bytes, len(st.Skipped)
	} else {
		n, err = io.Copy(lw, f.Body)
	}
	if err == nil {
		// An empty file writes nothing, so its headers go out here.
		lw.begin()
	}
	trace(n, f.Dir, skipped, err)
	if err == nil {
		return
	}
	if !lw.started {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	// Mid-body there is no status left to send. Abort the connection, so
	// the client sees a cut response rather than a short one that looks
	// whole.
	panic(http.ErrAbortHandler)
}

// lazyWriter calls start before its first write.
type lazyWriter struct {
	w       io.Writer
	start   func()
	started bool
}

func (l *lazyWriter) begin() {
	if !l.started {
		l.started = true
		l.start()
	}
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	l.begin()
	return l.w.Write(p)
}
