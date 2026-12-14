import Foundation

/// How loupe answers right now, in the schema Handset's reach.json had:
/// `{"url": "https://<mac>.<tailnet>.ts.net:18456"}` when it serves HTTPS on
/// the tailnet, `{"reason": "<why not>"}` otherwise. The agent writes it to
/// reach-status.json at every start, including one that defers to another
/// loupe, and never to reach.json, which keeps what the migration copied or
/// what was already there.
enum ReachStatus {
    static func serving(host: String) -> [String: String] {
        ["url": "https://\(host):\(LoupePaths.port)"]
    }

    static func loopback(reason: String) -> [String: String] {
        ["reason": reason]
    }

    /// Another loupe holds the port, so this agent starts none.
    static let deferred = ["reason": "Another loupe on this Mac answers on port \(LoupePaths.port), so that one serves."]

    @discardableResult
    static func write(_ status: [String: String], paths: LoupePaths) -> Bool {
        guard let data = try? JSONSerialization.data(withJSONObject: status, options: [.sortedKeys]) else { return false }
        return (try? data.write(to: paths.reachLiveStatus, options: .atomic)) != nil
    }
}

/// The agent's log lines that would otherwise carry a host, a path or an
/// error's text: each is a fixed string or a fixed code.
enum AgentLog {
    static let servingTailnet = "loupe-agent: serving HTTPS on :\(LoupePaths.port) with the tailnet certificate"
    static let certFailed = "loupe-agent: tailscale cert failed"
    static let noBundledLoupe = "loupe-agent: no loupe beside the agent in Contents/Helpers"
    static let deferred = "loupe-agent: wrote reach-status.json: another loupe serves"

    /// `code` is a LoopbackReason's case name.
    static func loopback(_ code: String) -> String {
        "loupe-agent: serving on loopback only: \(code)"
    }

    static func execFailed(errno code: Int32) -> String {
        "loupe-agent: exec loupe failed: errno \(code)"
    }
}
