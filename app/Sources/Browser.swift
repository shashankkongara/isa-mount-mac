import SwiftUI

/// Browse My Drive, shared drives and "Shared with me", and add any of them
/// (or any folder inside them) to Finder.
final class BrowserModel: ObservableObject {
    @Published var path: [DriveItem] = []
    @Published var sharedDrives: [DriveItem] = []
    @Published var sharedWithMe: [DriveItem] = []
    @Published var children: [DriveItem] = []
    @Published var loading = false
    @Published var error: String?

    @MainActor
    func open(_ item: DriveItem, api: DriveAPI?) { path.append(item); load(api) }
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
                    let kids = try await api.childFolders(of: current.id)
                    if path.last == current { children = kids }
                } else {
                    async let drives = api.sharedDrives()
                    async let shared = api.sharedWithMeFolders()
                    sharedDrives = try await drives
                    sharedWithMe = try await shared
                }
            } catch {
                self.error = error.localizedDescription
            }
        }
    }
}

struct BrowserSheet: View {
    @EnvironmentObject var state: AppState
    @Environment(\.dismiss) private var dismiss
    @StateObject private var m = BrowserModel()

    private let myDrive = DriveItem(id: "root", name: "My Drive", kind: "my_drive")

    var body: some View {
        VStack(spacing: 0) {
            HStack {
                if !m.path.isEmpty {
                    Button { m.back(api: state.api()) } label: { Image(systemName: "chevron.left") }
                        .buttonStyle(.borderless)
                }
                Text(m.path.last?.name ?? "Choose from Google Drive").font(.headline).lineLimit(1)
                Spacer()
                if let current = m.path.last {
                    addButton(current, title: "Add this folder")
                }
            }
            .padding()
            Divider()

            ZStack {
                List {
                    if m.path.isEmpty {
                        Section("My Drive") { row(myDrive) }
                        Section("Shared drives") {
                            if m.sharedDrives.isEmpty && !m.loading { Text("None").foregroundStyle(.secondary) }
                            ForEach(m.sharedDrives) { row($0) }
                        }
                        Section("Shared with me") {
                            if m.sharedWithMe.isEmpty && !m.loading { Text("None").foregroundStyle(.secondary) }
                            ForEach(m.sharedWithMe) { row($0) }
                        }
                    } else {
                        if m.children.isEmpty && !m.loading {
                            Text("No folders inside. Use “Add this folder” to show its files.")
                                .foregroundStyle(.secondary)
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
                Text("Click a name to open it. Click Add to show it in Finder.")
                    .font(.caption).foregroundStyle(.secondary)
                Spacer()
                Button("Done") { dismiss() }.keyboardShortcut(.defaultAction)
            }
            .padding()
        }
        .frame(width: 520, height: 560)
        .onAppear { m.load(state.api()) }
    }

    private func row(_ item: DriveItem) -> some View {
        HStack {
            Image(systemName: item.asMount.symbol).foregroundStyle(.tint).frame(width: 22)
            Text(item.name).lineLimit(1)
            Spacer()
            addButton(item, title: "Add")
            Image(systemName: "chevron.right").foregroundStyle(.tertiary)
        }
        .contentShape(Rectangle())
        .onTapGesture { m.open(item, api: state.api()) }
    }

    @ViewBuilder
    private func addButton(_ item: DriveItem, title: String) -> some View {
        if state.isMounted(item.id) {
            Label("Added", systemImage: "checkmark").foregroundStyle(.green).font(.callout)
        } else {
            Button(title) { state.add(item) }.controlSize(.small)
        }
    }

}
