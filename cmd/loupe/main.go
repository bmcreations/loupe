// Command loupe streams an Android device or emulator to a browser at 60fps.
//
// It is a single static binary that needs only adb at runtime: the
// scrcpy-server jar is embedded and staged to disk on demand, so it can be
// dropped onto a machine inside someone else's network without asking them to
// install a toolchain.
package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bmcreations/loupe/internal/lazyregexp"
	"github.com/bmcreations/loupe/internal/target/ios"

	"github.com/bmcreations/loupe/internal/target/android"
	"github.com/bmcreations/loupe/internal/target/android/apksim"

	"github.com/bmcreations/loupe/internal/awake"
	"github.com/bmcreations/loupe/internal/bonjour"
	"github.com/bmcreations/loupe/internal/clipshare"
	"github.com/bmcreations/loupe/internal/cloud"
	"github.com/bmcreations/loupe/internal/config"
	"github.com/bmcreations/loupe/internal/extmgr"
	"github.com/bmcreations/loupe/internal/httpapi"
	"github.com/bmcreations/loupe/internal/peer"
	"github.com/bmcreations/loupe/internal/record"
	scrcpyserver "github.com/bmcreations/loupe/internal/scrcpy/server"
	"github.com/bmcreations/loupe/internal/target"
	"github.com/bmcreations/loupe/internal/target/revyl"
	"github.com/bmcreations/loupe/internal/trace"
	"github.com/bmcreations/loupe/web"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

// tunnelMTU is the MTU of a Tailscale tun device, and the smallest link this
// server is expected to be reached over.
const tunnelMTU = 1280

// quicInitialPacketSize is the UDP payload quic-go pads Initial packets to.
//
// quic-go defaults this to 1280, which is the tunnel MTU rather than what fits
// inside it: with headers those datagrams are 1308 bytes on the wire over IPv4
// and 1328 over IPv6, and Tailscale drops both. 1200 is quic-go's
// MinInitialPacketSize and leaves room for either header. Path MTU discovery
// stays enabled, so a link that can carry more grows past this after the
// handshake.
const quicInitialPacketSize = 1200

func quicConfig(tr *trace.Writer) *quic.Config {
	return &quic.Config{
		InitialPacketSize: quicInitialPacketSize,
		Tracer:            quicTracer(tr),
		// Reliable stream resets, which is what lets the sender abandon a
		// frame that has gone stale mid-flight while keeping the bytes the
		// peer already has. webtransport-go turns this on for its own
		// listener regardless; it is set here so the dependency is visible
		// where the config is read, and so a config built for any other
		// listener carries it too.
		EnableStreamResetPartialDelivery: true,
	}
}

// settingsWebTransportMaxSessions is SETTINGS_WEBTRANSPORT_MAX_SESSIONS from
// draft-ietf-webtrans-http3-07 and later, which is what Safari looks for.
// webtransport-go advertises only draft-02's SETTINGS_ENABLE_WEBTRANSPORT
// (0x2b603742), so without this the browser reads the SETTINGS frame, finds
// nothing it recognises, and closes the connection with H3_NO_ERROR before
// sending its CONNECT request. Nothing reaches the handler, so the server sees
// a clean handshake and then a polite goodbye.
const settingsWebTransportMaxSessions = 0xc671706a

// maxWebTransportSessions is what that setting advertises. It needs headroom
// over the number of viewers: a reload opens the new session before the old
// one has finished closing.
const maxWebTransportSessions = 16

// Session-level limits on what one client may open and send. A session needs a
// single control stream; everything above that is slack so the limit is never
// the thing that breaks, since running out of session credit stalls silently
// rather than erroring.
const (
	maxSessionStreams = 64
	maxSessionData    = 16 << 20
)

// newWebTransportServer builds the HTTP/3 server WebTransport runs on.
//
// It is a function rather than a literal in main because each of these fields
// is load-bearing in a way that fails silently. webtransport-go sets none of
// them for you, and the failures all look like a healthy handshake followed by
// the browser hanging up:
//
//   - Without NextProtos the server selects no ALPN, because webtransport-go
//     hands this TLS config straight to quic.ListenEarly rather than letting
//     http3.Server fill it in. Clients drop the connection with CRYPTO_ERROR
//     0x178 right after TLS.
//   - Without ConfigureHTTP3Server there is no SETTINGS_ENABLE_WEBTRANSPORT,
//     no HTTP/3 datagram support, and no ConnContext stashing the QUIC
//     connection. Upgrade reads that connection back out of the request
//     context, so every CONNECT fails with "missing QUIC connection" even
//     though the handshake and SETTINGS look fine.
//   - Without Config the session-level stream and data limits are never
//     advertised, and Safari reads an absent limit as zero. Every stream it
//     opens then blocks forever on credit that never arrives: the promise from
//     createBidirectionalStream or createUnidirectionalStream neither resolves
//     nor rejects. Server-opened streams still work, because those run on
//     Safari's own limits, so the session looks alive the whole time.
func newWebTransportServer(addr string, cert tls.Certificate, tr *trace.Writer) *webtransport.Server {
	srv := &webtransport.Server{
		H3: &http3.Server{
			Addr: addr,
			TLSConfig: &tls.Config{
				Certificates: []tls.Certificate{cert},
				NextProtos:   []string{http3.NextProtoH3},
			},
			QUICConfig:         quicConfig(tr),
			AdditionalSettings: webTransportSettings(),
			// Stash the QUIC connection so the pacer can read the path round
			// trip from the transport, which measures it per ACK, instead of
			// waiting for the phone to POST a number over the link it is
			// throttling. Set before ConfigureHTTP3Server, which chains to an
			// existing ConnContext rather than replacing it -- setting it after
			// would drop webtransport-go's own hook and reproduce trap 14's
			// `missing QUIC connection`.
			ConnContext: httpapi.WithQUICConn,
		},
		Config: sessionFlowControl(),
	}
	webtransport.ConfigureHTTP3Server(srv.H3)
	return srv
}

// sessionFlowControl is what the client is allowed to open and send inside one
// WebTransport session, advertised in SETTINGS and topped up by capsules.
//
// The client needs exactly one bidirectional stream, for control. The rest of
// this is headroom: the limits cost nothing when unused, and a client that
// runs out does not fail loudly, it stalls.
func sessionFlowControl() *webtransport.Config {
	return &webtransport.Config{
		MaxIncomingStreams:    maxSessionStreams,
		MaxIncomingUniStreams: maxSessionStreams,
		MaxIncomingData:       maxSessionData,
	}
}

// webTransportSettings is merged into the HTTP/3 SETTINGS frame.
//
// This is the draft-07 spelling of the max-sessions setting, which is what
// Safari 27 responds to. It has to be set here because webtransport-go v0.13.0
// advertises draft-15's 0x14e9cd29 under that name instead. Both go out, along
// with the draft-02 and draft-13 enable settings ConfigureHTTP3Server adds to
// this same map. A browser that finds no setting it recognises closes with
// H3_NO_ERROR before it ever sends CONNECT.
func webTransportSettings() map[uint64]uint64 {
	return map[uint64]uint64{settingsWebTransportMaxSessions: maxWebTransportSessions}
}

type avdList []string

func (a *avdList) String() string     { return strings.Join(*a, ",") }
func (a *avdList) Set(v string) error { *a = append(*a, v); return nil }

// version is set at release by -ldflags "-X main.version=..."; a plain go
// build says dev.
var version = "dev"

func loupeVersion() string { return version }

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println(version)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "start" {
		os.Exit(runStart(os.Args[2:]))
	}
	// `loupe mcp` is a client of a running server, with flags of its own, and
	// must not print the banner: its stdout is the MCP wire.
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		os.Exit(runMCP(os.Args[2:]))
	}
	// So are `loupe pair` and `loupe sessions`, which use the master token
	// to mint codes and manage sessions over loopback.
	if len(os.Args) > 1 && os.Args[1] == "pair" {
		os.Exit(runPair(os.Args[2:]))
	}
	// `loupe setup` checks a new install and offers to fix what is missing.
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		os.Exit(runSetup(os.Args[2:]))
	}
	// `loupe share` mints a share with the master token and holds a tunnel
	// open to it until Ctrl-C; the token itself never leaves this process.
	if len(os.Args) > 1 && os.Args[1] == "share" {
		os.Exit(runShare(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "cloud" {
		os.Exit(runCloud(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "sessions" {
		os.Exit(runSessions(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "flow" {
		os.Exit(runFlow(os.Args[2:], os.Stdout, os.Stderr))
	}
	// `loupe likely-source` searches this directory and talks to no server.
	if len(os.Args) > 1 && os.Args[1] == "likely-source" {
		os.Exit(runLikelySource(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// `loupe ext add` and `loupe ext remove` take the master token too: they
	// change what loupe runs on this Mac.
	if len(os.Args) > 2 && os.Args[1] == "ext" && os.Args[2] == "add" {
		os.Exit(runExtAdd(os.Args[3:]))
	}
	if len(os.Args) > 2 && os.Args[1] == "ext" && os.Args[2] == "remove" {
		os.Exit(runExtRemove(os.Args[3:]))
	}
	// Anything else that is not a flag is a CLI command against a running
	// server. An unknown word is an error: flag.Parse would stop at it and
	// start a server, ignoring it.
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		switch name := os.Args[1]; name {
		case "help":
			printCLIHelp(os.Stdout)
			os.Exit(0)
		default:
			cmd, rest, ok := resolveCLICommand(os.Args[1:])
			if !ok {
				if name == "ext" {
					fmt.Fprintf(os.Stderr, "loupe: `loupe ext` takes list, call, add or remove; `loupe help` lists them\n")
				} else {
					fmt.Fprintf(os.Stderr, "loupe: unknown command %q; `loupe help` lists them\n", name)
				}
				os.Exit(2)
			}
			os.Exit(runCLI(cmd, rest))
		}
	}
	tightenOutput(os.Stdout)
	tightenOutput(os.Stderr)
	def := config.Default()
	var (
		configPath     = flag.String("config", "", "settings file to read and write (default: the per-user application support dir)")
		addr           = flag.String("addr", def.Addr, "listen address")
		adbPath        = flag.String("adb", "", "path to adb (default: adb on PATH)")
		serverJar      = flag.String("scrcpy-server", "", "path to a scrcpy-server jar to use instead of the embedded one")
		serverVersion  = flag.String("scrcpy-version", "", "version string for -scrcpy-server; must match that jar exactly")
		emulatorPath   = flag.String("emulator", "", "path to the emulator binary (default: the one in the Android SDK, then emulator on PATH)")
		androidSDK     = flag.String("android-sdk", "", "Android SDK root (default: ANDROID_HOME, ANDROID_SDK_ROOT, then ~/Library/Android/sdk)")
		avdManager     = flag.String("android-avdmanager", "", "path to avdmanager, which creates AVDs from installed system images (default: cmdline-tools/*/bin in the Android SDK)")
		androidCLI     = flag.String("android-cli", "", "path to Google's android CLI, which creates AVDs from the picker (default: /usr/local/bin/android, then /opt/homebrew/bin/android)")
		bundletool     = flag.String("bundletool", "", "path to bundletool, a script or bundletool-all.jar, which /api/install runs to turn an .aab into APKs (default: bundletool on PATH, then /opt/homebrew/bin, then /usr/local/bin)")
		cloudOptIn     = flag.String("experimental-cloud", os.Getenv("LOUPE_EXPERIMENTAL_CLOUD"), "experimental cloud provider IDs, comma-separated, or all (LOUPE_EXPERIMENTAL_CLOUD)")
		revylCLI       = flag.String("revyl-cli", "", "path to the revyl CLI, which starts Revyl cloud devices on your own account (default: ~/.revyl/bin/revyl, /opt/homebrew/bin, /usr/local/bin, then a copy an earlier loupe downloaded)")
		gpu            = flag.String("gpu", "host", "emulator -gpu mode; only 'host' reaches 60fps")
		synthetic      = flag.Bool("synthetic", false, "register a synthetic 60fps test pattern target")
		syntheticIdle  = flag.Bool("synthetic-fallback", true, "register the synthetic target when no device, emulator or simulator is found; Handset turns this off so a Mac with none shows none")
		noADB          = flag.Bool("no-adb", false, "skip adb (Android) device discovery; see -no-simulators and -no-ios-devices")
		noDevices      = flag.Bool("no-devices", false, "alias for -no-adb")
		xcrunnerPath   = flag.String("xcrunner", ".build/xcrunner", "built XCUITest runner (make xcrunner TEAM=...); iPhones below iOS 27 take touches through it over a cable")
		simcapPath     = flag.String("simcap", "", "path to the simcap helper (default: .build/simcap when it exists, then simcap on PATH); iOS simulators are listed only when it exists (make simcap)")
		noSimulators   = flag.Bool("no-simulators", false, "skip iOS simulator discovery")
		noIOSDevices   = flag.Bool("no-ios-devices", false, "skip physical iPhone and iPad discovery through devicectl")
		maxSize        = flag.Int("max-size", def.MaxSize, "cap the longest edge of the video, in pixels")
		maxFPS         = flag.Int("max-fps", def.MaxFPS, "cap the capture frame rate")
		bitrate        = flag.Int("bitrate", def.BitRate, "video bitrate in bits per second; raise it on a LAN, lower it over a relay")
		videoCodec     = flag.String("video-codec", def.VideoCodec, "device-side encoder: h264, h265 or av1; only h264 is known to decode in the browser")
		keyframeSecs   = flag.Int("keyframe-interval", def.KeyframeIntervalSec, "seconds between keyframes; bounds how long any wait-for-keyframe stall can last; 0 is 1 on Android, 5 on a simulator")
		maxBufferMs    = flag.Int("max-buffer", def.MaxBufferMs, "ceiling on the client's jitter buffer in ms; absorbs clumped arrivals at the cost of that much added tap latency")
		humanHoldMs    = flag.Int("human-hold", def.HumanHoldMs, "ms a viewer's last input keeps agents' /api/input off the device")
		adaptive       = flag.Bool("adaptive-bitrate", def.AdaptiveBitRate, "relaunch the encoder below -bitrate when the link cannot carry what it produces, and probe back up when it can")
		emuPauseSec    = flag.Int("emulator-pause", def.EmulatorPauseSec, "seconds a headless emulator goes unused before it is paused; 0 never pauses")
		emuShutSec     = flag.Int("emulator-shutdown", def.EmulatorShutdownSec, "seconds a headless emulator goes unused before it is shut down; 0 never shuts one down")
		emuKeepFlag    = flag.Bool("emulator-keep-state", def.EmulatorKeepState, "save an emulator's state into its snapshot before shutting it down, so the next boot resumes it")
		emuSlimFlag    = flag.Bool("emulator-slim", def.EmulatorSlim, "boot AVDs with a 2048 MB RAM cap, headless binary, trimmed host subsystems, and non-essential guest apps disabled")
		simSlimFlag    = flag.Bool("simulator-slim", def.SimulatorSlim, "boot simulators with background daemons disabled, which frees most of their memory")
		simPauseSec    = flag.Int("simulator-pause", def.SimulatorPauseSec, "seconds a simulator this server booted slim goes unused before it is frozen; 0 never freezes")
		simShutSec     = flag.Int("simulator-shutdown", def.SimulatorShutdownSec, "seconds a simulator this server booted slim goes unused before it is shut down; 0 never shuts one down")
		shareClipFlag  = flag.Bool("shared-clipboard", def.SharedClipboard, "share one clipboard across every open target and this Mac's pasteboard")
		apksimGlosFlag = flag.Bool("apksim-glos", def.APKSimGlos, "offer aglose apksim (apksim.dev) devices: one row per .apk in apksim-apps/ beside the config file")
		apksimFlag     = flag.Bool("apksim", def.APKSim, "offer apksim devices, which run one Android app natively on this Mac; needs an android CLI with the apksim command")
		emuWindowFlag  = flag.Bool("emulator-window", def.EmulatorWindow, "open the emulator's window when booting an AVD; off runs it headless with no audio")
		tracePath      = flag.String("trace", "", "write a JSON-lines trace of per-second stream metrics to this file")
		t3Projects     = flag.String("t3-projects", "", "comma-separated T3 Code project paths whose threads a flag can be sent to")
		embedAncestors = flag.String("embed-ancestors", strings.Join(def.EmbedAncestors, ","), "comma-separated schemes or origins that may show the embedded view (/?embed=1) in a frame")
		feedbackRelay  = flag.Bool("feedback-relay", false, "send agents' loupe feedback reports to loupe's maintainer (default: on, or off when LOUPE_FEEDBACK=0 or another app bundles loupe)")
		tlsCert        = flag.String("tls-cert", "", "TLS certificate; serve HTTPS directly instead of behind a proxy")
		tlsKey         = flag.String("tls-key", "", "TLS private key, required with -tls-cert")
		bonjourFlag    = flag.Bool("bonjour", def.Bonjour, "advertise _loupe._tcp on the local network when serving TLS on a non-loopback address")
		insecureHTTP   = flag.Bool("insecure-http", false, "serve plain HTTP on an address other machines can reach; without it, plain HTTP is loopback only")
		token          = flag.String("token", "", "shared token every request must present (default: read or create one in the cache dir)")
		noAuth         = flag.Bool("no-auth", false, "serve with no token at all; anyone who can reach the port can drive any device")
		avds           avdList
	)
	flag.Var(&avds, "avd", "AVD to boot at startup; repeatable. Every installed AVD is listed either way")
	flag.Parse()
	*simcapPath = resolveSimcap(*simcapPath)
	skipADB := *noADB || *noDevices // -no-devices is the older name for -no-adb

	// Settings come from three places and the API has to be able to say which.
	// A flag given explicitly outranks the file for the life of the process, so
	// a write through /api/config would otherwise report success and then do
	// nothing -- the failure mode this whole path exists to avoid.
	cfgPath, cfg, pinned, err := settle(flag.CommandLine, *configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
	// Read once: whoever started this server (Handset's loupe-agent, say)
	// set it for the life of the process.
	feedbackEnv := config.ReadFeedbackEnv(os.Getenv)
	if !pinned["addr"] {
		*addr = cfg.Addr
	}
	if !pinned["maxSize"] {
		*maxSize = cfg.MaxSize
	}
	if !pinned["maxFps"] {
		*maxFPS = cfg.MaxFPS
	}
	if !pinned["bitRate"] {
		*bitrate = cfg.BitRate
	}
	if !pinned["videoCodec"] {
		*videoCodec = cfg.VideoCodec
	}
	if !pinned["keyframeIntervalSec"] {
		*keyframeSecs = cfg.KeyframeIntervalSec
	}
	if !pinned["maxBufferMs"] {
		*maxBufferMs = cfg.MaxBufferMs
	}
	if !pinned["humanHoldMs"] {
		*humanHoldMs = cfg.HumanHoldMs
	}
	if !pinned["adaptiveBitRate"] {
		*adaptive = cfg.AdaptiveBitRate
	}
	if !pinned["emulatorWindow"] {
		*emuWindowFlag = cfg.EmulatorWindow
	}
	if !pinned["emulatorSlim"] {
		*emuSlimFlag = cfg.EmulatorSlim
	}
	if !pinned["emulatorKeepState"] {
		*emuKeepFlag = cfg.EmulatorKeepState
	}
	if !pinned["simulatorSlim"] {
		*simSlimFlag = cfg.SimulatorSlim
	}
	if !pinned["sharedClipboard"] {
		*shareClipFlag = cfg.SharedClipboard
	}
	if !pinned["apksim"] {
		*apksimFlag = cfg.APKSim
	}
	if !pinned["apksimGlos"] {
		*apksimGlosFlag = cfg.APKSimGlos
	}
	if !pinned["emulatorPauseSec"] {
		*emuPauseSec = cfg.EmulatorPauseSec
	}
	if !pinned["emulatorShutdownSec"] {
		*emuShutSec = cfg.EmulatorShutdownSec
	}
	if !pinned["simulatorPauseSec"] {
		*simPauseSec = cfg.SimulatorPauseSec
	}
	if !pinned["simulatorShutdownSec"] {
		*simShutSec = cfg.SimulatorShutdownSec
	}
	// The file passed Validate on its own; a flag pins one timer of the pair
	// and can break it, so check the pair this process will run with.
	if err := config.SimulatorIdle(*simPauseSec, *simShutSec); err != nil {
		fmt.Fprintf(os.Stderr, "loupe: -simulator-pause and -simulator-shutdown with %s: %v\n", cfgPath, err)
		os.Exit(2)
	}
	ancestors, err := embedAncestorsInForce(cfgPath, cfg, *embedAncestors, pinned["embedAncestors"])
	if err != nil {
		fmt.Fprintf(os.Stderr, "loupe: %v\n", err)
		os.Exit(2)
	}
	// Read at each boot, so a PUT reaches the next AVD this server starts.
	var emuWindow atomic.Bool
	emuWindow.Store(*emuWindowFlag)
	var emuSlim atomic.Bool
	emuSlim.Store(*emuSlimFlag)
	// Read at each shutdown, so a PUT reaches emulators already running.
	var emuKeep atomic.Bool
	emuKeep.Store(*emuKeepFlag)
	if !pinned["tlsCert"] {
		*tlsCert = cfg.TLSCert
	}
	if !pinned["tlsKey"] {
		*tlsKey = cfg.TLSKey
	}
	if !pinned["bonjour"] {
		*bonjourFlag = cfg.Bonjour
	}
	if !pinned["tracePath"] {
		*tracePath = cfg.TracePath
	}
	if !pinned["t3Projects"] {
		*t3Projects = cfg.T3Projects
	}
	// Unset until the person sets it, in the file or with the flag; the
	// environment decides in the meantime (config.ResolveFeedbackRelay).
	relaySetting := cfg.FeedbackRelay
	if pinned["feedbackRelay"] {
		relaySetting = feedbackRelay
	}

	useTLS := *tlsCert != "" && *tlsKey != ""
	if (*tlsCert == "") != (*tlsKey == "") {
		fmt.Fprintln(os.Stderr, "error: -tls-cert and -tls-key must be given together")
		os.Exit(2)
	}
	if err := checkPlainHTTP(*addr, useTLS, *insecureHTTP); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	if !useTLS && !loopbackOnly(*addr) {
		fmt.Fprintln(os.Stderr, "WARNING: -insecure-http: serving plain HTTP beyond loopback; "+
			"the token and the stream cross the network in the clear")
	}

	// Tracing is opt-in: it joins the server's counters with the metrics only
	// the client can measure, one record per second, so a session can be
	// diagnosed from the file rather than from a screenshot.
	var tracer *trace.Writer
	if *tracePath != "" {
		t, err := trace.Open(*tracePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: tracing disabled: %v\n", err)
		} else {
			tracer = t
			defer tracer.Close()
			fmt.Printf("trace: %s\n", *tracePath)
		}
	}

	opts := target.Options{
		MaxSize:             *maxSize,
		MaxFPS:              *maxFPS,
		BitRate:             *bitrate,
		VideoCodec:          *videoCodec,
		KeyframeIntervalSec: *keyframeSecs,
	}
	mgr := httpapi.NewManager(opts)
	mgr.SetClientBuffer(*maxBufferMs)
	mgr.SetHumanHold(time.Duration(*humanHoldMs) * time.Millisecond)
	mgr.SetEmulatorPause(time.Duration(*emuPauseSec) * time.Second)
	mgr.SetEmulatorShutdown(time.Duration(*emuShutSec) * time.Second)
	mgr.SetAdaptiveBitRate(*adaptive)
	mgr.SetSimulatorSlim(*simSlimFlag)
	mgr.SetSimulatorPause(time.Duration(*simPauseSec) * time.Second)
	mgr.SetSimulatorShutdown(time.Duration(*simShutSec) * time.Second)
	// Off until sharedClipboard is: the Mac's pasteboard can hold passwords.
	share := clipshare.New()
	share.SetEnabled(*shareClipFlag)
	mgr.SetClipShare(share)
	adb := android.ADB{Path: *adbPath}

	needScrcpy := !skipADB
	jar, scrcpyVersion := *serverJar, *serverVersion
	if needScrcpy {
		var err error
		jar, scrcpyVersion, err = resolveScrcpy(jar, scrcpyVersion)
		if err != nil {
			// Not fatal: the synthetic target still works, and that is enough to
			// validate the client half. Say so plainly rather than exiting.
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
			fmt.Fprintf(os.Stderr, "         device and emulator targets are disabled; run with -synthetic to test the client\n")
			needScrcpy = false
		} else {
			fmt.Printf("scrcpy-server %s at %s\n", scrcpyVersion, jar)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	go mgr.PauseIdleEmulators(ctx)
	defer cancel()

	registered := 0
	var registerAVDs func(time.Time, []android.AVD)
	// Closed when the device watcher has exited, so shutdown can wait for it
	// to kill its adb child rather than orphaning one per restart -- and the
	// supervisor restarts on every build.
	watcherDone := make(chan struct{})

	// The android CLI and the SDK are looked up per call, so either one
	// installed while loupe runs (POST /api/android/cli, or the CLI fetching
	// the emulator for its first AVD) needs no restart.
	findCLI := func() string { return android.FindCLI(*androidCLI) }
	sdkRoot := func() string { return android.SDKRoot(*androidSDK) }
	// adbKick cuts the device watcher's wait short once adb is installed or
	// an AVD create has brought it, so adb reads as reachable at once and not
	// up to 30s later.
	adbKick := make(chan struct{}, 1)
	kickADB := func() {
		select {
		case adbKick <- struct{}{}:
		default:
		}
	}
	emulatorBin := func() string {
		if *emulatorPath != "" {
			return *emulatorPath
		}
		return android.EmulatorBinary(sdkRoot())
	}

	if needScrcpy {
		emu := emulatorBin()
		scannedAt := time.Now()
		installed, err := android.ScanAVDs(android.AVDHome())
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: listing AVDs: %v\n", err)
		}
		byName := map[string]*android.Emulator{}
		// registerAVDs makes a target of each AVD not already one. It runs at
		// startup and again after /api/avds creates one, so a new AVD is in
		// the picker without a restart. One deleted after the scan began is
		// skipped, since the scan could still read its .ini.
		var registerMu sync.Mutex
		registerAVDs = func(scannedAt time.Time, installed []android.AVD) {
			// Serialized: the rescan runs from request handlers.
			registerMu.Lock()
			defer registerMu.Unlock()
			// Resolved per scan: on a Mac with no SDK the first AVD the CLI
			// creates brings the emulator with it.
			emu := emulatorBin()
			for _, a := range installed {
				if mgr.Registered("avd:" + a.Name) {
					continue
				}
				e := android.NewEmulator(adb, android.EmulatorConfig{
					AVD:          a.Name,
					DisplayName:  a.DisplayName,
					Desc:         a.Description(),
					EmulatorPath: emu,
					GPU:          *gpu,
					Dir:          a.Dir,
					Home:         android.AVDHome(),
					Trace:        tracer.Record,
					Window:       emuWindow.Load,
					KeepState:    emuKeep.Load,
					Slim:         emuSlim.Load,
				}, jar, scrcpyVersion)
				if !mgr.RegisterScanned(e, scannedAt) {
					continue
				}
				byName[a.Name] = e
				fmt.Printf("target: %s (AVD)\n", e.ID())
				registered++
			}
		}
		registerAVDs(scannedAt, installed)
		// An AVD made by avdmanager or Android Studio after startup shows up
		// on the next listing, or the first boot that names it.
		mgr.SetAVDRescan(func() {
			at := time.Now()
			if found, err := android.ScanAVDs(android.AVDHome()); err == nil {
				registerAVDs(at, found)
			}
		})
		// -avd boots at startup, so the first viewer does not wait out a boot.
		// An AVD it names that the scan did not find is still tried: the
		// emulator's own lookup may know somewhere this one does not.
		for _, name := range avds {
			e, ok := byName[name]
			if !ok {
				e = android.NewEmulator(adb, android.EmulatorConfig{
					AVD: name, EmulatorPath: emu, GPU: *gpu,
					Dir:       filepath.Join(android.AVDHome(), name+".avd"),
					Home:      android.AVDHome(),
					Trace:     tracer.Record,
					Window:    emuWindow.Load,
					KeepState: emuKeep.Load,
					Slim:      emuSlim.Load,
				}, jar, scrcpyVersion)
				mgr.Register(e)
				registered++
			}
			go func() {
				if err := e.Boot(ctx); err != nil {
					fmt.Fprintf(os.Stderr, "warning: booting %s: %v\n", name, err)
				}
			}()
		}
	}

	// Devices go in after the AVDs, so the sync can see which serials those
	// already own. Every device is registered, ready or not: one that is
	// unauthorized is listed with the reason, which is how the user learns to
	// accept the prompt.
	// feed is adb's device sync, nil without adb. apksim adoption replays its
	// last listing.
	var feed *deviceSync
	if needScrcpy && !skipADB {
		build := func(d android.DeviceInfo) target.Target {
			return android.NewDevice(adb, d, jar, scrcpyVersion)
		}
		avds, models := android.NewAVDResolver(adb), android.NewModelResolver(adb)
		// names fills in what adb's listing leaves out: an emulator's AVD,
		// and the model of a device listed without one.
		names := func(ctx context.Context, ds []android.DeviceInfo) []android.DeviceInfo {
			return models.Resolve(ctx, avds.Resolve(ctx, ds))
		}
		feed = &deviceSync{names: names, forget: avds.Reset, apply: func(ds []android.DeviceInfo) int {
			return mgr.SyncDevices(ds, build)
		}}
		devices, err := adb.Devices(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: adb device discovery failed: %v\n", err)
		}
		devices = feed.listed(ctx, devices)
		for _, d := range devices {
			switch {
			case d.AVD != "":
				fmt.Printf("target: %s (running avd:%s)\n", d.Serial, d.AVD)
			case d.Emulator && d.Class == android.EmulatorDroidsim:
				fmt.Printf("target: %s (droidsim instance, not listed as a device)\n", d.Serial)
			case d.Emulator && d.Class == android.EmulatorPending:
				fmt.Printf("target: %s (emulator not yet identified, adb state is %q; held until it is)\n", d.Serial, d.State)
			case d.Emulator:
				// An emulator that is neither an AVD nor droidsim is still an adb
				// device and streams fine, so register it.
				fmt.Printf("target: %s (running emulator)\n", d.Label())
			case !d.Ready():
				fmt.Printf("target: %s (not ready, adb state is %q)\n", d.Serial, d.State)
			default:
				fmt.Printf("target: %s\n", d.Label())
			}
			if d.Ready() && (!d.Emulator || d.AVD != "" || d.Class == android.EmulatorOther) {
				registered++
			}
		}
		go feed.retryPending(ctx)
		go func() {
			defer close(watcherDone)
			watchDevices(ctx, adb, feed, mgr, tracer, adbKick)
		}()
	} else {
		close(watcherDone)
	}

	// Simulators are listed only when simcap is built. A simulator in the
	// picker that fails every open with "simcap is not built" is a target
	// the viewer can see and cannot watch, which is worse than its absence.
	// simcapBin is set once simcap runs, whether or not simctl's first
	// listing worked: the poller retries it (simstart.go).
	var simcapBin string
	if !*noSimulators && runtime.GOOS == "darwin" {
		// A server killed with a simulator frozen left it stopped; thaw it
		// before the first listing asks simctl about it.
		ios.SetFreezeHooks(*addr, tracer.Record)
		ios.SweepAtStart(ctx)
		go mgr.WatchIdleSimulators(ctx)
		var n int
		simcapBin, n = startSimulators(ctx, mgr, *simcapPath, ios.CheckSimcap, ios.ListSimulators, newSimListLog())
		registered += n
	}

	// The Mac's own pasteboard joins the shared clipboard whenever simcap is
	// built, simulators or not. It runs only while sharedClipboard is on.
	if runtime.GOOS == "darwin" {
		if bin, err := filepath.Abs(*simcapPath); err == nil {
			if _, err := os.Stat(bin); err == nil {
				go clipshare.RunHostPasteboard(ctx, share, bin, tracer.Record)
			}
		}
	}

	// Physical iPhones and iPads, over a cable or Wi-Fi. They are not
	// counted in registered: only one on a cable streams, so a server with
	// only iPhones still needs the pattern to show anything.
	if !*noIOSDevices && runtime.GOOS == "darwin" {
		if bin, err := filepath.Abs(*simcapPath); err == nil && ios.CheckSimcap(ctx, bin) == nil {
			mgr.SetIOSSimcap(bin)
		}
		// Set whether or not it is built yet: a touch looks for the
		// .xctestrun itself, so a `make xcrunner` needs no restart.
		if dir, err := filepath.Abs(*xcrunnerPath); err == nil {
			mgr.SetXCRunner(dir)
			if runs, _ := filepath.Glob(filepath.Join(dir, "*.xctestrun")); len(runs) == 1 {
				fmt.Printf("xcrunner: %s\n", runs[0])
			} else {
				fmt.Printf("xcrunner: not built in %s yet (make xcrunner TEAM=...)\n", dir)
			}
		}
		if devs, err := ios.ListDevices(ctx); err != nil {
			fmt.Printf("ios devices: not listed, %v\n", err)
		} else {
			mgr.SyncIOSDevices(devs)
			for _, d := range devs {
				fmt.Printf("target: %s (%s, iOS %s, %s)\n", ios.DeviceID(d), d.Name, d.OSVersion, cmp.Or(d.Transport, "unreachable"))
			}
			go watchIOSDevices(ctx, mgr)
		}
	}

	if *synthetic || (registered == 0 && *syntheticIdle) {
		mgr.Register(&target.Synthetic{})
		fmt.Println("target: synthetic 60fps test pattern")
		registered++
	}

	// What the process is actually running with, flags included. It is not
	// the file: a flag pins its setting for the life of the process, so the
	// two diverge the moment the API writes one that a flag already holds.
	inForce := config.Config{
		Addr:                 *addr,
		MaxSize:              *maxSize,
		MaxFPS:               *maxFPS,
		BitRate:              *bitrate,
		VideoCodec:           *videoCodec,
		KeyframeIntervalSec:  *keyframeSecs,
		MaxBufferMs:          *maxBufferMs,
		HumanHoldMs:          *humanHoldMs,
		AdaptiveBitRate:      *adaptive,
		EmulatorWindow:       *emuWindowFlag,
		EmulatorSlim:         *emuSlimFlag,
		EmulatorPauseSec:     *emuPauseSec,
		EmulatorShutdownSec:  *emuShutSec,
		EmulatorKeepState:    *emuKeepFlag,
		SimulatorSlim:        *simSlimFlag,
		SimulatorPauseSec:    *simPauseSec,
		SimulatorShutdownSec: *simShutSec,
		SharedClipboard:      *shareClipFlag,
		APKSim:               *apksimFlag,
		APKSimGlos:           *apksimGlosFlag,
		TLSCert:              *tlsCert,
		TLSKey:               *tlsKey,
		Bonjour:              *bonjourFlag,
		TracePath:            *tracePath,
		T3Projects:           *t3Projects,
		EmbedAncestors:       ancestors,
		FeedbackRelay:        relaySetting,
	}

	api := httpapi.NewServer(mgr, web.FS, tracer)
	api.SetVersion(loupeVersion())
	api.SetDistribution(httpapi.DistributionFromEnv())
	// Detected once, off the startup path; a GET /api/config that arrives
	// first waits for this one run rather than starting its own.
	hostModel := sync.OnceValue(func() string { return httpapi.DetectHostModel(context.Background()) })
	go hostModel()
	api.SetHostModel(hostModel)
	api.SetAAPT2(android.AAPT2Binary(android.SDKRoot(*androidSDK)))
	api.SetBundletool(func() ([]string, error) { return android.FindBundletool(*bundletool) })
	// Presets beside it, for the same reason.
	if err := api.SetPresetsPath(filepath.Join(filepath.Dir(cfgPath), "presets.json")); err != nil {
		fmt.Fprintf(os.Stderr, "warning: presets unreadable, starting with none: %v\n", err)
	}
	api.SetPromptPolicyPath(filepath.Join(filepath.Dir(cfgPath), "prompt-policy.json"))
	// Hands-off sits beside the config, so a spare server with its own
	// -config keeps its own set.
	if err := api.SetHandsOffPath(filepath.Join(filepath.Dir(cfgPath), "handsoff.json")); err != nil {
		fmt.Fprintf(os.Stderr, "warning: hands-off list unreadable, starting empty: %v\n", err)
	}
	// Claims in their own files, since hands-off is only what the person
	// marked, and saved so a restart does not hand an agent's device to
	// another. A device's claim goes in the cache directory beside the token,
	// which every loupe server on the machine reads whatever its -config, so
	// two servers cannot give one device to two agents. The file beside the
	// config keeps the synthetic target's, which is each server's own. The
	// listen address names this server in the file: no two running at once
	// share one, and a restart keeps it.
	if err := api.SetClaimsPaths(filepath.Join(filepath.Dir(cfgPath), "claims.json"), filepath.Join(scrcpyserver.DefaultDir(), "claims.json"), *addr); err != nil {
		fmt.Fprintf(os.Stderr, "warning: claims unreadable, starting with none: %v\n", err)
	}
	// Paired devices' sessions and pending codes, hashed. Beside hands-off
	// for the same reason: a spare server keeps its own.
	if err := api.SetSessionsPath(filepath.Join(filepath.Dir(cfgPath), "sessions.json")); err != nil {
		fmt.Fprintf(os.Stderr, "warning: sessions unreadable, pairing off and only the master token works: %v\n", err)
	}
	// Programs and webhooks a flag can go to. A file beside the config, not a
	// field in it: PUT /api/config would let any token holder name a program.
	api.SetDestinationsPath(filepath.Join(filepath.Dir(cfgPath), "destinations.json"))
	// The peers' tokens live here, so it is a file beside hands-off and not a
	// config field. The trace gets a peer's name and URL, never its token.
	peers, err := peer.NewRegistry(peer.NewStore(filepath.Join(filepath.Dir(cfgPath), "servers.json")), tracer.Record)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: servers list unreadable, starting empty: %v\n", err)
	}
	// Before SetPeers, whose first sync starts a bridge per peer.
	api.SetClipShare(share)
	api.SetPeers(peers)
	peers.Start(ctx)
	recDir := filepath.Join(scrcpyserver.DefaultDir(), "recordings")
	recStore, err := record.NewStore(recDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: recordings disabled: %v\n", err)
		recStore = nil
	} else {
		api.SetRecordings(recStore)
	}
	if registerAVDs != nil {
		// The CLI ignores ANDROID_AVD_HOME, so with it pointing elsewhere an
		// AVD would land where loupe never looks. The creator offers no
		// create then, checked per request like the CLI itself.
		if findCLI() != "" && filepath.Clean(android.AVDHome()) != filepath.Clean(android.CLIAVDHome()) {
			fmt.Fprintf(os.Stderr, "warning: %s\n", httpapi.AVDHomeMismatch(android.AVDHome(), android.CLIAVDHome()))
		}
		api.SetAVDCreator(httpapi.NewAVDCreator(httpapi.AVDCreatorConfig{
			FindCLI: findCLI, SDK: sdkRoot,
			AVDHome: android.AVDHome(), CLIAVDHome: android.CLIAVDHome,
			Registered: func(at time.Time, avds []android.AVD) {
				registerAVDs(at, avds)
				// A first create on a Mac with no SDK brings adb too.
				kickADB()
			},
			Trace: tracer.Record,
		}))
	}
	// The android CLI and adb, for a Mac with neither Android Studio nor an
	// SDK. One install at a time, shared by /api/android/cli and
	// /api/remote/cli.
	androidTools := httpapi.NewAndroidTools(httpapi.AndroidToolsConfig{
		Installer: httpapi.NewCLIInstaller(android.PrivateCLI()),
		FindCLI:   findCLI, SDK: sdkRoot,
		FindADB:      func() string { return android.FindADB(*adbPath) },
		ADBInstalled: kickADB,
		// An install or upgrade can bring the apksim command: list the rows.
		Changed: func() { go api.SyncAPKSim() },
		Trace:   tracer.Record,
	})
	api.SetAndroidTools(androidTools)
	// apksim simulators: rows while the setting is on and the CLI has the
	// command. Turning the setting on lists them and adopts engines a
	// previous loupe left running; the config apply func below passes every
	// change on.
	if apksimStore, err := apksim.DefaultStore(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: apksim off, no place for its files: %v\n", err)
		androidTools.SetAPKSim(*apksimFlag)
	} else {
		apksimRT := apksim.NewRuntime(apksim.RuntimeConfig{
			Store:   apksimStore,
			Video:   apksim.NewVideo(),
			CLI:     findCLI,
			PackDir: androidTools.APKSimPackDir,
			ADB:     adb,
		})
		apksimHost := httpapi.NewAPKSimHost(ctx, apksimRT, androidTools.APKSimOffered, androidTools.APKSimPackDir)
		if feed != nil {
			// An adopted engine's serial was dropped from adb's listings as a
			// droidsim instance nothing owned; offer it to its row now.
			apksimHost.OnAdopt(func() { feed.replay(ctx) })
		}
		api.SetAPKSimHost(apksimHost)
		api.SetAPKSim(*apksimFlag)
	}

	api.SetGlosHost(httpapi.NewGlosHost(filepath.Join(filepath.Dir(cfgPath), "apksim-apps")))
	api.SetGlos(*apksimGlosFlag)
	go func() {
		<-ctx.Done()
		api.StopGlos()
	}()

	cloudDir := filepath.Dir(cfgPath)
	cloudReg := cloud.NewRegistry()
	credStore, err := cloud.NewCredStore(filepath.Join(cloudDir, "cloud-credentials.json"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: cloud credentials unreadable, starting with none: %v\n", err)
		credStore, _ = cloud.NewCredStore("")
	}
	api.SetCloudRegistry(cloudReg)
	// Providers that self-register from cmd/loupe/cloud_*.go (addCloudProvider).
	// Firebase and Revyl are wired below and run their own Watch loops.
	registerCloudProviders(ctx, cloudReg, newCloudDeps(cloudDir, credStore, mgr, tracer.Record, *adbPath), *cloudOptIn)
	// Firebase remote devices, reserved through the same CLI. Independent of
	// where AVDs live. Whatever a previous run left reserved is released now.
	// The CLI is looked up per call: one installed later needs no restart.
	remoteDevs := httpapi.NewRemoteDevices(findCLI, func(id, reason string) {
		mgr.UnregisterAs(id, reason)
	}, tracer.Record)
	if err := remoteDevs.Load(filepath.Join(cloudDir, "remote-devices.json")); err != nil {
		fmt.Fprintf(os.Stderr, "warning: remote device reservations unreadable, starting with none: %v\n", err)
	}
	remoteDevs.SetAndroidTools(androidTools)
	remoteDevs.SetPresence(mgr.Presence)
	api.SetRemoteDevices(remoteDevs)
	go remoteDevs.Watch(ctx)
	// Revyl cloud devices, through the user's own revyl CLI and account. The
	// CLI is looked up per call too. Sessions on the account are listed as
	// targets; the ones loupe starts are stopped at exit.
	revylDevs := httpapi.NewRevylDevices(func() string { return revyl.FindCLI(*revylCLI) }, revyl.WorkDir(),
		mgr.Register, mgr.UnregisterAs, tracer.Record)
	revylDevs.SetInstaller(httpapi.NewRevylInstaller())
	revylDevs.SetREST(revyl.NewREST(loupeVersion()))
	api.SetRevylDevices(revylDevs)
	go revylDevs.Watch(ctx)
	// New device… from installed images. It does not depend on device
	// discovery for iOS (simcapBin), and avdmanager follows ANDROID_AVD_HOME,
	// so unlike the android CLI it needs no AVD-home check.
	// Unlike the CLI, avdmanager and the SDK it lists images from are found
	// once. avdmanager ships in cmdline-tools, which neither the CLI's create
	// nor /api/android/cli installs, so a Mac set up by the CLI alone gets
	// New device from the CLI's profiles (profilesFallback) instead. So does
	// one whose avdmanager is found and does not run, such as cmdline-tools
	// left with no Java runtime: NewDeviceCreator runs it once to check.
	sdkAtStart := sdkRoot()
	avdMgr := ""
	if registerAVDs != nil {
		avdMgr = android.AVDManagerBinary(sdkAtStart, *avdManager)
	}
	if dc := httpapi.NewDeviceCreator(httpapi.DeviceCreatorConfig{
		Manager: mgr, SDK: sdkAtStart, AVDManager: avdMgr, AVDHome: android.AVDHome(),
		RegisterAVDs: registerAVDs, Simcap: simcapBin, Trace: tracer.Record,
	}); dc != nil {
		api.SetDeviceCreator(dc)
	}
	api.KeepAwake(awake.New(awake.System, func(on bool, err error) {
		rec := map[string]any{"kind": "awake", "on": on}
		switch {
		case err != nil:
			rec["error"] = err.Error()
			fmt.Fprintf(os.Stderr, "warning: keep awake: %v\n", err)
		case on:
			fmt.Println("keep awake: holding off idle sleep")
		default:
			fmt.Println("keep awake: released")
		}
		tracer.Record(rec)
	}))
	// Live settings reach running code through the manager, which hands a
	// snapshot to each new session. An open session keeps what it started with.
	api.SetConfig(httpapi.NewConfigStore(cfgPath, cfg, pinned, inForce, func(c config.Config) {
		mgr.SetOptions(target.Options{
			MaxSize:             c.MaxSize,
			MaxFPS:              c.MaxFPS,
			BitRate:             c.BitRate,
			VideoCodec:          c.VideoCodec,
			KeyframeIntervalSec: c.KeyframeIntervalSec,
		})
		mgr.SetClientBuffer(c.MaxBufferMs)
		mgr.SetHumanHold(time.Duration(c.HumanHoldMs) * time.Millisecond)
		mgr.SetAdaptiveBitRate(c.AdaptiveBitRate)
		emuWindow.Store(c.EmulatorWindow)
		emuSlim.Store(c.EmulatorSlim)
		emuKeep.Store(c.EmulatorKeepState)
		mgr.SetSimulatorSlim(c.SimulatorSlim)
		api.SetAPKSim(c.APKSim)
		api.SetGlos(c.APKSimGlos)
		share.SetEnabled(c.SharedClipboard)
		mgr.SetEmulatorPause(time.Duration(c.EmulatorPauseSec) * time.Second)
		mgr.SetEmulatorShutdown(time.Duration(c.EmulatorShutdownSec) * time.Second)
		mgr.SetSimulatorPause(time.Duration(c.SimulatorPauseSec) * time.Second)
		mgr.SetSimulatorShutdown(time.Duration(c.SimulatorShutdownSec) * time.Second)
	}).WithFeedbackEnv(feedbackEnv))
	fmt.Printf("config: %s\n", cfgPath)
	fmt.Printf("feedback relay: %s\n", config.ResolveFeedbackRelay(relaySetting, feedbackEnv).Reason)
	fmt.Printf("client build: %s\n", api.Build())

	// Auth is on by default now that /api/input exists. Reaching the port used
	// to mean you could watch a device; it now means you can drive one, and
	// the tailnet is not a small enough audience for that.
	authToken := ""
	if !*noAuth {
		var tokErr error
		if authToken, tokErr = resolveToken(*token); tokErr != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", tokErr)
			os.Exit(1)
		}
		api.SetToken(authToken)
	} else {
		fmt.Println("WARNING: -no-auth: anyone who can reach this port can drive any target")
	}

	// Extensions loupe fetches, builds and runs itself. They start once the
	// listener is up, so their registration reaches it.
	extMgr := newExtensionManager(*addr, cfgPath, useTLS, authToken, api)

	handler := api.Handler()

	srv := &http.Server{
		Addr:    *addr,
		Handler: handler,
		// Long-lived WebSockets must not be cut off by a write timeout, so only
		// the header read is bounded.
		ReadHeaderTimeout: 10 * time.Second,
	}
	// A claim wait can run for an hour, and Shutdown waits for running
	// requests, so they end first, with a 503 that says to wait again.
	srv.RegisterOnShutdown(api.EndClaimWaits)
	// A held share's owner connection runs as long as the share does; ending
	// it revokes the share, which a restart would do anyway.
	srv.RegisterOnShutdown(api.EndShareHolds)

	// WebTransport runs over HTTP/3, which is QUIC over UDP, so it needs its
	// own listener on the same port number and a real certificate. It cannot
	// be proxied by anything that speaks only TCP, which is the tradeoff for
	// getting a transport that can cancel a frame already in flight.
	var wtSrv *webtransport.Server
	var quicLn *quicListener
	var bannerCert *tls.Certificate
	if useTLS {
		cert, certErr := tls.LoadX509KeyPair(*tlsCert, *tlsKey)
		if certErr == nil {
			bannerCert = &cert
		}
		if certErr != nil {
			fmt.Fprintf(os.Stderr, "warning: webtransport disabled: %v\n", certErr)
		} else {
			wtSrv = newWebTransportServer(*addr, cert, tracer)

			// The HTTP/3 handler needs the Server's own upgrade path, so wire
			// it after construction.
			wtSrv.H3.Handler = handler
			api.EnableWebTransport(wtSrv)

			// One UDP listener for /wt and the native client's QUIC, told
			// apart by ALPN (quiclisten.go).
			ln, err := listenQUIC(*addr, wtSrv)
			if err != nil {
				fmt.Fprintf(os.Stderr, "webtransport: %v\n", err)
			} else {
				quicLn = ln
				go quicLn.serve(wtSrv, api)
			}
		}
	}

	scheme := "http"
	if useTLS {
		scheme = "https"
	}
	advertised := advertiseURLs(*addr, scheme)
	// The banner's phone link is also what a native viewer hands to a
	// browser on another device (/api/handoff).
	handoff := phoneURL(bannerCert, useTLS, *addr, authToken, advertised)
	api.SetHandoffURL(handoff)
	api.SetLAN(*addr, bannerCert)

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "server: %v\n", err)
		os.Exit(1)
	}
	var bonjourReg *bonjour.Registration
	if bonjour.ShouldAdvertise(*bonjourFlag, useTLS, *addr) {
		if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
			reg, bErr := bonjour.Start(ctx, bonjour.Options{
				Port:   tcpAddr.Port,
				HostID: clipshare.HostID(ctx),
				Trace:  tracer.Record,
			})
			if bErr != nil {
				fmt.Fprintf(os.Stderr, "warning: bonjour disabled: %v\n", bErr)
			} else {
				bonjourReg = reg
			}
		}
	}
	if extMgr != nil {
		extMgr.Start(ctx)
	}

	go func() {
		banner{
			addr:         *addr,
			scheme:       scheme,
			handoff:      handoff,
			advertised:   advertised,
			token:        authToken,
			tokenWhere:   tokenWhere(*token),
			webTransport: wtSrv != nil,
			tls:          useTLS,
		}.write(os.Stdout, isTerminal(os.Stdout))

		var err error
		if useTLS {
			err = srv.ServeTLS(ln, *tlsCert, *tlsKey)
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "server: %v\n", err)
			os.Exit(1)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig

	fmt.Println("\nshutting down")
	// A simulator this server froze would stay stopped once it exits, so
	// thaw them before anything else on the way out.
	if !*noSimulators && runtime.GOOS == "darwin" {
		thawCtx, thawCancel := context.WithTimeout(context.Background(), 2*time.Second)
		ios.ThawMine(thawCtx)
		thawCancel()
	}
	// Cloud devices bill until they stop, and launchd SIGKILLs loupe a few
	// seconds after its SIGTERM, so their stops start first, alongside the
	// HTTP shutdown, and finish before sessions close.
	billCtx, billCancel := context.WithTimeout(context.Background(), httpapi.ExitStopBudget)
	defer billCancel()
	billed := make(chan struct{})
	go func() {
		httpapi.StopBilledCloud(billCtx, cloudReg)
		close(billed)
	}()
	// Managed extensions stop before the HTTP server, so their removal on
	// the way out still reaches it. Each gets SIGTERM, then SIGKILL after 10s.
	if extMgr != nil {
		extMgr.Shutdown()
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)
	if quicLn != nil {
		_ = quicLn.Close()
	}
	if wtSrv != nil {
		_ = wtSrv.Close()
	}
	<-billed
	cancel()
	if bonjourReg != nil {
		bonjourReg.Stop()
	}
	mgr.Shutdown()
	// Sessions closing end every recording as sessionEnded; this waits for
	// each to finish its file and metadata.
	if recStore != nil && !recStore.Wait(5*time.Second) {
		fmt.Fprintf(os.Stderr, "warning: recordings: timed out closing\n")
	}
	select {
	case <-watcherDone:
	case <-time.After(time.Second):
	}
}

var versionRe = lazyregexp.New(`(\d+\.\d+(?:\.\d+)?)`)

// resolveScrcpy returns the server jar to push and the version string to launch
// it with.
//
// The embedded jar is the default and the only thing that is version-pinned.
// A host install is never picked up implicitly: loupe hardcodes constants read
// out of a specific dex, and scrcpy has changed them between releases without
// changing anything that fails loudly, so inheriting whatever version happens
// to be installed is a silent misparse waiting to happen.
//
// An explicit -scrcpy-server or LOUPE_SCRCPY_SERVER still wins, because
// pointing loupe at a locally built jar is how the next version gets tested.
// That path has to determine a version, and the version is not cosmetic:
// scrcpy-server exits on a mismatch before opening its socket, so getting it
// wrong surfaces as a connect timeout with nothing explaining it.
func resolveScrcpy(jar, version string) (string, string, error) {
	if jar == "" {
		jar = os.Getenv("LOUPE_SCRCPY_SERVER")
	}
	if version == "" {
		version = os.Getenv("LOUPE_SCRCPY_VERSION")
	}

	if jar == "" {
		path, err := scrcpyserver.Materialize("")
		if err != nil {
			return "", "", err
		}
		if version == "" {
			version = scrcpyserver.Version
		}
		return path, version, nil
	}

	if _, err := os.Stat(jar); err != nil {
		return "", "", fmt.Errorf("scrcpy-server jar %s: %w", jar, err)
	}
	if version == "" {
		out, err := exec.Command("scrcpy", "--version").Output()
		if err != nil {
			return "", "", fmt.Errorf("-scrcpy-server %s was given without -scrcpy-version, and `scrcpy --version` is not available to detect it", jar)
		}
		m := versionRe.FindStringSubmatch(string(out))
		if m == nil {
			return "", "", fmt.Errorf("could not parse a version from `scrcpy --version`; pass -scrcpy-version")
		}
		version = m[1]
	}
	return jar, version, nil
}

// advertiseURLs lists the URLs worth printing at startup, including the LAN
// address, because the entire point is opening this on a phone.
func advertiseURLs(addr, scheme string) []string {
	port := addr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		port = addr[i+1:]
	}
	urls := []string{scheme + "://localhost:" + port}

	ifaces, err := netInterfaceIPs()
	if err != nil {
		return urls
	}
	for _, ip := range ifaces {
		urls = append(urls, scheme+"://"+ip+":"+port)
	}
	return urls
}

// tokenFileName is where a generated token is kept between runs.
const tokenFileName = "token"

// resolveToken settles on the shared secret, in the order: the -token flag,
// LOUPE_TOKEN, a token saved from a previous run, then a fresh one.
//
// Persisting it is what makes this usable rather than merely secure. The
// supervisor restarts the server on every build, and a token generated per
// start would invalidate the bookmarked link on the phone each time, which
// ends with the token being turned off.
func resolveToken(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if env := os.Getenv("LOUPE_TOKEN"); env != "" {
		return env, nil
	}

	dir := scrcpyserver.DefaultDir()
	path := filepath.Join(dir, tokenFileName)

	if b, readErr := os.ReadFile(path); readErr == nil {
		if tok := strings.TrimSpace(string(b)); tok != "" {
			return tok, nil
		}
	}

	tok := httpapi.NewToken()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	// 0600: this is the only credential loupe has.
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	fmt.Printf("token: new one written to %s\n", path)
	return tok, nil
}

// settle reads the settings file and works out which fields the command line
// has pinned. A missing file is not an error: it is a first run, and the
// defaults are written out so there is something for a settings UI to edit.
//
// A file that cannot be read gives defaults too, except for embedAncestors:
// the file may have narrowed that list, so only loupe's own pages may frame
// the embedded view until it is set again.
func settle(fs *flag.FlagSet, path string) (string, config.Config, map[string]bool, error) {
	pinned := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		if name, ok := config.FieldForFlag(f.Name); ok {
			pinned[name] = true
		}
	})

	if path == "" {
		p, err := config.DefaultPath()
		if err != nil {
			return "", config.Default(), pinned, fmt.Errorf("settings: %w", err)
		}
		path = p
	}

	cfg, existed, err := config.Load(path)
	if err != nil {
		cfg = config.Default()
		cfg.EmbedAncestors = config.Ancestors{}
		return path, cfg, pinned, fmt.Errorf("settings: %v; using defaults, and no embedAncestors", err)
	}
	if !existed {
		if err := config.Save(path, cfg); err != nil {
			return path, cfg, pinned, fmt.Errorf("settings: %v", err)
		}
	}
	return path, cfg, pinned, nil
}

// embedAncestorsInForce is who may frame the embedded view: the flag's list
// when it was given, else the file's. Neither has been checked by now, since
// config.Load takes a hand-edited file as it is, so the list gets the check a
// settings update does.
func embedAncestorsInForce(path string, cfg config.Config, flagList string, pinned bool) (config.Ancestors, error) {
	list, from := cfg.EmbedAncestors, path
	if pinned {
		list, from = config.ParseAncestors(flagList), "-embed-ancestors"
	}
	if err := list.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", from, err)
	}
	return list, nil
}

// simulatorPoll is how often simctl is listed, and how long one listing may
// take. There is no track-devices for simctl; a listing costs about 0.24s
// with 19 simulators installed. A variable so tests shorten it.
var simulatorPoll = 5 * time.Second

// watchSimulators keeps the simulators in the target list in step with
// simctl, so one created, deleted, booted or shut down in Xcode shows up
// without a restart.
func watchSimulators(ctx context.Context, mgr *httpapi.Manager, simcap string, list simLister, log *simListLog) {
	tick := time.NewTicker(simulatorPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		_, _ = syncSimulators(ctx, mgr, simcap, list, log)
	}
}

// syncSimulators lists simctl once and applies the listing, for the poll and
// for a lookup's rescan alike. listedAt is taken before simctl runs, so
// SyncSimulatorsAt drops a listing older than one already applied and skips a
// simulator unregistered while it ran.
//
// A failed listing goes to log, unless ctx itself ended (the server is
// stopping), and returns its error.
func syncSimulators(ctx context.Context, mgr *httpapi.Manager, simcap string, list simLister, log *simListLog) ([]ios.SimInfo, error) {
	lctx, cancel := context.WithTimeout(ctx, simulatorPoll)
	defer cancel()
	listedAt := time.Now()
	sims, err := list(lctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		if errors.Is(lctx.Err(), context.DeadlineExceeded) {
			// simctl killed at the bound reads "signal: killed".
			err = fmt.Errorf("timed out after %s", simulatorPoll)
		}
		log.failed(err)
		// A failed listing is not every simulator deleted. Keep the last
		// one rather than marking them all missing.
		return nil, err
	}
	log.listed(len(sims))
	mgr.SyncSimulatorsAt(listedAt, sims, simcap)
	return sims, nil
}

// iosDevicePoll is how often devicectl is listed. Like simctl it has no
// stream of changes to follow, and a listing is slower than simctl's, so it
// is read half as often.
const iosDevicePoll = 10 * time.Second

// watchIOSDevices keeps the physical iOS devices in the target list in step
// with devicectl, so a phone paired, plugged in or walked onto the network
// shows up without a restart.
func watchIOSDevices(ctx context.Context, mgr *httpapi.Manager) {
	tick := time.NewTicker(iosDevicePoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		lctx, cancel := context.WithTimeout(ctx, iosDevicePoll)
		devs, err := ios.ListDevices(lctx)
		cancel()
		if err != nil {
			// As with simctl, a failed listing is not every device gone.
			continue
		}
		mgr.SyncIOSDevices(devs)
	}
}

// watchDevices keeps the target list in step with adb for the life of the
// process. The list used to be read once at startup, so a phone plugged in
// afterwards never appeared and one unplugged stayed selectable, failing every
// connect with an adb error about a feature set.
//
// track-devices ends when the adb server does, and running it again starts a
// new server, so the loop is also what recovers from `adb kill-server`. It
// does not recover from a server that is running and resets every
// connection, which is what target.ADBHealth is for: after a few failures in
// a row adb targets are reported unavailable with the reason, and after a
// few more the server is restarted. A receive on kick ends the wait between
// tries early, for adb that has just been installed. Each listing goes
// through feed, which also tries emulator serials still pending again
// between listings.
func watchDevices(ctx context.Context, adb android.ADB, feed *deviceSync, mgr *httpapi.Manager, tr *trace.Writer, kick <-chan struct{}) {
	health := android.NewADBHealth()
	backoff := time.Second
	for {
		heard := false
		err := adb.TrackDevices(ctx, func(ds []android.DeviceInfo) {
			if !heard {
				heard = true
				if health.Heard() {
					mgr.SetADBDown("")
					fmt.Println("adb: reachable again")
					tr.Record(map[string]any{"kind": "adb", "state": "reachable"})
				}
			}
			feed.listed(ctx, ds)
		})
		feed.reset()
		if ctx.Err() != nil {
			return
		}
		if heard {
			backoff = time.Second
		} else {
			backoff = min(backoff*2, 30*time.Second)
			v := health.Failed(time.Now(), err)
			if v.BecameDown {
				mgr.SetADBDown(err.Error())
				fmt.Fprintf(os.Stderr, "adb: unreachable after %d failures in a row: %v\n", v.Failures, err)
				tr.Record(map[string]any{"kind": "adb", "state": "unreachable", "failures": v.Failures, "error": err.Error()})
			}
			if v.Restart {
				start := time.Now()
				pid, rerr := adb.RestartServer(ctx)
				rec := map[string]any{"kind": "adb", "action": "restart", "failures": v.Failures, "tookMs": time.Since(start).Milliseconds()}
				if pid != 0 {
					rec["killedPid"] = pid
				}
				if rerr != nil {
					rec["error"] = rerr.Error()
				}
				if errors.Is(rerr, android.ErrExternalADBBridge) {
					// A provider's bridge owns the port. ADBHealth allows
					// one restart per interval, so this prints at that rate.
					rec["action"] = "restart-skipped"
					fmt.Printf("adb: left the server alone after %d failures: %v\n", v.Failures, rerr)
				} else if rerr != nil && pid == 0 {
					fmt.Printf("adb: could not restart the server after %d failures: %v\n", v.Failures, rerr)
				} else {
					fmt.Printf("adb: restarted the server after %d failures (killed pid %d, err %v)\n", v.Failures, pid, rerr)
				}
				tr.Record(rec)
				// Try the new server straight away rather than after 30s.
				backoff = time.Second
			}
		}
		fmt.Fprintf(os.Stderr, "adb track-devices ended: %v; retrying in %s\n", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		case <-kick:
			backoff = time.Second
		}
	}
}

// resolveSimcap picks the simcap helper when -simcap is not given: a
// checkout's own build first, so `make simcap` keeps working, then one on
// PATH, which is where Homebrew puts it. With neither, the checkout path
// stands, and the startup line says it is not built.
func resolveSimcap(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	const local = ".build/simcap"
	if _, err := os.Stat(local); err == nil {
		return local
	}
	if p, err := exec.LookPath("simcap"); err == nil {
		return p
	}
	return local
}

// newExtensionManager sets up the extensions loupe fetches, builds and runs
// itself, with their files under the cache dir by port, so two loupes on one
// Mac keep theirs apart, and their record beside the config. It answers nil,
// and loupe runs none, when it can't find the port or the cache dir.
func newExtensionManager(addr, cfgPath string, useTLS bool, token string, api *httpapi.Server) *extmgr.Manager {
	_, p, err := net.SplitHostPort(addr)
	port, perr := strconv.Atoi(p)
	if err != nil || perr != nil || port < 1 {
		fmt.Fprintf(os.Stderr, "warning: managed extensions off: no port in -addr %q\n", addr)
		return nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: managed extensions off: %v\n", err)
		return nil
	}
	logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }
	loupeURL := selfURL(addr, useTLS)
	m := extmgr.New(extmgr.Config{
		Paths:      extmgr.NewPaths(cache, port),
		Store:      extmgr.Store{Path: filepath.Join(filepath.Dir(cfgPath), "managed-extensions.json")},
		Fetcher:    &extmgr.Fetcher{Logf: logf},
		LoupeURL:   loupeURL,
		Token:      token,
		Registered: api.RegisteredExtensions,
		Deregister: api.DropExtension,
		Logf:       logf,
	})
	api.SetManagedExtensions(m)
	return m
}
