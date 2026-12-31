package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type borrowIn struct {
	Server     string `json:"server,omitempty" jsonschema:"name of one paired server (defaults to this Mac)"`
	Target     string `json:"target,omitempty"`
	Platform   string `json:"platform,omitempty" jsonschema:"ios or android when matching or creating"`
	OS         string `json:"os,omitempty"`
	Device     string `json:"device,omitempty"`
	Disposable bool   `json:"disposable,omitempty" jsonschema:"create a device and delete it on return or lease expiry"`
	Snapshot   string `json:"snapshot,omitempty" jsonschema:"replace device state with this named snapshot"`
	Wait       string `json:"wait,omitempty" jsonschema:"queue duration, up to 1h"`
	Link       string `json:"link,omitempty"`
}

func addBorrowTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{Name: "borrow", Description: "Claim and boot a simulator or AVD locally or on a named peer by target or platform. Returns the ready target and borrow ID. Use return when done."}, func(ctx context.Context, _ *mcp.CallToolRequest, in borrowIn) (*mcp.CallToolResult, any, error) {
		return jsonResult(c.borrow(ctx, in))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "return", Description: "End a borrow by target or id. Deletes disposable devices and stops devices the borrow booted."}, func(ctx context.Context, _ *mcp.CallToolRequest, in httpapi.ReturnRequest) (*mcp.CallToolResult, any, error) {
		if c.session == "" {
			return errResult(errBorrowSession), nil, nil
		}
		id := in.Target
		if _, local, ok := strings.Cut(id, "/"); ok {
			id = local
		}
		if strings.HasPrefix(id, "bor_") && in.ID == "" {
			in.ID, in.Target = in.Target, ""
		}
		raw, err := c.postJSON(ctx, "/api/return", nil, in)
		if err == nil {
			var b httpapi.BorrowInfo
			if json.Unmarshal(raw, &b) == nil && b.Target != "" {
				c.forget(b.Target)
			}
		}
		return jsonResult(raw, err)
	})
}

var errBorrowSession = errors.New("borrow and return require LOUPE_SESSION or -session")

func (c *Client) borrow(ctx context.Context, in borrowIn) (json.RawMessage, error) {
	if c.session == "" {
		return nil, errBorrowSession
	}
	req := httpapi.BorrowRequest{Server: in.Server, Target: in.Target, Snapshot: in.Snapshot, Link: in.Link}
	spec := &httpapi.BorrowSpec{Platform: in.Platform, OS: in.OS, Device: in.Device}
	if in.Disposable {
		req.Create = spec
	} else if in.Target == "" || in.Platform != "" || in.OS != "" || in.Device != "" {
		req.Match = spec
	}
	q := url.Values{}
	if in.Wait != "" {
		q.Set("wait", in.Wait)
	}
	raw, err := c.postJSON(ctx, "/api/borrow", q, req)
	for err == nil {
		var b httpapi.BorrowInfo
		if json.Unmarshal(raw, &b) != nil || b.ID == "" {
			return nil, errors.New("invalid borrow response")
		}
		switch b.State {
		case "ready":
			if b.Target == "" {
				return nil, errors.New("borrow returned no target")
			}
			c.mu.Lock()
			if !c.closing {
				c.claims[b.Target] = true
			}
			c.mu.Unlock()
			return raw, nil
		case "queued", "creating", "booting", "restoring":
			raw, err = c.getJSON(ctx, "/api/borrow", url.Values{"id": {b.ID}, "wait": {"25s"}})
		default:
			return nil, fmt.Errorf("borrow %s: %s %s %s", b.ID, b.State, b.Code, b.Error)
		}
	}
	return nil, err
}
