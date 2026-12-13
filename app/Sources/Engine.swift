import AppKit
import Foundation
import UniformTypeIdentifiers

/// An unzip running (or finished) in the engine.
struct UnzipJob: Decodable, Identifiable, Equatable {
    let id: String
    let account: String
    let zip: String
    let folder: String
    let folderID: String?
    let parent: String
    let state: String
    let error: String?
    let skipped: [String]?
    let files: Int
    let filesDone: Int
    let total: Int64
    let done: Int64
    let current: String?
    let finished: Int64?

    enum CodingKeys: String, CodingKey {
        case id, account, zip, folder, parent, state, error, skipped, files, current, finished
        case folderID = "folder_id", filesDone = "files_done", total = "total_bytes", done = "done_bytes"
    }

    var running: Bool { state == "reading" || state == "running" }
    var progress: Double { total > 0 ? min(1, Double(done) / Double(total)) : 0 }
}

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
    let accounts: [AccountStatus]?

    struct AccountStatus: Decodable, Equatable {
        let id: String
        let ok: Bool
        let error: String?
    }
}

/// Runs the bundled engine as a per-user launchd agent.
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
            // Lets macOS show the engine as part of ISA Mount (Login Items, background notices).
            "AssociatedBundleIdentifiers": [Bundle.main.bundleIdentifier ?? "com.isamount.app"],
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

    private static var base: URL { Paths.statusURL.deletingLastPathComponent() }

    /// Asks the engine to unpack a zip on Drive into a new folder next to it.
    static func unzip(account: String, zip: String, parent: String) async throws {
        var c = URLComponents(url: base.appendingPathComponent("unzip"), resolvingAgainstBaseURL: false)!
        c.queryItems = [.init(name: "account", value: account), .init(name: "id", value: zip),
                        .init(name: "parent", value: parent)]
        var req = URLRequest(url: c.url!)
        req.httpMethod = "POST"
        req.setValue("1", forHTTPHeaderField: "X-ISA-Mount")
        req.timeoutInterval = 10
        let (data, resp) = try await URLSession.shared.data(for: req)
        guard let http = resp as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        if http.statusCode == 404 {
            throw NSError(domain: "ISAMount", code: 1, userInfo: [NSLocalizedDescriptionKey:
                "The drive needs a restart to unzip: choose Restart in the menu bar, then try again."])
        }
        guard http.statusCode == 200 else {
            let text = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            throw NSError(domain: "ISAMount", code: http.statusCode, userInfo: [NSLocalizedDescriptionKey: text])
        }
    }

    static func jobs() async -> [UnzipJob]? {
        var req = URLRequest(url: base.appendingPathComponent("jobs"))
        req.timeoutInterval = 2
        guard let (data, resp) = try? await URLSession.shared.data(for: req),
              (resp as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        return try? JSONDecoder().decode([UnzipJob].self, from: data)
    }

    static func cancelJob(_ id: String) async {
        var c = URLComponents(url: base.appendingPathComponent("jobs/cancel"), resolvingAgainstBaseURL: false)!
        c.queryItems = [.init(name: "id", value: id)]
        var req = URLRequest(url: c.url!)
        req.httpMethod = "POST"
        req.setValue("1", forHTTPHeaderField: "X-ISA-Mount")
        _ = try? await URLSession.shared.data(for: req)
    }

    /// Makes the mounted drive forget its cached folder listings, so Finder and
    /// players see what is on Google Drive right now. Playback isn't interrupted.
    @discardableResult
    static func refresh() async -> Bool {
        var req = URLRequest(url: Paths.statusURL.deletingLastPathComponent().appendingPathComponent("refresh"))
        req.timeoutInterval = 3
        guard let (_, resp) = try? await URLSession.shared.data(for: req) else { return false }
        return (resp as? HTTPURLResponse)?.statusCode == 200
    }

    /// True when the engine's last start failed because the Google login is no longer valid.
    static func logShowsAuthError() -> Bool {
        let tail = logTail(16384)
        let last = tail.range(of: "isa-mount: mounting", options: .backwards).map { tail[$0.lowerBound...] } ?? tail[...]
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
    /// Apps that can play an MKV or MP4, for the "Play videos with" setting.
    static var videoApps: [URL] {
        var seen = Set<String>()
        var out: [URL] = []
        for ext in ["mkv", "mp4"] {
            guard let t = UTType(filenameExtension: ext) else { continue }
            for u in NSWorkspace.shared.urlsForApplications(toOpen: t) where seen.insert(u.path).inserted { out.append(u) }
        }
        return out.sorted { $0.lastPathComponent.localizedStandardCompare($1.lastPathComponent) == .orderedAscending }
    }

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
