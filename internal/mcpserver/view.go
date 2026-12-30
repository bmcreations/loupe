package mcpserver

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const bareViewHint = " Open viewUrl in the host browser panel (T3: preview_open). For a fresh profile, call view for a one-use two-minute sign-in link."

type viewIn struct {
	Target string `json:"target,omitempty" jsonschema:"initial target id"`
	Follow string `json:"follow,omitempty" jsonschema:"active or session:<id> (default: this session, otherwise active)"`
}

func (c *Client) rememberViewHost(cert *x509.Certificate) {
	if cert.VerifyHostname(c.base.Hostname()) == nil {
		return
	}
	for _, name := range cert.DNSNames {
		if !strings.ContainsAny(name, "*:/@?#%") && cert.VerifyHostname(name) == nil {
			if port := c.base.Port(); port != "" {
				name = net.JoinHostPort(name, port)
			}
			c.mu.Lock()
			c.viewHost = name
			c.mu.Unlock()
			return
		}
	}
}

func (c *Client) viewer(in viewIn, code string) string {
	if in.Follow == "" {
		in.Follow = "active"
		if c.session != "" {
			in.Follow = "session:" + c.session
		}
	}
	q := url.Values{"embed": {"1"}, "follow": {in.Follow}}
	if in.Target != "" {
		q.Set("target", in.Target)
	}
	// Only copy the origin and base path. A configured query or fragment may carry a credential.
	u := url.URL{Scheme: c.base.Scheme, Host: c.base.Host, Path: c.base.Path + "/", RawQuery: q.Encode()}
	c.mu.Lock()
	if u.Scheme == "https" && c.viewHost != "" {
		u.Host = c.viewHost
	}
	c.mu.Unlock()
	if code != "" {
		u.Path += "pair"
		u.Fragment = "code=" + code
	}
	return u.String()
}

// The HTTP targets list stays an array for callers such as pickTarget.
func (c *Client) withViewURL(target string, body json.RawMessage, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return jsonResult(nil, err)
	}
	fields := map[string]json.RawMessage{}
	if target == "" {
		fields["targets"] = body
	} else if json.Unmarshal(body, &fields) != nil || fields == nil {
		return jsonResult(nil, errors.New("invalid loupe response"))
	}
	fields["viewUrl"], _ = json.Marshal(c.viewer(viewIn{Target: target}, ""))
	return jsonResult(json.Marshal(fields))
}

func (c *Client) view(ctx context.Context, in viewIn) (json.RawMessage, error) {
	if in.Follow != "" && in.Follow != "active" {
		session, ok := strings.CutPrefix(in.Follow, "session:")
		if !ok || strings.TrimSpace(session) == "" {
			return nil, errors.New("follow must be active or session:<id>")
		}
	}
	c.viewMu.Lock()
	defer c.viewMu.Unlock()
	code, err := c.pendingViewCode(ctx)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		URL       string    `json:"viewUrl"`
		ExpiresAt time.Time `json:"expiresAt"`
	}{c.viewer(in, code.Code), code.ExpiresAt})
}

// A code may have been spent since the previous view. Only reuse it while
// the server still lists it, and withdraw it before renewing early.
func (c *Client) pendingViewCode(ctx context.Context) (httpapi.PairingResponse, error) {
	var zero httpapi.PairingResponse
	var version httpapi.VersionResponse
	if err := c.viewRequest(ctx, http.MethodGet, "/api/version", nil, &version); err != nil {
		return zero, err
	}
	if !slices.Contains(version.Capabilities, httpapi.CapEmbedOnlyCodes) {
		return zero, errors.New("update loupe to use this view (missing embedOnlyCodes)")
	}
	if old := c.viewCode; old.ID != "" && time.Until(old.ExpiresAt) > 0 {
		var pending []httpapi.PairingInfo
		if err := c.viewRequest(ctx, http.MethodGet, "/api/pairings", nil, &pending); err != nil {
			return zero, err
		}
		for _, p := range pending {
			if p.ID != old.ID {
				continue
			}
			if time.Until(old.ExpiresAt) > 30*time.Second {
				return old, nil
			}
			if err := c.viewRequest(ctx, http.MethodDelete, "/api/pairings/"+url.PathEscape(old.ID), nil, nil); err != nil {
				return zero, err
			}
			break
		}
	}
	ttl := 120
	body, _ := json.Marshal(httpapi.PairingRequest{EmbedOnly: true, TTLSeconds: &ttl, Label: "view:" + c.agent + ":" + c.session})
	var code httpapi.PairingResponse
	if err := c.viewRequest(ctx, http.MethodPost, "/api/pairings", body, &code); err != nil {
		return zero, err
	}
	if code.ID == "" || code.Code == "" || code.Code == c.token || !code.ExpiresAt.After(time.Now()) {
		return zero, errors.New("invalid view code response")
	}
	c.viewCode = code
	return code, nil
}

// Never follow a redirect with the bearer header or echo a pairing response on failure.
func (c *Client) viewRequest(ctx context.Context, method, path string, body []byte, out any) error {
	var r io.Reader
	var ct string
	if body != nil {
		r = bytes.NewReader(body)
		ct = "application/json"
	}
	status, _, data, err := c.send(ctx, c.noFollow, method, path, nil, ct, r, 1<<20)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s %s failed", method, path)
	}
	if status/100 != 2 {
		if method == http.MethodDelete && status == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("%s %s: %d %s", method, path, status, http.StatusText(status))
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		return fmt.Errorf("invalid response from %s", path)
	}
	return nil
}
