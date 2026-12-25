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
    private var renewing: Task<GoogleAuth.Tokens, Error>?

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
        // Everyone who needs a token right now waits for the same request.
        let task = renewing ?? Task { [clientID, clientSecret, refreshToken] in
            try await GoogleAuth.refresh(clientID: clientID, clientSecret: clientSecret, refreshToken: refreshToken)
        }
        renewing = task
        defer { renewing = nil }
        let t = try await task.value
        seed(t.accessToken, expiresIn: t.expiresIn)
        return t.accessToken
    }

    /// Google turned this token down before its time.
    func drop(_ token: String) {
        if access == token { access = nil }
    }
}

struct DriveAPI {
    let tokens: TokenProvider
    static let folderMime = "application/vnd.google-apps.folder"

    enum APIError: LocalizedError {
        case http(Int, String, reason: String = ""), notFolder, badLink, uploadLost
        var errorDescription: String? {
            switch self {
            case .http(let code, let message, let reason):
                switch reason {
                case "storageQuotaExceeded", "teamDriveFileLimitExceeded": return "This Google Drive is full."
                case "uploadLimitExceeded", "dailyLimitExceeded": return "Google Drive's daily upload limit is reached. Try again tomorrow."
                case "insufficientFilePermissions", "insufficientPermissions", "insufficientParentPermissions":
                    return "This account isn't allowed to do that here."
                default: break
                }
                if code == 404 { return "It's no longer on Google Drive, or this account can't open it." }
                if code == 429 || reason.hasSuffix("RateLimitExceeded") || reason == "rateLimitExceeded" {
                    return "Google is limiting requests right now. Try again in a minute."
                }
                return "Google Drive error \(code): \(message)"
            case .notFolder: return "That link is a Google Doc, Sheet or Slides file, which can't be shown in Finder."
            case .badLink: return "Couldn't find a folder ID in that link."
            case .uploadLost: return "Google Drive lost track of the upload. Start it again."
            }
        }

        /// Google asks to try later, or had a problem of its own.
        var passing: Bool {
            guard case .http(let code, _, let reason) = self else { return false }
            return code == 429 || code >= 500 || (code == 403 && ["rateLimitExceeded", "userRateLimitExceeded"].contains(reason))
        }

        init(_ code: Int, _ data: Data) {
            let obj = (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
            let e = obj["error"] as? [String: Any]
            let reason = ((e?["errors"] as? [[String: Any]])?.first?["reason"] as? String) ?? ""
            self = .http(code, (e?["message"] as? String) ?? "request failed", reason: reason)
        }
    }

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
        if let body {
            req.setValue("application/json; charset=utf-8", forHTTPHeaderField: "Content-Type")
            req.httpBody = try JSONSerialization.data(withJSONObject: body)
        }
        let data = try await send(req, repeatable: method != "POST").0
        return (try? JSONSerialization.jsonObject(with: data) as? [String: Any]) ?? [:]
    }

    /// Sends a request with this account's sign-in and rides out short troubles: a
    /// dropped connection, Google asking to slow down, a token that ended early.
    /// A request that isn't `repeatable` (making a folder, a copy) is only sent again
    /// when Google surely did nothing with it.
    func send(_ request: URLRequest, repeatable: Bool) async throws -> (Data, HTTPURLResponse) {
        var renewed = false
        var attempt = 0
        while true {
            attempt += 1
            let token = try await tokens.token()
            var req = request
            req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
            do {
                let (data, resp) = try await URLSession.shared.data(for: req)
                guard let http = resp as? HTTPURLResponse else { throw URLError(.badServerResponse) }
                if (200..<300).contains(http.statusCode) { return (data, http) }
                if http.statusCode == 401, !renewed {
                    renewed = true
                    await tokens.drop(token)
                    continue
                }
                let error = APIError(http.statusCode, data)
                guard error.passing, repeatable || http.statusCode < 500, attempt < 5 else { throw error }
            } catch let e as URLError {
                guard repeatable, e.code != .cancelled, attempt < 4 else { throw e }
            }
            try await Self.pause(attempt)
        }
    }

    /// Waits before the next attempt, longer every time.
    static func pause(_ attempt: Int) async throws {
        let seconds = min(30, 0.5 * pow(2, Double(attempt - 1))) * Double.random(in: 1...1.5)
        try await Task.sleep(nanoseconds: UInt64(seconds * 1_000_000_000))
    }

    private func get(_ path: String, _ query: [String: String]) async throws -> [String: Any] {
        try await call("GET", path, query)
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
