import Darwin
import Foundation
import ServiceManagement

/// The login item that runs loupe: Contents/Library/LaunchAgents/
/// dev.bmcreations.loupe.plist, which starts Contents/Helpers/loupe-agent.
/// Loupe.app only ever starts or restarts this bundle's own job, never
/// another one.
enum LoginItem {
    static let service = SMAppService.agent(plistName: "\(LoupePaths.label).plist")
    static var job: String { "gui/\(getuid())/\(LoupePaths.label)" }

    static var status: SMAppService.Status { service.status }

    static var legacyPlist: String {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Library/LaunchAgents/\(LoupePaths.label).plist").path
    }

    /// Whether a checkout's agent from before it moved to
    /// dev.bmcreations.loupe.dev holds Loupe.app's label: its plist is in
    /// ~/Library/LaunchAgents, or its job is still loaded (it stays loaded
    /// after the plist is deleted, until bootout or logout). While it does,
    /// the app neither registers nor kickstarts: either would collide with,
    /// or restart, a loupe the app didn't install. Runs launchctl, so never
    /// call it on the main thread.
    static func checkoutAgentHoldsLabel() -> Bool {
        if FileManager.default.fileExists(atPath: legacyPlist) { return true }
        guard let loaded = try? runProcess("/bin/launchctl", ["print", job]) else { return false }
        return loaded.contains("loupe-supervisor.sh")
    }

    /// Says why Loupe.app holds off; it never tells anyone to remove a job
    /// it didn't install.
    static var conflictMessage: String {
        "A checkout's agent holds \(LoupePaths.label), so Loupe.app leaves its login item alone "
            + "until that agent is stopped from the checkout that installed it."
    }

    struct RegisterFailure {
        let message: String
        let code: String
    }

    /// Registers the login item; launchd starts it at once (RunAtLoad).
    /// Returns why it couldn't, if it couldn't.
    static func register() async -> RegisterFailure? {
        if await Task.detached(operation: { checkoutAgentHoldsLabel() }).value {
            return RegisterFailure(message: conflictMessage, code: "checkout-agent")
        }
        do {
            try service.register()
            return nil
        } catch {
            return RegisterFailure(message: error.localizedDescription, code: AppLog.failure(error))
        }
    }

    enum KickError: LocalizedError, LogCoded {
        case checkoutAgent
        case notOurs(String)
        /// launchctl print failed or showed too little to tell whose job it is.
        case unknown(String)
        /// The job's process changed since the restart was decided.
        case changed
        case launchctl(Int32)

        var logCode: String {
            switch self {
            case .checkoutAgent: return "checkout-agent"
            case .notOurs(let code): return "not-ours-\(code)"
            case .unknown(let code): return "job-unknown-\(code)"
            case .changed: return "job-changed"
            case .launchctl(let status): return "launchctl-exit-\(status)"
            }
        }

        var errorDescription: String? { logCode }
    }

    /// launchd's job read against this bundle: whose it is, and whether its
    /// process serves the port. Runs launchctl and lsof off the main thread.
    static func ownJob() async -> OwnJob {
        let bundle = Bundle.main.bundlePath
        let job = job
        return await Task.detached {
            if checkoutAgentHoldsLabel() { return .notOurs("checkout-agent") }
            return OwnJob.read(print: printJob(job), bundle: bundle, listeners: listenerPIDs(), process: processFacts)
        }.value
    }

    /// The pids listening on loupe's port; nil when lsof can't say.
    static func listenerPIDs() -> Set<Int32>? {
        let (status, output) = run("/usr/sbin/lsof", ["-nP", "-t", "-iTCP:\(LoupePaths.port)", "-sTCP:LISTEN"])
        return OwnJob.listeners(lsofStatus: status, output: output)
    }

    /// `launchctl print` of `job`, classified.
    static func printJob(_ job: String) -> LaunchPrint {
        let (status, output) = run("/bin/launchctl", ["print", job])
        return LaunchPrint.read(status: status, output: output)
    }

    /// A command's exit status and combined output; a nil status when it
    /// couldn't be run.
    private static func run(_ path: String, _ args: [String]) -> (Int32?, String) {
        do {
            return (0, try runProcess(path, args))
        } catch let e as CommandFailed {
            return (e.status, e.output)
        } catch {
            return (nil, "")
        }
    }

    /// A process's executable and start time, from the kernel.
    static func processFacts(_ pid: Int32) -> OwnJob.Process? {
        var path = [CChar](repeating: 0, count: 4 * Int(MAXPATHLEN))
        let n = proc_pidpath(pid, &path, UInt32(path.count))
        let executable = n > 0 ? String(cString: path) : nil
        var info = proc_bsdinfo()
        let size = Int32(MemoryLayout<proc_bsdinfo>.size)
        let started = proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, size) == size
            ? Date(timeIntervalSince1970: TimeInterval(info.pbi_start_tvsec) + TimeInterval(info.pbi_start_tvusec) / 1_000_000)
            : nil
        if executable == nil, started == nil { return nil }
        return OwnJob.Process(executable: executable, started: started)
    }

    /// Starts the job, or with `restart` stops and starts it, so a new
    /// loupe or simcap takes effect. Only when the job is this bundle's own
    /// login item (its plist and program, as resolved paths) and, for a
    /// restart, its process is still `pid`. Runs launchctl off the main
    /// thread.
    static func kickstart(restart: Bool, expecting pid: Int32? = nil) async throws {
        let args = ["kickstart"] + (restart ? ["-k"] : []) + [job]
        let bundle = Bundle.main.bundlePath
        let job = job
        try await Task.detached {
            if checkoutAgentHoldsLabel() { throw KickError.checkoutAgent }
            let parsed: LaunchJob
            switch printJob(job) {
            case .job(let j): parsed = j
            case .noJob: throw KickError.notOurs("no-job")
            case .unknown(let code): throw KickError.unknown(code)
            }
            switch OwnJob.refusal(parsed, bundle: bundle) {
            case .notOurs(let code)?: throw KickError.notOurs(code)
            case .unknown(let code)?: throw KickError.unknown(code)
            default: break
            }
            if restart, let pid, parsed.pid != pid { throw KickError.changed }
            do {
                _ = try runProcess("/bin/launchctl", args)
            } catch let e as CommandFailed {
                throw KickError.launchctl(e.status)
            }
        }.value
    }
}
