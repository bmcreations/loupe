import XCTest
@testable import LoupeKit

final class UpdateHoldTests: XCTestCase {
    func info(_ version: String = "0.12.0", _ distribution: String? = "app") -> VersionInfo {
        VersionInfo(version: version, protocolVersion: 1, minProtocol: 1, capabilities: ["claims"], distribution: distribution)
    }

    func isGo(_ g: Gate) -> Bool { if case .go = g { return true }; return false }
    func isWait(_ g: Gate) -> Bool { if case .wait = g { return true }; return false }
    func isLeave(_ g: Gate) -> Bool { if case .leave = g { return true }; return false }

    // MARK: install

    func testInstallGoesWithNoClaims() {
        XCTAssertTrue(isGo(UpdateHold.forInstall(served: .loupe(info()), claims: .count(0))))
    }

    func testInstallWaitsWhileAClaimIsHeld() {
        XCTAssertEqual(UpdateHold.forInstall(served: .loupe(info()), claims: .count(1)), .wait("1 device claim is held"))
        XCTAssertEqual(UpdateHold.forInstall(served: .loupe(info()), claims: .count(3)), .wait("3 device claims are held"))
    }

    func testInstallWaitsWhenClaimsCantBeRead() {
        XCTAssertTrue(isWait(UpdateHold.forInstall(served: .loupe(info()), claims: .unauthorized)))
        XCTAssertTrue(isWait(UpdateHold.forInstall(served: .loupe(info()), claims: .failed("timed out"))))
        XCTAssertTrue(isWait(UpdateHold.forInstall(served: .loupe(info()), claims: nil)))
        XCTAssertTrue(isWait(UpdateHold.forInstall(served: .unauthorized, claims: nil)))
        XCTAssertTrue(isWait(UpdateHold.forInstall(served: .failed("500"), claims: nil)))
    }

    func testInstallWaitsWhenNothingServes() {
        // A loupe can start on the empty port and take a claim before the install.
        XCTAssertTrue(isWait(UpdateHold.forInstall(served: .nobody, claims: nil)))
    }

    func testInstallWaitsWithoutACachedToken() {
        // ServerClient sends no unauthenticated GET /api/claims; it reports this instead.
        XCTAssertTrue(isWait(UpdateHold.forInstall(served: .loupe(info()), claims: .failed("no cached token"))))
    }

    func testInstallWaitsForClaimsOnAnyLoupe() {
        // A brew or checkout loupe isn't restarted by the install, but an
        // agent driving a device through it still holds the update.
        for d in ["app", "brew", "dev", nil] as [String?] {
            XCTAssertEqual(UpdateHold.forInstall(served: .loupe(info("0.11.2", d)), claims: .count(2)), .wait("2 device claims are held"), "\(d ?? "nil")")
            XCTAssertTrue(isWait(UpdateHold.forInstall(served: .loupe(info("0.11.2", d)), claims: .unauthorized)), "\(d ?? "nil")")
            XCTAssertTrue(isGo(UpdateHold.forInstall(served: .loupe(info("0.11.2", d)), claims: .count(0))), "\(d ?? "nil")")
        }
    }

    func testInstallNeverLeaves() {
        // .leave would read as "not ours, go ahead"; an install has no such answer.
        let cases: [(Served, Claims?)] = [(.nobody, nil), (.unauthorized, nil), (.failed("x"), nil),
                                          (.loupe(info()), nil), (.loupe(info("1", "brew")), .count(0))]
        for (s, c) in cases { XCTAssertFalse(isLeave(UpdateHold.forInstall(served: s, claims: c))) }
    }

    func testTheServerVersionNeverDecidesAnything() {
        // The same claims give the same answer whatever version loupe reports.
        for v in ["0.11.2", "0.12.0", "v9", ""] {
            XCTAssertEqual(UpdateHold.forInstall(served: .loupe(info(v)), claims: .count(0)), .go("no device claims"))
            XCTAssertEqual(UpdateHold.forOwnRestart(served: .loupe(info(v)), claims: .count(0)), .go("no device claims"))
        }
    }

    // MARK: decoding

    func testDecodesTheVersionContract() throws {
        let body = #"{"version":"0.12.0","protocol":1,"minProtocol":1,"capabilities":["apksim","claims"],"distribution":"app"}"#
        XCTAssertEqual(VersionInfo.decode(Data(body.utf8)), VersionInfo(version: "0.12.0", protocolVersion: 1, minProtocol: 1, capabilities: ["apksim", "claims"], distribution: "app"))
    }

    func testDecodesAnOldLoupeWithoutTheNewFields() {
        let v = VersionInfo.decode(Data(#"{"version":"v0.11.2"}"#.utf8))
        XCTAssertEqual(v?.version, "v0.11.2")
        XCTAssertNil(v?.distribution)
        XCTAssertNil(v?.protocolVersion)
        XCTAssertFalse(Served.loupe(v!).isApp)
    }

    func testCountsClaims() {
        XCTAssertEqual(claimCount(Data("[]".utf8)), 0)
        XCTAssertEqual(claimCount(Data(#"[{"target":"sim:A","agent":"claude"}]"#.utf8)), 1)
        XCTAssertNil(claimCount(Data(#"{"error":"x"}"#.utf8)))
    }
}

final class OwnRestartTests: XCTestCase {
    let app = VersionInfo(version: "0.12.0", protocolVersion: 1, minProtocol: 1, capabilities: nil, distribution: "app")

    func testRestartsOnlyAnIdleAppLoupe() {
        XCTAssertEqual(UpdateHold.forOwnRestart(served: .loupe(app), claims: .count(0)), .go("no device claims"))
        XCTAssertEqual(UpdateHold.forOwnRestart(served: .loupe(app), claims: .count(2)), .wait("2 device claims are held"))
        if case .leave = UpdateHold.forOwnRestart(served: .nobody, claims: nil) {} else { XCTFail("nobody serves") }
    }

    func testNeverRestartsAForeignLoupe() {
        for d in ["brew", "dev", nil] as [String?] {
            let v = VersionInfo(version: "0.12.0", protocolVersion: 1, minProtocol: 1, capabilities: nil, distribution: d)
            if case .leave = UpdateHold.forOwnRestart(served: .loupe(v), claims: .count(0)) {} else { XCTFail("restarted \(d ?? "nil")'s loupe") }
        }
    }

    func testWaitsWhenClaimsCantBeRead() {
        if case .wait = UpdateHold.forOwnRestart(served: .unauthorized, claims: nil) {} else { XCTFail("unauthorized") }
        if case .wait = UpdateHold.forOwnRestart(served: .failed("timed out"), claims: nil) {} else { XCTFail("failed") }
        if case .wait = UpdateHold.forOwnRestart(served: .loupe(app), claims: .unauthorized) {} else { XCTFail("claims unauthorized") }
    }
}
