import SwiftUI
import Charts

// One headline number on the dashboard; clicking it opens its details.
struct Tile: Identifiable {
    let id: String
    let title: String
    let value: String
    let note: String
    let icon: String
    let color: Color
    let explanation: String
    let related: [String]
}

struct ActivityBin: Identifiable {
    let id: String
    let start: Date
    let actor: String
    let count: Int
}

struct DashboardView: View {
    @EnvironmentObject var store: Store
    let session: SessionInfo
    @State private var selectedTile: String?
    @State private var selectedAgent: String?
    @State private var selectedTime: Date?
    @State private var selectedAction: String?
    @State private var showRaw = false
    @State private var filter = ""

    private var m: [String: Any] { store.metricsRaw }
    private func num(_ k: String) -> Double { (m[k] as? NSNumber)?.doubleValue ?? 0 }
    private func int(_ k: String) -> Int { Int(num(k)) }
    private func short(_ name: String) -> String { name.split(separator: " ").last.map(String.init) ?? name }
    private var hasFinal: Bool { !m.isEmpty }

    private var messages: [Ev] { store.publicEvents.filter { $0.type == "message" } }
    private var limits: [String: Any] { (jsonObject(atPath: session.path + "/session.json")?["budgets"] as? [String: Any]) ?? [:] }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                if !hasFinal {
                    Label("The engine writes its own numbers when the session ends. Until then this shows what can be counted from the events so far.",
                          systemImage: "clock").font(.caption).foregroundStyle(.secondary)
                }
                agentChips
                LazyVGrid(columns: [GridItem(.adaptive(minimum: 170), spacing: 10)], spacing: 10) {
                    ForEach(tiles) { t in TileView(tile: t, selected: selectedTile == t.id) {
                        withAnimation(.spring(response: 0.35, dampingFraction: 0.8)) { selectedTile = selectedTile == t.id ? nil : t.id }
                    } }
                }
                if let t = tiles.first(where: { $0.id == selectedTile }) { tileDetail(t) }

                HStack(alignment: .top, spacing: 12) {
                    card("Activity over time", "Click a bar to list what was said then") { activityChart }
                    card("Who did what", "Click an agent to focus the whole dashboard on it") { agentChart }
                }
                if let t = selectedTime { timeDetail(t) }
                HStack(alignment: .top, spacing: 12) {
                    card("Actions", "Click a row to highlight it") { actionsChart }.frame(maxWidth: 380)
                    card("Who whispered to whom", "Rows send, columns receive") { whisperMatrix }
                }
                if hasFinal {
                    HStack(alignment: .top, spacing: 12) {
                        card("Speed", "Median and 95th percentile, in seconds") { latencyChart }
                        card("Memory", "Summaries, carryover and the session-end pass") { memoryPanel }
                    }
                    DisclosureGroup("All \(store.metrics.count) raw metrics", isExpanded: $showRaw) {
                        TextField("Filter", text: $filter).textFieldStyle(.roundedBorder).frame(maxWidth: 260)
                        ForEach(store.metrics.filter { filter.isEmpty || $0.0.localizedCaseInsensitiveContains(filter) }, id: \.0) { row in
                            HStack {
                                Text(row.0).font(.caption.monospaced())
                                Spacer()
                                Text(row.1).font(.caption.monospaced().weight(.semibold)).lineLimit(1).textSelection(.enabled)
                            }
                        }
                    }
                    .padding(12).background(.quaternary.opacity(0.4), in: RoundedRectangle(cornerRadius: 10))
                }
            }
            .padding(6)
        }
    }

    // MARK: agent filter

    private var agentChips: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 8) {
                chip("Everyone", selected: selectedAgent == nil, color: .accentColor) { selectedAgent = nil }
                ForEach(session.agents, id: \.self) { a in
                    Button {
                        withAnimation(.spring(response: 0.3, dampingFraction: 0.8)) { selectedAgent = selectedAgent == a ? nil : a }
                    } label: {
                        HStack(spacing: 5) {
                            AvatarView(name: a, size: 20, among: session.agents)
                            Text(short(a)).font(.caption.weight(.medium))
                        }
                        .padding(.horizontal, 8).padding(.vertical, 4)
                        .background(agentColor(a).opacity(selectedAgent == a ? 0.45 : 0.14), in: Capsule())
                        .overlay(Capsule().stroke(agentColor(a).opacity(selectedAgent == a ? 0.9 : 0), lineWidth: 1.5))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
    }

    private func chip(_ label: String, selected: Bool, color: Color, action: @escaping () -> Void) -> some View {
        Button(action: { withAnimation(.spring(response: 0.3, dampingFraction: 0.8)) { action() } }) {
            Text(label).font(.caption.weight(.medium))
                .padding(.horizontal, 10).padding(.vertical, 5)
                .background(color.opacity(selected ? 0.4 : 0.12), in: Capsule())
        }
        .buttonStyle(.plain)
    }

    // MARK: tiles

    private var tiles: [Tile] {
        let said = messages.filter { selectedAgent == nil || $0.actor == selectedAgent }.count
        let whispers = store.privateEvents.filter { selectedAgent == nil || $0.actor == selectedAgent }.count
        var out: [Tile] = [
            Tile(id: "said", title: "Public messages", value: "\(said)", note: selectedAgent.map { "by \(short($0))" } ?? "\(session.agents.count) agents",
                 icon: "bubble.left.and.bubble.right.fill", color: .blue,
                 explanation: "Messages said in the open, visible to every agent.", related: ["commits", "actions_by_type"]),
            Tile(id: "whispers", title: "Private messages", value: "\(whispers)", note: "notes and whispers",
                 icon: "lock.fill", color: .purple,
                 explanation: "Messages only the recipient can read. The public log shows that one was passed, never what it said.",
                 related: ["notes_sent_by_recipient", "private_text_leaks"]),
        ]
        guard hasFinal else { return out }
        let maxCalls = (limits["max_llm_calls"] as? NSNumber)?.intValue ?? 0
        out += [
            Tile(id: "calls", title: "Model calls", value: "\(int("llm_calls"))", note: maxCalls > 0 ? "of \(maxCalls) allowed" : "no limit set",
                 icon: "bolt.fill", color: .orange,
                 explanation: "Requests sent to the model: decisions, summaries and the session-end pass. A call limit ends the session when it is reached.",
                 related: ["llm_calls", "validation_retries", "process_errors", "llm_calls_at_goal"]),
            Tile(id: "tokens", title: "Tokens", value: compact(num("tokens_in") + num("tokens_out")),
                 note: "\(compact(num("tokens_in"))) in · \(compact(num("tokens_out"))) out", icon: "textformat.123", color: .teal,
                 explanation: "Text sent to and received from the model, in tokens. Input dominates because every turn sends the whole prompt.",
                 related: ["tokens_in", "tokens_out", "consolidation_tokens", "cost_usd"]),
            Tile(id: "speed", title: "Decision time", value: String(format: "%.1f s", num("decision_latency_p50_ms") / 1000),
                 note: String(format: "95%% under %.1f s", num("decision_latency_p95_ms") / 1000), icon: "timer", color: .indigo,
                 explanation: "How long the model takes for one agent decision. The median is typical; the 95th percentile shows the slow ones.",
                 related: ["decision_latency_p50_ms", "decision_latency_p95_ms", "decision_latency_avg_ms", "wake_latency_p95_ms"]),
            Tile(id: "retries", title: "Invalid answers", value: "\(int("validation_retries"))", note: "\(int("process_errors")) errors",
                 icon: "arrow.triangle.2.circlepath", color: int("validation_retries") > 0 ? .red : .green,
                 explanation: "Times the model's answer was not a valid action and had to be asked again. Many retries waste calls.",
                 related: ["validation_retries", "process_errors", "recovery_attempts", "apply_duplicates"]),
            Tile(id: "memory", title: "Memory notes", value: "\(int("memory_entries_total"))", note: "\(int("memory_consolidations")) summaries · \(int("memory_supersessions")) replaced",
                 icon: "brain.head.profile", color: .pink,
                 explanation: "Notes agents wrote to summarise history that no longer fits their prompt. A newer note can replace an older one.",
                 related: ["memory_entries_total", "memory_consolidations", "memory_supersessions", "retrieval_candidates", "retrieval_selected", "carryover_entries_appended"]),
        ]
        if m["goal_reached"] != nil {
            let reached = (m["goal_reached"] as? Bool) ?? false
            out.append(Tile(id: "goal", title: "Goal", value: reached ? "Reached" : "Not reached",
                            note: reached ? "after \(int("llm_calls_at_goal")) calls" : "best: \(int("goal_best_endorsements")) endorsements",
                            icon: reached ? "checkmark.seal.fill" : "target", color: reached ? .green : .orange,
                            explanation: "Whether the session's goal was met, and how many model calls it took to get there.",
                            related: ["goal_reached", "llm_calls_at_goal", "events_at_goal", "goal_endorsers", "goal_best_endorsements", "closing_turns_run"]))
        }
        return out
    }

    private func compact(_ v: Double) -> String {
        if v >= 1_000_000 { return String(format: "%.1fM", v / 1_000_000) }
        if v >= 1_000 { return String(format: "%.1fk", v / 1_000) }
        return String(Int(v))
    }

    private func tileDetail(_ t: Tile) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Label(t.title, systemImage: t.icon).font(.headline).foregroundStyle(t.color)
            Text(t.explanation).font(.callout).foregroundStyle(.secondary)
            ForEach(t.related.filter { m[$0] != nil }, id: \.self) { k in
                HStack {
                    Text(k).font(.caption.monospaced())
                    Spacer()
                    Text(compactJSON(m[k])).font(.caption.monospaced().weight(.semibold)).textSelection(.enabled)
                }
            }
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(t.color.opacity(0.10), in: RoundedRectangle(cornerRadius: 10))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(t.color.opacity(0.35)))
        .transition(.move(edge: .top).combined(with: .opacity))
    }

    // MARK: charts

    private func card<C: View>(_ title: String, _ hint: String, @ViewBuilder content: () -> C) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(title).font(.subheadline.weight(.semibold))
            Text(hint).font(.caption2).foregroundStyle(.tertiary)
            content()
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(.quaternary.opacity(0.4), in: RoundedRectangle(cornerRadius: 10))
    }

    private var binSeconds: Double {
        let all = messages + store.privateEvents
        guard let lo = all.map(\.createdAt).min(), let hi = all.map(\.createdAt).max() else { return 30 }
        return max(10, (hi.timeIntervalSince(lo) / 28).rounded(.up))
    }

    private var bins: [ActivityBin] {
        let all = (messages + store.privateEvents).filter { selectedAgent == nil || $0.actor == selectedAgent }
        guard let lo = (messages + store.privateEvents).map(\.createdAt).min() else { return [] }
        let w = binSeconds
        var counts: [String: (Date, String, Int)] = [:]
        for ev in all {
            let i = floor(ev.createdAt.timeIntervalSince(lo) / w)
            let start = lo.addingTimeInterval(i * w)
            let key = "\(Int(i))|\(ev.actor)"
            counts[key] = (start, ev.actor, (counts[key]?.2 ?? 0) + 1)
        }
        return counts.map { ActivityBin(id: $0.key, start: $0.value.0, actor: $0.value.1, count: $0.value.2) }.sorted { $0.start < $1.start }
    }

    private var activityChart: some View {
        Chart(bins) { b in
            BarMark(x: .value("Time", b.start, unit: .second), y: .value("Messages", b.count), width: .fixed(9))
                .foregroundStyle(agentColor(b.actor))
                .opacity(selectedTime == nil || binStart(selectedTime!) == b.start ? 1 : 0.35)
        }
        .chartXSelection(value: $selectedTime)
        .chartYAxis { AxisMarks(values: .automatic(desiredCount: 3)) }
        .frame(height: 170)
    }

    private func binStart(_ t: Date) -> Date? {
        bins.map(\.start).min { abs($0.timeIntervalSince(t)) < abs($1.timeIntervalSince(t)) }
    }

    private func timeDetail(_ t: Date) -> some View {
        let start = binStart(t) ?? t
        let w = binSeconds
        let evs = (messages + store.privateEvents)
            .filter { $0.createdAt >= start && $0.createdAt < start.addingTimeInterval(w) && (selectedAgent == nil || $0.actor == selectedAgent) }
            .sorted { $0.createdAt < $1.createdAt }
        return VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text("At \(start.formatted(date: .omitted, time: .standard))").font(.subheadline.weight(.semibold))
                Spacer()
                Button("Close") { selectedTime = nil }.controlSize(.small)
            }
            if evs.isEmpty { Text("Nothing in this moment.").foregroundStyle(.secondary).font(.caption) }
            ForEach(evs) { ev in EventRow(ev: ev) }
        }
        .padding(12).background(.quaternary.opacity(0.4), in: RoundedRectangle(cornerRadius: 10))
    }

    private struct AgentStat: Identifiable {
        let id: String
        let agent: String
        let kind: String
        let count: Int
    }

    private var agentStats: [AgentStat] {
        var out: [AgentStat] = []
        for a in session.agents {
            out.append(AgentStat(id: a + "s", agent: a, kind: "Said", count: messages.filter { $0.actor == a }.count))
            out.append(AgentStat(id: a + "o", agent: a, kind: "Whispered", count: store.privateEvents.filter { $0.actor == a }.count))
            out.append(AgentStat(id: a + "i", agent: a, kind: "Was whispered to", count: store.privateEvents.filter { $0.stream == "private:" + a }.count))
        }
        return out
    }

    private var agentChart: some View {
        let selection = Binding<String?>(
            get: { selectedAgent.map(short) },
            set: { picked in
                guard let picked, let full = session.agents.first(where: { short($0) == picked }) else { return }
                withAnimation(.spring(response: 0.3, dampingFraction: 0.8)) { selectedAgent = selectedAgent == full ? nil : full }
            })
        return Chart(agentStats) { s in
            BarMark(x: .value("Agent", short(s.agent)), y: .value("Count", s.count))
                .foregroundStyle(by: .value("Kind", s.kind))
                .position(by: .value("Kind", s.kind))
                .opacity(selectedAgent == nil || selectedAgent == s.agent ? 1 : 0.3)
        }
        .chartForegroundStyleScale(["Said": Color.blue, "Whispered": Color.purple, "Was whispered to": Color.pink])
        .chartXSelection(value: selection)
        .frame(height: 170)
    }

    private var actionCounts: [(String, Int)] {
        if let a = m["actions_by_type"] as? [String: Any] {
            return a.compactMap { k, v in (v as? NSNumber).map { (k, $0.intValue) } }.sorted { $0.1 > $1.1 }
        }
        return [("say", messages.count), ("whisper / note", store.privateEvents.count), ("change_state", store.stateEvents.count)].filter { $0.1 > 0 }
    }

    private var actionsChart: some View {
        let palette: [Color] = [.blue, .purple, .green, .orange, .gray, .pink, .teal]
        let rows = actionCounts
        return HStack(spacing: 14) {
            Chart(Array(rows.enumerated()), id: \.offset) { i, row in
                SectorMark(angle: .value("Count", row.1), innerRadius: .ratio(0.58), angularInset: 1.5)
                    .foregroundStyle(palette[i % palette.count])
                    .opacity(selectedAction == nil || selectedAction == row.0 ? 1 : 0.25)
            }
            .frame(width: 130, height: 130)
            VStack(alignment: .leading, spacing: 4) {
                ForEach(Array(rows.enumerated()), id: \.offset) { i, row in
                    Button {
                        withAnimation(.easeOut(duration: 0.2)) { selectedAction = selectedAction == row.0 ? nil : row.0 }
                    } label: {
                        HStack(spacing: 6) {
                            Circle().fill(palette[i % palette.count]).frame(width: 9, height: 9)
                            Text(row.0).font(.caption)
                            Spacer()
                            Text("\(row.1)").font(.caption.monospacedDigit().weight(.semibold))
                        }
                        .padding(.vertical, 2).padding(.horizontal, 6)
                        .background(selectedAction == row.0 ? palette[i % palette.count].opacity(0.2) : .clear, in: RoundedRectangle(cornerRadius: 5))
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                }
            }
        }
    }

    private var whisperMatrix: some View {
        let agents = session.agents
        func count(_ from: String, _ to: String) -> Int {
            store.privateEvents.filter { $0.actor == from && $0.stream == "private:" + to }.count
        }
        let peak = max(1, agents.flatMap { f in agents.map { count(f, $0) } }.max() ?? 1)
        return Grid(horizontalSpacing: 3, verticalSpacing: 3) {
            GridRow {
                Text("")
                ForEach(agents, id: \.self) { a in AvatarView(name: a, size: 20, among: agents).help(a) }
            }
            ForEach(agents, id: \.self) { from in
                GridRow {
                    HStack(spacing: 4) {
                        AvatarView(name: from, size: 20, among: agents)
                        Text(short(from)).font(.caption2).lineLimit(1)
                    }
                    .frame(width: 104, alignment: .leading)
                    ForEach(agents, id: \.self) { to in
                        let c = count(from, to)
                        Button {
                            withAnimation(.spring(response: 0.3, dampingFraction: 0.8)) { selectedAgent = c > 0 ? from : selectedAgent }
                        } label: {
                            Text(c > 0 ? "\(c)" : "").font(.caption2.monospacedDigit().weight(.semibold)).foregroundStyle(.white)
                                .frame(width: 26, height: 22)
                                .background(from == to ? Color.gray.opacity(0.08) : Color.purple.opacity(c == 0 ? 0.07 : 0.25 + 0.7 * Double(c) / Double(peak)),
                                            in: RoundedRectangle(cornerRadius: 4))
                        }
                        .buttonStyle(.plain)
                        .help(c > 0 ? "\(from) → \(to): \(c)" : "")
                    }
                }
            }
        }
    }

    private var latencyChart: some View {
        let rows: [(String, String, Double)] = [
            ("Decision", "Median", num("decision_latency_p50_ms") / 1000), ("Decision", "95th", num("decision_latency_p95_ms") / 1000),
            ("Summary", "Median", num("consolidation_latency_p50_ms") / 1000), ("Summary", "95th", num("consolidation_latency_p95_ms") / 1000),
            ("Wake-up", "Median", num("wake_latency_p50_ms") / 1000), ("Wake-up", "95th", num("wake_latency_p95_ms") / 1000),
        ]
        return Chart(Array(rows.enumerated()), id: \.offset) { _, r in
            BarMark(x: .value("Seconds", r.2), y: .value("Step", r.0))
                .foregroundStyle(by: .value("Measure", r.1))
                .position(by: .value("Measure", r.1))
                .annotation(position: .trailing) { Text(String(format: "%.1f", r.2)).font(.caption2).foregroundStyle(.secondary) }
        }
        .chartForegroundStyleScale(["Median": Color.indigo, "95th": Color.orange])
        .frame(height: 150)
    }

    private var memoryPanel: some View {
        let cand = max(num("retrieval_candidates"), 1)
        let outcomes: [(String, Int, Color)] = [
            ("ran", int("end_pass_ran"), .green), ("repaired", int("end_pass_repaired"), .mint), ("nothing to do", int("end_pass_nothing_to_do"), .gray),
            ("skipped (budget)", int("end_pass_skipped_budget"), .orange), ("failed", int("end_pass_failed"), .red), ("timed out", int("end_pass_timeout"), .pink),
        ].filter { $0.1 > 0 }
        return VStack(alignment: .leading, spacing: 10) {
            VStack(alignment: .leading, spacing: 3) {
                Text("History shown to agents: \(Int(num("retrieval_selected"))) of \(Int(num("retrieval_candidates"))) items").font(.caption)
                ProgressView(value: min(1, num("retrieval_selected") / cand)).tint(.teal)
            }
            VStack(alignment: .leading, spacing: 3) {
                Text("Session-end pass, per agent").font(.caption)
                if outcomes.isEmpty {
                    Text("did not run").font(.caption2).foregroundStyle(.secondary)
                } else {
                    HStack(spacing: 2) {
                        ForEach(outcomes, id: \.0) { o in
                            Text("\(o.1)").font(.caption2.weight(.bold)).foregroundStyle(.white)
                                .frame(maxWidth: .infinity).frame(height: 20)
                                .background(o.2, in: RoundedRectangle(cornerRadius: 4))
                                .layoutPriority(Double(o.1))
                                .help(o.0)
                        }
                    }
                    Text(outcomes.map { "\($0.1) \($0.0)" }.joined(separator: " · ")).font(.caption2).foregroundStyle(.secondary)
                }
            }
            HStack(spacing: 14) {
                stat("Carried over", int("carryover_entries_appended"))
                stat("Distilled", int("carryover_distilled"))
                stat("Private text repeated in public", int("private_text_leaks"))
            }
        }
    }

    private func stat(_ label: String, _ value: Int) -> some View {
        VStack(alignment: .leading, spacing: 1) {
            Text("\(value)").font(.title3.weight(.semibold).monospacedDigit())
            Text(label).font(.caption2).foregroundStyle(.secondary)
        }
    }
}

struct TileView: View {
    let tile: Tile
    let selected: Bool
    let action: () -> Void
    @State private var hover = false

    var body: some View {
        Button(action: action) {
            VStack(alignment: .leading, spacing: 4) {
                HStack {
                    Image(systemName: tile.icon).foregroundStyle(tile.color)
                    Text(tile.title).font(.caption).foregroundStyle(.secondary)
                    Spacer()
                    Image(systemName: "chevron.down").font(.caption2).foregroundStyle(.tertiary).rotationEffect(.degrees(selected ? 180 : 0))
                }
                Text(tile.value).font(.system(size: 26, weight: .bold, design: .rounded)).contentTransition(.numericText())
                Text(tile.note).font(.caption2).foregroundStyle(.secondary).lineLimit(1)
            }
            .padding(11)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(tile.color.opacity(selected ? 0.18 : (hover ? 0.12 : 0.07)), in: RoundedRectangle(cornerRadius: 10))
            .overlay(RoundedRectangle(cornerRadius: 10).stroke(tile.color.opacity(selected ? 0.7 : 0.15), lineWidth: selected ? 1.5 : 1))
            .scaleEffect(hover ? 1.02 : 1)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .onHover { h in withAnimation(.easeOut(duration: 0.15)) { hover = h } }
    }
}
