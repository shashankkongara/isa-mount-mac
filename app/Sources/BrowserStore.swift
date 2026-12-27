import AppKit
import Foundation
import SwiftUI
import UniformTypeIdentifiers

/// Where the file browser is looking.
enum Place: Hashable {
    case folder(String) // a picked item (MountItem.id)
    case recent(String) // account id
    case starred(String)
    case trash(String)
    case watching
    case kept // on this Mac
    case storage
    case transfers
    case settings

    var showsDrive: Bool {
        switch self {
        case .watching, .kept, .storage, .transfers, .settings: return false
        default: return true
        }
    }
}

struct Crumb: Hashable {
    let id: String
    let name: String
}

struct BrowserLocation: Hashable {
    var place: Place
    var crumbs: [Crumb] = [] // for .folder: crumbs[0] is the picked item itself
    var search: String? // a whole-drive search started from here
}

/// A small sheet that asks for text.
enum BrowserPrompt: Identifiable {
    case newFolder
    case rename(DriveFile)
    case batchRename([DriveFile])
    case moveTo([DriveFile])
    case share(DriveFile)

    var id: String {
        switch self {
        case .newFolder: return "new"
        case .rename(let f): return "rename-\(f.id)"
        case .batchRename(let fs): return "batch-\(fs.count)"
        case .moveTo(let fs): return "move-\(fs.count)"
        case .share(let f): return "share-\(f.id)"
        }
    }
}

/// Something that can be undone with ⌘Z, in the account it was done in.
private struct UndoOp {
    enum Step {
        case rename(id: String, to: String)
        case move(id: String, from: String, to: String)
        case trash(id: String)
        case restore(id: String)
    }

    let account: String
    let label: String
    var steps: [Step] // what undoes it

    static func count(_ n: Int, _ one: String, _ many: String) -> String { n == 1 ? one : many.replacingOccurrences(of: "#", with: "\(n)") }
}

@MainActor
final class BrowserStore: ObservableObject {
    @Published var location = BrowserLocation(place: .settings)
    @Published private(set) var rows: [DriveFile] = []
    @Published var selection = Set<String>()
    @Published var sortOrder: [KeyPathComparator<DriveFile>] = [KeyPathComparator(\DriveFile.modified, order: .reverse)] {
        didSet { saveSort(); rebuild() }
    }
    @Published var foldersFirst = UserDefaults.standard.bool(forKey: "browser.foldersFirst") {
        didSet { UserDefaults.standard.set(foldersFirst, forKey: "browser.foldersFirst"); rebuild() }
    }
    @Published var grid = UserDefaults.standard.bool(forKey: "browser.grid") {
        didSet { UserDefaults.standard.set(grid, forKey: "browser.grid") }
    }
    @Published var videosOnly = false { didSet { rebuild() } }
    @Published var query = "" { didSet { if query != oldValue { queryChanged() } } }
    @Published var loading = false
    @Published var message: String? // errors and short confirmations, shown in the status bar
    @Published var messageIsError = false
    @Published var showInfo = false
    @Published var prompt: BrowserPrompt?
    @Published var preview: URL? // what Quick Look shows
    @Published private(set) var previews: [URL] = []
    @Published private(set) var unzips: [UnzipJob] = [] { didSet { Transfers.shared.jobs = unzips } } // running, from the engine
    @Published private(set) var canGoBack = false
    @Published private(set) var canGoForward = false
    @Published private(set) var undoLabel: String?
    @Published private(set) var cut: [DriveFile] = []
    private var cutAccount: String?
    private var copied: (files: [DriveFile], account: String, change: Int)? // what Copy put on the clipboard
    @Published var playerPath = UserDefaults.standard.string(forKey: "browser.player") ?? "" {
        didSet { UserDefaults.standard.set(playerPath, forKey: "browser.player") }
    }

    private var paths: [String: URL] = [:] // where the files on screen are in Finder, to drag them there
    private weak var app: AppState?
    private var items: [DriveFile] = []
    private var back: [BrowserLocation] = []
    private var forward: [BrowserLocation] = []
    private var undoStack: [UndoOp] = []
    private var loadID = 0
    private var selectAfterLoad: String?
    private var loadProblem: String? // what the last load said, if it failed
    private var refreshTask: Task<Void, Never>?
    private var rootIDs: [String: String] = [:] // account id -> My Drive's real folder ID
    private var cache: [BrowserLocation: [DriveFile]] = [:]
    private var watchingJobs = false
    private var reportedJobs: Set<String> = []

    init() {
        let d = UserDefaults.standard
        if let key = d.string(forKey: "browser.sortKey") {
            let order: SortOrder = d.bool(forKey: "browser.sortAscending") ? .forward : .reverse
            switch key {
            case "name": sortOrder = [KeyPathComparator(\DriveFile.name, comparator: .localizedStandard, order: order)]
            case "size": sortOrder = [KeyPathComparator(\DriveFile.size, order: order)]
            case "kind": sortOrder = [KeyPathComparator(\DriveFile.kind, order: order)]
            default: sortOrder = [KeyPathComparator(\DriveFile.modified, order: order)]
            }
        }
    }

    func attach(_ app: AppState) {
        guard self.app == nil else { return }
        self.app = app
        if let first = app.config.mounts.first(where: { $0.kind != "file" }) {
            go(.folder(first.id), record: false)
        }
        Uploads.shared.arrived = { [weak self] file, folder in self?.uploaded(file, into: folder) }
        // Unzips keep running in the engine when this window or the app closes:
        // pick them up again, without announcing ones that ended earlier.
        Task {
            if let jobs = await Engine.jobs() {
                reportedJobs = Set(jobs.filter { !$0.running }.map(\.id))
                if jobs.contains(where: \.running) { watchJobs() }
            }
        }
    }

    // MARK: - Unzip

    func canUnzip(_ f: DriveFile) -> Bool { f.ext == "zip" && canWrite && !inTrash }

    /// Unpacks a zip on Drive into a folder next to it (named like the zip).
    func unzip(_ f: DriveFile) {
        guard let acct = account, let parent = f.parents.first ?? currentFolderID else { return }
        Task {
            do {
                try await Engine.unzip(account: acct.id, zip: f.id, parent: parent)
                say("Unzipping “\(f.name)”. It keeps going if you close this window.")
                watchJobs()
            } catch {
                say("Couldn't unzip “\(f.name)”: \(error.localizedDescription)", error: true)
            }
        }
    }

    /// Picks up unzips that are running (the menu bar calls this too).
    func checkJobs() {
        Task {
            if let jobs = await Engine.jobs(), jobs.contains(where: \.running) {
                if reportedJobs.isEmpty { reportedJobs = Set(jobs.filter { !$0.running }.map(\.id)) }
                watchJobs()
            }
        }
    }

    private func watchJobs() {
        guard !watchingJobs else { return }
        watchingJobs = true
        Task {
            defer { watchingJobs = false }
            while true {
                guard let jobs = await Engine.jobs() else { unzips = []; return }
                unzips = jobs.filter(\.running)
                for j in jobs where !j.running && !reportedJobs.contains(j.id) {
                    reportedJobs.insert(j.id)
                    finished(j)
                }
                if unzips.isEmpty { return }
                try? await Task.sleep(nanoseconds: 1_000_000_000)
            }
        }
    }

    /// Puts files and folders into a new zip next to them.
    func zip(_ files: [DriveFile]) {
        guard let acct = account, let parent = currentFolderID ?? files.first?.parents.first, writable() != nil else { return }
        let base = files.count == 1 ? (files[0].name as NSString).deletingPathExtension : "Archive"
        var name = (files.count == 1 && files[0].isFolder ? files[0].name : base) + ".zip"
        for n in 2..<1000 where items.contains(where: { $0.name == name }) { name = "\(base) \(n).zip" }
        job("zip", ["account": acct.id, "ids": files.map(\.folderID).joined(separator: ","), "parent": parent, "name": name],
            "Making “\(name)”. It keeps going if you close this window.")
    }

    /// Has the engine start something long, and follows it.
    private func job(_ path: String, _ query: [String: String], _ text: String) {
        Task {
            do {
                try await Engine.ask(path, query, timeout: 30)
                say(text)
                watchJobs()
            } catch { say(error.localizedDescription, error: true) }
        }
    }

    private func finished(_ j: UnzipJob) {
        let skipped = j.skipped?.count ?? 0
        let left = skipped > 0 ? ", \(skipped) left out (\(j.skipped![0]))" : ""
        let files = "\(j.filesDone) file\(j.filesDone == 1 ? "" : "s")"
        switch (j.kind, j.state) {
        case ("copy", "done"): say("Copied “\(j.zip)”: \(files)\(left).", error: skipped > 0)
        case ("copy", "cancelled"): say("Stopped copying “\(j.zip)”. The files copied so far stay on Drive.")
        case ("copy", _): say("Copying “\(j.zip)” failed: \(j.error ?? "unknown error")", error: true)
        case ("zip", "done"): say("Made “\(j.zip)” with \(files)\(left).", error: skipped > 0)
        case ("zip", "cancelled"): say("Stopped making “\(j.zip)”.")
        case ("zip", _): say("“\(j.zip)” couldn't be made: \(j.error ?? "unknown error")", error: true)
        default: unzipped(j)
        }
        cache = [:]
        if isFolderView { load(force: true) }
    }

    private func unzipped(_ j: UnzipJob) {
        switch j.state {
        case "done":
            let skipped = j.skipped?.count ?? 0
            say("Unzipped “\(j.zip)” into “\(j.folder)”: \(j.filesDone) file\(j.filesDone == 1 ? "" : "s")"
                + (skipped > 0 ? ", \(skipped) skipped (\(j.skipped![0]))" : "") + ".", error: skipped > 0)
        case "cancelled":
            say("Stopped unzipping “\(j.zip)”. The files unpacked so far are in “\(j.folder)”.")
        default:
            say("Unzipping “\(j.zip)” failed: \(j.error ?? "unknown error")", error: true)
        }
    }

    // MARK: - Where we are

    var mounts: [MountItem] { app?.config.mounts.filter { $0.kind != "file" } ?? [] }

    var mount: MountItem? {
        guard case .folder(let id) = location.place else { return nil }
        return app?.config.mounts.first { $0.id == id }
    }

    var account: Account? {
        switch location.place {
        case .folder: return mount.flatMap { app?.account(id: $0.account) }
        case .recent(let a), .starred(let a), .trash(let a): return app?.account(id: a)
        case .watching, .kept, .storage, .transfers, .settings: return nil
        }
    }

    /// After items or accounts were added or removed: leave places that are gone.
    func placesChanged() {
        func exists(_ l: BrowserLocation) -> Bool {
            switch l.place {
            case .folder(let id): return app?.config.mounts.contains { $0.id == id } ?? false
            case .recent(let a), .starred(let a), .trash(let a): return app?.accounts.contains { $0.id == a } ?? false
            case .watching, .kept, .storage, .transfers, .settings: return true
            }
        }
        back.removeAll { !exists($0) }
        forward.removeAll { !exists($0) }
        updateHistoryFlags()
        if !exists(location) { go(.settings, record: false) }
    }

    var api: DriveAPI? { account.flatMap { app?.api($0) } }
    var canWrite: Bool { account?.canWrite ?? false }
    var inTrash: Bool { if case .trash = location.place { return true } else { return false } }
    var isFolderView: Bool { if case .folder = location.place { return location.search == nil } else { return false } }
    /// The Drive folder being shown, when it is one (so things can be put in it).
    var currentFolderID: String? { isFolderView ? location.crumbs.last?.id : nil }

    var title: String {
        if let s = location.search { return "Search: \(s)" }
        switch location.place {
        case .folder: return location.crumbs.last?.name ?? "Files"
        case .recent: return "Recent"
        case .starred: return "Starred"
        case .trash: return "Trash"
        case .watching: return "Continue Watching"
        case .kept: return "On This Mac"
        case .storage: return "Storage"
        case .transfers: return "Transfers"
        case .settings: return "Accounts & Settings"
        }
    }

    var selected: [DriveFile] { rows.filter { selection.contains($0.id) } }
    func file(_ id: String) -> DriveFile? { items.first { $0.id == id } }

    var statusText: String {
        if location.place == .watching {
            let n = Watching.shared.items.count
            return "\(n) video\(n == 1 ? "" : "s")"
        }
        let sel = selected
        if !sel.isEmpty {
            let bytes = sel.reduce(Int64(0)) { $0 + $1.size }
            return "\(sel.count) of \(rows.count) selected" + (bytes > 0 ? " · \(Fmt.size(bytes))" : "")
        }
        let bytes = rows.reduce(Int64(0)) { $0 + $1.size }
        let hidden = items.count - rows.count
        return "\(rows.count) item\(rows.count == 1 ? "" : "s")" + (bytes > 0 ? " · \(Fmt.size(bytes))" : "")
            + (hidden > 0 ? " · \(hidden) hidden by the filter" : "")
    }

    // MARK: - Navigation

    func go(_ place: Place, record: Bool = true) {
        var loc = BrowserLocation(place: place)
        if case .folder(let id) = place, let m = app?.config.mounts.first(where: { $0.id == id }) {
            loc.crumbs = [Crumb(id: m.driveID, name: m.name)]
        }
        navigate(loc, record: record)
    }

    func navigate(_ loc: BrowserLocation, record: Bool = true) {
        guard loc != location else { return }
        if record, location.place != .settings || !back.isEmpty { back.append(location); forward = [] }
        location = loc
        selection = []
        if messageIsError { message = nil }
        if !query.isEmpty { query = "" }
        updateHistoryFlags()
        load()
    }

    func enter(_ f: DriveFile) {
        guard f.isFolder else { return }
        if isFolderView {
            var loc = location
            loc.crumbs.append(Crumb(id: f.folderID, name: f.name))
            navigate(loc)
        } else {
            // From search, recent, starred: find where the folder lives, then go there.
            Task {
                if let (m, chain) = await ancestry(of: f) {
                    let crumbs = [Crumb(id: m.driveID, name: m.name)] + chain + [Crumb(id: f.folderID, name: f.name)]
                    navigate(BrowserLocation(place: .folder(m.id), crumbs: crumbs))
                } else {
                    say("That folder isn't inside anything you've added to ISA Mount.", error: true)
                }
            }
        }
    }

    /// From search, Recent or Starred: open the folder a file lives in, with the file selected.
    func showEnclosing(_ f: DriveFile) {
        Task {
            guard let (m, chain) = await ancestry(of: f) else {
                say("“\(f.name)” isn't inside anything you've added to ISA Mount.", error: true)
                return
            }
            navigate(BrowserLocation(place: .folder(m.id), crumbs: [Crumb(id: m.driveID, name: m.name)] + chain))
            selectAfterLoad = f.id
        }
    }

    func goBack() {
        guard let p = back.popLast() else { return }
        forward.append(location)
        navigate(p, record: false)
    }

    func goForward() {
        guard let n = forward.popLast() else { return }
        back.append(location)
        navigate(n, record: false)
    }

    func goUp() {
        if location.search != nil {
            var loc = location
            loc.search = nil
            navigate(loc)
        } else if isFolderView, location.crumbs.count > 1 {
            jump(to: location.crumbs.count - 2)
        }
    }

    func jump(to crumbIndex: Int) {
        guard location.crumbs.indices.contains(crumbIndex) else { return }
        var loc = location
        loc.crumbs = Array(loc.crumbs.prefix(crumbIndex + 1))
        loc.search = nil
        navigate(loc)
    }

    private func updateHistoryFlags() {
        canGoBack = !back.isEmpty
        canGoForward = !forward.isEmpty
    }

    // MARK: - Loading

    func load(force: Bool = false) {
        paths = [:]
        guard location.place.showsDrive else { items = []; rows = []; return }
        guard let api else {
            items = []
            rows = []
            loadProblem = "Sign in to see this."
            say(loadProblem!, error: true)
            return
        }
        loadID += 1
        let mine = loadID
        let loc = location
        if !force, let hit = cache[loc] {
            items = hit
            rebuild()
        } else {
            items = []
            rows = []
        }
        loading = true
        let driveId = mount?.kind == "shared_drive" ? mount?.driveID : nil
        Task {
            do {
                let got: [DriveFile]
                if let s = loc.search {
                    got = try await api.find(s, driveId: driveId)
                } else {
                    switch loc.place {
                    case .folder: got = try await api.contents(of: loc.crumbs.last?.id ?? "root")
                    case .recent: got = try await api.recent(driveId: nil)
                    case .starred: got = try await api.starredFiles()
                    case .trash: got = try await api.trashedFiles(driveId: nil)
                    case .watching, .kept, .storage, .transfers, .settings: got = []
                    }
                }
                guard mine == loadID else { return }
                items = got
                cache[loc] = got
                rebuild()
                loading = false
                if let id = selectAfterLoad, got.contains(where: { $0.id == id }) { selection = [id] }
                selectAfterLoad = nil
                if message == loadProblem { message = nil } // other errors stay: a reload doesn't undo them
                loadProblem = nil
                if isFolderView, app?.mounted == true, let acct = account {
                    let found = await Engine.locate(in: loc.crumbs.map(\.id), account: acct.id)
                    if mine == loadID { paths = found }
                }
            } catch {
                guard mine == loadID else { return }
                loading = false
                loadProblem = error.localizedDescription
                say(error.localizedDescription, error: true)
            }
        }
    }

    /// The Refresh button: reload this folder from Drive and make Finder's copy fresh too.
    func refresh() {
        if messageIsError { message = nil }
        cache = [:]
        app?.refreshDrive()
        load(force: true)
    }

    private func rebuild() {
        var out = items
        let q = query.trimmingCharacters(in: .whitespaces)
        if !q.isEmpty, location.search == nil {
            out = out.filter { $0.name.localizedCaseInsensitiveContains(q) }
        }
        if videosOnly { out = out.filter { $0.isFolder || $0.isVideo } }
        out.sort(using: sortOrder)
        if foldersFirst {
            out = out.filter(\.isFolder) + out.filter { !$0.isFolder }
        }
        rows = out
        selection = selection.filter { id in out.contains { $0.id == id } }
    }

    private func queryChanged() {
        // Typing filters the folder on screen straight away; Return searches the whole drive.
        if location.search != nil, query.isEmpty {
            var loc = location
            loc.search = nil
            navigate(loc)
        } else {
            rebuild()
        }
    }

    func searchEverywhere() {
        let q = query.trimmingCharacters(in: .whitespaces)
        guard !q.isEmpty, location.place.showsDrive else { return }
        if messageIsError { message = nil }
        var loc = location
        loc.search = q
        if loc != location {
            back.append(location)
            forward = []
            location = loc
            selection = []
            updateHistoryFlags()
        }
        load(force: true)
    }

    private func saveSort() {
        guard let c = sortOrder.first else { return }
        let key: String
        switch c.keyPath {
        case \DriveFile.name: key = "name"
        case \DriveFile.size: key = "size"
        case \DriveFile.kind: key = "kind"
        default: key = "modified"
        }
        UserDefaults.standard.set(key, forKey: "browser.sortKey")
        UserDefaults.standard.set(c.order == .forward, forKey: "browser.sortAscending")
    }

    func say(_ text: String, error: Bool = false) {
        message = text
        messageIsError = error
        if !error {
            Task {
                try? await Task.sleep(nanoseconds: 4_000_000_000)
                if message == text { message = nil }
            }
        }
    }

    // MARK: - Opening and playing

    func open(_ ids: Set<String>) {
        let files = rows.filter { ids.contains($0.id) }
        guard let first = files.first else { return }
        if files.count == 1, first.isFolder { enter(first); return }
        for f in files where !f.isFolder { play(f) }
    }

    func openSelection() { open(selection) }

    /// Opens a file in the video player (or its default app) through the mounted drive.
    func play(_ f: DriveFile, with appURL: URL? = nil) {
        if f.isGoogleDoc { openInDrive(f); return }
        let kept = account.flatMap { Keeps.shared.copy(of: f, account: $0.id) }
        Task {
            var there = kept
            if there == nil { there = await localURL(for: f) }
            guard let url = there else { return }
            if f.isVideo, let w = await watched(f) { Watching.shared.note(w) }
            let player = appURL ?? (f.isVideo && !playerPath.isEmpty && FileManager.default.fileExists(atPath: playerPath)
                ? URL(fileURLWithPath: playerPath) : nil)
            if let player {
                _ = try? await NSWorkspace.shared.open([url], withApplicationAt: player,
                                                       configuration: NSWorkspace.OpenConfiguration())
            } else {
                NSWorkspace.shared.open(url)
            }
        }
    }

    /// Remembers where a video is, for Continue Watching.
    private func watched(_ f: DriveFile) async -> Watched? {
        guard let acct = account else { return nil }
        var place = isFolderView ? location.crumbs.map(\.id) : []
        if place.isEmpty {
            guard let (m, chain) = await ancestry(of: f) else { return nil }
            place = [m.driveID] + chain.map(\.id)
        }
        return Watched(account: acct.id, file: f.folderID, name: f.name, size: f.size, place: place, at: Date())
    }

    /// Plays a video from Continue Watching, wherever the browser is.
    func play(_ w: Watched) {
        Task {
            let f = DriveFile(id: w.file, name: w.name, mime: "", size: w.size)
            var there = Keeps.shared.copy(of: f, account: w.account)
            if there == nil { there = await Engine.locate(account: w.account, ids: w.place + [w.file]) }
            guard let url = there else {
                say(app?.mounted == true ? "“\(w.name)” was moved or deleted." : "The drive isn't mounted. Use Mount in the menu bar icon first.", error: true)
                return
            }
            var now = w
            now.at = Date()
            Watching.shared.note(now)
            openKept(url)
        }
    }

    func playNext(after w: Watched) {
        Task {
            guard let acct = app?.accounts.first(where: { $0.id == w.account }), let api = app?.api(acct), let folder = w.place.last else {
                say("Its Google account isn't signed in any more.", error: true)
                return
            }
            do {
                guard let n = Watching.next(after: w.name, in: try await api.contents(of: folder)) else {
                    say("“\(w.name)” is the last video in its folder.")
                    return
                }
                play(Watched(account: w.account, file: n.folderID, name: n.name, size: n.size, place: w.place, at: Date()))
            } catch { say(error.localizedDescription, error: true) }
        }
    }

    /// Opens a folder of a picked item, with something in it selected.
    func show(_ id: String, in m: MountItem, folders: [Crumb]) {
        navigate(BrowserLocation(place: .folder(m.id), crumbs: [Crumb(id: m.driveID, name: m.name)] + folders))
        selectAfterLoad = id
    }

    /// Quick Look for the selection, as the space bar does in Finder.
    func quickLook() {
        let files = selected.filter { !$0.isGoogleDoc }
        guard preview == nil, !files.isEmpty else { return }
        let acct = account?.id ?? ""
        Task {
            var urls: [URL] = []
            for f in files.prefix(20) {
                if let u = Keeps.shared.copy(of: f, account: acct) { urls.append(u) } else if let u = await localURL(for: f) { urls.append(u) }
            }
            previews = urls
            preview = urls.first
        }
    }

    /// Opens a file kept on this Mac, a video in the chosen player.
    func openKept(_ url: URL) {
        if DriveFile.videoExts.contains(url.pathExtension.lowercased()), !playerPath.isEmpty,
           FileManager.default.fileExists(atPath: playerPath) {
            NSWorkspace.shared.open([url], withApplicationAt: URL(fileURLWithPath: playerPath),
                                    configuration: NSWorkspace.OpenConfiguration())
        } else { NSWorkspace.shared.open(url) }
    }

    // MARK: - On this Mac

    func keep(_ files: [DriveFile]) {
        guard let acct = account else { return }
        let real = files.filter { !$0.isGoogleDoc }
        guard !real.isEmpty else {
            say("Google Docs, Sheets and Slides can't be kept on a Mac.", error: true)
            return
        }
        Task {
            do {
                try await Keeps.shared.add(real, account: acct.id)
                say("Downloading \(real.count == 1 ? "“\(real[0].name)”" : Self.countText(real.count)). You'll find it under On This Mac.")
            } catch {
                say("That can't be kept on this Mac: \(error.localizedDescription)", error: true)
            }
            app?.refresh()
        }
    }

    func unkeep(_ files: [DriveFile]) {
        for f in files { if let k = Keeps.shared.keep(of: f, account: account?.id) { Keeps.shared.remove(k) } }
        say("Removed from this Mac. It's still on Google Drive.")
    }

    // MARK: - Dragging

    /// What a drag carries: the file itself for Finder and other apps, and its ID for
    /// a move inside the window.
    func dragged(_ f: DriveFile) -> NSItemProvider {
        guard !f.isGoogleDoc, let url = paths[f.folderID] else { return NSItemProvider(object: f.id as NSString) }
        let p = NSItemProvider(object: url as NSURL)
        p.registerObject(f.id as NSString, visibility: .all)
        return p
    }

    func revealInFinder(_ f: DriveFile) {
        Task {
            guard let url = await localURL(for: f) else { return }
            NSWorkspace.shared.activateFileViewerSelecting([url])
        }
    }

    func openInDrive(_ f: DriveFile) {
        if let l = f.webLink, let u = URL(string: l) { NSWorkspace.shared.open(u) }
    }

    func copyLink(_ fs: [DriveFile]) {
        let links = fs.compactMap(\.webLink)
        guard !links.isEmpty else { return }
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(links.joined(separator: "\n"), forType: .string)
        say(links.count == 1 ? "Link copied" : "\(links.count) links copied")
    }

    /// Apps that can open this kind of file, for the Open With menu.
    func apps(for f: DriveFile) -> [URL] {
        guard !f.isFolder, let type = UTType(filenameExtension: f.ext) else { return [] }
        return Array(NSWorkspace.shared.urlsForApplications(toOpen: type).prefix(12))
    }

    /// Where a Drive file sits inside ~/ISA Mount.
    func localURL(for file: DriveFile) async -> URL? {
        guard app?.mounted == true, let acct = account else {
            say("The drive isn't mounted. Use Mount in the menu bar icon first.", error: true)
            return nil
        }
        var f = file
        var ids: [String]?
        if f.isShortcut, !f.isFolder, let target = f.targetID {
            // The drive has no shortcuts to files: use the file itself.
            guard let real = try? await app?.api(acct)?.file(target) else {
                say("The file “\(f.name)” points to is gone.", error: true)
                return nil
            }
            f = real
        } else if isFolderView, mount != nil {
            ids = location.crumbs.map(\.id)
        }
        if ids == nil {
            if app?.items(of: acct).contains(where: { $0.kind == "file" && $0.driveID == f.id }) == true {
                ids = []
            } else if let (m, chain) = await ancestry(of: f) {
                ids = [m.driveID] + chain.map(\.id)
            }
        }
        guard let folders = ids else {
            say("“\(f.name)” isn't inside anything you've added to ISA Mount, so it can't be opened. Add its folder under Accounts & Settings.", error: true)
            return nil
        }
        for attempt in 0..<4 {
            // The mounted drive may not have seen a recent change yet.
            if attempt == 1 { await Engine.refresh() }
            if attempt > 1 { try? await Task.sleep(nanoseconds: 700_000_000) }
            if let url = await Engine.locate(account: acct.id, ids: folders + [f.folderID]) { return url }
        }
        say("Couldn't find “\(f.name)” in the mounted drive. Try Refresh.", error: true)
        return nil
    }

    private func realRoot(_ acct: Account) async -> String? {
        if let r = rootIDs[acct.id] { return r }
        guard let api = app?.api(acct), let r = try? await api.rootID() else { return nil }
        rootIDs[acct.id] = r
        return r
    }

    /// Walks up from a file to a picked item: returns the item and the folders in between.
    func ancestry(of f: DriveFile) async -> (MountItem, [Crumb])? {
        guard let acct = account, let api = app?.api(acct) else { return nil }
        let mine = (app?.config.mounts ?? []).filter { $0.kind != "file" && app?.account(id: $0.account)?.id == acct.id }
        let root = mine.contains { $0.kind == "my_drive" } ? await realRoot(acct) : nil
        var chain: [Crumb] = []
        var cur = f.parents.first
        for _ in 0..<40 {
            guard let id = cur else { return nil }
            if let m = mine.first(where: { $0.driveID == id || ($0.kind == "my_drive" && id == root) }) {
                return (m, chain.reversed())
            }
            guard let p = try? await api.file(id) else { return nil }
            chain.append(Crumb(id: p.id, name: p.name))
            cur = p.parents.first
        }
        return nil
    }

    // MARK: - Changes

    private func writable() -> DriveAPI? {
        guard let api else { return nil }
        guard canWrite else {
            say("This account is read-only. Choose “Allow organising files…” under Accounts & Settings.", error: true)
            return nil
        }
        return api
    }

    /// After any change: Finder's copy of the drive must notice too. Many changes in a
    /// row, like uploads, are passed on together.
    private func changed() {
        cache = [:]
        cache[location] = items
        guard refreshTask == nil else { return }
        refreshTask = Task {
            try? await Task.sleep(nanoseconds: 500_000_000)
            refreshTask = nil
            app?.refreshDrive()
        }
    }

    private func push(_ label: String, _ steps: [UndoOp.Step]) {
        guard !steps.isEmpty, let acct = account else { return }
        undoStack.append(UndoOp(account: acct.id, label: label, steps: steps))
        if undoStack.count > 50 { undoStack.removeFirst() }
        undoLabel = label
    }

    private static func countText(_ n: Int) -> String { "\(n) item\(n == 1 ? "" : "s")" }

    /// Does something to each file until one fails, and returns those that worked.
    private func each(_ files: [DriveFile], _ action: (DriveFile) async throws -> Void) async -> (done: [DriveFile], failure: String?) {
        var done: [DriveFile] = []
        for f in files {
            do {
                try await action(f)
                done.append(f)
            } catch { return (done, "“\(f.name)”: \(error.localizedDescription)") }
        }
        return (done, nil)
    }

    /// Reports how that went: `text` for what worked, and what stopped it.
    private func report(_ text: String?, _ failure: String?) {
        if let failure { say([text, failure].compactMap { $0 }.joined(separator: " "), error: true) } else if let text { say(text) }
    }

    func newFolder(named name: String) {
        let name = name.trimmingCharacters(in: .whitespaces)
        guard !name.isEmpty, let api = writable(), let parent = currentFolderID else { return }
        let loc = location
        Task {
            do {
                let f = try await api.makeFolder(name, in: parent)
                push("New Folder", [.trash(id: f.id)])
                if location == loc {
                    items.append(f)
                    rebuild()
                    selection = [f.id]
                }
                changed()
            } catch { say(error.localizedDescription, error: true) }
        }
    }

    func rename(_ f: DriveFile, to name: String) {
        let name = name.trimmingCharacters(in: .whitespaces)
        guard !name.isEmpty, name != f.name, let api = writable() else { return }
        Task {
            do {
                replace(try await api.rename(f.id, to: name))
                push("Rename", [.rename(id: f.id, to: f.name)])
                changed()
            } catch { say(error.localizedDescription, error: true) }
        }
    }

    /// Replaces text in the names of several files at once.
    func batchRename(_ files: [DriveFile], find: String, with replacement: String) {
        guard !find.isEmpty, let api = writable() else { return }
        func renamed(_ f: DriveFile) -> String {
            f.name.replacingOccurrences(of: find, with: replacement, options: .caseInsensitive)
        }
        let todo = files.filter { renamed($0) != $0.name && !renamed($0).trimmingCharacters(in: .whitespaces).isEmpty }
        Task {
            let (done, failure) = await each(todo) { replace(try await api.rename($0.id, to: renamed($0))) }
            push(UndoOp.count(done.count, "Rename", "Rename of # Items"), done.map { .rename(id: $0.id, to: $0.name) })
            changed()
            report(done.isEmpty ? nil : "Renamed \(Self.countText(done.count)).", failure)
        }
    }

    func trash(_ files: [DriveFile]) {
        guard !files.isEmpty, !inTrash, let api = writable() else { return }
        Task {
            let (done, failure) = await each(files) { _ = try await api.setTrashed($0.id, true) }
            let gone = Set(done.map(\.id))
            items.removeAll { gone.contains($0.id) }
            rebuild()
            push(UndoOp.count(done.count, "Move to Trash", "Trash of # Items"), done.map { .restore(id: $0.id) })
            changed()
            report(done.isEmpty ? nil : "Moved \(Self.countText(done.count)) to Drive's trash. Press ⌘Z to undo.", failure)
        }
    }

    func trashSelection() { trash(selected) }

    func restore(_ files: [DriveFile]) {
        guard let api = writable() else { return }
        Task {
            let (done, failure) = await each(files) { _ = try await api.setTrashed($0.id, false) }
            let back = Set(done.map(\.id))
            items.removeAll { back.contains($0.id) }
            rebuild()
            changed()
            report(done.isEmpty ? nil : "Restored \(Self.countText(done.count)).", failure)
        }
    }

    func toggleStar(_ files: [DriveFile]) {
        guard let api = writable() else { return }
        let on = !files.allSatisfy(\.starred)
        Task {
            let (done, failure) = await each(files) { replace(try await api.setStarred($0.id, on)) }
            if case .starred = location.place, !on {
                let gone = Set(done.map(\.id))
                items.removeAll { gone.contains($0.id) }
                rebuild()
            }
            report(nil, failure)
        }
    }

    func duplicate(_ files: [DriveFile]) {
        guard let api = writable() else { return }
        let loc = location
        Task {
            let (_, failure) = await each(files.filter { !$0.isFolder }) {
                let got = try await api.duplicate($0)
                if isFolderView, location == loc { items.append(got) }
            }
            rebuild()
            changed()
            report(nil, failure)
        }
    }

    /// Moves files into a folder. `ids` may come from a drag; a drag of one selected row moves the whole selection.
    func move(ids: [String], into folderID: String, name: String) {
        var set = Set(ids)
        if set.count == 1, let one = set.first, selection.contains(one) { set = selection }
        set.remove(folderID)
        let files = items.filter { set.contains($0.id) }
        move(files, into: folderID, name: name)
    }

    /// A drag onto a drive in the sidebar, which may be another account's.
    func move(ids: [String], into m: MountItem) {
        guard app?.account(id: m.account)?.id == account?.id else {
            say("“\(m.name)” belongs to another Google account. Google doesn't allow moving files between accounts.", error: true)
            return
        }
        move(ids: ids, into: m.driveID, name: m.name)
    }

    func move(_ files: [DriveFile], into folderID: String, name: String, reload: Bool = false) {
        guard !files.isEmpty, let api = writable(), let acct = account else { return }
        Task {
            let dest = folderID == "root" ? (await realRoot(acct) ?? folderID) : folderID
            let todo = files.filter { !$0.parents.isEmpty && $0.parents[0] != dest && $0.id != dest }
            let (done, failure) = await each(todo) { _ = try await api.move($0.id, from: $0.parents[0], to: dest) }
            push(UndoOp.count(done.count, "Move", "Move of # Items"), done.map { .move(id: $0.id, from: dest, to: $0.parents[0]) })
            if isFolderView, currentFolderID != folderID {
                let gone = Set(done.map(\.id))
                items.removeAll { gone.contains($0.id) }
                rebuild()
            }
            changed()
            if reload { load(force: true) }
            report(done.isEmpty ? nil : "Moved \(Self.countText(done.count)) to “\(name)”. Press ⌘Z to undo.", failure)
        }
    }

    func cutSelection() {
        cut = selected
        cutAccount = account?.id
        if !cut.isEmpty { say("\(Self.countText(cut.count)) ready to move. Open the destination and press ⇧⌘V.") }
    }

    func paste() {
        guard !cut.isEmpty, let dest = currentFolderID else { return }
        guard cutAccount == account?.id else {
            say("Google doesn't allow moving files between accounts.", error: true)
            return
        }
        let files = cut
        cut = []
        move(files, into: dest, name: location.crumbs.last?.name ?? "this folder", reload: true)
    }

    /// Copy: puts the files on the Mac's clipboard, to paste in Finder or in another folder here.
    func copy(_ files: [DriveFile]) {
        let real = files.filter { !$0.isGoogleDoc }
        guard !real.isEmpty, let acct = account else {
            if !files.isEmpty { say("Google Docs, Sheets and Slides can't be copied to a Mac. Use Duplicate instead.", error: true) }
            return
        }
        Task {
            var urls: [URL] = []
            for f in real {
                guard let url = await localURL(for: f) else { return } // it said why
                urls.append(url)
            }
            let board = NSPasteboard.general
            board.clearContents()
            board.writeObjects(urls as [NSURL])
            copied = (real, acct.id, board.changeCount)
            say("Copied \(real.count == 1 ? "“\(real[0].name)”" : Self.countText(real.count)). Paste with ⌘V in Finder, or in another folder here."
                + (real.count < files.count ? " Google Docs were left out." : ""))
        }
    }

    var canPasteFiles: Bool {
        currentFolderID != nil && canWrite
            && NSPasteboard.general.canReadObject(forClasses: [NSURL.self], options: [.urlReadingFileURLsOnly: true])
    }

    /// Paste: files copied in Finder go up, files copied here are copied by Google itself.
    func pasteFiles() {
        let board = NSPasteboard.general
        guard let c = copied, c.change == board.changeCount else {
            let urls = (board.readObjects(forClasses: [NSURL.self], options: [.urlReadingFileURLsOnly: true]) as? [URL]) ?? []
            if !urls.isEmpty { upload(urls) }
            return
        }
        guard let api = writable() else { return }
        guard let dest = currentFolderID else {
            say("Open a folder first, then paste.", error: true)
            return
        }
        let files = c.files
        if c.account != account?.id || files.contains(where: \.isFolder) {
            // Between accounts it all passes through this Mac, but isn't saved on it.
            job("copy", ["account": c.account, "ids": files.map(\.folderID).joined(separator: ","), "to": account?.id ?? "", "parent": dest],
                "Copying \(files.count == 1 ? "“\(files[0].name)”" : Self.countText(files.count)). It keeps going if you close this window.")
            return
        }
        let loc = location
        Task {
            var made: [UndoOp.Step] = []
            let (done, failure) = await each(files) { f in
                let twin = location == loc && items.contains { $0.name == f.name }
                let got = twin ? try await api.copy(f, named: Self.copyName(f.name), into: dest)
                    : try await api.copy(f, named: f.name, into: dest)
                made.append(.trash(id: got.id))
                if location == loc { items.append(got); rebuild() }
            }
            push(UndoOp.count(done.count, "Paste", "Paste of # Items"), made)
            changed()
            report(done.isEmpty ? nil : "Pasted \(Self.countText(done.count)).", failure)
        }
    }

    private static func copyName(_ name: String) -> String {
        let (base, ext) = ((name as NSString).deletingPathExtension, (name as NSString).pathExtension)
        return ext.isEmpty ? "\(base) copy" : "\(base) copy.\(ext)"
    }

    func undo() {
        guard var op = undoStack.popLast() else { return }
        undoLabel = undoStack.last?.label
        guard let acct = app?.accounts.first(where: { $0.id == op.account }), let api = app?.api(acct) else {
            say("That account isn't signed in any more, so “\(op.label)” can't be undone.", error: true)
            return
        }
        Task {
            do {
                while let step = op.steps.last {
                    switch step {
                    case .rename(let id, let name): _ = try await api.rename(id, to: name)
                    case .move(let id, let from, let to): _ = try await api.move(id, from: from, to: to)
                    case .trash(let id): _ = try await api.setTrashed(id, true)
                    case .restore(let id): _ = try await api.setTrashed(id, false)
                    }
                    op.steps.removeLast()
                }
                say("Undid \(op.label)")
            } catch {
                undoStack.append(op) // what is left of it can be tried again
                undoLabel = op.label
                say("Couldn't undo: \(error.localizedDescription)", error: true)
            }
            changed()
            load(force: true)
        }
    }

    private func replace(_ f: DriveFile) {
        if let i = items.firstIndex(where: { $0.id == f.id }) { items[i] = f }
        rebuild()
    }

    // MARK: - Uploading

    /// Files copied in with Finder have arrived: show them here too.
    func finderUploadsLanded() {
        cache = [:]
        if isFolderView, !loading { load(force: true) }
    }

    func stopFinderUploads(_ id: String = "") {
        Task {
            let n = await Engine.stopUploads(id)
            say(n == 0 ? "Nothing was left to stop." : "Stopped. \(n == 1 ? "The file that wasn't uploaded is" : "The \(n) files that weren't uploaded are") in the Mac's Trash.")
        }
    }

    /// Uploads files and folders dropped from Finder into the folder on screen.
    func upload(_ urls: [URL]) {
        let here = Set(paths.values.map(\.path))
        if !urls.isEmpty, urls.allSatisfy({ here.contains($0.path) }) { return } // dragged and let go in the same place
        guard currentFolderID != nil else {
            say("Open a folder first, then drop files into it.", error: true)
            return
        }
        guard let api = writable(), let parent = currentFolderID else { return }
        let files = urls.filter { $0.isFileURL && !$0.path.hasPrefix(Paths.mount.path + "/") }
        guard !files.isEmpty else {
            say("That is already on Google Drive.", error: true)
            return
        }
        Uploads.shared.add(files, to: parent, api: api)
    }

    private func uploaded(_ f: DriveFile, into folder: String) {
        let here = currentFolderID == folder
        if here, !items.contains(where: { $0.id == f.id }) { items.append(f); rebuild() }
        changed()
        if !f.isFolder { say("Uploaded “\(f.name)”") }
    }
}
