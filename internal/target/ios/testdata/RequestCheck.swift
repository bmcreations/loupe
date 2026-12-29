// Standalone debug fixture for a physical iPhone. This target contains no
// production login, LocalAuthentication calls or credentials.
#if DEBUG
import SwiftUI
@MainActor
final class TestPrompt: ObservableObject {
    @Published private(set) var message = "Open this app from Handset with Face ID Test enabled."
    @Published private(set) var waiting = false
    private let launchRun = ProcessInfo.processInfo.environment["LOUPE_DEBUG_TEST_RUN"] ?? ""
    private let localRun = UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
    private var run: String { automatic ? localRun : launchRun }
    private var login = false
    var automatic: Bool { checkout && launchRun.isEmpty }
    private let directory = URL.cachesDirectory
    private var task: Task<Void, Never>?
    private var received = ""
    var checkout: Bool { Bundle.main.bundleIdentifier == "dev.bmcreations.loupe.requestcheck.checkout" }
    var enabled: Bool { run.count == 32 && run.allSatisfy(\.isHexDigit) }

    struct Status: Codable {
        let run: String
        let pid: Int32
        let requestID: String
        let received: String
        let order: String?
        let automatic: Bool
        let expires: Int
    }
    struct Reply: Codable {
        let run, requestID, result: String
    }

    init() {
        if enabled && publish("") { message = "Ready" }
    }

    private func publish(_ id: String) -> Bool {
        do {
            let state = Status(run: run, pid: getpid(), requestID: id, received: received, order: checkout ? (login ? "sign-in-v1" : "canvas-tote-usd-2400-v1") : nil,
                               automatic: automatic, expires: id.isEmpty ? 0 : Int(Date().timeIntervalSince1970) + 30)
            try JSONEncoder().encode(state).write(to: directory.appendingPathComponent("loupe-test-status.json"), options: .atomic)
            return true
        } catch {
            message = "Couldn’t publish the test request."
            return false
        }
    }

    func cancel() {
        task?.cancel()
        task = nil
        if waiting && publish("") { message = checkout && !login ? "Checkout canceled" : "Canceled" }
        waiting = false
    }

    func start(delay: Int, login: Bool = false) {
        guard enabled, !waiting, !login || automatic else { return }
        self.login = login
        waiting = true
        task = Task {
            defer { if !Task.isCancelled { waiting = false } }
            guard !Task.isCancelled else { return }
            for second in (0..<delay).reversed() {
                message = "Go Home on the Handset phone · \(second + 1)s"
                do { try await Task.sleep(for: .seconds(1)) } catch { return }
            }
            guard !Task.isCancelled, UIApplication.shared.applicationState == .active else { return }
            let id = UUID().uuidString
            let replyURL = directory.appendingPathComponent("loupe-test-reply.json")
            try? FileManager.default.removeItem(at: replyURL)
            guard publish(id) else { return }
            message = "Waiting for Handset"
            let deadline = ContinuousClock.now.advanced(by: .seconds(30))
            while !Task.isCancelled && .now < deadline {
                if UIApplication.shared.applicationState == .active,
                   let data = try? Data(contentsOf: replyURL), data.count < 1024,
                   let reply = try? JSONDecoder().decode(Reply.self, from: data),
                   reply.run == run, reply.requestID == id, (reply.result == "login") == login {
                    let outcome: String
                    switch (checkout, reply.result) {
                    case (true, "login"): outcome = "Signed in"
                    case (false, "simulatedMatch"): outcome = "Test matched"
                    case (true, "approve"): outcome = "Test order complete"
                    case (true, "decline"): outcome = "Card declined"
                    case (true, "cancel"): outcome = "Checkout canceled"
                    default:
                        try? await Task.sleep(for: .milliseconds(100))
                        continue
                    }
                    received = id
                    if publish("") { message = outcome }
                    // The next request removes this reply before publishing its ID.
                    if !automatic { try? FileManager.default.removeItem(at: replyURL) }
                    return
                }
                do { try await Task.sleep(for: .milliseconds(100)) } catch { return }
            }
            if !Task.isCancelled && publish("") { message = "Request expired" }
        }
    }
}

@main
struct RequestCheck: App {
    @StateObject private var test = TestPrompt()
    @Environment(\.scenePhase) private var phase

    var body: some Scene {
        WindowGroup {
            if test.checkout && test.enabled {
                NavigationStack {
                    List {
                        if test.automatic && !test.waiting {
                            Section {
                                Button("Sign In") { test.start(delay: 0, login: true) }
                            } footer: { Text("Simulate a sign-in with Handset. No account required.") }
                        }
                        Section("Test order") {
                            Label("Canvas tote", systemImage: "bag")
                            LabeledContent("Shipping", value: "Free")
                            LabeledContent("Total", value: "$24.00").font(.headline)
                        }
                        Section {
                            if test.message != "Ready" { Text(test.message).font(.headline) }
                            if test.waiting {
                                Button("Cancel", action: test.cancel)
                            } else {
                                Button(test.automatic ? "Place Test Order" : "Request Confirmation") { test.start(delay: 0) }
                                Button("Request in 15 Seconds") { test.start(delay: 15) }
                            }
                        } header: { Text("Confirm in Handset") } footer: {
                            Text("Simulated checkout. No wallet or charge.")
                        }
                    }.navigationTitle(test.automatic ? "RequestCheck" : "Checkout")
                }
            } else {
                prompt
            }
        }
        .onChange(of: phase) { _, state in if state != .active { test.cancel() } }
    }

    private var prompt: some View {
        VStack(spacing: 18) {
            Image(systemName: "iphone").font(.largeTitle)
            Text("Face ID Test").font(.title.bold())
            Text("Simulated result only").foregroundStyle(.secondary)
            Text(test.message).font(.headline).monospacedDigit()
            if test.waiting {
                Button("Cancel Test") { test.cancel() }.buttonStyle(.bordered)
            } else if test.enabled {
                Button("Request Now") { test.start(delay: 0) }.buttonStyle(.borderedProminent)
                Button("Start 15-second test") { test.start(delay: 15) }.buttonStyle(.bordered)
            }
        }.padding().multilineTextAlignment(.center)
    }
}
#endif
