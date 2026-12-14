import XCTest
@testable import LoupeKit

final class MigrationTests: XCTestCase {
    var root: URL!
    var paths: LoupePaths!
    let fm = FileManager.default

    override func setUpWithError() throws {
        root = fm.temporaryDirectory.appendingPathComponent("loupekit-\(UUID().uuidString)", isDirectory: true)
        try fm.createDirectory(at: root, withIntermediateDirectories: true)
        paths = LoupePaths(home: root)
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

    func mode(_ url: URL) -> Int? { (try? fm.attributesOfItem(atPath: url.path)[.posixPermissions]) as? Int }

    /// Handset's directory as this Mac has it: the four agent names plus two
    /// a person made, which stay behind.
    func seedHandset() throws {
        let h = paths.handsetSupport
        try write("cert", h.appendingPathComponent("tls/mac.tailnet.ts.net.crt"))
        try write("key", h.appendingPathComponent("tls/mac.tailnet.ts.net.key"), mode: 0o600)
        try write(#"{"url":"https://mac.tailnet.ts.net:18456"}"#, h.appendingPathComponent("reach.json"))
        try write("", h.appendingPathComponent("loopback-only"))
        try write("binary", h.appendingPathComponent("simcap/simcap"), mode: 0o755)
        try write("old", h.appendingPathComponent("backups/one"))
        try write("old", h.appendingPathComponent("tls-m3-max-backup/x"))
    }

    func snapshot(_ dir: URL) -> [String: String] {
        var out: [String: String] = [:]
        // The enumerator can hand back /private/var/... for a /var/... root, so trim the
        // resolved root rather than the one passed in.
        let base = dir.resolvingSymlinksInPath().path
        guard let e = fm.enumerator(at: dir, includingPropertiesForKeys: nil) else { return out }
        for case let url as URL in e where !url.hasDirectoryPath {
            let path = url.resolvingSymlinksInPath().path
            let rel = path.hasPrefix(base) ? String(path.dropFirst(base.count)) : path
            out[rel] = "\(read(url) ?? "?")|\(mode(url) ?? -1)"
        }
        return out
    }

    func testCopiesAllFourWhenLoupeHasNone() throws {
        try seedHandset()
        let before = snapshot(paths.handsetSupport)
        let steps = Migration.run(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps.map(\.outcome), [.copied, .copied, .copied, .copied])
        XCTAssertEqual(read(paths.tls.appendingPathComponent("mac.tailnet.ts.net.key")), "key")
        XCTAssertEqual(mode(paths.tls.appendingPathComponent("mac.tailnet.ts.net.key")), 0o600)
        XCTAssertEqual(mode(paths.simcap), 0o755)
        XCTAssertTrue(fm.fileExists(atPath: paths.loopbackOnlyFlag.path))
        XCTAssertEqual(read(paths.migratedReach), #"{"url":"https://mac.tailnet.ts.net:18456"}"#)
        // The person's own entries stay in Handset's directory only.
        XCTAssertFalse(fm.fileExists(atPath: paths.support.appendingPathComponent("backups").path))
        XCTAssertFalse(fm.fileExists(atPath: paths.support.appendingPathComponent("tls-m3-max-backup").path))
        // Handset's directory is untouched, contents and modes.
        XCTAssertEqual(snapshot(paths.handsetSupport), before)
        // The copied names match the originals.
        for name in Migration.names {
            XCTAssertEqual(snapshot(paths.support.appendingPathComponent(name)),
                           snapshot(paths.handsetSupport.appendingPathComponent(name)), name)
        }
    }

    func testExistingNamesWinAndAreNotOverwritten() throws {
        try seedHandset()
        try write("loupe's own cert", paths.tls.appendingPathComponent("other.ts.net.crt"))
        try write(#"{"reason":"Turned off."}"#, paths.migratedReach)
        let steps = Migration.run(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps, [
            .init(name: "tls", outcome: .kept),
            .init(name: "reach.json", outcome: .kept),
            .init(name: "loopback-only", outcome: .copied),
            .init(name: "simcap", outcome: .copied),
        ])
        // Nothing merged into an existing directory.
        XCTAssertEqual(try fm.contentsOfDirectory(atPath: paths.tls.path), ["other.ts.net.crt"])
        XCTAssertEqual(read(paths.migratedReach), #"{"reason":"Turned off."}"#)
    }

    func testSecondRunCopiesNothing() throws {
        try seedHandset()
        _ = Migration.run(from: paths.handsetSupport, to: paths.support)
        try write(#"{"reason":"changed since"}"#, paths.migratedReach)
        let steps = Migration.run(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps.map(\.outcome), [.kept, .kept, .kept, .kept])
        XCTAssertEqual(read(paths.migratedReach), #"{"reason":"changed since"}"#)
    }

    func testNoHandsetDirectory() throws {
        let steps = Migration.run(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps.map(\.outcome), [.absent, .absent, .absent, .absent])
        XCTAssertFalse(fm.fileExists(atPath: paths.handsetSupport.path))
    }

    func testPartialHandsetDirectory() throws {
        try write("", paths.handsetSupport.appendingPathComponent("loopback-only"))
        let steps = Migration.run(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps.map(\.outcome), [.absent, .absent, .copied, .absent])
    }

    func testDanglingSymlinkCountsAsPresent() throws {
        try fm.createDirectory(at: paths.support, withIntermediateDirectories: true)
        try fm.createSymbolicLink(at: paths.simcapDir, withDestinationURL: root.appendingPathComponent("gone"))
        try seedHandset()
        let steps = Migration.run(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps.last, .init(name: "simcap", outcome: .kept))
    }

    func testLeftoverFromACrashIsReplacedNotKept() throws {
        try seedHandset()
        // A copy cut short last time, under the temporary name only.
        try write("half", paths.support.appendingPathComponent(".migrating-tls/partial"))
        let steps = Migration.run(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps.first, .init(name: "tls", outcome: .copied))
        XCTAssertFalse(fm.fileExists(atPath: paths.support.appendingPathComponent(".migrating-tls").path))
        XCTAssertFalse(fm.fileExists(atPath: paths.tls.appendingPathComponent("partial").path))
    }

    func testPlanWritesNothing() throws {
        try seedHandset()
        let steps = Migration.plan(from: paths.handsetSupport, to: paths.support)
        XCTAssertEqual(steps.map(\.outcome), [.copied, .copied, .copied, .copied])
        XCTAssertFalse(fm.fileExists(atPath: paths.support.path))
    }

    // MARK: runOnce

    func testRunOnceRecordsEachSettledName() throws {
        try seedHandset()
        let first = Migration.runOnce(paths: paths)
        XCTAssertEqual(first.steps.map(\.outcome), [.copied, .copied, .copied, .copied])
        XCTAssertFalse(first.loopbackUncertain)
        let record = try XCTUnwrap(read(paths.migrationRecord))
        XCTAssertEqual(record, #"{"settled":{"loopback-only":"copied","reach.json":"copied","simcap":"copied","tls":"copied"}}"#)
        // Handset's directory is still read-only to this code.
        XCTAssertFalse(fm.fileExists(atPath: paths.handsetSupport.appendingPathComponent(".handset-migration.json").path))
    }

    func testADeletedLoopbackFlagStaysDeleted() throws {
        try seedHandset()
        _ = Migration.runOnce(paths: paths)
        // The person turns tailnet serving back on.
        try fm.removeItem(at: paths.loopbackOnlyFlag)
        let second = Migration.runOnce(paths: paths)
        XCTAssertEqual(second.steps.map(\.outcome), [.settled, .settled, .settled, .settled])
        XCTAssertFalse(fm.fileExists(atPath: paths.loopbackOnlyFlag.path))
        XCTAssertFalse(second.loopbackUncertain)
        XCTAssertEqual(Migration.planOnce(paths: paths).steps.map(\.outcome), [.settled, .settled, .settled, .settled])
    }

    func testAFailedNameIsTriedAgainAndTheRestAreNot() throws {
        try seedHandset()
        // Handset's simcap can't be read this time.
        let simcapSource = paths.handsetSupport.appendingPathComponent("simcap")
        try fm.setAttributes([.posixPermissions: 0o000], ofItemAtPath: simcapSource.path)
        let first = Migration.runOnce(paths: paths)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: simcapSource.path)
        XCTAssertEqual(first.steps.map(\.outcome), [.copied, .copied, .copied, .failed(.copy)])
        XCTAssertFalse(fm.fileExists(atPath: paths.simcapDir.path))
        try fm.removeItem(at: paths.loopbackOnlyFlag)

        // Loupe.app's launch decision between the two starts. A build here
        // would put a simcap in place, and the next migration would keep it
        // over Handset's.
        let decision = SimcapDecision.decide(hasSource: true, xcodeBuild: "17A1", executableInPlace: false,
                                             recordedRef: nil, recordedXcode: nil, bundledRef: "abc",
                                             migrationPending: first.pending("simcap"))
        if case .build = decision { try write("built", paths.simcap, mode: 0o755) }
        XCTAssertEqual(decision, .waitForMigration)

        let second = Migration.runOnce(paths: paths)
        XCTAssertEqual(second.steps.map(\.outcome), [.settled, .settled, .settled, .copied])
        XCTAssertEqual(read(paths.simcap), "binary")
        XCTAssertFalse(fm.fileExists(atPath: paths.loopbackOnlyFlag.path))
    }

    func testAFailedTLSCopyKeepsTheAgentFromIssuingACertificate() throws {
        try seedHandset()
        try fm.removeItem(at: paths.handsetSupport.appendingPathComponent("loopback-only"))
        let tlsSource = paths.handsetSupport.appendingPathComponent("tls")
        try fm.setAttributes([.posixPermissions: 0o000], ofItemAtPath: tlsSource.path)
        let first = Migration.runOnce(paths: paths)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: tlsSource.path)
        XCTAssertEqual(first.steps.first { $0.name == "tls" }?.outcome, .failed(.copy))

        // The agent's reach decision between the two starts. Issuing a
        // certificate creates tls/, which the next migration would keep.
        let hold = AgentReach.hold(loopbackFlag: Migration.presence(paths.loopbackOnlyFlag),
                                   tls: Migration.presence(paths.tls), migration: first)
        if hold == nil { try write("issued", paths.tls.appendingPathComponent("mac.tailnet.ts.net.crt")) }
        XCTAssertEqual(hold, .migrationPending)

        let second = Migration.runOnce(paths: paths)
        XCTAssertEqual(second.steps.first { $0.name == "tls" }?.outcome, .copied)
        XCTAssertEqual(read(paths.tls.appendingPathComponent("mac.tailnet.ts.net.crt")), "cert")
        XCTAssertNil(AgentReach.hold(loopbackFlag: Migration.presence(paths.loopbackOnlyFlag),
                                     tls: Migration.presence(paths.tls), migration: second))
    }

    func testAnUnreadableRecordHoldsTLSOnlyWhileLoupeHasNone() throws {
        try write("not json", paths.migrationRecord)
        let result = Migration.runOnce(paths: paths)
        XCTAssertTrue(result.pending("tls"))
        XCTAssertEqual(AgentReach.hold(loopbackFlag: .missing, tls: .missing, migration: result), .migrationPending)
        XCTAssertEqual(AgentReach.hold(loopbackFlag: .missing, tls: .unknown, migration: result), .migrationPending)
        // loupe's own tls/ wins over Handset's whatever the record says, so
        // a certificate there keeps serving on the tailnet.
        try write("cert", paths.tls.appendingPathComponent("mac.tailnet.ts.net.crt"))
        XCTAssertNil(AgentReach.hold(loopbackFlag: .missing, tls: Migration.presence(paths.tls), migration: result))
    }

    func testAFlagThatCantBeLookedUpHoldsLoopback() {
        let clean = Migration.Result(steps: Migration.names.map { Migration.Step(name: $0, outcome: .settled) },
                                     loopbackUncertain: false)
        XCTAssertEqual(AgentReach.hold(loopbackFlag: .unknown, tls: .missing, migration: clean), .turnedOff)
        XCTAssertEqual(AgentReach.hold(loopbackFlag: .present, tls: .missing, migration: clean), .turnedOff)
        XCTAssertNil(AgentReach.hold(loopbackFlag: .missing, tls: .missing, migration: clean))
    }

    func testAnUnsearchableHandsetDirectorySettlesNothingAndHoldsLoopback() throws {
        try seedHandset()
        let handset = paths.handsetSupport
        try fm.setAttributes([.posixPermissions: 0o000], ofItemAtPath: handset.path)
        let blocked = Migration.runOnce(paths: paths)
        let blockedPlan = Migration.planOnce(paths: paths)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: handset.path)
        XCTAssertEqual(blocked.steps.map(\.outcome), Array(repeating: .failed(.stat), count: 4))
        XCTAssertTrue(blocked.loopbackUncertain, "Handset's flag can't be ruled out")
        XCTAssertEqual(blockedPlan.steps.map(\.outcome), Array(repeating: .failed(.stat), count: 4))
        XCTAssertFalse(fm.fileExists(atPath: paths.loopbackOnlyFlag.path))
        XCTAssertTrue(Migration.names.allSatisfy(blocked.pending))

        let next = Migration.runOnce(paths: paths)
        XCTAssertEqual(next.steps.map(\.outcome), [.copied, .copied, .copied, .copied])
        XCTAssertTrue(fm.fileExists(atPath: paths.loopbackOnlyFlag.path))
        XCTAssertEqual(read(paths.simcap), "binary")
    }

    func testPresenceTellsMissingFromUnknown() throws {
        let dir = root.appendingPathComponent("p", isDirectory: true)
        try write("x", dir.appendingPathComponent("file"))
        XCTAssertEqual(Migration.presence(dir.appendingPathComponent("file")), .present)
        XCTAssertEqual(Migration.presence(dir.appendingPathComponent("none")), .missing)
        XCTAssertEqual(Migration.presence(dir.appendingPathComponent("file/below")), .missing, "ENOTDIR")
        try fm.setAttributes([.posixPermissions: 0o000], ofItemAtPath: dir.path)
        defer { try? fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: dir.path) }
        XCTAssertEqual(Migration.presence(dir.appendingPathComponent("file")), .unknown)
        XCTAssertEqual(Migration.presence(dir.appendingPathComponent("none")), .unknown)
    }

    func testAFailedLoopbackCopyHoldsLoopbackForThisStartOnly() throws {
        try seedHandset()
        // A directory in place of the destination's temp name makes the
        // copy fail without touching Handset's flag.
        try fm.createDirectory(at: paths.support, withIntermediateDirectories: true)
        try fm.setAttributes([.posixPermissions: 0o500], ofItemAtPath: paths.support.path)
        let held = Migration.runOnce(paths: paths)
        try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: paths.support.path)
        XCTAssertTrue(held.loopbackUncertain)
        XCTAssertFalse(fm.fileExists(atPath: paths.loopbackOnlyFlag.path), "uncertainty is never written as a flag")

        let next = Migration.runOnce(paths: paths)
        XCTAssertFalse(next.loopbackUncertain)
        XCTAssertEqual(next.steps.first { $0.name == "loopback-only" }?.outcome, .copied)
    }

    func testAnUnreadableRecordCopiesNothingAndHoldsLoopback() throws {
        try seedHandset()
        try write("not json", paths.migrationRecord)
        let result = Migration.runOnce(paths: paths)
        XCTAssertEqual(result.steps.map(\.outcome), Array(repeating: .failed(.record), count: 4))
        XCTAssertTrue(result.loopbackUncertain)
        XCTAssertFalse(fm.fileExists(atPath: paths.loopbackOnlyFlag.path))
        XCTAssertFalse(fm.fileExists(atPath: paths.tls.path))
        XCTAssertEqual(read(paths.migrationRecord), "not json")
    }

    func testTheLogLineCarriesNoPathOrHost() throws {
        try seedHandset()
        try write("x", paths.handsetSupport.appendingPathComponent("tls/secret-host.example.ts.net.crt"))
        try fm.createDirectory(at: paths.support, withIntermediateDirectories: true)
        try fm.setAttributes([.posixPermissions: 0o500], ofItemAtPath: paths.support.path)
        let result = Migration.runOnce(paths: paths)
        try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: paths.support.path)
        let line = Migration.logLine(result)
        XCTAssertTrue(line.hasPrefix("migration tls="), line)
        for leak in ["secret-host", "ts.net", root.path, "/", "Error", "permission"] {
            XCTAssertFalse(line.contains(leak), "\(leak) in \(line)")
        }
    }

    func testPathsStayUnderTheGivenHome() {
        for url in [paths.support, paths.handsetSupport, paths.logs, paths.log, paths.bin, paths.token, paths.simcap] {
            XCTAssertTrue(url.path.hasPrefix(root.path), url.path)
        }
        XCTAssertEqual(LoupePaths.resolveHome(environment: ["HOME": root.path]).path, root.path)
    }
}
