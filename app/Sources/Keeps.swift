import AppKit
import SwiftUI

/// A file or folder kept on this Mac, as the engine's note next to it says.
struct Keep: Decodable, Identifiable, Equatable {
    struct File: Decodable, Identifiable, Equatable {
        let id: String
        let path: String
        let size: Int64
        let complete: Bool
        var name: String { (path as NSString).lastPathComponent }
    }

    let id: String
    let account: String
    let drive_id: String
    let name: String
    let folder: Bool
    let state: String // waiting, reading, loading, paused, done, failed
    let error: String?
    let total_bytes: Int64
    let done_bytes: Int64
    let count: Int
    let files: [File]? // only in the note, not in the engine's status

    var done: Bool { state == "done" }
    var home: URL { Paths.kept.appendingPathComponent(id) }
}

/// What is kept on this Mac. The engine downloads it; what is complete opens
/// without the engine and without a connection.
@MainActor
final class Keeps: ObservableObject {
    static let shared = Keeps()

    @Published private(set) var items: [Keep] = []
    @Published var problem: String?
    private var copies: [String: (url: URL, size: Int64)] = [:] // complete files, by Drive ID

    var bytes: Int64 { items.reduce(0) { $0 + $1.done_bytes } }

    /// Called every two seconds with the engine's word, or nil when it isn't running.
    func update(_ now: [Keep]?) {
        let list = now ?? Self.notes()
        guard list != items else { return }
        let changed = list.map { $0.id + $0.state } != items.map { $0.id + $0.state }
        items = list
        if changed { index() }
    }

    private static func notes() -> [Keep] {
        let all = (try? FileManager.default.contentsOfDirectory(at: Paths.kept, includingPropertiesForKeys: nil)) ?? []
        return all.filter { $0.pathExtension == "json" }.sorted { $0.path < $1.path }.compactMap(note)
    }

    private static func note(_ url: URL) -> Keep? {
        (try? Data(contentsOf: url)).flatMap { try? JSONDecoder().decode(Keep.self, from: $0) }
    }

    func files(of k: Keep) -> [Keep.File] {
        k.files ?? Self.note(Paths.kept.appendingPathComponent(k.id + ".json"))?.files ?? []
    }

    private func index() {
        copies = [:]
        for k in items {
            for f in files(of: k) where f.complete {
                copies[k.account + "/" + f.id] = (k.home.appendingPathComponent(f.path), f.size)
            }
        }
    }

    /// The copy of a file on this Mac, if it is still the same file.
    func copy(of f: DriveFile, account: String) -> URL? {
        guard let c = copies[account + "/" + f.folderID], f.isShortcut || c.size == f.size,
              FileManager.default.fileExists(atPath: c.url.path) else { return nil }
        return c.url
    }

    func keep(of f: DriveFile, account: String?) -> Keep? {
        items.first { $0.account == account && $0.drive_id == f.folderID }
    }

    func add(_ files: [DriveFile], account: String) async throws {
        for f in files { try await Engine.ask("keeps/add", ["account": account, "id": f.folderID], timeout: 60) }
    }

    func pause(_ id: String = "") { Task { try? await Engine.ask("keeps/pause", ["id": id]) } }
    func resume(_ id: String = "") { Task { try? await Engine.ask("keeps/resume", ["id": id]) } }

    func remove(_ k: Keep) {
        Task {
            do {
                try await Engine.ask("keeps/remove", ["id": k.id], timeout: 30)
            } catch is URLError where !Engine.isLoaded {
                // No engine that could be writing to it.
                let fm = FileManager.default
                try? fm.removeItem(at: Paths.kept.appendingPathComponent(k.id + ".json"))
                try? fm.removeItem(at: k.home)
            } catch {
                problem = "“\(k.name)” couldn't be removed: \(error.localizedDescription)"
                return
            }
            items.removeAll { $0.id == k.id }
            index()
        }
    }
}

/// The page “On This Mac”.
struct KeptView: View {
    @ObservedObject var keeps = Keeps.shared
    @ObservedObject var store: BrowserStore

    var body: some View {
        VStack(spacing: 0) {
            if let p = keeps.problem {
                Banner(text: p, color: .orange) { keeps.problem = nil }
            }
            if keeps.items.isEmpty {
                VStack(spacing: 8) {
                    Image(systemName: "arrow.down.to.line.circle").font(.system(size: 34)).foregroundStyle(.tertiary)
                    Text("Nothing is kept on this Mac.").foregroundStyle(.secondary)
                    Text("Right-click a film or a folder and choose “Keep on This Mac” to watch it without internet.")
                        .font(.callout).foregroundStyle(.secondary).multilineTextAlignment(.center)
                }
                .frame(maxWidth: 420, maxHeight: .infinity)
            } else {
                List {
                    ForEach(keeps.items) { k in
                        if k.folder && k.count > 0 {
                            DisclosureGroup {
                                ForEach(keeps.files(of: k)) { f in FileRow(store: store, keep: k, file: f) }
                            } label: { KeepRow(store: store, keep: k) }
                        } else {
                            KeepRow(store: store, keep: k)
                        }
                    }
                }
                .surface(.background)
                Divider()
                HStack {
                    Text("\(keeps.items.count) item\(keeps.items.count == 1 ? "" : "s") · \(Fmt.size(keeps.bytes)) on this Mac")
                        .foregroundStyle(.secondary)
                    Spacer()
                    Text("Removing one frees the space. The file stays on Google Drive.").foregroundStyle(.secondary).lineLimit(1)
                }
                .font(.callout).padding(.horizontal, 12).padding(.vertical, 5)
                .surface(.bars, plain: .bar)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .surface(.background)
        .navigationTitle("On This Mac")
    }

    private struct KeepRow: View {
        let store: BrowserStore
        let keep: Keep

        var body: some View {
            HStack(spacing: 10) {
                Image(systemName: keep.folder ? "folder.fill" : "film").foregroundStyle(.tint).frame(width: 22)
                VStack(alignment: .leading, spacing: 2) {
                    Text(keep.name).lineLimit(1).truncationMode(.middle)
                    Text(detail).font(.caption).foregroundStyle(keep.state == "failed" ? .orange : .secondary)
                        .lineLimit(1).truncationMode(.tail).help(detail)
                }
                Spacer(minLength: 12)
                if keep.done, !keep.folder {
                    Button("Open") { store.openKept(keep.home.appendingPathComponent(keep.name)) }
                }
                if keep.state == "failed" { Button("Try Again") { Keeps.shared.resume(keep.id) } }
                if keep.done {
                    Button { NSWorkspace.shared.activateFileViewerSelecting([keep.home.appendingPathComponent(keep.name)]) } label: {
                        Image(systemName: "folder")
                    }
                    .help("Show in Finder")
                }
                Button { Keeps.shared.remove(keep) } label: { Image(systemName: "trash") }
                    .help("Remove from this Mac. It stays on Google Drive.")
            }
            .controlSize(.small).buttonStyle(.bordered)
            .padding(.vertical, 4)
        }

        private var detail: String {
            let size = Fmt.size(keep.total_bytes)
            switch keep.state {
            case "done": return keep.folder ? "\(keep.count) files · \(size)" : size
            case "failed": return keep.error ?? "It couldn't be downloaded."
            case "waiting": return "Waiting to download"
            case "reading": return "Looking what's in it…"
            default:
                return (keep.state == "paused" ? "Paused · " : "Downloading · ") + "\(Fmt.size(keep.done_bytes)) of \(size)"
            }
        }
    }

    private struct FileRow: View {
        let store: BrowserStore
        let keep: Keep
        let file: Keep.File

        var body: some View {
            HStack {
                Text(file.path.dropFirst(keep.name.count + 1)).lineLimit(1).truncationMode(.middle)
                    .foregroundStyle(file.complete ? .primary : .secondary)
                Spacer()
                Text(Fmt.size(file.size)).foregroundStyle(.secondary).monospacedDigit()
                Button("Open") { store.openKept(keep.home.appendingPathComponent(file.path)) }
                    .controlSize(.small).disabled(!file.complete)
            }
        }
    }
}
