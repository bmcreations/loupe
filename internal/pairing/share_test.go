package pairing

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func share(t *testing.T, s *Store, req ShareRequest) ShareGrant {
	t.Helper()
	g, err := s.CreateShare(req)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestCreateShareDefaultsAndLimits(t *testing.T) {
	s, c := openAt(t, "")
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, Agent: true})
	if !strings.HasPrefix(g.Share.ID, SharePrefix) || g.Share.Kind != KindShare {
		t.Fatalf("root = %+v", g.Share)
	}
	if want := c.now().Add(time.Hour); !g.Share.Scope.NotAfter.Equal(want) {
		t.Fatalf("default deadline %v, want %v", g.Share.Scope.NotAfter, want)
	}
	if g.Agent == nil || !strings.HasPrefix(g.AgentToken, SessionPrefix) || g.Agent.Parent != g.Share.ID || g.Agent.CanPair {
		t.Fatalf("agent = %+v", g.Agent)
	}
	if g.Code.Parent != g.Share.ID || g.Code.Scope == nil || !g.Code.ExpiresAt.Equal(g.Share.Scope.NotAfter) {
		t.Fatalf("code = %+v", g.Code)
	}
	if _, err := s.CreateShare(ShareRequest{Target: "synthetic", Perm: PermView, TTL: ShareMaxTTL}); err != nil {
		t.Fatalf("24h refused: %v", err)
	}
	for name, req := range map[string]ShareRequest{
		"over 24h":   {Target: "synthetic", Perm: PermView, TTL: ShareMaxTTL + time.Second},
		"negative":   {Target: "synthetic", Perm: PermView, TTL: -time.Second},
		"bad perm":   {Target: "synthetic", Perm: "admin"},
		"no perm":    {Target: "synthetic"},
		"no target":  {Perm: PermView},
		"bad target": {Target: "a b", Perm: PermView},
	} {
		if _, err := s.CreateShare(req); !errors.Is(err, ErrBadScope) {
			t.Errorf("%s: err %v, want ErrBadScope", name, err)
		}
	}
	if g2 := share(t, s, ShareRequest{Target: "synthetic", Perm: PermView}); g2.Agent != nil || g2.AgentToken != "" {
		t.Fatalf("agent minted without being asked: %+v", g2.Agent)
	}
}

func TestShareCodeRedeemsOnceIntoABrowserSessionWithTheScope(t *testing.T) {
	s, _ := openAt(t, "")
	g := share(t, s, ShareRequest{Target: "sim:A", Perm: PermView})
	// Wrong kind fails as a bad code and leaves the code unspent.
	for _, k := range []string{KindBearer, KindPeer} {
		if _, _, _, err := s.Redeem(g.CodeRaw, RedeemRequest{Kind: k}); !errors.Is(err, ErrBadCode) {
			t.Fatalf("kind %s: %v", k, err)
		}
	}
	row, tok, _, err := s.Redeem(g.CodeRaw, RedeemRequest{Kind: KindBrowser})
	if err != nil {
		t.Fatal(err)
	}
	if row.Scope == nil || row.Scope.Target != "sim:A" || row.Scope.Perm != PermView || row.Scope.Share != g.Share.ID {
		t.Fatalf("scope = %+v", row.Scope)
	}
	if row.Parent != g.Share.ID || row.CanPair || !row.ExpiresAt.Equal(g.Share.Scope.NotAfter) {
		t.Fatalf("row = %+v", row)
	}
	if _, ok := s.Authenticate(tok); !ok {
		t.Fatal("fresh share session refused")
	}
	if _, _, _, err := s.Redeem(g.CodeRaw, RedeemRequest{Kind: KindBrowser}); !errors.Is(err, ErrBadCode) {
		t.Fatalf("second redeem: %v", err)
	}
}

func TestRedeemBoundToAShareTakesOnlyThatSharesCodes(t *testing.T) {
	s, _ := openAt(t, "")
	a := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl})
	b := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl})
	plain := mint(t, s, MintRequest{})
	if _, _, _, err := s.Redeem(b.CodeRaw, RedeemRequest{Kind: KindBrowser, Share: a.Share.ID}); !errors.Is(err, ErrBadCode) {
		t.Fatalf("other share's code: %v", err)
	}
	if _, _, _, err := s.Redeem(plain, RedeemRequest{Kind: KindBrowser, Share: a.Share.ID}); !errors.Is(err, ErrBadCode) {
		t.Fatalf("unscoped code through a share: %v", err)
	}
	// Both refused codes stay unspent.
	if _, _, _, err := s.Redeem(b.CodeRaw, RedeemRequest{Kind: KindBrowser, Share: b.Share.ID}); err != nil {
		t.Fatalf("b's own code: %v", err)
	}
	if _, _, _, err := s.Redeem(plain, RedeemRequest{Kind: KindBearer}); err != nil {
		t.Fatalf("plain code after the refusal: %v", err)
	}
	if _, _, _, err := s.Redeem(a.CodeRaw, RedeemRequest{Kind: KindBrowser, Share: a.Share.ID}); err != nil {
		t.Fatalf("a's own code: %v", err)
	}
}

func TestAScopedSessionNeverSlidesPastItsDeadline(t *testing.T) {
	s, c := openAt(t, "")
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, TTL: time.Hour, Agent: true})
	c.add(59 * time.Minute)
	row, ok := s.Authenticate(g.AgentToken)
	if !ok || !row.ExpiresAt.Equal(g.Share.Scope.NotAfter) {
		t.Fatalf("at 59m: ok %v expires %v, want %v", ok, row.ExpiresAt, g.Share.Scope.NotAfter)
	}
	if !s.ScopedLive(g.Agent.ID) {
		t.Fatal("ScopedLive false at 59m")
	}
	c.add(time.Minute)
	if _, ok := s.Authenticate(g.AgentToken); ok {
		t.Fatal("agent token authenticated at its deadline")
	}
	if s.ScopedLive(g.Agent.ID) {
		t.Fatal("ScopedLive true at the deadline")
	}
	if _, _, _, err := s.Redeem(g.CodeRaw, RedeemRequest{Kind: KindBrowser}); !errors.Is(err, ErrBadCode) {
		t.Fatalf("code after the deadline: %v", err)
	}
}

func TestRevokingAShareEndsItsSessionsAndCodes(t *testing.T) {
	s, _ := openAt(t, "")
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, Agent: true})
	extra, _, err := s.MintShareCode(g.Share.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, btok, _, err := s.Redeem(g.CodeRaw, RedeemRequest{Kind: KindBrowser})
	if err != nil {
		t.Fatal(err)
	}
	revoked, ok, err := s.Revoke(g.Share.ID)
	if err != nil || !ok || len(revoked) != 3 {
		t.Fatalf("revoked %v ok %v err %v, want root, agent and browser", revoked, ok, err)
	}
	for _, tok := range []string{g.AgentToken, btok} {
		if _, ok := s.Authenticate(tok); ok {
			t.Fatal("a share credential outlived the share's revoke")
		}
	}
	for _, c := range s.Codes() {
		if c.ID == extra.ID {
			t.Fatal("a pending share code outlived the share's revoke")
		}
	}
	if _, _, err := s.MintShareCode(g.Share.ID); !errors.Is(err, ErrNoShare) {
		t.Fatalf("mint on a revoked share: %v", err)
	}
}

func TestScopedAndShareSessionsCannotMint(t *testing.T) {
	s, _ := openAt(t, "")
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, Agent: true})
	for _, parent := range []string{g.Share.ID, g.Agent.ID} {
		if _, _, err := s.Mint(MintRequest{Parent: parent, CanPair: true}); !errors.Is(err, ErrParentGone) {
			t.Fatalf("mint by %s: %v", parent, err)
		}
	}
}

func TestScopeWithinAndAllows(t *testing.T) {
	at := time.Date(2026, 12, 12, 13, 0, 0, 0, time.UTC)
	parent := Scope{Target: "t", Perm: PermControl, NotAfter: at, Share: "shr_1"}
	ok := []Scope{parent, {Target: "t", Perm: PermView, NotAfter: at.Add(-time.Minute), Share: "shr_1"}}
	bad := []Scope{
		{Target: "u", Perm: PermView, NotAfter: at, Share: "shr_1"},
		{Target: "t", Perm: PermView, NotAfter: at.Add(time.Second), Share: "shr_1"},
		{Target: "t", Perm: PermView, NotAfter: at, Share: "shr_2"},
		{Target: "t", Perm: "admin", NotAfter: at, Share: "shr_1"},
		{Target: "t", Perm: PermView, Share: "shr_1"},
	}
	for _, sc := range ok {
		if !sc.Within(parent) {
			t.Errorf("%+v not within %+v", sc, parent)
		}
	}
	for _, sc := range bad {
		if sc.Within(parent) {
			t.Errorf("%+v within %+v", sc, parent)
		}
	}
	view := Scope{Perm: PermView}
	if !view.Allows(PermView) || view.Allows(PermControl) || view.Allows("") {
		t.Fatal("view scope allows")
	}
	if !parent.Allows(PermView) || !parent.Allows(PermControl) {
		t.Fatal("control scope allows")
	}
	if (*Scope)(nil).Allows(PermView) {
		t.Fatal("nil scope allows")
	}
	if !(Scope{Target: "t", Perm: PermView, NotAfter: at, Share: "shr_1"}).Within(Scope{Target: "t", Perm: PermView, NotAfter: at, Share: "shr_1"}) {
		t.Fatal("equal scopes")
	}
	if (Scope{Target: "t", Perm: PermControl, NotAfter: at, Share: "shr_1"}).Within(Scope{Target: "t", Perm: PermView, NotAfter: at, Share: "shr_1"}) {
		t.Fatal("control within view")
	}
}

// sessionsFileOf reads a store file the way a binary from before shares
// would: a Session with no scope field.
func oldBinaryRows(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Sessions []map[string]any `json:"sessions"`
		Codes    []map[string]any `json:"codes"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return append(f.Sessions, f.Codes...)
}

func TestScopedRowsLiveInSharesJSONSoADowngradeDropsThem(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	s, _ := openAt(t, path)
	_, plainTok := redeem(t, s, mint(t, s, MintRequest{}))
	if _, err := os.Stat(filepath.Join(dir, sharesFile)); !os.IsNotExist(err) {
		t.Fatalf("shares.json written with no share: %v", err)
	}
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl, TTL: time.Hour, Agent: true})

	// sessions.json, all an older binary reads, holds no scoped row.
	for _, row := range oldBinaryRows(t, path) {
		if row["scope"] != nil || strings.HasPrefix(row["id"].(string), SharePrefix) || row["parent"] == g.Share.ID {
			t.Fatalf("sessions.json carries a share row: %v", row)
		}
	}
	sharesPath := filepath.Join(dir, sharesFile)
	if fi, err := os.Stat(sharesPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("shares.json: %v %v", fi, err)
	}
	rows := oldBinaryRows(t, sharesPath)
	if len(rows) != 3 { // root, agent, browser code
		t.Fatalf("shares.json rows = %d, want 3", len(rows))
	}
	for _, row := range rows {
		if row["scope"] == nil {
			t.Fatalf("unscoped row in shares.json: %v", row)
		}
	}
	raw, _ := os.ReadFile(sharesPath)
	if strings.Contains(string(raw), g.AgentToken) || strings.Contains(string(raw), strings.ReplaceAll(g.CodeRaw, "-", "")) {
		t.Fatal("shares.json holds a credential")
	}

	// A restart keeps the share.
	s2, _ := openAt(t, path)
	s2.SetClock(func() time.Time { return g.Share.CreatedAt.Add(time.Minute) })
	if _, ok := s2.Authenticate(g.AgentToken); !ok {
		t.Fatal("share lost on restart")
	}

	// A downgrade sees only sessions.json: model it by loading without
	// shares.json. The agent token is unknown, not unscoped.
	if err := os.Rename(sharesPath, sharesPath+".aside"); err != nil {
		t.Fatal(err)
	}
	s3, _ := openAt(t, path)
	s3.SetClock(func() time.Time { return g.Share.CreatedAt.Add(time.Minute) })
	if _, ok := s3.Authenticate(g.AgentToken); ok {
		t.Fatal("agent token authenticated without shares.json")
	}
	if _, ok := s3.Authenticate(plainTok); !ok {
		t.Fatal("plain session lost")
	}
}

func TestSharesJSONRefusesUnscopedAndBroadenedRows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	s, _ := openAt(t, path)
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermView, TTL: time.Hour, Agent: true})
	sharesPath := filepath.Join(dir, sharesFile)

	edit := func(fn func(rows []map[string]any)) {
		t.Helper()
		raw, err := os.ReadFile(sharesPath)
		if err != nil {
			t.Fatal(err)
		}
		var f map[string][]map[string]any
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		fn(f["sessions"])
		out, _ := json.Marshal(f)
		if err := os.WriteFile(sharesPath, out, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() *Store {
		t.Helper()
		st, _ := openAt(t, path)
		st.SetClock(func() time.Time { return g.Share.CreatedAt.Add(time.Minute) })
		return st
	}

	// The agent row widened to control under a view share.
	edit(func(rows []map[string]any) {
		for _, r := range rows {
			if r["id"] == g.Agent.ID {
				r["scope"].(map[string]any)["perm"] = PermControl
			}
		}
	})
	if _, ok := reopen().Authenticate(g.AgentToken); ok {
		t.Fatal("a row wider than its share authenticated")
	}

	// The agent row with its scope stripped: no longer a scoped row, so
	// shares.json must not load it as an unscoped credential.
	edit(func(rows []map[string]any) {
		for _, r := range rows {
			if r["id"] == g.Agent.ID {
				delete(r, "scope")
			}
		}
	})
	if _, ok := reopen().Authenticate(g.AgentToken); ok {
		t.Fatal("an unscoped row in shares.json authenticated")
	}
}

func TestAShareRootCannotBePresented(t *testing.T) {
	s, _ := openAt(t, "")
	g := share(t, s, ShareRequest{Target: "synthetic", Perm: PermControl})
	// Plant a known token on the root, as a tampered file could.
	s.mu.Lock()
	root := s.byID[g.Share.ID]
	delete(s.sessions, root.Hash)
	root.Hash = hashString(SessionPrefix + "root")
	s.sessions[root.Hash] = root
	s.mu.Unlock()
	if _, ok := s.Authenticate(SessionPrefix + "root"); ok {
		t.Fatal("a share root authenticated")
	}
}

func TestPairedScopeSurvivesRestartAndStaysOutOfLegacyFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	s, c := openAt(t, path)
	share(t, s, ShareRequest{Target: "dev", Perm: PermControl})
	if _, err := s.CreateShare(ShareRequest{Target: "dev", Perm: PermDevelop}); err != ErrBadScope {
		t.Fatal("develop must not widen legacy shares")
	}
	sc := Scope{Targets: []string{"dev", "other"}, Prefixes: []string{"avd:Test"}, Perm: PermDevelop, NoInstall: true}
	code, raw, err := s.MintScoped("agent", "ci", sc, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sc.Targets[0] = "changed"
	code.Scope.Prefixes[0] = "avd:"
	if len(s.Codes()) != 2 {
		t.Fatal("pending code missing")
	}
	for _, kind := range []string{KindBrowser, KindEmbed, KindPeer} {
		if _, _, _, err := s.Redeem(raw, RedeemRequest{Kind: kind}); err != ErrBadCode {
			t.Fatal("redeemed as", kind)
		}
	}
	row, token, _, err := s.Redeem(raw, RedeemRequest{Kind: KindBearer})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.Redeem(raw, RedeemRequest{Kind: KindBearer}); err != ErrBadCode {
		t.Fatal("code reused")
	}
	pending, _, err := s.MintScoped(KindPeer, "hub", sc, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sessions.json", "shares.json", "scopes.json"} {
		file := filepath.Join(dir, name)
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != 0600 || strings.Contains(string(b), token) {
			t.Fatalf("unsafe %s", name)
		}
		for _, hash := range []string{row.Hash, pending.Hash} {
			if strings.Contains(string(b), hash) != (name == "scopes.json") {
				t.Errorf("wrong credentials in %s", name)
			}
		}
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.SetClock(c.now)
	c.add(59 * time.Minute)
	got, ok := s.Authenticate(token)
	if !ok || !got.Scope.NoInstall || !got.Scope.Matches("dev") || got.Scope.Matches("avd:other") || !got.ExpiresAt.Equal(code.Scope.NotAfter) {
		t.Fatal("scope changed")
	}
	c.add(time.Minute)
	if _, ok := s.Authenticate(token); ok || s.ScopedLive(row.ID) {
		t.Fatal("expiry slid")
	}
}

func TestDisposableOnlyDowngrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sc := Scope{Perm: PermDevelop, Prefixes: []string{"sim:"}, DisposableOnly: true}
	code, raw, err := s.MintScoped("agent", "ci", sc, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	row, token, _, err := s.Redeem(raw, RedeemRequest{Kind: KindBearer})
	if err != nil {
		t.Fatal(err)
	}
	// The previous reader requires scp_ for both codes and sessions.
	if strings.HasPrefix(code.Scope.Share, ScopedPrefix) || strings.HasPrefix(row.ID, ScopedPrefix) {
		t.Fatal("old reader can ignore disposableOnly")
	}
	pending, raw, err := s.MintScoped("agent", "ci", sc, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s.Authenticate(token); !ok || !got.Scope.DisposableOnly {
		t.Fatal("lost restriction on reopen")
	}
	// Simulate an older binary rewriting the file without the new field.
	s.byID[row.ID].Scope.DisposableOnly = false
	s.codes[pending.Hash].Scope.DisposableOnly = false
	if _, ok := s.Authenticate(token); ok {
		t.Fatal("loaded a wider token")
	}
	if _, _, _, err := s.Redeem(raw, RedeemRequest{Kind: KindBearer}); err != ErrBadCode {
		t.Fatal("redeemed a wider code", err)
	}
}
