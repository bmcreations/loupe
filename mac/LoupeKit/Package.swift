// swift-tools-version:5.9
// LoupeKit is the logic Loupe.app and its loupe-agent share, kept free of
// AppKit and of the person's real home so `swift test` can run it against
// temporary directories. project.yml compiles these sources straight into
// both targets; this package exists for the tests.
import PackageDescription

let package = Package(
    name: "LoupeKit",
    platforms: [.macOS(.v13)],
    targets: [
        .target(name: "LoupeKit"),
        .testTarget(name: "LoupeKitTests", dependencies: ["LoupeKit"]),
    ]
)
