import Foundation

/// Asks whichever loupe answers on port 18456 of this Mac what it is and
/// whether any device is claimed. Every request carries the token loupe
/// caches at ~/Library/Caches/loupe/token; the token is never logged.
final class ServerClient: NSObject, URLSessionDelegate {
    enum Scheme: String { case http, https }

    let paths: LoupePaths
    private lazy var session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 3
        config.timeoutIntervalForResource = 5
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        return URLSession(configuration: config, delegate: self, delegateQueue: nil)
    }()

    typealias Transport = (URLRequest) async -> Result<(Int, Data), Error>
    private let readToken: (() -> String?)?
    private let transport: Transport?

    /// `token` and `transport` stand in for the token file and the network;
    /// the self-check passes them, the app leaves them out.
    init(paths: LoupePaths, token: (() -> String?)? = nil, transport: Transport? = nil) {
        self.paths = paths
        self.readToken = token
        self.transport = transport
    }

    /// What serves on the port, and its device claims when it is loupe.
    func state() async -> (served: Served, claims: Claims?) {
        guard let scheme = await scheme() else {
            // Nothing answered HTTP. Something may still hold the port.
            if let why = portTaken(LoupePaths.port) { return (.failed(why), nil) }
            return (.nobody, nil)
        }
        let token = token()
        let served: Served
        switch await get("/api/version", scheme, token: token) {
        case .success((200, let data)):
            guard let v = VersionInfo.decode(data) else { return (.failed("GET /api/version answered no version"), nil) }
            served = .loupe(v)
        case .success((401, _)), .success((403, _)):
            return (.unauthorized, nil)
        case .success((let status, _)):
            return (.failed("GET /api/version answered \(status)"), nil)
        case .failure(let e):
            return (.failed(e.localizedDescription), nil)
        }
        let claims = await ClaimsRead.read(token: token) { await self.get("/api/claims", scheme, token: $0) }
        return (served, claims)
    }

    /// The claims an install may trust from a `state()` read. `state()`
    /// sends GET /api/claims only with a cached token, for both gates; this
    /// also holds an install when the token is gone by the time it asks.
    func installClaims(_ s: (served: Served, claims: Claims?)) -> Claims? {
        ClaimsRead.forInstall(served: s.served, claims: s.claims, token: token())
    }

    /// HTTP or HTTPS, found by sending plain HTTP: loupe serving TLS
    /// answers 400 "Client sent an HTTP request to an HTTPS server." Nil
    /// when nothing answers.
    private func scheme() async -> Scheme? {
        switch await get("/api/version", .http, token: nil) {
        case .success((400, let data)) where String(decoding: data, as: UTF8.self).contains("HTTPS server"):
            return .https
        case .success:
            return .http
        case .failure:
            return nil
        }
    }

    /// Sends GET `path`, with `token` as the bearer when there is one.
    private func get(_ path: String, _ scheme: Scheme, token: String?) async -> Result<(Int, Data), Error> {
        var request = URLRequest(url: URL(string: "\(scheme.rawValue)://127.0.0.1:\(LoupePaths.port)\(path)")!)
        if let token {
            request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        }
        if let transport { return await transport(request) }
        do {
            let (data, response) = try await session.data(for: request)
            return .success(((response as? HTTPURLResponse)?.statusCode ?? 0, data))
        } catch {
            return .failure(error)
        }
    }

    private func token() -> String? {
        if let readToken { return readToken().flatMap(Self.nonEmpty) }
        guard let s = try? String(contentsOf: paths.token, encoding: .utf8) else { return nil }
        return Self.nonEmpty(s)
    }

    private static func nonEmpty(_ s: String) -> String? {
        let t = s.trimmingCharacters(in: .whitespacesAndNewlines)
        return t.isEmpty ? nil : t
    }

    /// loupe's HTTPS certificate is issued for this Mac's tailnet name, so
    /// it never matches 127.0.0.1. Trust it on loopback only, where the
    /// connection doesn't leave the Mac.
    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        let space = challenge.protectionSpace
        if space.authenticationMethod == NSURLAuthenticationMethodServerTrust,
           ["127.0.0.1", "::1", "localhost"].contains(space.host),
           let trust = space.serverTrust {
            completionHandler(.useCredential, URLCredential(trust: trust))
        } else {
            completionHandler(.performDefaultHandling, nil)
        }
    }
}
