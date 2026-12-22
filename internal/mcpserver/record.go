package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type recordIDIn struct {
	ID string `json:"id" jsonschema:"recording id"`
}

type recordStartIn struct {
	Targeted
	Duration string `json:"duration,omitempty" jsonschema:"fixed duration (e.g. 30s, max 10m); stops and returns metadata"`
	Path     string `json:"path,omitempty" jsonschema:"with duration: save MP4 here (dir gets <id>.mp4)"`
}

// maxRecordDuration is the server's own cap on a recording (reason limit).
const maxRecordDuration = 10 * time.Minute

// recordStartGrace is how long a cancelled record_start keeps its request
// open for the id it needs to stop the recording. A var so tests can
// shorten it.
var recordStartGrace = 2 * time.Second

// parseRecordDuration reads duration as a Go duration or a number of
// seconds, the forms record_frames' from and to take.
func parseRecordDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		secs, ferr := strconv.ParseFloat(s, 64)
		if ferr != nil {
			return 0, fmt.Errorf("duration %q: a Go duration such as 30s, or seconds", s)
		}
		d = time.Duration(secs * float64(time.Second))
	}
	if d <= 0 || d > maxRecordDuration {
		return 0, fmt.Errorf("duration %s: above 0 and at most %s", d, maxRecordDuration)
	}
	return d, nil
}

type recordStopIn struct {
	ID   string `json:"id" jsonschema:"recording id"`
	Path string `json:"path,omitempty" jsonschema:"save MP4 here (dir gets <id>.mp4)"`
}

type recordSaveIn struct {
	ID   string `json:"id" jsonschema:"finished recording id"`
	Path string `json:"path" jsonschema:"destination MP4 path (dir gets <id>.mp4)"`
}

type recordingsIn struct {
	ID string `json:"id,omitempty" jsonschema:"recording id; omit to list all"`
}

type recordFramesIn struct {
	ID   string  `json:"id" jsonschema:"recording id"`
	From string  `json:"from,omitempty" jsonschema:"start time (e.g. 1.5s or seconds); default 0"`
	To   string  `json:"to,omitempty" jsonschema:"end time (max 10s after from)"`
	FPS  float64 `json:"fps,omitempty" jsonschema:"sample rate (0..240, max 60 tiles)"`
}

// stopRecording stops id and answers its metadata, with the MP4 saved to
// path when one is given.
func (c *Client) stopRecording(ctx context.Context, id, path string) *mcp.CallToolResult {
	b, err := c.postJSON(ctx, recordPath(id, "/stop"), nil, nil)
	return c.stoppedResult(ctx, b, err, id, path)
}

// stoppedResult is stopRecording's answer once the stop has returned b, err.
func (c *Client) stoppedResult(ctx context.Context, b json.RawMessage, err error, id, path string) *mcp.CallToolResult {
	if err != nil || path == "" {
		res, _, _ := jsonResult(b, err)
		return res
	}
	dst, n, err := c.saveRecording(ctx, id, path)
	if err != nil {
		// The stop took; only the copy failed, and record_save can retry it.
		res := textResult(string(b))
		res.Content = append(res.Content, &mcp.TextContent{Text: "stopped, but saving the MP4 failed: " + err.Error() + "; retry with record_save"})
		res.IsError = true
		return res
	}
	res, _, _ := jsonResult(withSaved(b, dst, n))
	return res
}

// recordPath is the id-addressed route under /api/record/, with the id
// escaped so a stray slash cannot reach another route.
func recordPath(id, suffix string) string {
	return "/api/record/" + url.PathEscape(id) + suffix
}

// startRecording is POST /api/record. Cancelling ctx does not drop the
// request at once: the server may have started recording already, and only
// its answer has the id to stop it by. It is dropped recordStartGrace later,
// since a start can also be booting an emulator; the server then stops a
// recording whose caller has gone by the time it starts. An answer already on
// its way when the grace runs out is still lost.
func (c *Client) startRecording(ctx context.Context, target string) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	grace := recordStartGrace
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	defer stop()
	return c.postJSON(rctx, "/api/record", url.Values{"target": {target}}, nil)
}

// recordStart is record_start: it starts a recording and, given a duration,
// waits that long and stops it. A cancelled call stops it early rather than
// leave it running to the 10-minute cap with nobody holding its id;
// startRecording has the one case that can still slip through.
func (c *Client) recordStart(ctx context.Context, in recordStartIn) *mcp.CallToolResult {
	var d time.Duration
	if in.Duration != "" {
		var err error
		if d, err = parseRecordDuration(in.Duration); err != nil {
			return errResult(err)
		}
	} else if in.Path != "" {
		return errResult(fmt.Errorf("path: needs duration; without one, pass path to record_stop"))
	}
	b, err := c.startRecording(ctx, in.Target)
	if err != nil || (d == 0 && ctx.Err() == nil) {
		res, _, _ := jsonResult(b, err)
		return res
	}
	var started struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &started); err != nil || started.ID == "" {
		return errResult(fmt.Errorf("record_start: no id in %s", b))
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
	// Not on ctx: it may be cancelled already, or be while this is in flight.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	b, err = c.postJSON(sctx, recordPath(started.ID, "/stop"), nil, nil)
	if ctx.Err() == nil {
		return c.stoppedResult(ctx, b, err, started.ID, in.Path)
	}
	if err != nil {
		return errResult(fmt.Errorf("cancelled after starting %s, and stopping it failed: %w", started.ID, err))
	}
	return errResult(fmt.Errorf("cancelled after starting %s; it was stopped", started.ID))
}

// addRecordTools registers the /api/record tools. A recording is a read on
// the server, not arbitrated, so none of them claims the target.
func addRecordTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_start",
		Description: "Start recording screen to MP4 (max 10m/1 GiB; one per target, 409 if active; ends on rotation). Returns {id}, or stops and returns metadata (and saves to path) when duration is set. No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordStartIn) (*mcp.CallToolResult, any, error) {
		return c.recordStart(ctx, in), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_stop",
		Description: "Stop a recording and return its metadata (frames, bytes, durationMs, width, height, reason). With path, also saves MP4 locally (adds savedTo, savedBytes).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordStopIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" {
			return errResult(fmt.Errorf("id: the recording to stop")), nil, nil
		}
		return c.stopRecording(ctx, in.ID, in.Path), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_save",
		Description: "Download a finished recording's MP4 locally; returns {savedTo, savedBytes}.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordSaveIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" || in.Path == "" {
			return errResult(fmt.Errorf("id and path: the recording and where to write it")), nil, nil
		}
		dst, n, err := c.saveRecording(ctx, in.ID, in.Path)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(json.Marshal(map[string]any{"savedTo": dst, "savedBytes": n}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "recordings",
		Description: "List recordings (newest first) or get one recording's metadata by id. Kept 7 days / 1 GiB.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordingsIn) (*mcp.CallToolResult, any, error) {
		if in.ID != "" {
			return jsonResult(c.getJSON(ctx, recordPath(in.ID, ""), nil))
		}
		return jsonResult(c.getJSON(ctx, "/api/record", nil))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_frames",
		Description: "JPEG contact sheet (8 across, <=10s) of a recording with tile pts in ms. Needs ffmpeg (501 noFFmpeg).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordFramesIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" {
			return errResult(fmt.Errorf("id: the recording")), nil, nil
		}
		q := url.Values{}
		if in.From != "" {
			q.Set("from", in.From)
		}
		if in.To != "" {
			q.Set("to", in.To)
		}
		if in.FPS != 0 {
			q.Set("fps", strconv.FormatFloat(in.FPS, 'f', -1, 64))
		}
		b, h, err := c.do(ctx, http.MethodGet, recordPath(in.ID, "/frames"), q, "", nil)
		if err != nil {
			return errResult(err), nil, nil
		}
		mime := h.Get("Content-Type")
		if !strings.HasPrefix(mime, "image/") {
			mime = "image/jpeg"
		}
		res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: b, MIMEType: mime}}}
		if pts := h.Get("X-Loupe-Frames"); pts != "" {
			res.Content = append(res.Content, &mcp.TextContent{Text: "tile pts ms: " + pts, Meta: mcp.Meta{MetaNote: true}})
		}
		return res, nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_delete",
		Description: "Delete a finished recording (409 if in progress).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordIDIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" {
			return errResult(fmt.Errorf("id: the recording to delete")), nil, nil
		}
		if _, _, err := c.do(ctx, http.MethodDelete, recordPath(in.ID, ""), nil, "", nil); err != nil {
			return errResult(err), nil, nil
		}
		return textResult("deleted " + in.ID), nil, nil
	})
}

// withSaved adds where the MP4 went to record_stop's metadata.
func withSaved(meta json.RawMessage, dst string, n int64) (json.RawMessage, error) {
	var m map[string]any
	if err := json.Unmarshal(meta, &m); err != nil || m == nil {
		m = map[string]any{"metadata": meta}
	}
	m["savedTo"] = dst
	m["savedBytes"] = n
	return json.Marshal(m)
}

// saveRecording writes recording id's MP4 to path, or to <id>.mp4 inside it
// when path is a directory, and returns the file it wrote.
func (c *Client) saveRecording(ctx context.Context, id, path string) (string, int64, error) {
	dst := path
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		dst = filepath.Join(path, id+".mp4")
	}
	if abs, err := filepath.Abs(dst); err == nil {
		dst = abs
	}
	n, err := c.download(ctx, recordPath(id, ".mp4"), dst)
	return dst, n, err
}

// download streams a GET's body to dst, through a .part file renamed into
// place, so a recording up to the store's 1 GiB cap never sits in memory and
// a cut transfer leaves no file that looks whole.
func (c *Client) download(ctx context.Context, path, dst string) (int64, error) {
	req, err := c.request(ctx, http.MethodGet, path, nil, "", nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if PlainHTTPAnswered(c.base, err) {
			c.base.Scheme = "http"
			return c.download(ctx, path, dst)
		}
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		e := &APIError{Status: resp.StatusCode, Raw: string(b)}
		_ = json.Unmarshal(b, &e.Body)
		return 0, e
	}
	part := dst + ".part"
	f, err := os.Create(part)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(part, dst)
	}
	if err != nil {
		os.Remove(part)
		return 0, err
	}
	return n, nil
}
