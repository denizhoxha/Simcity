import SwiftUI
import AppKit

@main
struct CorridorApp: App {
    @StateObject private var store = Store()

    init() {
        // Needed when the binary is run outside an .app bundle.
        NSApplication.shared.setActivationPolicy(.regular)
        NSApplication.shared.activate(ignoringOtherApps: true)
    }

    var body: some Scene {
        WindowGroup("Corridor") {
            RootView()
                .environmentObject(store)
                .frame(minWidth: 1100, minHeight: 700)
                .onAppear {
                    store.start()
                    Task { await EngineManager.shared.refresh() }
                }
                .onReceive(NotificationCenter.default.publisher(for: NSApplication.willTerminateNotification)) { _ in
                    store.stopAll()
                }
        }
        // A large window by default; the window's green button still offers full screen.
        .defaultSize(width: 1500, height: 960)
        Settings {
            SettingsView().environmentObject(store)
        }
    }
}

struct RootView: View {
    @EnvironmentObject var store: Store
    @ObservedObject private var engine = EngineManager.shared
    @State private var showNew = false
    @State private var showCast = false
    @State private var newCastPath = ""
    @State private var sessionToDelete: SessionInfo?

    var body: some View {
        NavigationSplitView {
            List(selection: Binding(get: { store.selectedID }, set: { store.select($0) })) {
                Section("Sessions") {
                    ForEach(store.sessions) { s in
                        SessionRow(session: s, live: store.run(for: s.id)?.running ?? false)
                            .tag(s.id)
                            .transition(.move(edge: .top).combined(with: .opacity))
                            .contextMenu {
                                Button(role: .destructive) {
                                    sessionToDelete = s
                                } label: {
                                    Label("Delete…", systemImage: "trash")
                                }
                            }
                    }
                }
            }
            .animation(.spring(response: 0.45, dampingFraction: 0.8), value: store.sessions.map(\.id))
            .navigationSplitViewColumnWidth(min: 250, ideal: 290)
            .safeAreaInset(edge: .bottom) {
                VStack(spacing: 6) {
                    if store.isDeleting {
                        HStack(spacing: 6) {
                            ProgressView().controlSize(.small)
                            Text("Deleting session…").font(.caption).foregroundStyle(.secondary)
                        }
                    }
                    EngineBadge()
                    Button {
                        showNew = true
                    } label: {
                        Label("New session", systemImage: "plus").frame(maxWidth: .infinity)
                    }
                    .buttonStyle(.borderedProminent)
                    .disabled(!store.engineExists)
                    Button {
                        showCast = true
                    } label: {
                        Label("New cast", systemImage: "theatermasks").frame(maxWidth: .infinity)
                    }
                }
                .padding(10)
            }
        } detail: {
            if !store.folderReady {
                ContentUnavailableView("Waiting for folder access",
                                       systemImage: "folder.badge.questionmark",
                                       description: Text("macOS may be asking whether Corridor can read \(store.dataDir). Answer that prompt to continue."))
            } else if let s = store.selected {
                SessionDetail(session: s)
            } else {
                ContentUnavailableView("No session selected",
                                       systemImage: "bubble.left.and.bubble.right",
                                       description: Text("Pick a session on the left, or start a new one."))
            }
        }
        .sheet(isPresented: $showNew) { NewSessionSheet(isPresented: $showNew, initialCast: newCastPath) }
        .sheet(isPresented: $showCast) {
            CastBuilderSheet(isPresented: $showCast) { path in
                newCastPath = path
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { showNew = true }
            }
        }
        .alert("Problem", isPresented: Binding(get: { store.lastError != nil }, set: { if !$0 { store.lastError = nil } })) {
            Button("OK") { store.lastError = nil }
        } message: { Text(store.lastError ?? "") }
        .confirmationDialog(
            "Delete session?",
            isPresented: Binding(get: { sessionToDelete != nil }, set: { if !$0 { sessionToDelete = nil } }),
            titleVisibility: .visible) {
            Button("Delete", role: .destructive) {
                if let s = sessionToDelete { store.deleteSession(s) }
                sessionToDelete = nil
            }
            Button("Cancel", role: .cancel) { }
        } message: {
            if let s = sessionToDelete {
                let live = store.run(for: s.id)?.running ?? false
                Text("""
                \(s.id), created \(s.createdAt.formatted(date: .abbreviated, time: .shortened)).

                This removes the session folder and all of its data — events, decisions, checkpoints, projections, memory and artifacts — permanently. It cannot be undone.\(live ? "\n\nThe session is running; Corridor will stop the engine first." : "")
                """)
            }
        }
    }
}

struct StateBadge: View {
    let state: String
    let live: Bool
    @State private var pulse = false
    var body: some View {
        let (label, color): (String, Color) = {
            if live { return ("LIVE", .green) }
            switch state {
            case "COMPLETED": return ("DONE", .secondary)
            case "RUNNING": return ("PAUSED", .orange)
            default: return (state, .secondary)
            }
        }()
        HStack(spacing: 4) {
            if live {
                Circle().fill(.green).frame(width: 6, height: 6)
                    .scaleEffect(pulse ? 1.5 : 0.8).opacity(pulse ? 0.5 : 1)
            }
            Text(label).font(.caption2.weight(.semibold))
        }
        .padding(.horizontal, 6).padding(.vertical, 2)
        .background(color.opacity(0.18), in: Capsule())
        .foregroundStyle(color)
        .onAppear { withAnimation(.easeInOut(duration: 0.8).repeatForever(autoreverses: true)) { pulse = true } }
    }
}

struct SessionRow: View {
    let session: SessionInfo
    let live: Bool
    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack {
                Text(session.createdAt, format: .dateTime.day().month().hour().minute())
                    .font(.subheadline.weight(.medium))
                Spacer()
                StateBadge(state: session.state, live: live)
            }
            Text(session.topic).font(.caption).foregroundStyle(.secondary).lineLimit(2)
            Text("\(session.agents.count) agents" + (session.goalSummary.isEmpty ? "" : " · goal") + (session.human.map { " · \($0.name) seated" } ?? ""))
                .font(.caption2).foregroundStyle(.tertiary)
        }
        .padding(.vertical, 2)
    }
}

struct SessionDetail: View {
    @EnvironmentObject var store: Store
    let session: SessionInfo
    @State private var tab = 5

    var body: some View {
        let run = store.run(for: session.id)
        let live = run?.running ?? false
        VStack(spacing: 0) {
            VStack(alignment: .leading, spacing: 6) {
                HStack(alignment: .firstTextBaseline) {
                    Text(session.id).font(.headline).lineLimit(1).truncationMode(.middle)
                    StateBadge(state: session.state, live: live)
                    Spacer()
                    if live, let run {
                        Button(role: .destructive) { store.stop(run) } label: { Label("Stop", systemImage: "stop.fill") }
                            .help("Stops gracefully; the session can be resumed.")
                    } else if session.state != "COMPLETED" {
                        Button { store.resume(session) } label: { Label("Resume", systemImage: "play.fill") }
                            .disabled(!store.engineExists)
                    }
                    Button { NSWorkspace.shared.open(URL(fileURLWithPath: session.path)) } label: {
                        Label("Show files", systemImage: "folder")
                    }
                }
                Text(session.topic).font(.callout).foregroundStyle(.secondary).lineLimit(3)
                if !session.goalSummary.isEmpty {
                    GoalBar(session: session)
                }
            }
            .padding(12)
            Divider()
            TabView(selection: $tab) {
                StageView(session: session).tabItem { Text("Stage") }.tag(5)
                TranscriptView(rooms: session.activeRooms, playerView: session.playerView).tabItem { Text("Conversation") }.tag(0)
                StateView(session: session).tabItem { Text("Session & whiteboard") }.tag(1)
                AgentsView(session: session).tabItem { Text("Agents") }.tag(2)
                DashboardView(session: session).tabItem { Text("Dashboard") }.tag(3)
                LogView(run: run, sessionID: session.id).tabItem { Text("Engine log") }.tag(4)
            }
            .padding(8)
            if session.human != nil {
                SeatPanel(session: session)
            }
        }
    }
}

struct GoalBar: View {
    @EnvironmentObject var store: Store
    let session: SessionInfo
    var body: some View {
        let tally = store.goalTally
        let reached = store.systemEvents.contains { $0.type == "goal_reached" }
        HStack(spacing: 10) {
            Image(systemName: reached ? "checkmark.seal.fill" : "target")
                .foregroundStyle(reached ? .green : .accentColor)
                .symbolEffect(.bounce, value: reached)
            Text("Goal: \(session.goalSummary)").font(.callout)
            ForEach(tally, id: \.value) { t in
                Text("\(t.value): \(t.agents.count)\(session.goalNeeded > 1 ? " of \(session.goalNeeded)" : "")")
                    .font(.caption.weight(.medium))
                    .padding(.horizontal, 7).padding(.vertical, 2)
                    .background(Color.accentColor.opacity(0.15), in: Capsule())
                    .contentTransition(.numericText())
                    .transition(.scale.combined(with: .opacity))
                    .help(t.agents.joined(separator: ", "))
            }
            if reached { Text("reached").font(.caption.weight(.semibold)).foregroundStyle(.green).transition(.scale.combined(with: .opacity)) }
            Spacer()
        }
        .animation(.spring(response: 0.4, dampingFraction: 0.7), value: tally.map { $0.agents.count })
        .animation(.spring(response: 0.4, dampingFraction: 0.6), value: reached)
    }
}

struct TranscriptView: View {
    @EnvironmentObject var store: Store
    var rooms: [RoomInfo] = []
    /// A person is seated: private messages are limited to their own.
    var playerView = false
    @State private var showPrivate = false
    @State private var follow = true
    @State private var room: String?

    var merged: [Ev] {
        var all = store.publicEvents.filter { room == nil || $0.room == room } + store.systemEvents
        if showPrivate || playerView {
            let members = rooms.first { $0.id == room }?.members
            all += store.privateEvents.filter { ev in
                guard let members else { return true }
                return members.contains(ev.actor) && members.contains(ev.stream.replacingOccurrences(of: "private:", with: ""))
            }
        }
        return all.sorted { $0.createdAt < $1.createdAt }
    }

    var body: some View {
        let events = merged
        VStack(spacing: 6) {
            if !rooms.isEmpty {
                HStack(spacing: 8) {
                    roomChip("All rooms", id: nil, count: store.publicEvents.filter { $0.type == "message" }.count)
                    ForEach(rooms) { r in
                        roomChip(r.id, id: r.id, count: store.publicEvents.filter { $0.type == "message" && $0.room == r.id }.count)
                    }
                    Spacer()
                }
            }
            HStack {
                if playerView {
                    Label("Player view: you see your own private messages only, until the session ends", systemImage: "person.fill")
                        .font(.caption).foregroundStyle(.secondary)
                } else {
                    Toggle("Show private messages (observer view)", isOn: $showPrivate)
                }
                Toggle("Follow", isOn: $follow)
                Spacer()
                Text("\(store.publicEvents.filter { $0.type == "message" }.count) public · \(store.privateEvents.count) private")
                    .font(.caption).foregroundStyle(.secondary)
            }
            .toggleStyle(.checkbox)
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 10) {
                        ForEach(events) { ev in
                            EventRow(ev: ev).id(ev.id)
                                .transition(.asymmetric(
                                    insertion: .move(edge: .bottom).combined(with: .opacity).combined(with: .scale(scale: 0.96, anchor: .bottomLeading)),
                                    removal: .opacity))
                        }
                        Color.clear.frame(height: 1).id("bottom")
                    }
                    .padding(.horizontal, 6)
                    .animation(.spring(response: 0.5, dampingFraction: 0.8), value: events.count)
                }
                .onChange(of: events.count) {
                    if follow { withAnimation { proxy.scrollTo("bottom", anchor: .bottom) } }
                }
                .onAppear { proxy.scrollTo("bottom", anchor: .bottom) }
            }
            if events.isEmpty {
                Text("Nothing said yet.").foregroundStyle(.secondary).padding()
            }
        }
    }
}

extension TranscriptView {
    func roomChip(_ label: String, id: String?, count: Int) -> some View {
        Button {
            withAnimation(.spring(response: 0.3, dampingFraction: 0.8)) { room = id }
        } label: {
            HStack(spacing: 5) {
                Image(systemName: id == nil ? "square.grid.2x2" : "door.left.hand.open").font(.caption2)
                Text(label).font(.caption.weight(.medium))
                Text("\(count)").font(.caption2.monospacedDigit()).foregroundStyle(.secondary)
            }
            .padding(.horizontal, 9).padding(.vertical, 4)
            .background(Color.accentColor.opacity(room == id ? 0.4 : 0.12), in: Capsule())
        }
        .buttonStyle(.plain)
    }
}

func agentColor(_ name: String) -> Color {
    let palette: [Color] = [.blue, .purple, .teal, .orange, .pink, .indigo, .brown, .mint, .cyan, .red]
    var h = 5381
    for u in name.unicodeScalars { h = (h &* 33) &+ Int(u.value) }
    return palette[abs(h) % palette.count]
}

struct EventRow: View {
    let ev: Ev
    var body: some View {
        switch ev.type {
        case "message":
            bubble(title: ev.actor, text: ev.text, tint: agentColor(ev.actor), isPrivate: false)
        case "private_whisper", "private_note":
            let recipient = ev.stream.replacingOccurrences(of: "private:", with: "")
            bubble(title: "\(ev.actor) → \(recipient)  (\(ev.type == "private_note" ? "note" : "whisper"))",
                   text: ev.text, tint: .gray, isPrivate: true)
        case "private_whisper_stub", "private_note_stub":
            Label("\(ev.actor) \(ev.payload["stub"] as? String ?? "passes a private message")", systemImage: "lock")
                .font(.caption).foregroundStyle(.secondary)
        case "waiting_for":
            Label("The room waits for \(ev.payload["human"] as? String ?? ""), asked by \(ev.payload["asked_by"] as? String ?? "")", systemImage: "hourglass")
                .font(.caption.weight(.medium)).foregroundStyle(.orange)
                .frame(maxWidth: .infinity).padding(.vertical, 4)
        case "wait_closed":
            let who = ev.payload["human"] as? String ?? ""
            let line: String = {
                switch ev.payload["reason"] as? String ?? "" {
                case "answered": return "\(who) answered"
                case "passed": return "\(who) passed; the room carries on"
                case "left": return "\(who) left; the room carries on"
                default: return "\(who) did not answer in time; the room carries on"
                }
            }()
            banner(line, color: .secondary)
        case "goal_reached":
            banner("Goal reached: \(ev.payload["key"] as? String ?? "") = \(compactJSON(ev.payload["value"]))", color: .green)
        case "lifecycle":
            banner("Session \(ev.payload["to"] as? String ?? ""): \(ev.payload["reason"] as? String ?? "")", color: .secondary)
        default:
            banner("\(ev.type) \(compactJSON(ev.payload))", color: .secondary)
        }
    }

    func bubble(title: String, text: String, tint: Color, isPrivate: Bool) -> some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack(spacing: 6) {
                AvatarView(name: ev.actor, size: 22)
                if isPrivate { Image(systemName: "lock.fill").font(.caption2) }
                Text(title).font(.subheadline.weight(.semibold)).foregroundStyle(tint)
                if ev.stream.hasPrefix("room:") {
                    Text(ev.room).font(.caption2.weight(.semibold))
                        .padding(.horizontal, 6).padding(.vertical, 1)
                        .background(.white.opacity(0.12), in: Capsule())
                }
                Text(ev.createdAt, format: .dateTime.hour().minute().second())
                    .font(.caption2).foregroundStyle(.tertiary)
            }
            Text(text).textSelection(.enabled).frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(9)
        .background(tint.opacity(isPrivate ? 0.10 : 0.07), in: RoundedRectangle(cornerRadius: 8))
        .overlay(alignment: .leading) {
            RoundedRectangle(cornerRadius: 2).fill(tint).frame(width: 3)
        }
    }

    func banner(_ text: String, color: Color) -> some View {
        Text(text).font(.caption.weight(.medium)).foregroundStyle(color)
            .frame(maxWidth: .infinity).padding(.vertical, 4)
    }
}

struct StateView: View {
    @EnvironmentObject var store: Store
    let session: SessionInfo

    private var facts: [(String, String)] {
        let cfg = jsonObject(atPath: session.path + "/session.json") ?? [:]
        let budgets = cfg["budgets"] as? [String: Any] ?? [:]
        func limit(_ k: String, _ unit: String) -> String? {
            guard let v = (budgets[k] as? NSNumber)?.doubleValue, v > 0 else { return nil }
            return "\(v == v.rounded() ? String(Int(v)) : String(v)) \(unit)"
        }
        let limits = [limit("max_llm_calls", "calls"), limit("max_tokens", "tokens"), limit("max_cost_usd", "USD"), limit("max_wall_clock_sec", "seconds")].compactMap { $0 }
        let ended = store.systemEvents.last { $0.type == "lifecycle" }?.payload["reason"] as? String
        var out: [(String, String)] = [
            ("Status", session.state == "COMPLETED" ? "Finished" : (store.run(for: session.id)?.running == true ? "Running" : "Paused")),
        ]
        if let ended { out.append(("Ended because", ended)) }
        out += [
            ("Agents", session.agents.joined(separator: ", ")),
            ("Seated person", session.human.map { h in "\(h.name)\(h.role.isEmpty ? "" : ", \(h.role)") · \(h.camouflaged ? "camouflaged (agents are not told)" : "disclosed") · rooms wait \(h.waitSeconds) s" } ?? "none"),
            ("Rooms", session.activeRooms.isEmpty ? "one shared room" : session.activeRooms.map { "\($0.id): \($0.members.joined(separator: ", "))" }.joined(separator: "\n")),
            ("Limits", limits.isEmpty ? "none" : limits.joined(separator: " · ")),
            ("Goal", session.goalSummary.isEmpty ? "none" : session.goalSummary),
            ("Private messages", (cfg["private_channel"] as? Bool ?? true) ? "on" : "off"),
            ("Carryover memory", session.carryover ? "on" : "off"),
            ("Same key changed twice", (cfg["conflict_policy"] as? String ?? "lww") == "reject" ? "later write rejected" : "last writer wins"),
        ]
        if let pb = cfg["prompt_budget"] as? [String: Any], let total = (pb["total_tokens"] as? NSNumber)?.intValue, total > 0 {
            out.append(("Prompt budget", "\(total) tokens"))
        }
        return out
    }

    var body: some View {
        List {
            Section("Session") {
                ForEach(facts, id: \.0) { f in
                    HStack(alignment: .top) {
                        Text(f.0).foregroundStyle(.secondary).frame(width: 170, alignment: .leading)
                        Text(f.1).textSelection(.enabled)
                        Spacer()
                    }
                }
            }
            if !session.goalKey.isEmpty {
                Section("Goal progress") {
                    if store.goalTally.isEmpty {
                        Text("Nobody has endorsed an outcome yet.").foregroundStyle(.secondary)
                    }
                    ForEach(store.goalTally, id: \.value) { t in
                        HStack {
                            Text(t.value).font(.body.weight(.semibold))
                            ProgressView(value: min(1, Double(t.agents.count) / Double(max(session.goalNeeded, 1)))).frame(width: 140).tint(.green)
                            Text("\(t.agents.count) of \(max(session.goalNeeded, 1))").monospacedDigit()
                            HStack(spacing: -4) { ForEach(t.agents, id: \.self) { a in AvatarView(name: a, size: 22, among: session.agents).help(a) } }
                            Spacer()
                        }
                    }
                }
            }
            Section("Whiteboard (shared state)") {
                if store.stateEntries.isEmpty {
                    VStack(alignment: .leading, spacing: 4) {
                        Label("Nothing on the whiteboard yet", systemImage: "tray")
                        Text("Think of the shared state as a whiteboard in the room. Talking does not change it. An agent has to walk up and write a line on it, such as \"decision = province\", and then everyone can see that line.\n\nIn this session the agents only talked and whispered; nobody wrote anything down. That is normal. It fills up when a session has a goal, because agents then record which outcome they support.")
                            .font(.callout).foregroundStyle(.secondary)
                    }
                    .padding(.vertical, 4)
                }
                ForEach(store.stateEntries) { e in
                    HStack {
                        Text(e.key).font(.body.monospaced())
                        Spacer()
                        Text(e.value).font(.body.monospaced().weight(.semibold))
                        HStack(spacing: 4) {
                            if e.writer != "system" { AvatarView(name: e.writer, size: 20, among: session.agents) }
                            Text(e.writer).font(.caption).foregroundStyle(.secondary)
                        }
                        .frame(width: 190, alignment: .trailing)
                    }
                }
            }
            if !store.stateEvents.isEmpty {
                Section("History") {
                    ForEach(store.stateEvents.reversed()) { ev in
                        HStack {
                            Text("#\(ev.seq)").font(.caption.monospaced()).foregroundStyle(.secondary).frame(width: 36, alignment: .leading)
                            Text(ev.actor).frame(width: 170, alignment: .leading)
                            Text("\(ev.payload["key"] as? String ?? "") = \(compactJSON(ev.payload["value"]))").font(.callout.monospaced())
                            Spacer()
                            Text(ev.createdAt, format: .dateTime.hour().minute().second()).font(.caption).foregroundStyle(.tertiary)
                        }
                    }
                }
            }
        }
    }
}

struct LogView: View {
    @EnvironmentObject var store: Store
    let run: EngineRun?
    let sessionID: String
    var body: some View {
        if let run, run.running || store.savedLog(for: sessionID) == nil {
            LogBody(run: run)
        } else if let text = store.savedLog(for: sessionID) {
            ScrollView {
                Text(text).font(.caption.monospaced()).textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading).padding(6)
            }
            .background(Color(nsColor: .textBackgroundColor), in: RoundedRectangle(cornerRadius: 6))
        } else {
            ContentUnavailableView {
                Label("No engine log for this session", systemImage: "terminal")
            } description: {
                Text("The log is what the engine itself printed while running: how it started, its limits, and why it stopped. It is kept for sessions started from this app. This session was started somewhere else, or before the app kept logs.\n\nWhat the agents said and did is on the Stage, Conversation and Dashboard tabs.")
            }
        }
    }
}

struct LogBody: View {
    @ObservedObject var run: EngineRun
    var body: some View {
        ScrollView {
            Text(run.log).font(.caption.monospaced()).textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading).padding(6)
        }
        .background(Color(nsColor: .textBackgroundColor), in: RoundedRectangle(cornerRadius: 6))
    }
}

struct NewSessionSheet: View {
    @EnvironmentObject var store: Store
    @Binding var isPresented: Bool
    var initialCast: String = ""
    @State private var form = NewSessionForm()
    @State private var agents: [String] = []
    @State private var casts: [CastFolder] = []

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Text("New session").font(.title2.weight(.semibold)).padding([.top, .horizontal], 16)
            Form {
                Section("Cast") {
                    Picker("Personas", selection: $form.castPath) {
                        ForEach(casts) { c in Text(c.name).tag(c.path) }
                    }
                    .onChange(of: form.castPath) { loadCast() }
                }
                Section("Topic") {
                    TextEditor(text: $form.topic).frame(height: 90).font(.callout)
                }
                Section("Agents (\(form.selectedAgents.count) of \(agents.count))") {
                    LazyVGrid(columns: [GridItem(.adaptive(minimum: 190), alignment: .leading)], alignment: .leading) {
                        ForEach(agents, id: \.self) { a in
                            Toggle(a, isOn: Binding(
                                get: { form.selectedAgents.contains(a) },
                                set: { on in if on { form.selectedAgents.insert(a) } else { form.selectedAgents.remove(a) } }))
                        }
                    }
                    if agents.isEmpty { Text("No persona folders found in \(form.castPath)").foregroundStyle(.secondary) }
                }
                Section("Rooms") {
                    if !store.engineSupportsRooms {
                        Label("The installed engine does not support rooms yet. They arrive with the next engine release.", systemImage: "info.circle")
                            .font(.caption).foregroundStyle(.secondary)
                    } else {
                        Toggle("Split the agents into rooms", isOn: $form.useRooms)
                        if form.useRooms {
                            Text("Agents only hear and speak in their own rooms. An agent in two rooms carries news between them.")
                                .font(.caption).foregroundStyle(.secondary)
                            HStack {
                                Button("Split evenly, rooms of 4") { withAnimation(.spring) { form.autoSplit(agents: agents.filter(form.selectedAgents.contains), size: 4) } }
                                Button("Add room") { withAnimation(.spring) { form.rooms.append(RoomDraft(name: "room-\(form.rooms.count + 1)")) } }
                            }
                            ForEach($form.rooms) { $room in
                                VStack(alignment: .leading, spacing: 6) {
                                    HStack {
                                        TextField("Room name", text: $room.name).frame(maxWidth: 220)
                                        Text("\(room.members.intersection(form.selectedAgents).count) members").font(.caption).foregroundStyle(.secondary)
                                        Spacer()
                                        Button(role: .destructive) {
                                            withAnimation(.spring) { form.rooms.removeAll { $0.id == room.id } }
                                        } label: { Image(systemName: "trash") }.buttonStyle(.borderless)
                                    }
                                    FlowChips(agents: agents.filter(form.selectedAgents.contains), selected: $room.members)
                                }
                                .padding(.vertical, 2)
                            }
                            Toggle("Allow whispers between agents who share no room", isOn: $form.privateAcrossRooms)
                            if let problem = form.roomsProblem(agents: agents) {
                                Label(problem, systemImage: "exclamationmark.triangle.fill").font(.caption).foregroundStyle(.orange)
                            }
                        }
                    }
                }
                Section("Take a seat") {
                    if !store.engineSupportsHumans {
                        Label("The installed engine cannot seat a person yet. That arrives with the next engine release.", systemImage: "info.circle")
                            .font(.caption).foregroundStyle(.secondary)
                    } else {
                        Toggle("Join this session yourself", isOn: $form.seatOn)
                        if form.seatOn {
                            Text("You take part like any agent: speak, whisper, endorse, or stay silent. When an agent names you in a room, the room waits for your answer, then carries on.")
                                .font(.caption).foregroundStyle(.secondary)
                            TextField("Your name", text: $form.seatName)
                            TextField("Your role (optional)", text: $form.seatRole)
                            Picker("The agents", selection: $form.seatCamouflaged) {
                                Text("know you are a person").tag(false)
                                Text("are not told (camouflaged)").tag(true)
                            }
                            Stepper("A room waits \(form.seatWaitSeconds / 60) min \(form.seatWaitSeconds % 60) s for your answer", value: $form.seatWaitSeconds, in: 15...900, step: 15)
                            if form.useRooms {
                                Text("Your rooms").font(.caption).foregroundStyle(.secondary)
                                FlowChips(agents: form.rooms.map(\.name), selected: $form.seatRooms)
                            }
                            if let problem = form.seatProblem {
                                Label(problem, systemImage: "exclamationmark.triangle.fill").font(.caption).foregroundStyle(.orange)
                            }
                        }
                    }
                }
                Section("Limits") {
                    Stepper("Max model calls: \(form.maxCalls == 0 ? "unlimited" : String(form.maxCalls))", value: $form.maxCalls, in: 0...2000, step: 10)
                    Stepper("Max duration: \(form.maxWallClockMin == 0 ? "unlimited" : "\(form.maxWallClockMin) min")", value: $form.maxWallClockMin, in: 0...600, step: 5)
                    if form.maxCalls == 0 && form.maxWallClockMin == 0 && !form.useGoal {
                        Label("No limit and no goal: the session runs until you stop it.", systemImage: "infinity")
                            .font(.caption).foregroundStyle(.orange)
                    }
                }
                Section("Goal") {
                    Toggle("End the session when a decision is reached", isOn: $form.useGoal)
                    if form.useGoal {
                        TextField("State key", text: $form.goalKey)
                        TextField("Allowed values (comma-separated)", text: $form.goalValues)
                        Picker("Endorsements needed", selection: $form.goalEndorsements) {
                            Text("Majority").tag("majority")
                            Text("All").tag("all")
                            Text("One (no endorsements)").tag("1")
                            Text("A fixed number").tag("n")
                        }
                        if form.goalEndorsements == "n" {
                            Stepper("Number of endorsements: \(form.goalEndorsementCount)", value: $form.goalEndorsementCount, in: 1...max(1, form.selectedAgents.count))
                        }
                        Toggle("Everyone gets one closing turn", isOn: $form.goalClosingTurn)
                        Toggle("Agents can see the goal", isOn: $form.goalVisible)
                        Stepper("Must hold for \(form.goalHoldEvents) further events", value: $form.goalHoldEvents, in: 0...20)
                    }
                }
                Section("Options") {
                    Toggle("Private notes and whispers", isOn: $form.privateChannel)
                    Toggle("Carry memory over to later sessions", isOn: $form.carryover)
                    HStack {
                        Text("Temperature: \(form.temperature, specifier: "%.1f")")
                        Slider(value: $form.temperature, in: 0...1.5, step: 0.1)
                    }
                }
                Section("Model for this session") {
                    TextField("Endpoint URL", text: $form.llmURL, prompt: Text(store.llmURL))
                    TextField("Model name", text: $form.llmModel, prompt: Text(store.llmModel))
                    TextField("Environment variable holding the API key", text: $form.llmKeyEnv, prompt: Text(store.llmKeyEnv.isEmpty ? "none" : store.llmKeyEnv))
                    Toggle("Skip the endpoint check at start", isOn: $form.skipLLMCheck)
                }
                Section("Advanced") {
                    Stepper("Max tokens: \(form.maxTokens == 0 ? "unlimited" : String(form.maxTokens))", value: $form.maxTokens, in: 0...50_000_000, step: 50_000)
                    HStack {
                        Text("Max cost (USD): \(form.maxCostUSD == 0 ? "unlimited" : String(format: "%.2f", form.maxCostUSD))")
                        Slider(value: $form.maxCostUSD, in: 0...50, step: 0.5)
                    }
                    Picker("When two agents change the same state key", selection: $form.conflictPolicy) {
                        Text("Last writer wins").tag("lww")
                        Text("Reject the later write").tag("reject")
                    }
                    Stepper("Repair attempts on invalid model output: \(form.maxRepair)", value: $form.maxRepair, in: 0...10)
                    Stepper("Start summarising when overflow exceeds: \(form.consolidateAbove == 0 ? "default (1500 tokens)" : "\(form.consolidateAbove) tokens")", value: $form.consolidateAbove, in: 0...20_000, step: 100)
                }
            }
            .formStyle(.grouped)
            HStack {
                Spacer()
                Button("Cancel") { isPresented = false }.keyboardShortcut(.cancelAction)
                Button("Start") {
                    if store.launch(arguments: form.arguments(store: store, allAgents: agents)) != nil {
                        isPresented = false
                    }
                }
                .keyboardShortcut(.defaultAction)
                .disabled(form.selectedAgents.count < (form.seatOn ? 1 : 2) || form.roomsProblem(agents: agents) != nil || form.seatProblem != nil)
            }
            .padding(14)
        }
        .frame(width: 700, height: min(820, max(560, (NSScreen.main?.visibleFrame.height ?? 700) - 150)))
        .onAppear {
            casts = store.castFolders()
            form.castPath = casts.contains { $0.path == initialCast } ? initialCast : (casts.first?.path ?? "")
            loadCast()
        }
    }

    private func loadCast() {
        withAnimation(.spring(response: 0.4, dampingFraction: 0.8)) {
            agents = store.personaNames(in: form.castPath)
            form.selectedAgents = Set(agents)
            form.topic = store.topic(in: form.castPath)
        }
    }
}

struct SettingsView: View {
    @EnvironmentObject var store: Store
    @ObservedObject private var engine = EngineManager.shared
    @AppStorage("binaryPath") var binaryPath: String = ""
    @AppStorage("dataDir") var dataDir: String = ""
    @AppStorage("personasDir") var personasDir: String = ""
    @AppStorage("llmURL") var llmURL: String = "http://127.0.0.1:8000/v1/chat/completions"
    @AppStorage("llmModel") var llmModel: String = "Duckets/Qwen4-35B-A3B-Splash-8bit"
    @AppStorage("llmKeyEnv") var llmKeyEnv: String = ""
    @AppStorage("charactersOn") var charactersOn = true
    @AppStorage("voicesOn") var voicesOn = true
    @AppStorage("voicesVolume") var voicesVolume = 1.0
    @AppStorage("whispersMuted") var whispersMuted = false

    var body: some View {
        Form {
            Section("Engine") {
                TextField("GitHub repository", text: $engine.repo)
                Toggle("Install new engine versions automatically", isOn: $engine.autoUpdate)
                HStack {
                    EngineBadge()
                    Button("Check now") { Task { await engine.refresh() } }.disabled(engine.busy)
                }
                if let d = engine.lastChecked {
                    Text("Last checked \(d.formatted(date: .omitted, time: .standard)); newest release \(engine.latestTag)")
                        .font(.caption).foregroundStyle(.secondary)
                }
                PathField(label: "Use this engine binary instead", path: $binaryPath, placeholder: "downloaded engine", folders: false)
            }
            Section("Folders") {
                PathField(label: "Sessions", path: $dataDir, placeholder: EngineManager.supportDir + "/data", folders: true)
                PathField(label: "Default personas", path: $personasDir, placeholder: EngineManager.supportDir + "/casts/personas-at-crisis", folders: true)
                Button("Show the app's folder in Finder") {
                    NSWorkspace.shared.open(URL(fileURLWithPath: EngineManager.supportDir))
                }
            }
            Section("Model") {
                TextField("Endpoint URL", text: $llmURL)
                TextField("Model name", text: $llmModel)
                TextField("Environment variable holding the API key (optional)", text: $llmKeyEnv)
                Text("The key itself is never stored by the app; the engine reads it from that variable.")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Section("Characters") {
                Toggle("Animated characters (each fetched once from Google's free Noto set, then cached)", isOn: $charactersOn)
                HStack(spacing: 10) {
                    ForEach(["Ada", "Bo", "Cy", "Dee", "Eli", "Fay"], id: \.self) { n in AvatarView(name: n, size: 44) }
                }
            }
            Section("Voices") {
                Toggle("Speak agent messages aloud", isOn: $voicesOn)
                HStack(spacing: 10) {
                    Image(systemName: "speaker.fill").font(.caption).foregroundStyle(.secondary)
                    Slider(value: $voicesVolume, in: 0...1)
                    Text("\(Int((voicesVolume * 100).rounded()))%")
                        .font(.caption.monospacedDigit()).foregroundStyle(.secondary)
                        .frame(width: 42, alignment: .trailing)
                }
                Toggle("Mute whispers", isOn: $whispersMuted)
                Text("Each agent is read aloud with a voice from the Mac's built-in set; messages the room produced close together in time overlap as they happened.")
                    .font(.caption).foregroundStyle(.secondary)
                if !store.naturalVoicesInstalled {
                    Text("No natural voices are installed on this Mac. Add them under System Settings › Accessibility › Spoken Content, then restart the app.")
                        .font(.caption).foregroundStyle(.orange)
                }
            }
        }
        .formStyle(.grouped)
        .frame(width: 640, height: 700)
    }
}

// A path setting with a Choose… button. Picking a folder in the panel also
// grants the app access to it.
struct PathField: View {
    let label: String
    @Binding var path: String
    let placeholder: String
    let folders: Bool

    var body: some View {
        HStack {
            TextField(label, text: $path, prompt: Text(placeholder))
            Button("Choose…") {
                let panel = NSOpenPanel()
                panel.canChooseDirectories = folders
                panel.canChooseFiles = !folders
                panel.allowsMultipleSelection = false
                if panel.runModal() == .OK, let url = panel.url { path = url.path }
            }
            if !path.isEmpty {
                Button { path = "" } label: { Image(systemName: "arrow.uturn.backward") }.help("Back to the default")
            }
        }
    }
}

// Agent toggles laid out as wrapping chips.
struct FlowChips: View {
    let agents: [String]
    @Binding var selected: Set<String>

    var body: some View {
        LazyVGrid(columns: [GridItem(.adaptive(minimum: 150), spacing: 6, alignment: .leading)], alignment: .leading, spacing: 6) {
            ForEach(agents, id: \.self) { a in
                let on = selected.contains(a)
                Button {
                    if on { selected.remove(a) } else { selected.insert(a) }
                } label: {
                    HStack(spacing: 5) {
                        AvatarView(name: a, size: 20, among: agents)
                        Text(a).font(.caption).lineLimit(1)
                        Spacer(minLength: 0)
                        if on { Image(systemName: "checkmark").font(.caption2.weight(.bold)) }
                    }
                    .padding(.horizontal, 7).padding(.vertical, 4)
                    .background(agentColor(a).opacity(on ? 0.4 : 0.1), in: Capsule())
                }
                .buttonStyle(.plain)
            }
        }
    }
}
