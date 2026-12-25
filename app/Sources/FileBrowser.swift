import SwiftUI
import UniformTypeIdentifiers

/// The main window once set up: places on the left, the file browser on the right.
struct Shell: View {
    @EnvironmentObject var state: AppState
    @EnvironmentObject var store: BrowserStore

    var body: some View {
        NavigationSplitView {
            Sidebar()
                .navigationSplitViewColumnWidth(min: 190, ideal: 220, max: 300)
        } detail: {
            if store.location.place == .settings {
                ManageView().navigationTitle("Accounts & Settings")
            } else {
                FileBrowserView()
            }
        }
        .onAppear { store.attach(state) }
        .onChange(of: state.config.mounts) { store.placesChanged() }
        .onChange(of: state.accounts) { store.placesChanged() }
    }
}

/// A picked item, with its account when the name alone doesn't tell.
struct MountLabel: View {
    let mount: MountItem
    let owner: String?
    var body: some View {
        Label {
            VStack(alignment: .leading, spacing: 0) {
                Text(mount.name).lineLimit(1)
                if let owner {
                    Text(owner).font(.caption).foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
                }
            }
        } icon: { Image(systemName: mount.symbol) }
    }
}

struct Sidebar: View {
    @EnvironmentObject var state: AppState
    @EnvironmentObject var store: BrowserStore
    @Environment(\.palette) private var palette

    var body: some View {
        List(selection: Binding<Place?>(get: { store.location.place }, set: { if let p = $0 { store.go(p) } })) {
            Group {
                Section("Drives") {
                    ForEach(store.mounts) { m in
                        MountLabel(mount: m, owner: state.owner(m))
                            .tag(Place.folder(m.id))
                            .dropDestination(for: String.self) { ids, _ in
                                store.move(ids: ids, into: m)
                                return true
                            }
                    }
                    if store.mounts.isEmpty {
                        Text("Nothing added yet").foregroundStyle(.secondary).font(.callout)
                    }
                }
                ForEach(state.accounts) { a in
                    Section(state.accounts.count > 1 ? a.email : "Library") {
                        Label("Recent", systemImage: "clock").tag(Place.recent(a.id))
                        Label("Starred", systemImage: "star").tag(Place.starred(a.id))
                        Label("Trash", systemImage: "trash").tag(Place.trash(a.id))
                    }
                }
                Section {
                    Label("Accounts & Settings", systemImage: "gearshape").tag(Place.settings)
                }
            }
            .listItemTint(palette?.accent.color) // the icons; newer macOS takes no other tint here
        }
        .listStyle(.sidebar)
        .surface(.sidebar)
        .safeAreaInset(edge: .bottom) {
            VStack(alignment: .leading, spacing: 3) {
                Divider()
                HStack(spacing: 6) {
                    Circle().fill(state.mounted ? .green : .orange).frame(width: 8, height: 8)
                    Text(state.stateText).font(.callout)
                    Spacer()
                    if state.speedMBs >= 0.5 {
                        Text(String(format: "%.0f MB/s", state.speedMBs)).font(.caption).monospacedDigit()
                            .foregroundStyle(.secondary)
                    }
                }
                .padding(.horizontal, 12).padding(.vertical, 6)
            }
        }
    }
}

struct FileBrowserView: View {
    @EnvironmentObject var state: AppState
    @EnvironmentObject var store: BrowserStore

    var body: some View {
        VStack(spacing: 0) {
            PathBar()
            Divider()
            ForEach(store.unzips) { j in
                UnzipBanner(store: store, job: j)
                Divider()
            }
            UploadBanner(uploads: .shared)
            HStack(spacing: 0) {
                content
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                    .dropDestination(for: URL.self) { urls, _ in
                        store.upload(urls)
                        return true
                    }
                if store.showInfo {
                    Divider()
                    InfoPanel().frame(width: 270)
                }
            }
            Divider()
            StatusBar()
        }
        .navigationTitle(store.title)
        .searchable(text: $store.query, placement: .toolbar,
                    prompt: store.mount?.kind == "shared_drive" ? "Filter, or Return to search this drive"
                        : "Filter, or Return to search")
        .onSubmit(of: .search) { store.searchEverywhere() }
        .toolbar {
            ToolbarItemGroup(placement: .navigation) {
                Button { store.goBack() } label: { Image(systemName: "chevron.left") }
                    .disabled(!store.canGoBack).help("Back (⌘[)")
                Button { store.goForward() } label: { Image(systemName: "chevron.right") }
                    .disabled(!store.canGoForward).help("Forward (⌘])")
            }
            ToolbarItemGroup {
                Button { store.prompt = .newFolder } label: { Image(systemName: "folder.badge.plus") }
                    .disabled(store.currentFolderID == nil || !store.canWrite).help("New folder (⇧⌘N)")
                Button { store.refresh() } label: { Image(systemName: "arrow.clockwise") }
                    .help("Refresh from Google Drive (⌘R)")
                Picker("View", selection: $store.grid) {
                    Image(systemName: "list.bullet").tag(false)
                    Image(systemName: "square.grid.2x2").tag(true)
                }
                .pickerStyle(.segmented).help("List or thumbnails")
                Menu {
                    Toggle("Folders on top", isOn: $store.foldersFirst)
                    Toggle("Videos and folders only", isOn: $store.videosOnly)
                    Divider()
                    Button("Sort by date, newest first") {
                        store.sortOrder = [KeyPathComparator(\DriveFile.modified, order: .reverse)]
                    }
                    Button("Sort by name") {
                        store.sortOrder = [KeyPathComparator(\DriveFile.name, comparator: .localizedStandard)]
                    }
                    Button("Sort by size, largest first") {
                        store.sortOrder = [KeyPathComparator(\DriveFile.size, order: .reverse)]
                    }
                } label: { Image(systemName: "line.3.horizontal.decrease.circle") }
                    .help("Sorting and filters")
                Button { store.showInfo.toggle() } label: { Image(systemName: "info.circle") }
                    .help("Show or hide details (⌘I)")
            }
        }
        .sheet(item: $store.prompt) { p in PromptSheet(prompt: p).environmentObject(store).environmentObject(state) }
    }

    @ViewBuilder
    private var content: some View {
        ZStack {
            if store.grid { FileGrid() } else { FileTable() }
            if store.rows.isEmpty {
                if store.loading {
                    ProgressView()
                } else {
                    VStack(spacing: 8) {
                        Image(systemName: store.inTrash ? "trash" : "tray").font(.system(size: 34)).foregroundStyle(.tertiary)
                        Text(emptyText).foregroundStyle(.secondary)
                    }
                }
            }
        }
    }

    private var emptyText: String {
        if store.location.search != nil { return "Nothing found." }
        if !store.query.isEmpty || store.videosOnly { return "Nothing here matches the filter." }
        if store.inTrash { return "Trash is empty." }
        return store.isFolderView ? "This folder is empty. Drop files here to upload them." : "Nothing here yet."
    }
}

/// The clickable path under the toolbar. Each part is also a place to drop files.
struct PathBar: View {
    @EnvironmentObject var store: BrowserStore

    var body: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 2) {
                if store.isFolderView || store.location.search != nil, !store.location.crumbs.isEmpty {
                    ForEach(Array(store.location.crumbs.enumerated()), id: \.offset) { i, c in
                        if i > 0 { Image(systemName: "chevron.right").font(.caption2).foregroundStyle(.tertiary) }
                        Button { store.jump(to: i) } label: {
                            HStack(spacing: 4) {
                                Image(systemName: i == 0 ? (store.mount?.symbol ?? "folder.fill") : "folder.fill")
                                    .foregroundStyle(.tint).font(.caption)
                                Text(c.name).lineLimit(1)
                            }
                            .padding(.horizontal, 6).padding(.vertical, 3)
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .dropDestination(for: String.self) { ids, _ in
                            store.move(ids: ids, into: c.id, name: c.name)
                            return true
                        }
                    }
                    if let s = store.location.search {
                        Image(systemName: "chevron.right").font(.caption2).foregroundStyle(.tertiary)
                        Label("“\(s)”", systemImage: "magnifyingglass").padding(.horizontal, 6)
                    }
                } else {
                    Text(store.title).padding(.horizontal, 6).padding(.vertical, 3)
                }
                Spacer()
            }
            .font(.callout)
            .padding(.horizontal, 8).padding(.vertical, 5)
        }
        .surface(.bars, plain: .bar)
    }
}

struct FileTable: View {
    @EnvironmentObject var store: BrowserStore

    var body: some View {
        Table(of: DriveFile.self, selection: $store.selection, sortOrder: $store.sortOrder) {
            TableColumn("Name", value: \.name, comparator: .localizedStandard) { f in NameCell(store: store, file: f) }
                .width(min: 220, ideal: 420)
            TableColumn("Date Modified", value: \.modified) { f in
                Text(Fmt.date(f.modified)).foregroundStyle(.secondary).monospacedDigit()
            }
            .width(min: 120, ideal: 165)
            TableColumn("Size", value: \.size) { f in
                Text(f.sizeText).foregroundStyle(.secondary).monospacedDigit()
            }
            .width(min: 60, ideal: 85)
            TableColumn("Kind", value: \.kind) { f in Text(f.kind).foregroundStyle(.secondary) }
                .width(min: 80, ideal: 120)
        } rows: {
            ForEach(store.rows) { f in
                TableRow(f)
                    .draggable(f.id)
                    .dropDestination(for: String.self) { ids in
                        if f.isFolder { store.move(ids: ids, into: f.folderID, name: f.name) }
                    }
            }
        }
        .contextMenu(forSelectionType: String.self) { ids in
            FileMenu(store: store, ids: ids)
        } primaryAction: { ids in
            store.open(ids)
        }
        .surface(.background)
        .plainRows()
        .onDeleteCommand { store.trashSelection() }
    }
}

struct NameCell: View {
    // Passed in: table cells and menus don't inherit environment objects.
    @ObservedObject var store: BrowserStore
    let file: DriveFile

    var body: some View {
        HStack(spacing: 7) {
            Image(nsImage: FileIcons.icon(for: file)).resizable().frame(width: 18, height: 18)
            Text(file.name).lineLimit(1).truncationMode(.middle)
            if file.starred { Image(systemName: "star.fill").font(.caption2).foregroundStyle(.yellow) }
            if file.isShortcut { Image(systemName: "arrowshape.turn.up.right.fill").font(.caption2).foregroundStyle(.secondary) }
        }
        .opacity(store.cut.contains { $0.id == file.id } ? 0.45 : 1)
    }
}

/// The right-click menu, for one or several files (or for empty space).
struct FileMenu: View {
    @ObservedObject var store: BrowserStore
    let ids: Set<String>

    var body: some View {
        let files = store.rows.filter { ids.contains($0.id) }
        if files.isEmpty {
            Button("New Folder…") { store.prompt = .newFolder }.disabled(store.currentFolderID == nil || !store.canWrite)
            if !store.cut.isEmpty {
                Button("Move \(store.cut.count) Item\(store.cut.count == 1 ? "" : "s") Here") { store.paste() }
                    .disabled(store.currentFolderID == nil)
            }
            Button("Refresh") { store.refresh() }
        } else if store.inTrash {
            Button("Put Back") { store.restore(files) }
            Button("Open in Google Drive") { files.forEach(store.openInDrive) }
        } else {
            let one = files.count == 1 ? files[0] : nil
            Button(one?.isFolder == true ? "Open" : (files.contains(where: \.isVideo) ? "Play" : "Open")) { store.open(ids) }
            if let one, !one.isFolder, !one.isGoogleDoc {
                let apps = store.apps(for: one)
                if !apps.isEmpty {
                    Menu("Open With") {
                        ForEach(apps, id: \.self) { app in
                            Button(app.deletingPathExtension().lastPathComponent) { store.play(one, with: app) }
                        }
                    }
                }
            }
            if let one, store.canUnzip(one) {
                Button("Unzip to Folder") { store.unzip(one) }
            }
            Divider()
            if let one {
                Button("Rename…") { store.prompt = .rename(one) }.disabled(!store.canWrite || !one.canRename)
            } else {
                Button("Rename \(files.count) Items…") { store.prompt = .batchRename(files) }.disabled(!store.canWrite)
            }
            Button("Move to…") { store.prompt = .moveTo(files) }.disabled(!store.canWrite)
            Button("Cut") { store.selection = ids; store.cutSelection() }.disabled(!store.canWrite || !store.isFolderView)
            Button("Duplicate") { store.duplicate(files) }.disabled(!store.canWrite || files.allSatisfy(\.isFolder))
            Button(files.allSatisfy(\.starred) ? "Remove Star" : "Add Star") { store.toggleStar(files) }
                .disabled(!store.canWrite)
            Divider()
            Button("Copy Link") { store.copyLink(files) }
            if let one {
                Button("Show in Finder") { store.revealInFinder(one) }
                Button("Open in Google Drive") { store.openInDrive(one) }
                if !store.isFolderView {
                    Button("Show in Its Folder") { store.showEnclosing(one) }
                }
            }
            Button("Get Info") { store.selection = ids; store.showInfo = true }
            Divider()
            Button("Move to Trash", role: .destructive) { store.trash(files) }.disabled(!store.canWrite)
        }
    }
}

struct FileGrid: View {
    @EnvironmentObject var store: BrowserStore

    var body: some View {
        ScrollView {
            LazyVGrid(columns: [GridItem(.adaptive(minimum: 150, maximum: 190), spacing: 14)], spacing: 14) {
                ForEach(store.rows) { f in
                    GridCell(store: store, file: f, selected: store.selection.contains(f.id))
                        .onTapGesture(count: 2) { store.open([f.id]) }
                        .onTapGesture { click(f) }
                        .contextMenu { FileMenu(store: store, ids: store.selection.contains(f.id) ? store.selection : [f.id]) }
                        .draggable(f.id)
                        .dropDestination(for: String.self) { ids, _ in
                            guard f.isFolder else { return false }
                            store.move(ids: ids, into: f.folderID, name: f.name)
                            return true
                        }
                }
            }
            .padding(14)
        }
        .surface(.background, plain: Color(nsColor: .textBackgroundColor))
        .contextMenu { FileMenu(store: store, ids: []) }
        .onDeleteCommand { store.trashSelection() }
    }

    private func click(_ f: DriveFile) {
        let mods = NSEvent.modifierFlags
        if mods.contains(.command) {
            if store.selection.contains(f.id) { store.selection.remove(f.id) } else { store.selection.insert(f.id) }
        } else if mods.contains(.shift), let last = store.rows.lastIndex(where: { store.selection.contains($0.id) }),
                  let here = store.rows.firstIndex(of: f) {
            let range = min(last, here)...max(last, here)
            store.selection.formUnion(store.rows[range].map(\.id))
        } else {
            store.selection = [f.id]
        }
    }
}

final class ThumbLoader: ObservableObject {
    @Published var image: NSImage?

    @MainActor
    func load(_ f: DriveFile, api: DriveAPI?) async {
        if let c = Thumbs.cached(f.id) { image = c; return }
        image = nil
        image = await Thumbs.load(f, api: api)
    }
}

struct Thumb: View {
    let store: BrowserStore
    @StateObject private var loader = ThumbLoader()
    let file: DriveFile
    var iconSize: CGFloat = 56

    var body: some View {
        ZStack {
            if let img = loader.image {
                Image(nsImage: img).resizable().aspectRatio(contentMode: .fill)
            } else {
                Image(nsImage: FileIcons.icon(for: file)).resizable().frame(width: iconSize, height: iconSize)
            }
        }
        .task(id: file.id) { await loader.load(file, api: store.api) }
    }
}

struct GridCell: View {
    let store: BrowserStore
    let file: DriveFile
    let selected: Bool

    var body: some View {
        VStack(spacing: 6) {
            ZStack(alignment: .bottomTrailing) {
                Thumb(store: store, file: file)
                    .frame(maxWidth: .infinity).frame(height: 96)
                    .background(file.thumb == nil ? Color.clear : Color.black.opacity(0.85))
                    .clipShape(RoundedRectangle(cornerRadius: 7))
                if let d = file.durationText {
                    Text(d).font(.caption2).monospacedDigit().foregroundStyle(.white)
                        .padding(.horizontal, 5).padding(.vertical, 2)
                        .background(.black.opacity(0.7), in: RoundedRectangle(cornerRadius: 4)).padding(5)
                }
            }
            Text(file.name).font(.callout).lineLimit(2).multilineTextAlignment(.center)
                .truncationMode(.middle).frame(maxWidth: .infinity)
            Text(file.isFolder ? "Folder" : file.sizeText).font(.caption2).foregroundStyle(.secondary)
        }
        .padding(8)
        .background(.tint.opacity(selected ? 0.22 : 0), in: RoundedRectangle(cornerRadius: 9))
        .overlay(RoundedRectangle(cornerRadius: 9).stroke(.tint.opacity(selected ? 1 : 0), lineWidth: 1.5))
        .contentShape(Rectangle())
    }
}

/// Details of the selected file: preview, size, dates, video resolution and length.
struct InfoPanel: View {
    @EnvironmentObject var store: BrowserStore

    var body: some View {
        let sel = store.selected
        ScrollView {
            if sel.count == 1, let f = sel.first {
                VStack(alignment: .leading, spacing: 12) {
                    Thumb(store: store, file: f, iconSize: 80)
                        .frame(maxWidth: .infinity).frame(height: 140)
                        .background(f.thumb == nil ? Color.clear : Color.black.opacity(0.85))
                        .clipShape(RoundedRectangle(cornerRadius: 8))
                    Text(f.name).font(.headline).textSelection(.enabled).fixedSize(horizontal: false, vertical: true)
                    if !f.isFolder {
                        Button { store.play(f) } label: {
                            Label(f.isVideo ? "Play" : "Open", systemImage: f.isVideo ? "play.fill" : "arrow.up.forward.app")
                                .frame(maxWidth: .infinity)
                        }
                        .mainButton()
                    }
                    VStack(alignment: .leading, spacing: 7) {
                        row("Kind", f.kind)
                        if !f.isFolder { row("Size", f.sizeText) }
                        if let r = f.resolutionText { row("Resolution", r) }
                        if let d = f.durationText { row("Length", d) }
                        row("Modified", Fmt.date(f.modified))
                        row("Created", Fmt.date(f.created))
                        if let o = f.owner { row("Owner", o) }
                    }
                    HStack {
                        Button("Copy Link") { store.copyLink([f]) }
                        Button("Show in Finder") { store.revealInFinder(f) }
                    }
                    .controlSize(.small)
                }
                .padding(14)
            } else {
                VStack(spacing: 8) {
                    Image(systemName: "info.circle").font(.system(size: 30)).foregroundStyle(.tertiary)
                    Text(sel.isEmpty ? "Select a file to see its details." : store.statusText)
                        .foregroundStyle(.secondary).multilineTextAlignment(.center)
                }
                .frame(maxWidth: .infinity).padding(.top, 60).padding(.horizontal, 14)
            }
        }
        .surface(.background, plain: .background)
    }

    private func row(_ label: String, _ value: String) -> some View {
        HStack(alignment: .top) {
            Text(label).foregroundStyle(.secondary).frame(width: 78, alignment: .leading)
            Text(value).textSelection(.enabled).fixedSize(horizontal: false, vertical: true)
            Spacer(minLength: 0)
        }
        .font(.callout)
    }
}

struct StatusBar: View {
    @EnvironmentObject var store: BrowserStore

    var body: some View {
        HStack(spacing: 10) {
            if store.loading { ProgressView().controlSize(.small) }
            if let m = store.message {
                if store.messageIsError { Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange) }
                Text(m).lineLimit(1).truncationMode(.tail).foregroundStyle(store.messageIsError ? .primary : .secondary)
                    .help(m)
                if store.messageIsError {
                    Button { store.message = nil } label: { Image(systemName: "xmark.circle.fill") }
                        .buttonStyle(.borderless).foregroundStyle(.secondary)
                }
            } else {
                Text(store.statusText).foregroundStyle(.secondary)
            }
            Spacer()
            if !store.canWrite, store.account != nil {
                Label("Read-only", systemImage: "lock").foregroundStyle(.secondary)
                    .help("Choose “Allow organising files…” under Accounts & Settings to rename, move and delete here.")
            }
        }
        .font(.callout)
        .padding(.horizontal, 12).padding(.vertical, 5)
        .surface(.bars, plain: .bar)
    }
}

final class PromptModel: ObservableObject {
    @Published var text = ""
    @Published var replacement = ""
    @Published var path: [Crumb] = []
    @Published var folders: [DriveFile] = []
    @Published var loading = false
}

/// New folder, rename, rename many, and move to another folder.
struct PromptSheet: View {
    @EnvironmentObject var store: BrowserStore
    @Environment(\.dismiss) private var dismiss
    @StateObject private var m = PromptModel()
    let prompt: BrowserPrompt

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            switch prompt {
            case .newFolder:
                Text("New Folder").font(.headline)
                TextField("Name", text: $m.text).textFieldStyle(.roundedBorder).onSubmit(confirm)
                buttons("Create", disabled: m.text.trimmingCharacters(in: .whitespaces).isEmpty)
            case .rename(let f):
                Text("Rename “\(f.name)”").font(.headline).lineLimit(2)
                TextField("Name", text: $m.text).textFieldStyle(.roundedBorder).onSubmit(confirm)
                buttons("Rename", disabled: m.text.trimmingCharacters(in: .whitespaces).isEmpty || m.text == f.name)
            case .batchRename(let fs):
                Text("Rename \(fs.count) Items").font(.headline)
                Text("Replaces text in every selected name.").font(.callout).foregroundStyle(.secondary)
                TextField("Find", text: $m.text).textFieldStyle(.roundedBorder)
                TextField("Replace with (leave empty to remove)", text: $m.replacement).textFieldStyle(.roundedBorder)
                if let example = fs.first(where: { $0.name.localizedCaseInsensitiveContains(m.text) }), !m.text.isEmpty {
                    Text("Example: \(example.name.replacingOccurrences(of: m.text, with: m.replacement, options: .caseInsensitive))")
                        .font(.caption).foregroundStyle(.secondary).lineLimit(2)
                }
                buttons("Rename", disabled: m.text.isEmpty)
            case .moveTo(let fs):
                Text(fs.count == 1 ? "Move “\(fs[0].name)” to…" : "Move \(fs.count) Items to…").font(.headline).lineLimit(2)
                folderPicker
                buttons("Move Here", disabled: m.path.isEmpty)
            }
        }
        .padding(18)
        .frame(width: 440)
        .surface(.background)
        .themed()
        .onAppear(perform: start)
    }

    private func buttons(_ title: String, disabled: Bool) -> some View {
        HStack {
            Spacer()
            Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction)
            Button(title, action: confirm).keyboardShortcut(.defaultAction).mainButton().disabled(disabled)
        }
    }

    private var folderPicker: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 4) {
                Button { m.path.removeLast(); loadFolders() } label: { Image(systemName: "chevron.left") }
                    .buttonStyle(.borderless).disabled(m.path.isEmpty)
                Text(m.path.isEmpty ? "Choose a drive" : m.path.map(\.name).joined(separator: " › "))
                    .font(.callout).lineLimit(1).truncationMode(.head)
                Spacer()
                if m.loading { ProgressView().controlSize(.small) }
            }
            List {
                if m.path.isEmpty {
                    ForEach(store.mounts.filter { $0.account == store.account?.id || $0.account == nil }) { mt in
                        folderRow(mt.name, symbol: mt.symbol) { m.path = [Crumb(id: mt.driveID, name: mt.name)]; loadFolders() }
                    }
                } else {
                    if m.folders.isEmpty && !m.loading { Text("No folders inside").foregroundStyle(.secondary) }
                    ForEach(m.folders) { f in
                        folderRow(f.name, symbol: "folder.fill") {
                            m.path.append(Crumb(id: f.folderID, name: f.name))
                            loadFolders()
                        }
                    }
                }
            }
            .surface(.bars)
            .frame(height: 260)
            .clipShape(RoundedRectangle(cornerRadius: 7))
        }
    }

    private func folderRow(_ name: String, symbol: String, action: @escaping () -> Void) -> some View {
        HStack {
            Image(systemName: symbol).foregroundStyle(.tint).frame(width: 20)
            Text(name).lineLimit(1)
            Spacer()
            Image(systemName: "chevron.right").foregroundStyle(.tertiary)
        }
        .contentShape(Rectangle())
        .onTapGesture(perform: action)
    }

    private func loadFolders() {
        guard let id = m.path.last?.id, let api = store.api else { m.folders = []; return }
        m.loading = true
        m.folders = []
        Task { @MainActor in
            let got = (try? await api.subfolders(of: id)) ?? []
            if m.path.last?.id == id { m.folders = got; m.loading = false }
        }
    }

    private func start() {
        switch prompt {
        case .newFolder: m.text = "New Folder"
        case .rename(let f): m.text = f.name
        case .batchRename: break
        case .moveTo:
            // Start where the files are now, so a nearby folder is one click away.
            if store.isFolderView { m.path = store.location.crumbs; loadFolders() }
        }
    }

    private func confirm() {
        switch prompt {
        case .newFolder: store.newFolder(named: m.text)
        case .rename(let f): store.rename(f, to: m.text)
        case .batchRename(let fs): store.batchRename(fs, find: m.text, with: m.replacement)
        case .moveTo(let fs):
            guard let dest = m.path.last else { return }
            store.move(fs, into: dest.id, name: dest.name)
        }
        dismiss()
    }
}

/// Menu bar commands and their keyboard shortcuts.
struct BrowserCommands: Commands {
    @ObservedObject var store: BrowserStore

    var body: some Commands {
        CommandGroup(replacing: .newItem) {
            Button("New Folder…") { store.prompt = .newFolder }
                .keyboardShortcut("n", modifiers: [.command, .shift])
                .disabled(store.currentFolderID == nil || !store.canWrite)
            Divider()
            Button("Open") { store.openSelection() }.keyboardShortcut(.downArrow, modifiers: .command)
                .disabled(store.selection.isEmpty)
            Button("Rename…") {
                let s = store.selected
                if s.count == 1 { store.prompt = .rename(s[0]) } else if s.count > 1 { store.prompt = .batchRename(s) }
            }
            .keyboardShortcut("r", modifiers: [.command, .shift]).disabled(store.selection.isEmpty || !store.canWrite)
            Button("Move to…") { store.prompt = .moveTo(store.selected) }
                .keyboardShortcut("m", modifiers: [.command, .shift]).disabled(store.selection.isEmpty || !store.canWrite)
            Button("Get Info") { store.showInfo.toggle() }.keyboardShortcut("i")
            Divider()
            Button("Move to Trash") { store.trashSelection() }.keyboardShortcut(.delete, modifiers: .command)
                .disabled(store.selection.isEmpty || !store.canWrite || store.inTrash)
        }
        CommandGroup(replacing: .undoRedo) {
            Button(store.undoLabel.map { "Undo \($0)" } ?? "Undo") { store.undo() }
                .keyboardShortcut("z").disabled(store.undoLabel == nil)
        }
        CommandGroup(after: .pasteboard) {
            Divider()
            Button("Cut Files") { store.cutSelection() }.keyboardShortcut("x", modifiers: [.command, .shift])
                .disabled(store.selection.isEmpty || !store.isFolderView)
            Button("Move Files Here") { store.paste() }.keyboardShortcut("v", modifiers: [.command, .shift])
                .disabled(store.cut.isEmpty || store.currentFolderID == nil)
        }
        CommandMenu("Go") {
            Button("Back") { store.goBack() }.keyboardShortcut("[").disabled(!store.canGoBack)
            Button("Forward") { store.goForward() }.keyboardShortcut("]").disabled(!store.canGoForward)
            Button("Enclosing Folder") { store.goUp() }.keyboardShortcut(.upArrow, modifiers: .command)
            Divider()
            Button("Refresh") { store.refresh() }.keyboardShortcut("r")
            Divider()
            Button(store.grid ? "As List" : "As Thumbnails") { store.grid.toggle() }.keyboardShortcut("1", modifiers: .command)
        }
    }
}

/// Uploads under way, and those that didn't make it, across the top of the browser.
struct UploadBanner: View {
    @ObservedObject var uploads: Uploads

    var body: some View {
        if uploads.unfinished > 0 {
            HStack(spacing: 12) {
                Image(systemName: "arrow.up.circle").font(.title2).foregroundStyle(.tint)
                VStack(alignment: .leading, spacing: 5) {
                    HStack {
                        Text(uploads.totalFiles == 1 ? "Uploading “\(uploads.active[0].name)”" : "Uploading \(uploads.totalFiles) files")
                            .font(.headline).lineLimit(1).truncationMode(.middle)
                        Spacer()
                        Text(String(format: "%.0f%%", uploads.progress * 100)).font(.headline).monospacedDigit()
                    }
                    ProgressView(value: uploads.progress)
                    Text(detail).font(.callout).foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
                }
                Button("Stop") { uploads.cancelAll() }
                    .help("Stop uploading. Files that already arrived stay on Google Drive.")
            }
            .padding(.horizontal, 14).padding(.vertical, 10)
            .background(.tint.opacity(0.08))
            Divider()
        }
        if let f = uploads.failed.first {
            HStack {
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                Text((uploads.failed.count == 1 ? "“\(f.name)” wasn't uploaded: "
                      : "\(uploads.failed.count) uploads failed. “\(f.name)”: ") + (f.failure ?? ""))
                    .fixedSize(horizontal: false, vertical: true)
                Spacer()
                if !uploads.failed.allSatisfy(\.isFolder) { Button("Try Again") { uploads.retry() } }
                Button("Dismiss") { uploads.clearFailed() }
            }
            .controlSize(.small)
            .padding(.horizontal, 14).padding(.vertical, 8)
            .background(.orange.opacity(0.12))
            Divider()
        }
    }

    private var detail: String {
        var parts = ["\(Fmt.size(uploads.sentBytes)) of \(Fmt.size(uploads.totalBytes))"]
        if uploads.totalFiles > 1 {
            parts.append("\(uploads.unfinished) to go")
            if let now = uploads.active.first(where: { $0.state == .running }) { parts.append(now.name) }
        }
        return parts.joined(separator: " · ")
    }
}

/// A running unzip, shown across the top of the browser.
struct UnzipBanner: View {
    @ObservedObject var store: BrowserStore
    let job: UnzipJob

    var body: some View {
        HStack(spacing: 12) {
            Image(systemName: "doc.zipper").font(.title2).foregroundStyle(.tint)
            VStack(alignment: .leading, spacing: 5) {
                HStack {
                    Text("Unzipping “\(job.zip)”").font(.headline).lineLimit(1).truncationMode(.middle)
                    Spacer()
                    if job.state != "reading" {
                        Text(String(format: "%.0f%%", job.progress * 100)).font(.headline).monospacedDigit()
                    }
                }
                if job.state == "reading" {
                    ProgressView().progressViewStyle(.linear)
                    Text("Reading the zip's contents…").font(.callout).foregroundStyle(.secondary)
                } else {
                    ProgressView(value: job.progress)
                    Text(detail).font(.callout).foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
                }
            }
            Button("Stop") { store.cancelUnzip(job) }
                .help("Stop unzipping. Files already unpacked stay in the new folder.")
        }
        .padding(.horizontal, 14).padding(.vertical, 10)
        .background(.tint.opacity(0.08))
    }

    private var detail: String {
        var parts = ["\(Fmt.size(job.done)) of \(Fmt.size(job.total))"]
        let v = store.speed(job)
        if v > 0 { parts.append("\(Fmt.size(Int64(v)))/s") }
        if let left = store.timeLeft(job) { parts.append(left) }
        parts.append("file \(min(job.filesDone + 1, job.files)) of \(job.files)")
        if let c = job.current { parts.append((c as NSString).lastPathComponent) }
        return parts.joined(separator: " · ")
    }
}
