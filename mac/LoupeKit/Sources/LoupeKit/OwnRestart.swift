import Foundation

/// Which copy of Loupe.app this is, from the bundle on disk rather than
/// anything loupe reports: the bundle version plus the device, inode and
/// modification time of Contents/Helpers/loupe. Sparkle replaces the whole
/// bundle, so an update changes the helper's inode even when the version
/// string doesn't.
enum InstallIdentity {
    static func of(bundleVersion: String, helper: URL) -> String? {
        var st = stat()
        guard stat(helper.path, &st) == 0 else { return nil }
        return "\(bundleVersion)|\(st.st_dev):\(st.st_ino):\(st.st_mtimespec.tv_sec)"
    }

    /// Whether loupe needs a restart to run this copy's helper. The first
    /// launch has nothing recorded: the login item it registers starts this
    /// copy's helper already, so no restart.
    static func changed(recorded: String?, current: String?) -> Bool {
        guard let recorded, let current else { return false }
        return recorded != current
    }
}

enum RestartReason: String, CaseIterable, Comparable {
    /// Loupe.app was updated in place, so its loupe still runs the old helper.
    case update
    /// simcap was rebuilt, and loupe reads -simcap only at start.
    case simcap

    static func < (a: Self, b: Self) -> Bool { a.rawValue < b.rawValue }
}

/// The restarts Loupe.app owes its own loupe, coalesced: an update and a
/// simcap build that land together cost one `kickstart -k`, taken after the
/// build finishes and once the gate says go. A reason stays owed until a
/// restart is seen to have worked (a new process of this bundle's helper,
/// started after the kickstart, serving the port), or until no process of
/// the old helper is left to restart.
struct RestartPlan: Equatable {
    private(set) var pending: Set<RestartReason> = []
    /// Kickstarted for and not yet seen to have worked.
    private(set) var inFlight: Set<RestartReason> = []
    /// While simcap builds, a restart would come too early for it.
    var building = false
    /// When each owed reason was asked for. A loupe process that started
    /// later already runs what the reason wanted, so it needs no restart.
    private var since: [RestartReason: Date] = [:]
    private var kicked: (pid: Int32, at: Date)?
    private(set) var attempts = 0

    /// Kickstarts per batch of reasons before giving up until the next launch.
    static let maxAttempts = 2
    /// How long a kickstarted loupe gets to come back and serve.
    static let verifyWindow: TimeInterval = 90

    static func == (a: Self, b: Self) -> Bool {
        a.pending == b.pending && a.inFlight == b.inFlight && a.building == b.building
            && a.since == b.since && a.kicked?.pid == b.kicked?.pid && a.kicked?.at == b.kicked?.at
            && a.attempts == b.attempts
    }

    enum Step: Equatable {
        case idle
        case waitForBuild
        /// Ask again later; the code says why.
        case wait(String)
        /// Kickstart -k once, for all of these, if `pid` still runs the job.
        case restart([RestartReason], pid: Int32)
        /// A kickstart is in flight: look again shortly.
        case verify([RestartReason])
        /// The kickstart worked: these are done.
        case confirmed([RestartReason])
        /// Nothing of the old helper runs, so these need no restart.
        case settled([RestartReason])
        /// Not Loupe.app's loupe: drop these. The code says why.
        case drop([RestartReason], String)
        /// Kickstarts didn't take; owed again at the next launch.
        case giveUp([RestartReason])
    }

    var hasWork: Bool { !pending.isEmpty || !inFlight.isEmpty }

    /// The plan's own wait codes, beside the gate's.
    static let ownHolds: Set<String> = ["loupe-starting", "loupe-between-processes", "loupe-unknown"]

    /// Menu text for a wait: the gate's own text, or the plan's code in words.
    static func holdText(_ why: String) -> String {
        switch why {
        case "loupe-starting": return "loupe is starting"
        case "loupe-between-processes": return "loupe is between processes"
        case "loupe-unknown": return "loupe's login item can't be read"
        default: return why
        }
    }

    mutating func request(_ reason: RestartReason, at now: Date) {
        pending.insert(reason)
        since[reason] = max(since[reason] ?? now, now)
    }

    /// The kickstart command itself failed: the reasons are owed again,
    /// after the gate and the job are checked once more.
    mutating func kickFailed() {
        pending.formUnion(inFlight)
        inFlight = []
        kicked = nil
    }

    /// The kickstart was refused before launchctl ran it, as when the job
    /// couldn't be read again: owed again, and the attempt doesn't count.
    mutating func kickNotSent() {
        kickFailed()
        attempts = max(0, attempts - 1)
    }

    /// The next step, given the gate's answer for the loupe on the port and
    /// what launchd's job runs. Each reason is confirmed, settled, dropped
    /// or given up once.
    mutating func step(gate: Gate, job: OwnJob, now: Date) -> Step {
        guard hasWork else { return .idle }
        if building { return .waitForBuild }
        if !inFlight.isEmpty { return verifyStep(job: job, now: now) }
        let reasons = pending.sorted()
        switch job {
        case .unknown:
            // A failed or partial read proves nothing: hold, and read again.
            return .wait("loupe-unknown")
        case .notOurs(let code):
            return finish(.drop(reasons, code))
        case .otherListener:
            return finish(.drop(reasons, "other-listener"))
        case .stopped:
            // No process runs the old helper or reads the old simcap: the
            // job's next start gets the new ones.
            return finish(.settled(reasons))
        case .starting:
            return .wait("loupe-starting")
        case .serving(_, let started, let atHelperPath):
            if atHelperPath, let started, started > (reasons.compactMap { since[$0] }.max() ?? .distantFuture) {
                return finish(.settled(reasons))
            }
        }
        switch gate {
        case .wait(let code):
            return .wait(code)
        case .leave:
            // The gate reads only the port: nothing answering there while
            // launchd's job runs is a loupe between processes, not a reason
            // to drop the restart.
            return .wait("loupe-between-processes")
        case .go:
            guard case .serving(let pid, _, _) = job else { return .wait("loupe-starting") }
            guard attempts < Self.maxAttempts else { return finish(.giveUp(reasons)) }
            attempts += 1
            inFlight = pending
            pending = []
            kicked = (pid, now)
            return .restart(reasons, pid: pid)
        }
    }

    private mutating func verifyStep(job: OwnJob, now: Date) -> Step {
        let reasons = inFlight.sorted()
        guard let kicked else { return .verify(reasons) }
        switch job {
        case .notOurs(let code):
            return finishInFlight(.drop(reasons, code))
        case .otherListener:
            return finishInFlight(.drop(reasons, "other-listener"))
        case .serving(let pid, let started, true) where pid != kicked.pid:
            if let started, started >= kicked.at.addingTimeInterval(-1) {
                return finishInFlight(.confirmed(reasons))
            }
        default:
            // .unknown included: only a read that shows the new process
            // confirms, and only one that shows a foreign job drops.
            break
        }
        guard now.timeIntervalSince(kicked.at) >= Self.verifyWindow else { return .verify(reasons) }
        // Not seen to work in time: owed again, after the gate and the job
        // are checked, up to maxAttempts kickstarts.
        if attempts >= Self.maxAttempts { return finishInFlight(.giveUp(reasons)) }
        kickFailed()
        return .verify(reasons)
    }

    private mutating func finish(_ step: Step) -> Step {
        for r in pending { since[r] = nil }
        pending = []
        attempts = 0
        return step
    }

    private mutating func finishInFlight(_ step: Step) -> Step {
        for r in inFlight where !pending.contains(r) { since[r] = nil }
        inFlight = []
        kicked = nil
        attempts = 0
        return step
    }
}

/// What launchd's dev.bmcreations.loupe job runs, as far as Loupe.app may
/// act on it.
enum OwnJob: Equatable {
    /// The job isn't this bundle's login item; the code says how.
    case notOurs(String)
    /// launchctl or lsof failed, or answered too little to tell whose job
    /// it is or what it runs. The code says which.
    case unknown(String)
    /// This bundle's job, with no process.
    case stopped
    /// This bundle's job runs, and nothing listens on the port yet.
    case starting(pid: Int32)
    /// This bundle's job serves the port. `atHelperPath`: its process runs
    /// from this bundle's Contents/Helpers/loupe. `started` is when the
    /// process started.
    case serving(pid: Int32, started: Date?, atHelperPath: Bool)
    /// Something other than the job's process listens on the port.
    case otherListener

    struct Process: Equatable {
        var executable: String?
        var started: Date?
        init(executable: String?, started: Date?) {
            self.executable = executable
            self.started = started
        }
    }

    /// Reads the job against this bundle. `listeners` are the pids that
    /// listen on the port; `process` reads a pid's executable and start time.
    static func read(job: LaunchJob, bundle: String, listeners: Set<Int32>,
                     process: (Int32) -> Process?, resolve: (String) -> String = LaunchJob.canonical) -> OwnJob {
        if case .notOurs(let code) = job.ownership(bundle: bundle, resolve: resolve) { return .notOurs(code) }
        guard let pid = job.pid else { return listeners.isEmpty ? .stopped : .otherListener }
        if listeners.isEmpty { return .starting(pid: pid) }
        guard listeners == [pid] else { return .otherListener }
        let facts = process(pid)
        let helper = resolve(bundle + "/Contents/Helpers/loupe")
        let atHelperPath = facts?.executable.map { resolve($0) == helper } ?? false
        return .serving(pid: pid, started: facts?.started, atHelperPath: atHelperPath)
    }
}

extension OwnJob {
    /// Reads one observation of the job against this bundle: what
    /// `launchctl print` showed and the pids lsof found listening (nil
    /// when lsof couldn't say). Only launchd's own "no such service", or a
    /// complete print of another plist or program, reads as not ours; a
    /// failed or partial read is `.unknown`.
    static func read(print: LaunchPrint, bundle: String, listeners: Set<Int32>?,
                     process: (Int32) -> Process?, resolve: (String) -> String = LaunchJob.canonical) -> OwnJob {
        let job: LaunchJob
        switch print {
        case .unknown(let code): return .unknown(code)
        case .noJob: return .notOurs("no-job")
        case .job(let j): job = j
        }
        if let refused = refusal(job, bundle: bundle, resolve: resolve) { return refused }
        // launchd prints a pid for a running job; no pid and no state, or
        // "running" with no pid, is a print cut short.
        if job.pid == nil, job.state == nil || job.state == "running" { return .unknown("launchctl-incomplete") }
        guard let listeners else { return .unknown("lsof") }
        return read(job: job, bundle: bundle, listeners: listeners, process: process, resolve: resolve)
    }

    /// Why a printed job may not be acted on as this bundle's: `.notOurs`
    /// when the print shows another plist or program, `.unknown` when it
    /// lacks the plist or program to tell. nil: it is this bundle's job.
    static func refusal(_ job: LaunchJob, bundle: String, resolve: (String) -> String = LaunchJob.canonical) -> OwnJob? {
        guard job.plist != nil else { return .unknown("launchctl-incomplete") }
        switch job.ownership(bundle: bundle, resolve: resolve) {
        case .ours: return nil
        case .notOurs("other-program") where job.program == nil: return .unknown("launchctl-incomplete")
        case .notOurs(let code): return .notOurs(code)
        }
    }

    /// The pids in `lsof -t` output. `status` nil: lsof couldn't be run.
    static func listeners(lsofStatus status: Int32?, output: String) -> Set<Int32>? {
        switch status {
        case 0?: return Set(output.split(whereSeparator: \.isNewline).compactMap { Int32($0) })
        // lsof exits 1 when nothing matches, and also on errors, which it
        // prints: -t keeps quiet only about the no-match case.
        case 1?: return output.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? [] : nil
        default: return nil
        }
    }
}

/// What one `launchctl print <job>` showed.
enum LaunchPrint: Equatable {
    case job(LaunchJob)
    case noJob
    case unknown(String)

    /// `status` nil: launchctl couldn't be run. launchctl exits 113 and
    /// says "Could not find service" when the domain has no such job; any
    /// other failure says nothing about whose job it is.
    static func read(status: Int32?, output: String) -> LaunchPrint {
        guard let status else { return .unknown("launchctl-run") }
        if status == 0 { return .job(LaunchJob.parse(launchctlPrint: output)) }
        if status == 113, output.contains("Could not find service") { return .noJob }
        return .unknown("launchctl-exit-\(status)")
    }
}

/// GET /api/claims as Loupe.app reads it for both of its gates.
enum ClaimsRead {
    /// Reads the claims list. `send` sends GET /api/claims with `token`.
    /// Without a cached token nothing is sent: an answer to a request
    /// without one can't vouch for the claims, even if the token turns up
    /// while it is on its way.
    static func read(token: String?, send: (String) async -> Result<(Int, Data), Error>) async -> Claims {
        guard let token, !token.isEmpty else { return .failed("no cached token") }
        switch await send(token) {
        case .success((200, let data)):
            return claimCount(data).map(Claims.count) ?? .failed("GET /api/claims answered no list")
        case .success((401, _)), .success((403, _)):
            return .unauthorized
        case .success((let status, _)):
            return .failed("GET /api/claims answered \(status)")
        case .failure(let e):
            return .failed(e.localizedDescription)
        }
    }

    /// The claims an install may trust, given the token cached now.
    static func forInstall(served: Served, claims: Claims?, token: String?) -> Claims? {
        guard case .loupe = served, token == nil else { return claims }
        return .failed("no cached token")
    }
}

/// The launchd job dev.bmcreations.loupe, as `launchctl print` shows it.
struct LaunchJob: Equatable {
    /// The plist launchd loaded the job from (`path = `).
    var plist: String?
    /// The executable it runs, absolute: `program = ` as a checkout's job
    /// shows it, or `program identifier = ` (a BundleProgram, relative to
    /// the .app that holds the plist) as a login item's job shows it.
    var program: String?
    var pid: Int32?
    /// `state = `, as launchd last saw the job.
    var state: String?

    static let plistInBundle = "Contents/Library/LaunchAgents/\(LoupePaths.label).plist"
    static let programInBundle = "Contents/Helpers/loupe-agent"

    static func parse(launchctlPrint output: String) -> LaunchJob {
        var job = LaunchJob()
        var relative: String?
        for line in output.split(separator: "\n") {
            let parts = line.split(separator: "=", maxSplits: 1).map { $0.trimmingCharacters(in: .whitespaces) }
            guard parts.count == 2, !parts[1].hasPrefix(">") else { continue }
            switch parts[0] {
            case "path" where job.plist == nil:
                job.plist = parts[1]
            case "program" where job.program == nil && parts[1].hasPrefix("/"):
                job.program = parts[1]
            case "program identifier" where relative == nil:
                var value = parts[1]
                if let r = value.range(of: " (mode:") { value = String(value[..<r.lowerBound]) }
                relative = value
            case "pid" where job.pid == nil:
                job.pid = Int32(parts[1])
            case "state" where job.state == nil:
                job.state = parts[1]
            default:
                break
            }
        }
        if job.program == nil, let relative {
            if relative.hasPrefix("/") {
                job.program = relative
            } else if let plist = job.plist, let app = owningApp(ofPlist: plist) {
                job.program = app + "/" + relative
            }
        }
        return job
    }

    /// The .app whose bundle holds `plist`; nil when it lives outside any
    /// .app, as a checkout's agent in ~/Library/LaunchAgents does.
    static func owningApp(ofPlist plist: String) -> String? {
        guard let r = plist.range(of: ".app/Contents/") else { return nil }
        return String(plist[..<r.lowerBound]) + ".app"
    }

    static func owningApp(fromLaunchctlPrint output: String) -> String? {
        parse(launchctlPrint: output).plist.flatMap(owningApp(ofPlist:))
    }

    enum Ownership: Equatable {
        case ours
        /// no-job, other-plist or other-program.
        case notOurs(String)
    }

    /// Whether this job is `bundle`'s own login item: launchd loaded it from
    /// this bundle's plist and runs this bundle's loupe-agent, both compared
    /// as resolved paths. A second Loupe.app, a checkout's job under the
    /// same label, or a plist that names another program are not.
    func ownership(bundle: String, resolve: (String) -> String = LaunchJob.canonical) -> Ownership {
        guard let plist else { return .notOurs("no-job") }
        guard resolve(plist) == resolve(bundle + "/" + Self.plistInBundle) else { return .notOurs("other-plist") }
        guard let program, resolve(program) == resolve(bundle + "/" + Self.programInBundle) else {
            return .notOurs("other-program")
        }
        return .ours
    }

    static func canonical(_ path: String) -> String {
        URL(fileURLWithPath: path).resolvingSymlinksInPath().standardizedFileURL.path
    }
}

/// Where Loupe.app counts as installed: /Applications, or ~/Applications
/// when /Applications isn't writable. Both are where Handset installs it.
enum InstallLocation {
    static func isInstalled(bundlePath: String, home: String) -> Bool {
        let user = (home as NSString).appendingPathComponent("Applications") + "/"
        return bundlePath.hasPrefix("/Applications/") || bundlePath.hasPrefix(user)
    }
}
