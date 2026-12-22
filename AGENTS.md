# Working in this repository

## Writing style for code, docs and history

Write for a reader who has only this repository. Describe what the code does
and why, in plain terms. Do not reference the process that produced it.

Never put these in code comments, flag help, log messages, test names,
README or other docs, commit messages or pull request text:

- design document names or versions ("design v2", "draft", "section 5")
- milestone or step labels ("M0", "M2", "STEP 3", "phase 1")
- issue, gap or finding numbers ("issue #3", "gap 4")
- requirement or test-plan identifiers ("R2.7", "T8", "C-23")
- decision or amendment identifiers ("owner decision 3", "A-09", "D-22")
- who asked for something or when ("by owner decision", dates of decisions)
- paths to local, unpublished notes (`local-docs/...`)

Write the substance instead. Not "end pass for every agent (issue #3)", but
"a stopped agent still gets the end pass; it is a runner-level memory
operation, not an agent cycle".

Commit messages say what changed and why. They may reference a GitHub issue
or pull request with `Refs #N` on its own line at the end; nothing else from
the list above.

The README describes current behaviour only: no history and no internal
labels.

## Checks before committing

```bash
gofmt -l . && go vet ./... && go test ./... -race
```

## Releases

Release only with `scripts/release.sh` (see RELEASING.md): the engine and
the app ship together as a single release. If a release needs a step the
script lacks, add it to the script first.

## Environment

In Unsloth Studio sessions the shell `HOME` may point at the repo directory
instead of the real user home. That hides CLI credentials (e.g. `gh` reports
"not logged in" although the keyring login exists). When a CLI reports missing
auth, retry with `HOME=/Users/bluebirddoodle` before concluding there is no
access, and prefer absolute paths over `~` in that situation. Details:
`local-docs/notes-gh-home-quirk.md`.

## Constraints

- The engine is Go standard library plus fsnotify (file change
  notifications for the human inbox); one binary, one process. Add another
  dependency only when it clearly earns its place: simpler, more readable,
  more maintainable or safer code than writing it by hand.
- `mac-ui/` is a separate macOS app (Swift) that drives the engine binary;
  it never changes engine behaviour, and the engine never depends on it.
- Session data under `corridor-data/` is evidence: never rewrite it. Run
  experiments in a temporary data directory.
