import SwiftUI
import UIKit

struct TextScreen: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("Large Title").font(.largeTitle.bold())
            Text("Title").font(.title)
            Text("Headline").font(.headline)
            Text("Body text that is long enough to wrap onto a second line on a phone, so line breaks can be compared.").font(.body)
            Text("Callout rounded").font(.system(.callout, design: .rounded))
            Text("Serif subheadline").font(.system(.subheadline, design: .serif))
            Text("Monospaced 0123456789").font(.system(.footnote, design: .monospaced))
            Text("Caption, secondary").font(.caption).foregroundStyle(.secondary)
            Text("Fixed 34 heavy").font(.system(size: 34, weight: .heavy))
            Text("مرحبا 你好 こんにちは 🎄🙂").font(.title3)
            Text("$1,234.56").font(.system(size: 44, weight: .semibold).monospacedDigit())
            HStack { Button("Bordered") {}.buttonStyle(.bordered); Button("Prominent") {}.buttonStyle(.borderedProminent) }
            Toggle("Toggle", isOn: .constant(true))
            Slider(value: .constant(0.4))
            ProgressView(value: 0.6)
            Spacer()
        }.padding()
    }
}

struct SymbolScreen: View {
    let names = ["house.fill","gearshape","person.crop.circle","bell.badge","qrcode.viewfinder","heart.fill","star.leadinghalf.filled","paperplane","trash","magnifyingglass","camera.fill","wifi","battery.75","lock.fill","cart","creditcard","globe","sun.max.fill","cloud.rain.fill","bolt.fill"]
    var body: some View {
        LazyVGrid(columns: Array(repeating: GridItem(.flexible()), count: 4), spacing: 26) {
            ForEach(names, id: \.self) { Image(systemName: $0).font(.system(size: 34)) }
            ForEach(names.prefix(8).map { "m:" + $0 }, id: \.self) { Image(systemName: String($0.dropFirst(2))).symbolRenderingMode(.multicolor).font(.title) }
            ForEach(names.prefix(4).map { "h:" + $0 }, id: \.self) { Image(systemName: String($0.dropFirst(2))).symbolRenderingMode(.hierarchical).foregroundStyle(.blue).font(.largeTitle) }
        }.padding().frame(maxHeight: .infinity, alignment: .top)
    }
}

struct NavScreen: View {
    var body: some View {
        NavigationStack {
            List(1..<30) { Text("Row \($0)") }
                .navigationTitle("Inbox")
                .toolbar {
                    ToolbarItem(placement: .topBarLeading) { Button("Edit") {} }
                    ToolbarItem(placement: .topBarTrailing) { Button("Add", systemImage: "plus") {} }
                    ToolbarItem(placement: .topBarTrailing) { Button("Filter", systemImage: "line.3.horizontal.decrease") {} }
                }
        }
    }
}

struct TabScreen: View {
    @State var tab = 0
    var body: some View {
        TabView(selection: $tab) {
            ScrollView { VStack(spacing: 0) { ForEach(0..<12) { i in Color(hue: Double(i) / 12, saturation: 0.6, brightness: 0.95).frame(height: 110).overlay(Text("Band \(i)").font(.title2.bold())) } } }
                .tabItem { Label("Home", systemImage: "house") }.tag(0)
            Text("Search tab").tabItem { Label("Search", systemImage: "magnifyingglass") }.tag(1)
            Text("Profile tab").tabItem { Label("Profile", systemImage: "person") }.tag(2).badge(3)
        }
    }
}

struct SheetScreen: View {
    @State var up = false
    var body: some View {
        VStack(spacing: 20) { Text("Behind the sheet").font(.title); Button("Open sheet") { up = true } }
            .frame(maxWidth: .infinity, maxHeight: .infinity).background(Color.orange.opacity(0.3))
            .onAppear { DispatchQueue.main.asyncAfter(deadline: .now() + 1.5) { up = true } }
            .sheet(isPresented: $up) {
                VStack(spacing: 16) { Text("Sheet title").font(.title2.bold()); Text("Medium detent with a grabber."); Button("Done") { up = false }.buttonStyle(.borderedProminent) }
                    .presentationDetents([.medium]).presentationDragIndicator(.visible)
            }
    }
}

struct ListScreen: View {
    @State var on = true
    var body: some View {
        List {
            Section("Account") {
                Label("Profile", systemImage: "person.crop.circle")
                LabeledContent("Plan", value: "Free")
                Toggle("Notifications", isOn: $on)
                Picker("Theme", selection: .constant(1)) { Text("Light").tag(0); Text("System").tag(1) }
            }
            Section { DatePicker("Date", selection: .constant(Date(timeIntervalSince1970: 1_750_000_000)), displayedComponents: .date) } header: { Text("Controls") } footer: { Text("Footer text under a grouped section.") }
            Section { Button("Sign out", role: .destructive) {} }
        }
    }
}

struct MaterialScreen: View {
    var body: some View {
        ZStack {
            LinearGradient(colors: [.pink, .orange, .yellow, .green, .blue], startPoint: .topLeading, endPoint: .bottomTrailing).ignoresSafeArea()
            VStack(spacing: 6) { ForEach(0..<30) { _ in Rectangle().fill(.black.opacity(0.35)).frame(height: 5); Spacer(minLength: 0) } }
            VStack(spacing: 14) {
                card(".ultraThin", .ultraThinMaterial); card(".thin", .thinMaterial); card(".regular", .regularMaterial); card(".thick", .thickMaterial)
                if #available(iOS 26, *) {
                    Text("Glass regular").frame(width: 280, height: 70).glassEffect(.regular, in: .rect(cornerRadius: 20))
                    Text("Glass clear").frame(width: 280, height: 70).glassEffect(.clear, in: .capsule)
                    HStack { Button("Glass") {}.buttonStyle(.glass); Button("Prominent") {}.buttonStyle(.glassProminent) }
                }
            }
        }
    }
    func card(_ t: String, _ m: Material) -> some View { Text(t).frame(width: 280, height: 70).background(m, in: RoundedRectangle(cornerRadius: 20)) }
}

struct FieldScreen: View {
    @State var a = ""; @State var b = "Prefilled"; @State var c = ""; @FocusState var f: Bool
    var body: some View {
        VStack(spacing: 16) {
            TextField("Name", text: $a).textFieldStyle(.roundedBorder).focused($f).accessibilityIdentifier("name")
            TextField("Plain", text: $b).padding().background(.quaternary, in: RoundedRectangle(cornerRadius: 12))
            SecureField("Password", text: $c).textFieldStyle(.roundedBorder)
            TextEditor(text: $b).frame(height: 90).border(.gray)
            Text("Echo: \(a)").accessibilityIdentifier("echo")
            Spacer()
        }.padding()
    }
}

final class KitVC: UIViewController {
    override func viewDidLoad() {
        super.viewDidLoad(); view.backgroundColor = .systemBackground; title = "UIKit"
        navigationItem.rightBarButtonItem = UIBarButtonItem(systemItem: .compose)
        let seg = UISegmentedControl(items: ["One", "Two", "Three"]); seg.selectedSegmentIndex = 1
        let sw = UISwitch(); sw.isOn = true
        let b = UIButton(configuration: .filled()); b.setTitle("Filled", for: .normal)
        let l = UILabel(); l.text = "UILabel body"; l.font = .preferredFont(forTextStyle: .body); l.adjustsFontForContentSizeCategory = true
        let sb = UISearchBar(); sb.placeholder = "Search"
        let pc = UIPageControl(); pc.numberOfPages = 5; pc.currentPage = 2; pc.backgroundColor = .systemGray4
        let sp = UIActivityIndicatorView(style: .large); sp.hidesWhenStopped = false
        let picker = UIDatePicker(); picker.preferredDatePickerStyle = .wheels; picker.date = Date(timeIntervalSince1970: 1_750_000_000)
        let st = UIStackView(arrangedSubviews: [l, seg, sw, b, sb, pc, sp, picker]); st.axis = .vertical; st.spacing = 14; st.alignment = .center
        st.translatesAutoresizingMaskIntoConstraints = false; view.addSubview(st)
        NSLayoutConstraint.activate([st.topAnchor.constraint(equalTo: view.safeAreaLayoutGuide.topAnchor, constant: 10), st.leadingAnchor.constraint(equalTo: view.leadingAnchor, constant: 16), st.trailingAnchor.constraint(equalTo: view.trailingAnchor, constant: -16), sb.widthAnchor.constraint(equalTo: st.widthAnchor)])
    }
}
struct UIKitScreen: UIViewControllerRepresentable {
    func makeUIViewController(context: Context) -> UINavigationController { UINavigationController(rootViewController: KitVC()) }
    func updateUIViewController(_ v: UINavigationController, context: Context) {}
}
