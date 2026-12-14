import AppKit
import ServiceManagement
import os

private let log = Logger(subsystem: "dev.bmcreations.loupe.app", category: "app")

/// Loupe.app: a menu bar item that keeps loupe running as a login item,
/// shows what serves on port 18456, and updates itself. Only the copy in
/// /Applications or ~/Applications manages anything; any other copy shows
/// status only.
@main
@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate {
    static func main() {
        if ProcessInfo.processInfo.environment["LOUPE_APP_SELF_CHECK"] != nil {
            SelfCheck.run()
        }
        let app = NSApplication.shared
        let delegate = AppDelegate()
        app.delegate = delegate
        app.setActivationPolicy(.accessory)
        app.run()
    }

    private let paths = LoupePaths(home: FileManager.default.homeDirectoryForCurrentUser)
    private let bundle = Bundle.main
    private let defaults = UserDefaults.standard
    private lazy var client = ServerClient(paths: paths)
    private lazy var simcap = Simcap(paths: paths, bundle: bundle, defaults: defaults)
    private let installed = AppDelegate.isInstalledCopy(Bundle.main)

    private var statusItem: NSStatusItem!
    private let menu = NSMenu()
    private var updater: Updater?
    private var served: Served = .nobody
    private var claims: Claims?
    private var registerError: String?
    private var checkoutAgentHoldsLabel = false
    private var restartHold: String?
    private var simcapPhase: Simcap.Phase = .idle
    private var refreshTimer: Timer?
    private var restarts = RestartPlan()
    private var restartTask: Task<Void, Never>?
    /// Why a quit waits, for the menu.
    private var quitHold: String? { updater?.flow.quitHold }
    private var lastNudge: Date?

    /// defaults key: the InstallIdentity loupe was last restarted for.
    private static let restartedForInstallKey = "restartedForInstall"

    // MARK: Launch

    func applicationDidFinishLaunching(_ notification: Notification) {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        statusItem.button?.image = NSImage(systemSymbolName: "magnifyingglass.circle", accessibilityDescription: "Loupe")
        menu.delegate = self
        menu.autoenablesItems = false
        statusItem.menu = menu
        rebuildMenu()

        if installed {
            activate()
            let feed = bundle.object(forInfoDictionaryKey: "SUFeedURL") as? String
            let gate = InstallGate { [weak self] in
                guard let self else { return .wait("Loupe.app is quitting") }
                let s = await self.client.state()
                return UpdateHold.forInstall(served: s.served, claims: self.client.installClaims(s))
            }
            updater = Updater(feed: feed, gate: gate)
            updater?.onChange = { [weak self] in self?.rebuildMenu() }
            updater?.flow.onQuitReleased = { NSApp.reply(toApplicationShouldTerminate: true) }
            updater?.start()
            planRestarts()
        } else {
            log.notice("not an installed copy, or a preview: leaving the login item, updates and simcap alone")
        }
        Task { await refresh() }
        refreshTimer = Timer.scheduledTimer(withTimeInterval: 15, repeats: true) { [weak self] _ in
            Task { @MainActor in await self?.refresh() }
        }
    }

    /// Opening Loupe.app is how loupe gets started: register the login
    /// item, or start its job when it is registered but nothing serves.
    /// Handset opens Loupe.app when nothing answers on the port, so this
    /// also runs when the app is opened again while it runs.
    private func activate() {
        switch LoginItem.status {
        case .enabled:
            nudgeIfNothingServes()
        case .requiresApproval:
            break // the menu offers "Allow in Login Items…"
        default:
            Task {
                let failure = await LoginItem.register()
                registerError = failure?.message
                if let failure { log.error("register failed: \(failure.code, privacy: .public)") }
                rebuildMenu()
            }
        }
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if installed { activate() }
        return false
    }

    /// Starts the login item's job when nothing listens on the port: after
    /// another loupe let go of it, the agent that deferred to it has exited
    /// and launchd won't start it again by itself. A loupe that holds the
    /// port is never touched.
    private func nudgeIfNothingServes() {
        guard installed, LoginItem.status == .enabled, portTaken(LoupePaths.port) == nil else { return }
        if let lastNudge, Date().timeIntervalSince(lastNudge) < 60 { return }
        lastNudge = Date()
        Task {
            do { try await LoginItem.kickstart(restart: false) } catch { log.error("start failed: \(AppLog.failure(error), privacy: .public)") }
        }
    }

    /// The copy that may change the login item, update itself and build
    /// simcap: a Release build in /Applications or ~/Applications with its
    /// helpers, not run with LOUPE_APP_PREVIEW. A Debug or dev build must
    /// not touch state the installed app owns.
    static func isInstalledCopy(_ bundle: Bundle) -> Bool {
        #if DEBUG
        return false
        #else
        if ProcessInfo.processInfo.environment["LOUPE_APP_PREVIEW"] != nil { return false }
        let url = bundle.bundleURL.resolvingSymlinksInPath()
        let home = FileManager.default.homeDirectoryForCurrentUser.resolvingSymlinksInPath().path
        guard InstallLocation.isInstalled(bundlePath: url.path, home: home) else { return false }
        let helpers = url.appendingPathComponent("Contents/Helpers")
        return ["loupe", "loupe-agent"].allSatisfy {
            FileManager.default.isExecutableFile(atPath: helpers.appendingPathComponent($0).path)
        }
        #endif
    }

    // MARK: Restarts

    private var installIdentity: String? {
        let version = (bundle.object(forInfoDictionaryKey: "CFBundleVersion") as? String) ?? ""
        return InstallIdentity.of(bundleVersion: version, helper: bundle.bundleURL.appendingPathComponent("Contents/Helpers/loupe"))
    }

    /// At launch: restart loupe once if this copy of Loupe.app replaced the
    /// one its loupe started from, and build simcap if it needs it. Both
    /// end in one restart, after the build. The Handset migration runs
    /// first, so a simcap it brings over is kept rather than built over;
    /// the agent runs the same one-time migration under the same lock when
    /// launchd starts it, which can be later than this. While the migration
    /// hasn't settled simcap, no build runs.
    private func planRestarts() {
        let current = installIdentity
        let recorded = defaults.string(forKey: Self.restartedForInstallKey)
        if recorded == nil, let current {
            defaults.set(current, forKey: Self.restartedForInstallKey)
        } else if InstallIdentity.changed(recorded: recorded, current: current) {
            log.notice("Loupe.app was replaced since loupe last started: restarting it once no device is claimed")
            restarts.request(.update, at: Date())
        }
        restarts.building = true
        let paths = paths
        Task {
            let migration = await Task.detached { Migration.runOnce(paths: paths) }.value
            log.notice("\(Migration.logLine(migration), privacy: .public)")
            switch simcap.decision(after: migration) {
            case .build(let why):
                await buildSimcap(why)
                return
            case .adopt:
                simcap.adopt()
                log.notice("simcap: kept the build in place")
            case .waitForMigration:
                // Building now would make a simcap the next migration keeps
                // over Handset's; the next launch decides again.
                log.notice("simcap: waiting for the Handset migration")
            case .none:
                break
            }
            restarts.building = false
            runRestarts()
        }
    }

    private func buildSimcap(_ why: SimcapDecision.Reason) async {
        log.notice("building simcap: \(why.rawValue, privacy: .public)")
        simcapPhase = .building
        rebuildMenu()
        simcapPhase = await simcap.build()
        restarts.building = false
        switch simcapPhase {
        case .idle:
            log.notice("simcap built")
            // loupe reads -simcap at start.
            restarts.request(.simcap, at: Date())
        case .failed(let failure):
            log.error("simcap build failed: \(failure.code, privacy: .public)")
        case .building:
            break
        }
        rebuildMenu()
        runRestarts()
    }

    /// Works through the pending restarts in one task: waits for the gate,
    /// restarts once for all of them, then watches until a new process of
    /// this bundle's helper serves before calling them done.
    private func runRestarts() {
        guard restartTask == nil else { return }
        restartTask = Task {
            defer { restartTask = nil }
            while restarts.hasWork, !restarts.building {
                let s = await client.state()
                let job = await LoginItem.ownJob()
                let step = restarts.step(gate: UpdateHold.forOwnRestart(served: s.served, claims: s.claims), job: job, now: Date())
                if let line = AppLog.restart(step) { log.notice("\(line, privacy: .public)") }
                switch step {
                case .idle, .waitForBuild:
                    return
                case .wait(let why):
                    let text = RestartPlan.holdText(why)
                    if restartHold != text {
                        log.notice("restart held: \(AppLog.holdCode(why, served: s.served, claims: s.claims), privacy: .public)")
                    }
                    restartHold = text
                    rebuildMenu()
                    try? await Task.sleep(nanoseconds: 30_000_000_000)
                case .verify:
                    try? await Task.sleep(nanoseconds: 3_000_000_000)
                case .confirmed(let reasons), .settled(let reasons), .drop(let reasons, _):
                    if reasons.contains(.update) { recordInstallHandled() }
                    restartHold = nil
                    await refresh()
                case .giveUp:
                    // Not recorded: the next launch owes the restart again.
                    restartHold = nil
                    rebuildMenu()
                case .restart(_, let pid):
                    restartHold = nil
                    rebuildMenu()
                    do {
                        try await LoginItem.kickstart(restart: true, expecting: pid)
                    } catch {
                        log.error("restart failed: \(AppLog.failure(error), privacy: .public)")
                        // The job couldn't be read before launchctl ran:
                        // owed again without spending an attempt.
                        if case LoginItem.KickError.unknown = error {
                            restarts.kickNotSent()
                        } else {
                            restarts.kickFailed()
                        }
                        try? await Task.sleep(nanoseconds: 30_000_000_000)
                    }
                }
            }
        }
    }

    private func recordInstallHandled() {
        if let id = installIdentity { defaults.set(id, forKey: Self.restartedForInstallKey) }
    }

    // MARK: Quit

    /// While Autoupdate may be armed, any quit installs the staged update,
    /// so the quit waits for UpdateFlow's fresh claims read, whatever asked
    /// to quit. The menu says why and offers Cancel Quit.
    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        guard let updater else { return .terminateNow }
        switch updater.flow.quitRequested() {
        case .now:
            return .terminateNow
        case .hold(let why):
            log.notice("quit held, an update is staged: \(why, privacy: .public)")
            rebuildMenu()
            return .terminateLater
        }
    }

    @objc private func cancelQuit() {
        updater?.flow.cancelQuit()
        NSApp.reply(toApplicationShouldTerminate: false)
        rebuildMenu()
    }

    // MARK: Menu

    func menuWillOpen(_ menu: NSMenu) {
        Task { await refresh() }
    }

    private func refresh() async {
        let s = await client.state()
        served = s.served
        claims = s.claims
        updater?.gateRead(UpdateHold.forInstall(served: s.served, claims: client.installClaims(s)))
        if installed {
            checkoutAgentHoldsLabel = await Task.detached { LoginItem.checkoutAgentHoldsLabel() }.value
            if served == .nobody, !checkoutAgentHoldsLabel { nudgeIfNothingServes() }
        }
        rebuildMenu()
    }

    private var menuState: MenuState {
        var simcapLine: String?
        switch simcapPhase {
        case .idle: break
        case .building: simcapLine = "Building simcap…"
        case .failed(let failure): simcapLine = failure.menuText
        }
        return MenuState(
            appVersion: (bundle.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String) ?? "?",
            served: served, claims: claims,
            updateHold: updater?.holdReason, quitHold: quitHold, restartHold: restartHold,
            simcapLine: simcapLine, installed: installed,
            loginItemProblem: installed && checkoutAgentHoldsLabel ? LoginItem.conflictMessage : registerError,
            loginItemNeedsApproval: installed && LoginItem.status == .requiresApproval,
            canCheckForUpdates: updater?.canCheck ?? false)
    }

    private func rebuildMenu() {
        Self.render(MenuContent.items(menuState), into: menu, target: self)
    }

    /// Fills `menu` from `items`. The self-check renders through this too.
    static func render(_ items: [MenuItem], into menu: NSMenu, target: AnyObject?) {
        menu.removeAllItems()
        for item in items {
            switch item.kind {
            case .separator:
                menu.addItem(.separator())
            case .info:
                let m = NSMenuItem(title: item.title, action: nil, keyEquivalent: "")
                m.isEnabled = false
                menu.addItem(m)
            case .action(let action):
                let m = NSMenuItem(title: item.title, action: selector(action), keyEquivalent: item.key)
                m.target = action == .quit ? NSApp : target
                m.isEnabled = item.enabled
                menu.addItem(m)
            }
        }
    }

    static func selector(_ action: MenuAction) -> Selector {
        switch action {
        case .allowLoginItems: return #selector(openLoginItems)
        case .checkForUpdates: return #selector(checkForUpdates)
        case .cancelQuit: return #selector(cancelQuit)
        case .openLog: return #selector(openLog)
        case .quit: return #selector(NSApplication.terminate(_:))
        }
    }

    @objc private func openLoginItems() { SMAppService.openSystemSettingsLoginItems() }

    @objc private func checkForUpdates() { updater?.checkForUpdates() }

    @objc private func openLog() {
        let fm = FileManager.default
        NSWorkspace.shared.open(fm.fileExists(atPath: paths.log.path) ? paths.log : paths.logs)
    }
}
