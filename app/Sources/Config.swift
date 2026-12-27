import Foundation

enum Paths {
    static let home = FileManager.default.homeDirectoryForCurrentUser
    static let support = home.appendingPathComponent("Library/Application Support/ISA Mount")
    static let config = support.appendingPathComponent("config.json")
    static let token = support.appendingPathComponent("token.json")
    static func token(for accountID: String) -> URL { support.appendingPathComponent("token-\(accountID).json") }
    static let stoppedUploads = support.appendingPathComponent("Uploads/Stopped")
    static let kept = support.appendingPathComponent("On This Mac")
    static let mount = home.appendingPathComponent("ISA Mount")
    static let log = home.appendingPathComponent("Library/Logs/ISA Mount.log")
    static let cache = home.appendingPathComponent("Library/Caches/ISA Mount")
    static let agentLabel = "com.isamount.engine"
    static let agentPlist = home.appendingPathComponent("Library/LaunchAgents/\(agentLabel).plist")
    static var engine: URL { Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/ISA Mount Engine") }
    static let statusURL = URL(string: "http://127.0.0.1:5574/status")!
}

/// Google's addresses. The checks in app/checks point them at a stand-in.
enum Google {
    static let api = "https://www.googleapis.com"
    static let token = "https://oauth2.googleapis.com/token"
}

/// A signed-in Google account. Its refresh token lives in `token_file`.
struct Account: Codable, Identifiable, Hashable {
    var id: String
    var email: String
    var token_file: String
    /// Signed in with full Drive access: Finder can rename, move, make folders and trash.
    var can_write: Bool?

    var canWrite: Bool { can_write == true }
    var tokenURL: URL { URL(fileURLWithPath: token_file) }
}

/// One top-level item under ~/ISA Mount.
struct MountItem: Codable, Identifiable, Hashable {
    var name: String
    var driveID: String // "root" for My Drive
    var kind: String // "my_drive" | "shared_drive" | "folder" | "file"
    var account: String? // Account.id; nil = the first account

    enum CodingKeys: String, CodingKey { case name, driveID = "id", kind, account }

    /// Drive's ID alone won't do: every account has a "root".
    var id: String { "\(account ?? "")/\(driveID)" }

    var symbol: String { kindSymbol(kind) }
    var kindLabel: String {
        switch kind {
        case "my_drive": return "My Drive"
        case "shared_drive": return "Shared drive"
        case "file": return "File"
        default: return "Folder"
        }
    }
}

func kindSymbol(_ kind: String) -> String {
    switch kind {
    case "my_drive": return "externaldrive"
    case "shared_drive": return "person.2.fill"
    case "file": return "film"
    default: return "folder.fill"
    }
}

/// config.json, read by the engine. Unknown keys are ignored by the engine.
struct AppConfig: Codable {
    var client_id = ""
    var client_secret = ""
    var token_file = Paths.token.path // used before multiple accounts; kept for older engines
    var accounts: [Account]?
    var mounts: [MountItem] = []
    var cache_max_gb = 0 // 0 = automatic
    var ahead_mb = 1024
    var workers = 8
    var limit_mb: Int? // speed limit for transfers, each way
    var account_email: String?
    var custom_client: Bool?
}

enum Store {
    static func load() -> AppConfig {
        guard let data = try? Data(contentsOf: Paths.config),
              let c = try? JSONDecoder().decode(AppConfig.self, from: data) else { return AppConfig() }
        return c
    }

    static func save(_ c: AppConfig) throws {
        try ensureSupportDir()
        let enc = JSONEncoder()
        enc.outputFormatting = [.prettyPrinted, .sortedKeys]
        try enc.encode(c).write(to: Paths.config, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: Paths.config.path)
    }

    static func saveRefreshToken(_ token: String, to url: URL) throws {
        try ensureSupportDir()
        let data = try JSONSerialization.data(withJSONObject: ["refresh_token": token])
        try data.write(to: url, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: url.path)
    }

    static func loadRefreshToken(from url: URL = Paths.token) -> String? {
        guard let data = try? Data(contentsOf: url),
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let t = obj["refresh_token"] as? String, !t.isEmpty else { return nil }
        return t
    }

    static func deleteToken(at url: URL) { try? FileManager.default.removeItem(at: url) }

    private static func ensureSupportDir() throws {
        try FileManager.default.createDirectory(at: Paths.support, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
    }
}
