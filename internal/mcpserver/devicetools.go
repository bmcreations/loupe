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

type privacyIn struct {
	Targeted
	httpapi.PrivacyRequest
}
type clearAppDataIn struct {
	Target  string `json:"target"`
	Package string `json:"package"`
	Yes     bool   `json:"yes" jsonschema:"must be true to permanently erase this app's data"`
}

type settingsIn struct {
	Targeted
	Changes map[string]any `json:"changes,omitempty" jsonschema:"setting id->value map (e.g. {\"darkMode\":true}); omit to read"`
}

// promptPolicyIn has its own target: left out it means all devices, not the
// default one.
type promptPolicyIn struct {
	Target     string `json:"target,omitempty" jsonschema:"omit for all"`
	Mode       string `json:"mode,omitempty" jsonschema:"ask (a person)|auto|full"`
	Permission string `json:"permission,omitempty" jsonschema:"e.g. contacts"`
	Rule       string `json:"rule,omitempty" jsonschema:"deny|ask|agent|allow"`
	Clear      string `json:"clear,omitempty" jsonschema:"mode or permission"`
	Reason     string `json:"reason,omitempty" jsonschema:"why loosen"`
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
		Name:        "privacy",
		Description: "Grant, revoke or reset an iOS simulator app permission. May terminate the app. Claims target. On release, location resets to ask again.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in privacyIn) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			return c.postJSON(ctx, "/api/privacy", url.Values{"target": {in.Target}}, in.PrivacyRequest)
		}))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "clear_app_data",
		Description: "Permanently clear one app's data on an AVD or iOS simulator. Requires yes. Claims target. Leaves iOS keychain and app groups intact.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in clearAppDataIn) (*mcp.CallToolResult, any, error) {
		if !in.Yes || in.Package == "" || in.Target == "" {
			return errResult(fmt.Errorf("provide target and package and confirm with --yes (yes=true)")), nil, nil
		}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			return c.postJSON(ctx, "/api/app/clear", url.Values{"target": {in.Target}, "package": {in.Package}}, httpapi.AppClearRequest{Confirm: in.Package})
		}))
	})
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
		Name:        "prompt_policy",
		Description: "Read who answers permission prompts or make one change. Loosening needs target+reason: claims, asks a person; reread for answer.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in promptPolicyIn) (*mcp.CallToolResult, any, error) {
		// An empty field is a mistake, such as an unset shell variable. Taken
		// as left out, an empty target would change the policy for all devices.
		var given map[string]any
		if len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &given); err != nil {
				return errResult(err), nil, nil
			}
		}
		for name, v := range given {
			if v == "" {
				return errResult(fmt.Errorf("%s is empty; leave it out or give it a value", name)), nil, nil
			}
		}
		q := url.Values{}
		if in.Target != "" {
			q.Set("target", in.Target)
		}
		update := httpapi.PromptPolicyUpdate{Mode: in.Mode, Permission: in.Permission, Rule: in.Rule, Clear: in.Clear}
		if update == (httpapi.PromptPolicyUpdate{}) {
			if in.Reason != "" {
				return errResult(fmt.Errorf("reason needs a change: mode, permission with rule, or clear")), nil, nil
			}
			return jsonResult(c.getJSON(ctx, "/api/prompts/policy", q))
		}
		update.Reason = in.Reason
		body, err := json.Marshal(update)
		if err != nil {
			return errResult(err), nil, nil
		}
		put := func() (json.RawMessage, error) {
			b, _, err := c.do(ctx, http.MethodPut, "/api/prompts/policy", q, "application/json", bytes.NewReader(body))
			return b, err
		}
		// A request belongs to the agent's claim and ends with it.
		if in.Target != "" && in.Reason != "" {
			return jsonResult(c.drive(ctx, in.Target, put))
		}
		return jsonResult(put())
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
