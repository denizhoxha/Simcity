import Foundation
import SwiftUI

// One event file from a session's events/ folder.
struct Ev: Identifiable {
    let id: String
    let stream: String
    let seq: Int
    let type: String
    let actor: String
    let createdAt: Date
    /// The event file on disk; a tie-breaker when ordering events.
    let path: String
    let payload: [String: Any]

    var text: String { payload["text"] as? String ?? "" }
    /// The room a public event belongs to: the shared lobby, or a named room.
    var room: String {
        if stream == "public" { return "lobby" }
        if stream.hasPrefix("room:") { return String(stream.dropFirst(5)) }
        return ""
    }
    var to: String { payload["to"] as? String ?? "" }
}

struct RoomInfo: Hashable, Identifiable {
    let id: String
    let members: [String]
}

/// The person seated in a session (one at most).
struct HumanInfo: Hashable {
    let name: String
    let role: String
    let camouflaged: Bool
    let waitSeconds: Int
}

/// A room waiting for the seated person after an agent named them.
struct OpenWait: Hashable, Identifiable {
    var id: String { room }
    let room: String
    let human: String
    let askedBy: String
    let openedAt: Date
    let deadline: Date
}

/// What happened to an action the person sent.
struct InboxResult: Identifiable, Hashable {
    let id: String
    let status: String
    let reason: String
    let action: String
    let text: String
    let processedAt: Date
}

struct SessionInfo: Identifiable, Hashable {
    var rooms: [RoomInfo] = []
    var human: HumanInfo? = nil
    /// Agents and the seated person.
    var participants: [String] { agents + (human.map { [$0.name] } ?? []) }
    /// While a person is seated and the session runs, the app shows only what
    /// their seat may see.
    var playerView: Bool { human != nil && state != "COMPLETED" }
    /// Rooms that have members; empty when the session has one shared room.
    var activeRooms: [RoomInfo] { rooms.filter { !$0.members.isEmpty } }
    func rooms(of agent: String) -> [String] { activeRooms.filter { $0.members.contains(agent) }.map(\.id) }

    let id: String
    let path: String
    let topic: String
    let state: String
    let createdAt: Date
    let agents: [String]
    let goalSummary: String
    let goalKey: String
    let goalNeeded: Int
    let carryover: Bool
}

struct StateEntry: Identifiable {
    var id: String { key }
    let key: String
    let value: String
    let writer: String
    let seq: Int
}

struct AgentRow: Identifiable {
    var id: String { name }
    let name: String
    let state: String
    let messages: Int
    let whispersSent: Int
    let whispersReceived: Int
    let notes: Int
}


let isoFrac: ISO8601DateFormatter = {
    let f = ISO8601DateFormatter()
    f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    return f
}()
let isoPlain = ISO8601DateFormatter()

func parseDate(_ s: Any?) -> Date {
    guard let s = s as? String else { return .distantPast }
    return isoFrac.date(from: s) ?? isoPlain.date(from: s) ?? .distantPast
}

func jsonObject(atPath path: String) -> [String: Any]? {
    guard let data = FileManager.default.contents(atPath: path) else { return nil }
    return (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
}

func compactJSON(_ v: Any?) -> String {
    guard let v = v else { return "" }
    if let s = v as? String { return s }
    if v is NSNull { return "null" }
    if let data = try? JSONSerialization.data(withJSONObject: v, options: [.fragmentsAllowed, .sortedKeys]),
       let s = String(data: data, encoding: .utf8) {
        return s
    }
    return "\(v)"
}

// A running engine process started from this app.
final class EngineRun: ObservableObject, Identifiable {
    let id = UUID()
    let process = Process()
    @Published var log: String = ""
    @Published var sessionID: String?
    @Published var running = true
    let startedAt = Date()
    /// What the session's log file held before this run (a resumed session).
    var earlier: String?
}

@MainActor
final class Store: ObservableObject {
    @AppStorage("binaryPath") var binaryPathOverride: String = ""
    @AppStorage("dataDir") var dataDirOverride: String = ""
    @AppStorage("personasDir") var personasDirOverride: String = ""
    @AppStorage("llmURL") var llmURL: String = "http://127.0.0.1:8000/v1/chat/completions"
    @AppStorage("llmModel") var llmModel: String = "Duckets/Qwen4-35B-A3B-Splash-8bit"
    @AppStorage("llmKeyEnv") var llmKeyEnv: String = ""

    @Published var sessions: [SessionInfo] = []
    @Published var selectedID: String?
    @Published var publicEvents: [Ev] = []
    @Published var privateEvents: [Ev] = []
    @Published var stateEvents: [Ev] = []
    @Published var systemEvents: [Ev] = []
    @Published var stateEntries: [StateEntry] = []
    @Published var agentRows: [AgentRow] = []
    @Published var metrics: [(String, String)] = []
    @Published var metricsRaw: [String: Any] = [:]
    @Published var runs: [EngineRun] = []
    @Published var appLog: String = ""
    @Published var lastError: String?
    @Published var inboxResults: [InboxResult] = []
    /// True while a deletion is stopping a running engine first.
    @Published var isDeleting = false

    // The room's voice: derived from the same events the poll brings in.
    let speech = SpeechController()
    /// Agents whose audio is sounding right now, driven by playback.
    @Published var speakingAgents: Set<String> = []
    /// What the stage says about the voice: off, live, or how far behind.
    @Published var voiceStatus: String?
    @Published var speechEnabled = true
    @Published var naturalVoicesInstalled = true

    init() {
        speech.onSpeakingChanged = { [weak self] set in self?.speakingAgents = set }
        speech.onVoiceInventory = { [weak self] installed in self?.naturalVoicesInstalled = installed }
    }

    private var cache: [String: Ev] = [:]
    private var timer: Timer?

    /// A binary chosen in Settings wins; otherwise the engine downloaded from GitHub.
    var binaryPath: String { binaryPathOverride.isEmpty ? EngineManager.shared.binary : binaryPathOverride }
    var dataDir: String { dataDirOverride.isEmpty ? EngineManager.supportDir + "/data" : dataDirOverride }
    var personasDir: String { personasDirOverride.isEmpty ? EngineManager.supportDir + "/casts/personas-at-crisis" : personasDirOverride }
    var engineExists: Bool { FileManager.default.isExecutableFile(atPath: binaryPath) }

    private var helpText: [String: String] = [:]
    /// The engine's flag list, read once per binary.
    private var engineHelp: String {
        let path = binaryPath
        if let known = helpText[path] { return known }
        guard FileManager.default.isExecutableFile(atPath: path) else { return "" }
        let p = Process(); let pipe = Pipe()
        p.executableURL = URL(fileURLWithPath: path); p.arguments = ["-h"]
        p.standardOutput = pipe; p.standardError = pipe
        var text = ""
        if (try? p.run()) != nil {
            let data = pipe.fileHandleForReading.readDataToEndOfFile()
            p.waitUntilExit()
            text = String(data: data, encoding: .utf8) ?? ""
        }
        helpText[path] = text
        return text
    }
    /// Whether the engine in use understands rooms (older releases do not).
    var engineSupportsRooms: Bool { engineHelp.contains("rooms-file") }
    /// Whether the engine in use can seat a person.
    var engineSupportsHumans: Bool { engineHelp.contains("human-camouflaged") }

    var selected: SessionInfo? { sessions.first { $0.id == selectedID } }

    /// False until the first read of the data folder has returned. macOS may
    /// hold that read while it asks the user for access to the folder; doing
    /// it off the main thread keeps the window responsive meanwhile.
    @Published var folderReady = false

    func start() {
        let dir = dataDir
        DispatchQueue.global(qos: .userInitiated).async {
            _ = try? FileManager.default.contentsOfDirectory(atPath: dir)
            DispatchQueue.main.async {
                self.folderReady = true
                self.refreshSessions()
                self.timer?.invalidate()
                self.timer = Timer.scheduledTimer(withTimeInterval: 1.5, repeats: true) { [weak self] _ in
                    Task { @MainActor in self?.tick() }
                }
            }
        }
    }

    private func tick() {
        refreshSessions()
        reloadSelected()
    }

    // MARK: sessions

    func refreshSessions() {
        let fm = FileManager.default
        var out: [SessionInfo] = []
        for name in (try? fm.contentsOfDirectory(atPath: dataDir)) ?? [] {
            let path = dataDir + "/" + name
            guard let cfg = jsonObject(atPath: path + "/session.json") else { continue }
            var goalSummary = ""
            var goalKey = ""
            var needed = 0
            if let g = cfg["goal"] as? [String: Any], let key = g["key"] as? String {
                goalKey = key
                needed = g["endorsements"] as? Int ?? 1
                if let oneOf = g["one_of"] { goalSummary = "\(key) is one of \(compactJSON(oneOf))" }
                else if let eq = g["equals"] { goalSummary = "\(key) = \(compactJSON(eq))" }
                else { goalSummary = "\(key) is set" }
                if needed > 1 { goalSummary += ", \(needed) endorsements" }
            }
            var rooms: [RoomInfo] = []
            if let rc = cfg["rooms"] as? [String: Any], let list = rc["rooms"] as? [[String: Any]] {
                rooms = list.compactMap { r in
                    (r["id"] as? String).map { RoomInfo(id: $0, members: r["members"] as? [String] ?? []) }
                }
            }
            var human: HumanInfo?
            if let h = (cfg["humans"] as? [[String: Any]])?.first, let name = h["name"] as? String {
                human = HumanInfo(name: name, role: h["role"] as? String ?? "",
                                  camouflaged: (h["disclosure"] as? String) == "camouflaged",
                                  waitSeconds: (h["wait_seconds"] as? Int).flatMap { $0 > 0 ? $0 : nil } ?? 180)
            }
            out.append(SessionInfo(
                rooms: rooms,
                human: human,
                id: cfg["session_id"] as? String ?? name,
                path: path,
                topic: cfg["topic"] as? String ?? "",
                state: cfg["session_state"] as? String ?? "?",
                createdAt: parseDate(cfg["created_at"]),
                agents: cfg["agents"] as? [String] ?? [],
                goalSummary: goalSummary,
                goalKey: goalKey,
                goalNeeded: needed,
                carryover: cfg["carryover"] as? Bool ?? false))
        }
        out.sort { $0.createdAt > $1.createdAt }
        if out != sessions { sessions = out }
    }

    func select(_ id: String?) {
        selectedID = id
        cache.removeAll()
        reloadSelected()
    }

    private func loadEvents(dir: String) -> [Ev] {
        let fm = FileManager.default
        var out: [Ev] = []
        for name in ((try? fm.contentsOfDirectory(atPath: dir)) ?? []).sorted() where name.hasSuffix(".json") {
            let p = dir + "/" + name
            if let ev = cache[p] { out.append(ev); continue }
            guard let d = jsonObject(atPath: p) else { continue }
            let ev = Ev(
                id: d["event_id"] as? String ?? p,
                stream: d["stream_id"] as? String ?? "",
                seq: d["stream_seq"] as? Int ?? 0,
                type: d["event_type"] as? String ?? "",
                actor: d["actor"] as? String ?? "",
                createdAt: parseDate(d["created_at"]),
                path: p,
                payload: d["payload"] as? [String: Any] ?? [:])
            cache[p] = ev
            out.append(ev)
        }
        return out
    }

    func reloadSelected() {
        guard let s = selected else {
            publicEvents = []; privateEvents = []; stateEvents = []; systemEvents = []
            stateEntries = []; agentRows = []; metrics = []; metricsRaw = [:]
            speech.reset()
            voiceStatus = nil
            speechEnabled = speech.voicesEnabled
            return
        }
        let fm = FileManager.default
        // The lobby's stream plus one stream per room, as one conversation.
        var pub = loadEvents(dir: s.path + "/events/public")
        for room in (try? fm.contentsOfDirectory(atPath: s.path + "/events/rooms")) ?? [] {
            pub += loadEvents(dir: s.path + "/events/rooms/" + room)
        }
        pub.sort { $0.createdAt < $1.createdAt }
        if pub.count != publicEvents.count { publicEvents = pub }

        var priv: [Ev] = []
        for agent in (try? fm.contentsOfDirectory(atPath: s.path + "/events/private")) ?? [] {
            priv += loadEvents(dir: s.path + "/events/private/" + agent)
        }
        priv.sort { $0.createdAt < $1.createdAt }
        // The voice hears every message and the recipient side of every
        // whisper, before the seat-visibility filter below applies.
        speech.ingest(session: VoiceSession(id: s.id, agents: s.agents, castDir: cast(for: s.id),
                                            humanName: s.human?.name, playerView: s.playerView),
                      events: (pub + priv).map { VoiceEvent(id: $0.id, type: $0.type, actor: $0.actor,
                                                            stream: $0.stream, text: $0.text,
                                                            createdAt: $0.createdAt, path: $0.path) })
        if s.playerView, let me = s.human?.name {
            // Player view: only the person's own private messages.
            priv = priv.filter { $0.actor == me || $0.stream == "private:" + me }
        }
        if priv.count != privateEvents.count { privateEvents = priv }

        let results = s.human.map { loadInboxResults(session: s, human: $0.name) } ?? []
        if results != inboxResults { inboxResults = results }

        let st = loadEvents(dir: s.path + "/events/state")
        if st.count != stateEvents.count {
            stateEvents = st
            var latest: [String: StateEntry] = [:]
            for ev in st {
                guard let key = ev.payload["key"] as? String else { continue }
                latest[key] = StateEntry(key: key, value: compactJSON(ev.payload["value"]), writer: ev.actor, seq: ev.seq)
            }
            stateEntries = latest.values.sorted { $0.key < $1.key }
        }

        let sys = loadEvents(dir: s.path + "/events/interventions")
        if sys.count != systemEvents.count { systemEvents = sys }

        // Agents
        var rows: [AgentRow] = []
        for a in s.agents {
            let cp = jsonObject(atPath: s.path + "/checkpoints/" + a + "/checkpoint.json")
            let notesPath = s.path + "/memory/" + a + "/index.jsonl"
            let notes = (try? String(contentsOfFile: notesPath, encoding: .utf8))?
                .split(separator: "\n").count ?? 0
            rows.append(AgentRow(
                name: a,
                state: cp?["agent_state"] as? String ?? "—",
                messages: pub.filter { $0.actor == a && $0.type == "message" }.count,
                whispersSent: priv.filter { $0.actor == a }.count,
                whispersReceived: priv.filter { $0.stream == "private:" + a }.count,
                notes: notes))
        }
        agentRows = rows

        // Metrics
        if let m = jsonObject(atPath: s.path + "/artifacts/metrics.json") {
            metrics = m.keys.sorted().map { ($0, compactJSON(m[$0])) }
            metricsRaw = m
        } else {
            metrics = []
            metricsRaw = [:]
        }

        // What the stage says about the voice.
        speechEnabled = speech.voicesEnabled
        if !speechEnabled {
            voiceStatus = nil
        } else if speech.engineFailed {
            voiceStatus = "Voices unavailable"
        } else if let behind = speech.behindSeconds, behind >= 2.5 {
            voiceStatus = "Voices " + Store.behindText(behind) + " behind"
        } else {
            voiceStatus = "Voices live"
        }
    }

    /// How far behind the audio is, as "45s", "3m 12s" or "1h 04m".
    static func behindText(_ seconds: TimeInterval) -> String {
        let s = Int(seconds.rounded())
        if s < 60 { return "\(s)s" }
        if s < 3600 { return "\(s / 60)m \(s % 60)s" }
        return String(format: "%dh %02dm", s / 3600, (s % 3600) / 60)
    }

    /// Rooms currently waiting for the seated person.
    var openWaits: [OpenWait] {
        var open: [String: OpenWait] = [:]
        for ev in publicEvents where ev.type == "waiting_for" || ev.type == "wait_closed" {
            let room = ev.payload["room"] as? String ?? ev.room
            if ev.type == "waiting_for" {
                open[room] = OpenWait(room: room, human: ev.payload["human"] as? String ?? "",
                                      askedBy: ev.payload["asked_by"] as? String ?? "",
                                      openedAt: parseDate(ev.payload["opened_at"]),
                                      deadline: parseDate(ev.payload["deadline"]))
            } else {
                open[room] = nil
            }
        }
        return open.values.sorted { $0.room < $1.room }
    }

    static func inboxDir(session: SessionInfo, human: String) -> String {
        session.path + "/inbox/" + human
    }

    private func loadInboxResults(session: SessionInfo, human: String) -> [InboxResult] {
        var out: [InboxResult] = []
        for sub in ["done", "rejected"] {
            let dir = Store.inboxDir(session: session, human: human) + "/" + sub
            for name in (try? FileManager.default.contentsOfDirectory(atPath: dir)) ?? [] where name.hasSuffix(".json") && !name.hasPrefix(".") {
                guard let d = jsonObject(atPath: dir + "/" + name) else { continue }
                let action = d["action"] as? [String: Any] ?? [:]
                out.append(InboxResult(id: d["id"] as? String ?? name, status: d["status"] as? String ?? sub,
                                       reason: d["reason"] as? String ?? "", action: action["action"] as? String ?? "",
                                       text: action["text"] as? String ?? "", processedAt: parseDate(d["processed_at"])))
            }
        }
        return out.sorted { $0.processedAt > $1.processedAt }
    }

    /// Actions written to the inbox that the engine has not picked up yet.
    func pendingActions(_ s: SessionInfo) -> Int {
        guard let me = s.human?.name else { return 0 }
        let dir = Store.inboxDir(session: s, human: me)
        return ((try? FileManager.default.contentsOfDirectory(atPath: dir)) ?? []).filter { $0.hasSuffix(".json") && !$0.hasPrefix(".") }.count
    }

    /// Sends one action for the seated person: written under a temporary name
    /// and renamed into the inbox, so the engine never reads half a file.
    func submit(_ s: SessionInfo, _ action: [String: Any]) {
        guard let me = s.human?.name else { return }
        let dir = Store.inboxDir(session: s, human: me)
        let fm = FileManager.default
        do {
            try fm.createDirectory(atPath: dir, withIntermediateDirectories: true)
            var body = action
            let id = String(Int(Date().timeIntervalSince1970 * 1000)) + "-" + UUID().uuidString.prefix(8)
            body["id"] = id
            body["schema_version"] = 2
            let data = try JSONSerialization.data(withJSONObject: body)
            let tmp = dir + "/." + id + ".json.tmp"
            try data.write(to: URL(fileURLWithPath: tmp))
            try fm.moveItem(atPath: tmp, toPath: dir + "/" + id + ".json")
        } catch {
            lastError = "Could not send your action: \(error.localizedDescription)"
        }
    }

    /// Endorsements per value for the selected session's goal.
    var goalTally: [(value: String, agents: [String])] {
        guard let s = selected, !s.goalKey.isEmpty else { return [] }
        let prefix = s.goalKey + "/endorse/"
        var byValue: [String: [String]] = [:]
        for e in stateEntries where e.key.hasPrefix(prefix) && e.value != "null" {
            byValue[e.value, default: []].append(String(e.key.dropFirst(prefix.count)))
        }
        return byValue.map { (value: $0.key, agents: $0.value.sorted()) }.sorted { $0.agents.count > $1.agents.count }
    }

    // MARK: engine

    func personaNames() -> [String] {
        let fm = FileManager.default
        return ((try? fm.contentsOfDirectory(atPath: personasDir)) ?? []).filter { name in
            var isDir: ObjCBool = false
            return fm.fileExists(atPath: personasDir + "/" + name, isDirectory: &isDir) && isDir.boolValue && !name.hasPrefix(".")
        }.sorted()
    }

    func defaultTopic() -> String {
        let p = personasDir + "/TOPIC.md"
        return (try? String(contentsOfFile: p, encoding: .utf8))?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
    }

    func run(for sessionID: String) -> EngineRun? {
        runs.last { $0.sessionID == sessionID }
    }

    @discardableResult
    func launch(arguments: [String], executable: String? = nil, cwd: String? = nil, selectNewSession: Bool = true) -> EngineRun? {
        let exe = executable ?? binaryPath
        guard FileManager.default.isExecutableFile(atPath: exe) else {
            lastError = "Not found or not executable: \(exe)"
            return nil
        }
        let run = EngineRun()
        run.process.executableURL = URL(fileURLWithPath: exe)
        run.process.arguments = arguments
        run.process.currentDirectoryURL = URL(fileURLWithPath: cwd ?? EngineManager.supportDir)
        var env = ProcessInfo.processInfo.environment
        env["PATH"] = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:" + (env["PATH"] ?? "")
        run.process.environment = env
        let pipe = Pipe()
        run.process.standardOutput = pipe
        run.process.standardError = pipe
        run.log = "$ \(exe) \(arguments.map { $0.contains(" ") ? "\"\($0)\"" : $0 }.joined(separator: " "))\n\n"
        pipe.fileHandleForReading.readabilityHandler = { [weak self, weak run] h in
            let data = h.availableData
            guard !data.isEmpty, let chunk = String(data: data, encoding: .utf8) else { return }
            Task { @MainActor in
                guard let run = run else { return }
                run.log += chunk
                if run.sessionID == nil, selectNewSession,
                   let r = chunk.range(of: #"session (\S+) "#, options: .regularExpression) {
                    let id = String(chunk[r]).dropFirst("session ".count).trimmingCharacters(in: .whitespaces)
                    run.sessionID = id
                    if let i = arguments.firstIndex(of: "-personas"), i + 1 < arguments.count {
                        self?.rememberCast(arguments[i + 1], for: id)
                    }
                    self?.refreshSessions()
                    self?.select(id)
                }
                self?.persistLog(run)
            }
        }
        run.process.terminationHandler = { [weak run, weak self] p in
            Task { @MainActor in
                run?.running = false
                run?.log += "\n[process ended, exit code \(p.terminationStatus)]\n"
                if let run { self?.persistLog(run) }
            }
        }
        do {
            try run.process.run()
        } catch {
            lastError = "Could not start: \(error.localizedDescription)"
            return nil
        }
        runs.append(run)
        return run
    }

    /// Engine output is kept per session under the app's folder, so it is
    /// still there after the app restarts. Session folders are not touched.
    static func logPath(for sessionID: String) -> String {
        let dir = EngineManager.supportDir + "/logs"
        try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        return dir + "/" + sessionID + ".log"
    }

    func persistLog(_ run: EngineRun) {
        guard let id = run.sessionID, !id.hasPrefix("__") else { return }
        let path = Store.logPath(for: id)
        if run.earlier == nil {
            let old = (try? String(contentsOfFile: path, encoding: .utf8)) ?? ""
            run.earlier = old.isEmpty ? "" : old + "\n──────── resumed ────────\n"
        }
        try? ((run.earlier ?? "") + run.log).write(toFile: path, atomically: true, encoding: .utf8)
    }

    func savedLog(for sessionID: String) -> String? {
        let text = try? String(contentsOfFile: Store.logPath(for: sessionID), encoding: .utf8)
        return (text ?? "").isEmpty ? nil : text
    }

    func stop(_ run: EngineRun) {
        if run.process.isRunning { run.process.interrupt() }
    }

    func stopAll() {
        for r in runs where r.process.isRunning { r.process.interrupt() }
        speech.shutdown()
    }

    /// Which personas folder each session was started with, so a resume
    /// loads the same cast.
    func rememberCast(_ path: String, for sessionID: String) {
        var m = UserDefaults.standard.dictionary(forKey: "sessionCasts") as? [String: String] ?? [:]
        m[sessionID] = path
        UserDefaults.standard.set(m, forKey: "sessionCasts")
    }

    func cast(for sessionID: String) -> String {
        let m = UserDefaults.standard.dictionary(forKey: "sessionCasts") as? [String: String] ?? [:]
        return m[sessionID] ?? personasDir
    }

    func resume(_ s: SessionInfo) {
        var args = ["-data-dir", dataDir, "-personas", cast(for: s.id), "-session-id", s.id,
                    "-llm-url", llmURL, "-llm-model", llmModel]
        if !llmKeyEnv.isEmpty { args += ["-llm-key-env", llmKeyEnv] }
        let run = launch(arguments: args, selectNewSession: false)
        run?.sessionID = s.id
    }

    /// Runs the engine's offline recall probe for one agent of a session.
    @discardableResult
    func probe(_ s: SessionInfo, agent: String, totalTokens: Int, llm: Bool) -> EngineRun? {
        var args = ["-data-dir", dataDir, "-personas", cast(for: s.id), "-probe", s.id, "-probe-agent", agent]
        if totalTokens > 0 { args += ["-probe-total-tokens", String(totalTokens)] }
        if llm { args += ["-probe-llm", "-llm-url", llmURL, "-llm-model", llmModel] }
        let run = launch(arguments: args, selectNewSession: false)
        run?.sessionID = "__probe__"
        return run
    }

    // MARK: session deletion

    /// Why a session cannot be deleted, or nil when it can. A session is
    /// deletable when its folder sits directly in the data directory and
    /// its stored configuration still matches it.
    func deleteBlocker(_ s: SessionInfo) -> String? {
        guard sessionFolderIsRemovable(path: s.path, dataDir: dataDir) else {
            return "The session folder is not a plain folder inside the data directory, so it was not touched."
        }
        guard let cfg = jsonObject(atPath: s.path + "/session.json"),
              (cfg["session_id"] as? String) == s.id else {
            return "The session's stored configuration does not match it, so it was not touched."
        }
        return nil
    }

    /// Corridor processes outside this app whose command line points at the
    /// session: a resume or a probe names the session id, and a run may
    /// carry the session folder itself.
    private func outsideRuns(using s: SessionInfo) -> [Int] {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/ps")
        p.arguments = ["-axo", "pid=,command="]
        let pipe = Pipe()
        p.standardOutput = pipe
        guard (try? p.run()) != nil else { return [] }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        let text = String(data: data, encoding: .utf8) ?? ""
        let known = Set(runs.map { Int($0.process.processIdentifier) })
        return externalRunPIDs(in: text, needles: ["-session-id " + s.id, "-probe " + s.id, s.path], excluding: known)
    }

    /// Deletes a session at the user's explicit request. A run this app
    /// started is stopped and waited for first; a session another process
    /// is using is refused. The removal is permanent: the session folder
    /// goes, with the app's own leftovers (the saved engine log and the
    /// remembered cast). The shared carryover memory above the session
    /// folder is left alone.
    func deleteSession(_ s: SessionInfo) {
        guard !isDeleting else { return }
        if let reason = deleteBlocker(s) {
            lastError = reason
            return
        }
        isDeleting = true
        Task { @MainActor in
            defer { isDeleting = false }
            // Stop a run this app started. The engine persists in-flight
            // work on its way out, which can take a few seconds.
            if let run = run(for: s.id), run.process.isRunning {
                stop(run)
                var waited = 0
                while run.process.isRunning, waited < 80 {
                    try? await Task.sleep(nanoseconds: 250_000_000)
                    waited += 1
                }
                guard !run.process.isRunning else {
                    lastError = "The engine did not stop in time, so the session was not deleted."
                    return
                }
            }
            if let pid = outsideRuns(using: s).first {
                lastError = "A corridor process outside this app (pid \(pid)) is using this session. Stop it first, then delete the session again."
                return
            }
            do {
                try FileManager.default.removeItem(atPath: s.path)
            } catch {
                lastError = "The session folder could not be deleted: \(error.localizedDescription)"
                return
            }
            // The app's own leftovers for this session, best effort.
            for name in [s.id, (s.path as NSString).lastPathComponent] {
                try? FileManager.default.removeItem(atPath: Store.logPath(for: name))
            }
            var casts = UserDefaults.standard.dictionary(forKey: "sessionCasts") as? [String: String] ?? [:]
            if casts.removeValue(forKey: s.id) != nil {
                UserDefaults.standard.set(casts, forKey: "sessionCasts")
            }
            runs.removeAll { $0.sessionID == s.id && !$0.process.isRunning }
            if selectedID == s.id { select(nil) }
            refreshSessions()
        }
    }
}

struct RoomDraft: Identifiable, Hashable {
    var id = UUID()
    var name: String
    var members: Set<String> = []
}

struct NewSessionForm {
    var useRooms = false
    var rooms: [RoomDraft] = []
    var privateAcrossRooms = false

    /// Splits the chosen agents into rooms of about `size`, with one agent
    /// of each room also sitting in the next so the rooms stay connected.
    mutating func autoSplit(agents: [String], size: Int) {
        let size = max(2, size)
        var out: [RoomDraft] = []
        var i = 0
        while i < agents.count {
            let chunk = Array(agents[i..<min(i + size, agents.count)])
            out.append(RoomDraft(name: "room-\(out.count + 1)", members: Set(chunk)))
            i += size
        }
        if out.count > 1, let last = out.last, last.members.count < 2 {
            out[out.count - 2].members.formUnion(last.members); out.removeLast()
        }
        for k in 0..<max(0, out.count - 1) {
            if let bridge = out[k].members.sorted().last { out[k + 1].members.insert(bridge) }
        }
        rooms = out
    }

    /// nil when the rooms are usable; otherwise what is wrong.
    func roomsProblem(agents: [String]) -> String? {
        guard useRooms else { return nil }
        let chosen = agents.filter { selectedAgents.contains($0) }
        if rooms.isEmpty { return "Add at least one room." }
        var seen: Set<String> = []
        for r in rooms {
            let n = r.name
            if n.isEmpty || n.range(of: "^[a-z0-9_-]{1,32}$", options: .regularExpression) == nil {
                return "Room names use lower-case letters, digits, - and _ only."
            }
            if !seen.insert(n).inserted { return "Two rooms are both called \(n)." }
            if r.members.intersection(chosen).count > 12 { return "\(n) has more than 12 members." }
        }
        for a in chosen {
            let count = rooms.filter { $0.members.contains(a) }.count
            if count == 0 { return "\(a) is not in any room." }
            if count > 3 { return "\(a) is in more than 3 rooms." }
        }
        return nil
    }

    // Taking a seat: one person joins the session as a participant.
    var seatOn = false
    var seatName = ""
    var seatRole = ""
    var seatCamouflaged = false
    var seatWaitSeconds = 180
    /// The rooms the person sits in (room draft names), when rooms are on.
    var seatRooms: Set<String> = []

    var seatProblem: String? {
        guard seatOn else { return nil }
        let name = seatName.trimmingCharacters(in: .whitespaces)
        if name.isEmpty { return "Enter your name to take a seat." }
        if selectedAgents.contains(name) { return "\(name) is already an agent's name." }
        if name.contains("/") || name.hasPrefix(".") { return "Your name may not contain / or start with a dot." }
        if useRooms && seatRooms.intersection(rooms.map(\.name)).isEmpty { return "Choose at least one room to sit in." }
        return nil
    }

    var topic: String = ""
    var castPath: String = ""
    var selectedAgents: Set<String> = []
    var maxCalls: Int = 60
    var maxWallClockMin: Int = 0
    var temperature: Double = 0.7
    var carryover = true
    var privateChannel = true
    var useGoal = false
    var goalKey = "decision"
    var goalValues = "province, all-at-once"
    var goalEndorsements = "majority"
    var goalEndorsementCount = 2
    var goalHoldEvents = 0
    var goalClosingTurn = true
    var goalVisible = true
    var maxTokens = 0
    var maxCostUSD = 0.0
    var conflictPolicy = "lww"
    var skipLLMCheck = false
    var maxRepair = 3
    var consolidateAbove = 0
    var llmURL = ""
    var llmModel = ""
    var llmKeyEnv = ""

    @MainActor func arguments(store: Store, allAgents: [String]) -> [String] {
        var a = ["-data-dir", store.dataDir, "-personas", castPath.isEmpty ? store.personasDir : castPath,
                 "-llm-url", llmURL.isEmpty ? store.llmURL : llmURL,
                 "-llm-model", llmModel.isEmpty ? store.llmModel : llmModel,
                 "-conflict-policy", conflictPolicy, "-max-repair", String(maxRepair),
                 "-temperature", String(temperature),
                 "-carryover=\(carryover)", "-private=\(privateChannel)"]
        if !topic.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { a += ["-topic", topic] }
        if !selectedAgents.isEmpty && selectedAgents.count < allAgents.count {
            a += ["-agents", selectedAgents.sorted().joined(separator: ",")]
        }
        let keyEnv = llmKeyEnv.isEmpty ? store.llmKeyEnv : llmKeyEnv
        if !keyEnv.isEmpty { a += ["-llm-key-env", keyEnv] }
        if skipLLMCheck { a += ["-skip-llm-check"] }
        if maxTokens > 0 { a += ["-max-tokens", String(maxTokens)] }
        if maxCostUSD > 0 { a += ["-max-cost", String(maxCostUSD)] }
        if consolidateAbove > 0 { a += ["-consolidate-above", String(consolidateAbove)] }
        if maxCalls > 0 { a += ["-max-llm-calls", String(maxCalls)] }
        if useRooms, !rooms.isEmpty {
            let chosen = allAgents.filter { selectedAgents.contains($0) }
            var list: [[String: Any]] = rooms.map { ["id": $0.name, "members": chosen.filter($0.members.contains)] }
            if !rooms.contains(where: { $0.name == "lobby" }) { list.insert(["id": "lobby", "members": [String]()], at: 0) }
            let file: [String: Any] = ["rooms": list, "private_across_rooms": privateAcrossRooms]
            let path = NSTemporaryDirectory() + "corridor-rooms-\(UUID().uuidString).json"
            if let data = try? JSONSerialization.data(withJSONObject: file) {
                FileManager.default.createFile(atPath: path, contents: data)
                a += ["-rooms-file", path]
            }
        }
        if seatOn, seatProblem == nil {
            a += ["-human", seatName.trimmingCharacters(in: .whitespaces), "-human-wait", String(seatWaitSeconds)]
            if !seatRole.trimmingCharacters(in: .whitespaces).isEmpty { a += ["-human-role", seatRole] }
            if seatCamouflaged { a += ["-human-camouflaged"] }
            if useRooms, !rooms.isEmpty {
                a += ["-human-rooms", rooms.map(\.name).filter(seatRooms.contains).joined(separator: ",")]
            }
        }
        if maxWallClockMin > 0 { a += ["-max-wall-clock", String(maxWallClockMin * 60)] }
        if useGoal, !goalKey.isEmpty {
            let values = goalValues.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
            var goal: [String: Any] = ["key": goalKey, "hold_events": goalHoldEvents,
                                       "closing_turns": goalClosingTurn ? 1 : 0, "visible": goalVisible]
            if values.count == 1 { goal["equals"] = values[0] } else if values.count > 1 { goal["one_of"] = values } else { goal["exists"] = true }
            let path = NSTemporaryDirectory() + "corridor-goal-\(UUID().uuidString).json"
            if let data = try? JSONSerialization.data(withJSONObject: goal) {
                FileManager.default.createFile(atPath: path, contents: data)
                a += ["-goal-file", path, "-goal-endorsements",
                      goalEndorsements == "n" ? String(goalEndorsementCount) : goalEndorsements]
            }
        }
        return a
    }
}
