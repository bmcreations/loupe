import Foundation

/// What Loupe.app's menu shows, from what the app knows. AppDelegate turns
/// the items into an NSMenu; `LOUPE_APP_SELF_CHECK` prints them.
struct MenuState: Equatable {
    var appVersion: String
    var served: Served
    var claims: Claims?
    /// Why an update can't go on yet.
    var updateHold: String?
    /// Why a quit that would install a staged update waits.
    var quitHold: String?
    /// Why a restart of Loupe.app's loupe waits.
    var restartHold: String?
    /// simcap's build state, when there is something to say.
    var simcapLine: String?
    var installed: Bool
    /// Why the login item can't be registered or started.
    var loginItemProblem: String?
    var loginItemNeedsApproval: Bool
    var canCheckForUpdates: Bool
}

enum MenuAction: String, Equatable {
    case allowLoginItems
    case checkForUpdates
    case cancelQuit
    case openLog
    case quit
}

struct MenuItem: Equatable {
    enum Kind: Equatable {
        case info
        case separator
        case action(MenuAction)
    }

    var title: String
    var kind: Kind
    var enabled: Bool
    var key: String = ""

    static func info(_ title: String) -> MenuItem { MenuItem(title: title, kind: .info, enabled: false) }
    static let separator = MenuItem(title: "", kind: .separator, enabled: false)
    static func action(_ title: String, _ action: MenuAction, enabled: Bool = true, key: String = "") -> MenuItem {
        MenuItem(title: title, kind: .action(action), enabled: enabled, key: key)
    }
}

enum MenuContent {
    static func items(_ s: MenuState) -> [MenuItem] {
        var out: [MenuItem] = []
        let port = LoupePaths.port
        switch s.served {
        case .nobody:
            out.append(.info("Not serving: nothing answers on port \(port)"))
            out.append(.info("Loupe \(s.appVersion)"))
        case .loupe(let v):
            out.append(.info("Serving on port \(port)"))
            // loupe's version is shown, never compared.
            out.append(.info("Loupe \(s.appVersion) · loupe \(v.version)"))
            out.append(.info(distributionLine(v.distribution)))
            if case .count(let n) = s.claims, n > 0 {
                out.append(.info(n == 1 ? "1 device claimed" : "\(n) devices claimed"))
            }
        case .unauthorized:
            out.append(.info("loupe on port \(port) refused the cached token"))
            out.append(.info("Loupe \(s.appVersion)"))
        case .failed(let why):
            out.append(.info("Can't read port \(port): \(why)"))
            out.append(.info("Loupe \(s.appVersion)"))
        }
        if let why = s.updateHold { out.append(.info("Update waits: \(why)")) }
        if let why = s.quitHold { out.append(.info("Quit waits: \(why)")) }
        if let why = s.restartHold { out.append(.info("Restart waits: \(why)")) }
        if let line = s.simcapLine { out.append(.info(line)) }
        if !s.installed { out.append(.info("Preview: not managing loupe")) }
        if let why = s.loginItemProblem { out.append(.info("Login item: \(why)")) }

        out.append(.separator)
        if s.installed, s.loginItemNeedsApproval {
            out.append(.action("Allow in Login Items…", .allowLoginItems))
        }
        out.append(.action("Check for Updates…", .checkForUpdates, enabled: s.canCheckForUpdates))
        out.append(.action("Open Log", .openLog))
        out.append(.separator)
        if s.quitHold != nil {
            out.append(.action("Cancel Quit", .cancelQuit))
        }
        out.append(.action("Quit Loupe", .quit, key: "q"))
        return out
    }

    static func distributionLine(_ distribution: String?) -> String {
        switch distribution {
        case "app": return "Served by Loupe.app"
        case "brew": return "Served by Homebrew's loupe"
        case "dev": return "Served by a loupe checkout"
        default: return "Served by a loupe of unknown origin"
        }
    }
}
