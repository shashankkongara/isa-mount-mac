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
    @Published private(set) var signingIn = false
    /// Saved changes the drive will pick up later, because restarting now would
    /// interrupt this (a file that is open, or an unzip).
    @Published private(set) var waitingFor: String?

    private var lastMB: Int?
    private var lastTime = Date()
    private var timer: Timer?
    private var polling = false
    private var checkedVersion = false
    private var tokens: [String: TokenProvider] = [:]
    private var signInTask: Task<Void, Never>?
    private var restartTask: Task<Void, Never>?
    private var restarting = false
    private var changedAgain = false // while restarting
    @Published private var seenProblem = Date().timeIntervalSince1970 // older ones aren't news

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
    static let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? ""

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
        SpeedLimit.set(mb: config.limit_mb ?? 0)
        AutoUpload.shared.start { [weak self] id in
            guard let self, let a = self.accounts.first(where: { $0.id == id }) else { return nil }
            return self.api(a)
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
        if mounted { return "Mounted" }
        switch status?.state {
        case "starting": return "Starting…"
        case "waiting": return "Waiting for Google Drive…"
        default: return "Not mounted"
        }
    }

    /// What last kept a player from getting its data, if the person hasn't dismissed it.
    var lastProblem: String? {
        guard let p = status?.problem, p.at > seenProblem else { return nil }
        return p.text
    }

    func dismissProblem() { seenProblem = status?.problem?.at ?? seenProblem }

    /// Why an item in Finder can't be opened, as the engine found when it started.
    func problem(_ m: MountItem) -> String? {
        let acct = m.account ?? accounts.first?.id
        return status?.unavailable_items?.first { $0.id == m.driveID && $0.account == acct }?.error
    }

    func refresh() {
        guard !polling else { return }
        polling = true
        Task.detached(priority: .utility) {
            let m = Engine.isMounted()
            let st = await Engine.status()
            await MainActor.run {
                self.polling = false
                self.apply(mounted: m, status: st)
            }
        }
    }

    private func apply(mounted m: Bool, status st: EngineStatus?) {
        // Assign only on change: every @Published write redraws the windows.
        if mounted != m { mounted = m }
        let expired = st?.state == "sign_in" || (st?.accounts ?? []).contains { $0.sign_in_needed == true }
            || accounts.contains { Store.loadRefreshToken(from: $0.tokenURL) == nil }
        let problem = signedIn && !config.mounts.isEmpty && expired
        if authProblem != problem { authProblem = problem }
        let now = Date()
        var speed = 0.0
        if let st, let last = lastMB {
            let dt = now.timeIntervalSince(lastTime)
            if dt > 0 { speed = max(0, Double(st.downloaded_mb - last) / dt) }
        }
        if abs(speed - speedMBs) > 0.05 { speedMBs = speed }
        Keeps.shared.update(st?.keeps)
        Transfers.shared.update(st)
        lastMB = st?.downloaded_mb
        lastTime = now
        if status != st { status = st }
        let fuse = FuseT.installed
        if fuseInstalled != fuse { fuseInstalled = fuse }

        if let st, !checkedVersion, inApplications, !needsSetup, !restarting {
            // The app was updated, but the engine from before is still running.
            checkedVersion = true
            if st.version != Self.version { applyConfig() }
        }
        if waitingFor != nil { applyConfig() }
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

    /// Whose item this is, when another one has the same name (every account has a My Drive).
    func owner(_ m: MountItem) -> String? {
        guard config.mounts.contains(where: { $0.id != m.id && $0.name == m.name }) else { return nil }
        return account(id: m.account)?.email
    }

    /// The engine's last word on this account: nil when fine (or not running).
    func problem(_ a: Account) -> String? {
        if Store.loadRefreshToken(from: a.tokenURL) == nil { return "Sign-in missing" }
        guard let s = status?.accounts?.first(where: { $0.id == a.id }), !s.ok else { return nil }
        return s.sign_in_needed == true ? "Sign-in expired" : "Can't reach Google Drive"
    }

    func needsSignIn(_ a: Account) -> Bool {
        Store.loadRefreshToken(from: a.tokenURL) == nil
            || status?.accounts?.first { $0.id == a.id }?.sign_in_needed == true
    }

    func api(_ a: Account) -> DriveAPI? {
        if let t = tokens[a.id] { return DriveAPI(tokens: t) }
        guard let rt = Store.loadRefreshToken(from: a.tokenURL) else { return nil }
        let t = TokenProvider(clientID: clientID, clientSecret: clientSecret, refreshToken: rt)
        tokens[a.id] = t
        return DriveAPI(tokens: t)
    }

    /// Adds a Google account, or signs an existing one in again (to renew it or to
    /// switch between read-only and full access, which is picked on Google's page).
    func signIn(again existing: Account? = nil) {
        guard !signingIn else { return }
        busy = "Waiting for Google sign-in…"
        errorMessage = nil
        signingIn = true
        signInTask = Task {
            defer { busy = nil; signingIn = false }
            do {
                let t = try await GoogleAuth.signIn(clientID: clientID, clientSecret: clientSecret,
                                                    loginHint: existing?.email)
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
                saveAndRestart()
            } catch is CancellationError {
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    func cancelSignIn() { signInTask?.cancel() }

    /// Forgets an account and takes its items out of Finder.
    func removeAccount(_ a: Account) {
        let first = accounts.first?.id
        config.mounts.removeAll { ($0.account ?? first) == a.id }
        config.accounts = accounts.filter { $0.id != a.id }
        tokens[a.id] = nil
        Store.deleteToken(at: a.tokenURL)
        saveAndRestart()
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
        saveAndRestart()
    }

    // MARK: - Mounts

    func isAdded(_ item: DriveItem, account: Account) -> Bool {
        items(of: account).contains { $0.driveID == item.id }
    }

    func add(_ item: DriveItem, account: Account) {
        guard !isAdded(item, account: account) else { return }
        config.mounts.append(item.asMount(account: account.id))
        saveAndRestart()
    }

    func remove(_ m: MountItem) {
        config.mounts.removeAll { $0.id == m.id }
        saveAndRestart()
    }

    func addLink(_ link: String, account: Account) async {
        guard let api = api(account) else { return }
        do { add(try await api.resolve(link: link), account: account) } catch { errorMessage = error.localizedDescription }
    }

    func setCache(_ gb: Int) {
        guard gb != config.cache_max_gb else { return }
        config.cache_max_gb = gb
        saveAndRestart()
    }

    /// The speed limit works at once, without restarting the drive.
    func setLimit(_ mb: Int) {
        config.limit_mb = mb == 0 ? nil : mb
        do { try Store.save(config) } catch { errorMessage = "Couldn't save your settings: \(error.localizedDescription)" }
        SpeedLimit.set(mb: mb)
        Task {
            try? await Engine.ask("limit", ["mb": String(mb)])
            Uploads.shared.limitChanged()
        }
    }

    // MARK: - The engine

    /// Writes config.json (with the active OAuth client) and has the drive pick it
    /// up. Several changes in a row, like adding three folders, make one restart.
    private func saveAndRestart() {
        if config.custom_client != true {
            config.client_id = Secrets.clientID
            config.client_secret = Secrets.clientSecret
        }
        do { try Store.save(config) } catch {
            errorMessage = "Couldn't save your settings: \(error.localizedDescription)"
            return
        }
        restartTask?.cancel()
        restartTask = Task {
            try? await Task.sleep(nanoseconds: 1_200_000_000)
            if !Task.isCancelled { applyConfig() }
        }
    }

    /// Restarts the engine unless that would interrupt someone; then as soon as it no longer does.
    private func applyConfig() {
        guard fuseInstalled else { return }
        guard !restarting else { changedAgain = true; return }
        Task {
            // With nothing left to show there is nothing to wait for: it goes at once.
            let interrupted = signedIn && !config.mounts.isEmpty ? await interrupts() : nil
            if waitingFor != interrupted { waitingFor = interrupted }
            if interrupted == nil { runEngine() }
        }
    }

    /// What a restart would break off: a file that is open in a player, one being
    /// copied in, or an unzip. Uploads carry on afterwards.
    private func interrupts() async -> String? {
        let st = await Engine.status()
        if let f = st?.playing.first { return "“\(f)” is open" }
        if let f = st?.uploads?.writing?.first { return "“\(f)” is being copied" }
        if let j = await Engine.jobs()?.first(where: \.running) { return "\(j.title) isn't finished" }
        return nil
    }

    private func runEngine() {
        guard !restarting else { return }
        restarting = true
        waitingFor = nil
        busy = "Restarting…"
        let wanted = signedIn && !config.mounts.isEmpty
        Task.detached {
            var failure: String?
            if wanted {
                do { try Engine.start() } catch { failure = error.localizedDescription }
                // Up means mounted, or waiting for something the app shows (network, sign-in).
                for _ in 0..<40 where failure == nil {
                    if Engine.isMounted() { break }
                    if let s = await Engine.status()?.state, s == "waiting" || s == "sign_in" { break }
                    try? await Task.sleep(nanoseconds: 500_000_000)
                }
            } else {
                Engine.remove()
            }
            await MainActor.run { [failure] in
                self.restarting = false
                self.busy = nil
                if let failure { self.errorMessage = failure }
                self.refresh()
                if self.changedAgain { self.changedAgain = false; self.applyConfig() }
            }
        }
    }

    /// Restart from the menu: asks first when that breaks something off.
    func restart() {
        Task {
            if await interrupts() != nil, !confirmed("Restart the drive?", "Restart") { return }
            runEngine()
        }
    }

    func restartNow() { runEngine() }

    func unmountAll() {
        Task {
            if await interrupts() != nil, !confirmed("Unmount the drive?", "Unmount") { return }
            waitingFor = nil // it's saved; the next Mount uses it
            busy = "Unmounting…"
            await Task.detached { Engine.stop() }.value
            busy = nil
            refresh()
        }
    }

    private func confirmed(_ question: String, _ action: String) -> Bool {
        let a = NSAlert()
        a.messageText = question
        a.informativeText = "A file on it is open or being copied, or a zip is being unpacked. That will stop."
        a.addButton(withTitle: action)
        a.addButton(withTitle: "Cancel")
        NSApp.activate(ignoringOtherApps: true)
        return a.runModal() == .alertFirstButtonReturn
    }

    /// Refresh: the drive re-reads Google Drive, and Finder is told its folders changed.
    func refreshDrive() {
        Task {
            await Engine.refresh()
            NSWorkspace.shared.noteFileSystemChanged(Paths.mount.path)
        }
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
        guard let m, let acct = m.account ?? accounts.first?.id else {
            NSWorkspace.shared.open(Paths.mount)
            return
        }
        Task {
            guard let url = await Engine.locate(account: acct, ids: [m.driveID]) else {
                errorMessage = "Couldn't find “\(m.name)” in the drive. " + (problem(m).map { "Drive says: \($0)" } ?? "Try Restart in the menu bar.")
                return
            }
            if m.kind == "file" { NSWorkspace.shared.activateFileViewerSelecting([url]) } else { NSWorkspace.shared.open(url) }
        }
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
