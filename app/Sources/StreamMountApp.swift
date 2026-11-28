import SwiftUI

@main
struct StreamMountApp: App {
    @StateObject private var state = AppState()

    var body: some Scene {
        MenuBarExtra {
            MenuPanel().environmentObject(state)
        } label: {
            Image(systemName: state.icon)
        }
        .menuBarExtraStyle(.window)

        Window("StreamMount", id: "main") {
            MainWindow().environmentObject(state)
        }
        .windowResizability(.contentMinSize)
        .defaultLaunchBehavior(state.needsSetup ? .presented : .suppressed)
    }
}
