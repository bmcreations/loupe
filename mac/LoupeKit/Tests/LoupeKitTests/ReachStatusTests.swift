import XCTest
@testable import LoupeKit

final class ReachStatusTests: XCTestCase {
    var root: URL!
    var paths: LoupePaths!
    let fm = FileManager.default

    override func setUpWithError() throws {
        root = fm.temporaryDirectory.appendingPathComponent("loupekit-\(UUID().uuidString)", isDirectory: true)
        paths = LoupePaths(home: root)
        try fm.createDirectory(at: paths.support, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? fm.removeItem(at: root)
    }

    func json(_ url: URL) throws -> [String: String] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: String])
    }

    /// reach.json as the migration left it: Handset's last answer.
    func seedMigratedReach() throws -> Data {
        let migrated = Data(#"{"url":"https://old-mac.example.ts.net:18456"}"#.utf8)
        try migrated.write(to: paths.migratedReach)
        return migrated
    }

    func testDeferringWritesTheLiveStatusOnly() throws {
        let migrated = try seedMigratedReach()
        XCTAssertTrue(ReachStatus.write(ReachStatus.deferred, paths: paths))
        XCTAssertEqual(try json(paths.reachLiveStatus),
                       ["reason": "Another loupe on this Mac answers on port 18456, so that one serves."])
        XCTAssertEqual(try Data(contentsOf: paths.migratedReach), migrated)
    }

    func testServingWritesTheLiveStatusOnly() throws {
        let migrated = try seedMigratedReach()
        XCTAssertTrue(ReachStatus.write(ReachStatus.serving(host: "new-mac.example.ts.net"), paths: paths))
        XCTAssertEqual(try json(paths.reachLiveStatus), ["url": "https://new-mac.example.ts.net:18456"])
        XCTAssertEqual(try Data(contentsOf: paths.migratedReach), migrated)

        XCTAssertTrue(ReachStatus.write(ReachStatus.loopback(reason: "Turned off."), paths: paths))
        XCTAssertEqual(try json(paths.reachLiveStatus), ["reason": "Turned off."])
        XCTAssertEqual(try Data(contentsOf: paths.migratedReach), migrated)
    }

    func testNoReachJSONIsCreated() throws {
        ReachStatus.write(ReachStatus.deferred, paths: paths)
        ReachStatus.write(ReachStatus.serving(host: "mac.example.ts.net"), paths: paths)
        XCTAssertFalse(fm.fileExists(atPath: paths.migratedReach.path))
        XCTAssertNotEqual(paths.reachLiveStatus, paths.migratedReach)
    }

    func testAgentLogLinesCarryNoHostOrPath() {
        let lines = [AgentLog.servingTailnet, AgentLog.certFailed, AgentLog.noBundledLoupe, AgentLog.deferred,
                     AgentLog.loopback("notConnected"), AgentLog.execFailed(errno: 13)]
        for line in lines {
            XCTAssertFalse(line.contains("ts.net"), line)
            XCTAssertFalse(line.contains("/Users"), line)
            XCTAssertFalse(line.contains("/Applications"), line)
        }
    }
}
