import XCTest
@testable import LoupeKit

final class MenuContentTests: XCTestCase {
    func state(_ served: Served, claims: Claims? = nil) -> MenuState {
        MenuState(appVersion: "0.12.0", served: served, claims: claims, updateHold: nil, quitHold: nil, restartHold: nil,
                  simcapLine: nil, installed: true, loginItemProblem: nil, loginItemNeedsApproval: false, canCheckForUpdates: true)
    }

    func titles(_ s: MenuState) -> [String] { MenuContent.items(s).map(\.title) }

    func testNothingServing() {
        XCTAssertEqual(titles(state(.nobody)),
                       ["Not serving: nothing answers on port 18456", "Loupe 0.12.0", "",
                        "Check for Updates…", "Open Log", "", "Quit Loupe"])
    }

    func testServingWithClaims() {
        let v = VersionInfo(version: "0.11.2", protocolVersion: 1, minProtocol: 1, capabilities: nil, distribution: "app")
        let t = titles(state(.loupe(v), claims: .count(2)))
        XCTAssertEqual(Array(t.prefix(4)), ["Serving on port 18456", "Loupe 0.12.0 · loupe 0.11.2", "Served by Loupe.app", "2 devices claimed"])
    }

    func testHoldsAndCancelQuit() {
        var s = state(.nobody)
        s.updateHold = "1 device claim is held"
        s.quitHold = "1 device claim is held"
        s.restartHold = "device claims not read yet"
        let items = MenuContent.items(s)
        XCTAssertTrue(items.contains(.info("Update waits: 1 device claim is held")))
        XCTAssertTrue(items.contains(.info("Quit waits: 1 device claim is held")))
        XCTAssertTrue(items.contains(.info("Restart waits: device claims not read yet")))
        XCTAssertTrue(items.contains(.action("Cancel Quit", .cancelQuit)))
    }

    func testPreviewManagesNothing() {
        var s = state(.nobody)
        s.installed = false
        s.loginItemNeedsApproval = true
        s.canCheckForUpdates = false
        let items = MenuContent.items(s)
        XCTAssertTrue(items.contains(.info("Preview: not managing loupe")))
        XCTAssertFalse(items.contains { $0.kind == .action(.allowLoginItems) })
        XCTAssertEqual(items.first { $0.kind == .action(.checkForUpdates) }?.enabled, false)
    }

    func testInfoLinesAreDisabled() {
        XCTAssertTrue(MenuContent.items(state(.unauthorized)).filter { $0.kind == .info }.allSatisfy { !$0.enabled })
    }
}
