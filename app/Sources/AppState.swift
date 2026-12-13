import AppKit
import Foundation
import ServiceManagement

@MainActor
final class AppState: ObservableObject {
    @Published var config = AppConfig()
    @Published var fuseInstalled = FuseT.installed
    @Published var mounted = false
    @Published var status: EngineStatus?
    @Published var speedMBs = 0.0
    @Published var authProblem = false
    @Published var busy: String?
    @Published var errorMessage: String?
    @Published var launchAtLogin = SMAppService.mainApp.status == .enabled

    private var lastMB: Int?
    private var lastTime = Date()
    private var timer: Timer?
    private var tokens: [String: TokenProvider] = [:]

    var accounts: [Account] { config.accounts ?? [] }
    var signedIn: Bool { !accounts.isEmpty }
    var needsSetup: Bool { !fuseInstalled || !signedIn || config.mounts.isEmpty }
    var clientID: String { config.custom_client == true ? config.client_id : Secrets.clientID }
    var clientSecret: String { config.custom_client == true ? config.client_secret : Secrets.clientSecret }
    var inApplications: Bool {
        let p = Bundle.main.bundlePath
        return (p.hasPrefix("/Applications/") || p.hasPrefix(Paths.home.path + "/Applications/"))
            && !p.contains("AppTranslocation")
    }

    init() {
        LegacyNames.migrate() // before reading the config: it may move it
        config = Store.load()
        migrateToAccounts()
        // Downloaded apps carry a quarantine flag; clear it so launchd may run the bundled engine.
        if inApplications {
            Engine.run("/usr/bin/xattr", ["-dr", "com.apple.quarantine", Bundle.main.bundlePath])
        }
        // Keep the agent pointing at this copy of the app (it may have been moved/updated).
        if signedIn, !config.mounts.isEmpty, inApplications, fuseInstalled {
            Task.detached { try? Engine.writePlist(); if !Engine.isLoaded { try? Engine.start() } }
        }
        refresh()
        timer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] _ in
            Task { @MainActor in self?.refresh() }
        }
    }

    // MARK: - Menu bar

    var icon: String {
        if authProblem { return "externaldrive.badge.exclamationmark" }
        if !mounted { return "externaldrive.badge.xmark" }
        if speedMBs >= 0.5 { return "externaldrive.badge.icloud" }
        return "externaldrive.fill"
    }

    var stateText: String {
        if let b = busy { return b }
        if authProblem { return "Sign-in needed" }
        if needsSetup { return "Setup needed" }
        return mounted ? "Mounted" : "Not mounted"
    }

    func refresh() {
        Task.detached(priority: .utility) {
            let m = Engine.isMounted()
            let st = await Engine.status()
            let auth = Engine.logShowsAuthError()
            await MainActor.run { self.apply(mounted: m, status: st, auth: auth) }
        }
    }

    private func apply(mounted m: Bool, status st: EngineStatus?, auth: Bool) {
        // Assign only on change: every @Published write redraws the windows.
        if mounted != m { mounted = m }
        let someAccountFailed = st?.accounts?.contains { !$0.ok } ?? false
        let problem = signedIn && !config.mounts.isEmpty && ((auth && !m) || someAccountFailed)
        if authProblem != problem { authProblem = problem }
        let now = Date()
        var speed = 0.0
        if let st, let last = lastMB {
            let dt = now.timeIntervalSince(lastTime)
            if dt > 0 { speed = max(0, Double(st.downloaded_mb - last) / dt) }
        }
        if abs(speed - speedMBs) > 0.05 { speedMBs = speed }
        lastMB = st?.downloaded_mb
        lastTime = now
        if status != st { status = st }
        let fuse = FuseT.installed
        if fuseInstalled != fuse { fuseInstalled = fuse }
    }

    // MARK: - Google accounts

    /// Before 2.2 there was one account in token.json; it becomes the first
    /// account (read-only, as it was signed in), and every item belongs to it.
    private func migrateToAccounts() {
        guard config.accounts == nil, Store.loadRefreshToken(from: Paths.token) != nil else { return }
        let a = Account(id: Self.newAccountID(), email: config.account_email ?? "Google account",
                        token_file: Paths.token.path, can_write: false)
        config.accounts = [a]
        for i in config.mounts.indices where config.mounts[i].account == nil { config.mounts[i].account = a.id }
        try? Store.save(config) // no restart: the running engine reads the old keys the same way
    }

    static func newAccountID() -> String {
        String(UUID().uuidString.replacingOccurrences(of: "-", with: "").prefix(8)).lowercased()
    }

    func account(id: String?) -> Account? {
        guard let id else { return accounts.first }
        return accounts.first { $0.id == id }
    }

    func items(of a: Account) -> [MountItem] {
        config.mounts.filter { ($0.account ?? accounts.first?.id) == a.id }
    }

    /// The engine's last word on this account: nil when fine (or not running).
    func problem(_ a: Account) -> String? {
        guard let s = status?.accounts?.first(where: { $0.id == a.id }), !s.ok else { return nil }
        let e = s.error ?? ""
        if e.contains("invalid_grant") || e.contains("expired or revoked") || e.contains("unauthorized") {
            return "Sign-in expired"
        }
        return "Can't reach this account"
    }

    func api(_ a: Account) -> DriveAPI? {
        if let t = tokens[a.id] { return DriveAPI(tokens: t) }
        guard let rt = Store.loadRefreshToken(from: a.tokenURL) else { return nil }
        let t = TokenProvider(clientID: clientID, clientSecret: clientSecret, refreshToken: rt)
        tokens[a.id] = t
        return DriveAPI(tokens: t)
    }

    /// Adds a Google account, or signs an existing one in again (to renew it or
    /// to switch between read-only and full access).
    func signIn(write: Bool = true, again existing: Account? = nil) {
        busy = "Waiting for Google sign-in…"
        errorMessage = nil
        Task {
            defer { busy = nil }
            do {
                let t = try await GoogleAuth.signIn(clientID: clientID, clientSecret: clientSecret,
                                                    write: write, loginHint: existing?.email)
                guard let rt = t.refreshToken else {
                    throw GoogleAuth.AuthError.exchange("Google didn't return a refresh token. Try again.")
                }
                guard t.canRead else {
                    throw GoogleAuth.AuthError.exchange("ISA Mount needs access to your Google Drive files. Sign in again and leave the Drive box ticked.")
                }
                let tp = TokenProvider(clientID: clientID, clientSecret: clientSecret, refreshToken: rt)
                await tp.seed(t.accessToken, expiresIn: t.expiresIn)
                let email = (try? await DriveAPI(tokens: tp).userEmail()) ?? existing?.email ?? "Google account"

                var list = accounts
                // Same Google account again: replace its sign-in, keep its items.
                if let i = list.firstIndex(where: { $0.id == existing?.id || $0.email.lowercased() == email.lowercased() }) {
                    list[i].email = email
                    list[i].can_write = t.canWrite
                    try Store.saveRefreshToken(rt, to: list[i].tokenURL)
                    tokens[list[i].id] = tp
                } else {
                    let id = Self.newAccountID()
                    let a = Account(id: id, email: email, token_file: Paths.token(for: id).path, can_write: t.canWrite)
                    try Store.saveRefreshToken(rt, to: a.tokenURL)
                    tokens[id] = tp
                    list.append(a)
                }
                config.accounts = list
                authProblem = false
                try saveAndRestart()
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    /// Forgets an account and takes its items out of Finder.
    func removeAccount(_ a: Account) {
        let first = accounts.first?.id
        config.mounts.removeAll { ($0.account ?? first) == a.id }
        config.accounts = accounts.filter { $0.id != a.id }
        tokens[a.id] = nil
        Store.deleteToken(at: a.tokenURL)
        if accounts.isEmpty {
            Engine.remove()
            try? Store.save(config)
        } else {
            persist()
        }
    }

    func setCustomClient(id: String, secret: String) {
        let useCustom = !id.isEmpty && !secret.isEmpty
        config.custom_client = useCustom ? true : nil
        config.client_id = useCustom ? id : ""
        config.client_secret = useCustom ? secret : ""
        // A sign-in belongs to the client that issued it: every account signs in again.
        for a in accounts { Store.deleteToken(at: a.tokenURL) }
        config.accounts = []
        config.mounts = []
        tokens = [:]
        Engine.remove()
        try? Store.save(config)
    }

    // MARK: - Mounts

    func isMounted(_ id: String) -> Bool { config.mounts.contains { $0.id == id } }

    func add(_ item: DriveItem, account: Account) {
        guard !isMounted(item.id) else { return }
        config.mounts.append(item.asMount(account: account.id))
        persist()
    }

    func remove(_ m: MountItem) {
        config.mounts.removeAll { $0.id == m.id }
        persist()
    }

    func rename(_ m: MountItem, to name: String) {
        guard let i = config.mounts.firstIndex(of: m), !name.isEmpty else { return }
        config.mounts[i].name = name
        persist()
    }

    func addLink(_ link: String, account: Account) async {
        guard let api = api(account) else { return }
        do { add(try await api.resolve(link: link), account: account) } catch { errorMessage = error.localizedDescription }
    }

    func setCache(_ gb: Int) {
        config.cache_max_gb = gb
        persist()
    }

    private func persist() {
        do { try saveAndRestart() } catch { errorMessage = error.localizedDescription }
    }

    /// Writes config.json (with the active OAuth client) and restarts the engine.
    private func saveAndRestart() throws {
        if config.custom_client != true {
            config.client_id = Secrets.clientID
            config.client_secret = Secrets.clientSecret
        }
        try Store.save(config)
        guard signedIn, fuseInstalled else { return }
        busy = "Restarting…"
        Task.detached {
            if await self.config.mounts.isEmpty { Engine.remove() } else { try? Engine.start() }
            try? await Task.sleep(nanoseconds: 1_500_000_000)
            await MainActor.run { self.busy = nil; self.refresh() }
        }
    }

    func restart() {
        busy = "Restarting…"
        Task.detached {
            try? Engine.start()
            try? await Task.sleep(nanoseconds: 1_500_000_000)
            await MainActor.run { self.busy = nil; self.refresh() }
        }
    }

    /// Refresh: the drive re-reads Google Drive, and Finder is told its folders changed.
    func refreshDrive() {
        Task {
            await Engine.refresh()
            NSWorkspace.shared.noteFileSystemChanged(Paths.mount.path)
        }
    }

    func unmountAll() {
        Task.detached { Engine.stop(); await MainActor.run { self.refresh() } }
    }

    // MARK: - Misc

    func installFuse() {
        busy = "Downloading FUSE-T…"
        Task {
            defer { busy = nil }
            do { try await FuseT.downloadAndOpenInstaller() } catch { errorMessage = error.localizedDescription }
        }
    }

    func openInFinder(_ m: MountItem? = nil) {
        // With one item the mount root *is* that item; with several, each is a folder.
        let single = config.mounts.count == 1 && config.mounts[0].kind != "file"
        let url = (m == nil || single) ? Paths.mount
            : Paths.mount.appendingPathComponent(m!.name.replacingOccurrences(of: "/", with: "／"))
        NSWorkspace.shared.open(url)
    }

    func openLog() { NSWorkspace.shared.open(Paths.log) }

    func setLaunchAtLogin(_ on: Bool) {
        do {
            if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
        } catch {
            errorMessage = "Couldn't change the login item: \(error.localizedDescription)"
        }
        launchAtLogin = SMAppService.mainApp.status == .enabled
    }
}
