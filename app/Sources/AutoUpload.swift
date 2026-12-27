import AppKit
import SwiftUI

/// A folder on this Mac whose new files go to a folder on Drive.
struct WatchedFolder: Codable, Identifiable, Equatable {
    var id = UUID()
    let path: String
    let account: String
    let driveID: String
    let driveName: String
    var known: Set<String> = [] // paths below the folder that were there, or have gone up
    var folders: [String: String] = [:] // Drive IDs of the folders inside, by path

    var url: URL { URL(fileURLWithPath: path) }
}

/// Uploads what is put into the chosen folders, while the app runs. The files stay
/// on the Mac, and each goes up once: later changes to it don't.
@MainActor
final class AutoUpload: ObservableObject {
    static let shared = AutoUpload()

    @Published private(set) var folders: [WatchedFolder] = []
    @Published private(set) var problems: [UUID: String] = [:]
    var api: ((String) -> DriveAPI?)?

    private let store: UserDefaults
    private static let key = "autoUpload"
    private var sizes: [String: Int64] = [:] // at the last look: a file still growing waits
    private var sending: Set<String> = []
    private var looking = false
    private var timer: Timer?

    init(store: UserDefaults = .standard) {
        self.store = store
        folders = store.data(forKey: Self.key).flatMap { try? JSONDecoder().decode([WatchedFolder].self, from: $0) } ?? []
    }

    func start(api: @escaping (String) -> DriveAPI?) {
        self.api = api
        guard timer == nil else { return }
        timer = Timer.scheduledTimer(withTimeInterval: 5, repeats: true) { [weak self] _ in
            Task { @MainActor in await self?.look() }
        }
    }

    /// Asks for a folder on this Mac. What is in it already stays where it is.
    func choose(for account: String, driveID: String, driveName: String) {
        let p = NSOpenPanel()
        (p.canChooseDirectories, p.canChooseFiles, p.canCreateDirectories) = (true, false, true)
        p.prompt = "Choose"
        p.message = "Files you add to this folder from now on are uploaded to “\(driveName)”."
        guard p.runModal() == .OK, let url = p.url else { return }
        add(url, account: account, driveID: driveID, driveName: driveName)
    }

    func add(_ url: URL, account: String, driveID: String, driveName: String) {
        guard !(url.path + "/").hasPrefix(Paths.mount.path + "/"), !folders.contains(where: { $0.path == url.path }) else { return }
        var f = WatchedFolder(path: url.path, account: account, driveID: driveID, driveName: driveName)
        f.known = Set((try? Self.files(in: url))?.map(\.path) ?? [])
        folders.append(f)
        save()
    }

    func remove(_ f: WatchedFolder) {
        folders.removeAll { $0.id == f.id }
        problems[f.id] = nil
        save()
    }

    private func save() { store.set(try? JSONEncoder().encode(folders), forKey: Self.key) }

    struct Found: Sendable { let path: String; let size: Int64 }

    /// Every file below a folder, without hidden ones and downloads that aren't finished.
    nonisolated static func files(in dir: URL) throws -> [Found] {
        _ = try FileManager.default.contentsOfDirectory(atPath: dir.path) // says so when it's gone
        let keys: Set<URLResourceKey> = [.isRegularFileKey, .fileSizeKey]
        // Not resolvingSymlinksInPath: it leaves out /private, which the enumerator puts in.
        let base = realpath(dir.path, nil).map { p in defer { free(p) }; return String(cString: p) } ?? dir.path
        var out: [Found] = []
        let all = FileManager.default.enumerator(at: URL(fileURLWithPath: base), includingPropertiesForKeys: Array(keys), options: .skipsHiddenFiles)
        while let u = all?.nextObject() as? URL {
            if unfinished.contains(u.pathExtension.lowercased()) { all?.skipDescendants(); continue }
            guard let v = try? u.resourceValues(forKeys: keys), v.isRegularFile == true, u.path.hasPrefix(base + "/") else { continue }
            out.append(Found(path: String(u.path.dropFirst(base.count + 1)), size: Int64(v.fileSize ?? 0)))
        }
        return out
    }

    nonisolated private static let unfinished: Set<String> = ["download", "crdownload", "part", "partial", "tmp", "opdownload"]

    func look() async {
        guard !looking else { return }
        looking = true
        defer { looking = false }
        for f in folders {
            let url = f.url
            guard let list = await Task.detached(operation: { try? Self.files(in: url) }).value else {
                tell(f.id, "This folder can't be read. Is it still there?")
                continue
            }
            var trouble: String?
            for file in list where !f.known.contains(file.path) {
                let key = f.path + "/" + file.path
                guard !sending.contains(key) else { continue }
                guard sizes.updateValue(file.size, forKey: key) == file.size else { continue } // new, or still growing
                guard let api = api?(f.account) else { trouble = "Its Google account needs signing in again."; break }
                do {
                    let parent = try await driveFolder((file.path as NSString).deletingLastPathComponent, of: f.id, api)
                    guard let parent else { break } // removed meanwhile
                    sending.insert(key)
                    sizes[key] = nil
                    Uploads.shared.add(file: URL(fileURLWithPath: key), to: parent, api: api) { [weak self] in
                        // Also when it was stopped by hand: or it would come back at once.
                        self?.sending.remove(key)
                        self?.change(f.id) { $0.known.insert(file.path) }
                    }
                } catch {
                    trouble = error.localizedDescription
                    break
                }
            }
            tell(f.id, trouble)
        }
    }

    private func tell(_ id: UUID, _ text: String?) { if problems[id] != text { problems[id] = text } }

    private func change(_ id: UUID, _ f: (inout WatchedFolder) -> Void) {
        guard let i = folders.firstIndex(where: { $0.id == id }) else { return }
        f(&folders[i])
        save()
    }

    /// The Drive folder for a folder inside the watched one, made when it isn't there.
    private func driveFolder(_ path: String, of id: UUID, _ api: DriveAPI) async throws -> String? {
        guard let f = folders.first(where: { $0.id == id }) else { return nil }
        if path.isEmpty { return f.driveID }
        if let known = f.folders[path] { return known }
        let name = (path as NSString).lastPathComponent
        guard let parent = try await driveFolder((path as NSString).deletingLastPathComponent, of: id, api) else { return nil }
        let there = try await api.subfolders(of: parent).first { $0.name == name && !$0.isShortcut }
        let made: String
        if let there { made = there.id } else { made = try await api.makeFolder(name, in: parent).id }
        change(id) { $0.folders[path] = made }
        return made
    }
}

/// Settings: the folders that upload by themselves.
struct AutoUploadSection: View {
    @ObservedObject var auto = AutoUpload.shared

    var body: some View {
        Section {
            ForEach(auto.folders) { f in
                HStack {
                    Image(systemName: "folder.badge.gearshape").foregroundStyle(.tint).frame(width: 22)
                    VStack(alignment: .leading) {
                        Text((f.path as NSString).abbreviatingWithTildeInPath).lineLimit(1).truncationMode(.middle)
                        Text("Uploads to “\(f.driveName)”").font(.caption).foregroundStyle(.secondary).lineLimit(1)
                        if let p = auto.problems[f.id] { Text(p).font(.caption).foregroundStyle(.orange) }
                    }
                    Spacer()
                    Button { NSWorkspace.shared.open(f.url) } label: { Image(systemName: "folder") }
                        .buttonStyle(.borderless).help("Open in Finder")
                    Button(role: .destructive) { auto.remove(f) } label: { Image(systemName: "minus.circle") }
                        .buttonStyle(.borderless).help("Stop uploading from it. No file is deleted.")
                }
            }
            if auto.folders.isEmpty { Text("No folder uploads by itself.").foregroundStyle(.secondary) }
        } header: {
            Text("Auto-upload")
        } footer: {
            Text("To add one, right-click an empty spot in a Drive folder. New files go up once, while ISA Mount is open.")
                .font(.caption).foregroundStyle(.secondary).multilineTextAlignment(.leading)
                .fixedSize(horizontal: false, vertical: true)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.top, 4)
        }
    }
}
