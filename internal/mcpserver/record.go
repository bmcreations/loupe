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
	ID string `json:"id" jsonschema:"a recording id, from record_start or recordings"`
}

type recordStartIn struct {
	Targeted
	Duration string `json:"duration,omitempty" jsonschema:"record for this long, then stop and answer as record_stop does: a Go duration (30s, 1m30s) or seconds, at most 10m. Leave out to answer {id} at once and stop later with record_stop"`
	Path     string `json:"path,omitempty" jsonschema:"with duration: also save the MP4 here, a file on the Mac running loupe mcp; a directory gets <id>.mp4 inside it"`
}

// maxRecordDuration is the server's own cap on a recording (reason limit).
const maxRecordDuration = 10 * time.Minute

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
	ID   string `json:"id" jsonschema:"the id record_start answered"`
	Path string `json:"path,omitempty" jsonschema:"also save the MP4 here, a file on the Mac running loupe mcp; a directory gets <id>.mp4 inside it"`
}

type recordSaveIn struct {
	ID   string `json:"id" jsonschema:"a finished recording's id"`
	Path string `json:"path" jsonschema:"where to write the MP4 on the Mac running loupe mcp; a directory gets <id>.mp4 inside it"`
}

type recordingsIn struct {
	ID string `json:"id,omitempty" jsonschema:"one recording's metadata; leave out to list every recording, newest first"`
}

type recordFramesIn struct {
	ID   string  `json:"id" jsonschema:"a recording id"`
	From string  `json:"from,omitempty" jsonschema:"start of the range: a Go duration (1.5s) or seconds; default the start"`
	To   string  `json:"to,omitempty" jsonschema:"end of the range, at most 10s after from; default 10s after from"`
	FPS  float64 `json:"fps,omitempty" jsonschema:"thin the samples to this rate, above 0 and at most 240; default every frame. At most 60 tiles are kept"`
}

// stopRecording stops id and answers its metadata, with the MP4 saved to
// path when one is given.
func (c *Client) stopRecording(ctx context.Context, id, path string) *mcp.CallToolResult {
	b, err := c.postJSON(ctx, recordPath(id, "/stop"), nil, nil)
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

// addRecordTools registers the /api/record tools. A recording is a read on
// the server, not arbitrated, so none of them claims the target.
func addRecordTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_start",
		Description: "Start recording the target's screen to an MP4 on the loupe server: the encoder's H.264 unchanged, at the session's size and bitrate, timed by the device's clock. It needs no viewer and claims nothing; a person driving does not refuse it, and a shut-down AVD boots for it. Answers {id}. One recording per target: a second is 409 code recording with the running one's id. A recording ends on its own at 10 minutes or 1 GiB (reason limit), on a rotation (resized: an MP4 has one picture size), or when the session closes; recordings reports the reason. Stop it with record_stop, or pass duration to record for a fixed time in this one call: it then answers as record_stop does, and with path saves the MP4 too. A call cancelled during the wait still stops the recording.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordStartIn) (*mcp.CallToolResult, any, error) {
		var d time.Duration
		if in.Duration != "" {
			var err error
			if d, err = parseRecordDuration(in.Duration); err != nil {
				return errResult(err), nil, nil
			}
		} else if in.Path != "" {
			return errResult(fmt.Errorf("path: needs duration; without one, pass path to record_stop")), nil, nil
		}
		b, err := c.postJSON(ctx, "/api/record", url.Values{"target": {in.Target}}, nil)
		if err != nil || d == 0 {
			return jsonResult(b, err)
		}
		var started struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(b, &started); err != nil || started.ID == "" {
			return errResult(fmt.Errorf("record_start: no id in %s", b)), nil, nil
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return c.stopRecording(ctx, started.ID, in.Path), nil, nil
		case <-ctx.Done():
			// Cancelled mid-wait: stop anyway, so no recording runs on to
			// the 10-minute cap with nobody holding its id.
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, _ = c.postJSON(sctx, recordPath(started.ID, "/stop"), nil, nil)
			return errResult(fmt.Errorf("cancelled after starting %s; it was stopped", started.ID)), nil, nil
		}
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_stop",
		Description: "Stop a recording and answer its metadata once the file is closed: frames, bytes, durationMs, width, height, reason, bitrateChanges. Stopping one that already ended answers its metadata again. With path, the MP4 is also saved to this Mac and the answer adds savedTo and savedBytes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordStopIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" {
			return errResult(fmt.Errorf("id: the recording to stop")), nil, nil
		}
		return c.stopRecording(ctx, in.ID, in.Path), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_save",
		Description: "Copy a finished recording's MP4 from the loupe server to a file on the Mac running loupe mcp, and answer {savedTo, savedBytes}. One still in progress is refused by the server; stop it first.",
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
		Description: "Every recording on the loupe server, newest first, in progress or not, as metadata: id, target, started, ended, reason, frames, bytes, durationMs, firstKeyMs, width, height, bitrateChanges, inProgress, and error after a failed write. With id, that one recording. Finished recordings are kept 7 days, and the oldest go first past 1 GiB.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in recordingsIn) (*mcp.CallToolResult, any, error) {
		if in.ID != "" {
			return jsonResult(c.getJSON(ctx, recordPath(in.ID, ""), nil))
		}
		return jsonResult(c.getJSON(ctx, "/api/record", nil))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "record_frames",
		Description: "A JPEG contact sheet of a recording between from and to (at most 10s), tiled 8 across, to see what happened without downloading the video. The text names each tile's presentation time in ms, in tile order. Needs ffmpeg on the loupe server: without it the answer is 501 noFFmpeg. A range with no frames is 422.",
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
		Description: "Delete a finished recording's MP4 and metadata from the loupe server. One in progress is 409 code recording; stop it first.",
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
