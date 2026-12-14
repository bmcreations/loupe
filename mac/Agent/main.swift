// loupe-agent: what launchd runs for Loupe.app's login item
// (dev.bmcreations.loupe). It sets up what a plist can't express (paths under
// the person's home, a PATH that finds adb), moves Handset's old agent state
// over once, points ~/Library/Application Support/loupe/bin at this bundle,
// and execs the loupe binary beside it in Contents/Helpers.
//
// A launchd plist registered through SMAppService can name a program inside
// the bundle but can't expand ~ or read the environment, and loupe run bare
// under launchd would listen on :8080, miss adb, and look for simcap relative
// to a working directory of /.
import Foundation

let fm = FileManager.default
let environment = ProcessInfo.processInfo.environment
let paths = LoupePaths(home: LoupePaths.resolveHome(environment: environment))

func fail(_ message: String) -> Never {
    FileHandle.standardError.write(Data("loupe-agent: \(message)\n".utf8))
    exit(1)
}

// The loupe binary sits beside this one. launchd runs a BundleProgram with
// argv[0] relative to the bundle ("Contents/Helpers/loupe-agent") and a
// working directory of /, so argv[0] can't locate it; the executable path
// from dyld can. Resolve symlinks so an aliased bundle still finds it.
guard let exe = Bundle.main.executableURL else { fail("can't find my own executable") }
let helpers = exe.resolvingSymlinksInPath().deletingLastPathComponent()
let loupe = helpers.appendingPathComponent("loupe")
guard fm.isExecutableFile(atPath: loupe.path) else { print(AgentLog.noBundledLoupe); exit(1) }

// LOUPE_AGENT_DRY_RUN prints what the agent would do and the command it would
// run, and writes nothing: no directories, log, migration, links or
// reach-status.json. `make mac-agent-check` runs it the way launchd starts it.
let dryRun = environment["LOUPE_AGENT_DRY_RUN"] != nil

if dryRun {
    print("loupe-agent: support \(paths.support.path)")
    print("loupe-agent: log \(paths.log.path)")
} else {
    try? fm.createDirectory(at: paths.support, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
    try? fm.createDirectory(at: paths.logs, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
    // stdout and stderr go to a log the person can find from Loupe's menu.
    // launchd's own StandardOutPath can't be under ~ in a bundled plist.
    let fd = open(paths.log.path, O_WRONLY | O_CREAT | O_APPEND, 0o600)
    if fd >= 0 {
        dup2(fd, STDOUT_FILENO)
        dup2(fd, STDERR_FILENO)
        close(fd)
    }
}

// Handset's bundled loupe kept its state in Handset's directory. Copy each of
// the four names over once, where loupe's directory lacks it; never
// overwrite, never remove the original, and never copy a name an earlier
// start settled. Loupe.app runs the same migration at launch. Runs before the
// port check, so the state is in place whichever loupe serves today. The log
// line has fixed names and codes only.
let migration = dryRun ? Migration.planOnce(paths: paths) : Migration.runOnce(paths: paths)
print("loupe-agent: \(dryRun ? "would run " : "")\(Migration.logLine(migration))")

// bin/loupe and the apksim helpers point into this bundle on every start, so
// they follow the app when it moves or updates. A brew or dev loupe finds the
// helpers there too, which is why this also runs before the port check.
let links = dryRun
    ? BinLinks.plan(bin: paths.bin, helpers: helpers)
    : BinLinks.run(bin: paths.bin, helpers: helpers)
print("loupe-agent: \(dryRun ? "would link " : "")\(BinLinks.logLine(links))")

// One loupe per Mac. A brew loupe or a checkout's (dev.bmcreations.loupe.dev)
// may already hold the port, and macOS lets a second listener bind beside the
// first when one is IPv6 dual-stack and the other IPv4, which would leave two
// servers with separate claim books driving the same simulators. Defer to it
// and exit 0; the plist's KeepAlive only restarts a failed exit, so this stays
// down until Loupe.app kickstarts it. There is no launchd label check: this
// agent runs under dev.bmcreations.loupe itself.
//
// A dry run skips the real port: a Mac building Loupe.app usually runs its own
// loupe on 18456. LOUPE_AGENT_PROBE_PORT, in a dry run only, asks whether that
// port on loopback is taken instead, so `make mac-agent-check` can stand in
// another loupe on a free port and see the agent defer to it.
if dryRun, let port = environment["LOUPE_AGENT_PROBE_PORT"].flatMap(UInt16.init),
   let reason = portTaken(port) {
    print("loupe-agent: not starting the bundled loupe: \(reason)")
    exit(0)
}
if !dryRun, let reason = portTaken(LoupePaths.port) {
    print("loupe-agent: not starting the bundled loupe: \(reason)")
    // The live status, never reach.json, which keeps what was migrated.
    if ReachStatus.write(ReachStatus.deferred, paths: paths) { print(AgentLog.deferred) }
    exit(0)
}

// MARK: Tailnet certificate

/// Let's Encrypt certificates last 90 days; ask Tailscale for a new one
/// a month before that.
let certMaxAge: TimeInterval = 60 * 24 * 3600

/// The Tailscale CLI: Homebrew's, or the one inside the Mac app.
func tailscaleCLI() -> String? {
    ["/opt/homebrew/bin/tailscale", "/usr/local/bin/tailscale",
     "/Applications/Tailscale.app/Contents/MacOS/Tailscale"].first { fm.isExecutableFile(atPath: $0) }
}

/// Runs a command and returns its stdout when it exits 0 within `timeout`
/// seconds. Tailscale's CLI can wait a long time on a daemon that isn't up.
func run(_ path: String, _ arguments: [String], timeout: TimeInterval) -> Data? {
    let p = Process()
    p.executableURL = URL(fileURLWithPath: path)
    p.arguments = arguments
    let out = Pipe()
    p.standardOutput = out
    p.standardError = FileHandle.nullDevice
    let done = DispatchSemaphore(value: 0)
    p.terminationHandler = { _ in done.signal() }
    guard (try? p.run()) != nil else { return nil }
    // Read while it runs, so a full pipe can't stall it.
    var data = Data()
    let reader = Thread { data = out.fileHandleForReading.readDataToEndOfFile() }
    reader.start()
    if done.wait(timeout: .now() + timeout) == .timedOut {
        p.terminate()
        return nil
    }
    while reader.isExecuting { usleep(10_000) }
    return p.terminationStatus == 0 ? data : nil
}

/// Why loupe stays on loopback, in words Handset's Settings shows under its
/// reach switch.
enum LoopbackReason: String, Error {
    case turnedOff = "Turned off."
    case noTailscale = "Install Tailscale to reach this Mac from your other devices."
    case notConnected = "Tailscale isn't connected on this Mac."
    case noHTTPS = "Turn on HTTPS certificates for your tailnet in Tailscale's admin console."
    case certFailed = "Tailscale couldn't issue a certificate for this Mac."
    case migrationPending = "Couldn't copy Handset's certificate yet. Loupe tries again when it next starts."
}

/// This Mac's tailnet name, e.g. "mac.tailnet.ts.net", when Tailscale is
/// running and the tailnet has HTTPS certificates turned on.
func tailnetName(_ cli: String) -> Result<String, LoopbackReason> {
    guard let data = run(cli, ["status", "--json"], timeout: 5),
          let status = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
          status["BackendState"] as? String == "Running",
          let me = status["Self"] as? [String: Any],
          let dns = me["DNSName"] as? String else { return .failure(.notConnected) }
    let name = dns.hasSuffix(".") ? String(dns.dropLast()) : dns
    let domains = status["CertDomains"] as? [String] ?? []
    return domains.contains(name) ? .success(name) : .failure(.noHTTPS)
}

typealias TLSFiles = (host: String, cert: URL, key: URL)

/// The certificate and key loupe serves HTTPS with, issued by Tailscale for
/// this Mac's tailnet name. Reuses the one in tls/ until it is due for
/// renewal; an old one is still used when Tailscale can't renew it, say at
/// login before Tailscale has connected. Without Tailscale, or with HTTPS
/// certificates off for the tailnet, loupe stays on loopback.
func tailnetCertificate(issue: Bool) -> Result<TLSFiles, LoopbackReason> {
    let tlsDir = paths.tls
    let existing = (try? fm.contentsOfDirectory(atPath: tlsDir.path))?
        .first { $0.hasSuffix(".ts.net.crt") }
        .map { String($0.dropLast(4)) }
    func files(_ host: String) -> TLSFiles {
        (host, tlsDir.appendingPathComponent("\(host).crt"), tlsDir.appendingPathComponent("\(host).key"))
    }
    func usable(_ f: TLSFiles) -> Bool {
        fm.fileExists(atPath: f.cert.path) && fm.fileExists(atPath: f.key.path)
    }
    func fresh(_ f: TLSFiles) -> Bool {
        let made = (try? fm.attributesOfItem(atPath: f.cert.path)[.modificationDate]) as? Date
        return made.map { Date().timeIntervalSince($0) < certMaxAge } ?? false
    }
    func fallback(_ reason: LoopbackReason) -> Result<TLSFiles, LoopbackReason> {
        if let f = existing.map(files), usable(f) { return .success(f) }
        return .failure(reason)
    }
    if let f = existing.map(files), usable(f), fresh(f) { return .success(f) }
    // A dry run mustn't ask for a certificate.
    guard issue else { return fallback(.notConnected) }
    guard let cli = tailscaleCLI() else { return fallback(.noTailscale) }
    let host: String
    switch tailnetName(cli) {
    case .success(let h): host = h
    case .failure(let reason): return fallback(reason)
    }
    try? fm.createDirectory(at: tlsDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
    let f = files(host)
    if run(cli, ["cert", "--cert-file", f.cert.path, "--key-file", f.key.path, host], timeout: 60) != nil, usable(f) {
        chmod(f.key.path, 0o600)
        return .success(f)
    }
    print(AgentLog.certFailed)
    return fallback(.certFailed)
}

// MARK: Start loupe

// Relative paths loupe keeps (.build/xcrunner, its default simcap lookup)
// resolve under Application Support rather than /.
if !dryRun { fm.changeCurrentDirectoryPath(paths.support.path) }

// launchd's PATH is /usr/bin:/bin:/usr/sbin:/sbin. adb and the Android SDK
// tools are found through it, so add the places they usually live.
var env = environment
let sdk = env["ANDROID_HOME"] ?? env["ANDROID_SDK_ROOT"] ?? paths.home.appendingPathComponent("Library/Android/sdk").path
let extra = ["\(sdk)/platform-tools", "\(sdk)/emulator", "/opt/homebrew/bin", "/usr/local/bin"]
env["PATH"] = (extra + [env["PATH"] ?? "/usr/bin:/bin:/usr/sbin:/sbin"]).joined(separator: ":")

// GET /api/version reports this, so Handset can say who is serving and
// whether its reach settings apply.
env["LOUPE_DISTRIBUTION"] = "app"

// Keeps loupe's feedback relay off by default, as it was for the Handset
// users this app replaces a bundled loupe for (config.ResolveFeedbackRelay).
// The feedbackRelay setting or LOUPE_FEEDBACK still turns it on.
env["LOUPE_INSTALL_SOURCE"] = "loupe-app"

// With a tailnet certificate, loupe serves HTTPS on every address, so a
// browser or the phone can reach this Mac at https://<mac>.<tailnet>.ts.net:18456.
// Without one, loupe serves plain HTTP, which it allows on loopback only.
var args = [loupe.path]
// Loopback without looking for a certificate when: the flag is there or
// can't be looked up; Handset turned tailnet serving off and the migration
// couldn't settle whether that carried over; or the migration couldn't
// settle tls/, where issuing a certificate would create the directory and
// the next migration would keep it over Handset's. Nothing is written for
// any of these, so a later start decides again.
let reach: Result<TLSFiles, LoopbackReason>
switch AgentReach.hold(loopbackFlag: Migration.presence(paths.loopbackOnlyFlag), tls: Migration.presence(paths.tls),
                       migration: migration) {
case .turnedOff: reach = .failure(.turnedOff)
case .migrationPending: reach = .failure(.migrationPending)
case nil: reach = tailnetCertificate(issue: !dryRun)
}
let status: [String: String]
switch reach {
case .success(let tls):
    if !dryRun { print(AgentLog.servingTailnet) }
    args += ["-addr", ":\(LoupePaths.port)", "-tls-cert", tls.cert.path, "-tls-key", tls.key.path]
    status = ReachStatus.serving(host: tls.host)
case .failure(let reason):
    if !dryRun { print(AgentLog.loopback("\(reason)")) }
    args += ["-addr", "127.0.0.1:\(LoupePaths.port)"]
    status = ReachStatus.loopback(reason: reason.rawValue)
}
if !dryRun { ReachStatus.write(status, paths: paths) }

// A Mac with no device, emulator or simulator lists none, rather than
// loupe's synthetic test pattern.
args += ["-synthetic-fallback=false"]

// simcap that Loupe.app built from source with this Mac's Xcode. Without it
// loupe falls back to simcap on PATH.
if fm.isExecutableFile(atPath: paths.simcap.path) {
    args += ["-simcap", paths.simcap.path]
}

if dryRun {
    print(args.joined(separator: " "))
    exit(0)
}

// The log keeps the agent's fixed lines only. loupe's own stdout and stderr
// can name a host or a path (a certificate it can't open, say), so they go
// to /dev/null rather than into the log.
guard let logLine = ChildOutput.detach() else {
    print(AgentLog.detachFailed)
    exit(1)
}
let cArgs = args.map { strdup($0) } + [nil]
let cEnv = env.map { strdup("\($0.key)=\($0.value)") } + [nil]
execve(loupe.path, cArgs, cEnv)
ChildOutput.write(AgentLog.execFailed(errno: errno), to: logLine)
exit(1)
