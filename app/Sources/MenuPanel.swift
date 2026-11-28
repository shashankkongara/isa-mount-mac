import SwiftUI

struct MenuPanel: View {
    @EnvironmentObject var state: AppState
    @Environment(\.openWindow) private var openWindow

    private var dot: Color {
        if state.authProblem || state.needsSetup { return .orange }
        return state.mounted ? .green : .secondary
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Image(systemName: "play.rectangle.on.rectangle.fill").font(.title2).foregroundStyle(.tint)
                VStack(alignment: .leading, spacing: 1) {
                    Text("StreamMount").font(.headline)
                    Text(state.config.account_email ?? "~/StreamMount").font(.caption).foregroundStyle(.secondary)
                }
                Spacer()
                HStack(spacing: 5) {
                    Circle().fill(dot).frame(width: 8, height: 8)
                    Text(state.stateText).font(.callout)
                }
            }

            if state.authProblem || state.needsSetup {
                VStack(alignment: .leading, spacing: 6) {
                    Text(state.authProblem ? "Google sign-in expired." : "Finish setting up StreamMount.")
                        .font(.callout)
                    Button(state.authProblem ? "Sign in again…" : "Open setup…") {
                        showWindow()
                        if state.authProblem { state.signIn() }
                    }
                    .controlSize(.small)
                }
                .padding(8)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(.orange.opacity(0.12), in: RoundedRectangle(cornerRadius: 6))
            }

            if !state.config.mounts.isEmpty {
                VStack(alignment: .leading, spacing: 2) {
                    ForEach(state.config.mounts) { m in
                        Button { state.openInFinder(m) } label: {
                            Label(m.name, systemImage: m.symbol)
                                .frame(maxWidth: .infinity, alignment: .leading).lineLimit(1)
                        }
                        .buttonStyle(.plain).padding(.vertical, 2).disabled(!state.mounted)
                    }
                }
            }

            if let st = state.status {
                Divider()
                Stat(label: "Download speed", value: String(format: "%.1f MB/s", state.speedMBs))
                Stat(label: "Cache", value: String(format: "%.1f GB", Double(st.cache_mb) / 1024))
                if let files = st.open_files, !files.isEmpty {
                    Text("Playing").font(.caption).foregroundStyle(.secondary).padding(.top, 2)
                    ForEach(files) { f in
                        Label(f.name, systemImage: "play.circle").lineLimit(1).truncationMode(.middle).font(.callout)
                    }
                }
            }

            Divider()
            VStack(alignment: .leading, spacing: 0) {
                Item(title: "Open StreamMount folder", symbol: "folder") { state.openInFinder() }
                    .disabled(!state.mounted)
                Item(title: "Drives & settings…", symbol: "gearshape") { showWindow() }
                Item(title: state.mounted ? "Unmount" : "Mount",
                     symbol: state.mounted ? "eject" : "externaldrive.badge.plus") {
                    state.mounted ? state.unmountAll() : state.restart()
                }
                .disabled(state.needsSetup)
                Item(title: "Restart (clears cache)", symbol: "arrow.clockwise") { state.restart() }
                    .disabled(state.needsSetup)
                Item(title: "Show log", symbol: "doc.text.magnifyingglass") { state.openLog() }
            }
            .disabled(state.busy != nil)
            Divider()
            HStack {
                Text("The drive stays mounted after you quit.").font(.caption).foregroundStyle(.secondary)
                Spacer()
                Button("Quit") { NSApp.terminate(nil) }.controlSize(.small)
            }
        }
        .padding(14)
        .frame(width: 320)
    }

    private func showWindow() {
        openWindow(id: "main")
        NSApp.activate(ignoringOtherApps: true)
    }
}

private struct Stat: View {
    let label: String
    let value: String
    var body: some View {
        HStack {
            Text(label).foregroundStyle(.secondary)
            Spacer()
            Text(value).monospacedDigit()
        }
        .font(.callout)
    }
}

private struct Item: View {
    let title: String
    let symbol: String
    let action: () -> Void
    var body: some View {
        Button(action: action) {
            Label(title, systemImage: symbol).frame(maxWidth: .infinity, alignment: .leading)
        }
        .buttonStyle(.plain).padding(.vertical, 3).contentShape(Rectangle())
    }
}
