import AppKit
import SwiftUI

extension RGB {
    var color: Color { Color(.sRGB, red: r, green: g, blue: b) }

    init?(_ c: Color) {
        guard let n = NSColor(c).usingColorSpace(.sRGB) else { return nil }
        // As saved, so that a color coming back from the color panel counts as the same one.
        func step(_ v: CGFloat) -> Double { (min(1, max(0, Double(v))) * 255).rounded() / 255 }
        self.init(r: step(n.redComponent), g: step(n.greenComponent), b: step(n.blueComponent))
    }
}

private struct PaletteKey: EnvironmentKey {
    static let defaultValue: Palette? = nil
}

extension EnvironmentValues {
    /// The dark theme's colors; nil when light or when macOS's own dark look is chosen.
    var palette: Palette? {
        get { self[PaletteKey.self] }
        set { self[PaletteKey.self] = newValue }
    }
}

extension View {
    /// Puts the chosen look on a window, a sheet or the menu bar panel.
    func themed() -> some View { modifier(Themed()) }

    /// The theme's color behind a list, a form or a bar, or else `plain`.
    func surface(_ part: Palette.Part, plain: some ShapeStyle = Color.clear) -> some View {
        modifier(Surface(part: part, plain: AnyShapeStyle(plain)))
    }

    /// For the button that stands out in the accent color, with white text on it.
    func mainButton() -> some View { modifier(MainButton()) }

    /// macOS paints every other row in its own gray, which only fits its own look.
    func plainRows() -> some View { modifier(PlainRows()) }
}

private struct Themed: ViewModifier {
    @ObservedObject private var themes = Themes.shared
    @Environment(\.colorScheme) private var scheme

    func body(content: Content) -> some View {
        let p = scheme == .dark ? themes.colors(of: themes.theme) : nil
        content
            .toolbarBackground(p.map { AnyShapeStyle($0.bars.color) } ?? AnyShapeStyle(.bar), for: .windowToolbar)
            .toolbarBackgroundVisibility(p == nil ? .automatic : .visible, for: .windowToolbar)
            .environment(\.palette, p)
            .accentColor(p?.button.color) // selected rows, where the Mac's accent color is set to Multicolor
            .tint(p?.accent.color)
            .onAppear { themes.applyMode() }
            .onChange(of: themes.mode) { themes.applyMode() }
    }
}

private struct Surface: ViewModifier {
    @Environment(\.palette) private var palette
    let part: Palette.Part
    let plain: AnyShapeStyle

    func body(content: Content) -> some View {
        content
            .scrollContentBackground(palette == nil ? .automatic : .hidden)
            .background(palette.map { AnyShapeStyle($0[part].color) } ?? plain)
    }
}

private struct MainButton: ViewModifier {
    @Environment(\.palette) private var palette
    func body(content: Content) -> some View {
        content.buttonStyle(.borderedProminent).tint(palette?.button.color)
    }
}

private struct PlainRows: ViewModifier {
    @Environment(\.palette) private var palette
    func body(content: Content) -> some View {
        content.alternatingRowBackgrounds(palette == nil ? .automatic : .disabled)
    }
}

extension Themes {
    /// Makes every window of the app light or dark, menus and alerts included.
    func applyMode() {
        let wanted: NSAppearance? = switch mode {
        case .mac: nil
        case .light: NSAppearance(named: .aqua)
        case .dark: NSAppearance(named: .darkAqua)
        }
        if NSApp.appearance?.name != wanted?.name { NSApp.appearance = wanted }
    }
}

/// Settings: like the Mac, light or dark, the dark themes, and their colors.
struct AppearanceSection: View {
    @ObservedObject private var themes = Themes.shared
    @Environment(\.colorScheme) private var scheme
    @Environment(\.palette) private var palette

    var body: some View {
        Section("Appearance") {
            Picker("Look", selection: $themes.mode) {
                ForEach(Themes.Mode.allCases) { Text($0.title).tag($0) }
            }
            .pickerStyle(.segmented).tint(palette?.button.color)
            VStack(alignment: .leading, spacing: 10) {
                Text("Dark theme")
                LazyVGrid(columns: Array(repeating: GridItem(.flexible(), spacing: 12), count: 4), spacing: 12) {
                    ForEach(Theme.all) { t in
                        ThemeTile(theme: t, colors: themes.colors(of: t), chosen: t == themes.theme) {
                            themes.choose(t, whileLight: scheme == .light)
                        }
                    }
                }
            }
            .padding(.vertical, 4)
            if let colors = themes.colors(of: themes.theme) {
                VStack(alignment: .leading, spacing: 8) {
                    HStack {
                        Text("Colors of \(themes.theme.name)")
                        Spacer()
                        Button("Reset Colors") { themes.reset() }
                            .controlSize(.small).disabled(!themes.isChanged(themes.theme))
                    }
                    HStack(spacing: 16) {
                        ForEach(Palette.Part.allCases) { part in
                            HStack(spacing: 6) {
                                Text(part.title).font(.callout).lineLimit(1).fixedSize()
                                ColorPicker(part.title, selection: Binding(
                                    get: { colors[part].color },
                                    set: { if let c = RGB($0) { themes.set(part, to: c) } }), supportsOpacity: false)
                                    .labelsHidden()
                            }
                        }
                        Spacer(minLength: 0)
                    }
                    Text("Click a color to change it. Colors too bright for white text are darkened a little.")
                        .font(.caption).foregroundStyle(.secondary)
                }
                .padding(.vertical, 4)
            }
        }
    }
}

/// A small picture of the window in a theme's colors.
private struct ThemeTile: View {
    let theme: Theme
    let colors: Palette?
    let chosen: Bool
    let choose: () -> Void

    // macOS's own dark look, for the picture only.
    private static let mac = Palette(background: RGB(0x1E1E1E), sidebar: RGB(0x2A2A2C), bars: RGB(0x323234), accent: RGB(0x0A84FF))

    var body: some View {
        let p = colors ?? Self.mac
        Button(action: choose) {
            VStack(spacing: 5) {
                HStack(spacing: 0) {
                    VStack(alignment: .leading, spacing: 4) {
                        line(16, p.accent.color)
                        line(20, .white.opacity(0.35))
                        line(14, .white.opacity(0.35))
                        Spacer(minLength: 0)
                    }
                    .padding(7).frame(width: 36, alignment: .leading)
                    .background(p.sidebar.color)
                    VStack(alignment: .leading, spacing: 0) {
                        p.bars.color.frame(height: 14)
                        VStack(alignment: .leading, spacing: 5) {
                            line(44, .white.opacity(0.75))
                            line(34, .white.opacity(0.4))
                            line(40, .white.opacity(0.4))
                        }
                        .padding(7)
                        Spacer(minLength: 0)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(p.background.color)
                }
                .frame(height: 58)
                .clipShape(RoundedRectangle(cornerRadius: 7))
                .overlay(RoundedRectangle(cornerRadius: 7).stroke(.gray.opacity(0.45), lineWidth: 1))
                .padding(3)
                .overlay(RoundedRectangle(cornerRadius: 10).stroke(chosen ? AnyShapeStyle(.tint) : AnyShapeStyle(.clear), lineWidth: 2))
                Text(theme.name).font(.callout).fontWeight(chosen ? .semibold : .regular)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel("\(theme.name) theme")
        .accessibilityAddTraits(chosen ? .isSelected : [])
    }

    private func line(_ width: CGFloat, _ color: Color) -> some View {
        RoundedRectangle(cornerRadius: 1.5).fill(color).frame(width: width, height: 3)
    }
}
