import AppKit
import SwiftUI

#if !CHECKS // app/checks builds these files into a program of its own
@main
#endif
struct ISAMountApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    @StateObject private var state = AppState()
    @StateObject private var browser = BrowserStore()

    var body: some Scene {
        MenuBarExtra {
            MenuPanel().environmentObject(state).environmentObject(browser)
        } label: {
            MenuIcon(state: state)
        }
        .menuBarExtraStyle(.window)

        Window("ISA Mount", id: "main") {
            MainWindow().environmentObject(state).environmentObject(browser)
        }
        .windowResizability(.contentMinSize)
        .defaultSize(width: 1120, height: 700)
        .commands { BrowserCommands(store: browser) }
        .defaultLaunchBehavior(state.needsSetup ? .presented : .suppressed)
    }
}

/// The menu bar icon. It is always on screen, so it also hands SwiftUI's
/// "open window" action to WindowOpener for the Dock and the menu.
struct MenuIcon: View {
    @ObservedObject var state: AppState
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        Image(systemName: state.icon)
            .onAppear { WindowOpener.open = { openWindow(id: "main") } }
    }
}

/// Shows the main window and brings it in front of every other app's windows.
@MainActor
enum WindowOpener {
    static var open: (() -> Void)?

    static func show(attempt: Int = 0) {
        NSApp.unhide(nil)
        if let w = mainWindow() {
            bringToFront(w)
        } else if open == nil {
            // Right after launch SwiftUI may not have built the menu bar label
            // (which provides `open`) yet; try again shortly.
            if attempt < 20 {
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.1) { show(attempt: attempt + 1) }
            }
        } else {
            open?()
            // SwiftUI creates the window asynchronously; front it once it exists.
            for delay in [0.05, 0.25] {
                DispatchQueue.main.asyncAfter(deadline: .now() + delay) {
                    if let w = mainWindow() { bringToFront(w) }
                }
            }
        }
    }

    private static func mainWindow() -> NSWindow? {
        NSApp.windows.first { $0.identifier?.rawValue.hasPrefix("main") == true && $0.canBecomeMain }
    }

    private static func bringToFront(_ w: NSWindow) {
        if w.isMiniaturized { w.deminiaturize(nil) }
        NSApp.activate(ignoringOtherApps: true)
        w.makeKeyAndOrderFront(nil)
        w.orderFrontRegardless()
    }
}

final class AppDelegate: NSObject, NSApplicationDelegate {
    func applicationWillFinishLaunching(_ notification: Notification) {
        MainActor.assumeIsolated { Themes.shared.applyMode() } // before the first window shows
    }

    /// Opening the app yourself (Dock, Finder, Spotlight) shows the window in
    /// front; starting automatically at login stays quietly in the menu bar.
    func applicationDidFinishLaunching(_ notification: Notification) {
        let event = NSAppleEventManager.shared().currentAppleEvent
        let atLogin = event?.eventID == AEEventID(kAEOpenApplication)
            && event?.paramDescriptor(forKeyword: AEKeyword(keyAEPropData))?.enumCodeValue
                == OSType(keyAELaunchedAsLogInItem)
        if !atLogin {
            DispatchQueue.main.async { MainActor.assumeIsolated { WindowOpener.show() } }
        }
    }

    /// Clicking the Dock icon (or opening the app again) always shows the main
    /// window in front, even if it was already open behind other windows.
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        MainActor.assumeIsolated { WindowOpener.show() }
        return false // handled
    }

    /// Uploads run in the app itself, so quitting would end them.
    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        let left = MainActor.assumeIsolated { Uploads.shared.unfinished }
        guard left > 0 else { return .terminateNow }
        let a = NSAlert()
        a.messageText = "Quit while \(left) upload\(left == 1 ? " is" : "s are") still running?"
        a.informativeText = "What isn't finished won't be on Google Drive. The drive in Finder stays mounted either way."
        a.addButton(withTitle: "Keep Uploading")
        a.addButton(withTitle: "Quit")
        NSApp.activate(ignoringOtherApps: true)
        return a.runModal() == .alertFirstButtonReturn ? .terminateCancel : .terminateNow
    }

    /// Closing the window keeps ISA Mount running in the menu bar.
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }
}
