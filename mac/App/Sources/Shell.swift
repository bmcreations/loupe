import Foundation

/// A failed command. Its description names the tool and its exit status
/// only: what it printed can carry paths and hosts, so it never reaches a
/// log line or the menu.
struct CommandFailed: LocalizedError, LogCoded {
    let command: String
    let status: Int32
    let output: String
    var tool: String { command.split(separator: " ").first.map(String.init) ?? "command" }
    var errorDescription: String? { "\(tool) exited \(status)" }
    var logCode: String { "\(tool)-exit-\(status)" }
}

/// Runs a command to completion and returns its combined output. Never call
/// it on the main thread: waiting spins nothing, but it blocks the menu.
func runProcess(_ path: String, _ args: [String], env: [String: String]? = nil) throws -> String {
    let p = Process()
    p.executableURL = URL(fileURLWithPath: path)
    p.arguments = args
    if let env { p.environment = env }
    let pipe = Pipe()
    p.standardOutput = pipe
    p.standardError = pipe
    try p.run()
    let data = pipe.fileHandleForReading.readDataToEndOfFile()
    p.waitUntilExit()
    let output = String(decoding: data, as: UTF8.self)
    guard p.terminationStatus == 0 else {
        throw CommandFailed(command: ([URL(fileURLWithPath: path).lastPathComponent] + args).joined(separator: " "),
                            status: p.terminationStatus, output: output)
    }
    return output
}
