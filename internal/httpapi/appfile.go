package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/bmcreations/loupe/internal/target"
)

// maxAppFileBytes bounds a PUT /api/app-file body.
const maxAppFileBytes = 64 << 20

// appFileTimeout bounds one copy. devicectl moved about 200 KB in 0.6s to
// and 3s from a phone over Wi-Fi; 64 MiB over a slow link takes minutes.
const appFileTimeout = 5 * time.Minute

// AppFileResponse is what PUT /api/app-file answers.
type AppFileResponse struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// handleAppFile writes (PUT) or reads (GET) one file in an app's data
// container on a physical iPhone: ?package=<bundle>&path=<relative path>.
// It needs the token and no claim, since it does not drive the screen.
// Neither the body nor the file is traced, only its size.
func (s *Server) handleAppFile(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	af, ok := t.(target.AppFiler)
	if !ok {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{
			Error: fmt.Sprintf("app files are not supported on %s", t.Kind()),
		})
		return
	}
	q := r.URL.Query()
	app, rel := q.Get("package"), q.Get("path")
	if err := af.CheckAppFile(app, rel); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}
	dir, err := os.MkdirTemp("", "loupe-appfile")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	defer os.RemoveAll(dir)
	local := filepath.Join(dir, "f")
	ctx, cancel := context.WithTimeout(r.Context(), appFileTimeout)
	defer cancel()

	start := time.Now()
	trace := func(action string, n int64, err error) {
		s.traceInputWith(r, t.ID(), action, inputCaller{}, err, map[string]any{
			"package": app, "path": rel, "bytes": n, "ms": time.Since(start).Milliseconds(),
		})
	}
	fail := func(action string, err error) {
		trace(action, 0, err)
		status := http.StatusBadGateway
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, target.ErrAppNotInstalled) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
	}

	if r.Method == http.MethodGet {
		if err := af.GetAppFile(ctx, app, rel, local); err != nil {
			fail("app-file-get", err)
			return
		}
		f, err := os.Open(local)
		if err != nil {
			fail("app-file-get", err)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			fail("app-file-get", err)
			return
		}
		trace("app-file-get", fi.Size(), nil)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
		w.WriteHeader(http.StatusOK)
		io.Copy(w, f)
		return
	}

	tooBig := func() {
		writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{
			Error: fmt.Sprintf("the body is over %d bytes", maxAppFileBytes),
		})
	}
	if r.ContentLength > maxAppFileBytes {
		tooBig()
		return
	}
	f, err := os.Create(local)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, maxAppFileBytes))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			tooBig()
			return
		}
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "reading the body: " + err.Error()})
		return
	}
	if err := af.PutAppFile(ctx, app, rel, local); err != nil {
		fail("app-file-put", err)
		return
	}
	trace("app-file-put", n, nil)
	writeJSON(w, http.StatusOK, AppFileResponse{Path: rel, Bytes: n})
}
