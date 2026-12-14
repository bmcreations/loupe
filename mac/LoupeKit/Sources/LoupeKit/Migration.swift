import Foundation

/// What lstat(2) said about a name: there, confirmed missing, or unknown
/// because the lookup itself failed (a parent that denies search, say).
enum Presence: Equatable {
    case present
    case missing
    case unknown
}

/// Copies the agent state Handset's bundled loupe kept into loupe's own
/// directory, one top-level name at a time and only where loupe's directory
/// lacks it. An existing name under loupe's directory always wins, and
/// nothing in Handset's directory is changed or removed.
///
/// It runs once per name. `runOnce` records each name it settles (copied,
/// kept or absent) in `.handset-migration.json`, and later starts skip those
/// names, so a `loopback-only` flag the person deleted after the copy stays
/// deleted. A name whose copy failed is not recorded and is tried again at
/// the next start. Loupe.app and its agent both call `runOnce`; a lock file
/// keeps them from copying at the same time.
enum Migration {
    /// The four names Handset's agent owned. `backups` and other entries a
    /// person made in Handset's directory stay there.
    static let names = ["tls", "reach.json", "loopback-only", "simcap"]

    /// Which call failed. Fixed codes, so a log line never carries a path or
    /// an error's text.
    enum Failure: String, Equatable {
        case createDirectory = "mkdir"
        case copy
        case rename
        case lock
        case record
        case stat
    }

    enum Outcome: Equatable {
        /// Copied from Handset's directory.
        case copied
        /// loupe's directory already has this name; left as it is.
        case kept
        /// Handset's directory has nothing by this name.
        case absent
        /// An earlier start settled this name; not looked at again.
        case settled
        /// The copy failed; loupe's directory is left without the name, so
        /// the next start tries again.
        case failed(Failure)

        /// The fixed code a log line shows.
        var code: String {
            switch self {
            case .copied: return "copied"
            case .kept: return "kept"
            case .absent: return "absent"
            case .settled: return "settled"
            case .failed(let f): return "failed-\(f.rawValue)"
            }
        }

        /// Whether the name is done with: recorded, never tried again.
        var settles: Bool {
            switch self {
            case .copied, .kept, .absent: return true
            case .settled, .failed: return false
            }
        }
    }

    struct Step: Equatable {
        let name: String
        let outcome: Outcome
    }

    /// What `run` would do, without writing anything.
    static func plan(from source: URL, to destination: URL, only: [String] = names,
                     fileManager fm: FileManager = .default) -> [Step] {
        only.map { name in
            // Only a lookup that says the name is missing settles it; any
            // other failure leaves the name for the next start.
            switch presence(destination.appendingPathComponent(name)) {
            case .present: return Step(name: name, outcome: .kept)
            case .unknown: return Step(name: name, outcome: .failed(.stat))
            case .missing: break
            }
            switch presence(source.appendingPathComponent(name)) {
            case .missing: return Step(name: name, outcome: .absent)
            case .unknown: return Step(name: name, outcome: .failed(.stat))
            case .present: return Step(name: name, outcome: .copied)
            }
        }
    }

    /// Copies each missing name to a temporary name beside its destination
    /// and renames it into place, so a copy cut short by a crash or a
    /// restart never sits under the real name and wins on the next start.
    /// Records nothing; `runOnce` does.
    static func run(from source: URL, to destination: URL, only: [String] = names,
                    fileManager fm: FileManager = .default,
                    afterEach: (Step) -> Void = { _ in }) -> [Step] {
        removeLeftovers(in: destination, fm)
        return plan(from: source, to: destination, only: only, fileManager: fm).map { planned in
            let step = copy(planned, from: source, to: destination, fm)
            afterEach(step)
            return step
        }
    }

    private static func copy(_ step: Step, from source: URL, to destination: URL, _ fm: FileManager) -> Step {
        guard step.outcome == .copied else { return step }
        let from = source.appendingPathComponent(step.name)
        let to = destination.appendingPathComponent(step.name)
        let temp = destination.appendingPathComponent(tempPrefix + step.name)
        do {
            try fm.createDirectory(at: destination, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        } catch {
            return Step(name: step.name, outcome: .failed(.createDirectory))
        }
        try? fm.removeItem(at: temp)
        do {
            try fm.copyItem(at: from, to: temp)
        } catch {
            try? fm.removeItem(at: temp)
            return Step(name: step.name, outcome: .failed(.copy))
        }
        // Something else may have put the name in place meanwhile; its copy wins.
        switch presence(to) {
        case .missing: break
        case .present:
            try? fm.removeItem(at: temp)
            return Step(name: step.name, outcome: .kept)
        case .unknown:
            try? fm.removeItem(at: temp)
            return Step(name: step.name, outcome: .failed(.stat))
        }
        do {
            try fm.moveItem(at: temp, to: to)
        } catch {
            try? fm.removeItem(at: temp)
            return Step(name: step.name, outcome: .failed(.rename))
        }
        return step
    }

    // MARK: Once

    struct Result: Equatable {
        let steps: [Step]
        /// Handset turned tailnet serving off (its `loopback-only` exists)
        /// and this start couldn't settle whether loupe's directory carries
        /// that over: the copy failed, or the record couldn't be read. The
        /// agent then stays on loopback for this start. Nothing is written
        /// for it, so a later start that settles the name decides again.
        let loopbackUncertain: Bool

        /// Whether this start left the name unsettled: its copy failed, or
        /// the lock or the record kept the migration from deciding it.
        /// Whatever would make the name under loupe's directory waits, so
        /// it can't take the place of Handset's original.
        func pending(_ name: String) -> Bool {
            steps.contains { step in
                guard step.name == name, case .failed = step.outcome else { return false }
                return true
            }
        }
    }

    private struct Record: Codable {
        var settled: [String: String]
    }

    private enum RecordRead {
        case none
        case read([String: String])
        case unreadable
    }

    private static func readRecord(_ url: URL, _ fm: FileManager) -> RecordRead {
        switch presence(url) {
        case .missing: return .none
        case .unknown: return .unreadable
        case .present: break
        }
        guard let data = try? Data(contentsOf: url),
              let record = try? JSONDecoder().decode(Record.self, from: data) else { return .unreadable }
        return .read(record.settled)
    }

    private static func writeRecord(_ settled: [String: String], to url: URL) -> Bool {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        guard let data = try? encoder.encode(Record(settled: settled)) else { return false }
        return (try? data.write(to: url, options: .atomic)) != nil
    }

    /// What `runOnce` would do, without writing anything: for a dry run.
    static func planOnce(paths: LoupePaths, fileManager fm: FileManager = .default) -> Result {
        switch readRecord(paths.migrationRecord, fm) {
        case .unreadable:
            return unreadableResult(paths, fm)
        case .none:
            return Result(steps: plan(from: paths.handsetSupport, to: paths.support, fileManager: fm), loopbackUncertain: false)
        case .read(let settled):
            let todo = names.filter { settled[$0] == nil }
            let planned = plan(from: paths.handsetSupport, to: paths.support, only: todo, fileManager: fm)
            return Result(steps: merge(planned, settled: settled), loopbackUncertain: false)
        }
    }

    /// The one-time migration: copies the names no earlier start settled,
    /// recording each as soon as it settles.
    static func runOnce(paths: LoupePaths, fileManager fm: FileManager = .default) -> Result {
        let source = paths.handsetSupport
        let destination = paths.support
        let handsetTurnedOff = turnedOffInHandset(paths)

        guard (try? fm.createDirectory(at: destination, withIntermediateDirectories: true,
                                       attributes: [.posixPermissions: 0o700])) != nil,
              let lock = Lock(destination.appendingPathComponent(".handset-migration.lock")) else {
            return Result(steps: names.map { Step(name: $0, outcome: .failed(.lock)) }, loopbackUncertain: handsetTurnedOff)
        }
        defer { lock.release() }

        var settled: [String: String]
        switch readRecord(paths.migrationRecord, fm) {
        case .unreadable:
            // Which names settled is unknown, so none is copied again: a
            // copy now could bring back a flag the person deleted.
            return unreadableResult(paths, fm)
        case .none:
            settled = [:]
        case .read(let s):
            settled = s
        }

        var recordFailed = false
        let todo = names.filter { settled[$0] == nil }
        let ran = run(from: source, to: destination, only: todo, fileManager: fm) { step in
            guard step.outcome.settles else { return }
            settled[step.name] = step.outcome.code
            if !writeRecord(settled, to: paths.migrationRecord) { recordFailed = true }
        }
        let loopbackStep = ran.first { $0.name == "loopback-only" }
        var uncertain = false
        if case .failed = loopbackStep?.outcome { uncertain = handsetTurnedOff }
        var steps = merge(ran, settled: settled)
        if recordFailed {
            // The copies stand, but the next start can't tell they settled.
            steps.append(Step(name: "record", outcome: .failed(.record)))
        }
        return Result(steps: steps, loopbackUncertain: uncertain)
    }

    private static func unreadableResult(_ paths: LoupePaths, _ fm: FileManager) -> Result {
        Result(steps: names.map { Step(name: $0, outcome: .failed(.record)) }, loopbackUncertain: turnedOffInHandset(paths))
    }

    /// Whether Handset may have turned tailnet serving off without loupe's
    /// directory carrying it over yet. A flag either lookup can't rule out
    /// counts, so an unreadable directory holds loopback rather than
    /// letting it go.
    private static func turnedOffInHandset(_ paths: LoupePaths) -> Bool {
        presence(paths.handsetSupport.appendingPathComponent("loopback-only")) != .missing
            && presence(paths.loopbackOnlyFlag) != .present
    }

    /// Steps in `names` order: this run's, and `.settled` for the rest.
    private static func merge(_ ran: [Step], settled: [String: String]) -> [Step] {
        names.map { name in ran.first { $0.name == name } ?? Step(name: name, outcome: .settled) }
    }

    /// One line for the agent's log: fixed names and codes only.
    static func logLine(_ result: Result) -> String {
        var line = "migration " + result.steps.map { "\($0.name)=\($0.outcome.code)" }.joined(separator: " ")
        if result.loopbackUncertain { line += " loopback=held" }
        return line
    }

    static let tempPrefix = ".migrating-"

    /// Removes this code's own temporary copies a crash left behind. Only
    /// names it makes: `.migrating-` plus one of `names`.
    private static func removeLeftovers(in destination: URL, _ fm: FileManager) {
        for name in names {
            let temp = destination.appendingPathComponent(tempPrefix + name)
            if presence(temp) != .missing { try? fm.removeItem(at: temp) }
        }
    }

    /// lstat(2) of the name itself, so a dangling symlink is present. Only
    /// ENOENT and ENOTDIR say missing; EACCES on a parent and the rest say
    /// nothing either way.
    static func presence(_ url: URL) -> Presence {
        var st = stat()
        if lstat(url.path, &st) == 0 { return .present }
        return errno == ENOENT || errno == ENOTDIR ? .missing : .unknown
    }

    /// An exclusive flock(2), held until `release`.
    private final class Lock {
        private let fd: Int32
        init?(_ url: URL) {
            fd = open(url.path, O_RDWR | O_CREAT | O_CLOEXEC, 0o600)
            guard fd >= 0 else { return nil }
            guard flock(fd, LOCK_EX) == 0 else { close(fd); return nil }
        }
        func release() {
            flock(fd, LOCK_UN)
            close(fd)
        }
    }
}
