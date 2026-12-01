# Agent guide

[`.claude/CLAUDE.md`](.claude/CLAUDE.md) is this repository's project guide for every coding agent, not only Claude. Read it in full before changing anything; it outranks your defaults. [`OPEN.md`](OPEN.md) names the release candidate to branch from and target.

The rules below are the ones agent pull requests have broken most often.

## Before v1.0.0 nothing is kept compatible

- OpenRails has not launched. Every database is rebuilt and re-imported at a release, so no old rows, queued jobs, stored documents or clients need to keep working.
- Write no shims: no fallback for an old job payload, no reader for a previous row or file shape, no deprecated alias, no backfill. Change the shape and delete the old one.
- A schema change edits `internal/migrate/postgres/0001_schema.up.sql` directly; there are no numbered migrations before v1.0.0, and every database is rebuilt ("Schema / DB").

## Finish the change

- A change to a route, the Go API, a job's arguments or a table changes a generated contract: run `go run ./scripts/contracts -write` and commit everything it rewrites, `compatibility/contract.json` included. Never edit those files by hand.
- Sweep `critical/` for everything the change renamed or removed: error codes, statuses, constants, job arguments, and the test helpers that match on them. A helper still matching the old shape fails scenarios you never touched.
- A behaviour change gets a critical scenario that fails before the fix ("Tests"). Prefer end-to-end scenarios over real services to unit tests with mocks.
- Locally, run only the packages and scenarios you touched; CI runs the rest. Never start the whole critical suite.

## Design

- Fix the cause, not the symptom. If a read stalls, change what it reads; don't add a second path around it.
- Prefer the simplest correct design. No guard for a state the code cannot reach, no stored value where a constant is the rule.

## Audits and pull requests

- Verify each finding against the open RC's tip before fixing it, and state how it fails: the inputs, the state and the wrong outcome.
- Check open pull requests and recent RC commits for work on the same code first; if one overlaps, say so instead of duplicating it.
- One finding per pull request, opened as a draft against the open RC. A finding you cannot fix cleanly is an issue with its reproduction, not a pull request.

## Writing

- Commits: a short subject saying what changed, a body saying why. No agent attribution, co-author trailers or "generated with" lines.
- Terse code comments; no issue numbers in code.
- Markdown: one paragraph per line, never hard-wrapped.
- This repository is public: no secrets, customer names or account identifiers in anything committed.
