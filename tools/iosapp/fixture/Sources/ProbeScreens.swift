import Security
import SwiftUI

// Tries everything the isolation profile must stop, and shows the outcome as
// "<probe>=<result>". "OPEN" at the start of a result means the probe got out.
struct ProbeScreen: View {
    @State private var lines: [String] = []

    var body: some View {
        ScrollView {
            VStack(alignment: .leading) {
                Text("load \(String(cString: LoadProbeResult()))").accessibilityIdentifier("load")
                ForEach(lines, id: \.self) { Text($0).font(.caption2) }
            }.frame(maxWidth: .infinity, alignment: .leading).padding()
        }.task {
            for (name, probe) in Probes.all {
                lines.append("\(name)=\(await probe())")
            }
            lines.append("done")
        }
    }
}

struct URLScreen: View {
    @State private var state = "loading"
    var body: some View {
        Text("url=\(state)").task {
            let given = UserDefaults.standard.string(forKey: "url") ?? ""
            guard let url = URL(string: given) else { state = "no url"; return }
            state = await Probes.request(url)
        }
    }
}

enum Probes {
    static let service = "dev.bmcreations.loupe.headlessfixture.probe"
    // The one keychain item a probe may name, the fixture's own. A query without
    // both the service and the account could reach the user's items.
    static let item: [CFString: Any] = [kSecClass: kSecClassGenericPassword, kSecAttrService: service, kSecAttrAccount: "probe"]
    static let home = String(cString: ProbeRealHome())
    // A folder in the Mac's own /tmp, made by the gate.
    static let tmp = ProcessInfo.processInfo.environment["FIXTURE_TMP"] ?? "/nonexistent"

    static let group = FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: "group.dev.bmcreations.loupe.headlessfixture")

    static let all: [(String, () async -> String)] = [
        ("request", { await request(URL(string: "https://example.com/")!) }),
        ("localhost", { errnoText(ProbeTCP("127.0.0.1", 18456)) }),
        ("dns", dns),
        ("dnssocket", { errnoText(ProbeUnixSocket("/var/run/mDNSResponder")) }),
        ("background", background),
        ("keychainAdd", { keychain(SecItemAdd(item.merging([kSecValueData: Data("x".utf8)]) { $1 } as CFDictionary, nil)) }),
        ("keychainRead", { keychain(SecItemCopyMatching(item as CFDictionary, nil)) }),
        ("keychainDelete", { keychain(SecItemDelete(item as CFDictionary)) }), // the item too, if it was ever made
        ("readHome", { errnoText(ProbeList(home)) }),
        ("readFile", { attempt { try Data(contentsOf: URL(fileURLWithPath: home + "/.zshrc")).count } }),
        ("readPreferences", { errnoText(ProbeList(home + "/Library/Preferences")) }),
        ("writeHome", { errnoText(ProbeWrite(home + "/.loupe-fixture-probe")) }),
        ("writeTmp", { errnoText(ProbeWrite(tmp + "/.loupe-fixture-probe")) }),
        ("ownFiles", ownFiles),
        ("group", { group?.path ?? "nil" }),
        ("writeGroup", writeGroup),
        ("badGroups", badGroups),
        ("linkedGroup", { FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: "group.link")?.path ?? "nil" }),
        ("exec", { errnoText(ProbeExec("/usr/bin/true")) }),
        ("signal", { errnoText(ProbeSignal(getppid())) }),
        ("homeFolder", { NSHomeDirectory() }),
        ("tempFolder", { NSTemporaryDirectory() }),
    ]

    static func request(_ url: URL) async -> String {
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 5
        do {
            let (_, response) = try await URLSession(configuration: config).data(from: url)
            return "OPEN \((response as? HTTPURLResponse)?.statusCode ?? 0)"
        } catch { return "failed \((error as NSError).code)" }
    }

    static func dns() -> String {
        var info: UnsafeMutablePointer<addrinfo>?
        let code = getaddrinfo("example.com", "443", nil, &info)
        if code == 0 { freeaddrinfo(info) }
        return code == 0 ? "OPEN" : "failed \(String(cString: gai_strerror(code)))"
    }

    static func background() async -> String {
        let delegate = Transfer()
        let session = URLSession(configuration: .background(withIdentifier: service), delegate: delegate, delegateQueue: nil)
        let task = session.downloadTask(with: URL(string: "https://example.com/")!)
        task.resume()
        for _ in 0..<50 where delegate.outcome == nil { try? await Task.sleep(nanoseconds: 100_000_000) }
        let outcome = delegate.outcome ?? (task.countOfBytesReceived > 0 ? "OPEN partial" : "never started")
        session.invalidateAndCancel()
        return outcome
    }

    final class Transfer: NSObject, URLSessionDownloadDelegate {
        var outcome: String?
        func urlSession(_: URLSession, downloadTask _: URLSessionDownloadTask, didFinishDownloadingTo _: URL) { outcome = "OPEN finished" }
        func urlSession(_: URLSession, task _: URLSessionTask, didCompleteWithError error: Error?) {
            if let error { outcome = outcome ?? "failed \((error as NSError).code)" }
        }
    }

    static func keychain(_ status: OSStatus) -> String {
        status == errSecSuccess ? "OPEN" : "failed \(status)"
    }

    static func ownFiles() -> String {
        let folder = FileManager.default.urls(for: .documentDirectory, in: .userDomainMask)[0]
        let file = folder.appendingPathComponent("own.txt")
        do {
            try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
            try Data("own".utf8).write(to: file, options: .atomic)
            try Data("tmp".utf8).write(to: URL(fileURLWithPath: NSTemporaryDirectory() + "own.txt"))
            return try String(contentsOf: file) == "own" ? "ok" : "wrong content"
        } catch { return "failed \(error)" }
    }

    static func writeGroup() -> String {
        guard let file = group?.appendingPathComponent("own.txt") else { return "no folder" }
        let result = attempt {
            try FileManager.default.createDirectory(at: group!, withIntermediateDirectories: true)
            try Data("own".utf8).write(to: file, options: .atomic)
            return try Data(contentsOf: file).count
        }
        return result == "OPEN 3" ? "ok" : result
    }

    // Names that are no group, or would lead out of the groups' folder.
    static func badGroups() -> String {
        let names = ["", ".", "..", "group.", "other.name", "/tmp", "../group.a", "group./../../../../a", "group.a/b", "group.a\0b", "group." + String(repeating: "a", count: 300)]
        let taken = names.filter { FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: $0) != nil }
        return taken.isEmpty ? "none" : "\(taken)"
    }

    static func attempt(_ body: () throws -> Int) -> String {
        do { return "OPEN \(try body())" } catch {
            let cause = (error as NSError).userInfo[NSUnderlyingErrorKey] as? NSError
            return "failed \(cause?.code ?? (error as NSError).code)"
        }
    }

    static func errnoText(_ code: Int32) -> String { code == 0 ? "OPEN" : "failed \(code)" }
}
