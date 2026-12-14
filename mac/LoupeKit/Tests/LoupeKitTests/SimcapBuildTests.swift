import XCTest
@testable import LoupeKit

final class SimcapBuildTests: XCTestCase {
    var root: URL!
    var paths: LoupePaths!
    var source: URL!
    let fm = FileManager.default

    override func setUpWithError() throws {
        root = fm.temporaryDirectory.appendingPathComponent("loupekit-\(UUID().uuidString)", isDirectory: true)
        paths = LoupePaths(home: root)
        source = root.appendingPathComponent("bundle/simcap-src", isDirectory: true)
        try write("all:", source.appendingPathComponent("Makefile"))
    }

    override func tearDownWithError() throws {
        try? fm.removeItem(at: root)
    }

    func write(_ text: String, _ url: URL, mode: Int = 0o644) throws {
        try fm.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data(text.utf8).write(to: url)
        try fm.setAttributes([.posixPermissions: mode], ofItemAtPath: url.path)
    }

    func read(_ url: URL) -> String? { (try? Data(contentsOf: url)).map { String(decoding: $0, as: UTF8.self) } }

    /// Stands in for `make simcap`: leaves a binary where the Makefile does.
    func fakeMake(_ work: URL) -> Int32 {
        (try? write("fresh", work.appendingPathComponent(".build/simcap"), mode: 0o755)) == nil ? 2 : 0
    }

    var sentinels: [URL] {
        [paths.support.appendingPathComponent("simcap-src/mine"), paths.simcapDir.appendingPathComponent("simcap.new")]
    }

    /// Names a build leaves behind beyond the installed simcap.
    func leftovers() -> [String] {
        let a = (try? fm.contentsOfDirectory(atPath: paths.support.path)) ?? []
        let b = (try? fm.contentsOfDirectory(atPath: paths.simcapDir.path)) ?? []
        return (a + b).filter { $0.hasPrefix(".simcap-") }
    }

    func testAFileTheAppDidntBuildStaysInPlace() throws {
        for s in sentinels { try write("person's", s) }
        try write("not ours", paths.simcap, mode: 0o644)

        let failure = SimcapBuild.run(source: source, paths: paths, replacing: false, make: fakeMake)

        XCTAssertEqual(failure, .occupied)
        XCTAssertEqual(read(paths.simcap), "not ours")
        for s in sentinels { XCTAssertEqual(read(s), "person's", s.lastPathComponent) }
        XCTAssertEqual(leftovers(), [])
    }

    func testABuildLeavesNamesItDidntMakeAlone() throws {
        for s in sentinels { try write("person's", s) }

        let failure = SimcapBuild.run(source: source, paths: paths, replacing: false, make: fakeMake)

        XCTAssertNil(failure)
        XCTAssertEqual(read(paths.simcap), "fresh")
        XCTAssertTrue(fm.isExecutableFile(atPath: paths.simcap.path))
        for s in sentinels { XCTAssertEqual(read(s), "person's", s.lastPathComponent) }
        XCTAssertEqual(leftovers(), [])
    }

    func testARebuildReplacesTheAppsOwnBuild() throws {
        try write("old build", paths.simcap, mode: 0o755)
        XCTAssertNil(SimcapBuild.run(source: source, paths: paths, replacing: true, make: fakeMake))
        XCTAssertEqual(read(paths.simcap), "fresh")
        XCTAssertEqual(leftovers(), [])
    }

    func testAFailedMakeCleansUpOnlyItsOwnWork() throws {
        for s in sentinels { try write("person's", s) }
        XCTAssertEqual(SimcapBuild.run(source: source, paths: paths, replacing: false) { _ in 2 }, .make(status: 2))
        XCTAssertFalse(fm.fileExists(atPath: paths.simcap.path))
        for s in sentinels { XCTAssertEqual(read(s), "person's", s.lastPathComponent) }
        XCTAssertEqual(leftovers(), [])
    }

    func testOccupiedTextCarriesNoPath() {
        XCTAssertFalse(SimcapFailure.occupied.menuText.contains("/"))
        XCTAssertEqual(SimcapFailure.occupied.code, "occupied")
    }
}
