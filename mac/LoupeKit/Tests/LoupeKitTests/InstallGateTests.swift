import XCTest
@testable import LoupeKit

final class InstallGateTests: XCTestCase {
    final class Clock { var t = Date(timeIntervalSince1970: 1_000_000) }

    func gate(_ answers: [Gate], clock: Clock = Clock()) -> (InstallGate, () -> Int) {
        var queue = answers
        var reads = 0
        let g = InstallGate(maxAge: 30, now: { clock.t }) {
            reads += 1
            return queue.count > 1 ? queue.removeFirst() : queue[0]
        }
        return (g, { reads })
    }

    func testBlocksBeforeAnyReading() {
        let (g, _) = gate([.go("no device claims")])
        XCTAssertEqual(g.proceedBlocker(), "device claims not read yet")
    }

    func testProceedsOnARecentGo() async {
        let (g, _) = gate([.go("no device claims")])
        await g.refresh()
        XCTAssertNil(g.proceedBlocker())
    }

    func testBlocksOnAStaleGo() async {
        let clock = Clock()
        let (g, _) = gate([.go("no device claims")], clock: clock)
        await g.refresh()
        clock.t += 31
        XCTAssertEqual(g.proceedBlocker(), "device claims not read in the last 30 s")
    }

    func testBlocksOnWaitAndLeave() async {
        let (g, _) = gate([.wait("1 device claim is held")])
        await g.refresh()
        XCTAssertEqual(g.proceedBlocker(), "1 device claim is held")
        g.record(.leave("Loupe.app quit"))
        XCTAssertEqual(g.proceedBlocker(), "Loupe.app quit")
    }

    func testWaitForGoReturnsOnlyOnGo() async {
        let (g, reads) = gate([.wait("1 device claim is held"), .leave("odd"),
                               .wait("loupe refused the cached token, so its device claims can't be read"),
                               .go("no device claims")])
        var waits: [String] = []
        var slept = 0
        await g.waitForGo(every: 1, sleep: { _ in slept += 1 }, onWait: { waits.append($0) })
        XCTAssertEqual(reads(), 4)
        XCTAssertEqual(slept, 3)
        XCTAssertEqual(waits.first, "1 device claim is held")
        XCTAssertEqual(waits.count, 3)
        XCTAssertNil(g.proceedBlocker())
    }

    /// Cancel Quit cancels the hold: the loop ends instead of spinning on a
    /// sleep that throws at once, and the reading stays a wait.
    func testWaitForGoStopsWhenCancelled() async {
        let (g, reads) = gate([.wait("1 device claim is held")])
        let task = Task { await g.waitForGo(every: 1, sleep: { _ in withUnsafeCurrentTask { $0?.cancel() } }, onWait: { _ in }) }
        await task.value
        XCTAssertEqual(reads(), 1)
        XCTAssertEqual(g.proceedBlocker(), "1 device claim is held")
    }
}

final class RestartPlanTests: XCTestCase {
    let t0 = Date(timeIntervalSince1970: 2_000_000)
    let go = Gate.go("no device claims")
    /// The old loupe: pid 100, started before anything was requested.
    var old: OwnJob { .serving(pid: 100, started: t0.addingTimeInterval(-3600), atHelperPath: true) }
    func fresh(_ pid: Int32, at t: TimeInterval) -> OwnJob { .serving(pid: pid, started: t0.addingTimeInterval(t), atHelperPath: true) }
    func at(_ t: TimeInterval) -> Date { t0.addingTimeInterval(t) }

    func testNothingPendingIsIdle() {
        var p = RestartPlan()
        XCTAssertEqual(p.step(gate: go, job: old, now: t0), .idle)
    }

    func testAnUpdateAndASimcapBuildCostOneRestart() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        p.building = true
        p.request(.simcap, at: t0)
        XCTAssertEqual(p.step(gate: go, job: old, now: at(1)), .waitForBuild)
        p.building = false
        XCTAssertEqual(p.step(gate: .wait("1 device claim is held"), job: old, now: at(2)), .wait("1 device claim is held"))
        XCTAssertEqual(p.step(gate: go, job: old, now: at(3)), .restart([.simcap, .update], pid: 100))
        // In flight: never a second kickstart, whatever the gate says.
        XCTAssertEqual(p.step(gate: go, job: old, now: at(4)), .verify([.simcap, .update]))
        XCTAssertEqual(p.step(gate: .leave("nothing answers"), job: .stopped, now: at(5)), .verify([.simcap, .update]))
        XCTAssertEqual(p.step(gate: .leave("nothing answers"), job: .starting(pid: 200), now: at(6)), .verify([.simcap, .update]))
        XCTAssertEqual(p.step(gate: go, job: fresh(200, at: 7), now: at(8)), .confirmed([.simcap, .update]))
        XCTAssertEqual(p.step(gate: go, job: fresh(200, at: 7), now: at(9)), .idle)
    }

    func testTheRestartStaysOwedUntilANewProcessOfTheHelperServes() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: old, now: at(1)), .restart([.update], pid: 100))
        // The same pid, a process from elsewhere, or one started before the
        // kickstart don't count.
        XCTAssertEqual(p.step(gate: go, job: old, now: at(10)), .verify([.update]))
        XCTAssertEqual(p.step(gate: go, job: .serving(pid: 200, started: at(5), atHelperPath: false), now: at(10)), .verify([.update]))
        XCTAssertEqual(p.step(gate: go, job: .serving(pid: 200, started: at(-60), atHelperPath: true), now: at(10)), .verify([.update]))
        XCTAssertEqual(p.step(gate: go, job: .serving(pid: 200, started: nil, atHelperPath: true), now: at(10)), .verify([.update]))
        XCTAssertTrue(p.hasWork)
    }

    func testARetryChecksTheClaimsAgainAndStopsAfterTwoKickstarts() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: old, now: at(1)), .restart([.update], pid: 100))
        // Nothing came back in the window: owed again, through the gate.
        XCTAssertEqual(p.step(gate: go, job: old, now: at(1 + RestartPlan.verifyWindow)), .verify([.update]))
        XCTAssertEqual(p.pending, [.update])
        XCTAssertEqual(p.step(gate: .wait("1 device claim is held"), job: old, now: at(100)), .wait("1 device claim is held"))
        XCTAssertEqual(p.step(gate: go, job: old, now: at(200)), .restart([.update], pid: 100))
        XCTAssertEqual(p.step(gate: go, job: old, now: at(200 + RestartPlan.verifyWindow)), .giveUp([.update]))
        XCTAssertEqual(p.step(gate: go, job: old, now: at(400)), .idle)
    }

    func testAFailedKickstartIsOwedAgainAndCounts() {
        var p = RestartPlan()
        p.request(.simcap, at: t0)
        XCTAssertEqual(p.step(gate: go, job: old, now: at(1)), .restart([.simcap], pid: 100))
        p.kickFailed()
        XCTAssertEqual(p.step(gate: go, job: old, now: at(2)), .restart([.simcap], pid: 100))
        p.kickFailed()
        XCTAssertEqual(p.step(gate: go, job: old, now: at(3)), .giveUp([.simcap]))
    }

    func testNothingAnsweringWhileTheJobRunsIsAGapNotADrop() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        let nobody = Gate.leave("nothing answers on port 18456")
        XCTAssertEqual(p.step(gate: nobody, job: .starting(pid: 100), now: at(1)), .wait("loupe-starting"))
        XCTAssertEqual(p.step(gate: nobody, job: old, now: at(2)), .wait("loupe-between-processes"))
        XCTAssertEqual(p.pending, [.update])
    }

    func testNoProcessLeftMeansNoRestart() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: .leave("nothing answers on port 18456"), job: .stopped, now: at(1)), .settled([.update]))
        XCTAssertEqual(p.step(gate: go, job: old, now: at(2)), .idle)
    }

    func testALoupeStartedSinceTheRequestIsNotRestartedAgain() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: fresh(300, at: 5), now: at(6)), .settled([.update]))
        // A simcap built after that loupe started still needs one.
        p.request(.simcap, at: at(10))
        XCTAssertEqual(p.step(gate: go, job: fresh(300, at: 5), now: at(11)), .restart([.simcap], pid: 300))
    }

    func testAReasonAskedForDuringAKickstartGetsItsOwnRestart() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: old, now: at(1)), .restart([.update], pid: 100))
        p.request(.simcap, at: at(2))
        XCTAssertEqual(p.step(gate: go, job: fresh(200, at: 1.5), now: at(3)), .confirmed([.update]))
        XCTAssertEqual(p.step(gate: go, job: fresh(200, at: 1.5), now: at(4)), .restart([.simcap], pid: 200))
    }

    func testAJobThatIsntOursDropsTheRestart() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: .notOurs("other-plist"), now: at(1)), .drop([.update], "other-plist"))
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: .otherListener, now: at(1)), .drop([.update], "other-listener"))
        XCTAssertEqual(p.step(gate: go, job: old, now: at(2)), .idle)
    }

    func testTheJobChangingHandsMidRestartDropsIt() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: old, now: at(1)), .restart([.update], pid: 100))
        XCTAssertEqual(p.step(gate: go, job: .notOurs("other-program"), now: at(2)), .drop([.update], "other-program"))
    }
}

final class InstallIdentityTests: XCTestCase {
    func testFirstLaunchDoesntRestart() {
        XCTAssertFalse(InstallIdentity.changed(recorded: nil, current: "0.12.0|1:2:3"))
    }

    func testSameCopyDoesntRestart() {
        XCTAssertFalse(InstallIdentity.changed(recorded: "0.12.0|1:2:3", current: "0.12.0|1:2:3"))
    }

    func testAReplacedHelperRestartsEvenAtTheSameVersion() {
        XCTAssertTrue(InstallIdentity.changed(recorded: "0.12.0|1:2:3", current: "0.12.0|1:9:3"))
        XCTAssertTrue(InstallIdentity.changed(recorded: "0.11.2|1:2:3", current: "0.12.0|1:2:3"))
    }

    func testAMissingHelperDoesntRestart() {
        XCTAssertFalse(InstallIdentity.changed(recorded: "0.12.0|1:2:3", current: nil))
    }

    func testReadsTheHelperFromDisk() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let a = dir.appendingPathComponent("loupe")
        try Data("a".utf8).write(to: a)
        let first = InstallIdentity.of(bundleVersion: "0.12.0", helper: a)
        XCTAssertNotNil(first)
        XCTAssertEqual(InstallIdentity.of(bundleVersion: "0.12.0", helper: a), first)
        // Sparkle swaps the bundle: a new file at the same path.
        let b = dir.appendingPathComponent("loupe.new")
        try Data("b".utf8).write(to: b)
        try FileManager.default.removeItem(at: a)
        try FileManager.default.moveItem(at: b, to: a)
        XCTAssertNotEqual(InstallIdentity.of(bundleVersion: "0.12.0", helper: a), first)
        XCTAssertNil(InstallIdentity.of(bundleVersion: "0.12.0", helper: dir.appendingPathComponent("missing")))
    }
}

final class LaunchJobTests: XCTestCase {
    let bundle = "/Applications/Loupe.app"
    let same: (String) -> String = { $0 }

    /// What `launchctl print` shows for a login item registered with
    /// SMAppService (BundleProgram), from Handset's fixture of a real run.
    func loginItem(app: String = "/Applications/Loupe.app", program: String = "Contents/Helpers/loupe-agent", pid: Int? = 4242) -> String {
        """
        gui/501/dev.bmcreations.loupe = {
        \tactive count = 1
        \tpath = \(app)/Contents/Library/LaunchAgents/dev.bmcreations.loupe.plist
        \tstate = running
        \tprogram identifier = \(program) (mode: 2)
        \(pid.map { "\tpid = \($0)" } ?? "")
        \tenvironment = {
        \t\tPATH => /usr/bin:/bin
        \t}
        }
        """
    }

    func testParsesALoginItemsJob() {
        let job = LaunchJob.parse(launchctlPrint: loginItem())
        XCTAssertEqual(job.plist, "/Applications/Loupe.app/Contents/Library/LaunchAgents/dev.bmcreations.loupe.plist")
        XCTAssertEqual(job.program, "/Applications/Loupe.app/Contents/Helpers/loupe-agent")
        XCTAssertEqual(job.pid, 4242)
        XCTAssertEqual(job.ownership(bundle: bundle, resolve: same), .ours)
        XCTAssertEqual(LaunchJob.owningApp(fromLaunchctlPrint: loginItem()), "/Applications/Loupe.app")
        XCTAssertNil(LaunchJob.parse(launchctlPrint: loginItem(pid: nil)).pid)
    }

    func testAnAbsoluteProgramCounts() {
        let printed = """
        gui/501/dev.bmcreations.loupe = {
        \tpath = /Applications/Loupe.app/Contents/Library/LaunchAgents/dev.bmcreations.loupe.plist
        \tprogram = /Applications/Loupe.app/Contents/Helpers/loupe-agent
        }
        """
        XCTAssertEqual(LaunchJob.parse(launchctlPrint: printed).ownership(bundle: bundle, resolve: same), .ours)
    }

    func testASecondLoupeAppsJobIsNotThisCopys() {
        let job = LaunchJob.parse(launchctlPrint: loginItem(app: "/Users/me/Applications/Loupe.app"))
        XCTAssertEqual(job.ownership(bundle: bundle, resolve: same), .notOurs("other-plist"))
        XCTAssertEqual(job.ownership(bundle: "/Users/me/Applications/Loupe.app", resolve: same), .ours)
    }

    func testAPlistThatRunsAnotherProgramIsNotOurs() {
        let other = LaunchJob.parse(launchctlPrint: loginItem(program: "Contents/Helpers/loupe"))
        XCTAssertEqual(other.ownership(bundle: bundle, resolve: same), .notOurs("other-program"))
        let elsewhere = LaunchJob.parse(launchctlPrint: loginItem(program: "/tmp/loupe-agent"))
        XCTAssertEqual(elsewhere.ownership(bundle: bundle, resolve: same), .notOurs("other-program"))
        let printed = "gui/501/dev.bmcreations.loupe = {\n\tpath = /Applications/Loupe.app/Contents/Library/LaunchAgents/dev.bmcreations.loupe.plist\n}"
        XCTAssertEqual(LaunchJob.parse(launchctlPrint: printed).ownership(bundle: bundle, resolve: same), .notOurs("other-program"))
    }

    func testACheckoutsJobIsNotOurs() {
        let dev = """
        gui/501/dev.bmcreations.loupe = {
        \tpath = /Users/me/Library/LaunchAgents/dev.bmcreations.loupe.plist
        \tprogram = /Users/me/dev/loupe/loupe-supervisor.sh
        }
        """
        XCTAssertNil(LaunchJob.owningApp(fromLaunchctlPrint: dev))
        XCTAssertEqual(LaunchJob.parse(launchctlPrint: dev).ownership(bundle: bundle, resolve: same), .notOurs("other-plist"))
        XCTAssertEqual(LaunchJob.parse(launchctlPrint: "").ownership(bundle: bundle, resolve: same), .notOurs("no-job"))
    }

    func testPathsCompareResolved() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let real = root.appendingPathComponent("Real.app")
        let fm = FileManager.default
        try fm.createDirectory(at: real.appendingPathComponent("Contents/Helpers"), withIntermediateDirectories: true)
        try fm.createDirectory(at: real.appendingPathComponent("Contents/Library/LaunchAgents"), withIntermediateDirectories: true)
        fm.createFile(atPath: real.appendingPathComponent(LaunchJob.plistInBundle).path, contents: Data())
        fm.createFile(atPath: real.appendingPathComponent(LaunchJob.programInBundle).path, contents: Data())
        defer { try? fm.removeItem(at: root) }
        let link = root.appendingPathComponent("Loupe.app")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: real)
        let job = LaunchJob.parse(launchctlPrint: loginItem(app: real.path))
        XCTAssertEqual(job.ownership(bundle: link.path), .ours)
    }

    func testTheServingProcessMustBeTheJobsOwn() {
        let job = LaunchJob.parse(launchctlPrint: loginItem())
        let helper = "/Applications/Loupe.app/Contents/Helpers/loupe"
        let started = Date(timeIntervalSince1970: 5)
        let ours: (Int32) -> OwnJob.Process? = { $0 == 4242 ? .init(executable: helper, started: started) : nil }
        XCTAssertEqual(OwnJob.read(job: job, bundle: bundle, listeners: [4242], process: ours, resolve: same),
                       .serving(pid: 4242, started: started, atHelperPath: true))
        XCTAssertEqual(OwnJob.read(job: job, bundle: bundle, listeners: [], process: ours, resolve: same), .starting(pid: 4242))
        XCTAssertEqual(OwnJob.read(job: job, bundle: bundle, listeners: [999], process: ours, resolve: same), .otherListener)
        XCTAssertEqual(OwnJob.read(job: job, bundle: bundle, listeners: [4242, 999], process: ours, resolve: same), .otherListener)
        let elsewhere: (Int32) -> OwnJob.Process? = { _ in .init(executable: "/opt/homebrew/bin/loupe", started: started) }
        XCTAssertEqual(OwnJob.read(job: job, bundle: bundle, listeners: [4242], process: elsewhere, resolve: same),
                       .serving(pid: 4242, started: started, atHelperPath: false))
        let stopped = LaunchJob.parse(launchctlPrint: loginItem(pid: nil))
        XCTAssertEqual(OwnJob.read(job: stopped, bundle: bundle, listeners: [], process: ours, resolve: same), .stopped)
        XCTAssertEqual(OwnJob.read(job: stopped, bundle: bundle, listeners: [999], process: ours, resolve: same), .otherListener)
        let second = LaunchJob.parse(launchctlPrint: loginItem(app: "/Users/me/Applications/Loupe.app"))
        XCTAssertEqual(OwnJob.read(job: second, bundle: bundle, listeners: [4242], process: ours, resolve: same), .notOurs("other-plist"))
    }

    func testBothInstallLocations() {
        XCTAssertTrue(InstallLocation.isInstalled(bundlePath: "/Applications/Loupe.app", home: "/Users/me"))
        XCTAssertTrue(InstallLocation.isInstalled(bundlePath: "/Users/me/Applications/Loupe.app", home: "/Users/me"))
        XCTAssertFalse(InstallLocation.isInstalled(bundlePath: "/Users/me/dev/loupe/mac/build/Loupe.app", home: "/Users/me"))
        XCTAssertFalse(InstallLocation.isInstalled(bundlePath: "/Users/other/Applications/Loupe.app", home: "/Users/me"))
    }
}
