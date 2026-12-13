import Foundation

/// One-time move from the app's previous internal names to ISA Mount ones.
/// This is the only place the previous names may appear: they are needed to
/// find what an older version left behind. Safe to run on every launch.
enum LegacyNames {
    private static let home = Paths.home
    private static let oldSupport = home.appendingPathComponent("Library/Application Support/StreamMount")
    private static let oldCache = home.appendingPathComponent("Library/Caches/StreamMount")
    private static let oldLog = home.appendingPathComponent("Library/Logs/StreamMount.log")
    private static let oldAgent = home.appendingPathComponent("Library/LaunchAgents/com.streammount.engine.plist")
    private static let oldMount = home.appendingPathComponent("StreamMount")
    private static let oldDefaults = "com.streammount.app"

    static func migrate() {
        let fm = FileManager.default

        // 1. The background engine: stop the old agent and remove it. AppState then
        //    installs and starts the new one (com.isamount.engine).
        if fm.fileExists(atPath: oldAgent.path) {
            Engine.run("/bin/launchctl", ["bootout", "gui/\(getuid())", oldAgent.path])
            Engine.unmount()
            try? fm.removeItem(at: oldAgent)
        }

        // 2. Settings, sign-ins and the build toolchain: move each item across,
        //    never overwriting something already in the new folder.
        if fm.fileExists(atPath: oldSupport.path) {
            try? fm.createDirectory(at: Paths.support, withIntermediateDirectories: true,
                                    attributes: [.posixPermissions: 0o700])
            for name in (try? fm.contentsOfDirectory(atPath: oldSupport.path)) ?? [] {
                let to = Paths.support.appendingPathComponent(name)
                if !fm.fileExists(atPath: to.path) {
                    try? fm.moveItem(at: oldSupport.appendingPathComponent(name), to: to)
                }
            }
            rmdir(oldSupport.path) // only if now empty
            fixTokenPaths()
        }

        // 3. Things that are rebuilt anyway.
        try? fm.removeItem(at: oldCache)
        try? fm.removeItem(at: oldLog)
        if !Engine.isMounted(at: oldMount) { rmdir(oldMount.path) }

        // 4. Window sizes and file browser choices.
        let d = UserDefaults.standard
        if let old = d.persistentDomain(forName: oldDefaults) {
            for (k, v) in old where d.object(forKey: k) == nil { d.set(v, forKey: k) }
            d.removePersistentDomain(forName: oldDefaults)
        }
    }

    /// config.json names each account's sign-in file by full path: point those at the new folder.
    private static func fixTokenPaths() {
        // Only touch a config that reads cleanly (Store.load falls back to an empty one).
        guard let data = try? Data(contentsOf: Paths.config),
              var c = try? JSONDecoder().decode(AppConfig.self, from: data) else { return }
        let old = oldSupport.path + "/"
        func fix(_ p: String) -> String {
            p.hasPrefix(old) ? Paths.support.appendingPathComponent(String(p.dropFirst(old.count))).path : p
        }
        var changed = false
        if c.token_file.hasPrefix(old) { c.token_file = fix(c.token_file); changed = true }
        if var accts = c.accounts {
            for i in accts.indices where accts[i].token_file.hasPrefix(old) {
                accts[i].token_file = fix(accts[i].token_file)
                changed = true
            }
            c.accounts = accts
        }
        if changed { try? Store.save(c) }
    }
}
