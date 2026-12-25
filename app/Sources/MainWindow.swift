import SwiftUI

struct MainWindow: View {
    @EnvironmentObject var state: AppState

    var body: some View {
        VStack(spacing: 0) {
            if !state.inApplications {
                Banner(text: "Move ISA Mount to your Applications folder, then open it from there.",
                       color: .orange)
            }
            if let err = state.errorMessage {
                Banner(text: err, color: .red) { state.errorMessage = nil }
            }
            if let what = state.waitingFor {
                Banner(text: "Your changes are saved. The drive picks them up when it's free: \(what).",
                       color: .orange, action: "Restart now") { state.restartNow() }
            }
            if let p = state.lastProblem {
                Banner(text: p, color: .orange) { state.dismissProblem() }
            }
            Group {
                if !state.fuseInstalled {
                    FuseStep()
                } else if !state.signedIn {
                    SignInStep()
                } else {
                    Shell()
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .frame(minWidth: 900, minHeight: 560)
        .surface(.background)
        .themed()
        .onAppear { NSApp.activate(ignoringOtherApps: true) }
    }
}

struct Banner: View {
    let text: String
    let color: Color
    var action = "Dismiss"
    var dismiss: (() -> Void)?
    var body: some View {
        HStack(alignment: .top) {
            Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(color)
            Text(text).fixedSize(horizontal: false, vertical: true)
            Spacer()
            if let dismiss { Button(action, action: dismiss).controlSize(.small) }
        }
        .padding(10)
        .background(color.opacity(0.12), ignoresSafeAreaEdges: []) // not behind the title bar
    }
}

struct StepHeader: View {
    let step: String
    let title: String
    let text: String
    var body: some View {
        VStack(spacing: 10) {
            Image(nsImage: NSApp.applicationIconImage)
                .resizable().frame(width: 84, height: 84)
            Text(step).font(.caption).foregroundStyle(.secondary).textCase(.uppercase)
            Text(title).font(.largeTitle.weight(.semibold))
            Text(text).multilineTextAlignment(.center).foregroundStyle(.secondary)
                .frame(maxWidth: 420).fixedSize(horizontal: false, vertical: true)
        }
    }
}

struct FuseStep: View {
    @EnvironmentObject var state: AppState
    var body: some View {
        VStack(spacing: 24) {
            StepHeader(step: "Step 1 of 3", title: "Install the FUSE-T driver",
                       text: "ISA Mount shows Google Drive as a folder in Finder using FUSE-T, a free driver that needs no kernel extension. macOS will ask for your password once.")
            Button {
                state.installFuse()
            } label: {
                Label(state.busy ?? "Download and install FUSE-T", systemImage: "arrow.down.circle")
                    .frame(minWidth: 260)
            }
            .controlSize(.large).buttonStyle(.borderedProminent).mainButton().disabled(state.busy != nil)
            Text("Finish the installer that opens, then come back here. This page moves on by itself.")
                .font(.callout).foregroundStyle(.secondary)
        }
        .padding(40)
    }
}

struct SignInStep: View {
    @EnvironmentObject var state: AppState
    var body: some View {
        VStack(spacing: 24) {
            StepHeader(step: "Step 2 of 3", title: "Sign in with Google",
                       text: "ISA Mount streams your Drive files, and lets Finder rename, move and make folders on Drive. Anything you delete goes to Drive's trash, where you can restore it.")
            Button {
                state.signIn()
            } label: {
                Label(state.busy ?? "Sign in with Google", systemImage: "person.crop.circle.badge.checkmark")
                    .frame(minWidth: 260)
            }
            .controlSize(.large).buttonStyle(.borderedProminent).mainButton().disabled(state.busy != nil)
            if state.signingIn { Button("Cancel") { state.cancelSignIn() } }
            VStack(spacing: 4) {
                Text("Your browser opens Google's sign-in page. You can add more accounts later.")
                Text("If Google says the app isn't verified, click **Advanced → Go to GDriveMount**.")
            }
            .font(.callout).foregroundStyle(.secondary)
        }
        .padding(40)
    }
}

enum ClientChange { case own, builtIn }

final class ManageModel: ObservableObject {
    @Published var browsing: Account?
    @Published var removing: Account?
    @Published var changingClient: ClientChange?
    @Published var linkAccount = ""
    @Published var link = ""
    @Published var adding = false
    @Published var showAdvanced = false
    @Published var showTip = false
    @Published var customID = ""
    @Published var customSecret = ""
}

struct ManageView: View {
    @EnvironmentObject var state: AppState
    @EnvironmentObject var browser: BrowserStore
    @StateObject private var m: ManageModel

    init(model: @autoclosure @escaping () -> ManageModel = ManageModel()) {
        _m = StateObject(wrappedValue: model())
    }

    var body: some View {
        Form {
            Section {
                ForEach(state.accounts) { a in AccountRow(account: a, model: m) }
                HStack(spacing: 12) {
                    Button {
                        state.signIn()
                    } label: {
                        HStack(spacing: 10) {
                            Image(systemName: "plus.circle.fill").font(.title2).foregroundStyle(.tint)
                                .frame(width: 30)
                            Text(state.busy ?? "Add another Google account")
                            Spacer(minLength: 0)
                        }
                        .padding(.vertical, 6)
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain).disabled(state.busy != nil)
                    if state.signingIn { Button("Cancel") { state.cancelSignIn() } }
                }
            } header: {
                Text("Google accounts")
            } footer: {
                Text("“Can organise files” lets Finder rename, move and delete. Deleted items go to Drive's trash.")
                    .font(.caption).foregroundStyle(.secondary).multilineTextAlignment(.leading)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.top, 4)
            }

            Section {
                if state.config.mounts.isEmpty {
                    VStack(alignment: .leading, spacing: 6) {
                        Text("Step 3 of 3: choose what to show in Finder").font(.headline)
                        Text("Click Browse next to an account to pick shared drives, folders or files, or paste a Drive link below.")
                            .foregroundStyle(.secondary)
                    }
                    .padding(.vertical, 6)
                } else {
                    HStack {
                        Circle().fill(state.mounted ? .green : .secondary).frame(width: 8, height: 8).frame(width: 22)
                        Text(state.mounted ? "Mounted at ~/ISA Mount" : (state.busy ?? "Not mounted"))
                        Spacer()
                        Button("Open in Finder") { state.openInFinder() }.disabled(!state.mounted)
                    }
                }
                ForEach(state.config.mounts) { item in
                    HStack {
                        Image(systemName: item.symbol).foregroundStyle(.tint).frame(width: 22)
                        VStack(alignment: .leading) {
                            Text(item.name)
                            Text(caption(item)).font(.caption).foregroundStyle(.secondary)
                            if let p = state.problem(item) {
                                Text("Can't be opened: \(p)").font(.caption).foregroundStyle(.orange)
                            }
                        }
                        Spacer()
                        Button { state.openInFinder(item) } label: { Image(systemName: "folder") }
                            .buttonStyle(.borderless).help("Open in Finder").disabled(!state.mounted)
                        Button(role: .destructive) { state.remove(item) } label: { Image(systemName: "minus.circle") }
                            .buttonStyle(.borderless).help("Remove from Finder (nothing is deleted on Drive)")
                    }
                }
                HStack {
                    Image(systemName: "link").foregroundStyle(.secondary).frame(width: 22)
                    // The label is hidden because a form would put it in front of the box, on two lines.
                    TextField("Google Drive link", text: $m.link, prompt: Text("Paste a Google Drive folder or file link"))
                        .labelsHidden().textFieldStyle(.roundedBorder).multilineTextAlignment(.leading)
                        .frame(minWidth: 240, maxWidth: .infinity)
                        .onSubmit(addLink)
                    if state.accounts.count > 1 {
                        Picker("", selection: Binding(get: { linkAccount?.id ?? "" }, set: { m.linkAccount = $0 })) {
                            ForEach(state.accounts) { Text($0.email).tag($0.id) }
                        }
                        .labelsHidden().fixedSize()
                    }
                    Button(m.adding ? "Adding…" : "Add", action: addLink)
                        .disabled(m.link.trimmingCharacters(in: .whitespaces).isEmpty || m.adding)
                }
            } header: {
                Text("In Finder")
            } footer: {
                if state.mounted { sidebarTip }
            }

            AppearanceSection()

            Section("Settings") {
                Picker(selection: Binding(get: { state.config.cache_max_gb }, set: { state.setCache($0) })) {
                    Text("Automatic (25% of free space)").tag(0)
                    ForEach([20, 50, 100, 150], id: \.self) { Text("\($0) GB").tag($0) }
                } label: {
                    Text("Cache size")
                    Text("Only the parts you watch. Cleared when the drive restarts.")
                }
                Picker("Play videos with", selection: $browser.playerPath) {
                    Text("The Mac's default app").tag("")
                    ForEach(Players.videoApps, id: \.self) { url in
                        Text(url.deletingPathExtension().lastPathComponent).tag(url.path)
                    }
                }
                Toggle("Open ISA Mount at login", isOn: Binding(get: { state.launchAtLogin },
                                                                  set: { state.setLaunchAtLogin($0) }))
                if Players.iinaInstalled {
                    HStack {
                        VStack(alignment: .leading) {
                            Text("Optimize IINA for streaming")
                            Text("Turns off thumbnails and auto-playlists, which read many files at once.")
                                .font(.caption).foregroundStyle(.secondary)
                        }
                        Spacer()
                        if Players.iinaTuned {
                            Label("Done", systemImage: "checkmark").foregroundStyle(.green)
                        } else {
                            Button("Optimize") { Players.tuneIINA(); state.objectWillChange.send() }
                        }
                    }
                }
            }

            Section {
                Button {
                    withAnimation(.easeInOut(duration: 0.15)) { m.showAdvanced.toggle() }
                } label: {
                    HStack {
                        Text("Advanced")
                        Spacer()
                        Image(systemName: "chevron.right")
                            .rotationEffect(.degrees(m.showAdvanced ? 90 : 0))
                            .foregroundStyle(.secondary)
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                if m.showAdvanced {
                    Text("Use your own Google OAuth client (Desktop app). You'll need to sign in again.")
                        .font(.caption).foregroundStyle(.secondary)
                    TextField("Client ID", text: $m.customID)
                    SecureField("Client secret", text: $m.customSecret)
                    HStack {
                        Button("Use my client") { m.changingClient = .own }
                            .disabled(m.customID.isEmpty || m.customSecret.isEmpty)
                        if state.config.custom_client == true {
                            Button("Back to built-in client") { m.changingClient = .builtIn }
                        }
                        Spacer()
                        Button("Restart engine") { state.restart() }
                        Button("Show log") { state.openLog() }
                    }
                }
            }
        }
        .formStyle(.grouped)
        .surface(.background)
        .sheet(item: $m.browsing) { a in BrowserSheet(account: a).environmentObject(state) }
        .confirmationDialog("Remove \(m.removing?.email ?? "this account")?",
                            isPresented: Binding(get: { m.removing != nil }, set: { if !$0 { m.removing = nil } }),
                            presenting: m.removing) { a in
            Button("Remove Account", role: .destructive) { state.removeAccount(a) }
        } message: { a in
            Text("Its \(state.items(of: a).count) item(s) leave Finder. Nothing is deleted on Google Drive.")
        }
        .confirmationDialog("Change the Google client?",
                            isPresented: Binding(get: { m.changingClient != nil }, set: { if !$0 { m.changingClient = nil } }),
                            presenting: m.changingClient) { change in
            Button("Change and Sign Out", role: .destructive) {
                switch change {
                case .own: state.setCustomClient(id: m.customID, secret: m.customSecret)
                case .builtIn: state.setCustomClient(id: "", secret: "")
                }
            }
        } message: { _ in
            Text("Every account is signed out and everything leaves Finder, so you sign in and choose your drives again. Nothing is deleted on Google Drive.")
        }
    }

    private var sidebarTip: some View {
        VStack(alignment: .leading, spacing: 6) {
            Button {
                withAnimation(.easeInOut(duration: 0.2)) { m.showTip.toggle() }
            } label: {
                HStack(spacing: 5) {
                    Image(systemName: "lightbulb")
                    Text("Tip: keep it in Finder's sidebar")
                    Image(systemName: "chevron.right").imageScale(.small)
                        .rotationEffect(.degrees(m.showTip ? 90 : 0))
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            if m.showTip {
                Text("In Finder, press ⇧⌘H to open your home folder, then drag “\(sidebarName)” into the sidebar on the left. From then on it's one click away in every Finder window.")
                    .fixedSize(horizontal: false, vertical: true)
                    .transition(.opacity)
            }
        }
        .font(.callout).foregroundStyle(.secondary).multilineTextAlignment(.leading)
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.top, 4)
    }

    private var sidebarName: String {
        let ms = state.config.mounts
        return ms.count == 1 && ms[0].kind != "file" ? ms[0].name : "ISA Mount"
    }

    private func caption(_ item: MountItem) -> String {
        guard state.accounts.count > 1, let a = state.account(id: item.account) else { return item.kindLabel }
        return "\(item.kindLabel) · \(a.email)"
    }

    private var linkAccount: Account? { state.accounts.first { $0.id == m.linkAccount } ?? state.accounts.first }

    private func addLink() {
        let l = m.link
        guard let a = linkAccount else { return }
        m.adding = true
        Task {
            await state.addLink(l, account: a)
            m.adding = false
            if state.errorMessage == nil { m.link = "" }
        }
    }
}

/// One Google account: what it can do, Browse, and a menu to sign in again or remove it.
struct AccountRow: View {
    @EnvironmentObject var state: AppState
    let account: Account
    @ObservedObject var model: ManageModel

    var body: some View {
        HStack(spacing: 10) {
            ZStack {
                Circle().fill(.tint.opacity(0.18))
                Text(String(account.email.prefix(1)).uppercased()).font(.headline).foregroundStyle(.tint)
            }
            .frame(width: 30, height: 30)
            VStack(alignment: .leading, spacing: 2) {
                Text(account.email).font(.headline).lineLimit(1)
                HStack(spacing: 4) {
                    if let p = state.problem(account) {
                        Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                        Text(p).foregroundStyle(.orange)
                    } else {
                        Image(systemName: account.canWrite ? "pencil" : "lock")
                        Text(account.canWrite ? "Can organise files" : "Read-only")
                    }
                    Text("· \(state.items(of: account).count) in Finder")
                }
                .font(.caption).foregroundStyle(.secondary)
            }
            Spacer()
            if state.needsSignIn(account) {
                Button("Sign in again") { state.signIn(again: account) }
                    .disabled(state.busy != nil)
            }
            Button("Browse…") { model.browsing = account }
            Menu {
                if !account.canWrite {
                    Button("Allow organising files…") { state.signIn(again: account) }
                }
                Button("Sign in again…") { state.signIn(again: account) }
                Divider()
                Button("Remove account…", role: .destructive) { model.removing = account }
            } label: {
                Image(systemName: "ellipsis.circle")
            }
            .menuStyle(.borderlessButton).menuIndicator(.hidden).fixedSize()
            .disabled(state.busy != nil)
        }
        .padding(.vertical, 2)
    }
}
