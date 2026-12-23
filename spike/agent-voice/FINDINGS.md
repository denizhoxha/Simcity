# Voice PoC findings — macOS speech synthesis

Measured 2026-12-22 on this machine (macOS, Xcode 27.3 / build 27C47).
These findings are authoritative where they differ from the assumptions in
the implementation issue. Harness: `poc_measure.py` (analysis) and
`poc_play.swift` (throwaway player, not shipped, not part of the app
target). Both read the recorded session directories directly; the engine is
untouched.

## What was measured

- `say -v '?'` inventory, W-sweep over recorded sessions, `say -o` render
  latency, concurrent-render burst, six failure-mode cases, voice samples,
  and a full scheduling rehearsal through the Swift player.
- Sessions available on this machine: **Austria Cabinet** (7 agents, 38
  speakable events) and **Seven Villagers** (6 agents + 1 human, 56 events).
  The `examples/interview-senior-backend/` directory is a cast only — there
  is no recorded session for it here, so it could not be used.

## 1. Collision window W = 1.5 s is confirmed

True crosstalk (two events close enough in time to talk over each other) in
the recorded sessions sits between **0.54 s and 1.5 s**:

| session | min gap | gaps ≤1 s | ≤1.5 s | ≤2 s |
|---|---|---|---|---|
| Austria Cabinet | 0.57 s | 3 | 3 | 3 |
| Seven Villagers | 0.54 s | 3 | 5 | 7 |

Sweeping W over both sessions (collision = event arriving within W of the
previous arrival while something still plays; cap 3 voices, oldest dropped):

| W | Austria collisions | Villagers collisions |
|---|---|---|
| 0.5 s | 0 | 0 |
| 1.0 s | 4 | 4 |
| **1.5 s** | **5** | **6** |
| 2.5 s | 5 | 10 |

- W = 0.5 s catches **none** of the real crosstalk — it would queue events
  that were meant to overlap.
- W = 1.5 s catches all of it in both sessions.
- W = 2.5 s over-triggers: in Villagers it pulls in mere turn changes
  (2–2.5 s apart) as if they were crosstalk (6 → 10 collisions). That is
  noise, not simultaneous speech.

**Keep W = 1.5 s.**

## 2. Rendering is not the bottleneck

`say -v <voice> -o <file> <text>` on the actual transcripts:

- median message (657 chars, ~51 s of audio): **0.66 s** to render
  (mean 0.74 s, p95 1.21 s, max 1.23 s) — roughly **1000 chars/s, ~75×
  realtime**.
- burst test: the four longest messages (709–785 chars) rendered
  **concurrently** all finished in **1.24 s total** wall time.

A serial render queue therefore never falls behind live event arrival; even
a four-way burst is absorbed in about a second. The implementation can keep
the simple serial queue proposed in the issue.

## 3. `say` never fails — the harness must guard

Every failure case returned exit code 0:

| case | result |
|---|---|
| empty text | 4 KB **silent** AIFF (header only) |
| spaces only | same silent file |
| unknown voice name | renders with the **default voice**, no error |
| non-ASCII (ä ö ü č ž ñ é) | renders fine |
| 1200 chars | renders fine (1.77 s, 4.9 MB) |
| 1200 chars, no spaces | renders fine (2.3 MB) |

Two guards the implementation needs:

1. **Skip empty/whitespace-only text before rendering** — otherwise you get
   silent audio that still consumes a playback slot.
2. **Verify the voice is installed** (`say -v '?'`) and fall back explicitly
   — an unknown voice name silently produces default-voice audio instead of
   failing, so a typo in the registry would go unnoticed.

Long messages and non-ASCII need no special handling.

## 4. Voice inventory and samples

188 voices installed; the natural en-US set is exactly **7**: Eddy, Flo,
Reed, Rocko, Samantha (listed twice by `say -v '?'`), Sandy, Shelley. No
Enhanced/Premium tiers are installed on this machine.

All 7 render correctly, as do the classic voices (Zarvox, Ralph — available
if a "robot" voice is ever wanted, not recommended). Samples are in
`samples/`: one per voice (`eddy.aiff` … `shelley.aiff`) plus a deterministic
cast mapping for the Austria cabinet (`cast-<name>.aiff`, sorted actors
cycling the voice list).

**Auditioning is a listening test**: which voice
fits which persona, whether 60% ducking reads better than none, and whether
whispers should be audible at 30% or muted. Run `./poc_play <session>` (or
play the sample files) to decide; the harness exposes `--duck`,
`--whisper-volume`, `--w`, and `--volume` flags for the audition.

## 5. Scheduling rules verified in a real player

`poc_play.swift` implements the proposed rules end to end: serial `say`
render queue, `AVAudioEngine` with a pool of 3 `AVAudioPlayerNode`s,
sequential playback plus the W collision window, per-seat pan, ducking,
reduced whisper volume, oldest-voice drop on overflow, and a JSONL log of
arrival / render / playback / overlap / drop per event.

- `--dry-run` replays recorded arrival times through the same scheduler. Its
  output matches the analysis harness exactly (Austria W=1.5: 5 collisions,
  4 drops; Villagers: 6 collisions, 5 drops).
- Live mode plays through the speakers; the collision path was exercised
  end to end (one agent speaking, a second arriving immediately and playing
  on its own node). Logs in `logs/`.

Note: `AVAudioPlayerNode.play()` and `engine.connect(_:to:format:)` are
deprecated on the current SDK; the shipped implementation should use the
current API. This is a throwaway harness, so it was left as is.

## 6. New finding the issue did not anticipate: playback lags badly

The recorded transcripts have **median ~600-char messages ≈ ~50 s of audio
each**, arriving every ~30–90 s. Sequential playback therefore falls
**10–30 minutes behind** event arrival:

| session | median lag | max lag |
|---|---|---|
| Austria Cabinet | ~576 s | ~1165 s |
| Seven Villagers | ~962 s | ~1701 s |

Consequences for the implementation issue:

- The **speaking indicator is not cosmetic** — without it the UI gives no
  signal that the audio is minutes behind the session.
- The W collision rule only makes sense when audio is near-live; with a large
  backlog, every new event overlaps the backlog audio. (The overlap-seconds
  metric in the sweep inflates for this reason.)
- A **catch-up / jump-to-live affordance** becomes a priority follow-up, not
  a nicety. At minimum the UI should surface how far behind it is.

## 7. Event mapping rules (verified)

Speakable events: `message` (public log and room logs) and
`private_whisper` / `private_note` (recipient side). Must be excluded:

- `*_stub` event types — the public log must never be spoken as if it
  carried text;
- `events/private-sent/` sender-side copies — a whisper would otherwise be
  spoken twice;
- the human's own utterances (`session.json` → `humans[].name`);
- empty text (see guard 1 above).

Order events by `(created_at, file path)`. Derive the whisper recipient from
`stream_id` (`private:<agent>`); room messages come from `events/rooms/<room>/`
with `stream_id` `room:<name>`.

## Limitations

- Only two recorded sessions exist on this machine; the interview example
  could not be tested.
- No Enhanced/Premium voices installed, so the audition is limited to the 7
  natural + classic voices.
- Voice-persona fit, ducking level, and whisper policy are judgment calls;
  samples and harness flags are provided to audition them.

## Reproducing

```bash
cd spike/agent-voice
python3 poc_measure.py extract  <session-dir>   # speakable events
python3 poc_measure.py wsweep   <session-dir>   # W sweep + lag
python3 poc_measure.py latency  <session-dir>   # render latency
python3 poc_measure.py failure  /tmp/poc-fail   # failure modes
python3 poc_measure.py samples  /tmp/poc-samples
swiftc -O poc_play.swift -o poc_play
./poc_play <session-dir> --dry-run              # schedule rehearsal
./poc_play <session-dir> --limit 4 --demo-collision   # hear it
```