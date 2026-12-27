import SwiftUI

/// Someone who can open a file, as Google lists them.
struct Access: Identifiable, Equatable {
    let id: String
    let type: String // user, group, domain, anyone
    let role: String // owner, organizer, fileOrganizer, writer, commenter, reader
    let who: String
    let inherited: Bool // from the shared drive or a folder above

    var roleText: String {
        switch role {
        case "owner": return "Owner"
        case "organizer": return "Manager"
        case "fileOrganizer": return "Content manager"
        case "writer": return "Can edit"
        case "commenter": return "Can comment"
        default: return "Can view"
        }
    }

    init?(_ p: [String: Any]) {
        guard let id = p["id"] as? String, let type = p["type"] as? String, let role = p["role"] as? String else { return nil }
        (self.id, self.type, self.role) = (id, type, role)
        who = (p["emailAddress"] as? String) ?? (p["displayName"] as? String) ?? (p["domain"] as? String) ?? type
        let details = (p["permissionDetails"] as? [[String: Any]]) ?? []
        inherited = !details.isEmpty && details.allSatisfy { ($0["inherited"] as? Bool) == true }
    }
}

extension DriveAPI {
    func access(to id: String) async throws -> [Access] {
        var out: [Access] = []
        var query = ["fields": "nextPageToken,permissions(id,type,role,emailAddress,displayName,domain,permissionDetails)",
                     "pageSize": "100", "supportsAllDrives": "true"]
        while true {
            let r = try await call("GET", "files/\(id)/permissions", query)
            out += ((r["permissions"] as? [[String: Any]]) ?? []).compactMap(Access.init)
            guard let next = r["nextPageToken"] as? String, !next.isEmpty else { return out }
            query["pageToken"] = next
        }
    }

    /// Gives one person access. Google sends them an email when `notify` is on.
    func share(_ id: String, with email: String, role: String, notify: Bool) async throws {
        try await call("POST", "files/\(id)/permissions",
                       ["supportsAllDrives": "true", "sendNotificationEmail": notify ? "true" : "false"],
                       body: ["type": "user", "role": role, "emailAddress": email])
    }

    /// Lets anyone who has the link in.
    func shareLink(_ id: String, role: String) async throws {
        try await call("POST", "files/\(id)/permissions", ["supportsAllDrives": "true"],
                       body: ["type": "anyone", "role": role, "allowFileDiscovery": false])
    }

    func setRole(_ role: String, of access: String, on id: String) async throws {
        try await call("PATCH", "files/\(id)/permissions/\(access)", ["supportsAllDrives": "true"], body: ["role": role])
    }

    func unshare(_ id: String, access: String) async throws {
        try await call("DELETE", "files/\(id)/permissions/\(access)", ["supportsAllDrives": "true"])
    }
}

@MainActor
final class SharingModel: ObservableObject {
    @Published var people: [Access] = []
    @Published var email = ""
    @Published var role = "reader"
    @Published var notify = true
    @Published var busy = true
    @Published var problem: String?
    @Published var note: String?

    var link: Access? { people.first { $0.type == "anyone" } }
    var emailLooksRight: Bool {
        email.trimmingCharacters(in: .whitespaces).range(of: #"^[^@\s]+@[^@\s]+\.[^@\s]+$"#, options: .regularExpression) != nil
    }

    /// Does something to the file's sharing, then shows what Google has now.
    func run(_ f: DriveFile, _ api: DriveAPI?, _ done: String? = nil, _ change: ((DriveAPI) async throws -> Void)? = nil) {
        guard let api else { problem = "Sign in to see this."; busy = false; return }
        busy = true
        problem = nil
        note = nil
        Task {
            do {
                try await change?(api)
                note = done
            } catch { problem = error.localizedDescription }
            do { people = try await api.access(to: f.id) } catch { problem = problem ?? error.localizedDescription }
            busy = false
        }
    }
}

/// Who can open a file or folder, and letting someone in.
struct SharingPanel: View {
    let file: DriveFile
    let store: BrowserStore
    let close: () -> Void
    @StateObject private var m = SharingModel()

    init(file: DriveFile, store: BrowserStore, close: @escaping () -> Void) {
        self.file = file
        self.store = store
        self.close = close
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Share “\(file.name)”").font(.headline).lineLimit(2)

            VStack(alignment: .leading, spacing: 8) {
                HStack {
                    TextField("Email address", text: $m.email).textFieldStyle(.roundedBorder).onSubmit(add)
                    rolePicker(selection: $m.role)
                    Button("Share", action: add).disabled(!m.emailLooksRight || m.busy)
                }
                Toggle("Send them an email from Google", isOn: $m.notify)
            }
            Divider()
            HStack {
                Text("Anyone with the link")
                Spacer()
                Picker("Anyone with the link", selection: Binding(get: { m.link?.role ?? "" }, set: setLink)) {
                    Text("No access").tag("")
                    Text("Can view").tag("reader")
                    Text("Can edit").tag("writer")
                    if m.link?.role == "commenter" { Text("Can comment").tag("commenter") }
                }
                .labelsHidden().fixedSize().disabled(m.busy)
                Button("Copy Link") { store.copyLink([file]); m.note = "Link copied." }
            }
            Divider()
            ScrollView {
                VStack(alignment: .leading, spacing: 9) {
                    ForEach(m.people.filter { $0.type != "anyone" }) { p in
                        HStack {
                            Image(systemName: p.type == "user" ? "person.crop.circle" : "person.2.circle").foregroundStyle(.secondary)
                            Text(p.who).lineLimit(1).truncationMode(.middle)
                            Spacer()
                            Text(p.roleText).foregroundStyle(.secondary).fixedSize()
                            if p.role != "owner", !p.inherited {
                                Button { m.run(file, store.api, "Removed.") { try await $0.unshare(file.id, access: p.id) } } label: {
                                    Image(systemName: "minus.circle")
                                }
                                .buttonStyle(.borderless).help("Take their access away").disabled(m.busy)
                            }
                        }
                    }
                }
            }
            .frame(height: 130)
            HStack {
                if m.busy { ProgressView().controlSize(.small) }
                if let p = m.problem {
                    Text(p).foregroundStyle(.orange).fixedSize(horizontal: false, vertical: true)
                } else if let n = m.note { Text(n).foregroundStyle(.secondary) }
                Spacer()
                Button("Done", action: close).keyboardShortcut(.cancelAction)
            }
            .font(.callout)
        }
        .onAppear { m.run(file, store.api) }
    }

    private func rolePicker(selection: Binding<String>) -> some View {
        Picker("Access", selection: selection) {
            Text("Can view").tag("reader")
            Text("Can comment").tag("commenter")
            Text("Can edit").tag("writer")
        }
        .labelsHidden().fixedSize()
    }

    private func add() {
        guard m.emailLooksRight, !m.busy else { return }
        let (email, role, notify) = (m.email.trimmingCharacters(in: .whitespaces), m.role, m.notify)
        m.run(file, store.api, "Shared with \(email).") {
            try await $0.share(file.id, with: email, role: role, notify: notify)
        }
        m.email = ""
    }

    private func setLink(_ role: String) {
        let now = m.link
        guard role != (now?.role ?? "") else { return }
        m.run(file, store.api, role.isEmpty ? "The link no longer opens for everyone." : "Anyone with the link can open it.") { api in
            if role.isEmpty, let now {
                try await api.unshare(file.id, access: now.id)
            } else if let now {
                try await api.setRole(role, of: now.id, on: file.id)
            } else {
                try await api.shareLink(file.id, role: role)
            }
        }
    }
}
