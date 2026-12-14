import Foundation
import XCTest
@testable import LoupeKit

/// The two reads a restart or an install acts on: the device claims, and
/// launchd's job. A read that failed or came back incomplete must hold,
/// never count as empty claims or as someone else's job.
final class ClaimsReadTests: XCTestCase {
    let app = Served.loupe(VersionInfo(version: "0.12.0", protocolVersion: 1, minProtocol: 1, capabilities: nil, distribution: "app"))

    func testATokenThatAppearsDuringADelayedReadAuthorizesNeitherGate() async {
        var token: String?
        var sent: [String?] = []
        let claims = await ClaimsRead.read(token: token) { t in
            sent.append(t)
            // The token file is written while the answer is on its way.
            token = "t0ken"
            return .success((200, Data("[]".utf8)))
        }
        XCTAssertEqual(sent, [], "GET /api/claims went out without a token")
        XCTAssertEqual(claims, .failed("no cached token"))
        if case .wait = UpdateHold.forOwnRestart(served: app, claims: claims) {} else { XCTFail("the restart gate opened") }
        let install = ClaimsRead.forInstall(served: app, claims: claims, token: token)
        if case .wait = UpdateHold.forInstall(served: app, claims: install) {} else { XCTFail("the install gate opened") }
    }

    func testAnEmptyTokenSendsNothing() async {
        var sent = 0
        let claims = await ClaimsRead.read(token: "") { _ in sent += 1; return .success((200, Data("[]".utf8))) }
        XCTAssertEqual(sent, 0)
        XCTAssertEqual(claims, .failed("no cached token"))
    }

    func testTheClaimsRequestCarriesTheTokenReadBeforeIt() async {
        var sent: [String?] = []
        let claims = await ClaimsRead.read(token: "t0ken") { t in sent.append(t); return .success((200, Data("[]".utf8))) }
        XCTAssertEqual(sent, ["t0ken"])
        XCTAssertEqual(claims, .count(0))
        XCTAssertEqual(UpdateHold.forOwnRestart(served: app, claims: claims), .go("no device claims"))
        XCTAssertEqual(UpdateHold.forInstall(served: app, claims: ClaimsRead.forInstall(served: app, claims: claims, token: "t0ken")),
                       .go("no device claims"))
    }
}

final class LaunchObservationTests: XCTestCase {
    let bundle = "/Applications/Loupe.app"
    let same: (String) -> String = { $0 }
    let helper = "/Applications/Loupe.app/Contents/Helpers/loupe"
    let old = Date(timeIntervalSince1970: 1_000)

    func printed(pid: Int32? = 100, state: String? = "running", program: Bool = true,
                 plist: String? = "/Applications/Loupe.app/Contents/Library/LaunchAgents/dev.bmcreations.loupe.plist") -> String {
        var lines = ["gui/501/dev.bmcreations.loupe = {", "\tactive count = 1"]
        if let plist { lines.append("\tpath = \(plist)") }
        if let state { lines.append("\tstate = \(state)") }
        if program { lines.append("\tprogram identifier = Contents/Helpers/loupe-agent (mode: 2)") }
        if let pid { lines.append("\tpid = \(pid)") }
        lines.append("}")
        return lines.joined(separator: "\n")
    }

    func read(_ print: LaunchPrint, listeners: Set<Int32>? = [100]) -> OwnJob {
        OwnJob.read(print: print, bundle: bundle, listeners: listeners,
                    process: { _ in .init(executable: self.helper, started: self.old) }, resolve: same)
    }

    func testAFailedPrintIsUnknownNotNoJob() {
        for (status, output) in [(Int32?.none, ""), (5, "Bad request.\n"), (1, ""), (113, "")] as [(Int32?, String)] {
            let job = read(LaunchPrint.read(status: status, output: output))
            if case .unknown = job {} else { XCTFail("status \(status.map(String.init) ?? "nil") read as \(job)") }
        }
    }

    func testOnlyLaunchdsOwnNoSuchServiceIsNoJob() {
        let missing = "Bad request.\nCould not find service \"dev.bmcreations.loupe\" in domain for user gui: 501\n"
        XCTAssertEqual(LaunchPrint.read(status: 113, output: missing), .noJob)
        XCTAssertEqual(read(.noJob), .notOurs("no-job"))
    }

    func testAnIncompletePrintIsUnknown() {
        for output in ["", printed(plist: nil), printed(program: false), printed(pid: nil, state: nil), printed(pid: nil, state: "running")] {
            let job = read(LaunchPrint.read(status: 0, output: output))
            if case .unknown = job {} else { XCTFail("read \(job) from:\n\(output)") }
        }
    }

    func testACompletePrintStillReads() {
        XCTAssertEqual(read(LaunchPrint.read(status: 0, output: printed())), .serving(pid: 100, started: old, atHelperPath: true))
        XCTAssertEqual(read(LaunchPrint.read(status: 0, output: printed(pid: nil, state: "not running")), listeners: []), .stopped)
        let other = printed(program: false, plist: "/Users/me/Library/LaunchAgents/dev.bmcreations.loupe.plist")
        XCTAssertEqual(read(LaunchPrint.read(status: 0, output: other)), .notOurs("other-plist"))
    }

    func testAFailedLsofIsUnknown() {
        XCTAssertNil(OwnJob.listeners(lsofStatus: 1, output: "lsof: unsupported option\n"))
        XCTAssertNil(OwnJob.listeners(lsofStatus: nil, output: ""))
        XCTAssertEqual(OwnJob.listeners(lsofStatus: 1, output: ""), [])
        XCTAssertEqual(OwnJob.listeners(lsofStatus: 0, output: "100\n"), [100])
        if case .unknown = read(LaunchPrint.read(status: 0, output: printed()), listeners: nil) {} else { XCTFail("lsof failed") }
    }
}

final class RestartObservationTests: XCTestCase {
    let t0 = Date(timeIntervalSince1970: 2_000_000)
    let go = Gate.go("no device claims")
    var original: OwnJob { .serving(pid: 100, started: t0.addingTimeInterval(-3600), atHelperPath: true) }
    /// What a launchctl print that exited 5 reads as.
    var failedPrint: OwnJob {
        OwnJob.read(print: LaunchPrint.read(status: 5, output: "Bad request.\n"), bundle: "/Applications/Loupe.app",
                    listeners: [100], process: { _ in nil }, resolve: { $0 })
    }
    func at(_ t: TimeInterval) -> Date { t0.addingTimeInterval(t) }

    func testAFailedPrintBeforeTheKickstartHoldsWithoutSpendingAnAttempt() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        for t in 1...5 {
            XCTAssertEqual(p.step(gate: go, job: failedPrint, now: at(TimeInterval(t))), .wait("loupe-unknown"))
        }
        XCTAssertEqual(p.pending, [.update])
        XCTAssertEqual(p.step(gate: go, job: original, now: at(10)), .restart([.update], pid: 100))
        XCTAssertEqual(p.attempts, 1)
    }

    func testAFailedPrintAfterTheKickstartThenTheOriginalPidNeverCompletes() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        XCTAssertEqual(p.step(gate: go, job: original, now: at(1)), .restart([.update], pid: 100))
        XCTAssertEqual(p.step(gate: go, job: failedPrint, now: at(2)), .verify([.update]))
        XCTAssertEqual(p.step(gate: go, job: original, now: at(3)), .verify([.update]))
        XCTAssertEqual(p.step(gate: go, job: failedPrint, now: at(1 + RestartPlan.verifyWindow)), .verify([.update]))
        // Owed again: held while the job can't be read, then a second
        // kickstart of the same old process.
        XCTAssertEqual(p.step(gate: go, job: failedPrint, now: at(100)), .wait("loupe-unknown"))
        XCTAssertEqual(p.step(gate: go, job: original, now: at(110)), .restart([.update], pid: 100))
        XCTAssertEqual(p.step(gate: go, job: failedPrint, now: at(111)), .verify([.update]))
        XCTAssertEqual(p.step(gate: go, job: original, now: at(110 + RestartPlan.verifyWindow)), .giveUp([.update]))
    }

    func testAKickstartRefusedBeforeLaunchctlRanIsOwedAgainAndDoesNotCount() {
        var p = RestartPlan()
        p.request(.update, at: t0)
        for t in [1, 2, 3] as [TimeInterval] {
            XCTAssertEqual(p.step(gate: go, job: original, now: at(t)), .restart([.update], pid: 100))
            p.kickNotSent()
        }
        XCTAssertEqual(p.attempts, 0)
        XCTAssertEqual(p.pending, [.update])
    }
}
