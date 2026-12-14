import Foundation

/// What loupe inherits when the agent execs it.
///
/// The agent points its own stdout and stderr at the persistent log, where it
/// writes fixed lines only. loupe's own output can name a host or a path (a
/// Go error about a certificate it can't open carries the file name), so
/// before the exec both descriptors move to /dev/null.
enum ChildOutput {
    /// Flushes the agent's buffered lines into the log, then points stdout
    /// and stderr at /dev/null. Returns a close-on-exec copy of the log
    /// descriptor for a line after a failed exec (-1 if it couldn't be
    /// made), or nil when /dev/null couldn't be opened and nothing moved: the
    /// caller must not exec then.
    static func detach() -> Int32? {
        fflush(stdout)
        fflush(stderr)
        let null = open("/dev/null", O_WRONLY | O_CLOEXEC)
        guard null >= 0 else { return nil }
        defer { close(null) }
        let kept = fcntl(STDERR_FILENO, F_DUPFD_CLOEXEC, 3)
        guard dup2(null, STDOUT_FILENO) >= 0, dup2(null, STDERR_FILENO) >= 0 else {
            // Put back what moved, so the caller's line reaches the log.
            if kept >= 0 { dup2(kept, STDOUT_FILENO); dup2(kept, STDERR_FILENO); close(kept) }
            return nil
        }
        return kept
    }

    /// One fixed line to a descriptor `detach` kept.
    static func write(_ line: String, to fd: Int32) {
        guard fd >= 0 else { return }
        let bytes = Array((line + "\n").utf8)
        _ = bytes.withUnsafeBufferPointer { Darwin.write(fd, $0.baseAddress, $0.count) }
    }
}

extension AgentLog {
    static let detachFailed = "loupe-agent: couldn't move loupe's output off the log; not starting it"
}
