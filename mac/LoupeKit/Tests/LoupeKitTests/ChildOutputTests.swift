import XCTest
@testable import LoupeKit

/// The agent execs loupe after pointing its own stdout and stderr at the
/// persistent log. Whatever loupe writes must not land there: a Go error
/// about an unreadable certificate names the file, and so the host.
final class ChildOutputTests: XCTestCase {
    func testAChildsRawOutputStaysOutOfTheAgentLog() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("loupekit-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let log = dir.appendingPathComponent("loupe.log")

        fflush(stdout); fflush(stderr)
        let savedOut = dup(STDOUT_FILENO), savedErr = dup(STDERR_FILENO)
        let fd = open(log.path, O_WRONLY | O_CREAT | O_APPEND, 0o600)
        XCTAssertGreaterThanOrEqual(fd, 0)
        dup2(fd, STDOUT_FILENO); dup2(fd, STDERR_FILENO); close(fd)

        // The agent's own fixed line, still in stdio's buffer at exec time.
        print("loupe-agent: serving on the tailnet")
        let kept = ChildOutput.detach()

        // What the bundled server prints when tls/ holds a certificate it
        // can't open (cmd/loupe's webtransport warning), plus the host.
        let script = "echo 'warning: webtransport disabled: open /Users/x/Library/Application Support/loupe/tls/secret-host.tailnet.ts.net.crt: permission denied' >&2; echo secret-host.tailnet.ts.net"
        var pid: pid_t = 0
        let argv: [UnsafeMutablePointer<CChar>?] = [strdup("/bin/sh"), strdup("-c"), strdup(script), nil]
        let spawned = posix_spawn(&pid, "/bin/sh", nil, nil, argv, environ)
        var status: Int32 = 0
        if spawned == 0 { waitpid(pid, &status, 0) }
        argv.forEach { free($0) }
        if let kept, kept >= 0 { ChildOutput.write(AgentLog.execFailed(errno: ENOENT), to: kept) }

        fflush(stdout); fflush(stderr)
        dup2(savedOut, STDOUT_FILENO); dup2(savedErr, STDERR_FILENO)
        close(savedOut); close(savedErr)
        if let kept, kept >= 0 { close(kept) }

        XCTAssertEqual(spawned, 0)
        let text = String(decoding: try Data(contentsOf: log), as: UTF8.self)
        XCTAssertTrue(text.contains("loupe-agent: serving on the tailnet"), text)
        XCTAssertTrue(text.contains(AgentLog.execFailed(errno: ENOENT)), text)
        for leak in ["secret-host", "ts.net", "permission denied", "/Users", "webtransport"] {
            XCTAssertFalse(text.contains(leak), "\(leak) in the agent log")
        }
    }
}
