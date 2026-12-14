import XCTest
@testable import LoupeKit

final class BinLinksTests: XCTestCase {
    var root: URL!
    var bin: URL!
    var helpers: URL!
    let fm = FileManager.default

    override func setUpWithError() throws {
        root = fm.temporaryDirectory.appendingPathComponent("loupekit-\(UUID().uuidString)", isDirectory: true)
        bin = LoupePaths(home: root).bin
        helpers = root.appendingPathComponent("Applications/Loupe.app/Contents/Helpers", isDirectory: true)
        try fm.createDirectory(at: helpers, withIntermediateDirectories: true)
        for name in BinLinks.names { try Data("x".utf8).write(to: helpers.appendingPathComponent(name)) }
    }

    override func tearDownWithError() throws {
        try? fm.removeItem(at: root)
    }

    func dest(_ name: String) -> String? { try? fm.destinationOfSymbolicLink(atPath: bin.appendingPathComponent(name).path) }

    func testCreatesAllThreeAndLeavesOtherFiles() throws {
        try fm.createDirectory(at: bin, withIntermediateDirectories: true)
        try Data("revyl".utf8).write(to: bin.appendingPathComponent("revyl"))
        try fm.createSymbolicLink(atPath: bin.appendingPathComponent("android").path, withDestinationPath: "/somewhere/android")
        let steps = BinLinks.run(bin: bin, helpers: helpers)
        XCTAssertEqual(steps.map(\.outcome), [.created, .created, .created])
        for name in BinLinks.names { XCTAssertEqual(dest(name), helpers.appendingPathComponent(name).path) }
        XCTAssertEqual(try Data(contentsOf: bin.appendingPathComponent("revyl")), Data("revyl".utf8))
        XCTAssertEqual(dest("android"), "/somewhere/android")
        XCTAssertEqual(Set(try fm.contentsOfDirectory(atPath: bin.path)), Set(BinLinks.names + ["revyl", "android"]))
    }

    func testSecondRunIsCurrent() {
        _ = BinLinks.run(bin: bin, helpers: helpers)
        XCTAssertEqual(BinLinks.run(bin: bin, helpers: helpers).map(\.outcome), [.current, .current, .current])
    }

    func testFollowsTheAppWhenItMoves() throws {
        let old = root.appendingPathComponent("Downloads/Loupe.app/Contents/Helpers", isDirectory: true)
        try fm.createDirectory(at: old, withIntermediateDirectories: true)
        try fm.createDirectory(at: bin, withIntermediateDirectories: true)
        for name in BinLinks.names {
            try Data("x".utf8).write(to: old.appendingPathComponent(name))
            try fm.createSymbolicLink(atPath: bin.appendingPathComponent(name).path, withDestinationPath: old.appendingPathComponent(name).path)
        }
        XCTAssertEqual(BinLinks.run(bin: bin, helpers: helpers).map(\.outcome), [.updated, .updated, .updated])
        XCTAssertEqual(dest("loupe"), helpers.appendingPathComponent("loupe").path)
    }

    func testReplacesADanglingLink() throws {
        try fm.createDirectory(at: bin, withIntermediateDirectories: true)
        try fm.createSymbolicLink(atPath: bin.appendingPathComponent("loupe").path, withDestinationPath: "/gone/loupe")
        XCTAssertEqual(BinLinks.run(bin: bin, helpers: helpers).first?.outcome, .updated)
        XCTAssertEqual(dest("loupe"), helpers.appendingPathComponent("loupe").path)
    }

    func testLeavesARegularFileAndAForeignLinkAlone() throws {
        try fm.createDirectory(at: bin, withIntermediateDirectories: true)
        try Data("mine".utf8).write(to: bin.appendingPathComponent("loupe"))
        let brew = root.appendingPathComponent("opt/homebrew/bin/loupe-apksim-enc")
        try fm.createDirectory(at: brew.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data("brew".utf8).write(to: brew)
        try fm.createSymbolicLink(atPath: bin.appendingPathComponent("loupe-apksim-enc").path, withDestinationPath: brew.path)
        let steps = BinLinks.run(bin: bin, helpers: helpers)
        XCTAssertEqual(steps[0].outcome, .leftAlone(.notSymlink))
        XCTAssertEqual(steps[1].outcome, .leftAlone(.otherTarget))
        XCTAssertEqual(steps[2].outcome, .created)
        XCTAssertEqual(try Data(contentsOf: bin.appendingPathComponent("loupe")), Data("mine".utf8))
        XCTAssertEqual(dest("loupe-apksim-enc"), brew.path)
        // The log line names the outcome, never the foreign link's target.
        let line = BinLinks.logLine(steps)
        XCTAssertEqual(line, "bin loupe=left-alone-not-symlink loupe-apksim-enc=left-alone-other-target loupe-apksim-capture.dylib=created")
        XCTAssertFalse(line.contains(root.path))
        XCTAssertFalse(line.contains("homebrew"))
    }

    func testAFailedLinkLogsAFixedCode() throws {
        try fm.createDirectory(at: bin, withIntermediateDirectories: true)
        try fm.setAttributes([.posixPermissions: 0o500], ofItemAtPath: bin.path)
        defer { try? fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: bin.path) }
        let steps = BinLinks.run(bin: bin, helpers: helpers)
        XCTAssertEqual(steps.map(\.outcome), [.failed(.symlink), .failed(.symlink), .failed(.symlink)])
        XCTAssertEqual(BinLinks.logLine(steps), "bin loupe=failed-symlink loupe-apksim-enc=failed-symlink loupe-apksim-capture.dylib=failed-symlink")
    }

    func testSkipsAHelperTheBundleLacks() throws {
        try fm.removeItem(at: helpers.appendingPathComponent("loupe-apksim-capture.dylib"))
        let steps = BinLinks.run(bin: bin, helpers: helpers)
        XCTAssertEqual(steps.map(\.outcome), [.created, .created, .noHelper])
        XCTAssertNil(dest("loupe-apksim-capture.dylib"))
    }

    func testPlanWritesNothing() {
        XCTAssertEqual(BinLinks.plan(bin: bin, helpers: helpers).map(\.outcome), [.created, .created, .created])
        XCTAssertFalse(fm.fileExists(atPath: bin.path))
    }

    func testRecognisesLoupeAppHelperPaths() {
        XCTAssertTrue(BinLinks.isLoupeAppHelper("/Applications/Loupe.app/Contents/Helpers/loupe", name: "loupe"))
        XCTAssertFalse(BinLinks.isLoupeAppHelper("/Applications/Loupe.app/Contents/Helpers/loupe", name: "loupe-apksim-enc"))
        XCTAssertFalse(BinLinks.isLoupeAppHelper("/opt/homebrew/bin/loupe", name: "loupe"))
        XCTAssertFalse(BinLinks.isLoupeAppHelper("Helpers/loupe", name: "loupe"))
    }
}
