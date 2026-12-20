package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/httpapi"
)

type shutdownIn struct {
	Targeted
	Save bool `json:"save,omitempty" jsonschema:"AVD only: save state as loupe-warm first"`
}

type clipboardIn struct {
	Targeted
	Text  *string `json:"text,omitempty" jsonschema:"text to set (max 64 KiB); omit to read"`
	Paste bool    `json:"paste,omitempty" jsonschema:"with text: also paste into focused field"`
}

type settingsIn struct {
	Targeted
	Changes map[string]any `json:"changes,omitempty" jsonschema:"setting id->value map (e.g. {\"darkMode\":true}); omit to read"`
}

type mediaIn struct {
	Targeted
	Path string `json:"path" jsonschema:"local path (PNG/JPEG/GIF/WebP/HEIC/MP4/MOV)"`
}

// addDeviceTools registers the tools for the device routes besides input:
// lifecycle, clipboard, settings, presets, the photo library and an AVD's
// host cameras.
func addDeviceTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "shutdown",
		Description: "Stop a running AVD or iOS simulator. save (AVD) saves loupe-warm for later boots. Refused (409 recording) while recording. Claims target.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in shutdownIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if in.Save {
			q.Set("save", "1")
		}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			return c.postJSON(ctx, "/api/devices/shutdown", q, nil)
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "clipboard",
		Description: "Read or set device clipboard (and optionally paste). Android needs an open session (409 otherwise); iPhone is 501. No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in clipboardIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if in.Text == nil {
			if in.Paste {
				return errResult(fmt.Errorf("paste: needs text")), nil, nil
			}
			return jsonResult(c.getJSON(ctx, "/api/clipboard", q))
		}
		return jsonResult(c.postJSON(ctx, "/api/clipboard", q, httpapi.ClipboardRequest{Text: *in.Text, Paste: in.Paste}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "settings",
		Description: "Read device settings (darkMode, fontScale, reduceMotion, posture, language, location, status bar) or write changes (reverts on 409). Writing claims target; reading does not.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in settingsIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		if len(in.Changes) == 0 {
			return jsonResult(c.getJSON(ctx, "/api/settings", q))
		}
		body, err := json.Marshal(map[string]any{"changes": in.Changes})
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			b, _, err := c.do(ctx, http.MethodPut, "/api/settings", q, "application/json", bytes.NewReader(body))
			return b, err
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "presets",
		Description: "List saved device setting presets for apply_preset. No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.getJSON(ctx, "/api/presets", nil))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "add_media",
		Description: "Add a local photo or video (max 1 GiB) to the device library (Android/simulator; iPhone 501). No claim. Use drop to paste into a simulator field.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mediaIn) (*mcp.CallToolResult, any, error) {
		if in.Path == "" {
			return errResult(fmt.Errorf("path: a photo or video")), nil, nil
		}
		f, err := os.Open(in.Path)
		if err != nil {
			return errResult(err), nil, nil
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return errResult(err), nil, nil
		}
		// A SectionReader, not the file: Do closes a body that is a Closer
		// even when the request fails, and the plain-HTTP retry has to seek
		// back and send it again. request sets its Content-Length.
		body := io.NewSectionReader(f, 0, fi.Size())
		b, _, err := c.do(ctx, http.MethodPost, "/api/media", url.Values{"target": {in.Target}}, "application/octet-stream", body)
		return jsonResult(b, err)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "camera_sources",
		Description: "AVD only: list Mac cameras usable as camera.hostCamera (501 elsewhere). No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in Targeted) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.getJSON(ctx, "/api/camera/sources", url.Values{"target": {in.Target}}))
	})
}
