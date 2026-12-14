import Foundation

/// Where Loupe.app and its agent keep things under one home directory.
/// Everything takes the home as an argument so tests can point it at a
/// temporary directory; nothing here reads the environment.
struct LoupePaths {
    let home: URL

    /// The launchd label of Loupe.app's login item. A checkout's
    /// `make agent-install` uses dev.bmcreations.loupe.dev.
    static let label = "dev.bmcreations.loupe"
    static let port: UInt16 = 18456
    /// Loupe.app's bundle identifier, which Handset also checks.
    static let appBundleID = "dev.bmcreations.loupe.app"

    /// loupe's own config directory (os.UserConfigDir()/loupe on macOS),
    /// which also holds the agent's state.
    var support: URL { home.appendingPathComponent("Library/Application Support/loupe", isDirectory: true) }
    /// Handset's directory before Loupe.app. Read from, never written to.
    var handsetSupport: URL { home.appendingPathComponent("Library/Application Support/Handset", isDirectory: true) }
    var logs: URL { home.appendingPathComponent("Library/Logs/loupe", isDirectory: true) }
    var log: URL { logs.appendingPathComponent("loupe.log") }
    var bin: URL { support.appendingPathComponent("bin", isDirectory: true) }
    var tls: URL { support.appendingPathComponent("tls", isDirectory: true) }
    /// Handset's reach file, migrated as it was. The agent never writes it.
    var migratedReach: URL { support.appendingPathComponent("reach.json") }
    /// How loupe answers right now ({"url": …} or {"reason": …}), written at
    /// every agent start, including one that defers to another loupe.
    var reachLiveStatus: URL { support.appendingPathComponent("reach-status.json") }
    var loopbackOnlyFlag: URL { support.appendingPathComponent("loopback-only") }
    /// Which Handset names the one-time migration has settled.
    var migrationRecord: URL { support.appendingPathComponent(".handset-migration.json") }
    var simcapDir: URL { support.appendingPathComponent("simcap", isDirectory: true) }
    var simcap: URL { simcapDir.appendingPathComponent("simcap") }
    /// The shared token loupe writes on its first start (os.UserCacheDir()/loupe/token).
    var token: URL { home.appendingPathComponent("Library/Caches/loupe/token") }

    /// The home the agent runs under: $HOME when launchd or a test sets an
    /// absolute one, else the account's home.
    static func resolveHome(environment: [String: String]) -> URL {
        if let h = environment["HOME"], h.hasPrefix("/") {
            return URL(fileURLWithPath: h, isDirectory: true)
        }
        return FileManager.default.homeDirectoryForCurrentUser
    }
}
