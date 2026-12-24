package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/target"
)

const cloudUsage = `usage: loupe cloud probe <provider> [--live] [--platform <p>] [--device <id-or-model>]
       [--scope <scope>] [--timeout <duration>] [--url <url>] [--token <token>]

Checks registration, account and catalog. Only --live starts a device and may
incur charges. It checks the target, screenshot, UI and Home, then releases it.
The default timeout is 3m. Cleanup has a separate 30s timeout.
`

var cloudProviderID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type cloudProbe struct {
	client                            *adminClient
	out                               io.Writer
	provider, platform, device, scope string
	live                              bool
	secrets                           []string
}

func runCloud(args []string, out, stderr io.Writer) int {
	help := func(arg string) bool { return arg == "-h" || arg == "--help" }
	if len(args) == 0 || help(args[0]) || (args[0] == "probe" && len(args) > 1 && help(args[1])) {
		fmt.Fprint(out, cloudUsage)
		return 0
	}
	if len(args) < 2 || args[0] != "probe" || !cloudProviderID.MatchString(strings.ToLower(args[1])) {
		fmt.Fprint(stderr, cloudUsage)
		return 2
	}
	p := cloudProbe{provider: strings.ToLower(args[1]), out: out}
	g := defaultCLIGlobals()
	fs := flag.NewFlagSet("loupe cloud probe", flag.ContinueOnError)
	// Flag errors can echo credentials and URLs.
	fs.SetOutput(io.Discard)
	fs.StringVar(&g.server, "url", g.server, "")
	fs.StringVar(&g.token, "token", "", "")
	fs.BoolVar(&p.live, "live", false, "")
	fs.StringVar(&p.platform, "platform", "", "")
	fs.StringVar(&p.device, "device", "", "")
	fs.StringVar(&p.scope, "scope", "", "")
	timeout := fs.Duration("timeout", 3*time.Minute, "")
	if err := fs.Parse(args[2:]); errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(out, cloudUsage)
		return 0
	} else if err != nil || fs.NArg() != 0 || *timeout <= 0 {
		fmt.Fprint(stderr, cloudUsage)
		return 2
	}
	client, err := newAdminClient(g.server, g.token)
	if err != nil {
		fmt.Fprintln(stderr, "Check --url and --token, LOUPE_URL and LOUPE_TOKEN, or the running server's token file.")
		return 1
	}
	client.http.Timeout = 0 // Bound requests by the probe and cleanup contexts.
	client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	defer client.http.CloseIdleConnections()
	p.client = client
	p.secrets = []string{client.token, p.scope, p.device}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	fmt.Fprintln(out, "```text")
	defer fmt.Fprintln(out, "```")
	fmt.Fprintf(out, "loupe cloud probe %s live=%t\n", p.clean(p.provider), p.live)
	if err := p.run(ctx); err != nil {
		fmt.Fprintln(out, "FAIL", err)
		return 1
	}
	return 0
}

// Only selected fields enter the report. Drop whole URLs, ARNs, email
// addresses and account numbers before Sanitize clips the remaining text.
var probePrivate = regexp.MustCompile(`(?i)(?:[a-z]+://|arn:|\?)\S+|\S+@\S+|[0-9]{12,}|[[:alnum:]_-]{32,}|\x60+|\b(?:account[-_ ]?id|signature|key|sig|credential|session[-_]?id)\s*[:=]\s*\S+`)

func (p *cloudProbe) clean(s string) string {
	s = probePrivate.ReplaceAllString(s, "<redacted>")
	s = cloud.Sanitize(s, p.secrets...)
	// Sanitize skips secrets under four bytes. A scope or org can be shorter.
	for _, secret := range p.secrets {
		if len(secret) > 0 && len(secret) < 4 {
			s = strings.ReplaceAll(s, secret, "<redacted>")
		}
	}
	return s
}

func probeIdentity(s string) string {
	if s != "" {
		return "<redacted>"
	}
	return ""
}

type probeHTTPError int

func (e probeHTTPError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

// Neither response bodies nor transport errors are safe to print. Even a
// local request URL can contain a session key, target ID or project name.
func (p *cloudProbe) request(ctx context.Context, method, path string, body, out any) error {
	status, raw, err := p.client.exchangeLimit(ctx, method, path, body, 16<<20)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("request failed (check the server URL and connection)")
	}
	if method == "DELETE" && status == http.StatusNoContent {
		return nil
	} // Confirm with a GET.
	if status/100 != 2 {
		return probeHTTPError(status)
	}
	switch dst := out.(type) {
	case nil:
	case *[]byte:
		*dst = raw
	default:
		if json.Unmarshal(raw, out) != nil {
			return errors.New("invalid JSON response")
		}
	}
	return nil
}

func (p *cloudProbe) run(ctx context.Context) error {
	var list httpapi.CloudProvidersResponse
	if err := p.request(ctx, "GET", "/api/cloud/providers", nil, &list); err != nil {
		return fmt.Errorf("providers: %w", err)
	}
	i := slices.IndexFunc(list.Providers, func(m cloud.ProviderMeta) bool { return m.ID == p.provider })
	if i < 0 {
		id := p.clean(p.provider)
		return fmt.Errorf("providers: %s is not registered. Start loupe with LOUPE_EXPERIMENTAL_CLOUD=%s (or -experimental-cloud=%s) and re-run.", id, id, id)
	}
	fmt.Fprintf(p.out, "providers: registered experimental=%t\n", list.Providers[i].Experimental)
	base := "/api/cloud/" + p.provider
	var a cloud.AccountStatus
	if err := p.request(ctx, "GET", base+"/account", nil, &a); err != nil {
		return fmt.Errorf("account: %w", err)
	}
	p.secrets = append(p.secrets, a.Email, a.Org, a.LoginCode, a.LoginURL)
	p.secrets = append(p.secrets, a.Scopes...)
	fmt.Fprintf(p.out, "account: cliInstalled=%t cliVersion=%q signedIn=%t authMethod=%q region=%q\n", a.CLIInstalled, p.clean(a.CLIVersion), a.SignedIn, p.clean(a.AuthMethod), p.clean(a.Region))
	fmt.Fprintf(p.out, "  email=%s org=%s scopes=%d cliUpgrade=%q loginError=%q\n", probeIdentity(a.Email), probeIdentity(a.Org), len(a.Scopes), p.clean(a.CLIUpgrade), p.clean(a.LoginError))
	path := base + "/catalog"
	if p.scope != "" {
		path += "?scope=" + url.QueryEscape(p.scope)
	}
	var cat cloud.Catalog
	if err := p.request(ctx, "GET", path, nil, &cat); err != nil {
		return fmt.Errorf("catalog: %w", err)
	}
	var chosen *cloud.CatalogModel
	available := 0
	platforms := map[string]bool{}
	for j, m := range cat.Models {
		platforms[m.Platform] = true
		if !m.Available {
			continue
		}
		available++
		if p.platform != "" && !strings.EqualFold(m.Platform, p.platform) {
			continue
		}
		if p.device != "" && p.device != m.ID && !strings.EqualFold(p.device, m.Model) {
			continue
		}
		if chosen == nil {
			chosen = &cat.Models[j]
		}
	}
	names := slices.Sorted(maps.Keys(platforms))
	for i, name := range names {
		names[i] = p.clean(name)
	}
	fmt.Fprintf(p.out, "catalog: models=%d available=%d platforms=%s\n", len(cat.Models), available, strings.Join(names, ","))
	// Dedicated labs can give devices private names. Use aliases, never IDs.
	for j, m := range cat.Models[:min(3, len(cat.Models))] {
		fmt.Fprintf(p.out, "  model-%d platform=%s osVersion=%q available=%t\n", j+1, p.clean(m.Platform), p.clean(m.OSVersion), m.Available)
	}
	if !p.live {
		return nil
	}
	if chosen == nil {
		return errors.New("catalog: no available device matches the selection")
	}
	req := cloud.StartRequest{Platform: chosen.Platform, Model: chosen.Model, DeviceID: chosen.ID, OSVersion: chosen.OSVersion, API: chosen.API, Scope: p.scope}
	return p.start(ctx, base+"/sessions", req)
}

func (p *cloudProbe) start(ctx context.Context, path string, req cloud.StartRequest) (err error) {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Once POST is on the wire we need its key even if Ctrl-C arrives. Give
	// the server its normal start window to reply, then honor cancellation.
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 65*time.Second)
	defer cancel()
	var started cloud.StartResponse
	err = p.request(startCtx, "POST", path, req, &started)
	if err != nil || started.Key == "" {
		if err == nil {
			err = errors.New("missing session key")
		}
		return fmt.Errorf("start: %w. Check the provider console for a running session.", err)
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		if stopErr := p.release(cleanup, path, started.Key); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("release unconfirmed: %w. Check the provider console now, the session may still be billing.", stopErr))
			return
		}
		fmt.Fprintln(p.out, "release: confirmed")
	}()
	fmt.Fprintln(p.out, "sessions: start accepted")
	for {
		var list httpapi.CloudSessionsResponse
		if err := p.request(ctx, "GET", path, nil, &list); err != nil {
			return fmt.Errorf("sessions: %w", err)
		}
		for _, s := range list.Sessions {
			if s.Key != started.Key {
				continue
			}
			switch s.State {
			case cloud.StateActive:
				if s.Target == "" {
					return errors.New("sessions: active without a target")
				}
				fmt.Fprintln(p.out, "sessions: active")
				p.secrets = append(p.secrets, s.Key, s.SessionID, s.Target, s.Scope)
				return p.checkTarget(ctx, s)
			case cloud.StateFailed, cloud.StateEnded, cloud.StateStopping:
				return fmt.Errorf("sessions: %s", s.State)
			}
		}
		if err := probeWait(ctx); err != nil {
			return fmt.Errorf("sessions: %w", err)
		}
	}
}

func probeWait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
		return nil
	}
}

func (p *cloudProbe) release(ctx context.Context, path, key string) error {
	// A provider can refuse a stop while the device is still starting.
	// Never force-drop a record: the provider could still be charging for it.
	for {
		var list httpapi.CloudSessionsResponse
		err := p.request(ctx, "DELETE", path+"?key="+url.QueryEscape(key), struct{}{}, &list)
		if err != nil && err != probeHTTPError(http.StatusConflict) && err != probeHTTPError(http.StatusNotFound) {
			return err
		}
		if err != nil || list.Sessions == nil {
			if err := p.request(ctx, "GET", path, nil, &list); err != nil {
				return err
			}
		}
		if list.Sessions == nil || list.Warning != "" {
			return errors.New("no confirmation from server")
		}
		if !slices.ContainsFunc(list.Sessions, func(s cloud.Session) bool { return s.Key == key && s.State != cloud.StateEnded }) {
			return nil
		}
		if err := probeWait(ctx); err != nil {
			return err
		}
	}
}

func (p *cloudProbe) checkTarget(ctx context.Context, s cloud.Session) error {
	type probeTarget struct {
		ID, Transport, State string
		Cloud                *cloud.Info
		ControlOnly          *bool
		Buttons              []string
	}
	// The provider can report active before adb discovery publishes the row.
	var row probeTarget
	for {
		var rows []probeTarget
		if err := p.request(ctx, "GET", "/api/targets", nil, &rows); err != nil {
			return fmt.Errorf("targets: %w", err)
		}
		i := slices.IndexFunc(rows, func(r probeTarget) bool { return r.ID == s.Target })
		if i >= 0 {
			row = rows[i]
			break
		}
		if err := probeWait(ctx); err != nil {
			return fmt.Errorf("targets: session target missing: %w", err)
		}
	}
	if row.Transport != "cloud" || row.Cloud == nil || row.Cloud.Provider != p.provider || (row.Cloud.Key != "" && row.Cloud.Key != s.Key) {
		return errors.New("targets: missing or mismatched cloud decoration")
	}
	control := "unknown"
	if row.ControlOnly != nil {
		control = fmt.Sprint(*row.ControlOnly)
	}
	fmt.Fprintf(p.out, "targets: transport=cloud cloud.provider=%s controlOnly=%s buttons=%q state=%q\n", p.clean(row.Cloud.Provider), control, p.clean(strings.Join(row.Buttons, ",")), p.clean(row.State))
	q := "?target=" + url.QueryEscape(s.Target)
	var raw []byte
	if err := p.request(ctx, "GET", "/api/screenshot"+q, nil, &raw); err != nil {
		return fmt.Errorf("screenshot: %w", err)
	}
	size, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return errors.New("screenshot: invalid PNG header")
	}
	fmt.Fprintf(p.out, "screenshot: PNG %dx%d\n", size.Width, size.Height)
	var ui httpapi.UIResponse
	switch err := p.request(ctx, "GET", "/api/ui"+q, nil, &ui); err {
	case nil:
		fmt.Fprintf(p.out, "ui: nodes=%d\n", probeNodes(ui.Nodes))
	case probeHTTPError(http.StatusNotImplemented):
		fmt.Fprintln(p.out, "ui: unsupported")
	default:
		return fmt.Errorf("ui: %w", err)
	}
	if err := p.request(ctx, "POST", "/api/input"+q, httpapi.InputRequest{Action: "button", Button: "home"}, nil); err != nil {
		return fmt.Errorf("input: %w", err)
	}
	fmt.Fprintln(p.out, "input: home accepted")
	return nil
}

func probeNodes(nodes []*target.Node) int {
	count := 0
	for _, n := range nodes {
		if n != nil {
			count += 1 + probeNodes(n.Children)
		}
	}
	return count
}
