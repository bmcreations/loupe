package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/bmcreations/loupe/internal/autostart"
	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/mcpserver"
	qrcode "github.com/skip2/go-qrcode"
)

// adminClient talks to a running server with the master token, the way
// `loupe mcp` does: the token comes from -token, LOUPE_TOKEN or the token
// file, and a loopback server's certificate is not checked.
type adminClient struct {
	base  *url.URL
	token string
	http  *http.Client
	// certName is the first DNS name on the server's certificate, from the
	// last answer: the name a device off this machine reaches it by.
	certName string
	// mu guards base's scheme and certName, which a share's status poll
	// and its revoke may both write.
	mu sync.Mutex
}

func newAdminClient(rawURL, tokenFlag string) (*adminClient, error) {
	rawURL, tok, err := clientEndpoint(context.Background(), rawURL, tokenFlag, nil)
	if err != nil {
		return nil, err
	}
	c, err := newTokenlessClient(rawURL)
	if err != nil {
		return nil, err
	}
	c.token = tok
	return c, nil
}

// newTokenlessClient is newAdminClient before there is a token, for routes
// that need none: a server that has never run has not written one.
func newTokenlessClient(rawURL string) (*adminClient, error) {
	u, err := url.Parse(strings.TrimRight(rawURL, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("server url %q: want https:// or http://", rawURL)
	}
	c := &adminClient{base: u}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if c.loopback() {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	c.http = &http.Client{Transport: tr, Timeout: 15 * time.Second}
	if c.loopback() {
		c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c, nil
}

// loopback reports whether the client's server is on this machine.
func (c *adminClient) loopback() bool {
	return autostart.Loopback(c.base.Hostname())
}

// do sends a request and decodes a 2xx JSON answer into out, which may be
// nil. A non-2xx answer is an error carrying the server's message.
func (c *adminClient) do(method, path string, body, out any) error {
	return c.doCtx(context.Background(), method, path, body, out)
}

// doCtx is do, given up when ctx is done.
func (c *adminClient) doCtx(ctx context.Context, method, path string, body, out any) error {
	status, raw, err := c.exchange(ctx, method, path, body)
	if err != nil {
		return err
	}
	if unsupported(status, path, raw) {
		return errors.New("this server does not support pairing; update it")
	}
	if status/100 != 2 {
		var e httpapi.ErrorResponse
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s %s: %d: %s", method, path, status, e.Error)
		}
		return fmt.Errorf("%s %s: %d: %s", method, path, status, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// unsupported reports whether an answer is a 404 from a server that has no
// such route, rather than one of the route's own 404s, which carry an error.
func unsupported(status int, path string, raw []byte) bool {
	return status == http.StatusNotFound && strings.HasPrefix(path, "/api/") && !bytes.Contains(raw, []byte(`"error"`))
}

// exchange sends a request with the master token and answers the status and
// up to 1 MiB of the body.
func (c *adminClient) exchange(ctx context.Context, method, path string, body any) (int, []byte, error) {
	return c.exchangeLimit(ctx, method, path, body, 1<<20)
}

func (c *adminClient) exchangeLimit(ctx context.Context, method, path string, body any, limit int64) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	c.mu.Lock()
	base := *c.base
	c.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, method, base.String()+path, rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// /api/pair takes no credential; sending one anyway is harmless.
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if mcpserver.PlainHTTPAnswered(&base, err) {
			c.mu.Lock()
			if c.base.Port() == "" {
				// The same listener, not whatever is on port 80.
				c.base.Host = net.JoinHostPort(c.base.Hostname(), "443")
			}
			c.base.Scheme = "http"
			c.mu.Unlock()
			return c.exchangeLimit(ctx, method, path, body, limit)
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 && len(resp.TLS.PeerCertificates[0].DNSNames) > 0 {
		c.mu.Lock()
		c.certName = resp.TLS.PeerCertificates[0].DNSNames[0]
		c.mu.Unlock()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: reading the answer: %w", method, path, err)
	}
	return resp.StatusCode, raw, nil
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// runPair is `loupe pair`: mint a pairing code for a person to type on a new
// device, or with -bearer, mint one and redeem it at once for a client that
// cannot open a link, printing the session token. The link and QR code are
// opt-in with -link until the app that opens them is released.
func runPair(args []string) int {
	fs := flag.NewFlagSet("loupe pair", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var targets, prefixes stringList
	fs.Var(&prefixes, "prefix", "allowed target prefix (repeatable)")
	fs.Var(&targets, "target", "a target the paired device should open (repeatable)")
	var (
		addr           = fs.String("url", "https://localhost:18456", "the loupe server")
		token          = fs.String("token", "", "master token (default: LOUPE_TOKEN, then the server's token file)")
		label          = fs.String("label", "", "a name for the paired device, shown in `loupe sessions`")
		canPair        = fs.Bool("can-pair", false, "let the paired device mint pairing codes of its own")
		agent          = fs.Bool("agent", false, "mint a scoped agent token")
		peer           = fs.Bool("peer", false, "mint a scoped peer pairing code")
		perm           = fs.String("perm", "", "view, control or develop")
		ttl            = fs.Duration("ttl", 0, "fixed token lifetime, at most 720h")
		disposableOnly = fs.Bool("disposable-only", false, "restrict develop to devices this token creates through borrow")
		noInstall      = fs.Bool("no-install", false, "deny install and uninstall")
		bearerF        = fs.Bool("bearer", false, "redeem the code here and print a bearer session token instead")
		linkF          = fs.Bool("link", false, "also print a link and QR code for the app (not released yet)")
		hostF          = fs.String("host", "", "the name a phone reaches the server by, for the link (default: the name on its certificate)")
		pngF           = fs.String("png", "", "also write the link's QR code to this PNG file; implies -link")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	scoped := *agent || *peer
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "agent", "peer", "perm", "prefix", "ttl", "no-install", "disposable-only":
			scoped = true
		}
	})
	if fs.NArg() != 0 || scoped && (*agent == *peer || *perm == "" || len(targets)+len(prefixes) == 0 || *canPair || *linkF || *pngF != "" || *bearerF || *ttl < 0 || *ttl%time.Second != 0) {
		fmt.Fprintln(os.Stderr, "use --agent or --peer with --perm and at least one --target or --prefix. Give --ttl in whole seconds.")
		return 2
	}
	c, err := newAdminClient(*addr, *token)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe pair:", err)
		return 1
	}
	var code httpapi.PairingResponse
	if scoped {
		var version httpapi.VersionResponse
		if err := c.do(http.MethodGet, "/api/version", nil, &version); err != nil || !slices.Contains(version.Capabilities, "scoped-tokens") {
			fmt.Fprintln(os.Stderr, "loupe pair: could not confirm scoped-tokens support. Update the server before pairing.")
			return 1
		}
		if *disposableOnly && !slices.Contains(version.Capabilities, "scoped-disposable") {
			fmt.Fprintln(os.Stderr, "loupe pair: update the server to use --disposable-only")
			return 1
		}
		kind := "agent"
		if *peer {
			kind = "peer"
		}
		req := httpapi.ScopedPairingRequest{Kind: kind, Targets: targets, Prefixes: prefixes, Label: *label, Perm: *perm, NoInstall: *noInstall, DisposableOnly: *disposableOnly, TTLSeconds: int(*ttl / time.Second)}
		if err := c.do(http.MethodPost, "/api/pairings/scoped", req, &code); err != nil {
			fmt.Fprintln(os.Stderr, "loupe pair:", err)
			return 1
		}
		if code.Scope == nil || code.Code == "" || *disposableOnly && !code.Scope.DisposableOnly {
			fmt.Fprintln(os.Stderr, "loupe pair: missing scoped code")
			return 1
		}
		if *peer {
			fmt.Fprintln(os.Stderr, code.Warning)
			fmt.Fprintf(os.Stderr, "redeem as peer by %s. Session ends %s.\n", code.ExpiresAt.Format(time.RFC3339), code.Scope.NotAfter.Format(time.RFC3339))
			fmt.Println(code.Code)
			return 0
		}
	} else if err := c.do(http.MethodPost, "/api/pairings", httpapi.PairingRequest{Target: targets, Label: *label, CanPair: *canPair, Agent: *bearerF}, &code); err != nil {
		fmt.Fprintln(os.Stderr, "loupe pair:", err)
		return 1
	}
	if *bearerF || *agent {
		var sess httpapi.PairResponse
		if err := c.do(http.MethodPost, "/api/pair", httpapi.PairRequest{Code: code.Code, Kind: "bearer", Label: *label}, &sess); err != nil {
			fmt.Fprintln(os.Stderr, "loupe pair:", err)
			return 1
		}
		// The token alone on stdout, so it can be captured; the rest is for
		// the person reading.
		if *agent {
			fmt.Fprintf(os.Stderr, "session %s expires %s\n", sess.ID, sess.ExpiresAt.Format(time.RFC3339))
		} else {
			fmt.Fprintf(os.Stderr, "session %s; send it as Authorization: Bearer <token>. It expires 30 days after its last use.\n", sess.ID)
		}
		fmt.Println(sess.Token)
		return 0
	}
	if *linkF || *pngF != "" {
		if err := printPairLink(c, code.Code, targets, *hostF, *pngF); err != nil {
			fmt.Fprintln(os.Stderr, "loupe pair:", err)
			return 1
		}
	}
	fmt.Printf("code: %s\n", code.Code)
	fmt.Printf("expires: %s (in %s); it works once\n", code.ExpiresAt.Local().Format(time.Kitchen), time.Until(code.ExpiresAt).Round(time.Second))
	fmt.Printf("redeem: POST %s/api/pair {\"code\": \"%s\", \"kind\": \"browser\"|\"bearer\"|\"peer\"}\n", c.base, code.Code)
	if !*linkF && *pngF == "" {
		fmt.Fprintln(os.Stderr, "for an agent or a script, `loupe pair -bearer` prints a session token instead")
	}
	return 0
}

// printPairLink prints the pairing link and its QR code, and writes the QR
// to png when it is set.
func printPairLink(c *adminClient, code string, targets []string, host, png string) error {
	if host == "" {
		host = c.certName
	}
	if host == "" || strings.HasPrefix(host, "*.") {
		host = c.base.Hostname()
	}
	port := c.base.Port()
	if port == "" {
		port = "443"
	}
	// The QR uses the app's scheme, so Camera opens Handset; the text link
	// is the same one over https, for pasting.
	scanned := pairLink(handsetScheme, host, port, targets, code)
	fmt.Printf("link: %s\n", pairLink("https", host, port, targets, code))
	if qr, err := bannerQR(scanned); err == nil {
		fmt.Print(qr)
	}
	if png != "" {
		if err := qrcode.WriteFile(scanned, qrcode.Medium, 512, png); err != nil {
			return fmt.Errorf("writing the QR: %w", err)
		}
		fmt.Printf("qr: %s\n", png)
	}
	return nil
}

// handsetScheme is the URL scheme Handset registers for pairing links.
const handsetScheme = "loupe-handset"

// pairLink is the link Handset pairs from: the server, any targets to open,
// and the code in the fragment, which never reaches a server log.
func pairLink(scheme, host, port string, targets []string, code string) string {
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port), Path: "/pair", Fragment: "code=" + code}
	if len(targets) > 0 {
		u.RawQuery = url.Values{"target": targets}.Encode()
	}
	return u.String()
}

// runSessions is `loupe sessions`: list them, or revoke one or all.
func runSessions(args []string) int {
	fs := flag.NewFlagSet("loupe sessions", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		addr  = fs.String("url", "https://localhost:18456", "the loupe server")
		token = fs.String("token", "", "master token (default: LOUPE_TOKEN, then the server's token file)")
	)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: loupe sessions [-url u] [-token t]\n       loupe sessions [-url u] revoke <id> | -all")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := newAdminClient(*addr, *token)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loupe sessions:", err)
		return 1
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return listSessions(c)
	}
	if rest[0] != "revoke" || len(rest) != 2 {
		fs.Usage()
		return 2
	}
	var out httpapi.RevokeResponse
	path := "/api/sessions/" + url.PathEscape(rest[1])
	if rest[1] == "-all" {
		// With the master token there is no caller's session to keep.
		path = "/api/sessions?others=1"
	}
	if err := c.do(http.MethodDelete, path, nil, &out); err != nil {
		fmt.Fprintln(os.Stderr, "loupe sessions:", err)
		return 1
	}
	if len(out.Revoked) == 0 {
		fmt.Println("nothing to revoke")
		return 0
	}
	fmt.Printf("revoked %s\n", strings.Join(out.Revoked, ", "))
	return 0
}

func listSessions(c *adminClient) int {
	var rows []httpapi.SessionInfo
	if err := c.do(http.MethodGet, "/api/sessions", nil, &rows); err != nil {
		fmt.Fprintln(os.Stderr, "loupe sessions:", err)
		return 1
	}
	if len(rows) == 0 {
		fmt.Println("no sessions; pair a device with `loupe pair`")
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tKIND\tLABEL\tPAIRED BY\tCAN PAIR\tSCOPE\tLAST USED\tFROM\tSTATE")
	for _, r := range rows {
		state := "expires " + r.ExpiresAt.Local().Format("2006-01-02")
		if r.Scope != nil && !r.Scope.NotAfter.IsZero() {
			state = "ends " + r.Scope.NotAfter.Local().Format("2006-01-02 15:04")
		}
		if r.RevokedAt != nil {
			state = "revoked " + r.RevokedAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%s\t%s\t%s\t%s\n", r.ID, r.Kind, dash(r.Label), dash(r.Parent),
			r.CanPair, sessionScope(r.Scope), r.LastUsedAt.Local().Format("2006-01-02 15:04"), dash(r.RemoteAddr), state)
	}
	_ = tw.Flush()
	return 0
}

// sessionScope is the SCOPE column: "all" for an unscoped session, else
// the share's permission and its one target.
func sessionScope(sc *httpapi.ScopeInfo) string {
	if sc == nil {
		return "all"
	}
	if sc.Target != "" {
		return sc.Perm + " " + sc.Target
	}
	selectors := slices.Clone(sc.Targets)
	for _, p := range sc.Prefixes {
		selectors = append(selectors, p+"*")
	}
	if sc.DisposableOnly {
		selectors = append(selectors, "disposableOnly")
	}
	if sc.NoInstall {
		selectors = append(selectors, "noInstall")
	}
	return sc.Perm + " " + strings.Join(selectors, ",")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
