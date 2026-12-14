import Foundation

/// GET /api/version, as Loupe.app reads it. The version is for display
/// only; nothing compares it for order.
struct VersionInfo: Decodable, Equatable {
    var version: String
    var protocolVersion: Int?
    var minProtocol: Int?
    var capabilities: [String]?
    /// app, brew or dev; nil when whoever started loupe didn't say.
    var distribution: String?

    enum CodingKeys: String, CodingKey {
        case version, minProtocol, capabilities, distribution
        case protocolVersion = "protocol"
    }

    static func decode(_ data: Data) -> VersionInfo? {
        try? JSONDecoder().decode(VersionInfo.self, from: data)
    }
}

/// The number of device claims in a GET /api/claims answer, or nil when the
/// body isn't a JSON array.
func claimCount(_ data: Data) -> Int? {
    (try? JSONSerialization.jsonObject(with: data)) .flatMap { $0 as? [Any] }?.count
}

/// What answers on port 18456, as far as Loupe.app can tell.
enum Served: Equatable {
    /// Nothing listens.
    case nobody
    case loupe(VersionInfo)
    /// A server answered 401 to the cached token.
    case unauthorized
    case failed(String)

    /// Whether the answer is Loupe.app's own loupe.
    var isApp: Bool {
        if case .loupe(let v) = self { return v.distribution == "app" }
        return false
    }
}

/// GET /api/claims, with the cached token.
enum Claims: Equatable {
    case count(Int)
    case unauthorized
    case failed(String)
}

enum Gate: Equatable {
    /// Go ahead now.
    case go(String)
    /// Ask again later.
    case wait(String)
    /// Not Loupe.app's to do: leave the server as it is.
    case leave(String)
}

/// When Loupe.app may install an update or restart its own loupe. A device
/// claim means an agent is driving a device through loupe, and a restart
/// would cut it off, so both wait for an authenticated GET /api/claims that
/// answers with an empty list. A loupe that brew or a checkout started is
/// never restarted by Loupe.app.
enum UpdateHold {
    /// Before Sparkle downloads, stages or installs an update, and before
    /// Loupe.app quits with one staged. Whichever loupe answers, the install
    /// waits for its device claims to read empty: installing doesn't restart
    /// a brew or checkout loupe, but its claims are read the same way, and an
    /// update shouldn't land under an agent that is mid-run. Only an
    /// authenticated read of an empty list lets it go: claims that can't be
    /// read hold it, and so does a port with nothing on it, since a loupe
    /// can start there and take a claim between this read and the install.
    static func forInstall(served: Served, claims: Claims?) -> Gate {
        switch served {
        case .nobody:
            return .wait("nothing answers on port \(LoupePaths.port), so no device claims were read")
        case .unauthorized:
            return .wait("loupe refused the cached token, so its device claims can't be read")
        case .failed(let why):
            return .wait("couldn't ask loupe for its version: \(why)")
        case .loupe:
            return claimsGate(claims)
        }
    }

    /// Restarting Loupe.app's own loupe, after an update or a new simcap
    /// build. Waits while claims are held or can't be read; leaves a port
    /// with nothing on it, or one that brew or a checkout serves.
    static func forOwnRestart(served: Served, claims: Claims?) -> Gate {
        switch served {
        case .nobody:
            return .leave("nothing answers on port \(LoupePaths.port)")
        case .unauthorized:
            return .wait("loupe refused the cached token, so its device claims can't be read")
        case .failed(let why):
            return .wait("couldn't ask loupe for its version: \(why)")
        case .loupe(let v) where v.distribution != "app":
            return .leave("the loupe on port \(LoupePaths.port) is \(v.distribution ?? "of unknown origin"), not Loupe.app's")
        case .loupe:
            return claimsGate(claims)
        }
    }

    private static func claimsGate(_ claims: Claims?) -> Gate {
        switch claims {
        case .count(0):
            return .go("no device claims")
        case .count(let n):
            return .wait(n == 1 ? "1 device claim is held" : "\(n) device claims are held")
        case .unauthorized:
            return .wait("loupe refused the cached token, so its device claims can't be read")
        case .failed(let why):
            return .wait("couldn't read device claims: \(why)")
        case nil:
            return .wait("device claims not read yet")
        }
    }
}
