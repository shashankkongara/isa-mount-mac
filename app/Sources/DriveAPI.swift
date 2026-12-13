import Foundation

/// A drive, folder or file the user can show in Finder.
struct DriveItem: Identifiable, Hashable {
    let id: String
    let name: String
    let kind: String // my_drive | shared_drive | folder | file
    var size: Int64? = nil

    var isFolder: Bool { kind != "file" }
    var symbol: String { kindSymbol(kind) }
    var sizeText: String? {
        guard let size else { return nil }
        return ByteCountFormatter.string(fromByteCount: size, countStyle: .file)
    }
    func asMount(account: String) -> MountItem { MountItem(name: name, id: id, kind: kind, account: account) }
}

/// Caches and refreshes the short-lived access token.
actor TokenProvider {
    private let clientID: String, clientSecret: String, refreshToken: String
    private var access: String?
    private var expiry = Date.distantPast

    init(clientID: String, clientSecret: String, refreshToken: String) {
        self.clientID = clientID
        self.clientSecret = clientSecret
        self.refreshToken = refreshToken
    }

    func seed(_ token: String, expiresIn: Double) {
        access = token
        expiry = Date().addingTimeInterval(expiresIn - 60)
    }

    func token() async throws -> String {
        if let a = access, Date() < expiry { return a }
        let t = try await GoogleAuth.refresh(clientID: clientID, clientSecret: clientSecret, refreshToken: refreshToken)
        seed(t.accessToken, expiresIn: t.expiresIn)
        return t.accessToken
    }
}

struct DriveAPI {
    let tokens: TokenProvider
    static let folderMime = "application/vnd.google-apps.folder"

    enum APIError: LocalizedError {
        case http(Int, String), notFolder, badLink
        var errorDescription: String? {
            switch self {
            case .http(let c, let m): return "Google Drive error \(c): \(m)"
            case .notFolder: return "That link is a Google Doc, Sheet or Slides file, which can't be shown in Finder."
            case .badLink: return "Couldn't find a folder ID in that link."
            }
        }
    }

    private func get(_ path: String, _ query: [String: String]) async throws -> [String: Any] {
        var c = URLComponents(string: "https://www.googleapis.com/drive/v3/" + path)!
        c.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) }
        var req = URLRequest(url: c.url!)
        req.setValue("Bearer \(try await tokens.token())", forHTTPHeaderField: "Authorization")
        let (data, resp) = try await URLSession.shared.data(for: req)
        let obj = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard code == 200 else {
            let msg = ((obj["error"] as? [String: Any])?["message"] as? String) ?? "request failed"
            throw APIError.http(code, msg)
        }
        return obj
    }

    /// Follows nextPageToken and returns every element of `key`.
    private func all(_ path: String, _ query: [String: String], key: String) async throws -> [[String: Any]] {
        var out: [[String: Any]] = []
        var q = query
        while true {
            let page = try await get(path, q)
            out += (page[key] as? [[String: Any]]) ?? []
            guard let next = page["nextPageToken"] as? String, !next.isEmpty else { return out }
            q["pageToken"] = next
        }
    }

    func userEmail() async throws -> String {
        let r = try await get("about", ["fields": "user(emailAddress)"])
        return ((r["user"] as? [String: Any])?["emailAddress"] as? String) ?? "Google account"
    }

    func sharedDrives() async throws -> [DriveItem] {
        try await all("drives", ["pageSize": "100", "fields": "nextPageToken,drives(id,name)"], key: "drives")
            .compactMap { d in
                guard let id = d["id"] as? String, let name = d["name"] as? String else { return nil }
                return DriveItem(id: id, name: name, kind: "shared_drive")
            }
            .sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
    }

    /// Folders and streamable files (Google Docs/Sheets can't be shown in Finder).
    private static let showable = "(mimeType = '\(folderMime)' or not mimeType contains 'application/vnd.google-apps.')"

    func sharedWithMe() async throws -> [DriveItem] {
        try await items(query: "sharedWithMe = true and \(Self.showable) and trashed = false")
    }

    func children(of id: String) async throws -> [DriveItem] {
        try await items(query: "'\(Self.quote(id))' in parents and \(Self.showable) and trashed = false")
    }

    /// Searches every drive this account can see by name.
    func search(_ text: String) async throws -> [DriveItem] {
        let t = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty else { return [] }
        return try await items(query: "name contains '\(Self.quote(t))' and \(Self.showable) and trashed = false",
                               limit: 200)
    }

    static func quote(_ s: String) -> String {
        s.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "'", with: "\\'")
    }

    private func items(query: String, limit: Int = .max) async throws -> [DriveItem] {
        var q: [String: String] = [
            "q": query, "fields": "nextPageToken,files(id,name,mimeType,size)",
            "pageSize": String(min(limit, 1000)), "orderBy": "folder,name",
            "supportsAllDrives": "true", "includeItemsFromAllDrives": "true", "corpora": "allDrives",
        ]
        var out: [DriveItem] = []
        while out.count < limit {
            let page = try await get("files", q)
            for f in (page["files"] as? [[String: Any]]) ?? [] {
                guard let id = f["id"] as? String, let name = f["name"] as? String else { continue }
                if (f["mimeType"] as? String) == Self.folderMime {
                    out.append(DriveItem(id: id, name: name, kind: "folder"))
                } else {
                    out.append(DriveItem(id: id, name: name, kind: "file",
                                         size: Int64((f["size"] as? String) ?? "") ?? 0))
                }
            }
            guard let next = page["nextPageToken"] as? String, !next.isEmpty else { break }
            q["pageToken"] = next
        }
        return out
    }

    /// Turns a pasted Drive link (or bare ID) into a mountable item with its real name.
    func resolve(link: String) async throws -> DriveItem {
        guard let id = Self.extractID(link) else { throw APIError.badLink }
        if id.hasPrefix("0A"), id.count == 19,
           let d = try? await get("drives/\(id)", ["fields": "id,name"]), let name = d["name"] as? String {
            return DriveItem(id: id, name: name, kind: "shared_drive")
        }
        let f = try await get("files/\(id)", ["fields": "id,name,mimeType,size", "supportsAllDrives": "true"])
        let name = (f["name"] as? String) ?? id
        let mime = (f["mimeType"] as? String) ?? ""
        if mime == Self.folderMime { return DriveItem(id: id, name: name, kind: "folder") }
        guard !mime.hasPrefix("application/vnd.google-apps.") else { throw APIError.notFolder }
        return DriveItem(id: id, name: name, kind: "file", size: Int64((f["size"] as? String) ?? ""))
    }

    static func extractID(_ link: String) -> String? {
        let s = link.trimmingCharacters(in: .whitespacesAndNewlines)
        for pattern in ["folders/([A-Za-z0-9_-]+)", "file/d/([A-Za-z0-9_-]+)", "[?&]id=([A-Za-z0-9_-]+)",
                        "^([A-Za-z0-9_-]{10,})$"] {
            if let r = s.range(of: pattern, options: .regularExpression) {
                let m = String(s[r])
                let id = m.replacingOccurrences(of: "folders/", with: "").replacingOccurrences(of: "file/d/", with: "")
                    .replacingOccurrences(of: "?id=", with: "").replacingOccurrences(of: "&id=", with: "")
                if !id.isEmpty { return id }
            }
        }
        return nil
    }
}
