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
	"sort"
	"strconv"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// pullTimeout bounds one pull. Three 16 MB traces came off a phone over
// USB in a few seconds; a large folder over Wi-Fi takes minutes.
const pullTimeout = 10 * time.Minute

// listTimeout bounds one listing: one stat over one folder.
const listTimeout = 30 * time.Second

// A listing answers at most listLimitMax entries, listLimitDefault when
// ?limit= is not given. 500 compact lines is about what an agent should
// take in one call; total still counts every entry.
const (
	listLimitDefault = 500
	listLimitMax     = 5000
)

// FilesListResponse is GET /api/files?list=1: one level of a folder.
type FilesListResponse struct {
	// Path is the folder, with its symlinks resolved.
	Path string `json:"path"`
	// Entries are sorted by name, at most limit of them.
	Entries []FilesEntry `json:"entries"`
	// Total is how many entries the folder has, before the limit, not
	// counting Skipped.
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
	// Skipped counts names left out because the path pattern refuses
	// them, so they could not be pulled by name.
	Skipped int `json:"skipped"`
}

// FilesEntry is one name in a folder. A symlink is reported as one, not
// followed.
type FilesEntry struct {
	Name string `json:"name"`
	// Type is file, dir, symlink or other.
	Type string `json:"type"`
	Size int64  `json:"size"`
	// Modified is the last modification, in Unix seconds.
	Modified int64 `json:"modified"`
}

// handleFiles answers GET /api/files?target=<id>&path=<p>[&package=<app>]
// with a file a test left on the device, read-only. A file comes back as
// its bytes; a folder as a tar of the folders and regular files in it,
// each under the folder's own name, with links and anything else left
// out. Where a target may be read is the target's own rule
// (target.DeviceFiler): on Android what adb pull reads plus a debuggable
// app's data, on iOS a development app's container. With list=1 a folder
// answers FilesListResponse instead, one level (target.DeviceLister).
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
	list := q.Get("list") == "1"
	start := time.Now()
	entries := 0
	trace := func(n int64, dir bool, skipped int, err error) {
		fields := map[string]any{
			"package": app, "path": p, "dir": dir, "bytes": n, "skipped": skipped,
			"ms": time.Since(start).Milliseconds(),
		}
		if list {
			fields["list"] = true
			fields["entries"] = entries
		}
		s.traceInputWith(r, t.ID(), "pull", inputCaller{}, err, fields)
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
	limit := listLimitDefault
	if list {
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > listLimitMax {
				refuse(http.StatusBadRequest, fmt.Errorf("limit must be 1 to %d", listLimitMax))
				return
			}
			limit = n
		}
		if _, ok := t.(target.DeviceLister); !ok {
			refuse(http.StatusNotImplemented, fmt.Errorf("listing files is not supported on %s", t.Kind()))
			return
		}
	}
	asked := map[string]any{"package": app, "path": p}
	if list {
		asked["list"] = true
	}
	if !s.arbitrateWith(w, r, t.ID(), "pull", s.inputCaller(r, t.ID()), asked) {
		return
	}
	if list {
		ctx, cancel := context.WithTimeout(r.Context(), listTimeout)
		defer cancel()
		l, err := t.(target.DeviceLister).ListDeviceDir(ctx, app, p)
		if err != nil {
			refuse(fileErrStatus(err), err)
			return
		}
		sort.Slice(l.Entries, func(i, j int) bool { return l.Entries[i].Name < l.Entries[j].Name })
		resp := FilesListResponse{Path: l.Path, Total: len(l.Entries), Skipped: l.Skipped, Entries: []FilesEntry{}}
		for i, e := range l.Entries {
			if i == limit {
				resp.Truncated = true
				break
			}
			resp.Entries = append(resp.Entries, FilesEntry{Name: e.Name, Type: e.Type, Size: e.Size, Modified: e.Modified})
		}
		entries = resp.Total
		trace(0, true, l.Skipped, nil)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), pullTimeout)
	defer cancel()
	f, err := df.OpenDeviceFile(ctx, app, p)
	if err != nil {
		refuse(fileErrStatus(err), err)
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
	if err == nil && f.Dir {
		// CopySafeTar stops at the tar's end marker, short of the stream's
		// EOF. Close reports the command's exit only for a stream read to
		// its end, so read on.
		_, err = io.Copy(io.Discard, f.Body)
	}
	// A stream that ended whole can still have come from a command that
	// failed, or from one the request's end killed, which a tar cut at a
	// block boundary reads as a normal end.
	if cerr := f.Body.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = ctx.Err()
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

// fileErrStatus is the status for a target's refusal to read or list.
func fileErrStatus(err error) int {
	switch {
	case errors.Is(err, target.ErrPathOutOfScope):
		return http.StatusForbidden
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, target.ErrAppNotInstalled):
		return http.StatusNotFound
	case errors.Is(err, target.ErrNotAFolder):
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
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
