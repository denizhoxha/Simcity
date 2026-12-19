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
| `-max-llm-calls`, `-max-wall-clock` | session budgets; exhaustion ends the session durably |
| `-session-id` | resume an existing session instead of creating one |

Everything lands under `-data-dir` (default `corridor-data/<session>/`):
`events/` (public, state, interventions, `private/<recipient>/`),
`decisions/`, `checkpoints/`, `projections/` (public transcript, state
snapshot, observer-only private index) and `artifacts/metrics.json` —
including `actions_by_type` and `notes_sent_by_recipient` counters, so
whisper activity is visible without manual counting.

Session folders are **historical evidence**: the runner never rewrites them,
and old sessions resume via reconciliation.

## Tests

```bash
go build ./... && go vet ./... && go test ./... -race && gofmt -l .
```

The suite includes the T8 privacy regressions (private text appears only
under the recipient's stream and in the recipient's prompt — never in the
public log, transcript or any other agent's prompt) and the persona-load
tests that make whispering deterministic-by-design rather than luck.