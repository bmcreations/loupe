import Foundation

/// The file handling around a simcap build, apart from running make, so the
/// tests can drive it against a temporary home.
///
/// The build works in a directory and installs through a temporary file whose
/// names are unique to this build, and it removes only those. Any other name
/// in loupe's directory, `simcap-src` and `simcap/simcap.new` included, is
/// left alone. It replaces an installed simcap only when the app built it
/// (`replacing`, from the recorded build) and it is still an executable file;
/// anything else in its place stays and the build reports `.occupied`.
enum SimcapBuild {
    static func run(source: URL, paths: LoupePaths, replacing: Bool,
                    fileManager fm: FileManager = .default, make: (URL) -> Int32) -> SimcapFailure? {
        let out = paths.simcap
        var replace = false
        switch Migration.presence(out) {
        case .missing: break
        case .present where replacing && isExecutableFile(out): replace = true
        case .present, .unknown: return .occupied
        }

        let work = paths.support.appendingPathComponent(".simcap-build-\(UUID().uuidString)", isDirectory: true)
        do {
            try fm.createDirectory(at: paths.support, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            // copyItem fails rather than writing into a name that exists.
            try fm.copyItem(at: source, to: work)
        } catch {
            return .copySource
        }
        defer { try? fm.removeItem(at: work) }
        let status = make(work)
        if status != 0 { return .make(status: status) }

        let tmp = paths.simcapDir.appendingPathComponent(".simcap-new-\(UUID().uuidString)")
        do {
            try fm.createDirectory(at: paths.simcapDir, withIntermediateDirectories: true)
            try fm.copyItem(at: work.appendingPathComponent(".build/simcap"), to: tmp)
        } catch {
            try? fm.removeItem(at: tmp)
            return .install
        }
        // rename(2) replaces the app's own build in one step; otherwise
        // RENAME_EXCL fails if something took the name since the check.
        let moved = replace
            ? rename(tmp.path, out.path) == 0
            : renamex_np(tmp.path, out.path, UInt32(RENAME_EXCL)) == 0
        if !moved {
            let taken = errno == EEXIST
            try? fm.removeItem(at: tmp)
            return taken ? .occupied : .install
        }
        return nil
    }

    /// A regular file with an execute bit, not followed through a symlink.
    private static func isExecutableFile(_ url: URL) -> Bool {
        var st = stat()
        guard lstat(url.path, &st) == 0 else { return false }
        return (st.st_mode & S_IFMT) == S_IFREG && (st.st_mode & 0o111) != 0
    }
}
