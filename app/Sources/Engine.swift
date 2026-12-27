import AppKit
import Foundation
import UniformTypeIdentifiers

/// An unzip running (or finished) in the engine.
struct UnzipJob: Decodable, Identifiable, Equatable {
    let id: String
    let kind: String? // unzip, zip, copy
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
        case id, kind, account, zip, folder, parent, state, error, skipped, files, current, finished
        case folderID = "folder_id", filesDone = "files_done", total = "total_bytes", done = "done_bytes"
    }

    var title: String {
        switch kind {
        case "copy": return zip.isEmpty ? "Copying" : "Copying “\(zip)”"
        case "zip": return "Making “\(zip)”"
        default: return "Unzipping “\(zip)”"
        }
    }
    var symbol: String { kind == "copy" ? "doc.on.doc" : "doc.zipper" }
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
    struct AccountStatus: Decodable, Equatable {
        let id: String
        let ok: Bool
        let error: String?
        let sign_in_needed: Bool?
    }
    /// The last time a player couldn't be given what it asked for.
    struct Problem: Decodable, Equatable {
        let text: String
        let at: Double
    }
    /// A picked item that can't be opened any more.
    struct Unavailable: Decodable, Equatable {
        let account: String
        let id: String
        let error: String
    }

    /// Files copied into the drive with Finder, on their way to Google.
    struct Uploads: Decodable, Equatable {
        struct Failed: Decodable, Equatable {
            let name: String
            let error: String
        }
        let files: Int
        let to_go: Int
        let total_bytes: Int64
        let sent_bytes: Int64
        let current: String?
        let writing: [String]?
        let failed: [Failed]?
        let landed: Int
        let items: [Item]? // the first 200

        struct Item: Decodable, Equatable {
            let id: String
            let name: String
            let state: String // writing, waiting, sending, paused, failed
            let error: String?
            let size: Int64
            let sent: Int64
        }

        var progress: Double { total_bytes > 0 ? min(1, Double(sent_bytes) / Double(total_bytes)) : 0 }
        var title: String { files == 1 ? "Uploading “\(current ?? "")”" : "Uploading \(files) files" }
    }

    let version: String? // nil: an engine from before 2.4
    let state: String? // starting, waiting, mounted, sign_in
    let downloaded_mb: Int
    let cache_mb: Int
    let open_files: [OpenFile]?
    let accounts: [AccountStatus]?
    let problem: Problem?
    let unavailable_items: [Unavailable]?
    let uploads: Uploads? // nil: an engine from before 2.5
    let keeps: [Keep]?

    var playing: [String] { (open_files ?? []).filter { $0.opens > 0 }.map(\.name) }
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
            "ExitTimeOut": 10, // it needs a moment to unmount; a stuck one is ended after this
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

    /// Starting and stopping never overlap: launchd refuses to start an agent that
    /// is still on its way out.
    private static let turn = NSLock()

    struct StartError: LocalizedError {
        let detail: String
        var errorDescription: String? {
            "The drive's engine didn't start (\(detail)). Try Restart in the menu bar; if that doesn't help, restart the Mac."
        }
    }

    /// (Re)starts the engine with the current config. Takes a few seconds: not for the main thread.
    static func start() throws {
        turn.lock()
        defer { turn.unlock() }
        try writePlist()
        trimLog()
        halt()
        var code: Int32 = 0
        for attempt in 0..<10 {
            if attempt > 0 { usleep(500_000) }
            code = run("/bin/launchctl", ["bootstrap", domain, Paths.agentPlist.path])
            if code == 0 || isLoaded { return }
        }
        throw StartError(detail: "launchd error \(code)")
    }

    static func stop() {
        turn.lock()
        defer { turn.unlock() }
        halt()
    }

    static func remove() {
        turn.lock()
        defer { turn.unlock() }
        halt()
        try? FileManager.default.removeItem(at: Paths.agentPlist)
    }

    private static func halt() {
        run("/bin/launchctl", ["bootout", "\(domain)/\(Paths.agentLabel)"])
        // bootout comes back before the engine has unmounted and quit.
        for _ in 0..<60 where isLoaded { usleep(250_000) }
        unmount()
    }

    static var isLoaded: Bool { run("/bin/launchctl", ["print", "\(domain)/\(Paths.agentLabel)"]) == 0 }

    static func unmount() {
        guard isMounted() else { return }
        if run("/sbin/umount", [Paths.mount.path]) != 0 {
            run("/usr/sbin/diskutil", ["unmount", "force", Paths.mount.path])
        }
    }

    /// Reads macOS's own list of mounts; asking the folder itself would hang when the engine is stuck.
    static func isMounted(at url: URL = Paths.mount) -> Bool {
        let count = getfsstat(nil, 0, MNT_NOWAIT)
        guard count > 0 else { return false }
        var list = Array(repeating: statfs(), count: Int(count) + 8)
        let got = getfsstat(&list, Int32(list.count * MemoryLayout<statfs>.stride), MNT_NOWAIT)
        return list.prefix(Int(max(0, got))).contains { fs in
            var on = fs.f_mntonname
            return withUnsafePointer(to: &on) {
                $0.withMemoryRebound(to: CChar.self, capacity: Int(MAXPATHLEN)) { String(cString: $0) }
            } == url.path
        }
    }

    static func status() async -> EngineStatus? {
        guard let (data, _) = try? await URLSession.shared.data(for: request("status", timeout: 1.5)) else { return nil }
        return try? JSONDecoder().decode(EngineStatus.self, from: data)
    }

    /// A request to the engine. Those that change something need POST and the header,
    /// which keeps web pages from making them.
    private static func request(_ path: String, _ query: [String: String] = [:], post: Bool = false,
                                timeout: TimeInterval) -> URLRequest {
        var c = URLComponents(url: Paths.statusURL.deletingLastPathComponent().appendingPathComponent(path),
                              resolvingAgainstBaseURL: false)!
        if !query.isEmpty { c.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) } }
        var req = URLRequest(url: c.url!)
        req.timeoutInterval = timeout
        if post {
            req.httpMethod = "POST"
            req.setValue("1", forHTTPHeaderField: "X-ISA-Mount")
        }
        return req
    }

    /// Where a file is inside ~/ISA Mount: `ids` are the picked item, the folders below it, and the file.
    /// Only the engine knows: it renames files that clash or that macOS couldn't show.
    static func locate(account: String, ids: [String]) async -> URL? {
        let req = request("locate", ["account": account, "ids": ids.joined(separator: ",")], timeout: 20)
        guard let (data, resp) = try? await URLSession.shared.data(for: req),
              (resp as? HTTPURLResponse)?.statusCode == 200,
              let path = (try? JSONDecoder().decode([String: String].self, from: data))?["path"] else { return nil }
        return URL(fileURLWithPath: Paths.mount.path + path)
    }

    /// Where everything in a folder is, by Drive ID.
    static func locate(in ids: [String], account: String) async -> [String: URL] {
        let req = request("locate/in", ["account": account, "ids": ids.joined(separator: ",")], timeout: 30)
        guard let (data, resp) = try? await URLSession.shared.data(for: req), (resp as? HTTPURLResponse)?.statusCode == 200,
              let paths = try? JSONDecoder().decode([String: String].self, from: data) else { return [:] }
        return paths.mapValues { URL(fileURLWithPath: Paths.mount.path + $0) }
    }

    /// Asks the engine to unpack a zip on Drive into a new folder next to it.
    static func unzip(account: String, zip: String, parent: String) async throws {
        try await ask("unzip", ["account": account, "id": zip, "parent": parent])
    }

    /// Asks the engine to do something; when it won't, the error says why.
    static func ask(_ path: String, _ query: [String: String] = [:], timeout: TimeInterval = 10) async throws {
        let (data, resp) = try await URLSession.shared.data(for: request(path, query, post: true, timeout: timeout))
        guard let http = resp as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        guard http.statusCode == 200 else {
            let text = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            throw NSError(domain: "ISAMount", code: http.statusCode, userInfo: [NSLocalizedDescriptionKey: text])
        }
    }

    static func jobs() async -> [UnzipJob]? {
        guard let (data, resp) = try? await URLSession.shared.data(for: request("jobs", timeout: 2)),
              (resp as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        return try? JSONDecoder().decode([UnzipJob].self, from: data)
    }

    static func cancelJob(_ id: String) async {
        _ = try? await URLSession.shared.data(for: request("jobs/cancel", ["id": id], post: true, timeout: 5))
    }

    /// Stops the uploads of files copied in with Finder. After a move they are the
    /// only copy, so they go to the Mac's Trash. Returns how many.
    static func stopUploads(_ id: String = "") async -> Int {
        _ = try? await URLSession.shared.data(for: request("uploads/stop", ["id": id], post: true, timeout: 30))
        let fm = FileManager.default
        var n = 0
        for dir in (try? fm.contentsOfDirectory(at: Paths.stoppedUploads, includingPropertiesForKeys: nil)) ?? [] {
            for f in (try? fm.contentsOfDirectory(at: dir, includingPropertiesForKeys: nil)) ?? [] {
                if (try? fm.trashItem(at: f, resultingItemURL: nil)) != nil { n += 1 }
            }
            rmdir(dir.path) // only when it's empty
        }
        return n
    }

    /// Makes the mounted drive forget its cached folder listings, so Finder and
    /// players see what is on Google Drive right now. Playback isn't interrupted.
    @discardableResult
    static func refresh() async -> Bool {
        guard let (_, resp) = try? await URLSession.shared.data(for: request("refresh", post: true, timeout: 3)) else { return false }
        return (resp as? HTTPURLResponse)?.statusCode == 200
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

    struct SignatureError: LocalizedError {
        var errorDescription: String? {
            "The FUSE-T installer that arrived isn't properly signed, so it wasn't opened. Try again, or get it from fuse-t.org."
        }
    }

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
        // macOS only checks the signature of files a browser downloaded, so do it here.
        guard await Task.detached(operation: { Engine.run("/usr/sbin/pkgutil", ["--check-signature", dest.path]) }).value == 0 else {
            try? FileManager.default.removeItem(at: dest)
            throw SignatureError()
        }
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
