import SwiftUI

/// Everything on its way to or from Google Drive, in one list: files dropped into the
/// window, files copied in with Finder, what is being kept on this Mac, and unzips.
@MainActor
final class Transfers: ObservableObject {
    static let shared = Transfers()

    enum Source: Equatable { case window(UUID), finder(String), keep(String), job(String) }
    enum State: Equatable { case running, waiting, paused, failed(String) }

    struct Row: Identifiable, Equatable {
        let id: String
        let source: Source
        let name: String
        let symbol: String
        let down: Bool
        let total: Int64
        let done: Int64
        let state: State
        var note: String? // instead of the sizes
        var speed = 0.0

        var failure: String? { if case .failed(let why) = state { return why } else { return nil } }
        var progress: Double { total > 0 ? min(1, Double(done) / Double(total)) : 0 }
        var canPause: Bool { if case .job = source { return false } else { return state == .running || state == .waiting } }
    }

    @Published private(set) var rows: [Row] = []
    var jobs: [UnzipJob] = [] { didSet { if jobs != oldValue { update(last) } } }

    private var last: EngineStatus?
    private var samples: [String: [(at: Date, done: Int64)]] = [:]
    private static let shown = 200 // of each kind

    /// Every two seconds, and after a click.
    func update(_ status: EngineStatus?) {
        last = status
        var all: [Row] = []
        // Those that move come first: a folder with thousands of files is cut off.
        let mine = Uploads.shared.items
        for i in (mine.filter { $0.state != .waiting } + mine.filter { $0.state == .waiting }).prefix(Self.shown) {
            let state: State = switch i.state {
            case .waiting: .waiting
            case .running: .running
            case .paused: .paused
            case .failed(let why): .failed(why)
            }
            all.append(Row(id: "w" + i.id.uuidString, source: .window(i.id), name: i.name, symbol: "arrow.up.circle",
                           down: false, total: i.size, done: i.sent, state: state))
        }
        for u in status?.uploads?.items ?? [] {
            let state: State = switch u.state {
            case "sending": .running
            case "paused": .paused
            case "failed": .failed(u.error ?? "It couldn't be uploaded.")
            default: .waiting
            }
            all.append(Row(id: "f" + u.id, source: .finder(u.id), name: u.name, symbol: "arrow.up.circle", down: false,
                           total: u.size, done: u.sent, state: state, note: u.state == "writing" ? "Being copied in" : nil))
        }
        for k in Keeps.shared.items where !k.done {
            let state: State = switch k.state {
            case "loading", "reading": .running
            case "paused": .paused
            case "failed": .failed(k.error ?? "It couldn't be downloaded.")
            default: .waiting
            }
            all.append(Row(id: "k" + k.id, source: .keep(k.id), name: k.name, symbol: "arrow.down.circle", down: true,
                           total: k.total_bytes, done: k.done_bytes, state: state,
                           note: k.state == "reading" ? "Looking what's in it…" : nil))
        }
        for j in jobs where j.running {
            all.append(Row(id: "j" + j.id, source: .job(j.id), name: j.title, symbol: j.symbol, down: false,
                           total: j.total, done: j.done, state: .running,
                           note: j.state == "reading" ? "Getting started…" : nil))
        }
        let now = Date()
        var kept: [String: [(at: Date, done: Int64)]] = [:]
        for i in all.indices where all[i].state == .running {
            var s = samples[all[i].id] ?? []
            if let l = s.last, l.done > all[i].done { s = [] }
            s.append((now, all[i].done))
            s.removeAll { now.timeIntervalSince($0.at) > 12 }
            kept[all[i].id] = s
            if let a = s.first, now.timeIntervalSince(a.at) >= 1 {
                all[i].speed = Double(all[i].done - a.done) / now.timeIntervalSince(a.at)
            }
        }
        samples = kept
        if rows != all { rows = all }
    }

    var active: [Row] { rows.filter { $0.failure == nil } }
    var failed: [Row] { rows.filter { $0.failure != nil } }
    var pausable: Bool { rows.contains(where: \.canPause) }
    var paused: Bool { rows.contains { $0.state == .paused } }
    func speed(down: Bool) -> Double { rows.filter { $0.down == down }.reduce(0) { $0 + $1.speed } }

    // Sums also count uploads that have arrived, so the bar never jumps back.
    private var sums: (done: Int64, total: Int64) {
        var done: Int64 = Uploads.shared.sentBytes, total: Int64 = Uploads.shared.totalBytes
        if let u = last?.uploads, u.to_go > 0 { done += u.sent_bytes; total += u.total_bytes }
        for r in active {
            switch r.source {
            case .keep, .job: done += r.done; total += r.total
            default: break
            }
        }
        return (done, total)
    }

    var progress: Double { sums.total > 0 ? min(1, Double(sums.done) / Double(sums.total)) : 0 }

    var title: String {
        let n = max(active.count, Uploads.shared.unfinished + active.filter { if case .window = $0.source { return false } else { return true } }.count)
        guard n == 1, let r = active.first else { return "\(n) transfers" }
        switch r.source {
        case .job: return r.name
        case .keep: return "Keeping “\(r.name)” on this Mac"
        default: return "Uploading “\(r.name)”"
        }
    }

    var detail: String {
        if !active.isEmpty, active.allSatisfy({ $0.state == .paused }) { return "Paused · \(Fmt.size(sums.done)) of \(Fmt.size(sums.total))" }
        var parts = ["\(Fmt.size(sums.done)) of \(Fmt.size(sums.total))"]
        let up = speed(down: false), down = speed(down: true)
        if up > 0 { parts.append("\(Fmt.size(Int64(up)))/s" + (down > 0 ? " up" : "")) }
        if down > 0 { parts.append("\(Fmt.size(Int64(down)))/s" + (up > 0 ? " down" : "")) }
        if let left = Self.timeLeft(sums.total - sums.done, at: up + down) { parts.append(left) }
        return parts.joined(separator: " · ")
    }

    /// For the menu bar panel, which has no room for more.
    var brief: String {
        if !active.isEmpty, active.allSatisfy({ $0.state == .paused }) { return "Paused" }
        return Self.timeLeft(sums.total - sums.done, at: speed(down: false) + speed(down: true))
            ?? "\(Fmt.size(sums.done)) of \(Fmt.size(sums.total))"
    }

    static func timeLeft(_ bytes: Int64, at speed: Double) -> String? {
        guard speed > 1000, bytes > 0 else { return nil }
        let secs = Double(bytes) / speed
        let f = DateComponentsFormatter()
        f.unitsStyle = .abbreviated
        f.allowedUnits = secs >= 86400 ? [.day, .hour] : secs >= 3600 ? [.hour, .minute] : [.minute, .second]
        f.maximumUnitCount = 2
        return f.string(from: secs).map { "about \($0) left" }
    }

    // MARK: - Clicks

    func pause(_ r: Row) {
        switch r.source {
        case .window(let id): Uploads.shared.pause(id)
        case .finder(let id): Task { try? await Engine.ask("uploads/pause", ["id": id]) }
        case .keep(let id): Keeps.shared.pause(id)
        case .job: break
        }
        soon()
    }

    /// Resumes one that is paused, or tries one again that failed.
    func resume(_ r: Row) {
        switch r.source {
        case .window(let id): r.failure == nil ? Uploads.shared.resume(id) : Uploads.shared.retry(id)
        case .finder(let id): Task { try? await Engine.ask(r.failure == nil ? "uploads/resume" : "uploads/retry", ["id": id]) }
        case .keep(let id): Keeps.shared.resume(id)
        case .job: break
        }
        soon()
    }

    func pauseAll() {
        Uploads.shared.pause()
        Task { try? await Engine.ask("uploads/pause") }
        Keeps.shared.pause()
        soon()
    }

    func resumeAll() {
        Uploads.shared.resume()
        Task { try? await Engine.ask("uploads/resume") }
        Keeps.shared.resume()
        soon()
    }

    func stop(_ r: Row, store: BrowserStore) {
        switch r.source {
        case .window(let id): Uploads.shared.cancel(id)
        case .finder(let id): store.stopFinderUploads(id)
        case .keep(let id): if let k = Keeps.shared.items.first(where: { $0.id == id }) { Keeps.shared.remove(k) }
        case .job(let id): Task { await Engine.cancelJob(id) }
        }
        soon()
    }

    /// Asks the engine again shortly, so a click shows at once.
    private func soon() {
        update(last)
        Task {
            try? await Task.sleep(nanoseconds: 300_000_000)
            if let s = await Engine.status() {
                Keeps.shared.update(s.keeps)
                update(s)
            }
        }
    }
}

/// One line across the top of the browser while something is on its way.
struct TransferBanner: View {
    @ObservedObject var transfers = Transfers.shared
    let show: () -> Void

    var body: some View {
        if !transfers.active.isEmpty {
            HStack(spacing: 12) {
                Image(systemName: transfers.active.count == 1 ? transfers.active[0].symbol : "arrow.up.arrow.down.circle")
                    .font(.title2).foregroundStyle(.tint)
                VStack(alignment: .leading, spacing: 5) {
                    HStack {
                        Text(transfers.title).font(.headline).lineLimit(1).truncationMode(.middle)
                        Spacer()
                        Text(String(format: "%.0f%%", transfers.progress * 100)).font(.headline).monospacedDigit()
                    }
                    ProgressView(value: transfers.progress)
                    Text(transfers.detail).font(.callout).foregroundStyle(.secondary).monospacedDigit().lineLimit(1)
                }
                if transfers.pausable {
                    Button("Pause") { transfers.pauseAll() }
                } else if transfers.paused {
                    Button("Resume") { transfers.resumeAll() }
                }
                Button("Show", action: show).help("Show every transfer")
            }
            .padding(.horizontal, 14).padding(.vertical, 10)
            .background(.tint.opacity(0.08))
            Divider()
        }
        if let f = transfers.failed.first {
            HStack {
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                Text((transfers.failed.count == 1 ? "“\(f.name)” didn't finish: "
                      : "\(transfers.failed.count) transfers didn't finish. “\(f.name)”: ") + (f.failure ?? ""))
                    .fixedSize(horizontal: false, vertical: true)
                Spacer()
                Button("Show", action: show)
            }
            .controlSize(.small)
            .padding(.horizontal, 14).padding(.vertical, 8)
            .background(.orange.opacity(0.12))
            Divider()
        }
    }
}

/// The page “Transfers”.
struct TransfersView: View {
    @EnvironmentObject var state: AppState
    @EnvironmentObject var store: BrowserStore
    @ObservedObject private var transfers = Transfers.shared

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 14) {
                speed("arrow.up", transfers.speed(down: false))
                speed("arrow.down", transfers.speed(down: true))
                Spacer()
                Picker("Speed limit", selection: Binding(get: { state.config.limit_mb ?? 0 }, set: { state.setLimit($0) })) {
                    Text("No limit").tag(0)
                    ForEach([2, 5, 10, 20, 40], id: \.self) { Text("\($0) MB/s").tag($0) }
                }
                .fixedSize()
                .help("For uploads and downloads each. What you watch, and copies out of the drive in Finder, are never slowed down.")
                Button("Pause All") { transfers.pauseAll() }.disabled(!transfers.pausable)
                Button("Resume All") { transfers.resumeAll() }.disabled(!transfers.paused)
            }
            .padding(.horizontal, 14).padding(.vertical, 9)
            .surface(.bars, plain: .bar)
            Divider()
            if transfers.rows.isEmpty {
                VStack(spacing: 8) {
                    Image(systemName: "arrow.up.arrow.down.circle").font(.system(size: 34)).foregroundStyle(.tertiary)
                    Text("Nothing is on its way.").foregroundStyle(.secondary)
                }
                .frame(maxHeight: .infinity)
            } else {
                List { ForEach(transfers.rows) { r in TransferRow(store: store, row: r) } }
                    .surface(.background)
            }
            Divider()
            Text("Files you copy out of the drive with Finder show their progress in Finder.")
                .font(.callout).foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 14).padding(.vertical, 5)
                .surface(.bars, plain: .bar)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .surface(.background)
        .navigationTitle("Transfers")
    }

    private func speed(_ symbol: String, _ v: Double) -> some View {
        Label("\(Fmt.size(Int64(v)))/s", systemImage: symbol).monospacedDigit()
            .foregroundStyle(v > 0 ? .primary : .secondary).fixedSize()
    }
}

private struct TransferRow: View {
    let store: BrowserStore
    let row: Transfers.Row

    var body: some View {
        HStack(spacing: 12) {
            Image(systemName: row.failure == nil ? row.symbol : "exclamationmark.triangle.fill").font(.title2)
                .foregroundStyle(row.failure == nil ? AnyShapeStyle(.tint) : AnyShapeStyle(.orange)).frame(width: 24)
            VStack(alignment: .leading, spacing: 4) {
                Text(row.name).lineLimit(1).truncationMode(.middle)
                if row.failure == nil { ProgressView(value: row.progress) }
                Text(detail).font(.callout).foregroundStyle(.secondary).monospacedDigit().lineLimit(1).help(detail)
            }
            HStack(spacing: 6) {
                if row.canPause {
                    button("pause.fill", "Pause") { Transfers.shared.pause(row) }
                } else if row.state == .paused {
                    button("play.fill", "Resume") { Transfers.shared.resume(row) }
                } else if row.failure != nil {
                    button("arrow.clockwise", "Try again") { Transfers.shared.resume(row) }
                }
                button("xmark", stopHelp) { Transfers.shared.stop(row, store: store) }
            }
        }
        .padding(.vertical, 5)
    }

    private func button(_ symbol: String, _ help: String, _ action: @escaping () -> Void) -> some View {
        Button(action: action) { Image(systemName: symbol).frame(width: 16, height: 16) }
            .buttonStyle(.bordered).controlSize(.small).help(help).accessibilityLabel(help)
    }

    private var stopHelp: String {
        switch row.source {
        case .window: return "Stop. Nothing is left on Google Drive."
        case .finder: return "Stop. The file goes to the Mac's Trash."
        case .keep: return "Stop, and remove what was downloaded."
        case .job: return "Stop. What is finished stays on Google Drive."
        }
    }

    private var detail: String {
        if let why = row.failure { return why }
        if let n = row.note { return n }
        let sizes = "\(Fmt.size(row.done)) of \(Fmt.size(row.total))"
        switch row.state {
        case .paused: return "Paused · " + sizes
        case .waiting: return "Waiting · " + Fmt.size(row.total)
        default: break
        }
        var parts = [sizes]
        if row.speed > 0 { parts.append("\(Fmt.size(Int64(row.speed)))/s") }
        if let left = Transfers.timeLeft(row.total - row.done, at: row.speed) { parts.append(left) }
        return parts.joined(separator: " · ")
    }
}
