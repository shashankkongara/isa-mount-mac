import Foundation

/// Files and folders on their way from the Mac to Google Drive: three files at a
/// time, the rest wait their turn. They run in the app, not in the engine.
@MainActor
final class Uploads: ObservableObject {
    static let shared = Uploads()

    enum State: Equatable { case waiting, running, failed(String) }

    struct Item: Identifiable {
        let id = UUID()
        let url: URL
        let parent: String
        let api: DriveAPI
        let size: Int64
        var sent: Int64 = 0
        var state = State.waiting
        var isFolder = false

        var name: String { url.lastPathComponent }
        var failure: String? { if case .failed(let why) = state { return why } else { return nil } }
    }

    @Published private(set) var items: [Item] = []
    /// Called with everything that now is on Drive, and the ID of the folder it's in.
    var arrived: ((DriveFile, String) -> Void)?

    private var tasks: [UUID: Task<Void, Never>] = [:]
    private var folders = 0 // being walked through
    private var doneFiles = 0
    private var doneBytes: Int64 = 0
    private var awake: NSObjectProtocol?

    var active: [Item] { items.filter { $0.failure == nil } }
    var failed: [Item] { items.filter { $0.failure != nil } }
    var unfinished: Int { active.count }
    var totalFiles: Int { doneFiles + unfinished }
    var totalBytes: Int64 { doneBytes + active.reduce(0) { $0 + $1.size } }
    var sentBytes: Int64 { doneBytes + active.reduce(0) { $0 + $1.sent } }
    var progress: Double { totalBytes > 0 ? min(1, Double(sentBytes) / Double(totalBytes)) : 0 }

    func add(_ urls: [URL], to parent: String, api: DriveAPI) {
        for u in urls {
            guard Self.isFolder(u) else { enqueue(u, to: parent, api: api); continue }
            folders += 1
            Task {
                await addFolder(u, to: parent, api: api)
                folders -= 1
                pump()
            }
        }
        pump()
    }

    func cancel(_ id: UUID) {
        if let t = tasks[id] { t.cancel() } else { items.removeAll { $0.id == id } }
    }

    func cancelAll() {
        items.removeAll { $0.state == .waiting }
        for t in tasks.values { t.cancel() }
    }

    func retry() {
        for i in items.indices where items[i].failure != nil && !items[i].isFolder {
            items[i].state = .waiting
            items[i].sent = 0
        }
        pump()
    }

    func clearFailed() { items.removeAll { $0.failure != nil } }

    private static func isFolder(_ u: URL) -> Bool {
        (try? u.resourceValues(forKeys: [.isDirectoryKey]))?.isDirectory == true
    }

    private func enqueue(_ u: URL, to parent: String, api: DriveAPI) {
        let size = (try? u.resourceValues(forKeys: [.fileSizeKey]))?.fileSize ?? 0
        items.append(Item(url: u, parent: parent, api: api, size: Int64(size)))
    }

    /// Makes the folder on Drive, then everything in it.
    private func addFolder(_ dir: URL, to parent: String, api: DriveAPI) async {
        do {
            let made = try await api.makeFolder(dir.lastPathComponent, in: parent)
            arrived?(made, parent)
            let inside = try FileManager.default.contentsOfDirectory(
                at: dir, includingPropertiesForKeys: [.isDirectoryKey, .isSymbolicLinkKey, .fileSizeKey], options: .skipsHiddenFiles)
            for u in inside.sorted(by: { $0.lastPathComponent.localizedStandardCompare($1.lastPathComponent) == .orderedAscending }) {
                if (try? u.resourceValues(forKeys: [.isSymbolicLinkKey]))?.isSymbolicLink == true { continue }
                if Self.isFolder(u) {
                    await addFolder(u, to: made.id, api: api)
                } else {
                    enqueue(u, to: made.id, api: api)
                    pump()
                }
            }
        } catch {
            items.append(Item(url: dir, parent: parent, api: api, size: 0,
                              state: .failed(error.localizedDescription), isFolder: true))
        }
    }

    private func pump() {
        var free = 3 - tasks.count
        for item in items where item.state == .waiting && free > 0 {
            start(item)
            free -= 1
        }
        if active.isEmpty && folders == 0 {
            doneFiles = 0
            doneBytes = 0
            if let a = awake { ProcessInfo.processInfo.endActivity(a); awake = nil }
        } else if awake == nil {
            awake = ProcessInfo.processInfo.beginActivity(options: [.userInitiated, .idleSystemSleepDisabled],
                                                          reason: "Uploading to Google Drive")
        }
    }

    private func start(_ item: Item) {
        let id = item.id
        update(id) { $0.state = .running }
        tasks[id] = Task {
            do {
                let file = try await item.api.upload(item.url, to: item.parent) { sent in
                    Task { @MainActor in self.moved(id, to: sent) }
                }
                doneFiles += 1
                doneBytes += item.size
                items.removeAll { $0.id == id }
                arrived?(file, item.parent)
            } catch {
                if error is CancellationError || (error as? URLError)?.code == .cancelled {
                    items.removeAll { $0.id == id }
                } else {
                    update(id) { $0.state = .failed(error.localizedDescription) }
                }
            }
            tasks[id] = nil
            pump()
        }
    }

    private func update(_ id: UUID, _ change: (inout Item) -> Void) {
        if let i = items.firstIndex(where: { $0.id == id }) { change(&items[i]) }
    }

    private func moved(_ id: UUID, to sent: Int64) {
        guard let i = items.firstIndex(where: { $0.id == id }) else { return }
        // Every change redraws the banner: a step of 1% will do.
        guard abs(sent - items[i].sent) >= max(1, items[i].size / 100) || sent == items[i].size else { return }
        items[i].sent = sent
    }
}
