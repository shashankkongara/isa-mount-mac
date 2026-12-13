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

    /// Any Drive v3 call. `body` is sent as JSON.
    @discardableResult
    func call(_ method: String, _ path: String, _ query: [String: String] = [:],
              body: [String: Any]? = nil) async throws -> [String: Any] {
        var c = URLComponents(string: "https://www.googleapis.com/drive/v3/" + path)!
        c.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) }
        // URLComponents leaves "+" alone, and Google reads a bare "+" as a space.
        c.percentEncodedQuery = c.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
        var req = URLRequest(url: c.url!)
        req.httpMethod = method
        req.setValue("Bearer \(try await tokens.token())", forHTTPHeaderField: "Authorization")
        if let body {
            req.setValue("application/json; charset=utf-8", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let (data, resp) = try await URLSession.shared.data(for: req)
        let obj = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(code) else {
            let msg = ((obj["error"] as? [String: Any])?["message"] as? String) ?? "request failed"
            throw APIError.http(code, msg)
        }
        return obj
    }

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
        let name = ext.isEmpty ? "\(base) copy" : "\(base) copy.\(ext)"
        let f = try await call("POST", "files/\(file.id)/copy", ["fields": Self.fileFields, "supportsAllDrives": "true"],
                               body: ["name": name])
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

    /// Uploads a local file into a Drive folder, reporting progress from 0 to 1.
    func upload(_ local: URL, to parent: String, progress: @escaping @Sendable (Double) -> Void) async throws -> DriveFile {
        var c = URLComponents(string: "https://www.googleapis.com/upload/drive/v3/files")!
        c.queryItems = [.init(name: "uploadType", value: "resumable"), .init(name: "supportsAllDrives", value: "true"),
                        .init(name: "fields", value: Self.fileFields)]
        var start = URLRequest(url: c.url!)
        start.httpMethod = "POST"
        start.setValue("Bearer \(try await tokens.token())", forHTTPHeaderField: "Authorization")
        start.setValue("application/json; charset=utf-8", forHTTPHeaderField: "Content-Type")
        start.httpBody = try JSONSerialization.data(withJSONObject: ["name": local.lastPathComponent, "parents": [parent]])
        let (sdata, sresp) = try await URLSession.shared.data(for: start)
        guard let http = sresp as? HTTPURLResponse, http.statusCode == 200,
              let loc = http.value(forHTTPHeaderField: "Location"), let session = URL(string: loc) else {
            let obj = (try? JSONSerialization.jsonObject(with: sdata) as? [String: Any]) ?? [:]
            let msg = ((obj["error"] as? [String: Any])?["message"] as? String) ?? "couldn't start the upload"
            throw APIError.http((sresp as? HTTPURLResponse)?.statusCode ?? 0, msg)
        }
        var put = URLRequest(url: session)
        put.httpMethod = "PUT"
        let (data, resp) = try await URLSession.shared.upload(for: put, fromFile: local,
                                                              delegate: UploadProgress(report: progress))
        let obj = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
        guard let code = (resp as? HTTPURLResponse)?.statusCode, (200..<300).contains(code),
              let d = Self.parse(obj) else {
            let msg = ((obj["error"] as? [String: Any])?["message"] as? String) ?? "upload failed"
            throw APIError.http((resp as? HTTPURLResponse)?.statusCode ?? 0, msg)
        }
        return d
    }
}

final class UploadProgress: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    let report: @Sendable (Double) -> Void
    init(report: @escaping @Sendable (Double) -> Void) { self.report = report }

    func urlSession(_ session: URLSession, task: URLSessionTask, didSendBodyData bytesSent: Int64,
                    totalBytesSent: Int64, totalBytesExpectedToSend: Int64) {
        guard totalBytesExpectedToSend > 0 else { return }
        report(Double(totalBytesSent) / Double(totalBytesExpectedToSend))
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
