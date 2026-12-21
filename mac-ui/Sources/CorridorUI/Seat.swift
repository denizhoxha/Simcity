import SwiftUI
import AppKit

// The seated person's controls: what they can say and do, the room that is
// waiting for them, and what became of their last actions. Shown under the
// tabs of a session with a human seat.
struct SeatPanel: View {
    @EnvironmentObject var store: Store
    let session: SessionInfo
    @State private var text = ""
    @State private var room = ""
    @State private var whisperTo = ""
    @State private var lastNotified: String?

    private var me: HumanInfo? { session.human }
    private var myRooms: [String] {
        guard let me else { return [] }
        return session.activeRooms.isEmpty ? ["lobby"] : session.rooms(of: me.name)
    }
    /// People the person may whisper to: everyone they share a room with.
    private var reachable: [String] {
        guard let me else { return [] }
        if session.activeRooms.isEmpty { return session.agents }
        let mine = Set(myRooms)
        return session.participants.filter { p in p != me.name && session.activeRooms.contains { mine.contains($0.id) && $0.members.contains(p) } }
    }
    private var myWaits: [OpenWait] { store.openWaits.filter { $0.human == me?.name } }
    private var left: Bool { store.systemEvents.contains { $0.type == "lifecycle" && $0.actor == me?.name && ($0.payload["to"] as? String) == "STOPPED" } }

    var body: some View {
        if let me {
            VStack(alignment: .leading, spacing: 8) {
                ForEach(myWaits) { w in WaitBanner(wait: w, onPass: { pass(w.room) }) }
                    .transition(.move(edge: .bottom).combined(with: .opacity))
                header(me)
                if session.state == "COMPLETED" || left {
                    Text(left ? "You left this session." : "The session has ended. The observer view is back on.")
                        .font(.callout).foregroundStyle(.secondary)
                } else {
                    composer
                }
                if let r = store.inboxResults.first(where: { $0.status == "rejected" }), Date().timeIntervalSince(r.processedAt) < 120 {
                    Label("Not accepted: \(r.reason)", systemImage: "exclamationmark.triangle.fill")
                        .font(.caption).foregroundStyle(.orange)
                        .transition(.opacity)
                }
            }
            .padding(10)
            .background(.thinMaterial, in: RoundedRectangle(cornerRadius: 12))
            .padding([.horizontal, .bottom], 8)
            .animation(.spring(response: 0.4, dampingFraction: 0.8), value: myWaits)
            .onAppear { if room.isEmpty { room = myRooms.first ?? "" } }
            .onChange(of: myWaits) { notify() }
        }
    }

    private func header(_ me: HumanInfo) -> some View {
        HStack(spacing: 8) {
            AvatarView(name: me.name, size: 28, among: session.participants)
                .overlay(alignment: .bottomTrailing) { PersonBadge(size: 12) }
            VStack(alignment: .leading, spacing: 1) {
                Text("You are seated as \(me.name)" + (me.role.isEmpty ? "" : ", \(me.role)")).font(.subheadline.weight(.semibold))
                Text(me.camouflaged ? "Camouflaged: the agents are not told you are a person." : "Disclosed: the agents know you are a person.")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Spacer()
            if store.run(for: session.id)?.running != true && session.state != "COMPLETED" {
                Label("Engine paused: what you send is applied when the session resumes", systemImage: "pause.circle")
                    .font(.caption).foregroundStyle(.orange)
            } else if store.pendingActions(session) > 0 {
                ProgressView().controlSize(.small)
            }
        }
    }

    private var composer: some View {
        HStack(spacing: 8) {
            if myRooms.count > 1 {
                Picker("Room", selection: $room) {
                    ForEach(myRooms, id: \.self) { Text($0).tag($0) }
                }
                .labelsHidden().frame(width: 130)
            }
            TextField(myRooms.count > 1 ? "Say something in \(room)…" : "Say something…", text: $text, axis: .vertical)
                .textFieldStyle(.roundedBorder)
                .lineLimit(1...4)
                .onSubmit { say() }
            Button("Say") { say() }
                .keyboardShortcut(.return, modifiers: .command)
                .disabled(text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            Menu {
                ForEach(reachable, id: \.self) { p in
                    Button(p) { whisper(to: p) }
                }
            } label: { Label("Whisper", systemImage: "ear") }
                .menuStyle(.borderlessButton).fixedSize()
                .disabled(text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || reachable.isEmpty)
                .help("Send the text above privately to one person you share a room with.")
            if !session.goalKey.isEmpty {
                Menu {
                    ForEach(goalValues, id: \.self) { v in Button("Endorse \(v)") { endorse(v) } }
                    Divider()
                    Button("Withdraw my endorsement") { endorse(nil) }
                } label: { Label("Endorse", systemImage: "checkmark.seal") }
                    .menuStyle(.borderlessButton).fixedSize()
            }
            Button(role: .destructive) { leave() } label: { Label("Leave", systemImage: "door.right.hand.open") }
                .help("Leave the session. The agents carry on without you.")
        }
    }

    /// The values the goal allows, read from the session config.
    private var goalValues: [String] {
        let cfg = jsonObject(atPath: session.path + "/session.json") ?? [:]
        guard let g = cfg["goal"] as? [String: Any] else { return [] }
        if let list = g["one_of"] as? [Any] { return list.map { compactJSON($0) } }
        if let eq = g["equals"] { return [compactJSON(eq)] }
        return []
    }

    private func say() {
        let t = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty else { return }
        var a: [String: Any] = ["action": "say", "text": t]
        if !session.activeRooms.isEmpty { a["room"] = room.isEmpty ? (myRooms.first ?? "") : room }
        store.submit(session, a)
        text = ""
    }

    private func whisper(to p: String) {
        let t = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty else { return }
        store.submit(session, ["action": "whisper", "to": p, "text": t])
        text = ""
    }

    private func endorse(_ value: String?) {
        guard let me else { return }
        let v: Any = value.map { raw -> Any in
            (try? JSONSerialization.jsonObject(with: Data(raw.utf8), options: .fragmentsAllowed)) ?? raw
        } ?? NSNull()
        store.submit(session, ["action": "change_state", "key": session.goalKey + "/endorse/" + me.name, "value": v])
    }

    private func pass(_ room: String) {
        var a: [String: Any] = ["action": "wait"]
        if !session.activeRooms.isEmpty { a["room"] = room }
        store.submit(session, a)
    }

    private func leave() {
        store.submit(session, ["action": "stop"])
    }

    /// A sound and a bounce in the Dock when an agent names the person.
    private func notify() {
        guard let w = myWaits.first, lastNotified != w.room + w.askedBy + w.openedAt.description else { return }
        lastNotified = w.room + w.askedBy + w.openedAt.description
        NSSound(named: "Glass")?.play()
        NSApp.requestUserAttention(.informationalRequest)
        if myRooms.count > 1 { room = w.room }
    }
}

// The room waiting for the person, with the time left.
struct WaitBanner: View {
    let wait: OpenWait
    let onPass: () -> Void

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { ctx in
            let total = max(1, wait.deadline.timeIntervalSince(wait.openedAt))
            let left = max(0, wait.deadline.timeIntervalSince(ctx.date))
            HStack(spacing: 10) {
                ZStack {
                    Circle().stroke(.orange.opacity(0.25), lineWidth: 4)
                    Circle().trim(from: 0, to: left / total)
                        .stroke(.orange, style: StrokeStyle(lineWidth: 4, lineCap: .round))
                        .rotationEffect(.degrees(-90))
                        .animation(.linear(duration: 1), value: left)
                    Text(String(format: "%d:%02d", Int(left) / 60, Int(left) % 60))
                        .font(.caption2.monospacedDigit().weight(.semibold))
                }
                .frame(width: 42, height: 42)
                VStack(alignment: .leading, spacing: 2) {
                    Text("\(wait.askedBy) is asking you" + (wait.room == "lobby" ? "" : " in \(wait.room)")).font(.callout.weight(.semibold))
                    Text("The room waits for your answer. You don't have to answer: pass, or let the time run out.")
                        .font(.caption).foregroundStyle(.secondary)
                }
                Spacer()
                Button("Pass") { onPass() }.help("Tell the room to carry on without you.")
            }
            .padding(8)
            .background(.orange.opacity(0.12), in: RoundedRectangle(cornerRadius: 10))
        }
    }
}

// A small person mark for the seated human's character.
struct PersonBadge: View {
    var size: CGFloat = 16
    var body: some View {
        Image(systemName: "person.fill")
            .font(.system(size: size * 0.6, weight: .bold))
            .foregroundStyle(.white)
            .frame(width: size, height: size)
            .background(Circle().fill(.orange))
            .overlay(Circle().stroke(.white.opacity(0.9), lineWidth: 1))
    }
}

// The countdown ring around the seated person's character while a room waits.
struct WaitRing: View {
    let wait: OpenWait
    let size: CGFloat
    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { ctx in
            let total = max(1, wait.deadline.timeIntervalSince(wait.openedAt))
            let left = max(0, wait.deadline.timeIntervalSince(ctx.date))
            Circle().trim(from: 0, to: left / total)
                .stroke(.orange, style: StrokeStyle(lineWidth: 4, lineCap: .round))
                .rotationEffect(.degrees(-90))
                .frame(width: size, height: size)
                .shadow(color: .orange.opacity(0.6), radius: 6)
                .animation(.linear(duration: 1), value: left)
                .allowsHitTesting(false)
        }
    }
}
