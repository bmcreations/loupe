import SwiftUI

// Every control counts what reached it, in text a tree read can see. A count
// is 0 or 1 after one tap, so a control that fires twice shows it.
struct ControlScreen: View {
    @State private var button = 0
    @State private var toggle = 0
    @State private var picker = 0
    @State private var gesture = 0
    @State private var row = 0
    @State private var isOn = false
    @State private var theme = "Light"
    @State private var saved = UserDefaults.standard.string(forKey: "savedValue") ?? "none"

    var body: some View {
        VStack(spacing: 18) {
            Text("button=\(button) toggle=\(toggle) picker=\(picker) gesture=\(gesture) row=\(row)")
                .font(.footnote).accessibilityIdentifier("counts")
            Text("saved=\(saved)").font(.footnote).accessibilityIdentifier("saved")
            Button("Press me") { button += 1 }.accessibilityIdentifier("button")
            Toggle("Switch", isOn: $isOn).onChange(of: isOn) { _ in toggle += 1 }.accessibilityIdentifier("toggle")
            Picker("Theme", selection: $theme) { ForEach(["Light", "Dark"], id: \.self) { Text($0) } }
                .onChange(of: theme) { _ in picker += 1 }.accessibilityIdentifier("picker")
            Text("Gesture view").padding().background(.quaternary).onTapGesture { gesture += 1 }
                .accessibilityIdentifier("gesture")
            Button("Save preference") {
                let value = ProcessInfo.processInfo.environment["FIXTURE_PREFERENCE"] ?? "unset"
                UserDefaults.standard.set(value, forKey: "savedValue")
                saved = value
            }.accessibilityIdentifier("save")
            List(0..<30, id: \.self) { i in
                Button("Row \(i)") { row += 1 }.accessibilityIdentifier("row\(i)")
            }
        }.padding(.horizontal)
    }
}

// Known to crash in phone layout on the Mac, so it has a screen of its own.
struct StepperScreen: View {
    @State private var count = 0
    var body: some View { Stepper("Count \(count)", value: $count).padding() }
}

// A menu with an item the app loads only when the menu opens.
struct DeferredMenuScreen: UIViewControllerRepresentable {
    func updateUIViewController(_: UIViewController, context _: Context) {}
    func makeUIViewController(context _: Context) -> UIViewController {
        let button = UIButton(configuration: .filled())
        button.configuration?.title = "Menu"
        button.accessibilityIdentifier = "menu"
        button.showsMenuAsPrimaryAction = true
        button.menu = UIMenu(children: [
            UIAction(title: "Ready") { [weak button] _ in button?.configuration?.title = "Chose ready" },
            UIDeferredMenuElement { $0([UIAction(title: "Loaded") { _ in }]) },
        ])
        let controller = UIViewController()
        controller.view.backgroundColor = .systemBackground
        controller.view.addSubview(button)
        button.frame = CGRect(x: 101, y: 300, width: 200, height: 50)
        return controller
    }
}

// Plain buttons in a scroll view: a drag that starts on one scrolls and does
// not fire it.
struct DragScreen: View {
    @State private var fired = 0
    var body: some View {
        VStack {
            Text("fired=\(fired)").accessibilityIdentifier("fired")
            ScrollView {
                VStack(spacing: 12) {
                    ForEach(0..<40, id: \.self) { i in
                        Button { fired += 1 } label: {
                            Text("Card \(i)").frame(maxWidth: .infinity, minHeight: 80).background(.quaternary)
                        }.accessibilityIdentifier("card\(i)")
                    }
                }.padding()
            }
        }
    }
}

// Moves without stopping, for the stream measurements. The square flips on tap.
struct AnimScreen: View {
    @State private var on = false
    @State private var flipped = false
    var body: some View {
        VStack(spacing: 40) {
            Rectangle().fill(flipped ? .green : .red).frame(width: 200, height: 200)
                .onTapGesture { flipped.toggle() }.accessibilityIdentifier("flip")
            Circle().fill(.blue).frame(width: 60).offset(x: on ? 150 : -150)
                .animation(.linear(duration: 1).repeatForever(autoreverses: true), value: on)
            ForEach(0..<8) { i in Text("Line \(i) of text beside a moving circle") }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .onAppear { if !UserDefaults.standard.bool(forKey: "still") { on = true } }
    }
}

struct ColorScreen: View {
    private var system: [(String, UIColor)] {
        [("label", .label), ("secondaryLabel", .secondaryLabel), ("tertiaryLabel", .tertiaryLabel), ("quaternaryLabel", .quaternaryLabel),
         ("placeholderText", .placeholderText), ("separator", .separator), ("opaqueSeparator", .opaqueSeparator), ("link", .link),
         ("systemBackground", .systemBackground), ("secondarySystemBackground", .secondarySystemBackground),
         ("tertiarySystemBackground", .tertiarySystemBackground), ("systemGroupedBackground", .systemGroupedBackground),
         ("secondarySystemGroupedBackground", .secondarySystemGroupedBackground), ("tertiarySystemGroupedBackground", .tertiarySystemGroupedBackground),
         ("systemFill", .systemFill), ("secondarySystemFill", .secondarySystemFill), ("tertiarySystemFill", .tertiarySystemFill), ("quaternarySystemFill", .quaternarySystemFill),
         ("systemRed", .systemRed), ("systemOrange", .systemOrange), ("systemYellow", .systemYellow), ("systemGreen", .systemGreen), ("systemMint", .systemMint),
         ("systemTeal", .systemTeal), ("systemCyan", .systemCyan), ("systemBlue", .systemBlue), ("systemIndigo", .systemIndigo), ("systemPurple", .systemPurple),
         ("systemPink", .systemPink), ("systemBrown", .systemBrown), ("systemGray", .systemGray), ("systemGray2", .systemGray2), ("systemGray3", .systemGray3),
         ("systemGray4", .systemGray4), ("systemGray5", .systemGray5), ("systemGray6", .systemGray6), ("tintColor", .tintColor),
         ("ui.primary", UIColor(Color.primary)), ("ui.secondary", UIColor(Color.secondary)), ("ui.accentColor", UIColor(Color.accentColor)),
         ("ui.red", UIColor(Color.red)), ("ui.green", UIColor(Color.green)), ("ui.blue", UIColor(Color.blue)),
         ("own.asset", UIColor(named: "Brand")!), ("own.fixed", UIColor(red: 0.2, green: 0.4, blue: 0.6, alpha: 1)),
         ("own.dynamic", UIColor { $0.userInterfaceStyle == .dark ? UIColor(white: 0.9, alpha: 1) : UIColor(white: 0.1, alpha: 1) }),
         ("own.white", .white), ("own.black", .black)]
    }
    @Environment(\.colorScheme) private var scheme

    var body: some View {
        LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 3) {
            ForEach(system, id: \.0) { name, color in
                HStack(spacing: 4) {
                    Color(uiColor: color).frame(width: 40, height: 24)
                    Text("\(name) \(hex(color))").font(.system(size: 8)).frame(maxWidth: .infinity, alignment: .leading)
                }
            }
        }.padding(.horizontal, 8)
    }

    private func hex(_ color: UIColor) -> String {
        let c = color.resolvedColor(with: UITraitCollection(userInterfaceStyle: scheme == .dark ? .dark : .light))
        var r: CGFloat = 0, g: CGFloat = 0, b: CGFloat = 0, a: CGFloat = 0
        c.getRed(&r, green: &g, blue: &b, alpha: &a)
        return [r, g, b, a].map { String(format: "%02X", Int(($0 * 255).rounded())) }.joined()
    }
}
