import Foundation

/// Keeps `~/Library/Application Support/loupe/bin/{loupe, loupe-apksim-enc,
/// loupe-apksim-capture.dylib}` pointing into the running Loupe.app, so agent
/// configs can name one path that survives the app moving or updating, and a
/// brew or dev loupe finds the apksim helpers there.
///
/// Other files in bin/ (revyl, android, anything a person put there) are
/// never touched. Of the three names, only symlinks this code could have made
/// are replaced: one into some copy of Loupe.app's Contents/Helpers, or one
/// whose target is gone. A regular file or any other symlink by that name is
/// left alone.
enum BinLinks {
    static let names = ["loupe", "loupe-apksim-enc", "loupe-apksim-capture.dylib"]

    enum Outcome: Equatable {
        case created
        case updated
        /// Already points at this bundle's helper.
        case current
        /// The bundle has no helper by this name; nothing to point at.
        case noHelper
        /// Something that isn't ours has the name.
        case leftAlone(Foreign)
        case failed(Failure)

        /// The fixed code a log line shows: never the link's target or an
        /// error's text.
        var code: String {
            switch self {
            case .created: return "created"
            case .updated: return "updated"
            case .current: return "current"
            case .noHelper: return "no-helper"
            case .leftAlone(let why): return "left-alone-\(why.rawValue)"
            case .failed(let why): return "failed-\(why.rawValue)"
            }
        }
    }

    enum Foreign: String, Equatable {
        case notSymlink = "not-symlink"
        case unreadable
        case otherTarget = "other-target"
    }

    enum Failure: String, Equatable {
        case createDirectory = "mkdir"
        case symlink
        case rename
    }

    struct Step: Equatable {
        let name: String
        let outcome: Outcome
    }

    static func plan(bin: URL, helpers: URL, fileManager fm: FileManager = .default) -> [Step] {
        names.map { Step(name: $0, outcome: decide(name: $0, bin: bin, helpers: helpers, fm)) }
    }

    static func run(bin: URL, helpers: URL, fileManager fm: FileManager = .default) -> [Step] {
        plan(bin: bin, helpers: helpers, fileManager: fm).map { step in
            guard step.outcome == .created || step.outcome == .updated else { return step }
            let link = bin.appendingPathComponent(step.name)
            let target = helpers.appendingPathComponent(step.name)
            let temp = bin.appendingPathComponent(".\(step.name).linking-\(getpid())")
            do {
                try fm.createDirectory(at: bin, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o755])
            } catch {
                return Step(name: step.name, outcome: .failed(.createDirectory))
            }
            try? fm.removeItem(at: temp)
            do {
                try fm.createSymbolicLink(atPath: temp.path, withDestinationPath: target.path)
            } catch {
                try? fm.removeItem(at: temp)
                return Step(name: step.name, outcome: .failed(.symlink))
            }
            // rename(2) replaces the old link in one step, so a client
            // reading bin/loupe never finds the name missing.
            guard rename(temp.path, link.path) == 0 else {
                try? fm.removeItem(at: temp)
                return Step(name: step.name, outcome: .failed(.rename))
            }
            return step
        }
    }

    private static func decide(name: String, bin: URL, helpers: URL, _ fm: FileManager) -> Outcome {
        let target = helpers.appendingPathComponent(name)
        guard fm.fileExists(atPath: target.path) else { return .noHelper }
        let link = bin.appendingPathComponent(name)
        guard let attrs = try? fm.attributesOfItem(atPath: link.path) else { return .created }
        guard attrs[.type] as? FileAttributeType == .typeSymbolicLink else {
            return .leftAlone(.notSymlink)
        }
        guard var dest = try? fm.destinationOfSymbolicLink(atPath: link.path) else {
            return .leftAlone(.unreadable)
        }
        if !dest.hasPrefix("/") { dest = bin.appendingPathComponent(dest).standardizedFileURL.path }
        if dest == target.path { return .current }
        if isLoupeAppHelper(dest, name: name) { return .updated }
        // A dangling link by one of our names is a Loupe.app that moved or
        // was deleted; nothing else would rely on it.
        if !fm.fileExists(atPath: dest) { return .updated }
        return .leftAlone(.otherTarget)
    }

    /// One line for the agent's log: fixed names and codes only.
    static func logLine(_ steps: [Step]) -> String {
        "bin " + steps.map { "\($0.name)=\($0.outcome.code)" }.joined(separator: " ")
    }

    /// Whether `path` is `<something>.app/Contents/Helpers/<name>`.
    static func isLoupeAppHelper(_ path: String, name: String) -> Bool {
        let parts = path.split(separator: "/").map(String.init)
        guard parts.count >= 4, parts.last == name else { return false }
        let n = parts.count
        return parts[n - 2] == "Helpers" && parts[n - 3] == "Contents" && parts[n - 4].hasSuffix(".app")
    }
}
