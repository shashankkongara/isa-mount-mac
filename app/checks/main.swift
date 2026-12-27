// Checks the app's own logic (uploads, undo, accounts, opening files) against a
// stand-in for Google Drive and a drive that is really mounted. See try.sh.
import AppKit
import SwiftUI

setvbuf(stdout, nil, _IONBF, 0)
var failures = 0

func expect(_ ok: Bool, _ what: String, line: Int = #line) {
    print(ok ? "  ok    \(what)" : "  FAIL  \(what) (line \(line))")
    if !ok { failures += 1 }
}

func until(_ seconds: Double = 15, _ done: () async -> Bool) async -> Bool {
    let end = Date().addingTimeInterval(seconds)
    while Date() < end {
        if await done() { return true }
        try? await Task.sleep(nanoseconds: 100_000_000)
    }
    return await done()
}

/// Waits until something is so on the stand-in's side.
func eventually<T: Equatable>(_ wanted: T, within seconds: Double = 15, _ look: () async throws -> T) async -> Bool {
    await until(seconds) { (try? await look()) == wanted }
}

final class PictureWindow: NSWindow {
    override var canBecomeKey: Bool { true } // or everything in one without a title bar looks inactive
}

/// Saves a view the way it looks on screen, into the folder in PICTURES. Without a
/// title bar it can be taller than the screen.
@MainActor
func picture(_ name: String, _ view: some View, width: CGFloat, height: CGFloat? = nil, titleBar: Bool = true) async {
    guard let dir = ProcessInfo.processInfo.environment["PICTURES"] else { return }
    let host = NSHostingView(rootView: view)
    let window = PictureWindow(contentRect: NSRect(x: 60, y: 60, width: width, height: height ?? host.fittingSize.height),
                               styleMask: height == nil || !titleBar ? [.borderless] : [.titled, .closable, .resizable, .fullSizeContentView],
                               backing: .buffered, defer: false)
    window.isReleasedWhenClosed = false
    window.contentView = host
    NSApp.activate(ignoringOtherApps: true)
    window.makeKeyAndOrderFront(nil)
    try? await Task.sleep(nanoseconds: 1_500_000_000)
    Engine.run("/usr/sbin/screencapture", ["-x", "-o", "-l", String(window.windowNumber), "\(dir)/\(name).png"])
    window.close()
}

/// Makes the stand-in refuse the next requests.
func trouble(_ path: String, _ code: Int, _ times: Int) async {
    _ = try? await URLSession.shared.data(from: URL(string: "\(Google.api)/trouble?path=\(path)&code=\(code)&times=\(times)")!)
}

@MainActor
func run() async {
    let state = AppState()
    let store = BrowserStore()
    let anna = state.accounts[0], ben = state.accounts[1]
    let api = state.api(anna)!, bens = state.api(ben)!
    let films = state.config.mounts[0]

    print("Drive")
    expect(await until { state.mounted && state.status?.state == "mounted" }, "the drive is mounted")
    expect(state.stateText == "Mounted" && !state.authProblem, "the app says so: \(state.stateText)")
    expect(state.status?.version == AppState.version, "engine and app have the same version (\(state.status?.version ?? "none"), \(AppState.version))")

    print("Requests")
    await trouble("/files", 503, 2)
    expect((try? await api.contents(of: "root").count) == 3, "a listing survives two server errors")
    await trouble("/files", 429, 1)
    expect((try? await api.contents(of: "films").count) == 8, "and a rate limit")
    do {
        _ = try await api.file("nothing")
        expect(false, "a missing file is an error")
    } catch { expect(error.localizedDescription.contains("no longer on Google Drive"), "a missing file says so: \(error.localizedDescription)") }

    print("Browsing")
    store.attach(state)
    expect(await until { store.location.place == .folder(films.id) && store.rows.count == 3 && !store.loading }, "My Drive shows its 3 items")
    store.enter(store.rows.first { $0.id == "films" }!)
    expect(await until { store.rows.count == 8 && !store.loading }, "Films shows 8 files")

    print("Opening the right file")
    for (id, size) in [("film0", 40 << 20), ("film1", 80 << 20 + 1), ("film2", 120 << 20 + 2)] {
        let url = await store.localURL(for: store.file(id)!)
        let got = url.flatMap { (try? FileManager.default.attributesOfItem(atPath: $0.path))?[.size] as? Int }
        expect(got == size, "\(id) is \(url?.lastPathComponent ?? "not found") with \(got ?? 0) bytes")
    }

    let shell = MainWindow().environmentObject(state).environmentObject(store)
    store.selection = ["film3"]
    await picture("films", shell, width: 1120, height: 700)
    await picture("menu", MenuPanel().environmentObject(state).environmentObject(store), width: 320)
    store.go(.settings)
    await picture("settings", shell, width: 1120, height: 900)
    store.goBack()
    expect(await until { store.rows.count == 8 && !store.loading }, "Back from the settings shows Films again")

    print("Looks")
    let looks = UserDefaults(suiteName: "isa-mount-checks")!
    looks.removePersistentDomain(forName: "isa-mount-checks")
    let themes = Themes(store: looks)
    for t in Theme.all {
        guard let c = t.colors else { continue }
        expect(c.readable == c && RGB.white.contrast(with: c.button) >= 3.6, "\(t.name): text and icons are easy to see")
    }
    themes.choose(Theme.all[3], whileLight: true)
    themes.set(.background, to: .white)
    themes.set(.accent, to: .black)
    let picked = themes.colors(of: themes.theme)!
    expect(Palette.grayText(on: picked.background).contrast(with: picked.background) >= 4.5, "white as background becomes \(picked.background.hex)")
    expect(picked.accent.contrast(with: picked.bars) >= 3, "black as accent becomes \(picked.accent.hex)")
    let again = Themes(store: looks)
    expect(again.mode == .dark && again.themeID == "ocean" && again.own == themes.own, "the choice and the colors are remembered")
    themes.reset()
    expect(themes.colors(of: themes.theme) == themes.theme.colors && !themes.isChanged(themes.theme), "Reset brings the theme's own colors back")
    looks.removePersistentDomain(forName: "isa-mount-checks")
    store.selection = ["film3"]
    let rows = store.rows
    for t in Theme.all {
        Themes.shared.choose(t, whileLight: true)
        await picture("dark \(t.id)", shell, width: 1120, height: 560)
    }
    Themes.shared.choose(Theme.all[0])
    store.go(.settings)
    await picture("dark settings", shell, width: 1120, height: 700)
    // At the smallest window size, where a long line has the least room.
    for look in [Themes.Mode.light, .dark] {
        Themes.shared.mode = look
        await picture("\(look) small window", shell, width: 900, height: 560)
        for open in [false, true] {
            let model = ManageModel()
            (model.showTip, model.showAdvanced) = (open, open)
            await picture("\(look) settings \(open ? "open" : "closed")", ManageView(model: model).themed().environmentObject(state).environmentObject(store),
                          width: 680, height: 1250, titleBar: false)
        }
        await picture("\(look) step 1", FuseStep().environmentObject(state).frame(width: 900, height: 560).surface(.background).themed(), width: 900, height: 560)
        await picture("\(look) step 2", SignInStep().environmentObject(state).frame(width: 900, height: 560).surface(.background).themed(), width: 900, height: 560)
        await picture("\(look) browse", BrowserSheet(account: anna).environmentObject(state), width: 560)
        await picture("\(look) rename", PromptSheet(prompt: .rename(rows[0])).environmentObject(state).environmentObject(store), width: 440)
        await picture("\(look) rename many", PromptSheet(prompt: .batchRename(rows)).environmentObject(state).environmentObject(store), width: 440)
    }
    await picture("dark menu", MenuPanel().environmentObject(state).environmentObject(store), width: 320)
    store.goBack()
    expect(await until { store.rows.count == 8 && !store.loading }, "back in Films")
    store.selection = ["film3"]
    store.showInfo = true
    store.grid = true
    await picture("dark thumbnails", shell, width: 1120, height: 700)
    await picture("dark sheet", PromptSheet(prompt: .moveTo(store.selected)).environmentObject(state).environmentObject(store), width: 440, height: 400)
    store.showInfo = false
    store.grid = false

    print("Changes and undo")
    let two = store.rows.filter { ["film3", "film4"].contains($0.id) }
    store.batchRename(two, find: ".mkv", with: " HD.mkv")
    expect(await until { store.undoLabel == "Rename of 2 Items" }, "two files are renamed in one step: \(store.undoLabel ?? "-")")
    store.go(.recent(ben.id)) // undo must still work on Anna's files
    expect(await until { store.rows.contains { $0.id == "clip" } }, "Ben's recent files are on screen")
    store.undo()
    let names = await eventually(["Paprika (2006).mkv", "Playtime (1967).mkv"]) { [try await api.file("film3").name, try await api.file("film4").name] }
    expect(names, "undo from another account's page gives both their old names")
    expect(store.undoLabel == nil, "and there is nothing left to undo")

    store.go(.folder(films.id))
    expect(await until { store.rows.contains { $0.id == "seen" } && !store.loading }, "back in My Drive")
    store.enter(store.file("films")!)
    expect(await until { store.rows.count == 8 && !store.loading }, "and in Films")
    store.move([store.file("film5")!], into: "seen", name: "Seen")
    expect(await eventually(["seen"]) { try await api.file("film5").parents }, "a film moves")
    expect(await until { store.undoLabel == "Move" }, "and that can be undone")
    await trouble("/files/film5", 403, 1)
    store.undo()
    expect(await until { store.messageIsError && !store.loading } && store.message != nil,
           "an undo that fails says so, also after the reload: \(store.message ?? "-")")
    expect(store.undoLabel == "Move", "and can be tried again")
    store.undo()
    expect(await eventually(["films"]) { try await api.file("film5").parents }, "which puts the film back")
    store.move(ids: ["film5"], into: state.config.mounts[1])
    expect(store.message?.contains("another Google account") == true, "dragging to another account explains itself: \(store.message ?? "-")")

    print("Copy and paste")
    expect(await until { store.rows.count == 8 && !store.loading }, "the window has caught up")
    store.copy([store.file("film0")!])
    let board = NSPasteboard.general
    expect(await until { store.message?.hasPrefix("Copied") == true }, "Copy says so: \(store.message ?? "-")")
    let onBoard = (board.readObjects(forClasses: [NSURL.self], options: nil) as? [URL])?.first
    let bytes = onBoard.flatMap { (try? FileManager.default.attributesOfItem(atPath: $0.path))?[.size] as? Int }
    expect(bytes == 40 << 20, "Finder can paste the film: \(onBoard?.lastPathComponent ?? "nothing")")
    store.goUp()
    expect(await until { store.rows.contains { $0.id == "seen" } && !store.loading }, "in My Drive")
    store.enter(store.file("seen")!)
    expect(await until { store.rows.isEmpty && !store.loading && store.currentFolderID == "seen" }, "in the empty folder")
    store.pasteFiles()
    expect(await eventually(1) { try await api.contents(of: "seen").count }, "pasting there makes a copy")
    expect((try? await api.contents(of: "films").count) == 8, "and the film stays where it was")
    store.undo()
    expect(await eventually(0) { try await api.contents(of: "seen").count }, "undo takes the copy away")
    store.goBack()
    store.goBack()
    expect(await until { store.rows.count == 8 && !store.loading }, "back in Films")

    print("Uploads")
    let dir = FileManager.default.temporaryDirectory.appendingPathComponent("isa-mount-checks-\(getpid())")
    let season = dir.appendingPathComponent("Season 1")
    try! FileManager.default.createDirectory(at: season.appendingPathComponent("Extras"), withIntermediateDirectories: true)
    var big = Data(count: 40 << 20)
    big.withUnsafeMutableBytes { arc4random_buf($0.baseAddress!, $0.count) }
    try! big.write(to: dir.appendingPathComponent("big.bin"))
    try! Data().write(to: dir.appendingPathComponent("empty.txt"))
    for n in 1...4 { try! Data("episode \(n)".utf8).write(to: season.appendingPathComponent("E0\(n).txt")) }
    try! Data("extra".utf8).write(to: season.appendingPathComponent("Extras/making of.txt"))
    try! Data("junk".utf8).write(to: season.appendingPathComponent(".DS_Store"))
    let up = Uploads.shared

    await trouble("session", 503, 2) // twice only half of a piece arrives
    store.upload([dir.appendingPathComponent("big.bin"), dir.appendingPathComponent("empty.txt"), season])
    let all = await eventually(11, within: 60) { try await api.contents(of: "films").count }
    expect(all, "a big file, an empty one and a folder go up")
    expect(await until(60) { up.items.allSatisfy { $0.failure != nil } }, "and the queue is empty again")
    expect(up.failed.isEmpty, "none failed: \(up.failed.compactMap(\.failure))")
    let there = (try? await api.contents(of: "films")) ?? []
    if let s = there.first(where: { $0.name == "Season 1" }) {
        let inside = (try? await api.contents(of: s.id)) ?? []
        expect(inside.map(\.name).sorted() == ["E01.txt", "E02.txt", "E03.txt", "E04.txt", "Extras"], "the folder is complete: \(inside.map(\.name).sorted())")
    } else { expect(false, "the folder is there") }
    if let b = there.first(where: { $0.name == "big.bin" }) {
        expect(await until { store.file(b.id) != nil }, "the upload shows up in the window")
        let url = await store.localURL(for: b)
        expect(url.flatMap { try? Data(contentsOf: $0) } == big, "and reads back the same through the mounted drive")
    } else { expect(false, "big.bin is there") }

    print("Pause and the speed limit")
    let start = (try? await api.contents(of: "films").count) ?? 0
    state.setLimit(5)
    store.upload([dir.appendingPathComponent("big.bin")])
    expect(await until { up.sentBytes > 4 << 20 }, "40 MB start going up at 5 MB/s")
    up.pause()
    try? await Task.sleep(nanoseconds: 1_500_000_000)
    let held = up.sentBytes
    try? await Task.sleep(nanoseconds: 1_500_000_000)
    expect(up.sentBytes == held && held < 40 << 20, "Pause holds it at \(held >> 20) MB")
    expect(await until { Transfers.shared.rows.contains { $0.state == .paused } }, "and the list of transfers shows it")
    store.go(.transfers)
    await picture("transfers", shell, width: 1120, height: 560)
    store.goBack()
    state.setLimit(0)
    up.resume()
    expect(await eventually(start + 1) { try await api.contents(of: "films").count }, "Resume sends the rest")
    expect(await until { up.items.isEmpty }, "and it is done")

    print("Keep on this Mac")
    expect(await until { store.rows.count >= 8 && !store.loading }, "in Films")
    let keeps = Keeps.shared
    store.keep([store.file("film1")!])
    expect(await until(60) { keeps.items.first?.done == true }, "a film is downloaded: \(keeps.items.first?.state ?? store.message ?? "-")")
    let copy = keeps.copy(of: store.file("film1")!, account: anna.id)
    let original = await store.localURL(for: store.file("film1")!)
    expect(copy != nil && original != nil && FileManager.default.contentsEqual(atPath: copy!.path, andPath: original!.path), "and is the same as on Drive")
    store.go(.kept)
    await picture("on this mac", shell, width: 1120, height: 560)
    keeps.update(nil)
    expect(keeps.items.first?.done == true, "the list is there without the engine too")
    keeps.remove(keeps.items[0])
    expect(await until { keeps.items.isEmpty && copy.map { !FileManager.default.fileExists(atPath: $0.path) } ?? false }, "Remove deletes the copy")
    store.goBack()
    expect(await until { store.file("film1") != nil && !store.loading }, "back in Films")

    print("Continue watching")
    let names7 = ["Show E10.mkv", "Show E9.mkv", "Show E11.mkv", "notes.txt"].map { DriveFile(id: $0, name: $0, mime: "") }
    expect(Watching.next(after: "Show E9.mkv", in: names7)?.name == "Show E10.mkv", "episode 10 comes after 9")
    expect(Watching.next(after: "Show E11.mkv", in: names7) == nil, "and nothing after the last")

    print("Storage")
    typealias Entry = StorageReport.Entry
    let report = StorageReport(root: "r", [
        Entry(id: "a", name: "A", isFolder: true, size: 0, parent: "r", md5: nil),
        Entry(id: "b", name: "B", isFolder: true, size: 0, parent: "a", md5: nil),
        Entry(id: "1", name: "one", isFolder: false, size: 70, parent: "b", md5: "x"),
        Entry(id: "2", name: "two", isFolder: false, size: 70, parent: "r", md5: "x"),
        Entry(id: "3", name: "three", isFolder: false, size: 90, parent: "a", md5: "y"),
    ])
    expect(report.total == 230 && report.inside("r").map(\.id) == ["a", "2"] && report.sizes["a"] == 160, "folders count what is below them")
    expect(report.biggest.map(\.id) == ["3", "1", "2"] || report.biggest.map(\.id) == ["3", "2", "1"], "the biggest file is first")
    expect(report.twins.map { Set($0.map(\.id)) } == [["1", "2"]] && report.wasted == 70, "the same content is found twice")
    expect(report.path(to: report.entries["1"]!)?.map(\.id) == ["a", "b"], "and where it is")

    print("Copy to another account, and a zip")
    store.copy([store.file("film0")!])
    expect(await until { store.message?.hasPrefix("Copied") == true }, "copied")
    store.zip([store.file("film0")!])
    expect(await eventually(true, within: 60) { try await api.contents(of: "films").contains { $0.name.hasSuffix(".zip") && $0.size > 40 << 20 } }, "a zip is made next to the film")

    print("Auto-upload")
    let auto = AutoUpload(store: UserDefaults(suiteName: "isa-mount-checks")!)
    auto.api = { $0 == anna.id ? api : nil }
    let inbox = dir.appendingPathComponent("Inbox")
    try! FileManager.default.createDirectory(at: inbox.appendingPathComponent("Sub"), withIntermediateDirectories: true)
    try! Data("old".utf8).write(to: inbox.appendingPathComponent("old.txt"))
    auto.add(inbox, account: anna.id, driveID: "seen", driveName: "Seen")
    try! Data("new".utf8).write(to: inbox.appendingPathComponent("new.txt"))
    try! Data("deep".utf8).write(to: inbox.appendingPathComponent("Sub/deep.txt"))
    await auto.look()
    await auto.look()
    expect(await eventually(["Sub", "new.txt"]) { try await api.contents(of: "seen").map(\.name).sorted() }, "new files go up, the old one doesn't")
    expect(await until { up.items.isEmpty }, "and the queue is empty")
    await auto.look()
    await auto.look()
    expect(up.items.isEmpty && auto.problems.isEmpty, "each goes up once")
    UserDefaults(suiteName: "isa-mount-checks")!.removePersistentDomain(forName: "isa-mount-checks")
    store.go(.settings)
    store.goBack()
    expect(await until { store.file("film1") != nil && !store.loading }, "back in Films")

    print("Dragging out")
    var provider = store.dragged(store.file("film1")!)
    expect(await until {
        provider = store.dragged(store.file("film1")!)
        return provider.hasItemConformingToTypeIdentifier("public.file-url")
    }, "a drag carries the file: \(provider.registeredTypeIdentifiers)")
    expect(provider.canLoadObject(ofClass: NSString.self), "and its ID, for a move inside the window")

    await trouble("/upload", 403, 1)
    store.upload([dir.appendingPathComponent("empty.txt")])
    expect(await until { up.failed.count == 1 }, "a refused upload is listed: \(up.failed.first?.failure ?? "-")")
    up.retry()
    expect(await until { up.items.isEmpty }, "and goes up on the second try")
    let before = (try? await api.contents(of: "films").count) ?? 0
    try! Data(count: 1 << 30).write(to: dir.appendingPathComponent("huge.bin"))
    await trouble("slow", 1000, 200) // or a fast Mac is done before Stop is pressed
    store.upload([dir.appendingPathComponent("huge.bin")])
    expect(await until { up.progress > 0.02 }, "a 1 GB upload starts")
    await picture("uploading", shell, width: 1120, height: 700)
    up.cancelAll()
    expect(await until { up.items.isEmpty }, "Stop ends it")
    expect((try? await api.contents(of: "films").count) == before, "and leaves nothing on Drive")
    store.upload([dir.appendingPathComponent("big.bin")])
    expect(await until { up.progress == 1 }, "another is sent to the last byte, but not confirmed")
    up.cancelAll()
    expect(await until { up.items.isEmpty }, "Stop ends that one too")
    expect((try? await api.contents(of: "films").count) == before, "and it doesn't stay on Drive")
    try? FileManager.default.removeItem(at: dir)

    print("Settings while a film is open")
    let film = await store.localURL(for: store.file("film0")!)!
    let player = try! FileHandle(forReadingFrom: film)
    _ = try! player.read(upToCount: 1 << 20)
    expect(await until { state.status?.playing.isEmpty == false }, "the engine sees the open file")
    state.add(DriveItem(id: "seen", name: "Seen", kind: "folder"), account: anna)
    expect(await until { state.waitingFor != nil }, "a change waits: \(state.waitingFor ?? "-")")
    await picture("waiting", shell, width: 1120, height: 700)
    try! player.seek(toOffset: 20 << 20)
    expect((try? player.read(upToCount: 1 << 20))?.count == 1 << 20, "the film plays on")
    try! player.close()
    expect(await until(60) { state.waitingFor == nil && state.busy == nil && FileManager.default.fileExists(atPath: Paths.mount.path + "/Seen") },
           "and is applied once the film is closed")
    expect(await until { state.mounted }, "the drive is back")
    expect((try? await bens.contents(of: "root").count) == 1, "Ben's drive is untouched")

    print(failures == 0 ? "All good." : "\(failures) failed.")
    exit(failures == 0 ? 0 : 1)
}

// The stores use AppKit and the main thread, so there has to be an app around them.
MainActor.assumeIsolated {
    let app = NSApplication.shared
    app.setActivationPolicy(.accessory)
    Task { await run() }
    app.run()
}
