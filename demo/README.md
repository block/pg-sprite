# Demo tour

A runnable tour of the pg-sprite CLI against a real local PostgreSQL — and,
in check mode, the packaged-binary smoke test CI runs.

```sh
make demo    # build + compose DB up + reseed + run the whole tour
```

The tour walks five sections, each runnable on its own via
`demo/tour.sh <section>` (with `PGS` and `PG_DSN` set — see the Makefile):

| Section   | What it shows                                                                                                       | Writes?             |
| --------- | ------------------------------------------------------------------------------------------------------------------- | ------------------- |
| `dryrun`  | One statement per planner route, reason, and disposition: metadata-only, fast-default, binary-coercible, the safer idioms, a rewrite-required suggestion, type-rewrite, volatile-default, an app-breaking rename (refused as rewrite-required), a destructive drop (planned under `--allow-destructive`, refused as `destructive-change` without it), relocation, and a refusal | no                  |
| `diff`    | A row-security review of a desired file that changes `users`' RLS (the changes listed, the diff refused with exit code 2), then the declarative front door: a routed convergence plan for an existing table, for a missing one, the plan advisories for a table carrying an invalid index (the rebuild the desired file names, and the leftover it does not), and a typed create-shape refusal (exit code 2) for a missing table declared `IF NOT EXISTS` | no                  |
| `pull`    | Existing-database onboarding: export one desired file per demo table, then prove each produces a zero-change `diff` — except the table seeded with an invalid index, whose baseline re-diffs to its one rebuild | no                  |
| `offline` | `lint` (gates on error findings), `suggest` (advises), `fmt` (canonicalizes) — no database                           | no                  |
| `exec`    | Real executions: a complete row-security definition applied with `migrate --desired` (previewed and refused under `--dry-run`, applied, then rerun as a no-op), a native add, the concurrent index substitution, the four-step `SET NOT NULL` sequence, a genuine type rewrite run through copy-and-swap (`executed-via-copy-and-swap`, exit code 0), a data fault — a narrowing one seeded row will not fit, reported as a `failed` verdict coded `data-fault` (exit code 1) after the run abandons itself — followed by a second copy-and-swap on the same table, which runs only if the abandon dropped the shadow, the slot, and the checkpoint row, a structured refusal (exit code 2) for a rewrite the copy-and-swap engine does not carry yet, and the `--accept-blocking` passthrough: the plain `DROP INDEX` refused, refused again with a mismatched acknowledgement (exit code 1, nothing runs), refused as `destructive-change` (exit code 2) under `--accept-blocking` alone, then committed without online safety (exit code 3) along with a `REINDEX TABLE`, and a `DROP COLUMN` refused as `destructive-change` (exit code 2) until `--allow-destructive` names the table | yes (seeded tables) |

`make demo` reseeds [seed.sql](seed.sql) first, so every run starts from the
same state and the tour is rerunnable. The compose database is left running
afterwards (`make db-down` stops it). Individual sections assume that
freshly seeded baseline: after an `exec` pass has changed the tables, run
`make demo-seed` before invoking a section directly again.

## Check mode (CI)

```sh
make demo-check   # same tour, asserting on --json fields and exit codes; needs jq
```

`CHECK=1` makes the tour assert on the typed JSON contract — plan report
routes/reasons/destructive flags and `format_version`, verdict outcomes,
reasons, and classes, the `allowed_destructive` audit field, the substituted `executed_sql` shape (step count plus a
distinguishing fragment, so a regression that drops `CONCURRENTLY` or
collapses the `SET NOT NULL` sequence turns the job red), statement counts —
and on exit codes (`0` success, `2` refusal, including the lint gate, `3`
accepted-blocking commit, `1` mismatched acknowledgement and the data-fault
`failed` verdict). The `pull`
step has no JSON mode, so check mode asserts only its exit code and exported
file count, then uses each `diff --json` report to assert zero statements (plus
an `invalid-index-undeclared` advisory for the table seeded with an invalid
index, whose file leaves the index out). It never
asserts on human-facing prose, which is free to change. CI runs
this as the `demo` job ("smoke test (built pg-sprite artifact)"): the
built `bin/pg-sprite` exercised end-to-end against compose PostgreSQL.

This covers a gap the Go fixtures don't: they test the code, not the
artifact. The smoke test is the one check that runs the actual shipped
binary — flag parsing, Kong wiring, exit-code mapping, JSON encoding on
real stdout — the way a user invokes it.

## Keeping the tour honest

The expectation rows in [tour.sh](tour.sh) are a contract with the planner.
When a change adds, renames, or removes a planner route, reason, verdict
outcome, or safer idiom — or changes what the demo statements route to —
extend or update the rows in the same PR. See the Demo tour section of
[AGENTS.md](../AGENTS.md).
