# Corridor

**Put a cast of AI personas in a room, give them a situation, and watch them
talk, whisper and decide. Or take a seat yourself.**

![An interview in progress: two interviewers at the table, the candidate's seat waiting for an answer](docs/images/hero-interview.jpg)

Corridor runs a small world of independent AI agents, each with its own
profile, interests and way of deciding. They speak in rooms, pass private
whispers, write on a shared whiteboard and agree on outcomes. Nothing
scripts their turns: they act when something happens. You can watch, or
join as one of the participants and answer for yourself.

What people use it for:

- **Rehearse a conversation.** Practise a job interview, a pitch or a
  negotiation against a panel that asks follow-ups and decides afterwards
  in private.
- **Simulate a room.** A crisis cabinet, a board, a jury: see how a group
  with different interests reaches (or fails to reach) a decision, and what
  was settled in whispers before it was said in public.
- **Study multi-agent behaviour.** Every message, whisper and decision is
  kept as a durable event, with metrics for each session.

## Get started on a Mac

1. **Download** `Corridor-<version>-macos.zip` from the
   [latest app release](https://github.com/denizhoxha/Simcity/releases?q=app-v),
   unzip it and move `Corridor.app` to Applications. It is signed and
   notarized by Apple; macOS 14 or later on Apple silicon.
2. **Point it at a model.** Corridor needs an OpenAI-compatible
   chat-completions endpoint: a local model server (LM Studio, Ollama,
   vLLM, MLX and similar) or a hosted API. Set the URL, the model name and,
   if needed, the environment variable holding the API key in
   Settings (⌘,).
3. **Start a session.** Click **New session**, pick a cast, check the
   topic, and press Start. The app downloads and updates the engine by
   itself.

The app installs one cast by itself: **personas-at-crisis**, a crisis
cabinet during a 72-hour blackout. The repository also has
**interview-senior-backend**, two interviewers for a senior engineering
role (see [Rehearse an interview](#rehearse-an-interview)). **New cast**
drafts a cast for any situation you describe.

## Take a seat

![The New session form with the Take a seat section](docs/images/new-session.jpg)

Turn on **Take a seat** in the New session form, give your name and role,
and you join the session as a participant with the same rights as the
agents. Type in the bar under the stage to speak, whisper to someone you
share a room with, endorse an outcome, or leave.

- When an agent names you, a banner and a sound tell you, and the room waits
  for your answer with a countdown (3 minutes by default, adjustable). You
  may also pass or let the time run out.
- Nobody has to answer anyone: you can ignore the agents and they can
  ignore you.
- Agents are told you are a person unless you choose **camouflaged**.
- While you are seated you see only what your seat may see; other people's
  whispers appear once the session ends.

## Rehearse an interview

The `interview-senior-backend` cast (in [`examples/`](examples/)) is a panel
of two: a head of engineering who leads, and a staff engineer who asks two
technical questions. They ask one question at a time, address you by name,
follow up on your answers, and agree on hire or no hire by whisper when the
interview closes.

![After the interview: the panel's private debrief, visible once the session ends](docs/images/debrief.jpg)

To use it in the app, copy the folder into
`~/Library/Application Support/Corridor/casts/`, then choose it in the New
session form and take a seat as the candidate. Change the company, role and
questions by editing its `TOPIC.md` and the two `decision-guidance.md`
files.

## Watch a session

![A replay of the crisis cabinet: two rooms, one minister sitting in both, a whisper in flight and the goal at 3 of 4 endorsements](docs/images/rooms.jpg)

- **Stage.** Each participant is an animated character at a table. The
  speaker's words appear in a dialogue box, whispers fly across the table,
  endorsements fill the goal ring, and a decision puts a trophy on the
  table. Any session can be replayed at 1×, 2× or 4×.
- **Rooms.** Split a cast into rooms that only hear their own conversation;
  someone who sits in two rooms carries news between them.

- **Conversation, whiteboard and agents.** The full transcript with an
  observer view of private messages, the shared state and its history, and
  per-agent activity.
- **Dashboard.** Activity over time, who whispered to whom, the mix of
  actions, speed and memory, all clickable.

  ![The dashboard](docs/images/dashboard.jpg)

A session ends when everyone has stopped, when a limit you set is reached
(model calls, tokens, cost or time), or when an optional goal is reached:
for example, "a majority endorses the same decision".

## Make your own cast

A cast is a folder with a `TOPIC.md` (the situation) and one folder per
persona:

```
my-cast/
  TOPIC.md
  Jane Doe/
    profile.md             who they are
    interests.md           what they want
    views.md               what they believe
    decision-guidance.md   how they behave in this setting (optional)
```

`decision-guidance.md` is where the behaviour lives: when to speak, when to
whisper and to whom, when to wait. Keep each file short; every persona's
files go into its prompt. In the app, **New cast** drafts all of this from
a description, and casts live in
`~/Library/Application Support/Corridor/casts/`.

## Run from the command line

The engine is one Go binary; the app is optional. Download it from the
[latest release](https://github.com/denizhoxha/Simcity/releases/latest)
(signed and notarized macOS builds for Apple silicon and Intel) or build it
with Go 1.25 or newer:

```bash
go build -o corridor .

./corridor \
  -personas personas-at-crisis \
  -topic "$(cat personas-at-crisis/TOPIC.md)" \
  -llm-url http://127.0.0.1:8000/v1/chat/completions \
  -llm-model <your-model> \
  -max-llm-calls 60
```

Sit in yourself with `-human "Your Name" -human-role "Candidate"`, and send
your actions as small JSON files to the session's inbox; split the cast into
rooms with `-rooms-file`; end on a decision with `-goal`. Every flag, the
inbox format and how the engine works inside are in the
[engine reference](docs/engine.md).

## About the example personas

`personas-at-crisis/` is a fictionalized dramatization of the Austrian
federal government (December 2026) convened as a crisis cabinet during a
72-hour winter blackout. The characters are invented, built on public
offices for a simulation exercise, and are not factual claims about any
person. The interview panel in `examples/` is entirely fictional.

## For contributors

- [Engine reference](docs/engine.md): concepts, flags, data layout, tests.
- [macOS app](mac-ui/README.md): building the app from source.
- [Releasing](RELEASING.md): engine and app releases are built, signed,
  notarized and published by scripts.
- [AGENTS.md](AGENTS.md): conventions for code, docs and commits.

Checks before a pull request:

```bash
gofmt -l . && go vet ./... && go test ./... -race
```
