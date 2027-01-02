import SwiftUI

// One screen per launch: -screen <name>. The gates drive the control and probe
// screens. The first nine are compared with a simulator, picture against picture.
@main struct HeadlessFixture: App {
    var body: some Scene {
        WindowGroup { Root(screen: UserDefaults.standard.string(forKey: "screen") ?? "text") }
    }
}

struct Root: View {
    let screen: String
    var body: some View {
        switch screen {
        case "text": TextScreen()
        case "symbols": SymbolScreen()
        case "nav": NavScreen()
        case "tab": TabScreen()
        case "sheet": SheetScreen()
        case "list": ListScreen()
        case "materials": MaterialScreen()
        case "field": FieldScreen()
        case "uikit": UIKitScreen().ignoresSafeArea()
        case "controls": ControlScreen()
        case "stepper": StepperScreen()
        case "menu": DeferredMenuScreen().ignoresSafeArea()
        case "drag": DragScreen()
        case "anim": AnimScreen()
        case "colors": ColorScreen()
        case "probes": ProbeScreen()
        case "named-board": ClipboardScreen()
        case "edit": EditScreen().ignoresSafeArea()
        case "url": URLScreen()
        default: Text("unknown screen \(screen)")
        }
    }
}
