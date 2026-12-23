# Agent voice spike

An experimental branch holding a proof-of-concept for giving Corridor
agents a voice with macOS speech synthesis (`say` plus AVAudioEngine),
along with the measurements behind it. This branch is a reference for the
real implementation and is not intended to be merged.

What is here:

- `FINDINGS.md` — what was measured on recorded sessions and what it implies
- `poc_measure.py` — analysis harness: event extraction, collision-window
  sweep, render latency, failure modes, voice samples
- `poc_play.swift` — throwaway player: voice registry, serial render queue,
  and AVAudioEngine playback rehearsing the scheduling rules a shipped
  version would use (collision window, ducking, seat pan, whisper volume)
- `samples/` — rendered voice samples for auditioning
- `logs/` — JSONL logs from the harness runs

To run (needs a recorded Corridor session directory):

    swiftc -O poc_play.swift -o poc_play
    ./poc_play <session-dir> --dry-run               # schedule rehearsal
    ./poc_play <session-dir> --limit 4               # hear it
    python3 poc_measure.py wsweep <session-dir>      # measurements
