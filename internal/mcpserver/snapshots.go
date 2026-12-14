package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type snapshotIn struct {
	Targeted
	Action string `json:"action" jsonschema:"list|save|load|delete"`
	Name   string `json:"name,omitempty" jsonschema:"snapshot name"`
	App    string `json:"app,omitempty" jsonschema:"iOS bundle ID for fast app-only save"`
}

func snapshotPath(name, suffix string) string {
	return "/api/snapshots/" + url.PathEscape(name) + suffix
}

func addSnapshotTools(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "snapshot",
		Description: "AVD RAM or iOS sim APFS state snapshots (list/save/load/delete).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in snapshotIn) (*mcp.CallToolResult, any, error) {
		switch in.Action {
		case "list":
			b, err := c.getJSON(ctx, "/api/snapshots", url.Values{"target": {in.Target}})
			return jsonResult(b, err)
		case "save":
			if in.Name == "" {
				return errResult(fmt.Errorf("name is required for action %q", in.Action)), nil, nil
			}
			body := map[string]string{"name": in.Name}
			if in.App != "" {
				body["app"] = in.App
			}
			b, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
				return c.postJSON(ctx, "/api/snapshots", url.Values{"target": {in.Target}}, body)
			})
			return jsonResult(b, err)
		case "load":
			if in.Name == "" {
				return errResult(fmt.Errorf("name is required for action %q", in.Action)), nil, nil
			}
			b, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
				return c.postJSON(ctx, snapshotPath(in.Name, "/load"), url.Values{"target": {in.Target}}, nil)
			})
			return jsonResult(b, err)
		case "delete":
			if in.Name == "" {
				return errResult(fmt.Errorf("name is required for action %q", in.Action)), nil, nil
			}
			b, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
				raw, _, err := c.do(ctx, http.MethodDelete, snapshotPath(in.Name, ""), url.Values{"target": {in.Target}}, "", nil)
				if err != nil {
					return nil, err
				}
				if len(raw) == 0 {
					return json.RawMessage(`{"ok":true}`), nil
				}
				return raw, nil
			})
			return jsonResult(b, err)
		default:
			return errResult(fmt.Errorf("action %q: want list, save, load, or delete", in.Action)), nil, nil
		}
	})
}
