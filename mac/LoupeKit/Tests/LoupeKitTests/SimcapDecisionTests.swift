import XCTest
@testable import LoupeKit

final class SimcapDecisionTests: XCTestCase {
    func decide(source: Bool = true, xcode: String?? = .some("17A400"), inPlace: Bool = true,
                ref: String? = "abc", recordedXcode: String? = "17A400", bundled: String? = "abc") -> SimcapDecision {
        SimcapDecision.decide(hasSource: source, xcodeBuild: xcode, executableInPlace: inPlace,
                              recordedRef: ref, recordedXcode: recordedXcode, bundledRef: bundled)
    }

    func testNothingToBuildWith() {
        XCTAssertEqual(decide(source: false), .none)
        XCTAssertEqual(decide(xcode: .none), .none)
    }

    func testBuildsWhatIsMissingOrStale() {
        XCTAssertEqual(decide(inPlace: false), .build(.missing))
        XCTAssertEqual(decide(inPlace: false, ref: nil, recordedXcode: nil), .build(.missing))
        XCTAssertEqual(decide(ref: "old"), .build(.sourceChanged))
        XCTAssertEqual(decide(recordedXcode: "16C5032a"), .build(.xcodeChanged))
        XCTAssertEqual(decide(), .none)
    }

    /// Nothing recorded and a simcap in place: the first import of Handset's.
    /// Kept whether the bundled source or the Xcode build would have differed.
    func testAdoptsAMigratedSimcap() {
        XCTAssertEqual(decide(ref: nil, recordedXcode: nil), .adopt)
        XCTAssertEqual(decide(ref: nil, recordedXcode: nil, bundled: "new"), .adopt)
        XCTAssertEqual(decide(xcode: .some("18A1"), ref: nil, recordedXcode: nil), .adopt)
        XCTAssertEqual(decide(xcode: .some(nil), ref: nil, recordedXcode: nil), .adopt)
    }

    func testFailureTextCarriesNoOutput() {
        for f in [SimcapFailure.noXcode, .copySource, .make(status: 2), .install] {
            XCTAssertFalse(f.menuText.contains("/"), f.menuText)
        }
        XCTAssertEqual(SimcapFailure.make(status: 2).code, "make-exit-2")
    }
}

/// The app and the agent both run the migration; the agent may not run
/// until later, when the login item waits for approval.
final class DelayedRegistrationTests: XCTestCase {
    var root: URL!
    var paths: LoupePaths!
    let fm = FileManager.default

    override func setUpWithError() throws {
        root = fm.temporaryDirectory.appendingPathComponent("loupekit-\(UUID().uuidString)", isDirectory: true)
        paths = LoupePaths(home: root)
        let simcap = paths.handsetSupport.appendingPathComponent("simcap/simcap")
        try fm.createDirectory(at: simcap.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data("handset's build".utf8).write(to: simcap)
        try fm.setAttributes([.posixPermissions: 0o755], ofItemAtPath: simcap.path)
    }

    override func tearDownWithError() throws {
        try? fm.removeItem(at: root)
    }

    func testTheAppImportsHandsetsSimcapBeforeDecidingAndTheAgentKeepsIt() throws {
        // The app launches; the agent hasn't run yet.
        XCTAssertFalse(fm.fileExists(atPath: paths.simcap.path))
        let app = Migration.runOnce(paths: paths)
        XCTAssertEqual(app.steps.first { $0.name == "simcap" }?.outcome, .copied)
        let decision = SimcapDecision.decide(hasSource: true, xcodeBuild: .some("17A400"),
                                             executableInPlace: fm.isExecutableFile(atPath: paths.simcap.path),
                                             recordedRef: nil, recordedXcode: nil, bundledRef: "abc")
        XCTAssertEqual(decision, .adopt)

        // Approved later: the agent's run finds it settled and leaves it.
        let agent = Migration.runOnce(paths: paths)
        XCTAssertEqual(agent.steps.first { $0.name == "simcap" }?.outcome, .settled)
        XCTAssertEqual(try Data(contentsOf: paths.simcap), Data("handset's build".utf8))
    }

    func testDecidingBeforeTheMigrationWouldHaveBuiltOverIt() {
        // Why the app runs the migration first: without it, nothing is in place.
        XCTAssertEqual(SimcapDecision.decide(hasSource: true, xcodeBuild: .some("17A400"),
                                             executableInPlace: fm.isExecutableFile(atPath: paths.simcap.path),
                                             recordedRef: nil, recordedXcode: nil, bundledRef: "abc"),
                       .build(.missing))
    }
}

final class AppLogTests: XCTestCase {
    struct Coded: LogCoded { var logCode: String { "launchctl-exit-5" } }

    func testGateCodesComeFromWhatWasRead() {
        let app = VersionInfo(version: "1", protocolVersion: nil, minProtocol: nil, capabilities: nil, distribution: "app")
        let brew = VersionInfo(version: "1", protocolVersion: nil, minProtocol: nil, capabilities: nil, distribution: "brew")
        XCTAssertEqual(AppLog.gateCode(served: .failed("connect to secret-host.ts.net: refused"), claims: nil), "server-unreadable")
        XCTAssertEqual(AppLog.gateCode(served: .loupe(app), claims: .failed("/Users/me/x: Error")), "claims-unreadable")
        XCTAssertEqual(AppLog.gateCode(served: .loupe(app), claims: .count(2)), "claims-held")
        XCTAssertEqual(AppLog.gateCode(served: .loupe(brew), claims: .count(0)), "not-loupe-app")
        XCTAssertEqual(AppLog.holdCode("loupe-starting", served: .nobody, claims: nil), "loupe-starting")
        XCTAssertEqual(AppLog.holdCode("couldn't read device claims: /Users/me", served: .loupe(app), claims: .failed("/Users/me")), "claims-unreadable")
    }

    func testFailuresLogACode() {
        XCTAssertEqual(AppLog.failure(Coded()), "launchctl-exit-5")
        let ns = NSError(domain: "SMAppServiceErrorDomain", code: 1, userInfo: [NSLocalizedDescriptionKey: "/Users/me/secret"])
        XCTAssertEqual(AppLog.failure(ns), "SMAppService-1")
        let posix = NSError(domain: NSPOSIXErrorDomain, code: 13, userInfo: [NSFilePathErrorKey: "/Users/me"])
        XCTAssertEqual(AppLog.failure(posix), "NSPOSIX-13")
    }

    func testRestartLines() {
        XCTAssertEqual(AppLog.restart(.restart([.simcap, .update], pid: 4242)), "restart simcap,update: kickstart")
        XCTAssertEqual(AppLog.restart(.drop([.update], "other-plist")), "restart update: dropped, other-plist")
        XCTAssertNil(AppLog.restart(.wait("couldn't ask loupe for its version: secret-host")))
    }
}
