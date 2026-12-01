import SwiftUI

// A label reading "Ready" and a button that turns it into "Tapped".
@main
struct LoupeCIApp: App {
    var body: some Scene {
        WindowGroup {
            ContentView()
        }
    }
}

struct ContentView: View {
    @State private var tapped = false

    var body: some View {
        VStack(spacing: 24) {
            Text(tapped ? "Tapped" : "Ready")
                .font(.largeTitle)
            Button("Tap me") {
                tapped = true
            }
            .buttonStyle(.borderedProminent)
        }
    }
}
