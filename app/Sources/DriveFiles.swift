import AppKit
import Foundation
import UniformTypeIdentifiers

/// One file or folder on Google Drive, as the built-in file browser shows it.
struct DriveFile: Identifiable, Hashable {
    var id: String
    var name: String
    var mime: String
    var size: Int64 = 0
    var modified = Date.distantPast
    var created = Date.distantPast
    var parents: [String] = []
    var starred = false
    var trashed = false
    var webLink: String?
    var thumb: String?
    var driveId: String?
    var owner: String?
    var width: Int?
    var height: Int?
    var durationMs: Int64?
    var targetID: String? // shortcuts point at another file or folder
    var targetMime: String?
    var canRename = true
    var canTrash = true
    var canMove = true
    var canAddChildren = true

    var isFolder: Bool { mime == DriveAPI.folderMime || targetMime == DriveAPI.folderMime }
    var isShortcut: Bool { targetID != nil }
    /// The folder to list when this is opened (a shortcut opens its target).
    var folderID: String { targetID ?? id }
    var isGoogleDoc: Bool { !isFolder && !isShortcut && mime.hasPrefix("application/vnd.google-apps.") }
    var ext: String { isFolder ? "" : (name as NSString).pathExtension.lowercased() }

    static let videoExts: Set<String> = ["mkv", "mp4", "m4v", "mov", "avi", "webm", "ts", "m2ts", "wmv", "flv", "mpg", "mpeg"]
    static let audioExts: Set<String> = ["mp3", "flac", "m4a", "aac", "wav", "ogg", "opus", "ac3", "eac3", "dts", "mka"]
    static let imageExts: Set<String> = ["jpg", "jpeg", "png", "gif", "webp", "heic", "bmp", "tiff"]
    static let subExts: Set<String> = ["srt", "ass", "ssa", "vtt", "sub", "idx", "sup"]
    static let archiveExts: Set<String> = ["zip", "rar", "7z", "tar", "gz", "iso"]

    var isVideo: Bool { Self.videoExts.contains(ext) || mime.hasPrefix("video/") }

    var kind: String {
        if isFolder { return isShortcut ? "Folder shortcut" : "Folder" }
        if isGoogleDoc {
            switch mime {
            case "application/vnd.google-apps.document": return "Google Doc"
            case "application/vnd.google-apps.spreadsheet": return "Google Sheet"
            case "application/vnd.google-apps.presentation": return "Google Slides"
            default: return "Google file"
            }
        }
        let e = ext
        if Self.videoExts.contains(e) { return "\(e.uppercased()) video" }
        if Self.audioExts.contains(e) { return "\(e.uppercased()) audio" }
        if Self.imageExts.contains(e) { return "\(e.uppercased()) image" }
        if Self.subExts.contains(e) { return "Subtitles" }
        if Self.archiveExts.contains(e) { return "\(e.uppercased()) archive" }
        if e == "pdf" { return "PDF" }
        if e == "nfo" || e == "txt" { return "Text" }
        return e.isEmpty ? "File" : "\(e.uppercased()) file"
    }

    var sizeText: String { isFolder || isGoogleDoc ? "—" : Fmt.size(size) }
    var resolutionText: String? {
        guard let w = width, let h = height, w > 0, h > 0 else { return nil }
        let label: String
        switch max(w, h) {
        case 3800...: label = "4K"
        case 2500...: label = "1440p"
        case 1900...: label = "1080p"
        case 1200...: label = "720p"
        default: label = "SD"
        }
        return "\(w) × \(h) (\(label))"
    }
    var durationText: String? {
        guard let d = durationMs, d > 0 else { return nil }
        let s = Int(d / 1000)
        return s >= 3600 ? String(format: "%d:%02d:%02d", s / 3600, s % 3600 / 60, s % 60)
            : String(format: "%d:%02d", s / 60, s % 60)
    }
}

enum Fmt {
    private static let dates: DateFormatter = {
        let f = DateFormatter()
        f.dateStyle = .medium
        f.timeStyle = .short
        f.doesRelativeDateFormatting = true
        return f
    }()
    private static let iso: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()
    private static let isoPlain = ISO8601DateFormatter()

    static func date(_ d: Date) -> String { d == .distantPast ? "—" : dates.string(from: d) }
    static func size(_ n: Int64) -> String { ByteCountFormatter.string(fromByteCount: n, countStyle: .file) }
    static func parse(_ s: String?) -> Date {
        guard let s else { return .distantPast }
        return iso.date(from: s) ?? isoPlain.date(from: s) ?? .distantPast
    }
}

/// Real macOS file-type icons (the same ones Finder shows), cached per extension.
@MainActor
enum FileIcons {
    private static var cache: [String: NSImage] = [:]

    static func icon(for f: DriveFile) -> NSImage {
        let key = f.isFolder ? "/folder" : f.ext
        if let i = cache[key] { return i }
        let type: UTType = f.isFolder ? .folder : (UTType(filenameExtension: f.ext) ?? .data)
        let i = NSWorkspace.shared.icon(for: type)
        cache[key] = i
        return i
    }
}

extension DriveAPI {
    static let fileFields = "id,name,mimeType,size,modifiedTime,createdTime,parents,starred,trashed,webViewLink,"
        + "thumbnailLink,driveId,owners(displayName),videoMediaMetadata(width,height,durationMillis),"
        + "shortcutDetails(targetId,targetMimeType),capabilities(canRename,canTrash,canAddChildren,canMoveItemWithinDrive)"

    static func parse(_ f: [String: Any]) -> DriveFile? {
        guard let id = f["id"] as? String, let name = f["name"] as? String else { return nil }
        var d = DriveFile(id: id, name: name, mime: (f["mimeType"] as? String) ?? "")
        d.size = Int64((f["size"] as? String) ?? "") ?? 0
        d.modified = Fmt.parse(f["modifiedTime"] as? String)
        d.created = Fmt.parse(f["createdTime"] as? String)
        d.parents = (f["parents"] as? [String]) ?? []
        d.starred = (f["starred"] as? Bool) ?? false
        d.trashed = (f["trashed"] as? Bool) ?? false
        d.webLink = f["webViewLink"] as? String
        d.thumb = f["thumbnailLink"] as? String
        d.driveId = f["driveId"] as? String
        d.owner = ((f["owners"] as? [[String: Any]])?.first?["displayName"]) as? String
        if let v = f["videoMediaMetadata"] as? [String: Any] {
            d.width = v["width"] as? Int
            d.height = v["height"] as? Int
            d.durationMs = Int64((v["durationMillis"] as? String) ?? "")
        }
        if let s = f["shortcutDetails"] as? [String: Any] {
            d.targetID = s["targetId"] as? String
            d.targetMime = s["targetMimeType"] as? String
        }
        if let c = f["capabilities"] as? [String: Any] {
            d.canRename = (c["canRename"] as? Bool) ?? true
            d.canTrash = (c["canTrash"] as? Bool) ?? true
            d.canMove = (c["canMoveItemWithinDrive"] as? Bool) ?? true
            d.canAddChildren = (c["canAddChildren"] as? Bool) ?? true
        }
        return d
    }

    /// Runs a files.list query and follows pages up to `limit` results.
    func files(q: String, orderBy: String? = nil, driveId: String? = nil, limit: Int = .max) async throws -> [DriveFile] {
        var query: [String: String] = [
            "q": q, "fields": "nextPageToken,files(\(Self.fileFields))",
            "pageSize": String(min(limit, 1000)),
            "supportsAllDrives": "true", "includeItemsFromAllDrives": "true",
        ]
        if let driveId {
            query["corpora"] = "drive"
            query["driveId"] = driveId
        } else {
            query["corpora"] = "allDrives"
        }
        if let orderBy { query["orderBy"] = orderBy }
        var out: [DriveFile] = []
        while out.count < limit {
            let page = try await call("GET", "files", query)
            out += ((page["files"] as? [[String: Any]]) ?? []).compactMap(Self.parse)
            guard let next = page["nextPageToken"] as? String, !next.isEmpty else { break }
            query["pageToken"] = next
        }
        return out
    }

    func contents(of folderID: String) async throws -> [DriveFile] {
        try await files(q: "'\(Self.quote(folderID))' in parents and trashed = false")
    }

    func subfolders(of folderID: String) async throws -> [DriveFile] {
        try await files(q: "'\(Self.quote(folderID))' in parents and mimeType = '\(Self.folderMime)' and trashed = false",
                        orderBy: "name")
    }

    func find(_ text: String, driveId: String?) async throws -> [DriveFile] {
        try await files(q: "name contains '\(Self.quote(text))' and trashed = false", driveId: driveId, limit: 500)
    }

    func recent(driveId: String?) async throws -> [DriveFile] {
        try await files(q: "mimeType != '\(Self.folderMime)' and trashed = false",
                        orderBy: "modifiedTime desc", driveId: driveId, limit: 200)
    }

    func starredFiles() async throws -> [DriveFile] {
        try await files(q: "starred = true and trashed = false", limit: 1000)
    }

    func trashedFiles(driveId: String?) async throws -> [DriveFile] {
        try await files(q: "trashed = true", driveId: driveId, limit: 1000)
    }

    func file(_ id: String) async throws -> DriveFile {
        let f = try await call("GET", "files/\(id)", ["fields": Self.fileFields, "supportsAllDrives": "true"])
        guard let d = Self.parse(f) else { throw APIError.http(0, "unexpected reply") }
        return d
    }

    private func patch(_ id: String, _ body: [String: Any], _ extra: [String: String] = [:]) async throws -> DriveFile {
        var q = ["fields": Self.fileFields, "supportsAllDrives": "true"]
        q.merge(extra) { _, b in b }
        let f = try await call("PATCH", "files/\(id)", q, body: body)
        guard let d = Self.parse(f) else { throw APIError.http(0, "unexpected reply") }
        return d
    }

    func rename(_ id: String, to name: String) async throws -> DriveFile { try await patch(id, ["name": name]) }
    func setTrashed(_ id: String, _ on: Bool) async throws -> DriveFile { try await patch(id, ["trashed": on]) }
    func setStarred(_ id: String, _ on: Bool) async throws -> DriveFile { try await patch(id, ["starred": on]) }

    func move(_ id: String, from: String, to: String) async throws -> DriveFile {
        try await patch(id, [:], ["addParents": to, "removeParents": from])
    }

    func makeFolder(_ name: String, in parent: String) async throws -> DriveFile {
        let f = try await call("POST", "files", ["fields": Self.fileFields, "supportsAllDrives": "true"],
                               body: ["name": name, "mimeType": Self.folderMime, "parents": [parent]])
        guard let d = Self.parse(f) else { throw APIError.http(0, "unexpected reply") }
        return d
    }

    func duplicate(_ file: DriveFile) async throws -> DriveFile {
        let base = (file.name as NSString).deletingPathExtension
        let ext = (file.name as NSString).pathExtension
        return try await copy(file, named: ext.isEmpty ? "\(base) copy" : "\(base) copy.\(ext)", into: nil)
    }

    /// Google makes the copy itself: nothing is downloaded. Without a folder it goes next to the original.
    func copy(_ file: DriveFile, named name: String, into folder: String?) async throws -> DriveFile {
        var body: [String: Any] = ["name": name]
        if let folder { body["parents"] = [folder] }
        let f = try await call("POST", "files/\(file.targetID ?? file.id)/copy",
                               ["fields": Self.fileFields, "supportsAllDrives": "true"], body: body)
        guard let d = Self.parse(f) else { throw APIError.http(0, "unexpected reply") }
        return d
    }

    /// My Drive's real folder ID ("root" is only an alias, and moves need the real one).
    func rootID() async throws -> String {
        let f = try await call("GET", "files/root", ["fields": "id"])
        return (f["id"] as? String) ?? "root"
    }

    func thumbnail(_ link: String) async -> NSImage? {
        // Ask for a larger picture than the default 220 px.
        let big = link.replacingOccurrences(of: #"=s\d+$"#, with: "=s480", options: .regularExpression)
        guard let url = URL(string: big), let token = try? await tokens.token() else { return nil }
        var req = URLRequest(url: url)
        req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        guard let (data, resp) = try? await URLSession.shared.data(for: req),
              (resp as? HTTPURLResponse)?.statusCode == 200 else { return nil }
        return NSImage(data: data)
    }

    /// Uploads a local file into a Drive folder, reporting the bytes that arrived.
    /// All of it goes in one request, so nothing waits between pieces; after a dropped
    /// connection it carries on from what Google already has, in large pieces. Cancelling the task ends it, and leaves nothing on Drive.
    func upload(_ local: URL, to parent: String, control: UploadControl = UploadControl(),
                progress: @escaping @Sendable (Int64) -> Void) async throws -> DriveFile {
        let file = try FileHandle(forReadingFrom: local)
        defer { try? file.close() }
        let size = Int64(try file.seekToEnd())
        // A connection of its own: on the shared one all uploads would divide the speed of one.
        let line = URLSession(configuration: .ephemeral)
        control.use(line)
        defer { control.use(nil); line.finishTasksAndInvalidate() }

        var c = URLComponents(string: Google.api + "/upload/drive/v3/files")!
        c.queryItems = [.init(name: "uploadType", value: "resumable"), .init(name: "supportsAllDrives", value: "true"),
                        .init(name: "fields", value: Self.fileFields)]
        var start = URLRequest(url: c.url!)
        start.httpMethod = "POST"
        start.setValue("application/json; charset=utf-8", forHTTPHeaderField: "Content-Type")
        start.setValue(String(size), forHTTPHeaderField: "X-Upload-Content-Length")
        start.httpBody = try JSONSerialization.data(withJSONObject: ["name": local.lastPathComponent, "parents": [parent]])
        // Opening an upload makes nothing on Drive yet, so it can be tried again.
        let (_, opened) = try await send(start, repeatable: true)
        guard let session = opened.value(forHTTPHeaderField: "Location").flatMap(URL.init(string:)) else {
            throw APIError.uploadLost
        }

        var sent: Int64 = 0
        var failures = 0
        var ask = false // after a failure: ask how much arrived
        var whole = size > 0 // the first try sends everything
        var lastOut = false // the last piece was sent, so the file may be there before we hear of it
        while true {
            if Task.isCancelled {
                if lastOut { await takeBack(file, size: size, session: session) }
                throw CancellationError()
            }
            if control.paused {
                await control.waitWhilePaused()
                ask = true
                continue
            }
            // Google wants multiples of 256 KB. With a speed limit a piece is a second's worth.
            let limit = SpeedLimit.current
            let piece: Int64 = limit > 0 ? max(1, min(64 << 20, limit) >> 18) << 18 : 64 << 20
            if limit > 0 {
                whole = false
                if !ask { await SpeedLimit.wait(for: min(piece, size - sent)) }
            }
            do {
                if !ask { lastOut = whole || sent + piece >= size }
                let all = whole ? local : nil
                whole = false
                switch try await putPiece(of: file, size: size, from: ask ? nil : sent, piece: piece, all: all, to: session,
                                          over: line, progress: progress) {
                case .finished(let f):
                    if Task.isCancelled { continue } // stopped just as it arrived
                    progress(size)
                    return f
                case .has(let n):
                    if n > sent { failures = 0 }
                    sent = n
                    ask = false
                    progress(sent)
                }
            } catch {
                let passing = (error as? APIError)?.passing ?? (error as? URLError).map { $0.code != .cancelled } ?? false
                if Task.isCancelled { continue }
                if control.wasInterrupted() {
                    ask = true
                    continue
                }
                failures += 1
                guard passing, failures <= 10 else { throw error }
                ask = true
                try? await Self.pause(failures) // ends at once when it's stopped
            }
        }
    }

    /// Stopped while the last piece was on its way: if Google has the whole file by
    /// now, it goes to the trash. Runs on its own, because the upload's task has ended.
    private func takeBack(_ file: FileHandle, size: Int64, session: URL) async {
        await Task {
            for attempt in 1...3 {
                switch try? await putPiece(of: file, size: size, from: nil, piece: 0, to: session, timeout: 10, progress: { _ in }) {
                case .finished(let f):
                    if (try? await setTrashed(f.id, true)) != nil { return }
                case .has(let n) where n < size:
                    return // not all of it arrived, so there is no file
                default:
                    break
                }
                try? await Self.pause(attempt)
            }
        }.value
    }

    private enum PieceResult { case finished(DriveFile), has(Int64) }

    /// Sends the piece that starts at `from`, or `all` of the file; without either it only asks how much Google has.
    private func putPiece(of file: FileHandle, size: Int64, from: Int64?, piece: Int64, all: URL? = nil, to session: URL,
                          over line: URLSession = .shared,
                          timeout: TimeInterval = 120, progress: @escaping @Sendable (Int64) -> Void) async throws -> PieceResult {
        var put = URLRequest(url: session)
        put.httpMethod = "PUT"
        put.timeoutInterval = timeout
        var body = Data()
        if all != nil {
            put.setValue("bytes 0-\(size - 1)/\(size)", forHTTPHeaderField: "Content-Range")
        } else if let from, size > 0 {
            try file.seek(toOffset: UInt64(from))
            body = try file.read(upToCount: Int(min(piece, size - from))) ?? Data()
            guard !body.isEmpty else { throw CocoaError(.fileReadUnknown) } // it was cut short meanwhile
            put.setValue("bytes \(from)-\(from + Int64(body.count) - 1)/\(size)", forHTTPHeaderField: "Content-Range")
        } else {
            put.setValue("bytes */\(size)", forHTTPHeaderField: "Content-Range")
        }
        let base = from ?? 0
        let report = UploadProgress { progress(base + $0) }
        let (data, resp) = if let all {
            try await line.upload(for: put, fromFile: all, delegate: report)
        } else {
            try await line.upload(for: put, from: body, delegate: report)
        }
        guard let http = resp as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        switch http.statusCode {
        case 200, 201:
            guard let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any], let f = Self.parse(obj) else {
                throw APIError.http(0, "unexpected reply")
            }
            return .finished(f)
        case 308: // "Range: bytes=0-N" means N+1 bytes arrived; without it, none
            let last = http.value(forHTTPHeaderField: "Range")?.split(separator: "-").last.flatMap { Int64($0) }
            return .has(last.map { $0 + 1 } ?? 0)
        case 404, 410:
            throw APIError.uploadLost
        default:
            throw APIError(http.statusCode, data)
        }
    }
}

final class UploadProgress: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    let report: @Sendable (Int64) -> Void
    init(report: @escaping @Sendable (Int64) -> Void) { self.report = report }

    func urlSession(_ session: URLSession, task: URLSessionTask, didSendBodyData bytesSent: Int64,
                    totalBytesSent: Int64, totalBytesExpectedToSend: Int64) {
        report(totalBytesSent)
    }
}

/// Thumbnails fetched from Drive, kept in memory.
@MainActor
enum Thumbs {
    private static let cache = NSCache<NSString, NSImage>()

    static func cached(_ id: String) -> NSImage? { cache.object(forKey: id as NSString) }

    static func load(_ f: DriveFile, api: DriveAPI?) async -> NSImage? {
        if let c = cached(f.id) { return c }
        guard let link = f.thumb, let api, let img = await api.thumbnail(link) else { return nil }
        cache.setObject(img, forKey: f.id as NSString)
        return img
    }
}
