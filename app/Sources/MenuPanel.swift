import SwiftUI

struct MenuPanel: View {
    @EnvironmentObject var state: AppState
    @EnvironmentObject var browser: BrowserStore
    @ObservedObject private var transfers = Transfers.shared

    private var dot: Color {
        if state.authProblem || state.needsSetup { return .orange }
        return state.mounted ? .green : .secondary
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Image(nsImage: NSApp.applicationIconImage).resizable().frame(width: 30, height: 30)
                VStack(alignment: .leading, spacing: 1) {
                    Text("ISA Mount").font(.headline)
                    Text(accountsText).font(.caption).foregroundStyle(.secondary)
                }
                Spacer()
                HStack(spacing: 5) {
                    Circle().fill(dot).frame(width: 8, height: 8)
                    Text(state.stateText).font(.callout)
                }
            }

            if state.authProblem || state.needsSetup {
                VStack(alignment: .leading, spacing: 6) {
                    Text(state.authProblem ? "A Google account needs signing in again." : "Finish setting up ISA Mount.")
                        .font(.callout)
                    Button(state.authProblem ? "Sign in again…" : "Open setup…") {
                        showWindow()
                        // With one account it's clear which; with several the window shows which one.
                        if state.authProblem, state.accounts.count == 1, let a = state.accounts.first {
                            state.signIn(again: a)
                        }
                    }
                    .controlSize(.small)
                }
                .padding(8)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(.orange.opacity(0.12), in: RoundedRectangle(cornerRadius: 6))
            }

            if let what = state.waitingFor {
                Notice(text: "Your changes are saved. The drive picks them up when it's free: \(what).",
                       action: "Restart now") { state.restartNow() }
            }
            if let p = state.lastProblem {
                Notice(text: p, action: "Dismiss") { state.dismissProblem() }
            }

            if !state.config.mounts.isEmpty {
                VStack(alignment: .leading, spacing: 2) {
                    ForEach(state.config.mounts) { m in
                        Button { state.openInFinder(m) } label: {
                            MountLabel(mount: m, owner: state.owner(m))
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain).padding(.vertical, 2).disabled(!state.mounted)
                    }
                }
            }

            if let st = state.status {
                Divider()
                Stat(label: "Download speed", value: String(format: "%.1f MB/s", state.speedMBs))
                Stat(label: "Cache", value: String(format: "%.1f GB", Double(st.cache_mb) / 1024))
                if !st.playing.isEmpty {
                    Text("Playing").font(.caption).foregroundStyle(.secondary).padding(.top, 2)
                    ForEach(st.playing, id: \.self) { f in
                        Label(f, systemImage: "play.circle").lineLimit(1).truncationMode(.middle).font(.callout)
                    }
                }
            }

            if !transfers.active.isEmpty {
                VStack(alignment: .leading, spacing: 3) {
                    HStack {
                        Label(transfers.title, systemImage: "arrow.up.arrow.down.circle").lineLimit(1).truncationMode(.middle)
                        Spacer()
                        Text(String(format: "%.0f%%", transfers.progress * 100)).monospacedDigit()
                    }
                    .font(.callout)
                    ProgressView(value: transfers.progress)
                    HStack {
                        Text(transfers.brief).font(.caption).foregroundStyle(.secondary).monospacedDigit().lineLimit(1).help(transfers.detail)
                        Spacer()
                        if transfers.pausable {
                            Button("Pause") { transfers.pauseAll() }
                        } else if transfers.paused {
                            Button("Resume") { transfers.resumeAll() }
                        }
                    }
                    .controlSize(.small)
                }
            }
            if let f = transfers.failed.first {
                Notice(text: transfers.failed.count == 1 ? "“\(f.name)” didn't finish: \(f.failure ?? "")"
                       : "\(transfers.failed.count) transfers didn't finish.",
                       action: "Show") { browser.go(.transfers); showWindow() }
            }

            Divider()
            VStack(alignment: .leading, spacing: 0) {
                Item(title: "Open ISA Mount folder", symbol: "folder") { state.openInFinder() }
                    .disabled(!state.mounted)
                Item(title: "Browse files…", symbol: "rectangle.split.2x1") { showWindow() }
                Item(title: "Refresh (pick up new files)", symbol: "arrow.triangle.2.circlepath") { browser.refresh() }
                    .disabled(!state.mounted)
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
        .labelStyle(Aligned())
        .padding(14)
        .frame(width: 320)
        .surface(.background)
        .themed()
        .onAppear { browser.checkJobs() }
    }

    private func showWindow() { WindowOpener.show() }

    private var accountsText: String {
        switch state.accounts.count {
        case 0: return "~/ISA Mount"
        case 1: return state.accounts[0].email
        default: return "\(state.accounts.count) Google accounts"
        }
    }
}

/// The symbols differ in width; this keeps the text after them in one line.
private struct Aligned: LabelStyle {
    func makeBody(configuration: Configuration) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 7) {
            configuration.icon.frame(width: 20)
            configuration.title
        }
    }
}

private struct Notice: View {
    let text: String
    let action: String
    let run: () -> Void
    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(text).font(.callout).fixedSize(horizontal: false, vertical: true)
            Button(action, action: run).controlSize(.small)
        }
        .padding(8)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(.orange.opacity(0.12), in: RoundedRectangle(cornerRadius: 6))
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
