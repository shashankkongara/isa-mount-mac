import SwiftUI

/// Browse one Google account (My Drive, shared drives, "Shared with me"), or
/// search it by name, and add any folder or file to Finder.
final class BrowserModel: ObservableObject {
    @Published var path: [DriveItem] = []
    @Published var sharedDrives: [DriveItem] = []
    @Published var sharedWithMe: [DriveItem] = []
    @Published var children: [DriveItem] = []
    @Published var query = ""
    @Published var results: [DriveItem]?
    @Published var loading = false
    @Published var error: String?
    private var searchTask: Task<Void, Never>?

    @MainActor
    func open(_ item: DriveItem, api: DriveAPI?) {
        guard item.isFolder else { return }
        path.append(item)
        results = nil
        query = ""
        load(api)
    }

    @MainActor
    func back(api: DriveAPI?) { path.removeLast(); load(api) }

    @MainActor
    func load(_ api: DriveAPI?) {
        guard let api else { return }
        loading = true
        error = nil
        let current = path.last
        Task { @MainActor in
            defer { loading = false }
            do {
                if let current {
                    let kids = try await api.children(of: current.id)
                    if path.last == current { children = kids }
                } else {
                    async let drives = api.sharedDrives()
                    async let shared = api.sharedWithMe()
                    sharedDrives = try await drives
                    sharedWithMe = try await shared
                }
            } catch {
                self.error = error.localizedDescription
            }
        }
    }

    /// Searches as the user types, after a short pause.
    @MainActor
    func search(_ api: DriveAPI?) {
        searchTask?.cancel()
        let q = query.trimmingCharacters(in: .whitespaces)
        guard let api, !q.isEmpty else { results = nil; return }
        searchTask = Task { @MainActor in
            try? await Task.sleep(nanoseconds: 350_000_000)
            guard !Task.isCancelled else { return }
            loading = true
            defer { loading = false }
            do {
                let r = try await api.search(q)
                if !Task.isCancelled, query.trimmingCharacters(in: .whitespaces) == q { results = r; error = nil }
            } catch {
                if !Task.isCancelled { self.error = error.localizedDescription }
            }
        }
    }
}

struct BrowserSheet: View {
    @EnvironmentObject var state: AppState
    @Environment(\.dismiss) private var dismiss
    @StateObject private var m = BrowserModel()
    let account: Account

    private let myDrive = DriveItem(id: "root", name: "My Drive", kind: "my_drive")
    private var api: DriveAPI? { state.api(account) }

    var body: some View {
        VStack(spacing: 0) {
            VStack(spacing: 10) {
                HStack {
                    if !m.path.isEmpty && m.results == nil {
                        Button { m.back(api: api) } label: { Image(systemName: "chevron.left") }
                            .buttonStyle(.borderless)
                    }
                    VStack(alignment: .leading, spacing: 1) {
                        Text(m.results != nil ? "Search results" : (m.path.last?.name ?? "Choose from Google Drive"))
                            .font(.headline).lineLimit(1)
                        Text(account.email).font(.caption).foregroundStyle(.secondary).lineLimit(1)
                    }
                    Spacer()
                    if let current = m.path.last, m.results == nil {
                        addButton(current, title: "Add this folder")
                    }
                }
                HStack {
                    Image(systemName: "magnifyingglass").foregroundStyle(.secondary)
                    TextField("Search \(account.email)", text: $m.query)
                        .textFieldStyle(.plain)
                        .onChange(of: m.query) { _, _ in m.search(api) }
                    if !m.query.isEmpty {
                        Button { m.query = "" } label: { Image(systemName: "xmark.circle.fill") }
                            .buttonStyle(.borderless).foregroundStyle(.secondary)
                    }
                }
                .padding(7)
                .background(.quaternary.opacity(0.6), in: RoundedRectangle(cornerRadius: 7))
            }
            .padding()
            Divider()

            ZStack {
                List {
                    if let results = m.results {
                        if results.isEmpty && !m.loading {
                            Text("Nothing found for “\(m.query)”.").foregroundStyle(.secondary)
                        }
                        ForEach(results) { row($0) }
                    } else if m.path.isEmpty {
                        heading("My Drive")
                        row(myDrive)
                        heading("Shared drives")
                        if m.sharedDrives.isEmpty && !m.loading { Text("None").foregroundStyle(.secondary) }
                        ForEach(m.sharedDrives) { row($0) }
                        heading("Shared with me")
                        if m.sharedWithMe.isEmpty && !m.loading { Text("None").foregroundStyle(.secondary) }
                        ForEach(m.sharedWithMe) { row($0) }
                    } else {
                        if m.children.isEmpty && !m.loading {
                            Text("This folder is empty.").foregroundStyle(.secondary)
                        }
                        ForEach(m.children) { row($0) }
                    }
                }
                if m.loading { ProgressView() }
            }

            if let error = m.error {
                Text(error).foregroundStyle(.red).font(.callout).padding(.horizontal)
            }
            Divider()
            HStack {
                Text("Click a folder to open it. Click Add to show a folder or file in Finder.")
                    .font(.caption).foregroundStyle(.secondary)
                Spacer()
                Button("Done") { dismiss() }.keyboardShortcut(.defaultAction).mainButton()
            }
            .padding()
        }
        .frame(width: 560, height: 600)
        .surface(.background)
        .themed()
        .onAppear { m.load(api) }
    }

    // Not a section header: macOS puts its own gray behind those.
    private func heading(_ title: String) -> some View {
        Text(title).font(.subheadline.weight(.semibold)).foregroundStyle(.secondary)
            .padding(.top, 8).listRowSeparator(.hidden)
            .accessibilityAddTraits(.isHeader)
    }

    private func row(_ item: DriveItem) -> some View {
        HStack {
            Image(systemName: item.symbol).foregroundStyle(.tint).frame(width: 22)
            Text(item.name).lineLimit(1).truncationMode(.middle)
            Spacer()
            if let size = item.sizeText { Text(size).font(.caption).foregroundStyle(.secondary).monospacedDigit() }
            addButton(item, title: "Add")
            Image(systemName: "chevron.right").foregroundStyle(.tertiary).opacity(item.isFolder ? 1 : 0)
        }
        .contentShape(Rectangle())
        .onTapGesture { m.open(item, api: api) }
    }

    @ViewBuilder
    private func addButton(_ item: DriveItem, title: String) -> some View {
        if state.isAdded(item, account: account) {
            Label("Added", systemImage: "checkmark").foregroundStyle(.green).font(.callout)
        } else {
            Button(title) { state.add(item, account: account) }.controlSize(.small)
        }
    }
}
