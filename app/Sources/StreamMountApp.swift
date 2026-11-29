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

/// The menu bar icon. It is always on screen, so it also hands the
/// "open the main window" action to the app delegate for Dock clicks.
struct MenuIcon: View {
    @ObservedObject var state: AppState
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        Image(systemName: state.icon)
            .onAppear {
                WindowOpener.open = {
                    openWindow(id: "main")
                    NSApp.activate(ignoringOtherApps: true)
                }
            }
    }
}

@MainActor
enum WindowOpener {
    static var open: (() -> Void)?
}

final class AppDelegate: NSObject, NSApplicationDelegate {
    /// Clicking the Dock icon (or opening the app again) shows the main window.
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if !flag { MainActor.assumeIsolated { WindowOpener.open?() } }
        return true
    }

    /// Closing the window keeps StreamMount running in the menu bar.
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }
}
