# Simcity — Corridor: an event-sourced multi-agent simulation

A zero-infrastructure, event-sourced multi-agent simulation: independent LLM
agents (personas) share a durable event world with public, state and
per-recipient private streams. There is no scheduler and no world tick —
agents act when woken by events, choose exactly one action per cycle from a
versioned vocabulary, and whisper to each other over a private channel whose
*existence* is public but whose *content* never is. The scenario — political
war room, crisis cabinet, anything else — is just the topic string you feed
it; the engine is scenario-agnostic.

- **Stack:** Go standard library plus [fsnotify](https://github.com/fsnotify/fsnotify) for file change notifications. Modules: `types → storage → queue → llm → world → inbox → agents`, one binary, one process, one LLM endpoint.

## Action vocabulary

Each cycle an agent returns exactly one JSON object:

```
say(text) | note(to, text) | whisper(to, text) | change_state(k,v) | wait | stop
```

- `note` — a short private written message for exactly one other agent: a
  record, a memo, a matter of record.
- `whisper` — a private message spoken in confidence, settled in the
  corridor. Whispers are how this room is really governed.

Both private actions commit a per-recipient event under
`events/private/<recipient>/` plus a public stub (`passes a private note/whisper
to X`) — the public log records that a message was passed, never what it said.
A third immutable event — a **sender copy** under
`events/private-sent/<sender>/` — lets the sender see its own text later; the
public log still never carries content.

## Rooms

A session can partition its conversation into **rooms**: each room is a
stream only its members read and write, and a message wakes only the room's
members. Rooms are declared once, in a file passed with `-rooms-file` at
session creation; the declaration is stored in the session and is
authoritative on resume. A session without a rooms file has one shared room
(the public stream) that every agent is in — everything else about such a
session is unchanged.

```json
{
  "max_members_per_room": 12,
  "max_rooms_per_agent": 3,
  "rooms": [
    { "id": "lobby",   "members": [] },
    { "id": "cabinet", "members": ["Chancellor", "Treasurer"] },
    { "id": "security", "members": ["DefenseMinister", "ChiefOfStaff"] }
  ]
}
```

- A `say` names its room with `"room": "<id>"`. Omit it to speak in the room
  of the events that woke you; an agent in several rooms with no triggering
  room event must set it explicitly (the session rejects the ambiguous form).
- A message in a room of k members wakes exactly k−1 agents: the members
  except the speaker.
- `note` and `whisper` reach an agent you share a room with; reaching anyone
  else needs `"private_across_rooms": true`.
- Two caps keep rooms meaningful: `max_members_per_room` (default 12) and
  `max_rooms_per_agent` (default 3). Every agent must be in at least one
  room.
- The prompt shows one subsection per room the agent is in, headed by the
  room's id and members; its budget share is divided among its rooms, with
  the room that triggered the cycle getting at least half.

## A human participant

One person can take a seat in a session and take part like any agent:
speak in their rooms, whisper, endorse an outcome, write to the shared
state, stay silent or leave. Agents can address them, whisper to them or
ignore them; the person may ignore the agents just as well.

```bash
./corridor -topic "..." -human "Anna Berger" -human-role "Mayor of Linz"
./corridor -topic "..." -rooms-file rooms.json -human "Anna Berger" -human-rooms cabinet
```

- **Same rules.** The seat is a participant for every world rule: room
  membership and caps, who may whisper to whom, endorsing only one's own
  key, and the goal majority (three agents and a person: a majority is
  three). The person makes no model calls and uses no call, token or cost
  budget.
- **Inbox.** The person's actions arrive as JSON files in
  `<session>/inbox/<name>/`, in the agents' action vocabulary plus an `id`:
  `{"id":"a1","action":"say","text":"...","room":"cabinet"}`. Write each
  file under a temporary name (starting with `.` or ending in `.tmp`) and
  rename it into place. The engine applies it, then moves it to `done/` or
  `rejected/` with the outcome and reason. The id makes it idempotent: the
  same id commits once, across restarts too. Files written while the engine
  is stopped are applied on resume.
- **Courtesy wait.** When an agent's message in a room names the person,
  that room waits for them (`-human-wait`, default 180 seconds): its own
  messages wake none of its agents until the person answers there, passes
  (`{"action":"wait"}`, optionally with a `room`), leaves, or the time runs
  out. Agents woken by something else (a whisper, another room) act
  normally, and what they say in the waiting room is accepted. The wait is
  recorded as `waiting_for` and `wait_closed` events in the room's stream.
  A whisper to the person never opens a wait.
- **Disclosure.** By default agents are told the person is human: they are
  marked in the participant and member lists and agents see when a room is
  waiting for them. With `-human-camouflaged` the person is listed like any
  participant and no prompt mentions a person or a wait; `session.json` and
  the metrics still record who is human.
- **Ending.** A session does not end because every agent stopped while the
  person is still seated; it ends when everyone has stopped, or on a cap or
  the goal. Leaving is `{"action":"stop"}`. The session-end pass runs for
  agents only.
- **Metrics.** `metrics.json` gains a `human` block: actions by type, how
  often agents named the person and who did, and how waits ended
  (answered, passed, timed out, left) with the median wait.

## Agent memory

Agents remember, within and across sessions, under strict access
control. All access decisions live in the world layer; an agent's code path
reaches only its own memory:

- **Private history in the prompt.** Each agent's prompt carries the
  private exchanges it is party to (received and sent), labelled by origin.
- **Budget-driven retrieval.** The prompt is assembled under a token
  budget (see *Prompt budget* below). When a section's history does not fit,
  candidates are ranked deterministically by
  `w_recency·recency + w_relevance·relevance + w_salience·salience`.
  Selection is **coverage before depth**: every private message the agent
  received or sent, and every public message that addresses it by name, gets
  at least a marked 240-character excerpt (`[excerpt, full text omitted]`);
  the best-ranked ones are then upgraded to full text. Name matching is
  word-based and rune-aware, so "Andreas —" and "Babler's" both address
  Andreas Babler.
- **Bounded consolidation.** When the prompt overflows, one bounded LLM
  pass distills the oldest unsummarised raw events into the agent's own
  memory index (`<session>/memory/<agent>/index.jsonl`): a summary of at most
  600 characters whose provenance must cite events from that window. The
  model is shown the agent's current notes and may **supersede** one; a
  superseded note is hidden from the prompt but never deleted. Notes render
  under *"Your own notes (may be wrong)"*. One more pass runs for every
  non-failed agent at session end (see *Budgets and the session-end pass*).
- **Origin labels.** Every prompt item is labelled `witnessed`
  (raw event — it records what was *said*, not that it is *true*),
  `ratified` (committed state), or `inferred` (model-produced memory).
- **Carryover memory (on by default; `-carryover=false` turns it off).**
  The session-end pass makes one distillation call per agent over its
  current notes and appends one entry covering the whole session to
  `<data-dir>/memory/<agent>/carryover.jsonl` (fallback when the call is
  refused or invalid: the agent's newest note). The next session renders the
  entries newest-first, only in the owning agent's prompt, labelled
  `[inferred]`, within the configured `carryover_cap`, and records the
  starting file version so runs stay comparable.

### Prompt budget

The budget is the estimated size of one agent prompt (system plus user
prompt; tokens are estimated as characters / 4). The system prompt, topic,
world state and the new events since the agent's last cycle are always
included. The remainder is split into shares:

| Section | Share |
|---|---|
| Private exchanges (received and sent) | 30% |
| Public conversation | 45% |
| The agent's own notes | 15% |
| Carryover | 10%, capped at 500 tokens |

A section that needs less than its share releases the rest to private,
public and notes, in that order, so the whole budget is used. The default
total is **16,000 tokens**. The config is recorded in `session.json` when a
session is created (`prompt_budget`), and a resumed session keeps its
recorded value. In-cycle consolidation starts when the overflow passes
`consolidate_above` (default 1,500 tokens). The agent system prompt asks for
short messages (public under about 120 words, private under about 80);
message length drives recall more than any weight.

### Budgets and the session-end pass

`-max-llm-calls`, `-max-tokens`, `-max-cost` and `-max-wall-clock` are hard
session caps; all default to 0 (unlimited). When a call cap is set, part of
it is reserved for the session-end pass: one call per agent, two with
carryover on (the default), never more than a quarter of the cap. The startup log states
the reserve and what remains for decision calls. Each end-pass step makes one attempt,
plus one repair attempt when the answer cites an event outside the allowed window or
exceeds the summary length cap; the repair message names the problem concretely and the
repair uses the reserve if any is left, else the regular budget, else the step counts as
failed. Agents the reserve
cannot serve are counted as skipped. A session that ends on the token, cost
or wall-clock cap gets no end pass. Every outcome is visible in
`metrics.json` (`end_pass_ran`, `end_pass_nothing_to_do`,
`end_pass_skipped_budget`, `end_pass_failed`, `end_pass_timeout`,
`end_pass_repaired`).

An **offline recall probe** (observer-run, not part of a session) scores how
much relevant private history a prompt actually retains, before and after the
memory changes:

```
./corridor -probe <session-id> -probe-agent <name> [-probe-position <seq>] [-probe-legacy] [-probe-total-tokens <n>] [-probe-llm]
```

It writes `artifacts/recall_probe_<agent>_<mode>.json`. For received
private, sent private and public-addressed messages it reports how many are
present as **full text**, as an **excerpt**, or **missing**, plus a
`budget_breakdown` (per section: demand, allocated, used for full text, used
for excerpts, left over) taken from the same code path the live cycle uses.
`-probe-total-tokens` changes only the total for the measurement.
`-probe-llm` additionally asks the model for the first sentence of each
private message, identified by its stream and sequence reference, and
classifies the answers as correct, wrong, unknown or error. `-probe-legacy`
rebuilds the pre-memory prompt for the baseline.

The session metrics artifact additionally reports `memory_entries_total`,
`memory_consolidations`, `memory_supersessions`, `consolidation_tokens`,
`consolidation_latency_p50_ms`/`_p95_ms`, `carryover_entries_appended`,
`carryover_distilled`, `carryover_fallback`, `carryover_render_omitted`,
`retrieval_candidates`, `retrieval_selected`, the `end_pass_*` counters
and a descriptive `private_text_leaks` count (public messages that reproduce
received private text — measured, never blocked).

## Ending a session

A session ends in one of three ways. **Endless** (the default): agents run
until they all stop or you stop the process.

```bash
./corridor -topic "..." -personas personas-at-crisis
```

**Capped**: a budget cap is the safety net; whichever cap binds ends
the session with its reason.

```bash
./corridor -topic "..." -max-llm-calls 60
```

**Goal** (optional): a declared goal — a condition on world state — is the
third ending condition. The session ends when the cabinet has decided, not
when the money runs out; caps stay as a backstop and whichever comes first
wins (a cap-first end reports the goal status in its reason).

```bash
./corridor -topic "..." -goal 'decision=ratified' -max-llm-calls 120
./corridor -topic "..." -goal-file goal.json   # one_of / exists, endorsements, hold, closing turns
```

A goal is decided by signatures alone. Each agent endorses an outcome by
writing the reserved key `<goal key>/endorse/<your name>` with a value the
goal allows (`equals`, `one_of` or `exists`; `-goal-endorsements
N|all|majority`, default `majority`); an agent that writes the goal key
directly is treated as endorsing it. When the configured number of agents
endorse the same value, the world writes the goal key itself and the
session ends — after one closing turn per agent — with a reason like
goal: decision = "province" endorsed by 4. `1` keeps the simple form where
one write ends the session, and an operator intervention that sets the goal
key reaches the goal at once ("set by operator").

## Personas

Persona folders live in `personas-at-crisis/`. The current set is a
**fictionalized dramatization of the Austrian federal government** (the
Stocker cabinet, ÖVP–SPÖ–NEOS, as of December 2026) convened as a national
crisis cabinet during a 72-hour winter blackout. Each folder holds
`profile.md`, `interests.md`, `views.md` and `decision-guidance.md` (the
per-persona override of the decision prompt). See
`personas-at-crisis/README.md` for the simulation notice; the ready-to-run
crisis topic is in `personas-at-crisis/TOPIC.md`.

> These are invented characters based on public offices, built for a private
> simulation exercise. They are not factual claims about any person.

## Run it

Requirements: Go 1.27+, and any OpenAI-compatible chat-completions endpoint.

```bash
go build -o corridor .

./corridor \
  -topic "$(cat personas-at-crisis/TOPIC.md)" \
  -personas personas-at-crisis \
  -llm-url http://127.0.0.1:8000/v1/chat/completions \
  -llm-model <your-model> \
  -max-llm-calls 40 -max-wall-clock 900
```

Useful flags:

| Flag | Meaning |
|---|---|
| `-personas` | persona directory (default `personas-at-crisis`) |
| `-agents` | comma-separated subset of persona names to run |
| `-private` | enable the note/whisper channel (default on) |
| `-rooms-file` | new sessions only: static rooms declaration (see *Rooms*); the stored declaration wins on resume |
| `-carryover` | cross-session carryover memory (default on; `-carryover=false` to disable) |
| `-probe`, `-probe-agent` | offline recall probe against an existing session |
| `-probe-position`, `-probe-total-tokens`, `-probe-llm`, `-probe-legacy` | probe options (see *Agent memory*) |
| `-max-llm-calls`, `-max-tokens`, `-max-cost`, `-max-wall-clock` | session caps, 0 = unlimited; exhaustion ends the session durably |
| `-consolidate-above` | new sessions only: in-cycle consolidation trigger in tokens (default 1500) |
| `-goal`, `-goal-file` | optional session goal (see *Ending a session*); stored goal wins on resume |
| `-goal-endorsements` | goal endorsements: `N`, `all` or `majority` (default `majority`) |
| `-human`, `-human-role` | new sessions only: seat one person with this name and optional role (see *A human participant*) |
| `-human-rooms` | the person's rooms, comma-separated (with `-rooms-file`); without a rooms file they sit in the shared room |
| `-human-camouflaged` | do not tell agents the person is human |
| `-human-wait` | seconds a room waits after an agent names the person (default 180) |
| `-conflict-policy` | world-state conflict policy, `lww` (default) or `reject` |
| `-llm-key-env` | name of the environment variable holding the endpoint API key |
| `-temperature`, `-max-repair` | sampling temperature (0.7); repair attempts on invalid model output (3) |
| `-session-id` | resume an existing session instead of creating one |

Everything lands under `-data-dir` (default `corridor-data/<session>/`):
`events/` (public, state, interventions, `private/<recipient>/`,
`private-sent/<sender>/`, and `rooms/<id>/` per room when a rooms
declaration is in effect), `decisions/`, `checkpoints/`, `projections/`
(public transcript, state snapshot, observer-only private index),
`memory/<agent>/index.jsonl` (consolidated notes), `inbox/<person>/` (a
seated person's actions and their outcomes) and
`artifacts/metrics.json` — including `actions_by_type`,
`notes_sent_by_recipient` and the memory counters above, so memory and
whisper activity are visible without manual counting. Cross-session
carryover lives one level up, under `<data-dir>/memory/<agent>/`.

Session folders are **historical evidence**: the runner never rewrites them,
and old sessions resume via reconciliation.

## macOS app

`mac-ui/` holds a desktop app that downloads the engine from the releases,
starts sessions from a form and shows them live, including an animated
stage with replay. See `mac-ui/README.md`; a built app is attached to the
releases.

## Releases

Engine and app releases are built, signed, notarized and published by
scripts; see `RELEASING.md`.

## Tests

```bash
go build ./... && go vet ./... && go test ./... -race && gofmt -l .
```

The suite includes the privacy regressions (private text appears only
under the party's streams and in the party's prompts — never in the public
log, transcript or any other agent's prompt), the origin-label and
consolidation/carryover isolation regressions, supersession and
provenance-window validation, the session-end pass and reserve accounting,
budget redistribution and excerpt determinism (same input, identical prompt
bytes), and the persona-load tests that make whispering
deterministic-by-design rather than luck.