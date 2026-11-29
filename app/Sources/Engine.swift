import AppKit
import Foundation

struct EngineStatus: Decodable, Equatable {
    struct OpenFile: Decodable, Identifiable, Equatable {
        let name: String
        let opens: Int
        let cached_mb: Int
        let inflight: Int
        var id: String { name }
    }
    let downloaded_mb: Int
    let typical_connection_mb_s: Double
    let slow_connection_retries: Int
    let errors: Int
    let queued_blocks: Int
    let cache_mb: Int
    let open_files: [OpenFile]?
}

/// Runs the bundled gdstream-derived engine as a per-user launchd agent.
enum Engine {
    private static var domain: String { "gui/\(getuid())" }

    @discardableResult
    static func run(_ path: String, _ args: [String]) -> Int32 {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = args
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        do { try p.run() } catch { return -1 }
        p.waitUntilExit()
        return p.terminationStatus
    }

    static func writePlist() throws {
        let plist: [String: Any] = [
            "Label": Paths.agentLabel,
            "ProgramArguments": [Paths.engine.path, "-config", Paths.config.path, "-mount", Paths.mount.path],
            "RunAtLoad": true,
            "KeepAlive": true,
            "ThrottleInterval": 20,
            "ProcessType": "Interactive",
            "StandardOutPath": Paths.log.path,
            "StandardErrorPath": Paths.log.path,
        ]
        try FileManager.default.createDirectory(at: Paths.agentPlist.deletingLastPathComponent(),
                                                withIntermediateDirectories: true)
        let data = try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
        try data.write(to: Paths.agentPlist, options: .atomic)
    }

    /// (Re)starts the engine with the current config.
    static func start() throws {
        try writePlist()
        trimLog()
        stop()
        run("/bin/launchctl", ["bootstrap", domain, Paths.agentPlist.path])
    }

    static func stop() {
        run("/bin/launchctl", ["bootout", domain, Paths.agentPlist.path])
        unmount()
    }

    static func remove() {
        stop()
        try? FileManager.default.removeItem(at: Paths.agentPlist)
    }

    static var isLoaded: Bool { run("/bin/launchctl", ["print", "\(domain)/\(Paths.agentLabel)"]) == 0 }

    static func unmount() {
        guard isMounted() else { return }
        if run("/sbin/umount", [Paths.mount.path]) != 0 {
            run("/usr/sbin/diskutil", ["unmount", "force", Paths.mount.path])
        }
    }

    static func isMounted(at url: URL = Paths.mount) -> Bool {
        var st = statfs()
        guard statfs(url.path, &st) == 0 else { return false }
        let on = withUnsafePointer(to: &st.f_mntonname) {
            $0.withMemoryRebound(to: CChar.self, capacity: Int(MAXPATHLEN)) { String(cString: $0) }
        }
        return on == url.path
    }

    static func status() async -> EngineStatus? {
        var req = URLRequest(url: Paths.statusURL)
        req.timeoutInterval = 1.5
        guard let (data, _) = try? await URLSession.shared.data(for: req) else { return nil }
        return try? JSONDecoder().decode(EngineStatus.self, from: data)
    }

    /// True when the engine's last start failed because the Google login is no longer valid.
    static func logShowsAuthError() -> Bool {
        let tail = logTail(16384)
        let last = tail.range(of: "streammount: mounting", options: .backwards).map { tail[$0.lowerBound...] } ?? tail[...]
        return last.contains("invalid_grant") || last.contains("unauthorized_client")
            || last.contains("Token has been expired or revoked")
    }

    static func logTail(_ bytes: UInt64) -> String {
        guard let fh = FileHandle(forReadingAtPath: Paths.log.path) else { return "" }
        defer { try? fh.close() }
        let size = (try? fh.seekToEnd()) ?? 0
        try? fh.seek(toOffset: size > bytes ? size - bytes : 0)
        return String(decoding: fh.readDataToEndOfFile(), as: UTF8.self)
    }

    private static func trimLog() {
        let attrs = try? FileManager.default.attributesOfItem(atPath: Paths.log.path)
        if let size = attrs?[.size] as? UInt64, size > 20 << 20 {
            try? FileManager.default.removeItem(at: Paths.log)
        }
    }
}

enum FuseT {
    static var installed: Bool { FileManager.default.fileExists(atPath: "/usr/local/lib/libfuse-t.dylib") }

    /// Downloads FUSE-T's signed installer from its official GitHub releases and opens it.
    static func downloadAndOpenInstaller() async throws {
        let api = URL(string: "https://api.github.com/repos/macos-fuse-t/fuse-t/releases/latest")!
        let (data, _) = try await URLSession.shared.data(from: api)
        let obj = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
        let assets = (obj["assets"] as? [[String: Any]]) ?? []
        guard let urlString = assets.compactMap({ $0["browser_download_url"] as? String })
            .first(where: { $0.hasSuffix(".pkg") }), let url = URL(string: urlString) else {
            await MainActor.run { _ = NSWorkspace.shared.open(URL(string: "https://www.fuse-t.org")!) }
            return
        }
        let (tmp, _) = try await URLSession.shared.download(from: url)
        let dest = FileManager.default.temporaryDirectory.appendingPathComponent(url.lastPathComponent)
        try? FileManager.default.removeItem(at: dest)
        try FileManager.default.moveItem(at: tmp, to: dest)
        await MainActor.run { _ = NSWorkspace.shared.open(dest) }
    }
}

enum Players {
    static var iinaInstalled: Bool { FileManager.default.fileExists(atPath: "/Applications/IINA.app") }

    /// Turns off IINA features that read many files/spots at once on a network drive.
    static func tuneIINA() {
        for key in ["enableThumbnailPreview", "playlistAutoAdd", "playlistShowMetadata"] {
            Engine.run("/usr/bin/defaults", ["write", "com.colliderli.iina", key, "-bool", "false"])
        }
    }

    static var iinaTuned: Bool {
        let d = UserDefaults(suiteName: "com.colliderli.iina")
        return ["enableThumbnailPreview", "playlistAutoAdd", "playlistShowMetadata"]
            .allSatisfy { d?.object(forKey: $0) as? Bool == false }
    }
}
