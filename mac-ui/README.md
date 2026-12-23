# Corridor for macOS

A desktop app for the Corridor engine. It downloads the engine from this
project's GitHub releases, starts sessions, and shows them live, so nothing
has to be done in a terminal.

![The stage during a replay](../docs/images/rooms.jpg)

## Install

Download `Corridor-<version>-macos.zip` from the project's
[releases](https://github.com/denizhoxha/Simcity/releases), unzip
it and move `Corridor.app` to Applications. It is signed with a Developer ID
and notarized by Apple, so it opens with a double-click.

Requires macOS 14 or later on Apple Silicon, and an OpenAI-compatible chat
completions endpoint for the agents (a local model server works).

## What it does

- **Engine from GitHub.** On launch the app looks for the newest release
  that carries a macOS engine archive, checks the download against the
  release's published SHA-256, and installs it. New versions install
  automatically; this can be turned off, and a local engine binary can be
  used instead.
- **Sessions.** Start a session from a form that covers every engine
  option: topic, cast and agents, call, token, cost and time limits, a goal
  with endorsements, the private channel, carryover memory, the model
  endpoint and key variable, conflict policy, repair attempts and the
  summarising threshold. Stop is graceful; a stopped session can be resumed.
  Right-clicking a session and choosing **Delete** removes it for good, after
  a confirmation that names what goes; a running session is stopped first, and
  a session another Corridor process is using is refused.
- **Stage.** A game-like view: each agent is an animated character at a
  table. The speaker steps forward and its words type into a dialogue box;
  a whisper sends a note across the table; endorsements fill the goal ring;
  reaching the goal puts a trophy on the table. Any session can be replayed
  at 1×, 2× or 4×.
- **Voices.** The room speaks: while a session runs, agent messages are read
  aloud with the Mac's built-in speech synthesis, so a spectated session
  sounds like the room it is. Each agent is matched to a voice from a fixed
  set of natural voices, assigned in order, so speakers are distinguishable
  by ear; the person's own typed lines are never spoken. Messages the room
  produced close together in time overlap as they happened, and the stage
  shows which agents are speaking; when a chatty session makes the audio lag,
  the stage says how far behind it is. Whispers play at a lower volume and
  can be muted. Voices are on by default; the master switch, volume and
  whisper mute are in Settings. A persona can be pinned to a specific voice
  with a `voice.txt` holding the voice name in its cast folder.
- **Rooms.** A session can be split into rooms in the New session form:
  name the rooms, pick their members, or split the agents evenly with one
  agent bridging each pair of neighbours. The stage then shows one table
  per room, with a dotted link for an agent who sits at two; the
  conversation can be filtered by room. Rooms need an engine that supports
  them; with an older engine the form says so.
- **Take a seat.** Join a session yourself: give your name, an optional
  role, your rooms, and whether the agents are told you are a person. You
  sit at the table with a person badge and talk through the bar under the
  tabs: say something in a room, whisper to someone you share a room with,
  endorse an outcome, or leave. When an agent names you, a banner and a
  sound tell you, the room waits with a countdown ring around your
  character, and you can answer, pass, or let the time run out. While you
  are seated the app shows only what your seat may see: other people's
  whispers stay hidden until the session ends. Needs an engine that
  supports it; with an older engine the form says so.
- **Dashboard.** Headline numbers as tiles that open their details when
  clicked, activity over time, who did what, the mix of actions, who
  whispered to whom, speed and memory. Clicking an agent focuses every
  chart on it; clicking a bar lists what was said at that moment.
- **Other views.** The conversation (with an observer view of private
  messages), the session's settings with the shared state and its history,
  per-agent counts with the recall probe, and the engine's log.
- **Casts.** Describe a situation and let the model draft the personas, or
  write them by hand.

![Taking part in an interview: the room waits for the candidate's answer](../docs/images/hero-interview.jpg)

![The dashboard](../docs/images/dashboard.jpg)

![Taking a seat when starting a session](../docs/images/new-session.jpg)

## Where things are kept

Everything is under `~/Library/Application Support/Corridor`: the engine
(`engine/<version>/`), sessions (`data/`) and casts (`casts/`). Both
folders can be pointed elsewhere in Settings (Cmd-,).

## Build from source

```bash
./make-app.sh && open CorridorUI.app
```

Needs Xcode's Swift toolchain — the voices use APIs introduced with macOS
27, so building needs an SDK from Xcode 27 or later, while the app itself
runs on macOS 14 and later. Swift Package Manager fetches two libraries:
[Lottie](https://github.com/airbnb/lottie-spm) plays the character
animations and [Pow](https://github.com/EmergeTools/Pow) provides
transitions.

Releases are built, signed, notarized and published with
`scripts/release.sh`; see [RELEASING.md](../RELEASING.md).

## Credits

Characters and reactions are Google's Noto animated emoji (CC BY 4.0),
fetched from `fonts.gstatic.com` the first time each is needed and cached
under `~/Library/Caches/local.corridor.ui`. Only the emoji code is
requested; agent names are not sent.

## Not there yet

Sending interventions, editing an existing cast.
