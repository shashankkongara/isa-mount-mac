import Foundation

enum Paths {
    static let home = FileManager.default.homeDirectoryForCurrentUser
    static let support = home.appendingPathComponent("Library/Application Support/StreamMount")
    static let config = support.appendingPathComponent("config.json")
    static let token = support.appendingPathComponent("token.json")
    static let mount = home.appendingPathComponent("ISA Mount")
    /// Mount point used before the rename to ISA Mount (removed when empty).
    static let oldMount = home.appendingPathComponent("StreamMount")
    static let log = home.appendingPathComponent("Library/Logs/StreamMount.log")
    static let cache = home.appendingPathComponent("Library/Caches/StreamMount")
    static let agentLabel = "com.streammount.engine"
    static let agentPlist = home.appendingPathComponent("Library/LaunchAgents/\(agentLabel).plist")
    static var engine: URL { Bundle.main.bundleURL.appendingPathComponent("Contents/Helpers/streammount-engine") }
    static let statusURL = URL(string: "http://127.0.0.1:5574/status")!
}

/// One top-level folder under ~/ISA Mount.
struct MountItem: Codable, Identifiable, Hashable {
    var name: String
    var id: String
    var kind: String // "my_drive" | "shared_drive" | "folder"

    var symbol: String {
        switch kind {
        case "my_drive": return "externaldrive"
        case "shared_drive": return "person.2.fill"
        default: return "folder.fill"
        }
    }
    var kindLabel: String {
        switch kind {
        case "my_drive": return "My Drive"
        case "shared_drive": return "Shared drive"
        default: return "Folder"
        }
    }
}

/// config.json, read by the engine. Unknown keys are ignored by the engine.
struct AppConfig: Codable {
    var client_id = ""
    var client_secret = ""
    var token_file = Paths.token.path
    var mounts: [MountItem] = []
    var cache_max_gb = 0 // 0 = automatic
    var ahead_mb = 1024
    var workers = 8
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

    static func saveRefreshToken(_ token: String) throws {
        try ensureSupportDir()
        let data = try JSONSerialization.data(withJSONObject: ["refresh_token": token])
        try data.write(to: Paths.token, options: .atomic)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: Paths.token.path)
    }

    static func loadRefreshToken() -> String? {
        guard let data = try? Data(contentsOf: Paths.token),
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let t = obj["refresh_token"] as? String, !t.isEmpty else { return nil }
        return t
    }

    static func deleteToken() { try? FileManager.default.removeItem(at: Paths.token) }

    private static func ensureSupportDir() throws {
        try FileManager.default.createDirectory(at: Paths.support, withIntermediateDirectories: true,
                                                attributes: [.posixPermissions: 0o700])
    }
}
