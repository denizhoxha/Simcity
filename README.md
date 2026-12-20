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
  budget (config recorded in `session.json`) with fixed section shares; the public digest is selected deterministically by
  `w_recency·recency + w_relevance·relevance + w_salience·salience`, and the
  probe below measures recall before/after.
- **M2 — bounded consolidation.** When the prompt overflows, one bounded LLM
  pass distills raw events into the agent's own memory index
  (`<session>/memory/<agent>/index.jsonl`), with provenance to the source
  events and a resume point; notes render under *"Your own notes (may be
  wrong)"*. A single pass also runs at session end.
- **M3 — origin labels.** Every prompt item is labelled `witnessed`
  (raw event — it records what was *said*, not that it is *true*),
  `ratified` (committed state), or `inferred` (model-produced memory).
- **M4 — carryover memory (opt-in, off by default).** `-carryover` distills
  each agent's session-end note into a cross-session file
  (`<data-dir>/memory/<agent>/carryover.jsonl`); the next session renders it
  only in the owning agent's prompt, labelled `[inferred]`, and records the
  starting file version so runs stay comparable (R5.1).

An **offline recall probe** (observer-run, not part of a session) scores how
much relevant private history a prompt actually retains, before and after the
memory changes:

```
./corridor -probe <session-id> -probe-agent <name> [-probe-position <seq>] [-probe-legacy] [-probe-total-tokens <n>] [-probe-llm]
```

It writes `artifacts/recall_probe_<agent>_<mode>.json`; `-probe-legacy`
rebuilds the pre-memory prompt for the baseline.

The session metrics artifact additionally reports `memory_entries_total`,
`memory_consolidations`, `memory_supersessions`, `consolidation_tokens`,
`carryover_entries_appended`, `retrieval_candidates`, `retrieval_selected`
and a descriptive `private_text_leaks` count (public messages that reproduce
received private text — measured, never blocked). See
`local-docs/spec_amendment_memory.md` for the deviations this build records.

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
| `-max-llm-calls`, `-max-wall-clock` | session budgets; exhaustion ends the session durably |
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
consolidation/carryover isolation regressions, and the persona-load tests
that make whispering deterministic-by-design rather than luck.