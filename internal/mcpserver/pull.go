package mcpserver

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/loupe/internal/target"
)

type pullIn struct {
	Targeted
	Path    string `json:"path,omitempty" jsonschema:"Android: absolute path, or relative to the app's data folder with package. iOS: relative to app container (omit for whole container)"`
	Package string `json:"package,omitempty" jsonschema:"iOS bundle ID (required on iOS). Android: a debuggable app, path then relative to its data folder"`
	Dest    string `json:"dest" jsonschema:"local destination directory (created if missing)"`
}

// PulledFile is one file a pull wrote on this Mac.
type PulledFile struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// PullResult is what the pull tool answers.
type PullResult struct {
	Device  string       `json:"device"`
	Dest    string       `json:"dest"`
	Files   []PulledFile `json:"files"`
	Bytes   int64        `json:"bytes"`
	Skipped []string     `json:"skipped,omitempty"`
}

func addPullTool(s *mcp.Server, c *Client) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "pull",
		Description: "Copy a file or folder from the device to a local folder (read-only; symlinks skipped). Android: adb-readable or debuggable /data/data/<pkg>/. iOS: dev app container by package. Claims target.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pullIn) (*mcp.CallToolResult, any, error) {
		if in.Dest == "" {
			return errResult(errors.New("dest: the folder on this Mac to save into")), nil, nil
		}
		if in.Path == "" && in.Package == "" {
			return errResult(errors.New("path: the file or folder to pull")), nil, nil
		}
		return jsonResult(c.drive(ctx, in.Target, func() (json.RawMessage, error) {
			res, err := c.pull(ctx, in.Target, in.Package, in.Path, in.Dest)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		}))
	})
}

// pull runs GET /api/files and saves what comes back under dest.
func (c *Client) pull(ctx context.Context, targetID, app, p, dest string) (*PullResult, error) {
	dest, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	q := url.Values{"target": {targetID}, "path": {p}}
	if app != "" {
		q.Set("package", app)
	}
	req, err := c.request(ctx, http.MethodGet, "/api/files", q, "", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if PlainHTTPAnswered(c.base, err) {
			c.base.Scheme = "http"
			return c.pull(ctx, targetID, app, p, dest)
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		e := &APIError{Status: resp.StatusCode, Raw: string(b)}
		_ = json.Unmarshal(b, &e.Body)
		return nil, e
	}
	res := &PullResult{Device: resp.Header.Get("X-Loupe-Path"), Dest: dest, Files: []PulledFile{}}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-tar") {
		err = extractTar(resp.Body, dest, res)
		return res, err
	}
	name := path.Base(res.Device)
	if name == "." || name == "/" || name == ".." || name == "" || strings.ContainsAny(name, `\`) {
		return nil, fmt.Errorf("the server named the file %q, which is no file name", res.Device)
	}
	dst := filepath.Join(dest, name)
	n, err := writeFile(dst, resp.Body)
	if err != nil {
		return nil, err
	}
	res.Files = append(res.Files, PulledFile{Path: dst, Bytes: n})
	res.Bytes = n
	return res, nil
}

// extractTar writes a folder pull's tar under dest: folders and regular
// files only, named by target.SafeTarName, each written through a .part
// file. A name whose folder on this Mac resolves outside dest (a symlink
// already there) is refused. Files written before an error stay, and the
// error says how many.
func extractTar(r io.Reader, dest string, res *PullResult) error {
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return err
	}
	inside := func(dir string) error {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		if real != root && !strings.HasPrefix(real, root+string(filepath.Separator)) {
			return fmt.Errorf("%s resolves outside %s", dir, dest)
		}
		return nil
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("after %d files the folder's tar broke off: %w", len(res.Files), err)
		}
		name, ok := target.SafeTarName(h.Name)
		if !ok || name == "" || (h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeReg) {
			if name != "" || !ok {
				res.Skipped = append(res.Skipped, h.Name)
			}
			continue
		}
		local := filepath.Join(dest, filepath.FromSlash(name))
		if h.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(local, 0o755); err != nil {
				return err
			}
			if err := inside(local); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			return err
		}
		if err := inside(filepath.Dir(local)); err != nil {
			return err
		}
		n, err := writeFile(local, tr)
		if err != nil {
			return fmt.Errorf("after %d files, %s: %w", len(res.Files), name, err)
		}
		res.Files = append(res.Files, PulledFile{Path: local, Bytes: n})
		res.Bytes += n
	}
}

// writeFile copies r to dst through dst.part, so a cut transfer leaves no
// file that looks whole.
func writeFile(dst string, r io.Reader) (int64, error) {
	part := dst + ".part"
	f, err := os.Create(part)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, r)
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
