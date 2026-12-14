import XCTest
@testable import LoupeKit

/// UpdateFlow against a fake claims reader and a fake inner user driver
/// (the `show` closure stands in for SPUStandardUserDriver's alert).
@MainActor
final class UpdateFlowTests: XCTestCase {
    final class Clock { var t = Date(timeIntervalSince1970: 1_000_000) }

    /// The claims reader: answers `next` (or `answer` when `next` is empty)
    /// and counts the reads.
    final class Claims {
        var answer: Gate = .wait("1 device claim is held")
        var next: [Gate] = []
        var reads = 0
        func read() -> Gate {
            reads += 1
            return next.isEmpty ? answer : next.removeFirst()
        }
    }

    /// One prompt the fake inner driver put on screen.
    final class Prompt {
        var click: ((UpdateChoice) -> Void)?
        var replies: [UpdateChoice] = []
    }

    let clock = Clock()
    let claims = Claims()
    var flow: UpdateFlow!
    var released = 0
    var reoffers: [UpdateFlow.Reoffer] = []

    override func setUp() async throws {
        let claims = self.claims
        let gate = InstallGate(maxAge: 30, now: { [clock] in clock.t }) { claims.read() }
        flow = UpdateFlow(gate: gate)
        flow.sleep = { _ in await Task.yield() }
        flow.onQuitReleased = { [unowned self] in released += 1 }
        flow.onReoffer = { [unowned self] in reoffers.append($0) }
    }

    /// Lets the flow's tasks run.
    func settle() async {
        for _ in 0..<50 { await Task.yield() }
    }

    func found(_ stage: UpdateStage) -> Prompt {
        let p = Prompt()
        flow.updateFound(stage: stage, show: { p.click = $0 }, reply: { p.replies.append($0) })
        return p
    }

    func ready() -> Prompt {
        let p = Prompt()
        flow.readyToInstall(reply: { p.replies.append($0) })
        return p
    }

    /// Install picked and let through, so the update is downloading.
    func downloading() async -> Prompt {
        claims.answer = .go("no device claims")
        let p = found(.notDownloaded)
        p.click?(.install)
        await settle()
        XCTAssertEqual(p.replies, [.install])
        XCTAssertEqual(flow.phase, .downloading)
        claims.reads = 0
        return p
    }

    // MARK: Install before the download

    func testInstallWaitsForAFreshEmptyRead() async {
        let p = found(.notDownloaded)
        p.click?(.install)
        await settle()
        XCTAssertEqual(p.replies, [], "no download while a claim is held")
        XCTAssertEqual(flow.phase, .holdingInstall)
        XCTAssertEqual(flow.holdReason, "1 device claim is held")
        XCTAssertGreaterThan(claims.reads, 1, "the held install keeps reading")

        claims.answer = .go("no device claims")
        await settle()
        XCTAssertEqual(p.replies, [.install])
        XCTAssertEqual(flow.phase, .downloading)
        XCTAssertNil(flow.holdReason)
    }

    func testAClaimTakenAfterTheAlertHoldsTheDownload() async {
        // The offer went out on a go; an agent claims a device before the click.
        flow.gate.record(.go("no device claims"))
        let p = found(.downloaded)
        claims.answer = .wait("1 device claim is held")
        p.click?(.install)
        await settle()
        XCTAssertEqual(p.replies, [], "the recorded go is not trusted")
        XCTAssertGreaterThan(claims.reads, 0)
    }

    func testALoupeStartingBetweenReadsNeverGoes() async {
        let app = VersionInfo(version: "0.12.0", protocolVersion: 1, minProtocol: 1, capabilities: nil, distribution: "app")
        claims.next = [UpdateHold.forInstall(served: .nobody, claims: nil),
                       UpdateHold.forInstall(served: .loupe(app), claims: .failed("no cached token")),
                       UpdateHold.forInstall(served: .loupe(app), claims: .count(1))]
        claims.answer = .wait("parked")
        let p = found(.notDownloaded)
        p.click?(.install)
        await settle()
        XCTAssertEqual(p.replies, [])
        XCTAssertGreaterThanOrEqual(claims.reads, 3)

        claims.answer = UpdateHold.forInstall(served: .loupe(app), claims: .count(0))
        await settle()
        XCTAssertEqual(p.replies, [.install], "only an authenticated empty list lets it go")
    }

    func testSkipAndDismissPassThroughBeforeStaging() {
        let skip = found(.notDownloaded)
        skip.click?(.skip)
        let later = found(.downloaded)
        later.click?(.dismiss)
        XCTAssertEqual(skip.replies, [.skip])
        XCTAssertEqual(later.replies, [.dismiss])
        XCTAssertEqual(claims.reads, 0)
    }

    // MARK: Install and relaunch

    func testReadyInstallsOnAFreshGo() async {
        _ = await downloading()
        flow.extractionStarted()
        XCTAssertEqual(flow.phase, .armed)
        let r = ready()
        await settle()
        XCTAssertEqual(r.replies, [.install])
        XCTAssertEqual(claims.reads, 1, "one fresh read at install time")
        XCTAssertEqual(flow.phase, .installSent)
    }

    func testAClaimTakenDuringTheDownloadSkipsAtReady() async {
        _ = await downloading()
        claims.answer = .wait("2 device claims are held")
        flow.extractionStarted()
        let r = ready()
        await settle()
        XCTAssertEqual(r.replies, [.skip], "Skip disarms Autoupdate at once")
        XCTAssertEqual(flow.phase, .disarming)
        XCTAssertEqual(flow.reoffer, .background)

        flow.sessionEnded()
        XCTAssertEqual(reoffers, [], "not offered again while the claims are held")
        flow.gate.record(.go("no device claims"))
        flow.claimsClear()
        XCTAssertEqual(reoffers, [.background])
        flow.claimsClear()
        XCTAssertEqual(reoffers, [.background], "offered once")
    }

    // MARK: An update Autoupdate already holds

    func testStagedPromptNeverAnswersDismiss() async {
        let p = found(.installing)
        XCTAssertEqual(flow.phase, .awaitingUser)
        p.click?(.dismiss)
        await settle()
        XCTAssertEqual(p.replies, [.skip])
        XCTAssertNil(flow.reoffer, "the user asked not to install now")
    }

    func testStagedPromptInstallsOnlyOnAFreshGo() async {
        claims.answer = .wait("1 device claim is held")
        let held = found(.installing)
        held.click?(.install)
        await settle()
        XCTAssertEqual(held.replies, [.skip])
        XCTAssertEqual(flow.reoffer, .userInitiated, "only a user-initiated check clears the skip record")
        flow.sessionEnded()

        claims.answer = .go("no device claims")
        let clear = found(.installing)
        clear.click?(.install)
        await settle()
        XCTAssertEqual(clear.replies, [.install])
    }

    // MARK: Exactly one reply

    func testEachPromptGetsExactlyOneReply() async {
        let p = found(.notDownloaded)
        p.click?(.install)
        p.click?(.install)
        await settle()
        flow.sessionEnded()
        XCTAssertEqual(p.replies, [.dismiss], "a held install ends with one Dismiss")
        claims.answer = .go("no device claims")
        await settle()
        XCTAssertEqual(p.replies, [.dismiss], "and nothing after it")

        let staged = found(.installing)
        staged.click?(.install)
        await settle()
        staged.click?(.skip)
        staged.click?(.dismiss)
        await settle()
        XCTAssertEqual(staged.replies, [.install])

        let r = ready()
        await settle()
        flow.sessionEnded()
        XCTAssertEqual(r.replies.count, 1)
    }

    func testASecondInstallClickLeavesTheFlowAsItWas() async {
        let p = await downloading()
        p.click?(.install)
        await settle()
        XCTAssertEqual(flow.phase, .downloading)
        flow.extractionStarted()
        guard case .hold = flow.quitRequested() else { return XCTFail("an armed quit must wait") }
        XCTAssertEqual(p.replies, [.install])
    }

    func testOnceReplyDropsASecondAnswer() {
        var got: [Int] = []
        let once = OnceReply<Int> { got.append($0) }
        XCTAssertTrue(once(1))
        XCTAssertFalse(once(2))
        XCTAssertEqual(got, [1])
        XCTAssertFalse(once.isPending)
    }

    // MARK: Quit

    func testQuitWithNothingArmedGoes() async {
        XCTAssertEqual(flow.quitRequested(), .now)
        _ = await downloading()
        XCTAssertEqual(flow.quitRequested(), .now, "Autoupdate isn't running during the download")
    }

    func testQuitWhileTheInstallIsHeldDismissesItAndGoes() async {
        let p = found(.notDownloaded)
        p.click?(.install)
        await settle()
        XCTAssertEqual(flow.quitRequested(), .now)
        XCTAssertEqual(p.replies, [.dismiss])
        claims.answer = .go("no device claims")
        await settle()
        XCTAssertEqual(p.replies, [.dismiss])
    }

    /// Review finding 1: an ordinary quit with an armed update and an old go
    /// waits for a fresh read instead of installing.
    func testQuitWhileArmedNeverTrustsACachedGo() async {
        _ = await downloading()
        flow.gate.record(.go("no device claims"))
        clock.t += 3600 // the Mac slept
        claims.answer = .wait("1 device claim is held")
        flow.extractionStarted()
        guard case .hold = flow.quitRequested() else { return XCTFail("an armed quit must wait") }
        XCTAssertEqual(released, 0)

        let r = ready()
        await settle()
        XCTAssertEqual(r.replies, [.skip])
        XCTAssertEqual(released, 0, "held until Sparkle finishes cancelling")
        XCTAssertEqual(flow.quitHold, "cancelling the staged update")
        flow.sessionEnded()
        XCTAssertEqual(released, 1)
        XCTAssertEqual(flow.quitRequested(), .now)
    }

    /// The same with a recent go: still one fresh read before the quit goes.
    func testQuitWithAStagedPromptReadsFreshAndSkips() async {
        flow.gate.record(.go("no device claims"))
        claims.answer = .wait("1 device claim is held")
        let p = found(.installing)
        guard case .hold = flow.quitRequested() else { return XCTFail("an armed quit must wait") }
        await settle()
        XCTAssertEqual(claims.reads, 1)
        XCTAssertEqual(p.replies, [.skip])
        XCTAssertEqual(released, 0)
        p.click?(.install)
        await settle()
        XCTAssertEqual(p.replies, [.skip], "a late click is dropped")
        flow.sessionEnded()
        XCTAssertEqual(released, 1)
    }

    /// A quit while the fresh read is still out holds, whatever the read
    /// then says: the read decides the reply, and the quit waits for the
    /// session after a skip.
    func testQuitWhileTheFreshReadIsOutHolds() async {
        final class Pending { var reads: [CheckedContinuation<Gate, Never>] = [] }
        let pending = Pending()
        flow = UpdateFlow(gate: InstallGate(maxAge: 30, now: { [clock] in clock.t }) {
            await withCheckedContinuation { pending.reads.append($0) }
        })
        flow.sleep = { _ in await Task.yield() }
        flow.onQuitReleased = { [unowned self] in released += 1 }
        let p = found(.installing)
        p.click?(.install)
        await settle()
        XCTAssertEqual(flow.phase, .deciding)
        guard case .hold = flow.quitRequested() else { return XCTFail("a quit while deciding must wait") }
        XCTAssertEqual(p.replies, [])
        XCTAssertEqual(pending.reads.count, 1)
        pending.reads.removeFirst().resume(returning: .wait("1 device claim is held"))
        await settle()
        XCTAssertEqual(p.replies, [.skip])
        guard case .hold = flow.quitRequested() else { return XCTFail("a quit after the skip must still wait") }
        XCTAssertEqual(released, 0)
        flow.sessionEnded()
        XCTAssertEqual(released, 1)
    }

    func testQuitWithAStagedPromptInstallsOnAFreshGo() async {
        claims.answer = .go("no device claims")
        let p = found(.installing)
        guard case .hold = flow.quitRequested() else { return XCTFail("an armed quit must wait") }
        await settle()
        XCTAssertEqual(p.replies, [.install])
        XCTAssertEqual(released, 1)
    }

    /// Review finding 2: nothing about how the quit arrived lets it skip the
    /// read; there is no session-end path. Cancel Quit keeps the session.
    func testCancelQuitLeavesTheSessionToFinish() async {
        _ = await downloading()
        flow.extractionStarted()
        guard case .hold = flow.quitRequested() else { return XCTFail("an armed quit must wait") }
        flow.cancelQuit()
        XCTAssertNil(flow.quitHold)
        let r = ready()
        await settle()
        XCTAssertEqual(r.replies, [.install])
        XCTAssertEqual(released, 0, "a cancelled quit is not released")
    }

    func testAFailedInstallGatesTheNextQuit() async {
        _ = await downloading()
        flow.extractionStarted()
        _ = ready()
        await settle()
        XCTAssertEqual(flow.phase, .installSent)
        flow.sessionEnded()
        XCTAssertEqual(flow.phase, .idle)
        flow.extractionStarted()
        guard case .hold = flow.quitRequested() else { return XCTFail("a new arming holds the quit again") }
    }
}
