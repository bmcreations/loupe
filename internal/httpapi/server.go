package httpapi

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/loupe/internal/awake"
	"github.com/bmcreations/loupe/internal/clipshare"
	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/pairing"
	"github.com/bmcreations/loupe/internal/peer"
	"github.com/bmcreations/loupe/internal/record"
	"github.com/bmcreations/loupe/internal/session"
	"github.com/bmcreations/loupe/internal/t3"
	"github.com/bmcreations/loupe/internal/target/ios"
	"github.com/bmcreations/loupe/internal/trace"
	"github.com/bmcreations/loupe/internal/wsx"
	"github.com/quic-go/webtransport-go"
)

// Server wires the manager to HTTP routes and serves the browser client.
type Server struct {
	borrowWork      sync.WaitGroup
	recordingOwners sync.Map
	mgr             *Manager
	hardware        hardwareLeases
	// inputs remembers when each target last took input, for the settle
	// gate before a match tap (settle.go).
	inputs lastInputs
	// prompts holds the permission prompt last seen on each target
	// (prompt.go).
	prompts          promptBook
	promptPolicyPath string
	// desk holds what waits for a person: prompts and agents' requests to
	// loosen the policy (prompt_questions.go).
	desk  promptDesk
	web   fs.FS
	trace *trace.Writer
	// lifeViewers remembers which viewer last shut down or reset each
	// target, so the boot that follows counts as that person (lifeviewer.go).
	lifeViewers lifeViewers
	// claims holds agents' claims and the hands-off set (claims.go).
	claims *claimBook
	// txns holds agents' transactions, in memory (transactions.go).
	txns *txnStore
	// pills caches whether liveswap's in-app pill shows on a target, for
	// Transaction.InAppPill (inapppill.go).
	pills *pillCache
	// restores holds what claim-scoped settings were before a claim changed
	// them, so the claim's end can put them back (settingsrestore.go).
	restores settingsLedger
	// exts is the registry /api/ext/ passes through to (extension.go).
	exts *extensionRegistry
	// managed adds and removes the extensions loupe runs itself
	// (managed.go); nil when it runs none.
	managed ManagedExtensions
	// flags holds what people flagged for agents (flags.go).
	flags *flagStore
	// presets holds named groups of device settings (presets.go).
	presets *presetStore
	// findT3 locates the T3 CLI; nil uses t3.Find. Tests swap in a fake.
	findT3 func() (t3.CLI, error)
	// flagDir is where flags sent to T3 are written; empty is the user
	// cache dir's loupe/flags.
	flagDir string
	// destPath is destinations.json; empty offers no commands or webhooks.
	destPath string
	t3cache  t3Cache
	// feedback holds agents' reports on loupe itself (feedback.go).
	feedback feedbackStore
	// previews holds each apksim target's preview tickets and its prepared
	// build (preview.go).
	previews previewStore

	// version is what /api/version reports (version.go).
	version string
	// distribution is what /api/version reports as distribution: app, brew,
	// dev, or empty (version.go).
	distribution string

	// serverID is a random per-process UUID emitted as X-Loupe-Server-ID on
	// /api/targets, /api/version, and /api/config so POST /api/servers can
	// reject self-peering while allowing two processes on one machine.
	serverIDMu sync.Mutex
	serverID   string

	// handoffURL is the link /api/handoff builds on (handoff.go).
	handoffURL string
	// lan is what /api/lan answers with (lan.go); nil turns it off.
	lan *lanListen

	assets map[string]clientAsset
	build  string

	// token is the shared secret every request must present. Empty disables
	// the check entirely, which is what -no-auth selects.
	token string

	// pairing holds device sessions and pending pairing codes (pairing.go).
	// Nil when sessions.json could not be read: only the master token works
	// then, and the pairing routes answer 404.
	pairing *pairing.Store
	// pairLimit throttles failed POST /api/pair attempts.
	pairLimit *pairLimiter
	approvals approvalInbox
	// cookieSet is when each browser session's cookie was last sent, so its
	// Max-Age is refreshed once a day rather than on every response.
	cookieMu  sync.Mutex
	cookieSet map[string]time.Time

	// cfg is the persisted settings store. Nil leaves /api/config answering
	// 404, which is what a build with no config file selects.
	cfg *ConfigStore

	// avds creates AVDs through the android CLI, which it looks up per
	// request: /api/avds answers 404 while there is none, or while it would
	// create AVDs where loupe does not read them.
	avds *AVDCreator
	// android installs the android CLI and adb (androidtools.go), one install
	// at a time shared with remote. Nil leaves /api/android/cli answering 404.
	android *AndroidTools
	// apksim lists, creates and turns off apksim simulators (apksimhost.go).
	// Nil offers no apksim platform.
	apksim *APKSimHost
	// glos lists aglose apksim rows (gloshost.go). Nil offers none.
	glos *GlosHost
	// remote reserves Firebase remote devices through the same CLI
	// (remote.go). Set even without the CLI, which is looked up per call:
	// /api/remote/account then reports cliInstalled false and the routes
	// that need the CLI answer 503.
	remote *RemoteDevices
	// revyl starts Revyl cloud devices through the user's revyl CLI
	// (revyl.go). Nil answers 404 on /api/revyl*.
	revyl *RevylDevices
	// cloud holds all registered cloud device providers served under
	// /api/cloud/* (including adapters for remote and revyl when set).
	cloud *cloud.Registry
	// devs creates AVDs through avdmanager and simulators through simctl
	// from what is installed. Nil when neither can, and /api/devices then
	// answers 404.
	devs *DeviceCreator
	// slot is the one creation in flight, shared by avds and devs. Nil until
	// either is set, which leaves withCreation a no-op.
	slot *createSlot

	// wtServer upgrades WebTransport sessions. Nil when HTTP/3 is not running,
	// in which case the client falls back to the WebSocket transport.
	wtServer *webtransport.Server

	// awake keeps the Mac from idle-sleeping while a viewer is attached or an
	// agent has driven a device recently. Nil keeps nothing awake.
	awake *awake.Keeper

	// aapt2 reads an uploaded APK's package name. Empty when the SDK has no
	// build-tools, which leaves ?package= as the only source.
	aapt2 string
	// bundletool finds the command that turns an uploaded .aab into APKs,
	// on each such install. Nil means there is none.
	bundletool func() ([]string, error)

	// peers is the registry of servers this one merges targets from. Nil
	// answers /api/servers 404.
	peers *peer.Registry
	// peerSync serializes syncPeers: two peers' pollers finish at once, and
	// the older merge must not be the one applied last.
	peerSync sync.Mutex

	// clipShare is the shared clipboard /api/clipboard/shared serves and
	// the peer bridges carry. Nil answers that route 404.
	clipShare *clipshare.Service
	// bridgeMu guards bridges, one cancel per peer bridged
	// (clipshare_bridge.go).
	bridgeMu sync.Mutex
	bridges  map[string]context.CancelFunc

	// recordings holds /api/record's recordings. Nil answers 501.
	recordings *record.Store

	// ffmpeg finds the binary a contact sheet runs. Nil is record.FFmpeg;
	// tests replace it to stand for a Mac without ffmpeg.
	ffmpeg func() (string, error)

	// hostModel names this machine for GET /api/config (hostmodel.go). Nil
	// leaves the field out.
	hostModel func() string

	// shares tracks scoped streams and share deadlines (share.go).
	shares shareHub
}

// SetAAPT2 gives /api/install the aapt2 binary it reads package names with.
// Empty leaves the name to ?package=.
func (s *Server) SetAAPT2(path string) { s.aapt2 = path }

// SetBundletool gives /api/install the lookup it runs when the upload is an
// App Bundle. It runs per install, so bundletool installed while loupe runs
// is found without a restart.
func (s *Server) SetBundletool(find func() ([]string, error)) { s.bundletool = find }

// KeepAwake attaches the keeper that holds off idle sleep while loupe is in use.
func (s *Server) KeepAwake(k *awake.Keeper) { s.awake = k }

// EnableWebTransport attaches the HTTP/3 server that upgrades WebTransport
// sessions. Without it the /wt endpoint reports 404 and clients use WebSocket.
func (s *Server) EnableWebTransport(wt *webtransport.Server) { s.wtServer = wt }

// NewServer builds the HTTP handler set. web is the filesystem holding the
// browser client, normally an embedded one. tracer may be nil.
func NewServer(mgr *Manager, web fs.FS, tracer *trace.Writer) *Server {
	s := &Server{mgr: mgr, web: web, trace: tracer}
	s.claims = newClaimBook(tracer.Record)
	s.claims.follow = &mgr.follow
	s.claims.ended = s.settleSettingsLater
	s.txns = newTxnStore(tracer.Record)
	s.pills = newPillCache()
	s.presets = &presetStore{}
	s.exts = newExtensionRegistry()
	s.flags = newFlagStore()
	mgr.SetTrace(tracer)
	mgr.useClaims(s.claims)
	mgr.SetHandsOff(s.claims.isHandsOff)
	mgr.SetOnUnregister(s.previews.drop)
	build, page, files := stampIndex(web)
	s.build = build
	s.assets = clientAssets(web, page, files)
	return s
}

var clientModules = []string{"jitter.js", "transport.js", "pane.js", "panes.js", "paneheader.js", "orientation.js", "layout.js", "sheet.js", "handedness.js", "appearance.js", "health.js", "pill.js", "drawer.js", "targets.js", "corners.js", "fold.js", "appcard.js", "devicesettings.js", "inspect.js", "toast.js", "eventlog.js", "livecheck.js", "immersive.js", "doubletap.js", "keyboard.js", "clipboard.js", "touches.js", "sync.js", "control.js", "streamconfig.js", "connstats.js", "states.js", "newdevice.js", "helpsheets.js", "record.js", "pip.js", "peek.js", "drop.js", "rotate.js", "panels.js", "cursor.js", "servers.js", "extpage.js", "extoverlay.js", "zoom.js", "flag.js", "camera.js", "embed.js"}

// no-store does not evict a URL a browser already cached, and iOS will not
// drop it, so a URL that does not change with the content keeps serving the
// old file.
func stampIndex(web fs.FS) (build string, page []byte, files map[string][]byte) {
	h := sha256.New()
	files = make(map[string][]byte)
	for _, name := range append([]string{"app.js", "style.css"}, clientModules...) {
		b, err := fs.ReadFile(web, name)
		if err != nil {
			continue
		}
		// Hash the same snapshot we serve, including boundaries: moving bytes
		// between files must change both immutable URLs.
		fmt.Fprintf(h, "%s:%d:", name, len(b))
		h.Write(b)
		files[name] = b
	}
	build = hex.EncodeToString(h.Sum(nil)[:16])

	page, _ = fs.ReadFile(web, "index.html")
	page = bytes.ReplaceAll(page, []byte(`src="/app.js"`), []byte(`src="/app.js?b=`+build+`"`))
	page = bytes.ReplaceAll(page, []byte(`href="/style.css"`), []byte(`href="/style.css?b=`+build+`"`))

	for name, b := range files {
		if name == "style.css" {
			continue
		}
		for _, dep := range clientModules {
			for _, q := range []string{`'`, `"`} {
				b = bytes.ReplaceAll(b,
					[]byte(q+`./`+dep+q),
					[]byte(q+`./`+dep+`?b=`+build+q))
			}
		}
		files[name] = b
	}
	return build, page, files
}

type clientAsset struct {
	plain, gzip []byte
	stamped     bool
}

// The embed patterns also pick up text outside the build hash, such as
// icon.svg. Compress it too, but never give it an immutable URL.
func clientAssets(web fs.FS, page []byte, files map[string][]byte) map[string]clientAsset {
	assets := make(map[string]clientAsset)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	add := func(name string, b []byte, stamped bool) {
		buf.Reset()
		zw.Reset(&buf)
		zw.Write(b)
		zw.Close()
		assets["/"+name] = clientAsset{b, bytes.Clone(buf.Bytes()), stamped}
	}
	for name, b := range files {
		add(name, b, true)
	}
	if page != nil {
		add("index.html", page, false)
		assets["/"] = assets["/index.html"]
	}
	entries, _ := fs.ReadDir(web, ".")
	for _, e := range entries {
		name := e.Name()
		if _, ok := assets["/"+name]; ok || e.IsDir() {
			continue
		}
		switch path.Ext(name) {
		case ".js", ".css", ".html", ".svg", ".json":
			if b, err := fs.ReadFile(web, name); err == nil {
				add(name, b, false)
			}
		}
	}
	return assets
}

// route is one entry in the table Handler registers from. Keeping the table
// as a value, rather than a sequence of inline mux.HandleFunc calls, is what
// lets Routes and Handler share one list instead of two that could silently
// drift apart -- Routes is what apischema's route-coverage test walks (see
// TestEveryJSONRouteHasASchemaEntry), and a path added only to one of them
// would either serve traffic no schema describes or describe an endpoint
// that answers 404.
//
// methods names every HTTP method this route's handler actually answers, so
// coverage can be checked per method+path rather than per path alone -- a
// path registers one handler regardless of method (net/http's mux routes on
// the path only), but /api/config and /api/settings each read on GET and
// write on PUT with two different response shapes, and a route-coverage
// check keyed on path alone cannot tell "GET has a schema entry" from "PUT
// does". Handler enforces it directly, below, so this is not just a label:
// TestPUTOnAGETOnlyRouteIs405 (server_test.go) checks that adding a method
// here without a matching handler branch fails, by asserting a method this
// list does not name is rejected.
//
// plainNotAllowed, when set, is the plain-text body Handler writes for a
// disallowed method instead of the ordinary JSON ErrorResponse. It exists
// for the two 405s that predate ErrorResponse and apischema's route
// coverage (see that package's endpoints comment): handleInput's own
// "POST only" and handleEvents' own "GET only". Both handlers still carry
// their own inline method check too, reachable only when a test calls them
// directly rather than through Handler -- see agent_test.go and
// events_test.go -- and this field is what keeps Handler's centralized
// check from writing different bytes than that inline check would have.
type route struct {
	path            string
	methods         []string
	handler         func(*Server, http.ResponseWriter, *http.Request)
	plainNotAllowed string
}

var routes = []route{
	{"/api/targets", []string{http.MethodGet}, (*Server).handleTargets, ""},
	{"/api/servers", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleServers, ""},
	{"/api/log", []string{http.MethodPost}, (*Server).handleClientLog, ""},
	{"/api/stats", []string{http.MethodGet}, (*Server).handleStats, ""},
	{"/healthz", []string{http.MethodGet}, (*Server).handleHealth, ""},
	{"/ws", []string{http.MethodGet}, (*Server).handleWS, ""},
	// A WebTransport session opens with an extended CONNECT
	// (RFC 9220/draft webtransport-http3, ":protocol" webtransport), not
	// GET -- http3.Server hands that through as r.Method == "CONNECT". GET
	// stays too: 1be73c4 (before the central method check existed)
	// accepted it, and handleWebTransport itself only ever looked at
	// r.Header/query, never r.Method, so nothing here narrows what already
	// worked. Omitting CONNECT is what silently broke every WebTransport
	// session (round-5 review of 28d320b): the central check now rejects
	// it with a 405 before handleWebTransport, and no test previously drove
	// a CONNECT request through Handler to notice.
	{"/wt", []string{http.MethodGet, http.MethodConnect}, (*Server).handleWebTransport, ""},
	{"/api/prompts/policy", []string{http.MethodGet, http.MethodPut}, (*Server).handlePromptPolicy, ""},
	{"/api/prompts/questions", []string{http.MethodGet}, (*Server).handlePromptQuestions, ""},
	{"/api/prompts/answer", []string{http.MethodPost}, (*Server).handlePromptAnswer, ""},
	{relayPromptPath, []string{http.MethodPost, http.MethodPut}, (*Server).handlePromptRelay, ""},
	{"/api/ui", []string{http.MethodGet}, (*Server).handleUI, ""},
	{"/api/input", []string{http.MethodPost}, (*Server).handleInput, "POST only"},
	{"/api/control/release", []string{http.MethodPost}, (*Server).handleControlRelease, "POST only"},
	{"/api/sequence", []string{http.MethodPost}, (*Server).handleSequence, "POST only"},
	{"/api/screenshot", []string{http.MethodGet}, (*Server).handleScreenshot, ""},
	{"/api/record", []string{http.MethodGet, http.MethodPost}, (*Server).handleRecord, ""},
	{"/api/record/", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleRecordItem, ""},
	{"/api/install", []string{http.MethodPost, http.MethodDelete}, (*Server).handleInstall, ""},
	{"/api/preview", []string{http.MethodGet, http.MethodPost}, (*Server).handlePreview, ""},
	{"/api/preview/start", []string{http.MethodPost}, (*Server).handlePreviewStart, "POST only"},
	{"/api/media", []string{http.MethodPost}, (*Server).handleMedia, ""},
	{"/api/drop", []string{http.MethodPost}, (*Server).handleDrop, ""},
	{"/api/push", []string{http.MethodPost}, (*Server).handlePush, ""},
	{relayHardwarePath, []string{http.MethodGet, http.MethodPost}, (*Server).handleHardware, ""},
	{"/api/hardware", []string{http.MethodGet, http.MethodPost}, (*Server).handleHardware, ""},
	{"/api/camera", []string{http.MethodPost, http.MethodDelete}, (*Server).handleCamera, ""},
	{"/api/camera/sources", []string{http.MethodGet}, (*Server).handleCameraSources, ""},
	{"/api/camera/feed", []string{http.MethodDelete}, (*Server).handleCameraFeed, ""},
	{"/api/camera/helper", []string{http.MethodPost, http.MethodDelete}, (*Server).handleCameraHelper, ""},
	{"/api/logcat", []string{http.MethodGet}, (*Server).handleLogcat, ""},
	{"/api/crashes", []string{http.MethodGet}, (*Server).handleCrashes, ""},
	{"/api/crashes/", []string{http.MethodGet}, (*Server).handleCrash, ""},
	{"/api/frame", []string{http.MethodGet}, (*Server).handleFrame, ""},
	{"/api/handoff", []string{http.MethodGet}, (*Server).handleHandoff, ""},
	{"/api/lan", []string{http.MethodGet}, (*Server).handleLAN, ""},
	{"/api/overlays", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleOverlays, ""},
	{"/api/extensions", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleExtensions, ""},
	{"/api/extensions/managed", []string{http.MethodPost, http.MethodDelete}, (*Server).handleManagedExtensions, ""},
	{"/api/ext/", []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete}, (*Server).handleExtensionProxy, ""},
	{"/api/overlays/image", []string{http.MethodGet}, (*Server).handleOverlayImage, ""},
	{"/api/frame/asset", []string{http.MethodGet}, (*Server).handleFrameAsset, ""},
	{"/api/config", []string{http.MethodGet, http.MethodPut}, (*Server).handleConfig, ""},
	{"/api/events", []string{http.MethodGet}, (*Server).handleEvents, "GET only"},
	{"/api/app", []string{http.MethodGet}, (*Server).handleApp, ""},
	{"/api/apps", []string{http.MethodGet}, (*Server).handleApps, ""},
	{"/api/app-file", []string{http.MethodGet, http.MethodPut}, (*Server).handleAppFile, ""},
	{"/api/files", []string{http.MethodGet}, (*Server).handleFiles, ""},
	{"/api/settings", []string{http.MethodGet, http.MethodPut}, (*Server).handleSettings, ""},
	{"/api/presets", []string{http.MethodGet, http.MethodPut, http.MethodDelete}, (*Server).handlePresets, ""},
	{"/api/presets/apply", []string{http.MethodPost}, (*Server).handlePresetApply, ""},
	{"/api/clipboard", []string{http.MethodGet, http.MethodPost}, (*Server).handleClipboard, ""},
	{"/api/clipboard/shared", []string{http.MethodGet, http.MethodPost}, (*Server).handleSharedClipboard, ""},
	{"/api/flags", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleFlags, ""},
	{"/api/flags/end", []string{http.MethodPost}, (*Server).handleFlagEnd, ""},
	{"/api/flags/listeners", []string{http.MethodGet}, (*Server).handleFlagListeners, ""},
	{"/api/flags/destinations", []string{http.MethodGet}, (*Server).handleFlagDestinations, ""},
	{"/api/flags/shot", []string{http.MethodGet}, (*Server).handleFlagShot, ""},
	{"/api/feedback", []string{http.MethodGet, http.MethodPost}, (*Server).handleFeedback, ""},
	{"/api/avds", []string{http.MethodPost}, (*Server).handleCreateAVD, ""},
	{"/api/avds/profiles", []string{http.MethodGet}, (*Server).handleAVDProfiles, ""},
	{"/api/android/cli", []string{http.MethodGet, http.MethodPost}, (*Server).handleAndroidCLI, ""},
	{"/api/android/cli/upgrade", []string{http.MethodPost}, (*Server).handleAndroidCLIUpgrade, ""},
	{"/api/remote", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleRemote, ""},
	{"/api/remote/extend", []string{http.MethodPost}, (*Server).handleRemoteExtend, ""},
	{"/api/remote/account", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleRemoteAccount, ""},
	{"/api/remote/cli", []string{http.MethodPost}, (*Server).handleRemoteCLI, ""},
	{"/api/remote/models", []string{http.MethodGet}, (*Server).handleRemoteModels, ""},
	{"/api/revyl", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleRevyl, ""},
	{"/api/revyl/account", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleRevylAccount, ""},
	{"/api/revyl/billing", []string{http.MethodGet}, (*Server).handleRevylBilling, ""},
	{"/api/revyl/cli", []string{http.MethodPost}, (*Server).handleRevylCLI, ""},
	{"/api/revyl/targets", []string{http.MethodGet}, (*Server).handleRevylTargets, ""},
	{"/api/cloud/providers", []string{http.MethodGet}, (*Server).handleCloudProviders, ""},
	{"/api/cloud/{provider}/sessions", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleCloudSessions, ""},
	{"/api/cloud/{provider}/sessions/extend", []string{http.MethodPost}, (*Server).handleCloudSessionsExtend, ""},
	{"/api/cloud/{provider}/catalog", []string{http.MethodGet}, (*Server).handleCloudCatalog, ""},
	{"/api/cloud/{provider}/account", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleCloudAccount, ""},
	{"/api/cloud/{provider}/cli", []string{http.MethodPost}, (*Server).handleCloudCLI, ""},
	{"/api/cloud/{provider}/billing", []string{http.MethodGet}, (*Server).handleCloudBilling, ""},
	{"/api/devices/options", []string{http.MethodGet}, (*Server).handleDeviceOptions, ""},
	{"/api/devices/shutdown", []string{http.MethodPost}, (*Server).handleDeviceShutdown, ""},
	{"/api/devices/boot", []string{http.MethodGet, http.MethodPost}, (*Server).handleDeviceBoot, ""},
	{"/api/devices/reset", []string{http.MethodPost}, (*Server).handleDeviceReset, ""},
	{"/api/snapshots", []string{http.MethodGet, http.MethodPost}, (*Server).handleSnapshots, ""},
	{"/api/snapshots/", []string{http.MethodPost, http.MethodDelete}, (*Server).handleSnapshotItem, ""},
	{"/api/devices", []string{http.MethodPost, http.MethodDelete}, (*Server).handleDevices, ""},
	{"/api/devices/handsoff", []string{http.MethodPost}, (*Server).handleHandsOff, ""},
	{"/api/borrow", []string{http.MethodGet, http.MethodPost}, (*Server).handleBorrow, ""},
	{"/api/return", []string{http.MethodPost}, (*Server).handleBorrow, ""},
	{"/api/claims", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleClaims, ""},
	{"/api/arbitrate", []string{http.MethodPost}, (*Server).handleArbitrate, ""},
	{"/api/follow", []string{http.MethodGet}, (*Server).handleFollow, ""},
	{"/api/transactions", []string{http.MethodGet, http.MethodPost, http.MethodDelete}, (*Server).handleTransactions, ""},
	{"/api/agents", []string{http.MethodGet}, (*Server).handleAgents, ""},
	{"/api/auth", []string{http.MethodGet}, (*Server).handleAuth, ""},
	{PairPagePath, []string{http.MethodGet}, (*Server).handlePairPage, ""},
	{"/api/version", []string{http.MethodGet}, (*Server).handleVersion, ""},
	{"/api/pair", []string{http.MethodPost}, (*Server).handlePair, ""},
	{"/api/pairings", []string{http.MethodGet, http.MethodPost}, (*Server).handlePairings, ""},
	{"/api/pairings/scoped", []string{http.MethodPost}, (*Server).handleScopedPairing, ""},
	{"/api/pairings/approval", []string{http.MethodGet, http.MethodPost}, (*Server).handleApproval, ""},
	{"/api/pairings/", []string{http.MethodDelete}, (*Server).handlePairingItem, ""},
	{"/api/sessions", []string{http.MethodGet, http.MethodDelete}, (*Server).handleSessions, ""},
	{"/api/sessions/", []string{http.MethodDelete}, (*Server).handleSessionItem, ""},
	{"/api/shares", []string{http.MethodGet, http.MethodPost}, (*Server).handleShares, ""},
	{"/api/shares/", []string{http.MethodPost, http.MethodDelete}, (*Server).handleShareItem, ""},
}

// Route is one method+path pair Handler actually serves.
type Route struct {
	Method string
	Path   string
}

// Routes returns every method+path pair Handler registers, in registration
// order, excluding "/" -- the catch-all that serves the static client
// bundle, not a JSON endpoint. It exists so a route-coverage test outside
// this package (apischema, which already imports httpapi for its response
// types) can walk the same table Handler itself registers from, keyed the
// same way its own endpoint entries are: by method and path together, not
// path alone.
func Routes() []Route {
	var out []Route
	for _, r := range routes {
		for _, m := range r.methods {
			out = append(out, Route{Method: m, Path: r.path})
		}
	}
	return out
}

// Handler returns the configured mux.
//
// Every route's methods list is enforced here, centrally, before its handler
// ever runs -- net/http's ServeMux routes on the path alone, so without this
// a route table entry naming only GET would still answer a PUT with whatever
// the handler happened to do (nothing, for most of them: several never
// checked r.Method at all). Adding a method to a route's list without a
// handler branch for it is therefore not silently permissive.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, r := range routes {
		r := r
		mux.HandleFunc(r.path, func(w http.ResponseWriter, req *http.Request) {
			if !methodAllowed(r.methods, req.Method) {
				w.Header().Set("Allow", strings.Join(r.methods, ", "))
				if r.plainNotAllowed != "" {
					http.Error(w, r.plainNotAllowed, http.StatusMethodNotAllowed)
				} else {
					writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
				}
				return
			}
			if session := agentName(req.Header.Get(HeaderSession)); session != "" && s.claims != nil {
				s.claims.renewBorrows(session)
			}
			s.traceRequest(r.path, w, req, func(w http.ResponseWriter) { r.handler(s, w, req) })
		})
	}
	mux.HandleFunc("/", s.handleRoot)
	return s.authed(mux)
}

// traceRequest serves one request and, for /api, records how long the handler
// took, its deferred cleanup included, so time a route's own tookMs leaves out
// shows in the trace. An upgrade or a CONNECT is a stream, and wsx.Upgrade
// asserts http.Hijacker on the writer itself, so those run unwrapped and
// unrecorded.
func (s *Server) traceRequest(path string, w http.ResponseWriter, r *http.Request, serve func(http.ResponseWriter)) {
	if !strings.HasPrefix(path, "/api/") || r.Method == http.MethodConnect || r.Header.Get("Upgrade") != "" {
		serve(w)
		return
	}
	began := time.Now()
	rec := &statusRecorder{ResponseWriter: w}
	serve(rec)
	// path is the route's pattern, not the URL, which can carry IDs.
	line := map[string]any{
		"kind": "request", "path": path, "method": r.Method,
		"start": began.Format(time.RFC3339Nano), "tookMs": time.Since(began).Milliseconds(),
		"status": cmp.Or(rec.status, http.StatusOK),
	}
	s.trace.Record(line)
}

// methodAllowed reports whether method is one methods names, or HEAD
// whenever GET is -- the one method net/http conventionally serves
// alongside GET without a route needing to say so twice, and what
// handleEvents relied on (GET and HEAD both) before this check existed.
func methodAllowed(methods []string, method string) bool {
	for _, m := range methods {
		if m == method {
			return true
		}
		if method == http.MethodHead && m == http.MethodGet {
			return true
		}
	}
	return false
}

// statusRecorder captures the response status so requests can be traced.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

// Unwrap lets an http.ResponseController reach the connection.
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusRecorder) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

// ServeContent and FileServer strip Cache-Control on errors. Decide at
// WriteHeader, when the status of a range or conditional request is known.
type assetResponse struct {
	*statusRecorder
	immutable bool
}

func (w *assetResponse) WriteHeader(code int) {
	h := w.Header()
	if code == http.StatusOK && w.immutable {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
		h.Del("Pragma")
		h.Del("Expires")
	} else if code != http.StatusOK {
		setNoStore(w)
		if h.Get("Content-Encoding") == "gzip" {
			h.Del("Content-Encoding")
			h.Del("Content-Length")
		}
	}
	w.statusRecorder.WriteHeader(code)
}

// An explicit gzip weight overrides a wildcard, including gzip;q=0.
func acceptsGzip(h http.Header) bool {
	wildcard := false
	for _, line := range h.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(line, ",") {
			name, param, weighted := strings.Cut(item, ";")
			name = strings.TrimSpace(name)
			if name != "*" && !strings.EqualFold(name, "gzip") {
				continue
			}
			allowed := true
			if weighted {
				key, value, _ := strings.Cut(param, "=")
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				allowed = strings.EqualFold(strings.TrimSpace(key), "q") && err == nil && q > 0 && q <= 1
			}
			if name != "*" {
				return allowed
			}
			wildcard = allowed
		}
	}
	return wildcard
}

// handleRoot serves the stamped client page, and everything else from the
// embedded filesystem.
//
// Every request is traced. A client that fails before it opens its WebSocket
// produces no metrics at all, so without this there is no way to tell a page
// that never loaded from one that loaded and then died, and no way to see
// which asset a browser actually asked for.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	rec := &assetResponse{statusRecorder: &statusRecorder{ResponseWriter: w}}
	setNoStore(rec)
	rec.Header().Set("Content-Security-Policy", s.frameAncestors(r))

	asset, ok := s.assets[r.URL.Path]
	switch {
	case r.URL.Path == manifestPath:
		s.handleManifest(rec, r)
	case ok:
		// Only cache the exact URL emitted by stampIndex. A share listener
		// may already have stripped a token from the original query.
		rec.immutable = asset.stamped && r.URL.RawQuery == "b="+s.build && r.Header.Get(HeaderShare) == "" &&
			(r.Method == http.MethodGet || r.Method == http.MethodHead)
		rec.Header().Add("Vary", "Accept-Encoding")
		body := asset.plain
		if r.Header.Get("Range") == "" && acceptsGzip(r.Header) {
			body = asset.gzip
			rec.Header().Set("Content-Encoding", "gzip")
			rec.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		name := r.URL.Path
		if name == "/" {
			name = "index.html"
		}
		http.ServeContent(rec, r, name, time.Time{}, bytes.NewReader(body))
	default:
		http.FileServer(http.FS(s.web)).ServeHTTP(rec, r)
	}

	s.trace.Record(map[string]any{
		"kind":        "http",
		"path":        r.URL.Path,
		"query":       redactQuery(r.URL.RawQuery),
		"status":      rec.status,
		"bytes":       rec.bytes,
		"contentType": rec.Header().Get("Content-Type"),
		"ua":          r.UserAgent(),
		"proto":       r.Proto,
	})
}

func (s *Server) handleTargets(w http.ResponseWriter, r *http.Request) {
	// ?local=1 is how a hub polls this server: only its own rows, so two
	// servers that peer with each other do not list each other's rows back.
	s.mgr.RescanAVDsForList()
	s.mgr.RescanSimulatorsForList(r.Context())
	rows := s.mgr.Targets
	if r.URL.Query().Get("local") == "1" {
		rows = s.mgr.LocalTargets
	}
	targets := s.decorateCloud(s.revyl.decorate(s.remote.decorate(s.slot.withCreation(rows(r.Context())))))
	// A share sees its one target and nothing else.
	if sc := credOf(r).scope(); sc != nil {
		matches := s.scopeMatcher(sc)
		kept := targets[:0:0]
		for _, t := range targets {
			if matches(t.ID) {
				kept = append(kept, t)
			}
		}
		targets = kept
	}
	s.claims.decorate(targets)
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, t.ID)
	}
	// Traced because its absence is otherwise indistinguishable from a client
	// that never got far enough to ask. A page that loads every asset and then
	// shows no target is either a client that never ran or a server with an
	// empty list, and only this record separates the two.
	s.trace.Record(map[string]any{
		"kind": "http", "path": "/api/targets", "status": 200,
		"targets": ids, "proto": r.Proto, "ua": r.UserAgent(),
	})
	w.Header().Set(HeaderServerID, s.ServerID())
	writeJSON(w, http.StatusOK, targets)
}

// handleClientLog records what the browser reports about itself.
//
// Everything before the first WebSocket frame is invisible from the server: a
// module that throws during evaluation, a missing capability, a transport that
// fails to open. The client beacons those here so a failed load leaves a record
// instead of silence.
func (s *Server) handleClientLog(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	var rec map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&rec); err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if rec == nil {
		rec = map[string]any{}
	}
	// A client record carries location.href, which holds the token whenever
	// the page was opened from a token link the strip redirect didn't see,
	// and a pairing link's code in its fragment.
	for k, v := range rec {
		if str, ok := v.(string); ok && holdsSecretParam(str) {
			rec[k] = redactURL(str)
		}
	}
	rec["kind"] = "client"
	rec["ua"] = r.UserAgent()
	s.trace.Record(rec)
	w.WriteHeader(http.StatusNoContent)
}

// handleStats exposes the live counters for both sides of every running
// session, so the stream can be diagnosed without reading numbers off a phone.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.AllStats())
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, OKResponse{OK: true})
}

// handleWS upgrades to a WebSocket and runs one viewer for the requested
// target until the client disconnects or the session ends.
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	targetID := r.URL.Query().Get("target")
	if targetID == "" {
		http.Error(w, "missing ?target=", http.StatusBadRequest)
		return
	}
	// Refused before acquiring, so a client the server cannot serve never
	// boots the target. Upgraded first, as for a shut-down target, so the
	// client reads the reason rather than a bare status code.
	if _, err := session.NegotiateProtocol(r.URL.Query().Get("proto")); err != nil {
		s.trace.Record(map[string]any{"kind": "ws-error", "stage": "protocol", "target": targetID, "err": err.Error()})
		if conn, uerr := wsx.Upgrade(w, r); uerr == nil {
			_ = wsConn{c: conn}.SendControl(session.EndedMessage(session.EndedUnsupportedProtocol))
			_ = conn.Close()
		}
		return
	}

	attempt := map[string]any{"kind": "ws-attempt", "target": targetID, "ua": r.UserAgent()}
	start := s.explicitStart(r, targetID)
	if start {
		attempt["start"] = true
	}
	s.trace.Record(attempt)

	// A share's setup is tracked until its stream is registered, so a revoke
	// or the deadline cancels an open still in progress.
	cred := credOf(r)
	setup, setupDone := s.scopedSetup(r.Context(), cred)
	setup = s.withExplicitStartCtx(setup, start, cred, targetID)
	sess, err := s.acquireFor(setup, cred, targetID)
	setupDone()
	if err != nil {
		s.trace.Record(map[string]any{"kind": "ws-error", "stage": "acquire", "err": err.Error()})
		if errors.Is(err, ErrJustShutDown) {
			// A reconnect hears what the original close said: upgrade, send
			// MsgEnded, and close, rather than a bare 502.
			if conn, uerr := wsx.Upgrade(w, r); uerr == nil {
				_ = wsConn{c: conn}.SendControl(session.EndedMessage(endedReason(err)))
				_ = conn.Close()
				return
			}
		}
		// Report the failure over HTTP rather than upgrading and closing, so
		// the browser surfaces a real status code instead of a bare
		// "connection closed".
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	conn, err := wsx.Upgrade(w, r)
	if err != nil {
		s.trace.Record(map[string]any{"kind": "ws-error", "stage": "upgrade", "err": err.Error()})
		s.mgr.Release(targetID)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.recordPath("websocket", targetID, r.RemoteAddr)
	s.serveViewerFor(credOf(r), targetID, sess, wsConn{c: conn}, session.ViewerOptions{Decodes: session.ParseDecode(r.URL.Query().Get("decode")), Local: isLoopbackAddr(r.RemoteAddr), Acks: r.URL.Query().Get("acks") == "1"})
}

// dispatch routes one decoded client message. Input errors are reported but
// never fatal: a device that rejects one tap should not drop the session.
//
// viewerID identifies which viewer sent payload, so a touch, key or scroll
// can be attributed to it in the event log -- see session.ViewerTouch and its
// siblings. /api/input is a second, viewerless writer into the same session;
// it publishes its own events directly rather than through dispatch.
func (s *Server) dispatch(conn Conn, sess *session.Session, viewerID uint64, payload []byte) error {
	msgType, body := payload[0], payload[1:]
	switch msgType {
	case session.MsgTouch:
		e, err := session.DecodeTouch(body)
		if err != nil {
			return err
		}
		return sess.ViewerTouch(viewerID, e)
	case session.MsgKey:
		e, err := session.DecodeKey(body)
		if err != nil {
			return err
		}
		return sess.ViewerKey(viewerID, e)
	case session.MsgText:
		text, err := session.DecodeText(body)
		if err != nil {
			return err
		}
		return sess.ViewerText(viewerID, text)
	case session.MsgTakeOver:
		return sess.ViewerTakeOver(viewerID)
	case session.MsgReplay:
		sess.ViewerReplay(viewerID)
		return nil
	case session.MsgScroll:
		e, err := session.DecodeScroll(body)
		if err != nil {
			return err
		}
		return sess.ViewerScroll(viewerID, e)
	case session.MsgClientStats:
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			return err
		}
		sess.RecordClientStats(viewerID, raw)
		return nil
	case session.MsgFrameAck:
		// The client presented the frame with this pts. A viewer that is gone,
		// or a body of the wrong length, is dropped quietly: acks arrive once
		// per frame.
		if len(body) < 8 {
			return nil
		}
		if flow, _ := sess.ViewerFlow(viewerID); flow != nil {
			flow.Ack(binary.BigEndian.Uint64(body), time.Now())
		}
		return nil
	case session.MsgPauseVideo:
		if len(body) != 1 {
			return fmt.Errorf("pause video: %d body bytes, want 1", len(body))
		}
		sess.ViewerPauseVideo(viewerID, body[0] != 0)
		return nil
	case session.MsgHello:
		// Its only job was to exist. See MsgHello.
		return nil
	case session.MsgPing:
		clientMicros, err := session.DecodePing(body)
		if err != nil {
			return err
		}
		return conn.SendControl(session.EncodePong(clientMicros, uint64(time.Now().UnixMicro())))
	default:
		return fmt.Errorf("unknown client message type 0x%02x", msgType)
	}
}

// Embedded files have no Last-Modified. Safari can reuse an unversioned
// URL indefinitely unless the response explicitly forbids storage.
func setNoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

// ServerID returns this server instance's random UUID, generating one lazily
// so servers constructed directly in tests also get a unique identity.
func (s *Server) ServerID() string {
	s.serverIDMu.Lock()
	defer s.serverIDMu.Unlock()
	if s.serverID == "" {
		var b [16]byte
		_, _ = rand.Read(b[:])
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		s.serverID = fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
	return s.serverID
}

// Build returns the content hash of the client assets.
func (s *Server) Build() string { return s.build }

func writeJSON(w http.ResponseWriter, status int, body any) {
	// A simulator that would not thaw is the device failing, whatever status
	// the handler picked for its own errors. Most handlers flatten the error
	// with %v, so the text is all that survives to here.
	if e, ok := body.(ErrorResponse); ok && status >= 400 && strings.Contains(e.Error, ios.ErrNotThawed.Error()) {
		status = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
