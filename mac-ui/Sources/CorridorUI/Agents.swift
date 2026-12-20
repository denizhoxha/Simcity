import SwiftUI
import Pow

// What the Agents tab knows about one agent.
struct AgentProfile: Identifiable {
    var id: String { name }
    let name: String
    let role: String
    let summary: String
    let state: String
    let said: Int
    let whispersOut: Int
    let whispersIn: Int
    let notes: [String]
    let lastLine: String
    let endorsed: String?
    let partners: [(name: String, count: Int)]
}

struct AgentsView: View {
    @EnvironmentObject var store: Store
    let session: SessionInfo
    @State private var selected: String?
    @State private var probeRun: EngineRun?

    private var profiles: [AgentProfile] {
        let cast = store.cast(for: session.id)
        let goalPrefix = session.goalKey.isEmpty ? nil : session.goalKey + "/endorse/"
        return session.agents.map { a in
            let profile = (try? String(contentsOfFile: cast + "/" + a + "/profile.md", encoding: .utf8)) ?? ""
            let mine = store.publicEvents.filter { $0.actor == a && $0.type == "message" }
            let out = store.privateEvents.filter { $0.actor == a }
            let into = store.privateEvents.filter { $0.stream == "private:" + a }
            var with: [String: Int] = [:]
            for ev in out { with[ev.stream.replacingOccurrences(of: "private:", with: ""), default: 0] += 1 }
            for ev in into { with[ev.actor, default: 0] += 1 }
            let notesPath = session.path + "/memory/" + a + "/index.jsonl"
            let notes: [String] = ((try? String(contentsOfFile: notesPath, encoding: .utf8)) ?? "")
                .split(separator: "\n").compactMap { line in
                    ((try? JSONSerialization.jsonObject(with: Data(line.utf8))) as? [String: Any])?["summary"] as? String
                }
            let endorsed = goalPrefix.flatMap { p in store.stateEntries.first { $0.key == p + a && $0.value != "null" }?.value }
            return AgentProfile(
                name: a,
                role: AgentsView.field("**Role:**", in: profile),
                summary: AgentsView.section("## Summary", in: profile),
                state: store.agentRows.first { $0.name == a }?.state ?? "",
                said: mine.count, whispersOut: out.count, whispersIn: into.count,
                notes: notes,
                lastLine: mine.last?.text ?? "",
                endorsed: endorsed,
                partners: with.map { (name: $0.key, count: $0.value) }.sorted { $0.count > $1.count })
        }
    }

    static func field(_ label: String, in text: String) -> String {
        for line in text.split(separator: "\n") where line.hasPrefix(label) {
            return line.dropFirst(label.count).trimmingCharacters(in: .whitespaces)
        }
        return ""
    }

    static func section(_ heading: String, in text: String) -> String {
        guard let r = text.range(of: heading) else { return "" }
        let rest = text[r.upperBound...]
        let end = rest.range(of: "\n## ")?.lowerBound ?? rest.endIndex
        return rest[..<end].split(separator: "\n").joined(separator: " ").trimmingCharacters(in: .whitespaces)
    }

    var body: some View {
        let all = profiles
        let totalSaid = max(all.map(\.said).reduce(0, +), 1)
        HStack(alignment: .top, spacing: 12) {
            ScrollView {
                LazyVGrid(columns: [GridItem(.adaptive(minimum: 270, maximum: 420), spacing: 12)], spacing: 12) {
                    ForEach(all) { p in
                        AgentCard(profile: p, among: session.agents, share: Double(p.said) / Double(totalSaid), selected: selected == p.name, rooms: session.rooms(of: p.name)) {
                            withAnimation(.spring(response: 0.4, dampingFraction: 0.8)) { selected = selected == p.name ? nil : p.name }
                        }
                    }
                }
                .padding(6)
            }
            if let p = all.first(where: { $0.name == selected }) {
                AgentDetail(profile: p, session: session, probeRun: $probeRun) {
                    withAnimation(.spring(response: 0.4, dampingFraction: 0.8)) { selected = nil }
                }
                .frame(width: 400)
                .transition(.move(edge: .trailing).combined(with: .opacity))
            }
        }
        .sheet(item: $probeRun) { run in
            VStack(alignment: .leading) {
                Text("Recall probe").font(.headline)
                LogBody(run: run)
                HStack { Spacer(); Button("Close") { probeRun = nil }.keyboardShortcut(.defaultAction) }
            }
            .padding(14).frame(width: 640, height: 480)
        }
    }
}

struct StatePill: View {
    let state: String
    var body: some View {
        let (label, color): (String, Color) = {
            switch state {
            case "ACTIVE": return ("Active", .green)
            case "WAITING": return ("Waiting", .blue)
            case "STOPPED": return ("Stopped", .gray)
            case "FAILED": return ("Failed", .red)
            default: return ("—", .gray)
            }
        }()
        Text(label).font(.caption2.weight(.bold))
            .padding(.horizontal, 7).padding(.vertical, 2)
            .background(color.opacity(0.22), in: Capsule())
            .foregroundStyle(color)
    }
}

struct AgentCard: View {
    let profile: AgentProfile
    let among: [String]
    let share: Double
    let selected: Bool
    var rooms: [String] = []
    let action: () -> Void
    @State private var hover = false

    var body: some View {
        let color = agentColor(profile.name)
        Button(action: action) {
            VStack(alignment: .leading, spacing: 10) {
                HStack(alignment: .top, spacing: 12) {
                    AvatarView(name: profile.name, size: 76, among: among)
                        .overlay(Circle().stroke(.white.opacity(0.25), lineWidth: 1))
                        .shadow(color: color.opacity(0.5), radius: hover ? 12 : 5)
                    VStack(alignment: .leading, spacing: 3) {
                        Text(profile.name).font(.title3.weight(.bold)).lineLimit(1)
                        if !profile.role.isEmpty {
                            Text(profile.role).font(.caption).foregroundStyle(.secondary).lineLimit(2)
                        }
                        HStack(spacing: 6) {
                            StatePill(state: profile.state)
                            ForEach(rooms, id: \.self) { r in
                                Label(r, systemImage: "door.left.hand.open").font(.caption2.weight(.medium))
                                    .padding(.horizontal, 6).padding(.vertical, 2)
                                    .background(.white.opacity(0.10), in: Capsule())
                            }
                            if let e = profile.endorsed {
                                Label(e, systemImage: "checkmark.circle.fill")
                                    .font(.caption2.weight(.semibold)).foregroundStyle(.green)
                                    .padding(.horizontal, 6).padding(.vertical, 2)
                                    .background(.green.opacity(0.15), in: Capsule())
                            }
                        }
                    }
                    Spacer(minLength: 0)
                }
                HStack(spacing: 0) {
                    stat("bubble.left.fill", profile.said, "said")
                    stat("lock.fill", profile.whispersOut, "whispered")
                    stat("ear.fill", profile.whispersIn, "heard")
                    stat("brain.head.profile", profile.notes.count, "notes")
                }
                VStack(alignment: .leading, spacing: 3) {
                    HStack {
                        Text("Share of the conversation").font(.caption2).foregroundStyle(.secondary)
                        Spacer()
                        Text("\(Int((share * 100).rounded()))%").font(.caption2.monospacedDigit().weight(.semibold))
                    }
                    GeometryReader { geo in
                        ZStack(alignment: .leading) {
                            Capsule().fill(.white.opacity(0.08))
                            Capsule().fill(LinearGradient(colors: [color, color.opacity(0.6)], startPoint: .leading, endPoint: .trailing))
                                .frame(width: max(4, geo.size.width * share))
                        }
                    }
                    .frame(height: 6)
                }
                if !profile.lastLine.isEmpty {
                    Text("“\(profile.lastLine.prefix(150))\(profile.lastLine.count > 150 ? "…" : "")”")
                        .font(.caption).italic().foregroundStyle(.secondary)
                        .lineLimit(3).frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            .padding(14)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(
                LinearGradient(colors: [color.opacity(selected ? 0.34 : 0.20), color.opacity(0.05)], startPoint: .topLeading, endPoint: .bottomTrailing),
                in: RoundedRectangle(cornerRadius: 16))
            .overlay(RoundedRectangle(cornerRadius: 16).stroke(color.opacity(selected ? 0.9 : 0.25), lineWidth: selected ? 2 : 1))
            .scaleEffect(hover ? 1.015 : 1)
            .saturation(profile.state == "FAILED" ? 0.3 : 1)
            .contentShape(RoundedRectangle(cornerRadius: 16))
        }
        .buttonStyle(.plain)
        .onHover { h in withAnimation(.easeOut(duration: 0.15)) { hover = h } }
        .changeEffect(.shine, value: profile.said)
    }

    private func stat(_ icon: String, _ value: Int, _ label: String) -> some View {
        VStack(spacing: 1) {
            HStack(spacing: 4) {
                Image(systemName: icon).font(.caption2).foregroundStyle(.secondary)
                Text("\(value)").font(.system(size: 17, weight: .bold, design: .rounded)).contentTransition(.numericText())
            }
            Text(label).font(.caption2).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity)
    }
}

struct AgentDetail: View {
    @EnvironmentObject var store: Store
    let profile: AgentProfile
    let session: SessionInfo
    @Binding var probeRun: EngineRun?
    let close: () -> Void
    @State private var probeTokens = 0
    @State private var probeLLM = false

    var body: some View {
        let color = agentColor(profile.name)
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                HStack(alignment: .top) {
                    AvatarView(name: profile.name, size: 110, among: session.agents)
                        .shadow(color: color.opacity(0.6), radius: 14)
                    VStack(alignment: .leading, spacing: 4) {
                        Text(profile.name).font(.title2.weight(.bold))
                        Text(profile.role).font(.callout).foregroundStyle(.secondary)
                        StatePill(state: profile.state)
                    }
                    Spacer()
                    Button(action: close) { Image(systemName: "xmark.circle.fill").font(.title3).foregroundStyle(.secondary) }
                        .buttonStyle(.plain)
                }
                if !profile.summary.isEmpty {
                    block("Who they are") { Text(profile.summary).font(.callout) }
                }
                if !profile.partners.isEmpty {
                    block("Whispers with") {
                        ForEach(profile.partners, id: \.name) { p in
                            HStack(spacing: 8) {
                                AvatarView(name: p.name, size: 26, among: session.agents)
                                Text(p.name).font(.callout)
                                Spacer()
                                Text("\(p.count)").font(.callout.monospacedDigit().weight(.semibold))
                            }
                        }
                    }
                }
                let lines = store.publicEvents.filter { $0.actor == profile.name && $0.type == "message" }.suffix(3)
                if !lines.isEmpty {
                    block("Last things said") {
                        ForEach(Array(lines)) { ev in
                            VStack(alignment: .leading, spacing: 2) {
                                Text(ev.createdAt, format: .dateTime.hour().minute().second()).font(.caption2).foregroundStyle(.tertiary)
                                Text(ev.text).font(.callout).lineLimit(6).textSelection(.enabled)
                            }
                            .padding(8).frame(maxWidth: .infinity, alignment: .leading)
                            .background(color.opacity(0.10), in: RoundedRectangle(cornerRadius: 8))
                        }
                    }
                }
                block("Memory notes (\(profile.notes.count))") {
                    if profile.notes.isEmpty {
                        Text("None yet. An agent writes a note when its history no longer fits its prompt.")
                            .font(.caption).foregroundStyle(.secondary)
                    }
                    ForEach(Array(profile.notes.enumerated()), id: \.offset) { _, n in
                        Label { Text(n).font(.callout).textSelection(.enabled) } icon: { Image(systemName: "note.text").foregroundStyle(.pink) }
                    }
                }
                block("Recall probe") {
                    Text("Measures how much of this agent's history its prompt still contains.")
                        .font(.caption).foregroundStyle(.secondary)
                    Stepper("Budget: \(probeTokens == 0 ? "as recorded" : "\(probeTokens) tokens")", value: $probeTokens, in: 0...64_000, step: 4_000)
                    Toggle("Also ask the model", isOn: $probeLLM)
                    Button {
                        probeRun = store.probe(session, agent: profile.name, totalTokens: probeTokens, llm: probeLLM)
                    } label: { Label("Run probe", systemImage: "waveform.path.ecg") }
                        .disabled(!store.engineExists)
                }
            }
            .padding(16)
        }
        .background(
            LinearGradient(colors: [color.opacity(0.22), color.opacity(0.04)], startPoint: .top, endPoint: .bottom),
            in: RoundedRectangle(cornerRadius: 16))
        .overlay(RoundedRectangle(cornerRadius: 16).stroke(color.opacity(0.4)))
    }

    private func block<C: View>(_ title: String, @ViewBuilder content: () -> C) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(title.uppercased()).font(.caption2.weight(.bold)).foregroundStyle(.secondary)
            content()
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}
