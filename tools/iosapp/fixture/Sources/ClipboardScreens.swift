import SwiftUI
import UIKit

// Build the name here so even a bad environment value cannot select a
// system pasteboard. The gate has already created this disposable board.
private enum Clipboard {
    static let board: UIPasteboard? = {
        guard let token = ProcessInfo.processInfo.environment["FIXTURE_BOARD_TOKEN"],
              token.utf8.count == 16, token.allSatisfy({ $0.isASCII && $0.isHexDigit }) else {
            return nil
        }
        return UIPasteboard(name: .init("dev.bmcreations.loupe.headlessfixture.gate-" + token), create: false)
    }()
}

struct ClipboardScreen: View {
    @State private var lines: [String] = []

    var body: some View {
        VStack(alignment: .leading) {
            ForEach(lines, id: \.self) { Text($0).font(.caption) }
        }.task {
            lines.append("service=\(ProbeService("com.apple.pasteboard.1"))")
            lines.append("read=\(Clipboard.board?.string ?? "nothing")")
            Clipboard.board?.string = "from the fixture"
            lines.append("done")
        }
    }
}

// A field whose text, selection and focus a tree read can see.
struct EditScreen: UIViewControllerRepresentable {
    func makeUIViewController(context _: Context) -> EditController { EditController() }
    func updateUIViewController(_: EditController, context _: Context) {}
}

final class EditController: UIViewController, UITextFieldDelegate, UIEditMenuInteractionDelegate {
    private let field = UITextField()
    private let state = UILabel()
    private lazy var menu = UIEditMenuInteraction(delegate: self)

    override func viewDidLoad() {
        super.viewDidLoad()
        view.backgroundColor = .systemBackground
        field.text = "alpha beta"
        field.borderStyle = .roundedRect
        field.autocorrectionType = .no
        field.delegate = self
        field.accessibilityIdentifier = "edit"
        field.addTarget(self, action: #selector(report), for: .allEditingEvents)
        field.addInteraction(menu)
        state.numberOfLines = 0
        state.accessibilityIdentifier = "state"
        let rows = [field, state] + [
            ("Select", #selector(selectAllText)), ("Edit menu", #selector(openMenu)),
        ].map { title, action in
            let button = UIButton(type: .system)
            button.setTitle(title, for: .normal)
            button.addTarget(self, action: action, for: .touchUpInside)
            return button
        }
        let stack = UIStackView(arrangedSubviews: rows)
        stack.axis = .vertical
        stack.spacing = 20
        stack.frame = CGRect(x: 20, y: 100, width: 362, height: 320)
        view.addSubview(stack)
        report()
    }

    func textFieldDidChangeSelection(_: UITextField) { report() }

    @objc private func report() {
        let selected = field.selectedTextRange.flatMap(field.text(in:)) ?? ""
        state.text = "text=\(field.text ?? "") selected=\(selected) focus=\(field.isFirstResponder)"
    }

    @objc private func selectAllText() { field.selectAll(nil); report() }
    @objc private func openMenu() {
        menu.presentEditMenu(with: UIEditMenuConfiguration(identifier: nil, sourcePoint: CGPoint(x: 40, y: 20)))
    }
    func editMenuInteraction(_: UIEditMenuInteraction, menuFor _: UIEditMenuConfiguration, suggestedActions _: [UIMenuElement]) -> UIMenu? {
        UIMenu(children: [UIAction(title: "Fixture item") { [weak self] _ in self?.field.text = "from the menu"; self?.report() }])
    }
}
