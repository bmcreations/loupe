package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/httpapi"
)

type listFilesIn struct {
	Targeted
	Path    string `json:"path,omitempty" jsonschema:"folder: absolute, or relative to the app's data folder when package is set (omit for the data folder itself)"`
	Package string `json:"package,omitempty" jsonschema:"debuggable app whose data folder to list"`
	Limit   *int   `json:"limit,omitempty" jsonschema:"most entries to return (default 500, max 5000)"`
}

func addListFilesTool(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_files",
		Description: "List one level of an Android folder: adb-readable paths, or a debuggable app's data with package (path relative to its data folder). Lines: d name/, f size modified name, l name (symlink), o name. Read-only. Claims target.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listFilesIn) (*mcp.CallToolResult, any, error) {
		if in.Path == "" && in.Package == "" {
			return errResult(fmt.Errorf("path: the folder to list, or package for an app's data folder")), nil, nil
		}
		var out string
		_, err := c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			l, err := c.listFiles(ctx, in.Target, in.Package, in.Path, in.Limit)
			if err != nil {
				return nil, err
			}
			out = formatListing(l)
			return nil, nil
		})
		if err != nil {
			return errResult(err), nil, nil
		}
		return textResult(out), nil, nil
	})
}

// listFiles runs GET /api/files?list=1. A nil limit takes the server's
// default; any other value goes as given, so one out of range gets its 400.
func (c *Client) listFiles(ctx context.Context, targetID, app, p string, limit *int) (*httpapi.FilesListResponse, error) {
	q := url.Values{"target": {targetID}, "list": {"1"}}
	if p != "" {
		q.Set("path", p)
	}
	if app != "" {
		q.Set("package", app)
	}
	if limit != nil {
		q.Set("limit", strconv.Itoa(*limit))
	}
	b, _, err := c.do(ctx, http.MethodGet, "/api/files", q, "", nil)
	if err != nil {
		return nil, err
	}
	var l httpapi.FilesListResponse
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("the listing was not JSON: %w", err)
	}
	return &l, nil
}

// formatListing prints a listing one entry a line, after a line naming the
// folder: "d name/", "f size modified name", "l name" for a symlink and
// "o name" for anything else. A cut listing ends with "… N more", and names
// the pattern refused with "… N skipped".
func formatListing(l *httpapi.FilesListResponse) string {
	var b strings.Builder
	b.WriteString(l.Path)
	b.WriteByte('\n')
	for _, e := range l.Entries {
		switch e.Type {
		case "dir":
			fmt.Fprintf(&b, "d %s/\n", e.Name)
		case "file":
			fmt.Fprintf(&b, "f %d %s %s\n", e.Size, time.Unix(e.Modified, 0).UTC().Format("2006-01-02T15:04Z"), e.Name)
		case "symlink":
			fmt.Fprintf(&b, "l %s\n", e.Name)
		default:
			fmt.Fprintf(&b, "o %s\n", e.Name)
		}
	}
	if l.Truncated {
		fmt.Fprintf(&b, "… %d more\n", l.Total-len(l.Entries))
	}
	if l.Skipped > 0 {
		fmt.Fprintf(&b, "… %d skipped: names a path cannot carry\n", l.Skipped)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
