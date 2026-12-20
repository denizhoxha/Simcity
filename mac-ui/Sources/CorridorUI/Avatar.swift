import SwiftUI
import Lottie

// Animated characters and reactions from Google's Noto animated emoji
// (CC BY 4.0), played with Lottie. Each animation file is fetched once and
// cached on disk. Only the emoji code is requested; no agent name leaves
// the machine.
@MainActor
final class CharacterStore: ObservableObject {
    static let shared = CharacterStore()

    // Creatures and faces that work as characters.
    static let cast: [String] = [
        "1f98a", "1f43c", "1f989", "1f981", "1f438", "1f916", "1f409", "1f47d", "1f47b", "1f984",
        "1f427", "1f43b", "1f43a", "1f42e", "1f431", "1f99d", "1f422", "1f419", "1f996", "1f995",
        "1f9a9", "1f433", "1f42c", "1f9a5", "1f43f", "1f9a6", "1f987", "1f479", "1f47e", "1f994",
        "1f921", "1f480", "1f920", "1f608", "1f913", "1f60e", "1f978", "1f40c", "1f40a", "1f9d0",
        "1f41e", "1f54a", "1f985", "1f413", "1f423", "1f40d", "1f421", "1f988", "1f99e", "1f980",
        "1f402", "1f416", "1f410", "1f415", "1f407", "1f400", "1f412", "1f9a7", "1f98d", "1f98e",
        "1f41d", "1f98b", "1f383", "1f649",
    ]

    enum Emote: String {
        case talk = "1f4ac", whisper = "1f92b", listen = "1f440", agree = "1f44d", write = "270d"
        case party = "1f973", think = "1f914", idea = "1f4a1", clap = "1f44f"
    }

    @Published private var animations: [String: LottieAnimation] = [:]
    private var loading: Set<String> = []
    private var assigned: [String: String]
    private let dir: URL = {
        let base = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask)[0]
        let d = base.appendingPathComponent("local.corridor.ui/characters", isDirectory: true)
        try? FileManager.default.createDirectory(at: d, withIntermediateDirectories: true)
        return d
    }()

    private init() {
        assigned = UserDefaults.standard.dictionary(forKey: "characters") as? [String: String] ?? [:]
    }

    /// The character for an agent: stable across launches, and distinct from
    /// the characters of the other agents it is shown with.
    func code(for name: String, among others: [String] = []) -> String {
        if let c = assigned[name] { return c }
        var h: UInt64 = 0xcbf29ce484222325
        for b in name.utf8 { h = (h ^ UInt64(b)) &* 0x100000001b3 }
        let taken = Set(others.compactMap { $0 == name ? nil : assigned[$0] })
        var i = Int(h % UInt64(CharacterStore.cast.count))
        for _ in 0..<CharacterStore.cast.count where taken.contains(CharacterStore.cast[i]) {
            i = (i + 1) % CharacterStore.cast.count
        }
        assigned[name] = CharacterStore.cast[i]
        UserDefaults.standard.set(assigned, forKey: "characters")
        return CharacterStore.cast[i]
    }

    func animation(_ code: String) -> LottieAnimation? {
        if let a = animations[code] { return a }
        guard !loading.contains(code) else { return nil }
        loading.insert(code)
        let file = dir.appendingPathComponent(code + ".json")
        if let data = try? Data(contentsOf: file), let a = try? LottieAnimation.from(data: data) {
            animations[code] = a
            return a
        }
        guard let url = URL(string: "https://fonts.gstatic.com/s/e/notoemoji/latest/\(code)/lottie.json") else { return nil }
        Task {
            guard let (data, resp) = try? await URLSession.shared.data(from: url),
                  (resp as? HTTPURLResponse)?.statusCode == 200,
                  let a = try? LottieAnimation.from(data: data) else { return }
            try? data.write(to: file)
            self.animations[code] = a
        }
        return nil
    }
}

/// One animated emoji; shows nothing until its file has loaded.
struct AnimatedEmoji: View {
    let code: String
    var size: CGFloat
    var playing = true
    @ObservedObject private var store = CharacterStore.shared

    var body: some View {
        Group {
            if let a = store.animation(code) {
                if playing {
                    LottieView(animation: a).playing(loopMode: .loop).resizable()
                } else {
                    LottieView(animation: a).currentProgress(0.35).resizable()
                }
            } else {
                Color.clear
            }
        }
        .frame(width: size, height: size)
    }
}

/// An agent's character. Small ones are still; larger ones move.
struct AvatarView: View {
    let name: String
    var size: CGFloat = 52
    var among: [String] = []
    @AppStorage("charactersOn") private var on = true
    @ObservedObject private var store = CharacterStore.shared

    var body: some View {
        let color = agentColor(name)
        ZStack {
            Circle().fill(LinearGradient(colors: [color.opacity(0.55), color.opacity(0.2)], startPoint: .top, endPoint: .bottom))
            if on {
                AnimatedEmoji(code: store.code(for: name, among: among), size: size * 0.82, playing: size >= 40)
            } else {
                Text(name.split(separator: " ").compactMap { $0.first }.prefix(2).map(String.init).joined())
                    .font(.system(size: size * 0.35, weight: .bold, design: .rounded)).foregroundStyle(.white)
            }
        }
        .frame(width: size, height: size)
    }
}
