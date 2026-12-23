#!/usr/bin/env python3
"""PoC harness (measurements) for agent voices via macOS speech synthesis.

Reads a session's event folders (read-only), then runs the mechanical
experiments from the PoC issue: event extraction, the W-window overlap
analysis, render latency (single and burst), voice samples and the
failure-mode probes. Playback itself lives in poc_play.swift.

Usage:
  poc_measure.py extract  <session-dir>            # events as JSONL
  poc_measure.py wsweep   <session-dir>            # overlap stats per W
  poc_measure.py latency  <session-dir> [--voice V]
  poc_measure.py samples  <outdir>                 # voice audition files
  poc_measure.py failure  <outdir>                 # failure-mode probes
"""
import json
import os
import subprocess
import sys
import time
from datetime import datetime, timezone

# The natural en-US voices installed on this machine, tested for the PoC.
NATURAL_VOICES = ["Eddy (English (US))", "Flo (English (US))", "Reed (English (US))",
                  "Rocko (English (US))", "Samantha (English (US))", "Sandy (English (US))",
                  "Shelley (English (US))"]
FALLBACK_VOICE = "Samantha (English (US))"
# ~13 characters per second at say's default rate, plus a short pad.
CHARS_PER_SEC = 13.0
PAD_SEC = 0.3

SPEAKABLE_PUBLIC = {"message"}
SPEAKABLE_PRIVATE = {"private_whisper", "private_note"}


def parse_ts(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00"))


def human_names(session_dir):
    cfg = json.load(open(os.path.join(session_dir, "session.json")))
    return {h.get("name", "") for h in cfg.get("humans", [])}


def extract(session_dir):
    """Message events (public + rooms) and whispers/notes (private), in order.

    Stubs (private_whisper_stub / private_note_stub) are excluded: the public
    log must never be spoken as if it carried text. The sender copies under
    events/private-sent/ are excluded too, so a whisper is spoken once, from
    the recipient-side event.
    """
    events = []
    pub = os.path.join(session_dir, "events", "public")
    rooms = os.path.join(session_dir, "events", "rooms")
    priv = os.path.join(session_dir, "events", "private")
    skip = human_names(session_dir)

    def load(dirpath, kinds, kind):
        out = []
        if not os.path.isdir(dirpath):
            return out
        for name in sorted(os.listdir(dirpath)):
            if not name.endswith(".json") or name.startswith("."):
                continue
            d = json.load(open(os.path.join(dirpath, name)))
            if d.get("event_type") not in kinds:
                continue
            if d.get("actor") in skip:
                continue
            out.append({
                "kind": kind,
                "actor": d.get("actor", ""),
                "to": (d.get("stream_id", "").split("private:", 1)[1]
                       if kind != "message" else None),
                "room": (d.get("stream_id", "").split(":", 1)[1]
                         if kind == "message" and d.get("stream_id", "").startswith("room:")
                         else "lobby"),
                "text": (d.get("payload") or {}).get("text", ""),
                "created_at": d.get("created_at", ""),
                "file": os.path.join(dirpath, name),
            })
        return out

    events += load(pub, SPEAKABLE_PUBLIC, "message")
    if os.path.isdir(rooms):
        for room in sorted(os.listdir(rooms)):
            events += load(os.path.join(rooms, room), SPEAKABLE_PUBLIC, "message")
    if os.path.isdir(priv):
        for agent in sorted(os.listdir(priv)):
            events += load(os.path.join(priv, agent), SPEAKABLE_PRIVATE, "whisper")

    events.sort(key=lambda e: (parse_ts(e["created_at"]), e["file"]))
    for i, e in enumerate(events):
        e["order"] = i
    return events


def voice_map(actors):
    """Deterministic actor -> voice: sorted actors cycle the tested voices."""
    m = {}
    for i, a in enumerate(sorted(actors)):
        m[a] = NATURAL_VOICES[i % len(NATURAL_VOICES)]
    return m


def installed_voices():
    """Full voice names as `say -v '?'` lists them, e.g. 'Eddy (English (US))'."""
    out = subprocess.run(["say", "-v", "?"], capture_output=True, text=True).stdout
    names = set()
    for line in out.splitlines():
        if " #" not in line:
            continue
        before = line.split(" #")[0].rstrip()   # "<name> <locale>"
        name, _, _locale = before.rpartition(" ")
        names.add((name or before).strip())
    return names


def voice_installed(voice):
    out = subprocess.run(["say", "-v", "?"], capture_output=True, text=True).stdout
    return any(line.startswith(voice + " ") or line.startswith(voice + "  ")
               for line in out.splitlines())


def playback_seconds(text):
    return len(text) / CHARS_PER_SEC + PAD_SEC


def wsweep(session_dir):
    events = extract(session_dir)
    msgs = [e for e in events if e["kind"] == "message"]
    print(f"session: {os.path.basename(session_dir)}")
    print(f"events: {len(events)} speakable ({len(msgs)} messages, "
          f"{len(events) - len(msgs)} whispers/notes)")
    if msgs:
        ts = [parse_ts(e["created_at"]) for e in msgs]
        gaps = [(b - a).total_seconds() for a, b in zip(ts, ts[1:])]
        lens = [len(e["text"]) for e in msgs]
        lens.sort()
        print(f"message gaps: min {min(gaps):.2f}s, "
              f"<=0.5s {sum(1 for g in gaps if g <= 0.5)}, "
              f"<=1s {sum(1 for g in gaps if g <= 1)}, "
              f"<=1.5s {sum(1 for g in gaps if g <= 1.5)}, "
              f"<=2s {sum(1 for g in gaps if g <= 2)}")
        print(f"message text: median {lens[len(lens)//2]} chars "
              f"(~{playback_seconds(msgs[lens.index(lens[len(lens)//2])]['text']):.0f}s of audio), "
              f"max {lens[-1]} chars (~{playback_seconds(max(msgs, key=lambda e: len(e['text']))['text']):.0f}s)")
    print()
    print(f"{'W':>5} {'collisions':>11} {'overlap-s':>10} {'dropped':>8} {'lag-s med':>10} {'lag-s max':>10}")
    for w in (0.5, 1.0, 1.5, 2.5):
        # Sequential path: events play one at a time, starting at max(arrival,
        # previous end). Collision path: an event arriving within W of the
        # previous arrival, while something still plays, joins on its own node
        # (cap 3, oldest dropped). Lags are the sequential backlog.
        active = []            # (start, end) currently sounding
        end_prev = float("-inf")
        arrival_prev = None
        overlaps = 0
        overlap_secs = 0.0
        dropped = 0
        lags = []
        for e in events:
            t = parse_ts(e["created_at"]).timestamp()
            dur = playback_seconds(e["text"])
            active = [(s, en) for (s, en) in active if en > t]
            if arrival_prev is not None and t - arrival_prev < w and active:
                if len(active) >= 3:
                    dropped += 1
                    active.pop(0)
                overlaps += 1
                overlap_secs += max(0.0, min(t + dur, max(en for _, en in active)) - t)
                active.append((t, t + dur))
                # a collision plays on its own node; it does not move the
                # sequential queue, matching the player design
            else:
                start = max(t, end_prev)
                lags.append(start - t)
                end_prev = start + dur
                active.append((start, start + dur))
            arrival_prev = t
        lags.sort()
        med = lags[len(lags) // 2] if lags else 0.0
        mx = lags[-1] if lags else 0.0
        print(f"{w:>5.1f} {overlaps:>11} {overlap_secs:>10.1f} {dropped:>8} {med:>10.1f} {mx:>10.1f}")
    print()
    print("(collisions = events starting within W of the previous arrival while")
    print(" something still plays; overlap-s = summed seconds of two voices at")
    print(" once; lag = how far sequential playback trails event arrivals)")


def render_one(voice, text, outpath):
    t0 = time.monotonic()
    p = subprocess.run(["say", "-v", voice, "-o", outpath, text],
                       capture_output=True, text=True)
    return time.monotonic() - t0, p.returncode, p.stderr.strip()


def latency(session_dir, voice=None):
    events = [e for e in extract(session_dir) if e["kind"] == "message"]
    actors = sorted({e["actor"] for e in events})
    vm = voice_map(actors)
    print(f"rendering {len(events)} messages, one at a time")
    lats = []
    tmp = "/tmp/poc-latency"
    os.makedirs(tmp, exist_ok=True)
    for e in events:
        v = voice or vm[e["actor"]]
        lat, rc, err = render_one(v, e["text"], f"{tmp}/ev-{e['order']:04d}.aiff")
        lats.append((lat, len(e["text"]), rc, err))
    ok = [l for (l, _, rc, _) in lats if rc == 0]
    ok.sort()
    if ok:
        print(f"latency: n={len(ok)} mean={sum(ok)/len(ok):.2f}s "
              f"median={ok[len(ok)//2]:.2f}s p95={ok[int(len(ok)*0.95)]:.2f}s max={ok[-1]:.2f}s")
    fails = [(l, n, err) for (l, n, rc, err) in lats if rc != 0]
    if fails:
        print(f"failures: {len(fails)}")
        for f in fails[:5]:
            print("  ", f)
    # chars-per-second actually achieved
    cps = [n / l for (l, n, rc, _) in lats if rc == 0 and l > 0]
    if cps:
        cps.sort()
        print(f"achieved rate: median {cps[len(cps)//2]:.1f} chars/s "
              f"(harness assumed {CHARS_PER_SEC})")

    # Burst: the busiest one-second window among event arrivals.
    ts = [parse_ts(e["created_at"]).timestamp() for e in events]
    best, best_i = 0, 0
    for i in range(len(ts)):
        n = sum(1 for t in ts if ts[i] <= t < ts[i] + 1.0)
        if n > best:
            best, best_i = n, i
    if best >= 3:
        burst = [e for e in events if ts[best_i] <= parse_ts(e["created_at"]).timestamp() < ts[best_i] + 1.0]
        print(f"\nburst test: {len(burst)} events inside one second")
        procs = []
        t0 = time.monotonic()
        for e in burst:
            v = voice or vm[e["actor"]]
            procs.append((subprocess.Popen(["say", "-v", v, "-o",
                           f"{tmp}/burst-{e['order']:04d}.aiff", e["text"]],
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE), e))
        results = []
        for p, e in procs:
            _, err = p.communicate()
            results.append((time.monotonic() - t0, p.returncode))
        for (done, rc), e in zip(sorted(results), burst):
            print(f"  order {e['order']}: finished +{done:.2f}s rc={rc}")
        print(f"  total wall: {time.monotonic() - t0:.2f}s for {len(burst)} renders")
    else:
        print(f"\nburst test: no window with >=3 arrivals (busiest: {best})")


def samples(outdir):
    os.makedirs(outdir, exist_ok=True)
    line = ("Hour forty of the winter blackout. The cabinet decides now, "
            "and the corridor listens.")
    voices = NATURAL_VOICES + ["Zarvox", "Ralph"]
    for v in voices:
        out = os.path.join(outdir, v.split(" (")[0].lower() + ".aiff")
        lat, rc, err = render_one(v, line, out)
        print(f"{'ok ' if rc == 0 else 'FAIL'} {v:<28} {lat:.2f}s -> {os.path.basename(out)}")
    # A 7-voice cast reading the same line, back to back, as one file each is
    # awkward to audition; also render a mixed sequence for the cabinet cast.
    actors = ["Andreas Babler", "Beate Meinl-Reisinger", "Christian Stocker",
              "Gerhard Karner", "Klaudia Tanner", "Markus Marterbauer", "Peter Hanke"]
    vm = voice_map(actors)
    paths = []
    for a in actors:
        out = os.path.join(outdir, "cast-" + a.split()[-1].lower() + ".aiff")
        lat, rc, _ = render_one(vm[a], f"{a} speaking. {line}", out)
        paths.append(out)
        print(f"cast {a:<24} -> {vm[a]}")
    concat = os.path.join(outdir, "cast-sequence.aiff")
    if all(os.path.exists(p) for p in paths):
        # afconvert-based concat is fiddly; keep the files separate and note it.
        print("cast files kept separate for auditioning")


def failure(outdir):
    os.makedirs(outdir, exist_ok=True)
    cases = [
        ("empty", "", FALLBACK_VOICE),
        ("spaces-only", "   ", FALLBACK_VOICE),
        ("non-ascii", "Miriam Kovač: ä ö ü č ž ñ é — and an emoji 🎭", FALLBACK_VOICE),
        ("long-1200", ("The cabinet must weigh the diesel allocations, the hospital "
                       "fuel and the federal railway, and say what comes first. ") * 17, FALLBACK_VOICE),
        ("missing-voice", "This voice does not exist.", "Definitely Not A Voice"),
        ("no-spaces", "Supercalifragilisticexpialidocious"*20, FALLBACK_VOICE),
    ]
    for name, text, voice in cases:
        out = os.path.join(outdir, f"{name}.aiff")
        t0 = time.monotonic()
        p = subprocess.run(["say", "-v", voice, "-o", out, text],
                           capture_output=True, text=True)
        lat = time.monotonic() - t0
        size = os.path.getsize(out) if os.path.exists(out) else 0
        print(f"{name:<14} rc={p.returncode} {lat:.2f}s file={size}B "
              f"err={p.stderr.strip()[:80]!r}")


def main():
    if len(sys.argv) < 3:
        print(__doc__)
        sys.exit(2)
    cmd, arg = sys.argv[1], sys.argv[2]
    if cmd == "extract":
        for e in extract(arg):
            print(json.dumps(e, ensure_ascii=False))
    elif cmd == "wsweep":
        wsweep(arg)
    elif cmd == "latency":
        voice = None
        if "--voice" in sys.argv:
            voice = sys.argv[sys.argv.index("--voice") + 1]
        latency(arg, voice)
    elif cmd == "samples":
        samples(arg)
    elif cmd == "failure":
        failure(arg)
    else:
        print(__doc__)
        sys.exit(2)


if __name__ == "__main__":
    main()