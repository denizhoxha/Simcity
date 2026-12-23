import Foundation
import AVFoundation

// The room's voice: while a session runs, agent messages are spoken through
// the built-in macOS speech synthesizer. Each persona gets one stable voice,
// messages render to audio files ahead of playback, and two messages that the
// room produced close together in time play over each other, as they happened.
//
// The engine is untouched: everything here is derived from the event files
// the store already polls. The human's own lines are never spoken, stubs are
// never spoken as if they carried text, and with voices off nothing is
// rendered and nothing plays.

// One event the room can speak, as handed over by the store.
struct VoiceEvent {
    enum Kind { case message, whisper }

    let id: String
    let type: String        // the engine's event_type
    let actor: String
    let stream: String      // "public", "room:<name>" or "private:<agent>"
    let text: String
    let createdAt: Date
    let path: String        // the event file, as a tie-breaker when ordering

    /// message and the recipient side of whispers are speakable; stubs,
    /// sender-side copies and everything else are not.
    var kind: Kind? {
        switch type {
        case "message": return .message
        case "private_whisper", "private_note": return .whisper
        default: return nil
        }
    }
    var recipient: String? {
        stream.hasPrefix("private:") ? String(stream.dropFirst("private:".count)) : nil
    }
    var room: String {
        if stream == "public" { return "lobby" }
        if stream.hasPrefix("room:") { return String(stream.dropFirst("room:".count)) }
        return ""
    }
}

// What the store knows about the session being spoken.
struct VoiceSession {
    let id: String
    let agents: [String]
    let castDir: String
    let humanName: String?
    let playerView: Bool
}

// A voice as the synthesizer names it, with an optional rate nudge in words
// per minute. The nudge is nil for every voice until it is auditioned; the
// synthesizer has no pitch control, so pitch is not part of a spec.
struct VoiceSpec: Equatable {
    let name: String
    let rate: Int?
}

// macOS 27 replaced the engine's connect and start, and the player node's
// play, with throwing variants; the originals remain only as deprecated. The
// app supports macOS 14 and later, so both paths live here.
enum AudioAPI {
    static func connect(_ engine: AVAudioEngine, _ source: AVAudioNode, to destination: AVAudioNode, format: AVAudioFormat?) throws {
        if #available(macOS 27.0, *) {
            try engine.connectNode(source, to: destination, format: format)
        } else {
            engine.connect(source, to: destination, format: format)
        }
    }

    static func play(_ node: AVAudioPlayerNode) throws {
        if #available(macOS 27.0, *) {
            try node.playAudio()
        } else {
            node.play()
        }
    }

    /// Schedules a buffer for playback. On macOS 27 the completion can wait
    /// for the audio to actually be played back; on older systems the
    /// completion fires once the player has consumed the data, which for an
    /// in-memory buffer is very close to the end of playback.
    static func schedule(_ node: AVAudioPlayerNode, _ buffer: AVAudioPCMBuffer, completion: (() -> Void)?) {
        if #available(macOS 27.0, *) {
            node.scheduleBuffer(buffer, at: nil, options: [], completionCallbackType: .dataPlayedBack) { _ in
                completion?()
            }
        } else {
            node.scheduleBuffer(buffer, at: nil, options: [], completionHandler: completion)
        }
    }

    static func start(_ engine: AVAudioEngine) throws {
        try engine.start()
    }
}

@MainActor
final class SpeechController {
    // The natural en-US voices tested for distinguishability in a cast; the
    // synthesizer lists them with their locale, and that is the name it
    // accepts. A cast with more personas than voices cycles the list.
    static let naturalVoices = ["Eddy (English (US))", "Flo (English (US))", "Reed (English (US))",
                                "Rocko (English (US))", "Samantha (English (US))", "Sandy (English (US))",
                                "Shelley (English (US))"]
    // The voice used when nothing else resolves; if it is not installed the
    // synthesizer falls back to the system default on its own.
    static let fallbackVoice = "Samantha (English (US))"

    // Settings keys, written by the Settings window.
    static let enabledKey = "voicesOn"
    static let volumeKey = "voicesVolume"
    static let whisperKey = "whispersMuted"

    // A message arriving within this many seconds of the previous one, while
    // something still plays, joins it as an overlapping voice.
    static let collisionWindow = 1.5
    // Voices that can sound at once; the oldest is dropped on overflow.
    static let poolSize = 3
    // Messages that may wait for a render slot before the waiters that have
    // waited longest are dropped: a synthesizer that falls behind skips.
    static let maxRenderBacklog = 8
    // A voice that is talked over drops to this share of its volume.
    static let duckLevel: Float = 0.6
    // Whispers play at this share of normal volume.
    static let whisperVolume: Float = 0.3

    var onSpeakingChanged: ((Set<String>) -> Void)?
    var onVoiceInventory: ((Bool) -> Void)?

    /// The agents sounding right now, driven by playback, not by events.
    private(set) var speaking: Set<String> = []
    /// False while the synthesizer could not start (no usable audio device).
    private(set) var engineFailed = false
    /// True when at least one of the tested natural voices is installed.
    private(set) var naturalVoicesInstalled = true
    var voicesEnabled: Bool { voicesOn }

    /// How far behind live the audio is: the arrival of the first message
    /// whose audio has not started yet — the head of the waiting pipeline.
    /// nil when nothing waits, everything having been spoken or sounding
    /// now; a chatty burst therefore reads as behind, steady playback does
    /// not.
    var behindSeconds: TimeInterval? {
        guard let waiting = renderPending.first?.0.createdAt ?? seqQueue.first?.event.createdAt else { return nil }
        return max(0, Date().timeIntervalSince(waiting))
    }

    // Settings as last applied.
    private var voicesOn = true
    private var volume: Double = 1.0
    private var whispersMuted = false
    private var wasEnabled = true

    // Session state.
    private var currentSessionID: String?
    private var currentSession = VoiceSession(id: "", agents: [], castDir: "", humanName: nil, playerView: false)
    private var seenIDs: Set<String> = []
    /// Bumped whenever the session's audio is torn down, so a render that
    /// finishes after the teardown is discarded instead of played.
    private var generation = 0

    // Voice registry.
    private var installedVoices: Set<String>?
    /// The background inventory read has been started (once).
    private var inventoryRequested = false
    private var availableVoices: [VoiceSpec] = []
    private var fallbackSpec = VoiceSpec(name: SpeechController.fallbackVoice, rate: nil)
    private var voiceSpecs: [String: VoiceSpec] = [:]
    private var pans: [String: Float] = [:]
    private var personaList: [String] = []
    private var unknownCount = 0

    // Render pipeline: the main side holds what waits for `say`; one render
    // runs at a time on a background queue.
    private var renderPending: [(VoiceEvent, VoiceSpec)] = []
    private var rendering = false
    private var renderCounter = 0

    // Player.
    private var engine: AVAudioEngine?
    private var nodes: [AVAudioPlayerNode] = []
    private var active: [Voice] = []
    private var seqQueue: [Prepared] = []
    /// The voice the sequential lane is playing now, if any. The next queued
    /// message waits for it; collisions do not occupy the lane.
    private var seqCurrent: Voice?
    /// The engine time of the previous decided message, for the collision rule.
    private var lastArrival: Date?

    private struct Prepared {
        let event: VoiceEvent
        let path: String
        let buffer: AVAudioPCMBuffer
        let duration: Double
    }

    private final class Voice {
        let id = UUID()
        let event: VoiceEvent
        let node: AVAudioPlayerNode
        let path: String
        let start: Date
        let end: Date
        let naturalVolume: Float
        var finished = false
        init(event: VoiceEvent, node: AVAudioPlayerNode, path: String, start: Date, end: Date, naturalVolume: Float) {
            self.event = event; self.node = node; self.path = path
            self.start = start; self.end = end; self.naturalVolume = naturalVolume
        }
    }

    init() {
        applySettings()
        NotificationCenter.default.addObserver(forName: UserDefaults.didChangeNotification, object: UserDefaults.standard, queue: .main) { [weak self] _ in
            Task { @MainActor in self?.applySettings() }
        }
        // The voice inventory takes a moment to read; start the background
        // read so the first session never waits for it.
        ensureInventory()
    }

    // MARK: settings

    private func applySettings() {
        let d = UserDefaults.standard
        let on = d.object(forKey: Self.enabledKey) == nil ? true : d.bool(forKey: Self.enabledKey)
        let vol = d.object(forKey: Self.volumeKey) == nil ? 1.0 : d.double(forKey: Self.volumeKey)
        let mute = d.object(forKey: Self.whisperKey) == nil ? false : d.bool(forKey: Self.whisperKey)
        voicesOn = on; volume = vol; whispersMuted = mute
        engine?.mainMixerNode.outputVolume = Float(vol)
        if !on, wasEnabled {
            // Voices off: zero audio, zero rendering, and nothing left waiting.
            teardown()
            generation += 1
            wasEnabled = false
        }
        wasEnabled = on
    }

    /// Stops all voice activity and forgets the session. Used when the
    /// selection goes away or voices are turned off.
    func reset() {
        teardown()
        generation += 1
        currentSessionID = nil
        seenIDs = []
        engineFailed = false
    }

    private func teardown() {
        renderPending = []
        rendering = false
        seqQueue = []
        seqCurrent = nil
        for v in active where !v.finished {
            v.finished = true
            v.node.volume = 0
            v.node.stop()
            try? FileManager.default.removeItem(atPath: v.path)
        }
        active = []
        if !speaking.isEmpty {
            speaking = []
            onSpeakingChanged?(speaking)
        }
        lastArrival = nil
        engine?.stop()
        engine = nil
        nodes = []
    }

    // MARK: events in

    /// Takes the session's events as the store's poll sees them. Events that
    /// were already on disk when a session is first spoken are not replayed;
    /// only messages that arrive afterwards are.
    func ingest(session: VoiceSession, events: [VoiceEvent]) {
        if session.id != currentSessionID {
            teardown()
            generation += 1
            engineFailed = false
            currentSessionID = session.id
            currentSession = session
            buildRegistry(for: session)
            seenIDs = Set(events.map(\.id))
            return
        }
        let fresh = events.filter { !seenIDs.contains($0.id) }
        guard !fresh.isEmpty else { return }
        seenIDs.formUnion(fresh.map(\.id))
        guard voicesOn else { return }
        for ev in Self.speakable(fresh, humanName: session.humanName, playerView: session.playerView, whispersMuted: whispersMuted) {
            enqueueRender(ev)
        }
    }

    /// The events worth speaking, in room order: public messages and the
    /// recipient side of whispers; never stubs, never the person's own lines,
    /// never empty text, and in a seated session never a whisper meant for
    /// someone else.
    nonisolated static func speakable(_ events: [VoiceEvent], humanName: String?, playerView: Bool, whispersMuted: Bool) -> [VoiceEvent] {
        let sorted = events.sorted { a, b in
            if a.createdAt != b.createdAt { return a.createdAt < b.createdAt }
            return a.path < b.path
        }
        return sorted.filter { ev in
            guard ev.kind != nil else { return false }
            if let human = humanName, ev.actor == human { return false }
            if ev.kind == .whisper {
                if whispersMuted { return false }
                if playerView, ev.recipient != humanName { return false }
            }
            return !ev.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
    }

    // MARK: voice registry

    /// Starts the background read of the installed voices, once. Reading the
    /// inventory runs a subprocess and blocks, so it never happens here on
    /// the main actor: a registry built before the inventory lands uses the
    /// fallback voice and is rebuilt when the inventory arrives.
    private func ensureInventory() {
        guard !inventoryRequested else { return }
        inventoryRequested = true
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            let set = SpeechController.loadInstalledVoices()
            Task { @MainActor in
                guard let self else { return }
                self.installedVoices = set
                self.buildVoicePool()
                self.onVoiceInventory?(self.naturalVoicesInstalled)
                if self.currentSessionID != nil {
                    self.buildRegistry(for: self.currentSession)
                }
            }
        }
    }

    private func buildVoicePool() {
        naturalVoicesInstalled = !Self.naturalVoices.filter { installedVoices?.contains($0) ?? false }.isEmpty
        let installed = installedVoices ?? []
        var names = Self.naturalVoices.filter { installed.contains($0) }
        if names.isEmpty {
            // No tested voice on this machine: any en-US voice will do.
            names = installed.filter { $0.hasSuffix("(English (US))") || $0.hasSuffix("(en_US)") }
        }
        if names.isEmpty {
            // Nothing at all: the synthesizer will use its system default.
            names = [Self.fallbackVoice]
        }
        availableVoices = names.map { VoiceSpec(name: $0, rate: nil) }
        fallbackSpec = availableVoices.first ?? VoiceSpec(name: Self.fallbackVoice, rate: nil)
    }

    private func buildRegistry(for session: VoiceSession) {
        ensureInventory()
        personaList = session.agents.sorted()
        voiceSpecs = [:]
        pans = [:]
        unknownCount = 0
        for (i, persona) in personaList.enumerated() { assign(persona, index: i) }
    }

    private func assign(_ persona: String, index: Int) {
        // A cast may pin a persona's voice with a voice.txt beside its
        // profile; otherwise the tested voices cycle in order. A pinned voice
        // that is not installed falls back silently to the cycle.
        var spec = Self.castPin(castDir: currentSession.castDir, persona: persona)
        if spec == nil || !(installedVoices?.contains(spec!.name) ?? false) {
            spec = cycleSpec(index) ?? fallbackSpec
        }
        voiceSpecs[persona] = spec
        pans[persona] = Self.pan(forIndex: index, total: max(personaList.count, 2))
    }

    private func cycleSpec(_ index: Int) -> VoiceSpec? {
        guard !availableVoices.isEmpty else { return nil }
        return availableVoices[index % availableVoices.count]
    }

    /// The voice of a persona the cast did not announce: the next voice in
    /// the cycle, at its own seat, so unknown personas still sound distinct.
    private func voiceFor(_ actor: String) -> VoiceSpec {
        if let spec = voiceSpecs[actor] { return spec }
        let index = personaList.count + unknownCount
        unknownCount += 1
        let spec = cycleSpec(index) ?? fallbackSpec
        voiceSpecs[actor] = spec
        pans[actor] = Self.pan(forIndex: index, total: max(personaList.count + unknownCount, 2))
        return spec
    }

    /// The voice a persona's cast folder pins, if any. The persona name comes
    /// from the session's own files, so a name carrying a path separator or a
    /// parent reference is rejected outright: the read stays inside the cast.
    nonisolated private static func castPin(castDir: String, persona: String) -> VoiceSpec? {
        guard !persona.isEmpty, !persona.contains("/"), persona != ".", persona != ".." else { return nil }
        let url = URL(fileURLWithPath: castDir, isDirectory: true)
            .appendingPathComponent(persona)
            .appendingPathComponent("voice.txt")
        guard let name = (try? String(contentsOf: url, encoding: .utf8))?
            .trimmingCharacters(in: .whitespacesAndNewlines), !name.isEmpty else { return nil }
        return VoiceSpec(name: name, rate: nil)
    }

    /// Seats spread evenly across the room, deterministic by persona order.
    nonisolated private static func pan(forIndex index: Int, total: Int) -> Float {
        guard total > 1 else { return 0 }
        let raw = -0.7 + 1.4 * Double(index) / Double(total - 1)
        return Float(min(0.7, max(-0.7, raw)))
    }

    /// The installed voices, exactly as the synthesizer lists them.
    nonisolated static func loadInstalledVoices() -> Set<String> {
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
            // Format: "<name> <locale>    # <sample>", with the name padded
            // to a column. The locale column is not guaranteed, so the last
            // word before " #" is dropped only when it reads as a locale
            // code ("en_US"): names containing spaces survive either shape.
            guard let hash = line.range(of: " #") else { continue }
            let before = line[line.startIndex..<hash.lowerBound].trimmingCharacters(in: .whitespaces)
            names.insert(Self.voiceName(before))
        }
        return names
    }

    /// Splits a listing line's head into name and locale column: the
    /// trailing token is part of the name unless it reads as a locale code.
    nonisolated private static func voiceName(_ text: String) -> String {
        let tokens = text.split(separator: " ", omittingEmptySubsequences: true)
        if let last = tokens.last, isLocaleCode(last) {
            return tokens.dropLast().joined(separator: " ")
        }
        return text
    }

    /// Locale codes read like "en" or "en_US": two letters, optionally
    /// joined to a two-to-four-letter region.
    nonisolated private static func isLocaleCode(_ token: Substring) -> Bool {
        let parts = token.split(separator: "_", omittingEmptySubsequences: false)
        guard parts.count >= 1, parts.count <= 2 else { return false }
        guard parts[0].count == 2, parts[0].allSatisfy({ $0.isASCII && $0.isLetter }) else { return false }
        if parts.count == 2 {
            guard parts[1].count >= 2, parts[1].count <= 4,
                  parts[1].allSatisfy({ $0.isASCII && $0.isLetter }) else { return false }
        }
        return true
    }

    // MARK: rendering

    private func enqueueRender(_ event: VoiceEvent) {
        renderPending.append((event, voiceFor(event.actor)))
        // A synthesizer that cannot keep up should skip messages rather than
        // fall minutes behind; the waiters that have waited longest go first.
        while renderPending.count > Self.maxRenderBacklog {
            renderPending.removeFirst()
        }
        pumpRender()
    }

    private func pumpRender() {
        guard !rendering, voicesOn, !renderPending.isEmpty else { return }
        rendering = true
        let (event, spec) = renderPending.removeFirst()
        renderCounter += 1
        let gen = generation
        let dir = Self.audioDir()
        let base = dir + "/event-\(renderCounter)"
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            let rendered = SpeechController.renderWithSay(spec: spec, text: event.text, base: base)
            Task { @MainActor in
                guard let self else { return }
                self.rendering = false
                if gen == self.generation, self.voicesOn, let rendered {
                    self.handlePrepared(event: event, path: rendered.path, buffer: rendered.buffer, duration: rendered.duration)
                } else {
                    try? FileManager.default.removeItem(atPath: base + ".aiff")
                    try? FileManager.default.removeItem(atPath: base + ".wav")
                }
                self.pumpRender()
            }
        }
    }

    nonisolated static func audioDir() -> String {
        let dir = NSTemporaryDirectory() + "corridor-voice"
        try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        return dir
    }

    /// Renders text with `say`, then converts the result with `afconvert`
    /// into the float32 WAV the player reads. `say` writes big-endian AIFF,
    /// which AVAudioFile cannot hand to a PCM buffer intact (the read comes
    /// back half-length and misread), so the conversion happens in
    /// `afconvert` rather than in process. `base` is the artifact path without
    /// its extension; the returned path is the WAV that plays. Runs off the
    /// main thread; a failure at any step (including a file with no audible
    /// content) yields nil and the message is skipped.
    nonisolated static func renderWithSay(spec: VoiceSpec, text: String, base: String) -> (buffer: AVAudioPCMBuffer, duration: Double, path: String)? {
        let aiff = base + ".aiff"
        let wav = base + ".wav"
        var sayArgs = ["-v", spec.name, "-o", aiff]
        if let rate = spec.rate { sayArgs += ["-r", String(rate)] }
        sayArgs.append(text)
        guard Self.runTool("/usr/bin/say", sayArgs) else { return nil }
        guard Self.runTool("/usr/bin/afconvert", ["-f", "WAVE", "-d", "LEF32@48000", "-c", "1", aiff, wav]) else {
            try? FileManager.default.removeItem(atPath: aiff)
            return nil
        }
        try? FileManager.default.removeItem(atPath: aiff)
        guard let rendered = Self.readWav(path: wav) else {
            try? FileManager.default.removeItem(atPath: wav)
            return nil
        }
        return (rendered.buffer, rendered.duration, wav)
    }

    /// Runs a command-line tool to completion within a bounded wait; true
    /// when it exited 0. A tool that never returns must not stall the render
    /// queue forever, so it is terminated once the wait runs out.
    nonisolated private static func runTool(_ path: String, _ args: [String], timeout: TimeInterval = 30) -> Bool {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: path)
        p.arguments = args
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        do { try p.run() } catch { return false }
        let deadline = Date().addingTimeInterval(timeout)
        while p.isRunning && Date() < deadline {
            Thread.sleep(forTimeInterval: 0.05)
        }
        if p.isRunning {
            p.terminate() // say and afconvert both honour SIGTERM
            let grace = Date().addingTimeInterval(2)
            while p.isRunning && Date() < grace {
                Thread.sleep(forTimeInterval: 0.05)
            }
        }
        return !p.isRunning && p.terminationStatus == 0
    }

    /// Reads the converted WAV — float32, 48 kHz, mono, the one shape an
    /// AVAudioPCMBuffer represents exactly. The extra frame capacity keeps
    /// AVAudioFile from stopping slightly short of the end of the file.
    nonisolated private static func readWav(path: String) -> (buffer: AVAudioPCMBuffer, duration: Double)? {
        guard let file = try? AVAudioFile(forReading: URL(fileURLWithPath: path)) else { return nil }
        let frames = file.length
        guard frames > 0, Double(frames) / file.fileFormat.sampleRate > 0.05 else { return nil }
        guard let buffer = AVAudioPCMBuffer(pcmFormat: file.fileFormat,
                                            frameCapacity: AVAudioFrameCount(frames) + 4096) else { return nil }
        guard (try? file.read(into: buffer)) != nil, buffer.frameLength > 0 else { return nil }
        let duration = Double(buffer.frameLength) / file.fileFormat.sampleRate
        return (buffer, duration)
    }

    // MARK: playback

    private var playbackFormat: AVAudioFormat? { AVAudioFormat(standardFormatWithSampleRate: 48000, channels: 1) }

    private func ensureEngine() -> Bool {
        if engine != nil { return true }
        guard !engineFailed, let format = playbackFormat else { return false }
        let e = AVAudioEngine()
        var built: [AVAudioPlayerNode] = []
        do {
            for _ in 0..<Self.poolSize {
                let n = AVAudioPlayerNode()
                e.attach(n)
                try AudioAPI.connect(e, n, to: e.mainMixerNode, format: format)
                built.append(n)
            }
            e.mainMixerNode.outputVolume = Float(volume)
            e.prepare()
            try AudioAPI.start(e)
        } catch {
            // No usable audio device, for now: skip the audio, keep going.
            engineFailed = true
            return false
        }
        engine = e
        nodes = built
        return true
    }

    private func handlePrepared(event: VoiceEvent, path: String, buffer: AVAudioPCMBuffer, duration: Double) {
        guard voicesOn else { try? FileManager.default.removeItem(atPath: path); return }
        guard ensureEngine() else { try? FileManager.default.removeItem(atPath: path); return }
        let now = Date()
        pruneFinished(now)

        if let last = lastArrival, event.createdAt.timeIntervalSince(last) < Self.collisionWindow, !active.isEmpty {
            // The room had two speakers start at once: this one joins on its
            // own node, immediately, and the others duck.
            if active.count >= Self.poolSize { dropOldest() }
            guard let node = freeNode() else { try? FileManager.default.removeItem(atPath: path); return }
            startVoice(event: event, node: node, path: path, buffer: buffer, duration: duration, now: now)
            refreshVolumes()
        } else {
            // Normal pacing: one voice at a time, in order. The message waits
            // for the previous one to finish.
            seqQueue.append(Prepared(event: event, path: path, buffer: buffer, duration: duration))
            pumpSeq()
        }
        lastArrival = event.createdAt
    }

    private func pumpSeq() {
        guard voicesOn, engine != nil, seqCurrent == nil, !seqQueue.isEmpty, let node = freeNode() else { return }
        let item = seqQueue.removeFirst()
        let voice = startVoice(event: item.event, node: node, path: item.path, buffer: item.buffer, duration: item.duration, now: Date())
        seqCurrent = voice
    }

    @discardableResult
    private func startVoice(event: VoiceEvent, node: AVAudioPlayerNode, path: String, buffer: AVAudioPCMBuffer, duration: Double, now: Date) -> Voice {
        let natural: Float = event.kind == .whisper ? Self.whisperVolume : 1.0
        node.volume = natural
        node.pan = pans[event.actor] ?? 0
        let voice = Voice(event: event, node: node, path: path, start: now, end: now.addingTimeInterval(duration), naturalVolume: natural)
        active.append(voice)
        if !speaking.contains(event.actor) {
            speaking.insert(event.actor)
            onSpeakingChanged?(speaking)
        }
        let voiceID = voice.id
        AudioAPI.schedule(node, buffer) { [weak self] in
            Task { @MainActor in self?.finishVoice(id: voiceID) }
        }
        do {
            try AudioAPI.play(node)
            startBackstop(voice)
        } catch {
            node.stop()
            finish(voice)
        }
        return voice
    }

    /// The completion is a voice's real ending signal, but it can go missing
    /// (an interrupted engine, a system that completes differently). This is
    /// the safety net: a little after the audio should have ended, the voice
    /// finishes unless its node is still sounding.
    private func startBackstop(_ voice: Voice) {
        let id = voice.id
        let end = voice.end
        Task { [weak self] in
            guard let self else { return }
            var wait = max(0, end.timeIntervalSinceNow) + 0.35
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: UInt64(wait * 1_000_000_000))
                guard let v = self.active.first(where: { $0.id == id }) else { return }
                if v.node.isPlaying {
                    wait = 0.25 // the engine started late or stuttered: check again shortly
                    continue
                }
                self.finish(v)
                return
            }
        }
    }

    /// A playback completion comes back with just an identifier: finish the
    /// voice it belongs to, if that voice is still sounding.
    private func finishVoice(id: UUID) {
        guard let voice = active.first(where: { $0.id == id }) else { return }
        finish(voice)
    }

    /// One voice has finished, been pruned, or been dropped: clean up and let
    /// the sequential queue continue. Safe to call more than once per voice.
    private func finish(_ voice: Voice) {
        guard !voice.finished else { return }
        voice.finished = true
        active.removeAll { $0 === voice }
        if seqCurrent === voice { seqCurrent = nil }
        try? FileManager.default.removeItem(atPath: voice.path)
        if !active.contains(where: { $0.event.actor == voice.event.actor }), speaking.contains(voice.event.actor) {
            speaking.remove(voice.event.actor)
            onSpeakingChanged?(speaking)
        }
        refreshVolumes()
        pumpSeq()
    }

    private func pruneFinished(_ now: Date) {
        // A voice whose time has come and whose node has gone quiet is done,
        // however its ending signal arrived — or failed to.
        for v in active where v.end <= now && !v.node.isPlaying { finish(v) }
    }

    /// Drops the voice that started longest ago. The cut is abrupt; with the
    /// pool full, a skipped voice is better than a stalled room.
    private func dropOldest() {
        guard let oldest = active.min(by: { $0.start < $1.start }) else { return }
        oldest.node.volume = 0
        oldest.node.stop()
        finish(oldest)
    }

    private func freeNode() -> AVAudioPlayerNode? {
        let used = Set(active.map { ObjectIdentifier($0.node) })
        return nodes.first { !used.contains(ObjectIdentifier($0)) }
    }

    /// The voice that started last keeps its natural volume; everyone else
    /// that is still sounding is ducked while two or more overlap.
    private func refreshVolumes() {
        let ordered = active.sorted { $0.start < $1.start }
        for (i, v) in ordered.enumerated() {
            v.node.volume = i == ordered.count - 1 ? v.naturalVolume : v.naturalVolume * Self.duckLevel
        }
    }

    /// Shuts the whole voice apparatus down (app exit).
    func shutdown() {
        reset()
    }
}
