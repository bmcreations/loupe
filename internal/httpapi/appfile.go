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
	"github.com/bmcreations/loupe/internal/target/ios"
)

// maxAppFileBytes bounds a PUT /api/app-file body.
const maxAppFileBytes = 64 << 20

// appFileTimeout bounds one copy. A 1 MiB file took about 0.6s each way
// over Wi-Fi; 64 MiB over a slow link takes minutes.
const appFileTimeout = 5 * time.Minute

// AppFileResponse is what PUT /api/app-file answers.
type AppFileResponse struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// handleAppFile writes (PUT) or reads (GET) one file in an app's data
// container on a physical iPhone: ?package=<bundle>&path=<relative path>.
// It needs the token and no claim, since it does not drive the screen.
// Neither the body nor the file is traced, only its size; every answer,
// refusals included, is.
func (s *Server) handleAppFile(w http.ResponseWriter, r *http.Request) {
	t, ok := s.agentTarget(w, r)
	if !ok {
		return
	}
	action := "app-file-put"
	if r.Method == http.MethodGet {
		action = "app-file-get"
	}
	q := r.URL.Query()
	app, rel := q.Get("package"), q.Get("path")
	start := time.Now()
	trace := func(n int64, err error) {
		extra := map[string]any{
			"package": app, "path": rel, "bytes": n, "ms": time.Since(start).Milliseconds(),
		}
		if _, cached := errors.AsType[ios.CachedAppFileError](err); cached {
			extra["cached"] = true
		}
		s.traceInputWith(r, t.ID(), action, inputCaller{}, err, extra)
	}
	// refuse traces a refusal and answers it, so every one is in the trace,
	// not only the device's failures.
	refuse := func(status int, err error) {
		trace(0, err)
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
	}
	fail := func(err error) {
		status := http.StatusBadGateway
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, target.ErrAppNotInstalled) {
			status = http.StatusNotFound
		}
		refuse(status, err)
	}

	af, ok := t.(target.AppFiler)
	if !ok {
		refuse(http.StatusBadRequest, fmt.Errorf("app files are not supported on %s", t.Kind()))
		return
	}
	if err := af.CheckAppFile(app, rel); err != nil {
		refuse(http.StatusBadRequest, err)
		return
	}
	dir, err := os.MkdirTemp("", "loupe-appfile")
	if err != nil {
		refuse(http.StatusInternalServerError, err)
		return
	}
	defer os.RemoveAll(dir)
	local := filepath.Join(dir, "f")
	ctx, cancel := context.WithTimeout(r.Context(), appFileTimeout)
	defer cancel()

	if r.Method == http.MethodGet {
		// No size cap: the copy to this Mac is done before loupe knows the
		// size, so a cap would refuse a file already paid for. The answer
		// streams from disk.
		if err := af.GetAppFile(ctx, app, rel, local); err != nil {
			fail(err)
			return
		}
		f, err := os.Open(local)
		if err != nil {
			fail(err)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			fail(err)
			return
		}
		if !fi.Mode().IsRegular() {
			// devicectl copies a folder whole; this route answers one file.
			refuse(http.StatusBadRequest, fmt.Errorf("%s in %s is a folder, not a file", rel, app))
			return
		}
		trace(fi.Size(), nil)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
		w.WriteHeader(http.StatusOK)
		io.Copy(w, f)
		return
	}

	tooBig := fmt.Errorf("the body is over %d bytes", maxAppFileBytes)
	if r.ContentLength > maxAppFileBytes {
		refuse(http.StatusRequestEntityTooLarge, tooBig)
		return
	}
	f, err := os.Create(local)
	if err != nil {
		refuse(http.StatusInternalServerError, err)
		return
	}
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, maxAppFileBytes))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			refuse(http.StatusRequestEntityTooLarge, tooBig)
			return
		}
		refuse(http.StatusBadRequest, fmt.Errorf("reading the body: %w", err))
		return
	}
	if err := af.PutAppFile(ctx, app, rel, local); err != nil {
		fail(err)
		return
	}
	trace(n, nil)
	writeJSON(w, http.StatusOK, AppFileResponse{Path: rel, Bytes: n})
}
