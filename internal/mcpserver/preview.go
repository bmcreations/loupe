package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type previewStartIn struct {
	Targeted
}

type previewIn struct {
	Targeted
	Ticket    string   `json:"ticket" jsonschema:"from preview_start"`
	Paths     []string `json:"paths" jsonschema:"local APK(s)"`
	Expect    *string  `json:"expect,omitempty" jsonschema:"text the screen must show"`
	ReadyMs   int      `json:"readyMs,omitempty" jsonschema:"deadline, default 10000"`
	Package   string   `json:"package,omitempty" jsonschema:"only without SDK build-tools"`
	AllowTest bool     `json:"allowTest,omitempty"`
	Downgrade bool     `json:"downgrade,omitempty"`
}

type previewStatusIn struct {
	Targeted
	Expect *string `json:"expect,omitempty"`
	SHA256 string  `json:"sha256,omitempty"`
	Seq    int64   `json:"seq,omitempty" jsonschema:"with wait: answer once seq passes this"`
	Wait   string  `json:"wait,omitempty" jsonschema:"e.g. 25s, max 30s"`
}

// addPreviewTools registers the /api/preview tools. preview_start and
// preview claim the target as install with launch does; preview_status only
// reads.
func addPreviewTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "preview_start",
		Description: "apksim: call BEFORE a build starts. Boots if down; returns the ticket for preview. Claims target.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in previewStartIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		b, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			return c.postJSON(ctx, "/api/preview/start", q, nil)
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		var resp httpapi.PreviewStartResponse
		if err := json.Unmarshal(b, &resp); err != nil {
			return errResult(fmt.Errorf("preview/start answer: %w", err)), nil, nil
		}
		r := textResult(resp.Ticket)
		r.Content = append(r.Content, &mcp.TextContent{
			Text: fmt.Sprintf("start %d, prewarm %s. Build now, then call preview with this ticket.", resp.Start, resp.Prewarm),
			Meta: mcp.Meta{MetaNote: true},
		})
		return r, nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "preview",
		Description: "apksim: after the build succeeds, install on a fresh engine, launch, wait until drawn and responsive (pass expect for a given screen). Answers ready or failed with stage, code, signals. Claims target.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in previewIn) (*mcp.CallToolResult, any, error) {
		if in.Ticket == "" {
			return errResult(errors.New("ticket: call preview_start before the build and pass its ticket")), nil, nil
		}
		if len(in.Paths) == 0 {
			return errResult(errors.New("paths: at least one APK")), nil, nil
		}
		body, ct, err := installBody(ctx, installIn{Targeted: in.Targeted, Paths: in.Paths})
		if err != nil {
			return errResult(err), nil, nil
		}
		q := url.Values{"target": {in.Target}, "ticket": {in.Ticket}}
		// An explicit "" is sent too, for loupe to refuse.
		if in.Expect != nil {
			q.Set("expect", *in.Expect)
		}
		if in.ReadyMs > 0 {
			q.Set("readyMs", strconv.Itoa(in.ReadyMs))
		}
		if in.Package != "" {
			q.Set("package", in.Package)
		}
		if in.AllowTest {
			q.Set("allowTest", "1")
		}
		if in.Downgrade {
			q.Set("downgrade", "1")
		}
		b, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			b, _, err := c.do(ctx, http.MethodPost, "/api/preview", q, ct, bytes.NewReader(body))
			return b, err
		})
		return previewResult(b, err)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "preview_status",
		Description: "apksim: preview state (none, preparing, ready, failed, stale, unconfirmed), ready rechecked live. No claim.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in previewStatusIn) (*mcp.CallToolResult, any, error) {
		q := url.Values{"target": {in.Target}}
		// An explicit "" is sent too, for loupe to refuse.
		if in.Expect != nil {
			q.Set("expect", *in.Expect)
		}
		if in.SHA256 != "" {
			q.Set("sha256", in.SHA256)
		}
		if in.Seq != 0 {
			q.Set("seq", strconv.FormatInt(in.Seq, 10))
		}
		if in.Wait != "" {
			q.Set("wait", in.Wait)
		}
		return jsonResult(c.getJSON(ctx, "/api/preview", q))
	})
}

// previewResult returns a failed preview's whole body, stage, code and
// signals included, as the error text: the short form APIError gives would
// drop what the caller needs to tell a crash from a slow first frame.
func previewResult(b json.RawMessage, err error) (*mcp.CallToolResult, any, error) {
	var e *APIError
	if errors.As(err, &e) && json.Valid([]byte(e.Raw)) {
		var f httpapi.PreviewFailed
		if json.Unmarshal([]byte(e.Raw), &f) == nil && f.State == "failed" {
			r := textResult(e.Raw)
			r.IsError = true
			return r, nil, nil
		}
	}
	return jsonResult(b, err)
}
