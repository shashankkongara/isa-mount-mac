import Foundation

/// An sRGB color, saved as "#1B1D3D".
struct RGB: Codable, Equatable {
    var r, g, b: Double // 0…1

    init(r: Double, g: Double, b: Double) { (self.r, self.g, self.b) = (r, g, b) }

    init(_ hex: UInt32) {
        self.init(r: Double(hex >> 16 & 255) / 255, g: Double(hex >> 8 & 255) / 255, b: Double(hex & 255) / 255)
    }

    init(from decoder: Decoder) throws {
        let s = try decoder.singleValueContainer().decode(String.self)
        guard s.count == 7, s.hasPrefix("#"), let hex = UInt32(s.dropFirst(), radix: 16) else {
            throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath, debugDescription: "not a color: \(s)"))
        }
        self.init(hex)
    }

    func encode(to encoder: Encoder) throws {
        var c = encoder.singleValueContainer()
        try c.encode(hex)
    }

    var hex: String {
        "#" + [r, g, b].map { v in
            let s = String(Int((min(1, max(0, v)) * 255).rounded()), radix: 16, uppercase: true)
            return s.count < 2 ? "0" + s : s
        }.joined()
    }

    static let white = RGB(0xFFFFFF), black = RGB(0x000000)

    func mixed(with o: RGB, _ part: Double) -> RGB {
        RGB(r: r + (o.r - r) * part, g: g + (o.g - g) * part, b: b + (o.b - b) * part)
    }

    /// How bright it looks, 0…1 (WCAG's relative luminance).
    var luminance: Double {
        func linear(_ v: Double) -> Double { v <= 0.04045 ? v / 12.92 : pow((v + 0.055) / 1.055, 2.4) }
        return 0.2126 * linear(r) + 0.7152 * linear(g) + 0.0722 * linear(b)
    }

    /// 1 (the same) to 21 (black on white). Small text needs 4.5.
    func contrast(with o: RGB) -> Double {
        let (a, b) = (luminance, o.luminance)
        return (max(a, b) + 0.05) / (min(a, b) + 0.05)
    }
}

/// The colors of a dark look. Text is macOS's own light text.
struct Palette: Codable, Equatable {
    enum Part: String, CaseIterable, Identifiable {
        case background, sidebar, bars, accent
        var id: String { rawValue }
        var title: String {
            switch self {
            case .background: return "Background"
            case .sidebar: return "Sidebar"
            case .bars: return "Bars and boxes"
            case .accent: return "Accent"
            }
        }
    }

    var background, sidebar, bars, accent: RGB

    subscript(_ p: Part) -> RGB {
        get {
            switch p {
            case .background: return background
            case .sidebar: return sidebar
            case .bars: return bars
            case .accent: return accent
            }
        }
        set {
            switch p {
            case .background: background = newValue
            case .sidebar: sidebar = newValue
            case .bars: bars = newValue
            case .accent: accent = newValue
            }
        }
    }

    /// What macOS uses for the gray text next to a file name: white, 55% of it.
    static func grayText(on c: RGB) -> RGB { c.mixed(with: .white, 0.55) }

    /// The accent, dark enough for the white text of a button. macOS's own blue has 3.65.
    var button: RGB {
        var c = accent
        while RGB.white.contrast(with: c) < 3.6 { c = c.mixed(with: .black, 0.04) }
        return c
    }

    /// The same colors, with those that would make text or icons hard to see moved
    /// just far enough: surfaces darker, the accent lighter.
    var readable: Palette {
        var p = self
        for part in [Part.background, .sidebar, .bars] {
            while Self.grayText(on: p[part]).contrast(with: p[part]) < 4.5 { p[part] = p[part].mixed(with: .black, 0.04) }
        }
        while p.accent.contrast(with: p.bars) < 3 || p.accent.contrast(with: p.background) < 3 {
            p.accent = p.accent.mixed(with: .white, 0.05)
        }
        return p
    }
}

/// A dark look to choose from in Settings.
struct Theme: Identifiable, Equatable {
    let id: String
    let name: String
    let colors: Palette? // nil: macOS's own dark look

    private init(_ id: String, _ name: String, _ background: UInt32, _ sidebar: UInt32, _ bars: UInt32, _ accent: UInt32) {
        self.id = id
        self.name = name
        colors = Palette(background: RGB(background), sidebar: RGB(sidebar), bars: RGB(bars), accent: RGB(accent))
    }

    private init(mac id: String, _ name: String) {
        self.id = id
        self.name = name
        colors = nil
    }

    static let all = [
        Theme("midnight", "Midnight", 0x12132B, 0x0C0D20, 0x1D1F42, 0x8F82FF),
        Theme("graphite", "Graphite", 0x1C1D20, 0x151618, 0x2A2C30, 0x5CA8FF),
        Theme("black", "Black", 0x000000, 0x0A0A0B, 0x161618, 0x4AA3FF),
        Theme("ocean", "Ocean", 0x0A1C27, 0x06141D, 0x11303F, 0x33C4DB),
        Theme("forest", "Forest", 0x0F1D17, 0x0A1510, 0x1A3227, 0x57CF8E),
        Theme("ember", "Ember", 0x211512, 0x180E0C, 0x38241E, 0xFF9A62),
        Theme("plum", "Plum", 0x22111E, 0x180B15, 0x391D32, 0xFF7DB8),
        Theme(mac: "mac", "Mac"),
    ]
}

/// How the app looks: like the Mac, light or dark, and which dark theme with which colors.
@MainActor
final class Themes: ObservableObject {
    static let shared = Themes()

    enum Mode: String, CaseIterable, Identifiable {
        case mac, light, dark
        var id: String { rawValue }
        var title: String {
            switch self {
            case .mac: return "Like the Mac"
            case .light: return "Light"
            case .dark: return "Dark"
            }
        }
    }

    @Published var mode: Mode { didSet { store.set(mode.rawValue, forKey: "look.mode") } }
    @Published private(set) var themeID: String { didSet { store.set(themeID, forKey: "look.theme") } }
    /// The person's own colors, by theme. As picked; `colors(of:)` keeps them readable.
    @Published private(set) var own: [String: Palette] {
        didSet { store.set(try? JSONEncoder().encode(own), forKey: "look.colors") }
    }

    private let store: UserDefaults

    init(store: UserDefaults = .standard) {
        self.store = store
        mode = store.string(forKey: "look.mode").flatMap(Mode.init) ?? .mac
        let id = store.string(forKey: "look.theme")
        themeID = Theme.all.first { $0.id == id }?.id ?? Theme.all[0].id
        own = store.data(forKey: "look.colors").flatMap { try? JSONDecoder().decode([String: Palette].self, from: $0) } ?? [:]
    }

    var theme: Theme { Theme.all.first { $0.id == themeID } ?? Theme.all[0] }

    /// nil: macOS's own dark look.
    func colors(of t: Theme) -> Palette? { t.colors == nil ? nil : (own[t.id] ?? t.colors)?.readable }

    func isChanged(_ t: Theme) -> Bool { own[t.id] != nil }

    /// Choosing a dark theme while the app is light also makes it dark.
    func choose(_ t: Theme, whileLight: Bool = false) {
        themeID = t.id
        if whileLight { mode = .dark }
    }

    func set(_ part: Palette.Part, to c: RGB) {
        guard var p = own[themeID] ?? theme.colors, p[part] != c else { return }
        p[part] = c
        own[themeID] = p == theme.colors ? nil : p
    }

    func reset() { own[themeID] = nil }
}
