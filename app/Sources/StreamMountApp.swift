import AppKit
import SwiftUI

@main
struct StreamMountApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var delegate
    @StateObject private var state = AppState()

    var body: some Scene {
        MenuBarExtra {
            MenuPanel().environmentObject(state)
        } label: {
            MenuIcon(state: state)
        }
        .menuBarExtraStyle(.window)

        Window("StreamMount", id: "main") {
            MainWindow().environmentObject(state)
        }
        .windowResizability(.contentMinSize)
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

    static func show() {
        NSApp.unhide(nil)
        if let w = mainWindow() {
            bringToFront(w)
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
    /// Clicking the Dock icon (or opening the app again) always shows the main
    /// window in front, even if it was already open behind other windows.
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        MainActor.assumeIsolated { WindowOpener.show() }
        return false // handled
    }

    /// Closing the window keeps StreamMount running in the menu bar.
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }
}
