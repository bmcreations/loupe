package peer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
)

// Peer forwarding HTTP headers shared between hub and owner.
const (
	HeaderServerID = "X-Loupe-Server-ID"
	HeaderPeerHop  = "X-Loupe-Peer-Hop"
)

// ErrServerDown is the error for a peer that could not be reached: a refused
// or timed-out dial, or a connection that dropped mid-request.
var ErrServerDown = errors.New("serverDown")

// StatusError is a peer's own non-2xx answer, passed on with its body.
type StatusError struct {
	Status      int
	Body        []byte
	ContentType string
	RetryAfter  string
}

func (e *StatusError) Error() string {
	var er struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(e.Body, &er) == nil && er.Error != "" {
		return fmt.Sprintf("peer answered %d: %s", e.Status, er.Error)
	}
	return fmt.Sprintf("peer answered %d: %s", e.Status, http.StatusText(e.Status))
}

// requestTimeout bounds one call to a peer. It is a var so a test with a
// stopped owner does not wait on it.
var requestTimeout = 5 * time.Second

// Client calls one peer, sending its token as a bearer on every request.
type Client struct {
	srv Server
	hc  *http.Client
	// long shares hc's connections but has no client-wide timeout, for the
	// calls that act on a device: a screenshot or an iOS tap outlasts a
	// poll. Its context bounds it.
	long *http.Client
}

// NewClient returns a client for s, verifying the peer as TLSConfig does.
func NewClient(s Server) *Client {
	tr := &http.Transport{
		TLSClientConfig:     TLSConfig(peerHost(s.URL), s.Pin, nil),
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
	}
	// A peer that redirects is not the peer that was pinned, and a
	// redirect would carry the token to wherever it points.
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		srv:  s,
		hc:   &http.Client{Timeout: requestTimeout, Transport: tr, CheckRedirect: noRedirect},
		long: &http.Client{Transport: tr, CheckRedirect: noRedirect},
	}
}

// Close drops the client's idle connections.
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// Do sends a request to path on the peer. A 2xx comes back as its body; any
// other status is a *StatusError, and a failed dial is ErrServerDown (or
// ErrCertChanged, when that is why).
func (c *Client) Do(ctx context.Context, method, path string) ([]byte, error) {
	r, err := c.send(c.hc, ctx, method, path, nil, nil)
	if err != nil {
		return nil, err
	}
	return r.Body, nil
}

// Reply is a peer's answer to Call, whatever its status.
type Reply struct {
	Status      int
	Body        []byte
	ContentType string
	RetryAfter  string
	Header      http.Header
}

// callMaxBody bounds a forwarded answer: a screenshot is a few megabytes.
const callMaxBody = 32 << 20

// Call sends header and body to path and returns the peer's answer with its
// status, not judged. Only a failed exchange is an error (ErrServerDown, or
// ErrCertChanged). ctx bounds it; there is no client-wide timeout, so the
// caller sets one.
func (c *Client) Call(ctx context.Context, method, path string, header http.Header, body []byte) (*Reply, error) {
	return c.send(c.long, ctx, method, path, header, body)
}

// DoStream sends a streaming request to path using the peer's pinned TLS
// client with no client-wide timeout (strictly bounded by ctx). The caller
// owns closing the returned response body.
func (c *Client) DoStream(ctx context.Context, method, path string, header http.Header, body io.Reader, contentLength int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.srv.URL+path, body)
	if err != nil {
		return nil, err
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	req.Header.Set(HeaderPeerHop, "1")
	resp, err := c.long.Do(req)
	if err != nil {
		if errors.Is(err, ErrCertChanged) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrServerDown, err)
	}
	return resp, nil
}

// Pair redeems a one-time pairing code against the peer's POST /api/pair
// (kind "peer") with no Authorization header. The peer's TLS certificate is
// already verified/pinned by c's transport.
func (c *Client) Pair(ctx context.Context, code, label string) (sessionID, token string, err error) {
	payload, err := json.Marshal(struct {
		Code  string `json:"code"`
		Kind  string `json:"kind"`
		Label string `json:"label,omitempty"`
	}{Code: code, Kind: "peer", Label: label})
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.srv.URL+"/api/pair", bytes.NewReader(payload))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.long.Do(req)
	if err != nil {
		if errors.Is(err, ErrCertChanged) {
			return "", "", err
		}
		return "", "", fmt.Errorf("%w: %v", ErrServerDown, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrServerDown, err)
	}
	if resp.StatusCode/100 != 2 {
		return "", "", &StatusError{
			Status:      resp.StatusCode,
			Body:        b,
			ContentType: resp.Header.Get("Content-Type"),
			RetryAfter:  resp.Header.Get("Retry-After"),
		}
	}
	var out struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", "", fmt.Errorf("peer's /api/pair returned invalid JSON: %w", err)
	}
	if out.Token == "" {
		return "", "", fmt.Errorf("peer's /api/pair returned no token")
	}
	return out.ID, out.Token, nil
}

// RevokeSession issues a best-effort DELETE /api/sessions/<sessionID> using
// the peer's bearer token.
func (c *Client) RevokeSession(ctx context.Context, sessionID string) error {
	if sessionID == "" || c.srv.Token == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.srv.URL+"/api/sessions/"+url.PathEscape(sessionID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	resp, err := c.long.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return nil
}

func (c *Client) send(hc *http.Client, ctx context.Context, method, path string, header http.Header, body []byte) (*Reply, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.srv.URL+path, rd)
	if err != nil {
		return nil, err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	if hc == c.long {
		req.Header.Set(HeaderPeerHop, "1")
	}
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, ErrCertChanged) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrServerDown, err)
	}
	defer resp.Body.Close()
	limit := int64(8 << 20)
	if hc == c.long {
		limit = callMaxBody
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrServerDown, err)
	}
	r := &Reply{
		Status:      resp.StatusCode,
		Body:        b,
		ContentType: resp.Header.Get("Content-Type"),
		RetryAfter:  resp.Header.Get("Retry-After"),
		Header:      resp.Header.Clone(),
	}
	if resp.StatusCode/100 != 2 {
		if hc == c.long {
			return r, nil
		}
		return nil, &StatusError{
			Status:      resp.StatusCode,
			Body:        b,
			ContentType: resp.Header.Get("Content-Type"),
			RetryAfter:  resp.Header.Get("Retry-After"),
		}
	}
	return r, nil
}

// Targets reads the peer's own rows, undecoded: httpapi owns the row type.
func (c *Client) Targets(ctx context.Context) ([]json.RawMessage, error) {
	rows, _, err := c.TargetsWithID(ctx)
	return rows, err
}

// TargetsWithID reads the peer's own rows and its X-Loupe-Server-ID header.
func (c *Client) TargetsWithID(ctx context.Context) ([]json.RawMessage, string, error) {
	rep, err := c.send(c.hc, ctx, http.MethodGet, "/api/targets?local=1", nil, nil)
	if err != nil {
		return nil, "", err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(rep.Body, &rows); err != nil {
		return nil, "", fmt.Errorf("peer's /api/targets is not a target list: %w", err)
	}
	return rows, rep.Header.Get(HeaderServerID), nil
}

// Camera opens the owner's hardware socket with exactly the same pin,
// redirect policy and peer session as the initial still frame.
func (c *Client) Camera(ctx context.Context, path string, header http.Header) (*websocket.Conn, error) {
	h := header.Clone()
	h.Set("Authorization", "Bearer "+c.srv.Token)
	h.Set(HeaderPeerHop, "1")
	ws, resp, err := websocket.Dial(ctx, c.srv.URL+path, &websocket.DialOptions{HTTPClient: c.long, HTTPHeader: h})
	if err != nil {
		if resp != nil {
			return nil, &StatusError{Status: resp.StatusCode}
		}
		if errors.Is(err, ErrCertChanged) {
			return nil, ErrCertChanged
		}
		return nil, ErrServerDown
	}
	return ws, nil
}
