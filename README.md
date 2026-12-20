# Simcity — Corridor: an event-sourced multi-agent simulation

A zero-infrastructure, event-sourced multi-agent simulation: independent LLM
agents (personas) share a durable event world with public, state and
per-recipient private streams. There is no scheduler and no world tick —
agents act when woken by events, choose exactly one action per cycle from a
versioned vocabulary, and whisper to each other over a private channel whose
*existence* is public but whose *content* never is. The scenario — political
war room, crisis cabinet, anything else — is just the topic string you feed
it; the engine is scenario-agnostic.

- **Progress log:** local only (`local-docs/`, not published)
- **Stack:** Go, stdlib only. Modules: `types → storage → queue → llm → world → agents`, one binary, one process, one LLM endpoint.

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
public log still never carries content (design v2 M0).

## Agent memory (design v2)

Agents remember, within and (opt-in) across sessions, under strict access
control. All access decisions live in the world layer; an agent's code path
reaches only its own memory (R2.7):

- **M0 — private history in the prompt.** Each agent's prompt carries the
  private exchanges it is party to (received and sent), labelled by origin.
- **M1 — budget-driven retrieval.** The prompt is assembled under a token
  budget (see *Prompt budget* below). When a section's history does not fit,
  candidates are ranked deterministically by
  `w_recency·recency + w_relevance·relevance + w_salience·salience`.
  Selection is **coverage before depth**: every private message the agent
  received or sent, and every public message that addresses it by name, gets
  at least a marked 240-character excerpt (`[excerpt, full text omitted]`);
  the best-ranked ones are then upgraded to full text. Name matching is
  word-based and rune-aware, so "Andreas —" and "Babler's" both address
  Andreas Babler.
- **M2 — bounded consolidation.** When the prompt overflows, one bounded LLM
  pass distills the oldest unsummarised raw events into the agent's own
  memory index (`<session>/memory/<agent>/index.jsonl`): a summary of at most
  600 characters whose provenance must cite events from that window. The
  model is shown the agent's current notes and may **supersede** one; a
  superseded note is hidden from the prompt but never deleted. Notes render
  under *"Your own notes (may be wrong)"*. One more pass runs for every
  non-failed agent at session end (see *Budgets and the session-end pass*).
- **M3 — origin labels.** Every prompt item is labelled `witnessed`
  (raw event — it records what was *said*, not that it is *true*),
  `ratified` (committed state), or `inferred` (model-produced memory).
- **M4 — carryover memory (opt-in, off by default).** With `-carryover`,
  the session-end pass makes one distillation call per agent over its
  current notes and appends one entry covering the whole session to
  `<data-dir>/memory/<agent>/carryover.jsonl` (fallback when the call is
  refused or invalid: the agent's newest note). The next session renders the
  entries newest-first, only in the owning agent's prompt, labelled
  `[inferred]`, within the configured `carryover_cap`, and records the
  starting file version so runs stay comparable (R5.1).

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
`-carryover`, never more than a quarter of the cap. The startup log states
the reserve and what remains for decision calls. End-pass calls make one
attempt each; an invalid answer is counted, not retried. Agents the reserve
cannot serve are counted as skipped. A session that ends on the token, cost
or wall-clock cap gets no end pass. Every outcome is visible in
`metrics.json` (`end_pass_ran`, `end_pass_nothing_to_do`,
`end_pass_skipped_budget`, `end_pass_failed`, `end_pass_timeout`).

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
received private text — measured, never blocked). See
`local-docs/spec_amendment_memory.md` for the deviations this build records.

## Ending a session

A session ends in one of three ways. **Endless** (the default): agents run
until they all stop or you stop the process.

```bash
./corridor -topic "..." -personas personas-at-crisis
```

**Capped**: a budget cap (R5.6) is the safety net; whichever cap binds ends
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

A goal holds when the goal key has an allowed value (`equals`, `one_of` or
`exists`) and enough agents have endorsed that same value by writing the
reserved key `<goal key>/endorse/<your name>` (`-goal-endorsements
N|all|majority`, default `majority`; `1` keeps the simple form where one
write ends the session). Endorsing is an ordinary `change_state` — there is
no new verb — an agent writes only its own endorsement key, and an
endorsement for a superseded value stops counting. When the goal holds,
each agent gets one closing turn, then the session ends with a reason like
goal: decision = "province" endorsed by 4. See
`local-docs/goal_based_ending_spec.md`.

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
| `-carryover` | opt into cross-session carryover memory (M4, default off) |
| `-probe`, `-probe-agent` | offline recall probe against an existing session |
| `-probe-position`, `-probe-total-tokens`, `-probe-llm`, `-probe-legacy` | probe options (see *Agent memory*) |
| `-max-llm-calls`, `-max-tokens`, `-max-cost`, `-max-wall-clock` | session caps, 0 = unlimited; exhaustion ends the session durably |
| `-consolidate-above` | new sessions only: in-cycle consolidation trigger in tokens (default 1500) |
| `-goal`, `-goal-file` | optional session goal (see *Ending a session*); stored goal wins on resume |
| `-goal-endorsements` | goal endorsements: `N`, `all` or `majority` (default `majority`) |
| `-conflict-policy` | world-state conflict policy, `lww` (default) or `reject` |
| `-llm-key-env` | name of the environment variable holding the endpoint API key |
| `-temperature`, `-max-repair` | sampling temperature (0.7); repair attempts on invalid model output (3) |
| `-session-id` | resume an existing session instead of creating one |

Everything lands under `-data-dir` (default `corridor-data/<session>/`):
`events/` (public, state, interventions, `private/<recipient>/`,
`private-sent/<sender>/`), `decisions/`, `checkpoints/`, `projections/`
(public transcript, state snapshot, observer-only private index),
`memory/<agent>/index.jsonl` (consolidated notes) and
`artifacts/metrics.json` — including `actions_by_type`,
`notes_sent_by_recipient` and the memory counters above, so memory and
whisper activity are visible without manual counting. Cross-session
carryover lives one level up, under `<data-dir>/memory/<agent>/`.

Session folders are **historical evidence**: the runner never rewrites them,
and old sessions resume via reconciliation.

## Tests

```bash
go build ./... && go vet ./... && go test ./... -race && gofmt -l .
```

The suite includes the T8 privacy regressions (private text appears only
under the party's streams and in the party's prompts — never in the public
log, transcript or any other agent's prompt), the origin-label and
consolidation/carryover isolation regressions, supersession and
provenance-window validation, the session-end pass and reserve accounting,
budget redistribution and excerpt determinism (same input, identical prompt
bytes), and the persona-load tests that make whispering
deterministic-by-design rather than luck.