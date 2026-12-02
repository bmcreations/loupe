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
	Save bool `json:"save,omitempty" jsonschema:"AVD only: first save its state as loupe-warm, so every later boot starts from it"`
}

type clipboardIn struct {
	Targeted
	Text  *string `json:"text,omitempty" jsonschema:"set the device clipboard to this, at most 64 KiB; leave out to read it"`
	Paste bool    `json:"paste,omitempty" jsonschema:"with text: also put it into whatever field has focus"`
}

type settingsIn struct {
	Targeted
	Changes map[string]any `json:"changes,omitempty" jsonschema:"setting id to new value, as the rows' id and type say (e.g. {\"darkMode\": true, \"fontScale\": 1.3}); leave out to read the settings"`
}

type mediaIn struct {
	Targeted
	Path string `json:"path" jsonschema:"a PNG, JPEG, GIF, WebP, HEIC, MP4 or MOV on the Mac running loupe mcp"`
}

// addDeviceTools registers the tools for the device routes besides input:
// lifecycle, clipboard, settings, presets, the photo library and an AVD's
// host cameras.
func addDeviceTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "shutdown",
		Description: "Stop a running AVD or iOS simulator and answer its row. save (AVD only) first saves its state over loupe-warm, so every later boot starts from it. A target recording is 409 code recording: stop the recording first. Boot it again with boot. Claimed and arbitrated like the input tools.",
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
		Description: "Read the device clipboard, or set it with text; paste also puts the text into the focused field. Android needs an open session (a viewer or a recording), else 409; an iOS simulator must be booted; a physical iPhone is 501. Claims nothing and is not refused while a person is driving.",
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
		Description: "Read the target's device settings, one row each with id, type (bool, range, enum, point), value, supported, and min/max/step or options; or change some with changes and get the rows back as read after the write. Dark mode, text size, reduce motion, posture, hinge angle, the front app's language, an emulator's location, a simulator's status bar. A bad value is 400 and nothing changes; a write the device refuses is 409 with failed and notRestored, and the writes before it are put back. Changing claims the target like the input tools; reading does not.",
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
		Description: "The saved presets of device settings, by name, each with its settings object, for apply_preset. Presets belong to the server, not a device. Claims nothing.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.getJSON(ctx, "/api/presets", nil))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "add_media",
		Description: "Add a photo or video read from this Mac's disk to the device's library, so it shows in Photos or Google Photos for a picker to choose. The type comes from the file's bytes: PNG, JPEG, GIF, WebP, HEIC, MP4 or MOV, at most 1 GiB. Android and booted iOS simulators; a physical iPhone is 501. Claims nothing. To paste a picture into a simulator text field, use drop.",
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
		Description: "AVD only: the Mac cameras the emulator can use as its back camera, each with the name camera's hostCamera takes. Other targets are 501. Claims nothing.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in Targeted) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.getJSON(ctx, "/api/camera/sources", url.Values{"target": {in.Target}}))
	})
}
