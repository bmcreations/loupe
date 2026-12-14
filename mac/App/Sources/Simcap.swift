import Foundation

/// Builds simcap, the iOS simulator capture tool, from the source bundled
/// in Resources/simcap-src with this Mac's Xcode, into Application
/// Support/loupe/simcap/simcap, where loupe-agent passes it to loupe. It is
/// signed ad hoc, as `brew install --HEAD simcap` would be: simulators
/// don't need more.
struct Simcap {
    enum Phase: Equatable {
        case idle
        case building
        case failed(SimcapFailure)
    }

    let paths: LoupePaths
    let bundle: Bundle
    let defaults: UserDefaults

    var source: URL? {
        guard let url = bundle.resourceURL?.appendingPathComponent("simcap-src", isDirectory: true),
              FileManager.default.fileExists(atPath: url.appendingPathComponent("Makefile").path) else { return nil }
        return url
    }

    /// The simcap commit the bundled source came from (Resources/simcap-version).
    var bundledRef: String? {
        guard let url = bundle.resourceURL?.appendingPathComponent("simcap-version"),
              let s = try? String(contentsOf: url, encoding: .utf8) else { return nil }
        let ref = s.trimmingCharacters(in: .whitespacesAndNewlines)
        return ref.isEmpty ? nil : ref
    }

    static let sourceRefKey = "simcapSourceRef"
    static let xcodeBuildKey = "simcapXcodeBuild"

    /// Whether to build, keep or adopt the simcap in Application Support.
    /// Call it after the Handset migration, so a migrated simcap is found.
    /// While that migration hasn't settled simcap and loupe's directory has
    /// none, nothing is built; a simcap/ already there is kept by the
    /// migration either way.
    func decision(after migration: Migration.Result) -> SimcapDecision {
        let dev = Self.findXcode()
        return SimcapDecision.decide(hasSource: source != nil, xcodeBuild: dev.map { Self.xcodeBuild($0) },
                                     executableInPlace: FileManager.default.isExecutableFile(atPath: paths.simcap.path),
                                     recordedRef: defaults.string(forKey: Self.sourceRefKey),
                                     recordedXcode: defaults.string(forKey: Self.xcodeBuildKey),
                                     bundledRef: bundledRef,
                                     migrationPending: migration.pending("simcap")
                                        && Migration.presence(paths.simcapDir) != .present)
    }

    /// Keeps the simcap in place as this copy's build: records the bundled
    /// ref and the selected Xcode, so a later change to either rebuilds it.
    func adopt() {
        guard let dev = Self.findXcode() else { return }
        defaults.set(Self.xcodeBuild(dev), forKey: Self.xcodeBuildKey)
        defaults.set(bundledRef, forKey: Self.sourceRefKey)
    }

    /// Builds off the main thread and records what it built against. A
    /// failed build leaves the simcap in place as it was, and a simcap this
    /// copy didn't record building is never replaced (SimcapBuild).
    func build() async -> Phase {
        guard let source, let dev = Self.findXcode() else { return .failed(.noXcode) }
        let paths = paths
        let replacing = defaults.string(forKey: Self.sourceRefKey) != nil
            || defaults.string(forKey: Self.xcodeBuildKey) != nil
        let failure: SimcapFailure? = await Task.detached {
            SimcapBuild.run(source: source, paths: paths, replacing: replacing) { work in
                var env = ProcessInfo.processInfo.environment
                env["DEVELOPER_DIR"] = dev.path
                do {
                    _ = try runProcess("/usr/bin/make", ["-C", work.path, "simcap"], env: env)
                    return 0
                } catch let e as CommandFailed {
                    return e.status
                } catch {
                    return -1
                }
            }
        }.value
        if let failure { return .failed(failure) }
        defaults.set(Self.xcodeBuild(dev), forKey: Self.xcodeBuildKey)
        defaults.set(bundledRef, forKey: Self.sourceRefKey)
        return .idle
    }

    /// What `xcode-select -p` prints, without running it: DEVELOPER_DIR,
    /// else the target of the link `xcode-select -s` writes. No process is
    /// spawned here, so it is safe to call from anywhere.
    static func findXcode() -> URL? {
        let fm = FileManager.default
        guard fm.fileExists(atPath: "/Library/Developer/PrivateFrameworks/CoreSimulator.framework") else { return nil }
        let selected = ProcessInfo.processInfo.environment["DEVELOPER_DIR"]
            ?? (try? fm.destinationOfSymbolicLink(atPath: "/var/db/xcode_select_link"))
        if let selected, selected.hasSuffix(".app/Contents/Developer"), fm.fileExists(atPath: selected) {
            return URL(fileURLWithPath: selected)
        }
        let standard = URL(fileURLWithPath: "/Applications/Xcode.app/Contents/Developer")
        return fm.fileExists(atPath: standard.path) ? standard : nil
    }

    /// The Xcode build simcap was compiled against, such as 17A400.
    static func xcodeBuild(_ developerDir: URL) -> String? {
        let plist = developerDir.deletingLastPathComponent().appendingPathComponent("version.plist")
        return NSDictionary(contentsOf: plist)?["ProductBuildVersion"] as? String
    }
}
