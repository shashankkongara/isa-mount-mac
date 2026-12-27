import SwiftUI

/// What takes up the space in a drive: worked out from a list of all its files.
struct StorageReport {
    struct Entry: Identifiable, Equatable {
        let id: String
        let name: String
        let isFolder: Bool
        let size: Int64
        let parent: String?
        let md5: String?

        init(id: String, name: String, isFolder: Bool, size: Int64, parent: String?, md5: String?) {
            (self.id, self.name, self.isFolder, self.size, self.parent, self.md5) = (id, name, isFolder, size, parent, md5)
        }

        init?(_ f: [String: Any]) {
            guard let id = f["id"] as? String, let name = f["name"] as? String else { return nil }
            self.init(id: id, name: name, isFolder: f["mimeType"] as? String == DriveAPI.folderMime,
                      size: Int64((f["size"] as? String) ?? "") ?? 0, parent: (f["parents"] as? [String])?.first,
                      md5: f["md5Checksum"] as? String)
        }
    }

    let root: String
    private(set) var entries: [String: Entry]
    private(set) var children: [String: [String]] = [:]
    private(set) var sizes: [String: Int64] = [:] // of folders, with everything in them
    private(set) var total: Int64 = 0
    private(set) var biggest: [Entry] = []
    private(set) var twins: [[Entry]] = [] // files with the same content, most wasted space first

    init(root: String, _ list: [Entry]) {
        self.root = root
        entries = Dictionary(list.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        work()
    }

    private mutating func work() {
        children = [:]
        sizes = [:]
        total = 0
        for e in entries.values {
            if let p = e.parent { children[p, default: []].append(e.id) }
            total += e.size
            guard e.size > 0 else { continue }
            var up = e.parent
            for _ in 0..<100 { // folders can't be deeper on Drive
                guard let p = up else { break }
                sizes[p, default: 0] += e.size
                up = p == root ? nil : entries[p]?.parent
            }
        }
        let files = entries.values.filter { !$0.isFolder && $0.size > 0 }
        biggest = Array(files.sorted { ($0.size, $1.name) > ($1.size, $0.name) }.prefix(100))
        twins = Dictionary(grouping: files.filter { $0.md5 != nil }, by: { "\($0.md5!)-\($0.size)" }).values
            .filter { $0.count > 1 }
            .map { $0.sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending } }
            .sorted { Self.wasted($0) > Self.wasted($1) }
    }

    static func wasted(_ g: [Entry]) -> Int64 { Int64(g.count - 1) * (g.first?.size ?? 0) }
    var wasted: Int64 { twins.reduce(0) { $0 + Self.wasted($1) } }

    func size(_ e: Entry) -> Int64 { e.isFolder ? sizes[e.id] ?? 0 : e.size }

    /// What is directly in a folder, largest first.
    func inside(_ folder: String) -> [Entry] {
        (children[folder] ?? []).compactMap { entries[$0] }.sorted { (size($0), $1.name) > (size($1), $0.name) }
    }

    /// The folders from the top down to this one's folder; nil when it isn't below the top.
    func path(to e: Entry) -> [Entry]? {
        var out: [Entry] = []
        var up = e.parent
        for _ in 0..<100 {
            guard let p = up else { return nil }
            if p == root { return out.reversed() }
            guard let f = entries[p] else { return nil }
            out.append(f)
            up = f.parent
        }
        return nil
    }

    mutating func remove(_ id: String) {
        entries[id] = nil
        work()
    }
}

extension DriveAPI {
    /// Every file below a picked item, with its size. `found` hears how many there are so far.
    func everything(in m: MountItem, root: String, found: @escaping @MainActor (Int) -> Void) async throws -> [StorageReport.Entry] {
        var out: [StorageReport.Entry] = []
        func list(_ q: String, _ extra: [String: String]) async throws -> [StorageReport.Entry] {
            var query = ["q": q, "pageSize": "1000", "fields": "nextPageToken,files(id,name,mimeType,size,parents,md5Checksum)",
                         "supportsAllDrives": "true", "includeItemsFromAllDrives": "true"].merging(extra) { _, b in b }
            var got: [StorageReport.Entry] = []
            while true {
                try Task.checkCancellation()
                let page = try await call("GET", "files", query)
                let some = ((page["files"] as? [[String: Any]]) ?? []).compactMap(StorageReport.Entry.init)
                got += some
                await found(out.count + got.count)
                guard let next = page["nextPageToken"] as? String, !next.isEmpty else { return got }
                query["pageToken"] = next
            }
        }
        switch m.kind {
        case "shared_drive":
            out = try await list("trashed = false", ["corpora": "drive", "driveId": m.driveID])
        case "my_drive":
            out = try await list("trashed = false and 'me' in owners", ["corpora": "user"])
        default:
            // One folder: level by level, 25 folders in a question.
            var level = [root]
            var seen = Set(level)
            while !level.isEmpty {
                var next: [String] = []
                for start in stride(from: 0, to: level.count, by: 25) {
                    let q = level[start..<min(start + 25, level.count)].map { "'\(Self.quote($0))' in parents" }.joined(separator: " or ")
                    let got = try await list("(\(q)) and trashed = false", ["corpora": "allDrives"])
                    out += got
                    next += got.filter { $0.isFolder && seen.insert($0.id).inserted }.map(\.id)
                }
                level = next
            }
        }
        return out
    }

    /// Used and available bytes of the account; there is no limit on some plans.
    func quota() async throws -> (used: Int64, limit: Int64?) {
        let r = try await call("GET", "about", ["fields": "storageQuota(limit,usage)"])
        let q = (r["storageQuota"] as? [String: Any]) ?? [:]
        return (Int64((q["usage"] as? String) ?? "") ?? 0, Int64((q["limit"] as? String) ?? ""))
    }
}

@MainActor
final class StorageModel: ObservableObject {
    enum Tab: String, CaseIterable, Identifiable {
        case folders = "Folders", biggest = "Biggest Files", twins = "Duplicates"
        var id: String { rawValue }
    }

    @Published var mountID = ""
    @Published var tab = Tab.folders
    @Published private(set) var report: StorageReport?
    @Published var path: [StorageReport.Entry] = []
    @Published private(set) var quota: (used: Int64, limit: Int64?)?
    @Published private(set) var counting: Int?
    @Published var problem: String?
    @Published var trashing: StorageReport.Entry?
    private var task: Task<Void, Never>?

    func load(_ m: MountItem, _ api: DriveAPI?) {
        task?.cancel()
        report = nil
        path = []
        quota = nil
        problem = nil
        guard let api else { problem = "Sign in to see this."; return }
        counting = 0
        task = Task {
            do {
                let root = m.driveID == "root" ? try await api.rootID() : m.driveID
                if m.kind == "my_drive" { quota = try? await api.quota() }
                let all = try await api.everything(in: m, root: root) { n in if !Task.isCancelled { self.counting = n } }
                let r = await Task.detached { StorageReport(root: root, all) }.value
                guard !Task.isCancelled else { return }
                report = r
                counting = nil
            } catch {
                guard !Task.isCancelled else { return }
                counting = nil
                problem = error.localizedDescription
            }
        }
    }

    func stop() {
        task?.cancel()
        counting = nil
    }

    func trash(_ e: StorageReport.Entry, _ api: DriveAPI?) {
        guard let api else { return }
        Task {
            do {
                _ = try await api.setTrashed(e.id, true)
                report?.remove(e.id)
                await Engine.refresh()
            } catch { problem = "“\(e.name)” wasn't moved to the trash: \(error.localizedDescription)" }
        }
    }
}

/// The page “Storage”: the largest folders and files, and files that are there twice.
struct StorageView: View {
    @EnvironmentObject var state: AppState
    @EnvironmentObject var store: BrowserStore
    @StateObject private var m = StorageModel()

    private var mount: MountItem? { store.mounts.first { $0.id == m.mountID } ?? store.mounts.first }
    private var account: Account? { mount.flatMap { state.account(id: $0.account) } }
    private var api: DriveAPI? { account.flatMap { state.api($0) } }

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 14) {
                Picker("Drive", selection: Binding(get: { mount?.id ?? "" }, set: { m.mountID = $0; load() })) {
                    ForEach(store.mounts) { i in Text(state.owner(i).map { "\(i.name) (\($0))" } ?? i.name).tag(i.id) }
                }
                .labelsHidden().fixedSize()
                Picker("Show", selection: $m.tab) { ForEach(StorageModel.Tab.allCases) { Text($0.rawValue).tag($0) } }
                    .pickerStyle(.segmented).labelsHidden().fixedSize()
                Spacer()
                Button { load() } label: { Image(systemName: "arrow.clockwise") }.help("Look again")
                    .disabled(mount == nil || m.counting != nil)
            }
            .padding(.horizontal, 14).padding(.vertical, 9)
            .surface(.bars, plain: .bar)
            Divider()
            if let p = m.problem { Banner(text: p, color: .orange) { m.problem = nil } }
            if let n = m.counting {
                VStack(spacing: 10) {
                    ProgressView()
                    Text(n == 0 ? "Looking through the drive…" : "Looking through the drive… \(n) files so far").foregroundStyle(.secondary)
                    Button("Stop") { m.stop() }
                }
                .frame(maxHeight: .infinity)
            } else if let r = m.report {
                content(r)
                Divider()
                Text(summary(r)).font(.callout).foregroundStyle(.secondary).lineLimit(1)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.horizontal, 14).padding(.vertical, 5)
                    .surface(.bars, plain: .bar)
            } else {
                Text(mount == nil ? "Add a drive first, under Accounts & Settings." : "Press the round arrow to look through this drive.")
                    .foregroundStyle(.secondary).frame(maxHeight: .infinity)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .surface(.background)
        .navigationTitle("Storage")
        .onAppear { if m.report == nil && m.counting == nil { load() } }
        .onDisappear { m.stop() }
        .confirmationDialog("Move “\(m.trashing?.name ?? "")” to Google Drive's trash?",
                            isPresented: Binding(get: { m.trashing != nil }, set: { if !$0 { m.trashing = nil } }),
                            presenting: m.trashing) { e in
            Button("Move to Trash", role: .destructive) { m.trash(e, api) }
        } message: { _ in Text("You can put it back from Trash for 30 days. The space is free once the trash is emptied.") }
    }

    private func load() { if let mount { m.mountID = mount.id; m.load(mount, api) } }

    private func summary(_ r: StorageReport) -> String {
        var parts = ["\(Fmt.size(r.total)) in this drive"]
        if let q = m.quota {
            parts.append("\(Fmt.size(q.used))" + (q.limit.map { " of \(Fmt.size($0))" } ?? "") + " used in the whole account")
        }
        if m.tab == .twins, r.wasted > 0 { parts.append("\(Fmt.size(r.wasted)) in extra copies") }
        return parts.joined(separator: " · ")
    }

    @ViewBuilder
    private func content(_ r: StorageReport) -> some View {
        switch m.tab {
        case .folders:
            let list = r.inside(m.path.last?.id ?? r.root)
            let most = max(1, list.map(r.size).max() ?? 1)
            if !m.path.isEmpty {
                HStack(spacing: 6) {
                    Button { m.path.removeLast() } label: { Image(systemName: "chevron.left") }.buttonStyle(.borderless)
                    Text(m.path.map(\.name).joined(separator: " › ")).lineLimit(1).truncationMode(.head)
                    Spacer()
                }
                .padding(.horizontal, 14).padding(.vertical, 6)
                Divider()
            }
            List {
                ForEach(list) { e in
                    HStack(spacing: 10) {
                        Image(systemName: e.isFolder ? "folder.fill" : "doc").foregroundStyle(.tint).frame(width: 22)
                        Text(e.name).lineLimit(1).truncationMode(.middle)
                        Spacer(minLength: 12)
                        ProgressView(value: Double(r.size(e)), total: Double(most)).frame(width: 140)
                        Text(Fmt.size(r.size(e))).monospacedDigit().foregroundStyle(.secondary).frame(width: 80, alignment: .trailing)
                        Image(systemName: "chevron.right").foregroundStyle(.tertiary).opacity(e.isFolder ? 1 : 0)
                    }
                    .contentShape(Rectangle())
                    .onTapGesture { if e.isFolder { m.path.append(e) } }
                    .contextMenu { actions(e, r) }
                }
            }
            .surface(.background)
        case .biggest:
            List { ForEach(r.biggest) { e in row(e, r) } }.surface(.background)
        case .twins:
            if r.twins.isEmpty {
                Text("No file is there twice.").foregroundStyle(.secondary).frame(maxHeight: .infinity)
            } else {
                List {
                    ForEach(r.twins.prefix(200), id: \.first!.id) { g in
                        Section("\(g.count) identical files · \(Fmt.size(g[0].size)) each") { ForEach(g) { e in row(e, r) } }
                    }
                }
                .surface(.background)
            }
        }
    }

    private func row(_ e: StorageReport.Entry, _ r: StorageReport) -> some View {
        HStack(spacing: 10) {
            VStack(alignment: .leading, spacing: 2) {
                Text(e.name).lineLimit(1).truncationMode(.middle)
                Text(place(e, r)).font(.caption).foregroundStyle(.secondary).lineLimit(1).truncationMode(.head)
            }
            Spacer(minLength: 12)
            Text(Fmt.size(e.size)).monospacedDigit().foregroundStyle(.secondary)
            Button { show(e, r) } label: { Image(systemName: "folder") }.help("Show in its folder").disabled(r.path(to: e) == nil)
            Button { m.trashing = e } label: { Image(systemName: "trash") }.help("Move to Drive's trash")
                .disabled(account?.canWrite != true)
        }
        .controlSize(.small).buttonStyle(.bordered)
        .padding(.vertical, 3)
    }

    @ViewBuilder
    private func actions(_ e: StorageReport.Entry, _ r: StorageReport) -> some View {
        Button("Show in Its Folder") { show(e, r) }
        Button("Move to Trash…", role: .destructive) { m.trashing = e }.disabled(account?.canWrite != true)
    }

    private func place(_ e: StorageReport.Entry, _ r: StorageReport) -> String {
        guard let p = r.path(to: e) else { return "In a folder shared with you" }
        return ([mount?.name ?? ""] + p.map(\.name)).joined(separator: " › ")
    }

    private func show(_ e: StorageReport.Entry, _ r: StorageReport) {
        guard let mount, let p = r.path(to: e) else { return }
        store.show(e.id, in: mount, folders: p.map { Crumb(id: $0.id, name: $0.name) })
    }
}
