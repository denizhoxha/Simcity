# Issue fixes — PR denizhoxha/Simcity#1 (issues #2–#8)

Branch `agent-memory-m0-m4`, pushed `24ce75c → d5ef87e` (9 commits, plain push).
PR #1 description updated with an "Issue fixes" section. Issues were left open
(no comments posted, as instructed). `go vet ./...` and `go test ./... -race`
green at every commit; worktree clean.

## Per-issue results

| # | Verdict | Commit(s) | What changed | Before → after |
|---|---------|-----------|--------------|----------------|
| 6 | **fixed** | `1e99d47` | `BootstrapSession` in `world/private_sent_test.go` passes `SessionID: hub.SessionID()`; sender copies now land in session A's index | Resume test failed intermittently → `-count=3000` with 0 failures |
| 7 | **fixed** | `0723877` | New `agents/names.go` rune-aware word-boundary matcher (`namesAgent`) shared by the probe scan and salience term weights (no substring hits like "ann" in "Baberl**ann**es") | Probe population of addressed private msgs: Babler 5 → 8 (whole-session), matching the public-addressed count |
| 5 | **fixed** | `135f64e` | Consolidation prompt v2: numbered summary, current-notes list, strict `parseConsolidation` (ids must exist, summary non-empty); fixed latent bug where `w.stream` was never set so all cursors collapsed under `""` | Supersession unreachable in tests → deterministic supersession test green (25/25 under `-race`) |
| 3 | **fixed** | `39994a0` (+`d5ef87e`) | `world.BeginEndPassCall` with automatic end-pass reserve (2 calls/agent when carryover on; `SetEndPassReserve` overrides); five `end_pass_*` metrics; `ConsolidationOutcome`; runner `runEndConsolidation`/`runAgentEndPass` | End pass invisible/refused: "budget exhausted" → live run `end_pass_ran=7`, `end_pass_skipped_budget=0` |
| 8 | **fixed** | `2bc10c8` | Session-end carryover is now **distilled** by one bounded call (fallback: newest current note); rendered **newest first**, honours configured `carryover_cap`, newest entry **truncated** instead of skipped; metrics `carryover_distilled/_fallback/_render_omitted` | Verbatim copy of session opening only; 1,939-char entry skipped entirely by the 500-token cap → live session: 7/7 entries appended, 5 distilled + 2 valid fallbacks, distillation summaries cover the whole session with real provenance |
| 2 | **fixed** | `69f55ea` (+`744c004`) | Unused section shares redistributed (min(share, demand); released → private → public → notes); display excerpt fallback (`[excerpt, full text omitted]`, 240 chars) for over-budget messages; length guidance in system prompt; `-probe-total-tokens` patches only the total | See table below |
| 4 | **fixed** | `ecb677b`, `d5ef87e` | LLM-probe questions carry the `[stream#seq]` reference, ask for the FIRST SENTENCE; deterministic scoring (correct/unknown/wrong/error) normalising case/whitespace/quotes; `llm_counts` with agreement vs offline check | Probe asked "did you receive X?" with no identification and one boolean → Babler 6/7 correct, Stocker 5/5 correct, 0 wrong, 0 errors (live) |

### Probe recall before/after (offline probe, session `austria-cabinet-20261220-083718`)

| Budget | Agent | Received private (before) | Received private (after) | Sent (after) | Public-addressed (before → after) | Prompt tokens (after) |
|--------|-------|--------------------------|--------------------------|--------------|-----------------------------------|----------------------|
| 8000 | Babler | 1/4 full | **4/4** (2 full + 1 excerpt + 1 missing) | 3/3 (2 full + 1 excerpt) | 1/5 → **2/8** | 5377 → 6087 |
| 8000 | Stocker | 2/4 full | **4/4** (3 full + 1 excerpt) | 1/1 | 0/1 → 0/1 | 5250 → 5716 |
| 16000 | Babler | 4/4 full | 4/4 full | 3/3 | 1/5 → **6/8** | 11113 → 13341 |
| 16000 | Stocker | 4/4 full | 4/4 full | 1/1 | 0/1 → **1/1** | 9797 → 13350 |

Note: "public-addressed" population is 8 after the #7 name-matcher fix (the
old matcher under-counted at 5), so 1/5 → 2/8 at 8000 is partly a corrected
denominator, partly real recall gain. At 16000, 2 of Babler's 8 addressed
messages are still not selected — retrieval weight, not budget, is the limit.

### Live end-to-end verification (7 agents, real endpoint, 30-call budget, carryover on)

- All 7 end passes ran; `end_pass_skipped_budget=0`, `end_pass_failed=0`, `end_pass_timeout=0`.
- Carryover: `carryover_distilled=5`, `carryover_fallback=2`, `carryover_entries_appended=7`;
  distilled entries summarise the whole session (waves, numbers, positions) with real provenance ids.
- Session ended `COMPLETED` with reason "budget: max LLM calls (30) reached, 14 reserved for the session-end pass".
- The 2 fallbacks were budget-exhausted distillation calls (reserve consumed by repair traffic);
  the fallback entry is still a valid note with provenance — by design, refusal is never fatal (D-23).

## Not verified / limitations

- **#3 under wall-clock termination:** wall-clock refusal stays hard for everyone (D-16/D-17); only the
  LLM-call budget reserves end-pass calls. A wall-clock-killed session still ends with `skipped_budget`.
- **#5 live supersession:** unit-tested deterministically; the live 30-call session produced
  `memory_supersessions=0` (too few notes per agent for supersession to trigger naturally).
- **#7 ranking effect:** the shared matcher is exercised by unit tests and the probe population; no
  measured change in retrieval ranking scores yet.
- **#4 agreement metric:** `agreement` compares LLM scoring with the offline FULL-TEXT presence check;
  messages the LLM correctly recalls from an EXCERPT count as disagreements. Live: Babler agreement 5/7
  with the 2 gaps exactly the excerpted/missing items — expected, explained, not a bug.
- No timing-dependent fixtures introduced; all new tests deterministic (the one pre-existing flaky test
  was fixed as part of this work, D-25).

## Spec amendment log (`local-docs/spec_amendment_memory.md`, git-ignored)

- **A-01…A-08** — pre-existing amendments (private-sent stream, event types, ACL, consolidation trigger, keyword index, origin labels, carryover, budget shares).
- **D-18…D-30** — new this round:
  - D-18 addressed-subset reading (probe clarifies D-08) · D-19 numbered/current-notes consolidation request (#5) · D-20 memory-cursor bug fix (#5)
  - D-21 end pass for every agent (#3) · D-22 end-pass reserve extension of R5.6 (#3) · **D-10 SUPERSEDED by D-21**
  - D-23 carryover distillation with fallback (#8) · D-24 newest-first render + doubled automatic reserve (#8) · D-25 flaky supersession test fixed deterministically (#8)
  - D-26 share redistribution (#2) · D-27 excerpt fallback is display-only, `-probe-total-tokens` patches only the total (#2) · D-28 length guidance, not new hard caps (#2)
  - D-29 LLM probe identification + first-sentence scoring (#4) · D-30 scoring target = first sentence when shorter than the 150-char cap (found in the live run)

## Decisions left to the owner

1. **Default prompt total: 8000 vs 16000.** At 8000 one Babler message is still fully dropped and
   Stocker addresses nothing publicly; at 16000 both receive 4/4 but the prompt is ~13k tokens (near
   saturation of the 8k section shares). The redistribution (#2) makes 8000 materially better, but
   the recall gap at 8000 is now retrieval-driven.
2. **End-pass reserve size.** Currently 1 call/agent (2 with carryover on). The live run's 2 fallbacks
   show repair loops can eat it; options are 3/agent, reserving only for consolidation+distill with a
   single distill attempt, or making wall-clock terminable with a reserved pass too.