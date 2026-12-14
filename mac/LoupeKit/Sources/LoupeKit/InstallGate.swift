import Foundation

/// The claims reading every install decision rests on, kept free of
/// Sparkle so it can be tested. UpdateFlow.swift says where Sparkle is held.
///
/// - `proceedBlocker` answers Sparkle's synchronous
///   `updater(_:shouldProceedWithUpdate:updateCheck:)` from the last
///   reading, so only a recent go lets an update be offered at all.
/// - `refresh` reads the claims now. Every point that can start a download
///   or let Autoupdate install waits on a fresh `refresh`, never on `last`.
final class InstallGate {
    struct Reading: Equatable {
        var gate: Gate
        var at: Date
    }

    /// How old a reading `proceedBlocker` still trusts. The app refreshes
    /// every 15 s, so a live app always has one this recent.
    let maxAge: TimeInterval
    private let read: () async -> Gate
    private let now: () -> Date
    private(set) var last: Reading?

    init(maxAge: TimeInterval = 30, now: @escaping () -> Date = Date.init, read: @escaping () async -> Gate) {
        self.maxAge = maxAge
        self.now = now
        self.read = read
    }

    /// Reads the gate now and keeps the answer.
    @discardableResult
    func refresh() async -> Gate {
        let g = await read()
        record(g)
        return g
    }

    /// Keeps a reading taken elsewhere, such as the app's periodic refresh.
    func record(_ gate: Gate) {
        last = Reading(gate: gate, at: now())
    }

    /// Why Sparkle must not go on with an update right now, or nil when it
    /// may. A missing or stale reading holds the update too: nothing here
    /// lets an install through without a recent go.
    func proceedBlocker() -> String? {
        guard let last else { return "device claims not read yet" }
        guard now().timeIntervalSince(last.at) <= maxAge else {
            return "device claims not read in the last \(Int(maxAge)) s"
        }
        switch last.gate {
        case .go: return nil
        case .wait(let why), .leave(let why): return why
        }
    }

    /// Reads the gate until it says go, calling `onWait` with each reason
    /// to wait, then returns. Returns on go, or when its task is cancelled
    /// (Cancel Quit), so a caller that installs checks `Task.isCancelled`.
    func waitForGo(every interval: UInt64 = 30_000_000_000,
                   sleep: (UInt64) async -> Void = { try? await Task.sleep(nanoseconds: $0) },
                   onWait: (String) -> Void) async {
        while !Task.isCancelled {
            switch await refresh() {
            case .go:
                return
            case .wait(let why), .leave(let why):
                onWait(why)
                await sleep(interval)
            }
        }
    }

    enum Quit: Equatable {
        /// Let the app quit now.
        case now
        /// Hold the quit (`.terminateLater`) until UpdateFlow releases it.
        case hold(String)
    }
}
