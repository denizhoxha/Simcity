import SwiftUI
import Pow

// One visual effect on the stage, started at a moment in time.
struct Fx: Identifiable {
    enum Kind { case speak, whisper, endorse, goal }
    let id = UUID()
    let kind: Kind
    let from: String
    let to: String
    let start: Date
    var duration: Double {
        switch kind {
        case .speak: return 2.2
        case .whisper: return 1.6
        case .endorse: return 1.2
        case .goal: return 2.6
        }
    }
}

// A reaction shown above a character for a moment.
struct EmoteState: Equatable {
    let code: String
    let id: UUID
}

// Plays a session's events onto the stage: live as they arrive, or as a replay.
@MainActor
final class StagePlayer: ObservableObject {
    @Published var caption: String = ""
    @Published var speaker: String = ""
    @Published var position: Int = 0
    @Published var total: Int = 0
    @Published var replaying = false
    @Published var speed: Double = 1.0
    @Published var said: [String: Int] = [:]
    @Published var endorsed: [String: String] = [:]
    @Published var goalReached = false
    @Published var emotes: [String: EmoteState] = [:]

    var fx: [Fx] = []
    private var events: [Ev] = []
    private var timer: Timer?
    private var sessionID = ""
    private var agents: [String] = []

    func sync(sessionID: String, agents: [String], events all: [Ev], goalKey: String) {
        self.agents = agents
        let sorted = all.sorted { $0.createdAt < $1.createdAt }
        if sessionID != self.sessionID {
            self.sessionID = sessionID
            stopReplay()
            events = sorted
            total = sorted.count
            // Show the settled end state without animating the whole history.
            reset()
            for ev in sorted { apply(ev, goalKey: goalKey, animate: false) }
            position = sorted.count
            return
        }
        guard !replaying, sorted.count > events.count else {
            if !replaying { events = sorted; total = sorted.count }
            return
        }
        let fresh = sorted.suffix(sorted.count - events.count)
        events = sorted
        total = sorted.count
        for ev in fresh { apply(ev, goalKey: goalKey, animate: true) }
        position = sorted.count
    }

    private func reset() {
        fx.removeAll(); caption = ""; speaker = ""; said = [:]; endorsed = [:]
        goalReached = false; position = 0; emotes = [:]
    }

    func startReplay(goalKey: String) {
        stopReplay()
        reset()
        replaying = true
        scheduleNext(goalKey: goalKey)
    }

    func stopReplay() {
        timer?.invalidate(); timer = nil
        replaying = false
    }

    private func scheduleNext(goalKey: String) {
        guard replaying else { return }
        guard position < events.count else { replaying = false; return }
        let ev = events[position]
        apply(ev, goalKey: goalKey, animate: true)
        position += 1
        let pause: Double = ev.type == "message" ? 2.2 : 0.9
        timer = Timer.scheduledTimer(withTimeInterval: pause / max(speed, 0.25), repeats: false) { [weak self] _ in
            Task { @MainActor in self?.scheduleNext(goalKey: goalKey) }
        }
    }

    private func emote(_ who: String, _ e: CharacterStore.Emote, for seconds: Double = 2.4) {
        guard !who.isEmpty, who != "system" else { return }
        let state = EmoteState(code: e.rawValue, id: UUID())
        emotes[who] = state
        Task { @MainActor in
            try? await Task.sleep(nanoseconds: UInt64(seconds * 1_000_000_000))
            if self.emotes[who] == state { self.emotes[who] = nil }
        }
    }

    private func apply(_ ev: Ev, goalKey: String, animate: Bool) {
        let now = Date()
        switch ev.type {
        case "message":
            said[ev.actor, default: 0] += 1
            if animate {
                fx.append(Fx(kind: .speak, from: ev.actor, to: "", start: now))
                speaker = ev.actor
                caption = String(ev.text.prefix(240)) + (ev.text.count > 240 ? "…" : "")
                emote(ev.actor, .talk, for: 1.8)
            }
        case "private_whisper", "private_note":
            if animate {
                let to = ev.stream.replacingOccurrences(of: "private:", with: "")
                fx.append(Fx(kind: .whisper, from: ev.actor, to: to, start: now))
                emote(ev.actor, .whisper)
                emote(to, .listen)
            }
        case "state_change":
            let key = ev.payload["key"] as? String ?? ""
            let value = compactJSON(ev.payload["value"])
            if !goalKey.isEmpty, key.hasPrefix(goalKey + "/endorse/") {
                let who = String(key.dropFirst((goalKey + "/endorse/").count))
                endorsed[who] = value == "null" ? nil : value
                if animate, value != "null" {
                    fx.append(Fx(kind: .endorse, from: who, to: "", start: now))
                    emote(who, .agree)
                }
            } else if animate {
                emote(ev.actor, .write)
            }
        case "goal_reached":
            goalReached = true
            if animate {
                fx.append(Fx(kind: .goal, from: "", to: "", start: now))
                speaker = ""
                caption = "Decided: \(compactJSON(ev.payload["value"]))"
                for a in agents { emote(a, endorsed[a] != nil ? .party : .clap, for: 4.0) }
            }
        default:
            break
        }
        fx.removeAll { now.timeIntervalSince($0.start) > $0.duration + 0.5 }
    }
}

struct StageView: View {
    @EnvironmentObject var store: Store
    let session: SessionInfo
    @StateObject private var player = StagePlayer()

    private var allEvents: [Ev] {
        store.publicEvents + store.privateEvents + store.stateEvents + store.systemEvents
    }

    var body: some View {
        VStack(spacing: 8) {
            GeometryReader { geo in
                let size = geo.size
                // The bottom strip is kept free for the dialogue box.
                let dialogueStrip: CGFloat = 122
                let center = CGPoint(x: size.width / 2, y: (size.height - dialogueStrip) / 2 + 10)
                let radius = CGSize(width: max(130, size.width / 2 - 110 - size.width * 0.04), height: max(84, (size.height - dialogueStrip) / 2 - 62 - size.height * 0.03))
                let spots = positions(center: center, radius: radius)
                // Characters grow with the stage, so a full-screen window is not mostly empty.
                let seat = min(128, max(66, min(size.width, size.height - dialogueStrip) / 6.2))
                ZStack {
                    TimelineView(.animation) { timeline in
                        Canvas { ctx, _ in
                            draw(ctx: &ctx, now: timeline.date, center: center, radius: radius, spots: spots)
                        }
                    }
                    CenterPiece(session: session, player: player)
                        .position(center)
                    ForEach(session.agents, id: \.self) { a in
                        CharacterSeat(name: a,
                                      size: seat,
                                      among: session.agents,
                                      failed: store.agentRows.first { $0.name == a }?.state == "FAILED",
                                      speaking: player.speaker == a,
                                      said: player.said[a] ?? 0,
                                      endorsed: player.endorsed[a],
                                      emote: player.emotes[a])
                            .position(spots[a] ?? center)
                    }
                    if !player.caption.isEmpty {
                        DialogueBox(speaker: player.speaker, among: session.agents, text: player.caption)
                            .frame(maxWidth: min(980, size.width * 0.8))
                            .position(x: size.width / 2, y: size.height - dialogueStrip / 2 - 2)
                            .id(player.caption)
                            .transition(.asymmetric(insertion: .movingParts.boing(edge: .bottom), removal: .opacity))
                    }
                }
                .animation(.spring(response: 0.45, dampingFraction: 0.75), value: player.caption)
            }
            .background(StageBackdrop())
            .clipShape(RoundedRectangle(cornerRadius: 12))

            HStack(spacing: 12) {
                Button {
                    if player.replaying { player.stopReplay() } else { player.startReplay(goalKey: session.goalKey) }
                } label: {
                    Label(player.replaying ? "Stop replay" : "Replay session", systemImage: player.replaying ? "stop.fill" : "play.fill")
                }
                Picker("Speed", selection: $player.speed) {
                    Text("1×").tag(1.0); Text("2×").tag(2.0); Text("4×").tag(4.0)
                }
                .pickerStyle(.segmented).frame(width: 150).labelsHidden()
                ProgressView(value: Double(player.position), total: Double(max(player.total, 1)))
                    .animation(.easeOut, value: player.position)
                Text("\(player.position) / \(player.total)")
                    .font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                    .contentTransition(.numericText())
            }
        }
        .onAppear { resync() }
        .onChange(of: allEvents.count) { resync() }
        .onChange(of: session.id) { resync() }
    }

    private func resync() {
        player.sync(sessionID: session.id, agents: session.agents, events: allEvents, goalKey: session.goalKey)
    }

    private func positions(center: CGPoint, radius: CGSize) -> [String: CGPoint] {
        var out: [String: CGPoint] = [:]
        let n = max(session.agents.count, 1)
        for (i, a) in session.agents.enumerated() {
            let angle = -Double.pi / 2 + 2 * Double.pi * Double(i) / Double(n)
            out[a] = CGPoint(x: center.x + radius.width * cos(angle), y: center.y + radius.height * sin(angle))
        }
        return out
    }

    private func draw(ctx: inout GraphicsContext, now: Date, center: CGPoint, radius: CGSize, spots: [String: CGPoint]) {
        // The table.
        let tw = radius.width * 0.62, th = radius.height * 0.56
        let table = CGRect(x: center.x - tw, y: center.y - th, width: tw * 2, height: th * 2)
        ctx.fill(Path(ellipseIn: table.offsetBy(dx: 0, dy: 10)), with: .color(.black.opacity(0.35)))
        ctx.fill(Path(ellipseIn: table),
                 with: .linearGradient(Gradient(colors: [Color(red: 0.36, green: 0.25, blue: 0.17), Color(red: 0.22, green: 0.15, blue: 0.11)]),
                                       startPoint: CGPoint(x: table.midX, y: table.minY), endPoint: CGPoint(x: table.midX, y: table.maxY)))
        ctx.stroke(Path(ellipseIn: table.insetBy(dx: 5, dy: 5)), with: .color(.white.opacity(0.10)), lineWidth: 1.5)

        for f in player.fx {
            let t = now.timeIntervalSince(f.start) / f.duration
            guard t >= 0, t <= 1 else { continue }
            switch f.kind {
            case .speak:
                guard let p = spots[f.from] else { continue }
                let color = agentColor(f.from)
                for ring in 0..<2 {
                    let rt = t * 1.5 - Double(ring) * 0.3
                    guard rt > 0, rt < 1 else { continue }
                    let r = 38 + rt * 46
                    ctx.stroke(Path(ellipseIn: CGRect(x: p.x - r, y: p.y - r, width: r * 2, height: r * 2)),
                               with: .color(color.opacity((1 - rt) * 0.5)), lineWidth: 2.5 * (1 - rt) + 0.5)
                }
            case .whisper:
                guard let a = spots[f.from], let b = spots[f.to] else { continue }
                let mid = CGPoint(x: (a.x + b.x) / 2 + (center.x - (a.x + b.x) / 2) * 0.5,
                                  y: (a.y + b.y) / 2 + (center.y - (a.y + b.y) / 2) * 0.5)
                var arc = Path(); arc.move(to: a); arc.addQuadCurve(to: b, control: mid)
                let fade = t < 0.8 ? 1.0 : (1 - t) / 0.2
                ctx.stroke(arc.trimmedPath(from: 0, to: min(1, t * 1.4)),
                           with: .color(.white.opacity(0.4 * fade)),
                           style: StrokeStyle(lineWidth: 1.5, dash: [4, 5]))
                let e = ease(min(1, t * 1.25))
                let dot = quad(a, mid, b, e)
                // A folded note travelling to the listener.
                var note = ctx
                note.translateBy(x: dot.x, y: dot.y)
                note.rotate(by: .radians(sin(t * 14) * 0.25))
                note.fill(Path(roundedRect: CGRect(x: -9, y: -6.5, width: 18, height: 13), cornerRadius: 2), with: .color(.white.opacity(0.95 * fade)))
                var flap = Path(); flap.move(to: CGPoint(x: -9, y: -6.5)); flap.addLine(to: CGPoint(x: 0, y: 1)); flap.addLine(to: CGPoint(x: 9, y: -6.5))
                note.stroke(flap, with: .color(.gray.opacity(0.8 * fade)), lineWidth: 1)
            case .endorse:
                guard let a = spots[f.from] else { continue }
                let e = ease(t)
                let p = CGPoint(x: a.x + (center.x - a.x) * e, y: a.y + (center.y - a.y) * e - sin(e * .pi) * 30)
                let r = 7.0 * (1 - 0.4 * e)
                ctx.fill(Path(ellipseIn: CGRect(x: p.x - r * 1.9, y: p.y - r * 1.9, width: r * 3.8, height: r * 3.8)), with: .color(.green.opacity(0.18)))
                ctx.fill(Path(ellipseIn: CGRect(x: p.x - r, y: p.y - r, width: r * 2, height: r * 2)), with: .color(.green))
            case .goal:
                // One short burst of confetti.
                let colors: [Color] = [.green, .mint, .yellow, .cyan, .pink, .orange]
                for i in 0..<48 {
                    let seed = Double(i)
                    let ang = seed * 2.399963
                    let v = 110 + seed.truncatingRemainder(dividingBy: 7) * 34
                    let x = center.x + cos(ang) * v * t * 1.7
                    let y = center.y + sin(ang) * v * t * 1.7 + 200 * t * t
                    let s = 3.0 + seed.truncatingRemainder(dividingBy: 3) * 1.4
                    var piece = ctx
                    piece.translateBy(x: x, y: y)
                    piece.rotate(by: .radians(t * 9 + seed))
                    piece.fill(Path(CGRect(x: -s, y: -s / 2, width: s * 2, height: s)),
                               with: .color(colors[i % colors.count].opacity(max(0, 1 - t * t))))
                }
            }
        }
    }

    private func ease(_ t: Double) -> Double { t < 0.5 ? 2 * t * t : 1 - pow(-2 * t + 2, 2) / 2 }
    private func quad(_ a: CGPoint, _ c: CGPoint, _ b: CGPoint, _ t: Double) -> CGPoint {
        let u = 1 - t
        return CGPoint(x: u * u * a.x + 2 * u * t * c.x + t * t * b.x, y: u * u * a.y + 2 * u * t * c.y + t * t * b.y)
    }
}

// Slowly drifting colour fields behind the stage.
struct StageBackdrop: View {
    var body: some View {
        TimelineView(.animation(minimumInterval: 1 / 20)) { tl in
            let t = tl.date.timeIntervalSinceReferenceDate
            Canvas { ctx, size in
                ctx.fill(Path(CGRect(origin: .zero, size: size)), with: .color(Color(red: 0.08, green: 0.09, blue: 0.14)))
                let blobs: [(Color, Double, Double)] = [(.blue, 0.11, 0.0), (.purple, 0.07, 2.1), (.teal, 0.09, 4.2)]
                for (color, speed, phase) in blobs {
                    let x = size.width * (0.5 + 0.34 * cos(t * speed + phase))
                    let y = size.height * (0.5 + 0.30 * sin(t * speed * 1.3 + phase))
                    let r = max(size.width, size.height) * 0.42
                    ctx.fill(Path(ellipseIn: CGRect(x: x - r, y: y - r, width: r * 2, height: r * 2)),
                             with: .radialGradient(Gradient(colors: [color.opacity(0.20), .clear]),
                                                   center: CGPoint(x: x, y: y), startRadius: 0, endRadius: r))
                }
            }
        }
    }
}

// A character at the table, with its name plate and current reaction.
struct CharacterSeat: View {
    let name: String
    var size: CGFloat = 66
    let among: [String]
    let failed: Bool
    let speaking: Bool
    let said: Int
    let endorsed: String?
    let emote: EmoteState?

    var body: some View {
        let color = agentColor(name)
        VStack(spacing: 4) {
            ZStack {
                AvatarView(name: name, size: size, among: among)
                    .overlay(Circle().stroke(.white.opacity(speaking ? 0.9 : 0.2), lineWidth: speaking ? 2.5 : 1))
                    .shadow(color: color.opacity(speaking ? 0.9 : 0.25), radius: speaking ? 16 : 5)
                if endorsed != nil {
                    Image(systemName: "checkmark.circle.fill")
                        .font(.system(size: size * 0.26)).foregroundStyle(.green)
                        .background(Circle().fill(.black.opacity(0.7)))
                        .offset(x: size * 0.39, y: size * 0.33)
                        .transition(.movingParts.pop(.green))
                        .help("Endorses \(endorsed ?? "")")
                }
                if let emote {
                    AnimatedEmoji(code: emote.code, size: size * 0.45)
                        .padding(size * 0.07)
                        .background(Circle().fill(.white))
                        .shadow(color: .black.opacity(0.4), radius: 4, y: 2)
                        .offset(x: size * 0.45, y: -size * 0.52)
                        .id(emote.id)
                        .transition(.asymmetric(insertion: .movingParts.boing, removal: .movingParts.poof))
                }
            }
            .scaleEffect(speaking ? 1.18 : 1.0)
            .saturation(failed ? 0.05 : 1)
            .changeEffect(.jump(height: 14), value: said)
            .animation(.spring(response: 0.35, dampingFraction: 0.55), value: speaking)
            .animation(.spring(response: 0.4, dampingFraction: 0.6), value: endorsed)
            .animation(.spring(response: 0.4, dampingFraction: 0.65), value: emote)
            Text(name)
                .font(size > 90 ? .callout.weight(.semibold) : .caption.weight(.semibold)).foregroundStyle(.white)
                .padding(.horizontal, 8).padding(.vertical, 2)
                .background(Capsule().fill(color.opacity(speaking ? 0.85 : 0.35)))
                .animation(.easeOut(duration: 0.25), value: speaking)
        }
    }
}

// The middle of the table: goal progress, or a trophy once it is reached.
struct CenterPiece: View {
    let session: SessionInfo
    @ObservedObject var player: StagePlayer

    var body: some View {
        let counts = Dictionary(grouping: player.endorsed.values, by: { $0 }).mapValues { $0.count }
        let best = counts.max { ($0.value, $1.key) < ($1.value, $0.key) }
        let needed = max(session.goalNeeded, 1)
        let progress = session.goalKey.isEmpty ? 0 : min(1, Double(best?.value ?? 0) / Double(needed))
        ZStack {
            if session.goalKey.isEmpty {
                AnimatedEmoji(code: CharacterStore.Emote.talk.rawValue, size: 46).opacity(0.9)
            } else if player.goalReached {
                AnimatedEmoji(code: "1f3c6", size: 74)
                    .transition(.movingParts.pop(.yellow))
            } else {
                Circle().stroke(.white.opacity(0.14), lineWidth: 6).frame(width: 78, height: 78)
                Circle().trim(from: 0, to: progress)
                    .stroke(AngularGradient(colors: [.green, .mint, .green], center: .center),
                            style: StrokeStyle(lineWidth: 6, lineCap: .round))
                    .rotationEffect(.degrees(-90)).frame(width: 78, height: 78)
                VStack(spacing: 0) {
                    Text("\(best?.value ?? 0)/\(needed)")
                        .font(.system(size: 19, weight: .bold, design: .rounded)).foregroundStyle(.white)
                        .contentTransition(.numericText())
                    Text(best?.key ?? session.goalKey).font(.caption2).foregroundStyle(.white.opacity(0.7)).lineLimit(1)
                }
                .frame(width: 66)
            }
        }
        .animation(.spring(response: 0.6, dampingFraction: 0.7), value: progress)
        .animation(.spring(response: 0.5, dampingFraction: 0.6), value: player.goalReached)
    }
}

// What is being said, in the style of a game's dialogue box.
struct DialogueBox: View {
    let speaker: String
    let among: [String]
    let text: String
    @State private var shown = 0

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            if !speaker.isEmpty {
                AvatarView(name: speaker, size: 78, among: among)
                    .changeEffect(.wiggle, value: shown / 60)
            }
            VStack(alignment: .leading, spacing: 4) {
                if !speaker.isEmpty {
                    Text(speaker).font(.subheadline.weight(.heavy)).foregroundStyle(agentColor(speaker))
                }
                Text(String(text.prefix(shown)))
                    .font(.callout).foregroundStyle(.white.opacity(0.95))
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .lineLimit(3)
            }
            .padding(.top, 4)
        }
        .padding(11)
        .background(RoundedRectangle(cornerRadius: 14).fill(Color(red: 0.10, green: 0.11, blue: 0.19).opacity(0.94)))
        .overlay(RoundedRectangle(cornerRadius: 14).stroke(.white.opacity(0.35), lineWidth: 2))
        .shadow(color: .black.opacity(0.5), radius: 10, y: 4)
        .task(id: text) {
            // Typewriter reveal.
            shown = 0
            let step = max(2, text.count / 50)
            while shown < text.count {
                try? await Task.sleep(nanoseconds: 24_000_000)
                shown = min(text.count, shown + step)
            }
        }
    }
}
