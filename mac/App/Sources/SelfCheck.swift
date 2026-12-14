import AppKit
import ObjectiveC
import Sparkle

/// `LOUPE_APP_SELF_CHECK=1 Loupe.app/Contents/MacOS/Loupe` prints the menu
/// in each state through the real NSMenu, and drives the real Updater's
/// Sparkle delegate and gated user driver against a stubbed gate and a
/// fake inner driver, and the real ServerClient against a stand-in token
/// and transport. It reads no server, token or launchd job, starts no updater and installs nothing, and it refuses to
/// run in an installed copy. Exits 0 when every check passes.
@MainActor
enum SelfCheck {
    private static var failures = 0

    static func run() -> Never {
        let app = NSApplication.shared
        app.setActivationPolicy(.prohibited)
        if AppDelegate.isInstalledCopy(Bundle.main) {
            print("FAIL self-check refuses to run in an installed copy")
            exit(2)
        }
        menus()
        updater()
        claims()
        print(failures == 0 ? "SELF-CHECK PASS" : "SELF-CHECK FAIL: \(failures)")
        exit(failures == 0 ? 0 : 1)
    }

    private static func check(_ ok: Bool, _ what: String) {
        print("\(ok ? "PASS" : "FAIL") \(what)")
        if !ok { failures += 1 }
    }

    // MARK: Menu

    private static func menus() {
        let app = VersionInfo(version: "0.12.0", protocolVersion: 1, minProtocol: 1, capabilities: nil, distribution: "app")
        let brew = VersionInfo(version: "0.11.2", protocolVersion: 1, minProtocol: 1, capabilities: nil, distribution: "brew")
        let base = MenuState(appVersion: "0.12.0", served: .nobody, claims: nil, updateHold: nil, quitHold: nil,
                             restartHold: nil, simcapLine: nil, installed: true, loginItemProblem: nil,
                             loginItemNeedsApproval: false, canCheckForUpdates: true)
        var scenarios: [(String, MenuState)] = []
        scenarios.append(("nothing serves", base))
        var s = base; s.served = .loupe(app); s.claims = .count(2); s.updateHold = "2 device claims are held"
        scenarios.append(("Loupe.app's loupe, 2 claims, update held", s))
        s = base; s.served = .loupe(brew); s.claims = .count(0); s.loginItemNeedsApproval = true
        scenarios.append(("Homebrew's loupe, login item needs approval", s))
        s = base; s.served = .unauthorized; s.claims = .unauthorized
        s.quitHold = "loupe refused the cached token, so its device claims can't be read"
        scenarios.append(("token refused, quit held with an update staged", s))
        s = base; s.served = .loupe(app); s.claims = .count(1); s.restartHold = "1 device claim is held"; s.simcapLine = "Building simcap…"
        scenarios.append(("restart held during a simcap build", s))
        s = base; s.installed = false; s.canCheckForUpdates = false
        scenarios.append(("preview copy", s))

        let menu = NSMenu()
        menu.autoenablesItems = false
        let target = NSObject()
        for (name, state) in scenarios {
            AppDelegate.render(MenuContent.items(state), into: menu, target: target)
            print("menu: \(name)")
            for item in menu.items {
                if item.isSeparatorItem { print("  ----"); continue }
                let action = item.action.map { " -> \(NSStringFromSelector($0))" } ?? ""
                print("  [\(item.isEnabled ? "on " : "off")] \(item.title)\(action)")
            }
        }
        AppDelegate.render(MenuContent.items(scenarios[3].1), into: menu, target: target)
        let cancel = menu.items.first { $0.title == "Cancel Quit" }
        check(cancel?.action == NSSelectorFromString("cancelQuit"), "Cancel Quit is offered while a quit waits")
        let quit = menu.items.first { $0.keyEquivalent == "q" }
        check(quit?.target === NSApp && quit?.action == #selector(NSApplication.terminate(_:)), "Quit goes to NSApp.terminate")
        check(menu.items.contains { $0.title.hasPrefix("Quit waits: ") }, "the menu says why the quit waits")
    }

    // MARK: Updater

    private static func updater() {
        var answer: Gate = .wait("1 device claim is held")
        var reads = 0
        let gate = InstallGate { reads += 1; return answer }
        check(Updater(feed: "", gate: gate) == nil, "no feed URL, no updater")
        if let standard = Updater(feed: "https://invalid.example/appcast.xml", gate: gate) {
            check(standard.driver.inner is SPUStandardUserDriver, "the gated driver wraps SPUStandardUserDriver")
        }
        let inner = FakeDriver()
        guard let updater = Updater(feed: "https://invalid.example/appcast.xml", gate: gate, inner: inner) else {
            check(false, "Updater exists with a feed URL")
            return
        }
        let flow = updater.flow
        let driver = updater.driver!
        flow.pollInterval = 50_000_000
        var released = 0
        var reoffers: [UpdateFlow.Reoffer] = []
        flow.onQuitReleased = { released += 1 }
        flow.onReoffer = { reoffers.append($0) }

        for name in ["updater:shouldProceedWithUpdate:updateCheck:error:",
                     "updater:didFinishUpdateCycleForUpdateCheck:error:"] {
            check(updater.responds(to: NSSelectorFromString(name)), "Updater answers \(name)")
        }
        for name in ["updater:shouldPostponeRelaunchForUpdate:untilInvokingBlock:",
                     "updater:shouldPostponeRelaunchForUpdate:untilInvokingBlock:withProceed:"] {
            check(!updater.responds(to: NSSelectorFromString(name)), "Updater leaves out \(name), so Sparkle never postpones a relaunch")
        }
        let sparkle = updater.sparkle!
        for (ivar, object, what) in [("_delegate", updater as AnyObject, "delegate is this Updater"),
                                     ("_userDriver", driver as AnyObject, "user driver is the gated driver")] {
            if let i = class_getInstanceVariable(SPUUpdater.self, ivar) {
                check(object_getIvar(sparkle, i) as AnyObject? === object, "SPUUpdater's \(what)")
            } else {
                check(false, "SPUUpdater has a \(ivar) ivar to check")
            }
        }
        for name in FakeDriver.selectors {
            check(driver.responds(to: NSSelectorFromString(name)), "the gated driver answers \(name)")
        }

        // Offering: shouldProceed answers from the last reading.
        let item = SUAppcastItem.empty()
        check(throwsError { try updater.updater(sparkle, shouldProceedWithUpdate: item, updateCheck: .updates) },
              "no reading yet: the update isn't offered")
        updater.gateRead(answer)
        check(throwsError { try updater.updater(sparkle, shouldProceedWithUpdate: item, updateCheck: .updatesInBackground) },
              "claims held: the update isn't offered")
        check(updater.holdReason == "1 device claim is held", "the menu gets the reason the offer waits")
        updater.gateRead(.go("no device claims"))
        check(reoffers == [.background], "a held scheduled check is offered again once the claims clear")
        check(!throwsError { try updater.updater(sparkle, shouldProceedWithUpdate: item, updateCheck: .updates) },
              "no claims: the update is offered")

        // Install at the alert: an agent claimed a device after the offer.
        answer = .wait("1 device claim is held")
        var click: ((UpdateChoice) -> Void)?
        var replies: [SPUUserUpdateChoice] = []
        driver.updateFound(stage: .notDownloaded, show: { click = $0 }, reply: { replies.append($0) })
        click?(.install)
        spin(0.3)
        check(replies.isEmpty, "Install waits while a claim is held, though the last reading said go")
        check(updater.holdReason == "1 device claim is held", "the menu says why the install waits")
        answer = .go("no device claims")
        spin(0.3)
        click?(.install)
        spin(0.1)
        check(replies == [.install], "Install goes on one fresh empty read, and is answered once")

        // Ordinary quit with an armed update and a cached go.
        driver.showDownloadDidStartExtractingUpdate()
        check(inner.calls.contains("showDownloadDidStartExtractingUpdate"), "extraction progress still reaches the standard UI")
        updater.gateRead(.go("no device claims"))
        answer = .wait("2 device claims are held")
        reads = 0
        check(flow.quitRequested() != .now, "a quit while Autoupdate is armed waits, whatever the cached reading says")
        var ready: [SPUUserUpdateChoice] = []
        driver.showReady { ready.append($0) }
        spin(0.3)
        check(reads == 1, "the install decision reads the claims fresh")
        check(ready == [.skip], "a claim taken during the download: Skip, which disarms Autoupdate")
        check(!inner.calls.contains("showReadyToInstallAndRelaunch:"), "the second Install and Relaunch click is never offered")
        check(released == 0 && flow.quitHold == "cancelling the staged update", "the quit waits for Sparkle to cancel")
        updater.updater(sparkle, didFinishUpdateCycleFor: .updates, error: nil)
        check(released == 1, "the quit goes once the session ends")
        check(flow.quitRequested() == .now, "with nothing armed, a quit goes")
        updater.gateRead(.go("no device claims"))
        check(reoffers == [.background, .background], "the cancelled update is offered again once the claims clear")

        // The staged-update alert never answers Dismiss.
        replies = []
        driver.updateFound(stage: .installing, show: { click = $0 }, reply: { replies.append($0) })
        click?(.dismiss)
        click?(.install)
        spin(0.1)
        check(replies == [.skip], "Dismiss on a staged update becomes Skip, answered once")
        updater.updater(sparkle, didFinishUpdateCycleFor: .updates, error: nil)
        replies = []
        answer = .go("no device claims")
        driver.updateFound(stage: .installing, show: { click = $0 }, reply: { replies.append($0) })
        click?(.install)
        spin(0.2)
        check(replies == [.install] && flow.quitRequested() == .now, "Install on a staged update goes on a fresh go, and Sparkle's own quit isn't held")
        updater.updater(sparkle, didFinishUpdateCycleFor: .updates, error: nil)

        // A held install ends with one Dismiss when the session ends.
        answer = .wait("1 device claim is held")
        replies = []
        driver.updateFound(stage: .downloaded, show: { click = $0 }, reply: { replies.append($0) })
        click?(.install)
        spin(0.1)
        updater.updater(sparkle, didFinishUpdateCycleFor: .updates, error: nil)
        answer = .go("no device claims")
        spin(0.2)
        check(replies == [.dismiss], "a held install cancelled by the session gets one Dismiss")

        // Everything else passes straight through.
        inner.calls = []
        driver.showDownloadInitiated(cancellation: {})
        driver.showExtractionReceivedProgress(0.5)
        driver.showUpdateInFocus()
        driver.dismissUpdateInstallation()
        check(inner.calls == ["showDownloadInitiatedWithCancellation:", "showExtractionReceivedProgress:",
                              "showUpdateInFocus", "dismissUpdateInstallation"],
              "the standard UI gets the calls the gate doesn't own")
    }

    // MARK: Claims

    /// The real ServerClient: GET /api/claims goes out only with the token
    /// read before it, so a token written while an unauthenticated answer
    /// is on its way opens neither gate.
    private static func claims() {
        final class Fake {
            var token: String?
            var sent: [(path: String, bearer: String?)] = []
            var versions = 0
            var flip = true
        }
        let fake = Fake()
        let client = ServerClient(paths: LoupePaths(home: URL(fileURLWithPath: "/var/empty")),
                                  token: { fake.token }, transport: { request in
            let path = request.url?.path ?? ""
            fake.sent.append((path, request.value(forHTTPHeaderField: "Authorization")))
            // The second GET /api/version is state()'s own, after it read
            // the token: the token file appears while the read goes on.
            if path == "/api/version" { fake.versions += 1 }
            if fake.flip, fake.versions == 2 { fake.token = "self-check" }
            let body = path == "/api/version" ? #"{"version":"0.12.0","protocol":1,"minProtocol":1,"distribution":"app"}"# : "[]"
            return .success((200, Data(body.utf8)))
        })
        func read() -> (served: Served, claims: Claims?)? {
            var result: (served: Served, claims: Claims?)?
            Task { result = await client.state() }
            spin(0.2)
            return result
        }

        guard let late = read() else { return check(false, "ServerClient answered") }
        fake.flip = false
        check(fake.token != nil, "the token appeared during the read")
        check(!fake.sent.contains { $0.path == "/api/claims" }, "no token: GET /api/claims isn't sent")
        check(fake.sent.allSatisfy { $0.bearer == nil }, "no token: no request carries one")
        if case .wait = UpdateHold.forOwnRestart(served: late.served, claims: late.claims) {
            check(true, "no token: the restart gate holds")
        } else {
            check(false, "no token: the restart gate holds")
        }
        if case .wait = UpdateHold.forInstall(served: late.served, claims: client.installClaims(late)) {
            check(true, "token written after the read: the install gate still holds")
        } else {
            check(false, "token written after the read: the install gate still holds")
        }

        fake.sent = []
        guard let read2 = read() else { return check(false, "ServerClient answered") }
        check(fake.sent.contains { $0.path == "/api/claims" && $0.bearer == "Bearer self-check" },
              "with a token: GET /api/claims carries it")
        check(UpdateHold.forOwnRestart(served: read2.served, claims: read2.claims) == .go("no device claims")
                && UpdateHold.forInstall(served: read2.served, claims: client.installClaims(read2)) == .go("no device claims"),
              "with a token and no claims: both gates go")
    }

    private static func throwsError(_ body: () throws -> Void) -> Bool {
        do { try body(); return false } catch { return true }
    }

    /// Lets the main actor's tasks run.
    private static func spin(_ seconds: TimeInterval) {
        let end = Date().addingTimeInterval(seconds)
        while Date() < end { RunLoop.main.run(until: Date().addingTimeInterval(0.01)) }
    }
}

/// Stands in for SPUStandardUserDriver and records what reaches it.
@MainActor
private final class FakeDriver: NSObject, SPUUserDriver {
    static let selectors = [
        "showUpdatePermissionRequest:reply:", "showUserInitiatedUpdateCheckWithCancellation:",
        "showUpdateFoundWithAppcastItem:state:reply:", "showUpdateReleaseNotesWithDownloadData:",
        "showUpdateReleaseNotesFailedToDownloadWithError:", "showUpdateNotFoundWithError:acknowledgement:",
        "showUpdaterError:acknowledgement:", "showDownloadInitiatedWithCancellation:",
        "showDownloadDidReceiveExpectedContentLength:", "showDownloadDidReceiveDataOfLength:",
        "showDownloadDidStartExtractingUpdate", "showExtractionReceivedProgress:",
        "showReadyToInstallAndRelaunch:", "showInstallingUpdateWithApplicationTerminated:retryTerminatingApplication:",
        "showUpdateInstalledAndRelaunched:acknowledgement:", "dismissUpdateInstallation", "showUpdateInFocus",
    ]
    var calls: [String] = []

    func show(_ request: SPUUpdatePermissionRequest,
                                     reply: @escaping (SUUpdatePermissionResponse) -> Void) { calls.append("showUpdatePermissionRequest:reply:") }
    func showUserInitiatedUpdateCheck(cancellation: @escaping () -> Void) { calls.append("showUserInitiatedUpdateCheckWithCancellation:") }
    func showUpdateFound(with appcastItem: SUAppcastItem, state: SPUUserUpdateState,
                         reply: @escaping (SPUUserUpdateChoice) -> Void) { calls.append("showUpdateFoundWithAppcastItem:state:reply:") }
    func showUpdateReleaseNotes(with downloadData: SPUDownloadData) { calls.append("showUpdateReleaseNotesWithDownloadData:") }
    func showUpdateReleaseNotesFailedToDownloadWithError(_ error: any Error) { calls.append("showUpdateReleaseNotesFailedToDownloadWithError:") }
    func showUpdateNotFoundWithError(_ error: any Error, acknowledgement: @escaping () -> Void) { calls.append("showUpdateNotFoundWithError:acknowledgement:") }
    func showUpdaterError(_ error: any Error, acknowledgement: @escaping () -> Void) { calls.append("showUpdaterError:acknowledgement:") }
    func showDownloadInitiated(cancellation: @escaping () -> Void) { calls.append("showDownloadInitiatedWithCancellation:") }
    func showDownloadDidReceiveExpectedContentLength(_ expectedContentLength: UInt64) { calls.append("showDownloadDidReceiveExpectedContentLength:") }
    func showDownloadDidReceiveData(ofLength length: UInt64) { calls.append("showDownloadDidReceiveDataOfLength:") }
    func showDownloadDidStartExtractingUpdate() { calls.append("showDownloadDidStartExtractingUpdate") }
    func showExtractionReceivedProgress(_ progress: Double) { calls.append("showExtractionReceivedProgress:") }
    func showReady(toInstallAndRelaunch reply: @escaping (SPUUserUpdateChoice) -> Void) { calls.append("showReadyToInstallAndRelaunch:") }
    func showInstallingUpdate(withApplicationTerminated applicationTerminated: Bool,
                              retryTerminatingApplication: @escaping () -> Void) { calls.append("showInstallingUpdateWithApplicationTerminated:retryTerminatingApplication:") }
    func showUpdateInstalledAndRelaunched(_ relaunched: Bool, acknowledgement: @escaping () -> Void) { calls.append("showUpdateInstalledAndRelaunched:acknowledgement:") }
    func dismissUpdateInstallation() { calls.append("dismissUpdateInstallation") }
    func showUpdateInFocus() { calls.append("showUpdateInFocus") }
}
