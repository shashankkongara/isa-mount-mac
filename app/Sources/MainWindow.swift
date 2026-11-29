import SwiftUI

struct MainWindow: View {
    @EnvironmentObject var state: AppState

    var body: some View {
        VStack(spacing: 0) {
            if !state.inApplications {
                Banner(text: "Move StreamMount to your Applications folder, then open it from there.",
                       color: .orange)
            }
            if let err = state.errorMessage {
                Banner(text: err, color: .red) { state.errorMessage = nil }
            }
            Group {
                if !state.fuseInstalled {
                    FuseStep()
                } else if !state.signedIn {
                    SignInStep()
                } else {
                    ManageView()
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .frame(minWidth: 560, minHeight: 600)
        .onAppear { NSApp.activate(ignoringOtherApps: true) }
    }
}

struct Banner: View {
    let text: String
    let color: Color
    var dismiss: (() -> Void)?
    var body: some View {
        HStack(alignment: .top) {
            Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(color)
            Text(text).fixedSize(horizontal: false, vertical: true)
            Spacer()
            if let dismiss { Button("Dismiss", action: dismiss).controlSize(.small) }
        }
        .padding(10)
        .background(color.opacity(0.12))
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
                       text: "StreamMount shows Google Drive as a folder in Finder using FUSE-T, a free driver that needs no kernel extension. macOS will ask for your password once.")
            Button {
                state.installFuse()
            } label: {
                Label(state.busy ?? "Download and install FUSE-T", systemImage: "arrow.down.circle")
                    .frame(minWidth: 260)
            }
            .controlSize(.large).buttonStyle(.borderedProminent).disabled(state.busy != nil)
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
                       text: "StreamMount only asks for read-only access. Nothing on your Drive can be changed or deleted.")
            Button {
                state.signIn()
            } label: {
                Label(state.busy ?? "Sign in with Google", systemImage: "person.crop.circle.badge.checkmark")
                    .frame(minWidth: 260)
            }
            .controlSize(.large).buttonStyle(.borderedProminent).disabled(state.busy != nil)
            VStack(spacing: 4) {
                Text("Your browser opens Google's sign-in page.")
                Text("If Google says the app isn't verified, click **Advanced → Go to GDriveMount**.")
            }
            .font(.callout).foregroundStyle(.secondary)
        }
        .padding(40)
    }
}

final class ManageModel: ObservableObject {
    @Published var showBrowser = false
    @Published var link = ""
    @Published var adding = false
    @Published var showAdvanced = false
    @Published var customID = ""
    @Published var customSecret = ""
}

struct ManageView: View {
    @EnvironmentObject var state: AppState
    @StateObject private var m = ManageModel()

    var body: some View {
        Form {
            Section {
                HStack {
                    Image(systemName: "person.crop.circle.fill").font(.title).foregroundStyle(.secondary)
                    VStack(alignment: .leading) {
                        Text(state.config.account_email ?? "Signed in").font(.headline)
                        Text(state.config.custom_client == true ? "Using your own Google client" : "Read-only access")
                            .font(.caption).foregroundStyle(.secondary)
                    }
                    Spacer()
                    Button("Sign out") { state.signOut() }
                }
            }

            Section {
                if state.config.mounts.isEmpty {
                    VStack(alignment: .leading, spacing: 6) {
                        Text("Step 3 of 3: choose what to show in Finder").font(.headline)
                        Text("Pick shared drives or folders from your Google account, or paste a folder link.")
                            .foregroundStyle(.secondary)
                    }
                    .padding(.vertical, 6)
                }
                ForEach(state.config.mounts) { m in
                    HStack {
                        Image(systemName: m.symbol).foregroundStyle(.tint).frame(width: 22)
                        VStack(alignment: .leading) {
                            Text(m.name)
                            Text(m.kindLabel).font(.caption).foregroundStyle(.secondary)
                        }
                        Spacer()
                        Button { state.openInFinder(m) } label: { Image(systemName: "folder") }
                            .buttonStyle(.borderless).help("Open in Finder").disabled(!state.mounted)
                        Button(role: .destructive) { state.remove(m) } label: { Image(systemName: "minus.circle") }
                            .buttonStyle(.borderless).help("Remove from Finder")
                    }
                }
                HStack {
                    Button {
                        m.showBrowser = true
                    } label: { Label("Choose from Google Drive…", systemImage: "plus") }
                    Spacer()
                }
                HStack {
                    TextField("…or paste a Google Drive folder link", text: $m.link)
                        .textFieldStyle(.roundedBorder)
                        .onSubmit(addLink)
                    Button(m.adding ? "Adding…" : "Add", action: addLink)
                        .disabled(m.link.trimmingCharacters(in: .whitespaces).isEmpty || m.adding)
                }
            } header: {
                Text("In Finder")
            } footer: {
                HStack {
                    Circle().fill(state.mounted ? .green : .secondary).frame(width: 8, height: 8)
                    Text(state.mounted ? "Mounted at ~/StreamMount" : (state.busy ?? "Not mounted"))
                    Spacer()
                    if state.mounted { Button("Open in Finder") { state.openInFinder() }.controlSize(.small) }
                }
                .font(.callout)
                if state.mounted {
                    Text("Tip: click Open in Finder, then drag the \(state.config.mounts.count == 1 ? state.config.mounts[0].name : "StreamMount") folder from your home folder into Finder's sidebar to keep it one click away.")
                        .font(.caption).foregroundStyle(.secondary)
                }
            }

            Section("Settings") {
                Picker("Cache size", selection: Binding(get: { state.config.cache_max_gb },
                                                        set: { state.setCache($0) })) {
                    Text("Automatic (25% of free space)").tag(0)
                    ForEach([20, 50, 100, 150], id: \.self) { Text("\($0) GB").tag($0) }
                }
                Text("Only the parts you watch are stored. The cache is cleared every time the Mac restarts.")
                    .font(.caption).foregroundStyle(.secondary)
                Toggle("Open StreamMount at login", isOn: Binding(get: { state.launchAtLogin },
                                                                  set: { state.setLaunchAtLogin($0) }))
                if Players.iinaInstalled {
                    HStack {
                        VStack(alignment: .leading) {
                            Text("Optimize IINA for streaming")
                            Text("Turns off seek-bar thumbnails and folder auto-playlists, which read many files at once.")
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
                    Text("Use your own Google Cloud OAuth client (Desktop app) instead of the built-in one. You'll need to sign in again.")
                        .font(.caption).foregroundStyle(.secondary)
                    TextField("Client ID", text: $m.customID)
                    SecureField("Client secret", text: $m.customSecret)
                    HStack {
                        Button("Use my client") { state.setCustomClient(id: m.customID, secret: m.customSecret) }
                            .disabled(m.customID.isEmpty || m.customSecret.isEmpty)
                        if state.config.custom_client == true {
                            Button("Back to built-in client") { state.setCustomClient(id: "", secret: "") }
                        }
                        Spacer()
                        Button("Restart engine") { state.restart() }
                        Button("Show log") { state.openLog() }
                    }
                }
            }
        }
        .formStyle(.grouped)
        .sheet(isPresented: $m.showBrowser) { BrowserSheet().environmentObject(state) }
    }

    private func addLink() {
        let l = m.link
        m.adding = true
        Task {
            await state.addLink(l)
            m.adding = false
            if state.errorMessage == nil { m.link = "" }
        }
    }
}
