import Foundation

/// Sparkle's SPUUserUpdateStage, mirrored so UpdateFlow builds without Sparkle.
enum UpdateStage: Equatable {
    case notDownloaded, downloaded
    /// Autoupdate already holds the update: any exit of Loupe.app installs it.
    case installing
}

/// Sparkle's SPUUserUpdateChoice, mirrored.
enum UpdateChoice: Equatable {
    case install, skip, dismiss
}

/// A Sparkle reply that runs at most once. Sparkle expects exactly one
/// answer per prompt; a second answer is dropped.
final class OnceReply<Value> {
    private var body: ((Value) -> Void)?
    private(set) var sent: Value?

    init(_ body: @escaping (Value) -> Void) { self.body = body }

    var isPending: Bool { body != nil }

    /// Sends `value` unless an answer was already sent. Returns whether it sent.
    @discardableResult
    func callAsFunction(_ value: Value) -> Bool {
        guard let body else { return false }
        self.body = nil
        sent = value
        body(value)
        return true
    }
}

/// A reply to a prompt that Autoupdate is already armed behind. Install
/// or Skip only: Dismiss there leaves Autoupdate armed, so the next quit,
/// crash or logout would install the update with nobody having read the
/// claims. Skip is Sparkle's only way to disarm it (SPUCancelInstallation).
final class ArmedReply {
    private let once: OnceReply<UpdateChoice>
    init(_ body: @escaping (UpdateChoice) -> Void) { once = OnceReply(body) }
    var isPending: Bool { once.isPending }
    var sent: UpdateChoice? { once.sent }
    @discardableResult func install() -> Bool { once(.install) }
    @discardableResult func skip() -> Bool { once(.skip) }
}

/// One Sparkle update session, as seen from the user driver, with every
/// install held on a fresh authenticated GET /api/claims that reads empty.
/// Free of Sparkle so it can be tested; Updater.swift's GatedUserDriver
/// feeds it Sparkle's calls.
///
/// Where it holds, in Sparkle 2.10.1 terms:
/// - The user picks Install on a not-yet-staged update: the reply that
///   starts the download waits until a fresh read says go.
/// - The update is extracted and Sparkle asks to install and relaunch:
///   one fresh read decides. Go answers Install; anything else answers
///   Skip, which disarms Autoupdate, and the update is offered again once
///   the claims clear. The standard driver's second "Install and Relaunch"
///   button is never shown.
/// - Sparkle offers an update Autoupdate already holds (stage installing):
///   the user's Install gets the same fresh read; Dismiss becomes Skip.
/// - Loupe.app is asked to quit while Autoupdate may be armed: the quit
///   waits for the fresh read above, never for a cached one.
///
/// Two races stay open by design: Loupe.app dying between Autoupdate
/// arming and the reply, and a claim taken after the final fresh read.
@MainActor
final class UpdateFlow {
    enum Phase: Equatable {
        /// No session, or one that hasn't been offered or accepted yet.
        case idle
        /// The user picked Install; the download waits for a fresh go.
        case holdingInstall
        /// Downloading. Autoupdate isn't running yet, so a quit is harmless.
        case downloading
        /// Autoupdate started for extraction: from here an exit can install.
        case armed
        /// An update Autoupdate already holds is on screen.
        case awaitingUser
        /// The final fresh read is in flight.
        case deciding
        /// Install was answered: Sparkle quits Loupe.app to install.
        case installSent
        /// Skip was answered: Sparkle is cancelling Autoupdate and ending
        /// the session.
        case disarming
    }

    /// How to offer the update again once the claims clear.
    enum Reoffer: Equatable {
        /// A scheduled check, as Sparkle would make.
        case background
        /// A user-initiated check, needed after Skip on stage installing,
        /// which records the version as skipped; only a user-initiated
        /// check clears that record.
        case userInitiated
    }

    let gate: InstallGate
    /// How often a held Install reads the claims again.
    var pollInterval: UInt64 = 30_000_000_000
    var sleep: (UInt64) async -> Void = { try? await Task.sleep(nanoseconds: $0) }
    var onChange: () -> Void = {}
    /// Offers the update again. Called only with no session and a go read.
    var onReoffer: (Reoffer) -> Void = { _ in }
    /// Lets a held quit go on.
    var onQuitReleased: () -> Void = {}
    var log: (String) -> Void = { _ in }

    private(set) var phase: Phase = .idle
    /// Why the update waits, for the menu.
    private(set) var holdReason: String?
    private(set) var reoffer: Reoffer?
    /// A quit is waiting on this session.
    private(set) var quitPending = false

    private var heldInstall: OnceReply<UpdateChoice>?
    private var holdTask: Task<Void, Never>?
    /// The installing-stage prompt that is on screen.
    private var openPrompt: ArmedReply?

    init(gate: InstallGate) { self.gate = gate }

    // MARK: Sparkle's calls

    /// Sparkle found an update. `show` puts it on screen and calls back
    /// with the user's choice; `reply` answers Sparkle.
    func updateFound(stage: UpdateStage,
                     show: (@escaping (UpdateChoice) -> Void) -> Void,
                     reply: @escaping (UpdateChoice) -> Void) {
        // A new session replaces whatever the last one left open.
        cancelHeldInstall()
        if phase == .holdingInstall { set(.idle) }
        if stage == .installing {
            let armed = ArmedReply(reply)
            openPrompt = armed
            set(.awaitingUser)
            show { [weak self] choice in self?.userChoseArmed(choice, armed) }
            return
        }
        let once = OnceReply(reply)
        show { [weak self] choice in self?.userChose(choice, once) }
    }

    /// Sparkle extracted the update and asks to install and relaunch.
    func readyToInstall(reply: @escaping (UpdateChoice) -> Void) {
        decide(ArmedReply(reply), reofferOnWait: .background)
    }

    /// Sparkle launched Autoupdate to extract the update.
    func extractionStarted() {
        // Autoupdate is armed from here on, whatever the flow thought.
        switch phase {
        case .idle, .downloading, .holdingInstall: set(.armed)
        default: break
        }
    }

    /// Sparkle ended the session (updater:didFinishUpdateCycleForUpdateCheck:error:).
    func sessionEnded() {
        cancelHeldInstall()
        openPrompt = nil
        holdReason = nil
        set(.idle)
        releaseQuit()
        reofferIfClear()
    }

    /// A reading taken elsewhere (the app's periodic refresh) said go.
    func claimsClear() {
        reofferIfClear()
    }

    /// Asks for an offer once the claims clear, such as after a held
    /// scheduled check.
    func requestReoffer(_ r: Reoffer) {
        if reoffer != .userInitiated { reoffer = r }
    }

    // MARK: Quit

    /// Whether Loupe.app may quit now. While Autoupdate may be armed, the
    /// quit waits for a fresh read, so it never installs on a cached go.
    func quitRequested() -> InstallGate.Quit {
        switch phase {
        case .idle, .downloading, .installSent:
            return .now
        case .holdingInstall:
            // Nothing is downloaded or armed yet.
            cancelHeldInstall()
            set(.idle)
            return .now
        case .awaitingUser:
            quitPending = true
            if let openPrompt { decide(openPrompt, reofferOnWait: .userInitiated) }
            return .hold(quitHold ?? "")
        case .armed, .deciding, .disarming:
            quitPending = true
            onChange()
            return .hold(quitHold ?? "")
        }
    }

    /// Cancel Quit. The session goes on as it was.
    func cancelQuit() {
        quitPending = false
        onChange()
    }

    /// What the menu says while a quit waits.
    var quitHold: String? {
        guard quitPending else { return nil }
        switch phase {
        case .disarming: return "cancelling the staged update"
        default: return holdReason ?? "reading device claims before the staged update installs"
        }
    }

    // MARK: Internals

    private func userChose(_ choice: UpdateChoice, _ once: OnceReply<UpdateChoice>) {
        guard once.isPending, heldInstall !== once else { return }
        guard choice == .install else {
            once(choice)
            return
        }
        heldInstall = once
        set(.holdingInstall)
        holdTask = Task { [weak self] in await self?.holdInstall(once) }
    }

    private func holdInstall(_ once: OnceReply<UpdateChoice>) async {
        while !Task.isCancelled {
            let g = await gate.refresh()
            guard !Task.isCancelled, phase == .holdingInstall, once.isPending else { return }
            switch g {
            case .go:
                heldInstall = nil
                holdTask = nil
                holdReason = nil
                set(.downloading)
                log("install may download: a fresh claims read is empty")
                once(.install)
                return
            case .wait(let why), .leave(let why):
                if holdReason != why {
                    holdReason = why
                    log("install held: \(why)")
                    onChange()
                }
                await sleep(pollInterval)
            }
        }
    }

    /// Ends a held Install with Dismiss, which is safe before the download
    /// starts and before Autoupdate runs.
    private func cancelHeldInstall() {
        holdTask?.cancel()
        holdTask = nil
        if let held = heldInstall {
            heldInstall = nil
            holdReason = nil
            held(.dismiss)
        }
    }

    private func userChoseArmed(_ choice: UpdateChoice, _ armed: ArmedReply) {
        switch choice {
        case .install:
            decide(armed, reofferOnWait: .userInitiated)
        case .skip:
            disarm(armed, reoffer: nil)
        case .dismiss:
            log("a dismissed staged update would install on the next quit, so it is skipped instead")
            disarm(armed, reoffer: nil)
        }
    }

    /// The final check: one fresh read, then Install or Skip.
    private func decide(_ armed: ArmedReply, reofferOnWait: Reoffer) {
        guard armed.isPending, phase != .deciding else { return }
        set(.deciding)
        Task { [weak self] in
            guard let self else { return }
            let g = await self.gate.refresh()
            guard armed.isPending else { return }
            switch g {
            case .go:
                self.openPrompt = nil
                self.holdReason = nil
                self.set(.installSent)
                self.log("installing: a fresh claims read is empty")
                armed.install()
                self.releaseQuit()
            case .wait(let why), .leave(let why):
                self.holdReason = why
                self.log("staged update cancelled, offered again once claims clear: \(why)")
                self.disarm(armed, reoffer: reofferOnWait)
            }
        }
    }

    private func disarm(_ armed: ArmedReply, reoffer r: Reoffer?) {
        openPrompt = nil
        if let r { requestReoffer(r) }
        set(.disarming)
        armed.skip()
    }

    private func releaseQuit() {
        guard quitPending, phase == .idle || phase == .installSent else { return }
        quitPending = false
        onChange()
        onQuitReleased()
    }

    private func reofferIfClear() {
        guard phase == .idle, let r = reoffer, gate.proceedBlocker() == nil else { return }
        reoffer = nil
        onReoffer(r)
    }

    private func set(_ p: Phase) {
        phase = p
        onChange()
    }
}
