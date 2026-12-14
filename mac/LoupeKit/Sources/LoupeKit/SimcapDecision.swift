import Foundation

/// Whether Loupe.app builds simcap at launch. Decided after the Handset
/// migration has run, so a simcap migrated from Handset is found here
/// rather than built over.
enum SimcapDecision: Equatable {
    /// No bundled source or no Xcode: nothing to build with.
    case none
    /// A simcap is already in place and nothing is recorded about it: the
    /// one Handset built, migrated, or one from before the app recorded
    /// builds. Keep it and record the bundled ref and Xcode build as its own.
    case adopt
    case build(Reason)
    /// The Handset migration couldn't settle simcap this start. A build
    /// now would put a simcap in place and the migration would keep it
    /// over Handset's, so nothing is built until the copy settles.
    case waitForMigration

    enum Reason: String {
        case missing = "not-built"
        case sourceChanged = "source-changed"
        case xcodeChanged = "xcode-changed"
    }

    static func decide(hasSource: Bool, xcodeBuild: String??, executableInPlace: Bool,
                       recordedRef: String?, recordedXcode: String?, bundledRef: String?,
                       migrationPending: Bool = false) -> SimcapDecision {
        if migrationPending { return .waitForMigration }
        guard hasSource, let xcodeBuild else { return .none }
        guard executableInPlace else { return .build(.missing) }
        if recordedRef == nil && recordedXcode == nil { return .adopt }
        if recordedRef != bundledRef { return .build(.sourceChanged) }
        if recordedXcode != xcodeBuild { return .build(.xcodeChanged) }
        return .none
    }
}

/// Why a simcap build failed, as a fixed stage: the menu and the log say
/// this, never the command's output or a path.
enum SimcapFailure: Equatable {
    case noXcode
    case copySource
    case make(status: Int32)
    case install
    /// Something the app didn't build is where simcap goes; left as it is.
    case occupied

    var code: String {
        switch self {
        case .noXcode: return "no-xcode"
        case .copySource: return "copy-source"
        case .make(let status): return "make-exit-\(status)"
        case .install: return "install"
        case .occupied: return "occupied"
        }
    }

    var menuText: String {
        switch self {
        case .noXcode: return "Streaming iOS simulators needs Xcode, from the App Store or developer.apple.com."
        case .copySource: return "Couldn't build simcap: copying its source failed."
        case .make(let status): return "Couldn't build simcap: make exited \(status)."
        case .install: return "Couldn't build simcap: installing the build failed."
        case .occupied: return "Couldn't install simcap: a file Loupe didn't build is in its place."
        }
    }
}

/// An error that says what failed as a fixed code, for a log line.
protocol LogCoded: Error {
    var logCode: String { get }
}

/// Loupe.app's log lines: fixed outcomes and codes, never a host, a path, a
/// link target, a raw error message or anything read from loupe's state.
enum AppLog {
    /// What held or let go of an own restart, from what was read rather than
    /// the gate's text (which can carry an error message).
    static func gateCode(served: Served, claims: Claims?) -> String {
        switch served {
        case .nobody: return "nothing-serves"
        case .unauthorized: return "token-refused"
        case .failed: return "server-unreadable"
        case .loupe(let v) where v.distribution != "app": return "not-loupe-app"
        case .loupe:
            switch claims {
            case .count(0): return "no-claims"
            case .count: return "claims-held"
            case .unauthorized: return "claims-token-refused"
            case .failed: return "claims-unreadable"
            case nil: return "claims-unread"
            }
        }
    }

    /// A wait from the restart plan: its own code, or the gate's reading.
    static func holdCode(_ why: String, served: Served, claims: Claims?) -> String {
        RestartPlan.ownHolds.contains(why) ? why : gateCode(served: served, claims: claims)
    }

    static func failure(_ error: Error) -> String {
        if let coded = error as? LogCoded { return coded.logCode }
        let ns = error as NSError
        let domain = ns.domain.hasSuffix("ErrorDomain") ? String(ns.domain.dropLast("ErrorDomain".count)) : ns.domain
        return "\(domain.filter { $0.isLetter || $0.isNumber || $0 == "." })-\(ns.code)"
    }

    static func reasons(_ r: [RestartReason]) -> String { r.map(\.rawValue).joined(separator: ",") }

    /// The line for a restart step, or nil for steps that log nothing.
    static func restart(_ step: RestartPlan.Step) -> String? {
        switch step {
        case .idle, .waitForBuild, .wait, .verify: return nil
        case .restart(let r, _): return "restart \(reasons(r)): kickstart"
        case .confirmed(let r): return "restart \(reasons(r)): confirmed"
        case .settled(let r): return "restart \(reasons(r)): not needed, no old process"
        case .drop(let r, let code): return "restart \(reasons(r)): dropped, \(code)"
        case .giveUp(let r): return "restart \(reasons(r)): unconfirmed after \(RestartPlan.maxAttempts) kickstarts"
        }
    }
}
