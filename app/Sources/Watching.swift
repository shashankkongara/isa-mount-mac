import AppKit
import SwiftUI

/// A video that was opened from the window, to find it again.
struct Watched: Codable, Identifiable, Equatable {
    var account: String
    var file: String // Drive ID
    var name: String
    var size: Int64
    var place: [String] // Drive IDs: the picked item and the folders down to the file's
    var at: Date

    var id: String { account + "/" + file }
}

/// The videos opened last. Where in a video someone stopped is the player's business.
@MainActor
final class Watching: ObservableObject {
    static let shared = Watching()

    @Published private(set) var items: [Watched] = []
    private let store: UserDefaults
    private static let key = "browser.watched"

    init(store: UserDefaults = .standard) {
        self.store = store
        items = store.data(forKey: Self.key).flatMap { try? JSONDecoder().decode([Watched].self, from: $0) } ?? []
    }

    func note(_ w: Watched) {
        items.removeAll { $0.id == w.id }
        items.insert(w, at: 0)
        items = Array(items.prefix(40))
        save()
    }

    func forget(_ w: Watched) { items.removeAll { $0.id == w.id }; save() }
    func forgetAll() { items = []; save() }

    private func save() { store.set(try? JSONEncoder().encode(items), forKey: Self.key) }

    /// The video after this one in its folder, in Finder's order.
    static func next(after name: String, in files: [DriveFile]) -> DriveFile? {
        files.filter { $0.isVideo && !$0.isFolder && $0.name.localizedStandardCompare(name) == .orderedDescending }
            .min { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
    }
}

/// The page “Continue Watching”.
struct WatchingView: View {
    @ObservedObject var watching = Watching.shared
    @ObservedObject var store: BrowserStore

    var body: some View {
        VStack(spacing: 0) {
            if watching.items.isEmpty {
                VStack(spacing: 8) {
                    Image(systemName: "play.circle").font(.system(size: 34)).foregroundStyle(.tertiary)
                    Text("Videos you play from this window show up here.").foregroundStyle(.secondary)
                }
                .frame(maxHeight: .infinity)
            } else {
                List {
                    ForEach(watching.items) { w in
                        HStack(spacing: 10) {
                            Image(systemName: "film").foregroundStyle(.tint).frame(width: 22)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(w.name).lineLimit(1).truncationMode(.middle)
                                Text("Opened \(Fmt.date(w.at)) · \(Fmt.size(w.size))").font(.caption).foregroundStyle(.secondary)
                            }
                            Spacer(minLength: 12)
                            Button("Play") { store.play(w) }
                            Button("Next Episode") { store.playNext(after: w) }
                                .help("Play the video that comes after this one in its folder")
                            Button { watching.forget(w) } label: { Image(systemName: "xmark") }
                                .help("Take it off this list")
                        }
                        .controlSize(.small).buttonStyle(.bordered)
                        .padding(.vertical, 4)
                    }
                }
                .surface(.background)
            }
            StatusBar()
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .surface(.background)
        .navigationTitle("Continue Watching")
        .toolbar {
            Button("Clear List") { watching.forgetAll() }.disabled(watching.items.isEmpty)
        }
    }
}
