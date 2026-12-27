import Foundation

/// Files and folders dropped into the window, on their way to Google Drive: five at
/// a time, the rest wait their turn. They run in the app; what is copied in with
/// Finder goes up from the engine.
@MainActor
final class Uploads: ObservableObject {
    static let shared = Uploads()

    enum State: Equatable { case waiting, running, paused, failed(String) }

    struct Item: Identifiable {
        let id = UUID()
        let url: URL
        let parent: String
        let api: DriveAPI
        let size: Int64
        var sent: Int64 = 0
        var state = State.waiting
        var isFolder = false
        let control = UploadControl()
        var ended: (() -> Void)? // it arrived, or was stopped by hand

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

    /// One file, with a word when it's done with.
    func add(file: URL, to parent: String, api: DriveAPI, ended: @escaping () -> Void) {
        enqueue(file, to: parent, api: api)
        items[items.count - 1].ended = ended
        pump()
    }

    func cancel(_ id: UUID) {
        if let t = tasks[id] { t.cancel() } else { drop { $0.id == id } }
    }

    private func drop(_ gone: (Item) -> Bool) {
        let them = items.filter(gone)
        items.removeAll(where: gone)
        them.forEach { $0.ended?() }
    }

    func cancelAll() {
        drop { ($0.state == .waiting || $0.state == .paused) && tasks[$0.id] == nil }
        for t in tasks.values { t.cancel() }
    }

    /// Pauses one upload, or all of them. Google keeps what it has.
    func pause(_ id: UUID? = nil) {
        for i in items.indices where (id == nil || items[i].id == id) && (items[i].state == .waiting || items[i].state == .running) {
            items[i].state = .paused
            items[i].control.pause()
        }
        pump()
    }

    func resume(_ id: UUID? = nil) {
        for i in items.indices where (id == nil || items[i].id == id) && items[i].state == .paused {
            items[i].state = tasks[items[i].id] == nil ? .waiting : .running
            items[i].control.resume()
        }
        pump()
    }

    /// Running uploads start their next piece at the new speed.
    func limitChanged() {
        for i in items where i.state == .running { i.control.interrupt() }
    }

    func retry(_ id: UUID? = nil) {
        for i in items.indices where (id == nil || items[i].id == id) && items[i].failure != nil && !items[i].isFolder {
            items[i].state = .waiting
            items[i].sent = 0
        }
        pump()
    }

    func clearFailed() { drop { $0.failure != nil } }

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
        var free = 5 - items.filter { $0.state == .running }.count
        for item in items where item.state == .waiting && free > 0 {
            start(item)
            free -= 1
        }
        if active.isEmpty && folders == 0 {
            doneFiles = 0
            doneBytes = 0
        }
        if folders == 0 && !items.contains(where: { $0.state == .waiting || $0.state == .running }) {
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
                let file = try await item.api.upload(item.url, to: item.parent, control: item.control) { sent in
                    Task { @MainActor in self.moved(id, to: sent) }
                }
                doneFiles += 1
                doneBytes += item.size
                drop { $0.id == id }
                arrived?(file, item.parent)
            } catch {
                if error is CancellationError || (error as? URLError)?.code == .cancelled {
                    drop { $0.id == id }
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

/// The speed limit for transfers. The engine counts, also for what the app sends.
enum SpeedLimit {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var rate: Int64 = 0

    static func set(mb: Int) {
        lock.lock()
        defer { lock.unlock() }
        rate = Int64(mb) << 20
    }

    /// Bytes per second, or 0.
    static var current: Int64 {
        lock.lock()
        defer { lock.unlock() }
        return rate
    }

    static func wait(for bytes: Int64) async {
        do { try await Engine.ask("limit/take", ["bytes": String(bytes)], timeout: 60) } catch {
            try? await Task.sleep(nanoseconds: 1_000_000_000) // no engine to ask: a piece is about a second's worth
        }
    }
}

/// Pauses an upload, or makes it start a new request, from outside its task.
final class UploadControl: @unchecked Sendable {
    private let lock = NSLock()
    private var isPaused = false
    private var broken = false
    private var line: URLSession?

    private func locked<T>(_ f: () -> T) -> T {
        lock.lock()
        defer { lock.unlock() }
        return f()
    }

    var paused: Bool { locked { isPaused } }
    func use(_ s: URLSession?) { locked { line = s } }
    func resume() { locked { isPaused = false } }

    func pause() {
        locked { isPaused = true }
        interrupt()
        // A request that was just about to start is caught the second time.
        DispatchQueue.global().asyncAfter(deadline: .now() + 1) { if self.paused { self.interrupt() } }
    }

    /// Ends the request under way; the upload carries on with a new one.
    func interrupt() {
        let s = locked { broken = true; return line }
        s?.getAllTasks { tasks in tasks.forEach { $0.cancel() } }
    }

    /// Whether the last request was ended from here.
    func wasInterrupted() -> Bool { locked { defer { broken = false }; return broken } }

    func waitWhilePaused() async {
        while paused && !Task.isCancelled { try? await Task.sleep(nanoseconds: 200_000_000) }
    }
}
