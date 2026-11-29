import AppKit
import Foundation
import ServiceManagement

@MainActor
final class AppState: ObservableObject {
    @Published var config = Store.load()
    @Published var signedIn = Store.loadRefreshToken() != nil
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
    private var tokens: TokenProvider?

    var needsSetup: Bool { !fuseInstalled || !signedIn || config.mounts.isEmpty }
    var clientID: String { config.custom_client == true ? config.client_id : Secrets.clientID }
    var clientSecret: String { config.custom_client == true ? config.client_secret : Secrets.clientSecret }
    var inApplications: Bool {
        let p = Bundle.main.bundlePath
        return (p.hasPrefix("/Applications/") || p.hasPrefix(Paths.home.path + "/Applications/"))
            && !p.contains("AppTranslocation")
    }

    init() {
        // Before the rename the drive mounted at ~/StreamMount; remove that folder if it's
        // empty and not mounted (rmdir never deletes a folder that has anything in it).
        if !Engine.isMounted(at: Paths.oldMount) { rmdir(Paths.oldMount.path) }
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
        let problem = signedIn && !config.mounts.isEmpty && auth && !m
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

    // MARK: - Google account

    func api() -> DriveAPI? {
        guard let rt = Store.loadRefreshToken() else { return nil }
        if tokens == nil { tokens = TokenProvider(clientID: clientID, clientSecret: clientSecret, refreshToken: rt) }
        return DriveAPI(tokens: tokens!)
    }

    func signIn() {
        busy = "Waiting for Google sign-in…"
        errorMessage = nil
        Task {
            defer { busy = nil }
            do {
                let t = try await GoogleAuth.signIn(clientID: clientID, clientSecret: clientSecret)
                guard let rt = t.refreshToken else {
                    throw GoogleAuth.AuthError.exchange("Google didn't return a refresh token. Try again.")
                }
                try Store.saveRefreshToken(rt)
                let tp = TokenProvider(clientID: clientID, clientSecret: clientSecret, refreshToken: rt)
                await tp.seed(t.accessToken, expiresIn: t.expiresIn)
                tokens = tp
                config.account_email = try? await DriveAPI(tokens: tp).userEmail()
                signedIn = true
                authProblem = false
                try saveAndRestart()
            } catch {
                errorMessage = error.localizedDescription
            }
        }
    }

    func signOut() {
        Engine.remove()
        Store.deleteToken()
        tokens = nil
        signedIn = false
        config.account_email = nil
        try? Store.save(config)
    }

    func setCustomClient(id: String, secret: String) {
        let useCustom = !id.isEmpty && !secret.isEmpty
        config.custom_client = useCustom ? true : nil
        config.client_id = useCustom ? id : ""
        config.client_secret = useCustom ? secret : ""
        try? Store.save(config)
        signOut() // a token belongs to the client that issued it
    }

    // MARK: - Mounts

    func isMounted(_ id: String) -> Bool { config.mounts.contains { $0.id == id } }

    func add(_ item: DriveItem) {
        guard !isMounted(item.id) else { return }
        config.mounts.append(item.asMount)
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

    func addLink(_ link: String) async {
        guard let api = api() else { return }
        do { add(try await api.resolve(link: link)) } catch { errorMessage = error.localizedDescription }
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
        let url = (m == nil || config.mounts.count == 1) ? Paths.mount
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
