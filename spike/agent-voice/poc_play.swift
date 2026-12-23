// Throwaway PoC harness for macOS speech synthesis (not shipped, not part of
// the app target). Replays a recorded session's speakable events through a
// voice registry, a serial `say` render queue, and an AVAudioEngine player
// that implements the scheduling rules the feature issue proposes:
//   - sequential playback, except an event arriving within W seconds of the
//     previous arrival while something still plays starts on its own node
//   - ducking of the interrupted speaker, seat pan per agent, whispers at a
//     reduced volume, oldest voice dropped when the pool overflows
// Every event is logged to JSONL: arrival, render time, render latency,
// playback start/end, overlap and drop flags.
//
// Build and run:
//   swiftc -O poc_play.swift -o poc_play
//   ./poc_play <session-dir>                 # replay, hear it
//   ./poc_play <session-dir> --dry-run       # schedule only, no audio
//   ./poc_play <session-dir> --limit 8       # first 8 speakable events
//   ./poc_play <session-dir> --w 2.0 --duck 0.4 --whisper-volume 0.0
//
// Arrival times are the recorded created_at values, so a replay of a past
// session reproduces the scheduling a live session would have produced.

import Foundation
import AVFoundation

// MARK: - config

struct Config {
    var w: Double = 1.5            // collision window, seconds
    var duck: Float = 0.6          // volume of the interrupted speaker
    var whisperVolume: Float = 0.3 // whispers at reduced volume
    var volume: Float = 1.0        // master
    var dryRun = false
    var demoCollision = false
    var limit = 0                  // 0 = all
    var logPath = ""
}

func parseArgs() -> (sessionDir: String, cfg: Config)? {
    let args = Array(CommandLine.arguments.dropFirst())
    var sessionDir = ""
    var cfg = Config()
    var i = 0
    while i < args.count {
        switch args[i] {
        case "--w": i += 1; cfg.w = Double(args[i]) ?? cfg.w
        case "--duck": i += 1; cfg.duck = Float(args[i]) ?? cfg.duck
        case "--whisper-volume": i += 1; cfg.whisperVolume = Float(args[i]) ?? cfg.whisperVolume
        case "--volume": i += 1; cfg.volume = Float(args[i]) ?? cfg.volume
        case "--dry-run": cfg.dryRun = true
        case "--limit": i += 1; cfg.limit = Int(args[i]) ?? cfg.limit
        case "--log": i += 1; cfg.logPath = args[i]
        case "--demo-collision": cfg.demoCollision = true
        default:
            if sessionDir.isEmpty { sessionDir = args[i] }
        }
        i += 1
    }
    if sessionDir.isEmpty { return nil }
    if cfg.logPath.isEmpty {
        cfg.logPath = (sessionDir as NSString).abbreviatingWithTildeInPath + "-voice-poc.jsonl"
    }
    return (sessionDir, cfg)
}

// MARK: - events

struct SpeakEvent {
    let order: Int
    let kind: String      // message | whisper
    let actor: String
    let to: String?
    let text: String
    let arrival: Date
    let room: String
}

func parseDate(_ s: Any?) -> Date? {
    guard let s = s as? String else { return nil }
    let f = ISO8601DateFormatter()
    f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    if let d = f.date(from: s) { return d }
    f.formatOptions = [.withInternetDateTime]
    return f.date(from: s)
}

func listJSON(_ dir: URL) -> [URL] {
    let fm = FileManager.default
    guard let items = try? fm.contentsOfDirectory(at: dir, includingPropertiesForKeys: nil) else { return [] }
    return items.filter { $0.pathExtension == "json" }.sorted { $0.lastPathComponent < $1.lastPathComponent }
}

// Same extraction rules as the analysis harness: speakable types only
// (message; private_whisper/private_note), stubs never spoken as text,
// sender-side private-sent copies excluded (they live in a sibling directory),
// room messages included, the human's own utterances excluded, and events
// ordered by (created_at, file path) for determinism.
struct RawEvent {
    let created: Date
    let kind: String   // message | whisper
    let actor: String
    let to: String?
    let text: String
    let room: String
    let file: String
}

func extractEvents(sessionDir: String) -> (events: [SpeakEvent], humans: [String], missing: [String]) {
    let root = URL(fileURLWithPath: sessionDir)
    var humans: [String] = []
    if let data = try? Data(contentsOf: root.appendingPathComponent("session.json")),
       let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
        // session.json carries the human's name under "humans"[].name
        if let list = obj["humans"] as? [[String: Any]] {
            humans = list.compactMap { $0["name"] as? String }
        }
    }
    let humanSet = Set(humans)
    var raw: [RawEvent] = []

    func load(_ dir: URL, isPrivate: Bool) {
        guard let items = try? FileManager.default.contentsOfDirectory(at: dir, includingPropertiesForKeys: nil) else { return }
        let files = items.filter { $0.pathExtension == "json" && !$0.lastPathComponent.hasPrefix(".") }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
        for f in files {
            guard let data = try? Data(contentsOf: f),
                  let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
                  let type = obj["event_type"] as? String else { continue }
            if isPrivate {
                if type != "private_whisper" && type != "private_note" { continue }
            } else {
                if type != "message" { continue }
            }
            guard let created = parseDate(obj["created_at"]),
                  let actor = obj["actor"] as? String,
                  let payload = obj["payload"] as? [String: Any],
                  let text = payload["text"] as? String else { continue }
            if humanSet.contains(actor) { continue }
            let streamID = (obj["stream_id"] as? String) ?? ""
            var to: String? = nil
            if isPrivate, let rest = streamID.split(separator: ":", maxSplits: 1).dropFirst().first {
                to = String(rest)
            }
            var room = "lobby"
            if !isPrivate, streamID.hasPrefix("room:") {
                room = String(streamID.dropFirst("room:".count))
            }
            raw.append(RawEvent(created: created, kind: isPrivate ? "whisper" : "message",
                                actor: actor, to: to, text: text, room: room, file: f.path))
        }
    }

    load(root.appendingPathComponent("events/public"), isPrivate: false)
    let roomsDir = root.appendingPathComponent("events/rooms")
    if let rooms = try? FileManager.default.contentsOfDirectory(at: roomsDir, includingPropertiesForKeys: nil) {
        for room in rooms.sorted(by: { $0.lastPathComponent < $1.lastPathComponent }) {
            load(room, isPrivate: false)
        }
    }
    let privDir = root.appendingPathComponent("events/private")
    if let agents = try? FileManager.default.contentsOfDirectory(at: privDir, includingPropertiesForKeys: nil) {
        for agent in agents.sorted(by: { $0.lastPathComponent < $1.lastPathComponent }) {
            load(agent, isPrivate: true)
        }
    }

    raw.sort { a, b in
        if a.created != b.created { return a.created < b.created }
        return a.file < b.file
    }

    var events: [SpeakEvent] = []
    var missing: [String] = []
    var order = 0
    for r in raw {
        let text = r.text.trimmingCharacters(in: .whitespacesAndNewlines)
        if text.isEmpty { continue } // say would emit a silent file; skip before rendering
        events.append(SpeakEvent(order: order, kind: r.kind, actor: r.actor, to: r.to,
                                 text: r.text, arrival: r.created, room: r.room))
        order += 1
    }

    // voice registry: deterministic cycle over the natural en-US voices,
    // falling back per agent when a voice is not installed
    let natural = ["Eddy (English (US))", "Flo (English (US))", "Reed (English (US))",
                   "Rocko (English (US))", "Samantha (English (US))", "Sandy (English (US))",
                   "Shelley (English (US))"]
    let installed = installedVoices()
    var available = natural.filter { installed.contains($0) }
    if available.isEmpty {
        available = installed.filter { $0.hasSuffix("(English (US))") || $0.hasSuffix("(en_US)") }
        missing.append("no natural en-US voices installed; fell back to: \(available.prefix(3))")
    }
    if available.isEmpty { available = ["Samantha"] }
    let actors = Array(Set(events.map { $0.actor })).sorted()
    var registry: [String: String] = [:]
    for (i, a) in actors.enumerated() {
        registry[a] = available[i % available.count]
    }
    // seat pan: evenly spaced across the field, deterministic
    var pans: [String: Float] = [:]
    for (i, a) in actors.enumerated() {
        pans[a] = actors.count == 1 ? 0 : Float(-0.7 + 1.4 * Double(i) / Double(actors.count - 1))
    }
    _ = registry
    _ = pans
    return (events, humans, missing)
}

func installedVoices() -> Set<String> {
    let p = Process()
    p.executableURL = URL(fileURLWithPath: "/usr/bin/say")
    p.arguments = ["-v", "?"]
    let pipe = Pipe()
    p.standardOutput = pipe
    p.standardError = Pipe()
    do { try p.run() } catch { return [] }
    let data = pipe.fileHandleForReading.readDataToEndOfFile()
    p.waitUntilExit()
    guard let out = String(data: data, encoding: .utf8) else { return [] }
    var names = Set<String>()
    for line in out.split(separator: "\n") {
        // format: "<name> <locale>    # <sample>"; the name is everything
        // before the locale token, which is the last word before " #"
        guard let hash = line.range(of: " #") else { continue }
        let before = line[line.startIndex..<hash.lowerBound]
            .trimmingCharacters(in: .whitespaces)
        if let sp = before.lastIndex(of: " ") {
            // names are column-padded, so there may be several spaces before
            // the locale; trim what is left
            names.insert(String(before[before.startIndex..<sp])
                .trimmingCharacters(in: .whitespaces))
        } else {
            names.insert(String(before))
        }
    }
    return names
}

// MARK: - render queue (serial, one `say` at a time)

final class RenderQueue {
    private let queue = DispatchQueue(label: "poc.render", qos: .userInitiated)
    private var pending: [(SpeakEvent, String, (String?, Double, Double, Double) -> Void)] = []
    private var busy = false
    private let tmpDir: URL

    init() {
        tmpDir = URL(fileURLWithPath: NSTemporaryDirectory())
            .appendingPathComponent("corridor-voice-poc", isDirectory: true)
        try? FileManager.default.createDirectory(at: tmpDir, withIntermediateDirectories: true)
    }

    // Renders text to aiff with `say -v <voice> -o <path>`; the completion
    // receives (error, start, end, latency seconds) or a nil path on failure.
    func render(_ event: SpeakEvent, voice: String,
                _ done: @escaping (String?, Double, Double, Double) -> Void) {
        queue.async {
            self.pending.append((event, voice, done))
            self.pump()
        }
    }

    private func pump() {
        guard !busy, let (event, voice, done) = pending.first else { return }
        busy = true
        pending.removeFirst()
        let path = tmpDir.appendingPathComponent("event-\(event.order).aiff").path
        let start = Date().timeIntervalSince1970
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/say")
        p.arguments = ["-v", voice, "-o", path, event.text]
        p.standardOutput = Pipe()
        p.standardError = Pipe()
        do {
            try p.run()
        } catch {
            let end = Date().timeIntervalSince1970
            done("spawn failed: \(error)", start, end, end - start)
            busy = false
            pump()
            return
        }
        DispatchQueue.global().async {
            p.waitUntilExit()
            let end = Date().timeIntervalSince1970
            var err: String? = nil
            if p.terminationStatus != 0 { err = "say exit \(p.terminationStatus)" }
            if !FileManager.default.fileExists(atPath: path) { err = "no output file" }
            done(err, start, end, end - start)
            self.queue.async {
                self.busy = false
                self.pump()
            }
        }
    }
}

// MARK: - player

final class Player {
    let engine = AVAudioEngine()
    var nodes: [AVAudioPlayerNode] = []       // pool of 3
    var active: [(node: AVAudioPlayerNode?, event: SpeakEvent, end: Date)] = []
    var playing = false
    let cfg: Config
    let voiceOf: [String: String]
    let panOf: [String: Float]
    var renderQueue = RenderQueue()
    var logFile: FileHandle?

    init(cfg: Config, voiceOf: [String: String], panOf: [String: Float], logPath: String) {
        self.cfg = cfg
        self.voiceOf = voiceOf
        self.panOf = panOf
        FileManager.default.createFile(atPath: logPath, contents: nil)
        logFile = try? FileHandle(forWritingTo: URL(fileURLWithPath: logPath))
        if !cfg.dryRun {
            for _ in 0..<3 {
                let n = AVAudioPlayerNode()
                engine.attach(n)
                engine.connect(n, to: engine.mainMixerNode, format: nil)
                nodes.append(n)
            }
            engine.mainMixerNode.outputVolume = cfg.volume
            try? engine.start()
            playing = true
        }
    }

    func log(_ obj: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: obj, options: [.sortedKeys]),
              var line = String(data: data, encoding: .utf8) else { return }
        line += "\n"
        logFile?.write(line.data(using: .utf8)!)
    }

    func estimatedDuration(_ event: SpeakEvent) -> Double {
        Double(event.text.count) / 13.0 + 0.3
    }

    // Scheduling rules under test. Returns the playback window for the event
    // (or nil when dropped), and mutates player state.
    func schedule(_ event: SpeakEvent, now: Date, duration: Double? = nil) -> (start: Date, end: Date, overlap: Bool, dropped: Bool, node: AVAudioPlayerNode?) {
        var overlap = false
        var dropped = false
        // prune finished events so the pool reflects what is sounding now
        active.removeAll { $0.end <= now }
        let dur = duration ?? estimatedDuration(event)
        let prevArrival = lastArrival
        lastArrival = now
        var start: Date

        if let lastArrival = prevArrival, now.timeIntervalSince(lastArrival) < cfg.w, !active.isEmpty {
            // collision path: its own node, immediately
            start = now
            overlap = true
            if active.count >= 3 {
                // drop the oldest voice
                let oldest = active.removeFirst()
                fadeOutAndStop(oldest.node)
                dropped = true
            }
            let node = nextFreeNode()
            active.append((node, event, now.addingTimeInterval(dur)))
            if let node = node { duckOthers(except: node) }
            return (start, now.addingTimeInterval(dur), overlap, dropped, node)
        }

        // sequential path: the queue continues independently of any collision
        start = max(now, seqEnd ?? now)
        let end = start.addingTimeInterval(dur)
        seqEnd = end
        let node = nextFreeNode()
        active.append((node, event, end))
        return (start, end, overlap, dropped, node)
    }

    var lastArrival: Date?
    var seqEnd: Date?   // when the sequential queue is free; collisions do not move it

    func nextFreeNode() -> AVAudioPlayerNode? {
        let used = Set(active.compactMap { $0.node }.map { ObjectIdentifier($0) })
        return nodes.first { !used.contains(ObjectIdentifier($0)) }
    }

    func fadeOutAndStop(_ node: AVAudioPlayerNode?) {
        guard let node = node else { return }
        // quick fade so the drop is not a click
        node.volume = 0
        node.stop()
    }

    func duckOthers(except keep: AVAudioPlayerNode) {
        for a in active {
            guard let n = a.node, ObjectIdentifier(n) != ObjectIdentifier(keep) else { continue }
            n.volume = cfg.duck
        }
    }

    func restoreVolumes() {
        for a in active { a.node?.volume = 1.0 }
    }
}

// MARK: - main

func dbg(_ s: String) { FileHandle.standardError.write(("[dbg] " + s + "\n").data(using: .utf8)!) }
dbg("start")
guard let (sessionDir, cfg) = parseArgs() else {
    FileHandle.standardError.write(Data("usage: poc_play <session-dir> [--w 1.5] [--duck 0.6] [--whisper-volume 0.3] [--volume 1.0] [--dry-run] [--limit N] [--log path]\n".utf8))
    exit(2)
}

dbg("args parsed: \(sessionDir)")
let (events, humans, missingNotes) = extractEvents(sessionDir: sessionDir)
dbg("extracted \(events.count) events")
for m in missingNotes { print("note: \(m)") }
var eventsToPlay = events
if cfg.limit > 0 && eventsToPlay.count > cfg.limit {
    eventsToPlay = Array(eventsToPlay.prefix(cfg.limit))
}
print("session: \((sessionDir as NSString).lastPathComponent)")
print("speakable events: \(eventsToPlay.count) (of \(events.count)); humans excluded: \(humans.count)")

let actors = Array(Set(events.map { $0.actor })).sorted()
let natural = ["Eddy (English (US))", "Flo (English (US))", "Reed (English (US))",
               "Rocko (English (US))", "Samantha (English (US))", "Sandy (English (US))",
               "Shelley (English (US))"]
let installed = installedVoices()
var available = natural.filter { installed.contains($0) }
if available.isEmpty { available = ["Samantha"] }
var voiceOf: [String: String] = [:]
for (i, a) in actors.enumerated() { voiceOf[a] = available[i % available.count] }
var panOf: [String: Float] = [:]
for (i, a) in actors.enumerated() {
    panOf[a] = actors.count == 1 ? 0 : Float(-0.7 + 1.4 * Double(i) / Double(actors.count - 1))
}

dbg("player init")
let player = Player(cfg: cfg, voiceOf: voiceOf, panOf: panOf, logPath: cfg.logPath)
dbg("player ready, dryRun=\(cfg.dryRun)")

if cfg.dryRun {
    // schedule only: same rules, no audio, no `say`
    for e in eventsToPlay {
        dbg("scheduling #\(e.order)")
        let r = player.schedule(e, now: e.arrival)
        dbg("scheduled #\(e.order)")
        player.log(["order": e.order, "kind": e.kind, "actor": e.actor, "voice": voiceOf[e.actor] ?? "?",
                    "arrival": e.arrival.timeIntervalSince1970,
                    "playback_start": r.start.timeIntervalSince1970,
                    "playback_end": r.end.timeIntervalSince1970,
                    "overlap": r.overlap, "dropped": r.dropped, "dry_run": true])
        let lagS = r.start.timeIntervalSince(e.arrival)
        print("#\(String(format: "%02d", e.order)) \(e.kind.padding(toLength: 7, withPad: " ", startingAt: 0)) \(e.actor.padding(toLength: 24, withPad: " ", startingAt: 0)) start +\(String(format: "%6.1f", lagS))s overlap=\(r.overlap ? "yes" : "no ") dropped=\(r.dropped ? "yes" : "no ")")
    }
    print("dry-run log: \(cfg.logPath)")
    exit(0)
}

// live audition: render everything first (rendering is fast and serial),
// then play in arrival order. Elapsed-time scheduling uses each file's real
// duration; --demo-collision forces the next event to arrive immediately so
// the overlap/ducking path can be heard on demand.
let group = DispatchGroup()
var results: [Int: (path: String?, start: Double, end: Double, latency: Double, duration: Double)] = [:]
let renderStart = Date()
for e in eventsToPlay {
    group.enter()
    player.renderQueue.render(e, voice: voiceOf[e.actor] ?? "Samantha") { err, start, end, latency in
        let path = err == nil ? "\(NSTemporaryDirectory())corridor-voice-poc/event-\(e.order).aiff" : nil
        var duration = 0.0
        if let path = path, let file = try? AVAudioFile(forReading: URL(fileURLWithPath: path)) {
            duration = Double(file.length) / file.fileFormat.sampleRate
        }
        results[e.order] = (path, start, end, latency, duration)
        player.log(["order": e.order, "kind": e.kind, "actor": e.actor,
                    "voice": voiceOf[e.actor] ?? "?", "render_latency_s": latency,
                    "render_error": err ?? "null", "audio_duration_s": duration, "dry_run": false])
        group.leave()
    }
}
group.wait()
let latencies = results.values.map { $0.latency }.sorted()
if !latencies.isEmpty {
    let mean = latencies.reduce(0, +) / Double(latencies.count)
    print(String(format: "rendered %d events: mean %.2fs median %.2fs max %.2fs (total %.1fs)",
                 latencies.count, mean, latencies[latencies.count / 2], latencies.last!,
                 Date().timeIntervalSince(renderStart)))
}

var nextEligible = Date()
var forceCollision = false
for e in eventsToPlay {
    guard let r = results[e.order], let path = r.path else {
        print("#\(e.order) render failed, skipped")
        continue
    }
    guard let file = try? AVAudioFile(forReading: URL(fileURLWithPath: path)) else { continue }
    let now = forceCollision ? Date() : nextEligible
    forceCollision = false
    let r2 = player.schedule(e, now: now, duration: r.duration > 0 ? r.duration : nil)
    guard let node = r2.node else {
        print("#\(e.order) no free player node, skipped")
        continue
    }
    node.pan = panOf[e.actor] ?? 0
    node.volume = e.kind == "whisper" ? cfg.whisperVolume : 1.0
    node.scheduleFile(file, at: nil)
    node.play()
    player.log(["order": e.order, "playback_start": r2.start.timeIntervalSince1970,
                "playback_end": r2.end.timeIntervalSince1970,
                "overlap": r2.overlap, "dropped": r2.dropped, "dry_run": false])
    let lag = r2.start.timeIntervalSince(now)
    let volPct = (e.kind == "whisper" ? cfg.whisperVolume : 1.0) * 100
    print("#\(String(format: "%02d", e.order)) \(e.kind.padding(toLength: 7, withPad: " ", startingAt: 0)) \(e.actor.padding(toLength: 24, withPad: " ", startingAt: 0)) vol \(String(format: "%.0f", volPct))%% start +\(String(format: "%5.1f", r2.start.timeIntervalSince(now)))s overlap=\(r2.overlap ? "yes" : "no ") dropped=\(r2.dropped ? "yes" : "no ") lag \(String(format: "%+.1f", lag))s")
    nextEligible = max(now, r2.start).addingTimeInterval(r.duration)
    if cfg.demoCollision && e.order + 1 < eventsToPlay.count {
        forceCollision = true
        print("    (--demo-collision: next event will arrive immediately)")
    }
    // do not let the audition run for half an hour: stop after the pool would
    // have been idle; the full session is available via --dry-run scheduling
    if r2.start.timeIntervalSince(Date()) > 120 {
        print("stopping audition: remaining events are >2min away in scheduled time")
        break
    }
}
print("log: \(cfg.logPath)")
