#!/usr/bin/env bash
#
# A runnable tour of the pg-sprite CLI: walk one statement through every
# planner route and reason, print the declarative diff plans, run the
# offline commands, export and verify a declarative baseline, and finish by executing real schema changes — including
# the safer-sequence substitutions — against the seeded demo tables. Run it
# via `make demo`, which builds the binary, starts the compose database,
# and reseeds demo/seed.sql first.
#
# CHECK=1 turns the tour into the packaged-binary smoke test CI runs: the
# same commands, asserting only on --json fields and exit codes — never on
# human-facing output, which is free to change. Check mode needs jq.
#
# The expectation rows below are a contract with the planner: when a change
# adds, renames, or removes a route, reason, verdict outcome, or safer
# idiom, extend the rows in the same PR (see AGENTS.md).
set -euo pipefail

PGS="${PGS:?set PGS to the pg-sprite binary path}"
PG_DSN="${PG_DSN:?set PG_DSN to the demo database URL}"
CHECK="${CHECK:-0}"
section="${1:-all}"

# The tour cds into demo/ below, so anchor a relative binary path first
# (a bare command name still resolves via PATH).
if [[ "$PGS" == */* && "$PGS" != /* ]]; then
    PGS="$(pwd)/$PGS"
fi

cd "$(dirname "$0")"

if [ "$CHECK" = 1 ] && ! command -v jq >/dev/null 2>&1; then
    echo "CHECK=1 asserts on --json output and needs jq" >&2
    exit 1
fi

failures=0

heading() { printf '\n══ %s ══\n' "$*"; }
step()    { printf '\n── %s\n' "$*"; }

fail() {
    printf 'CHECK FAIL: %s\n' "$*" >&2
    failures=$((failures + 1))
}

# assert_eq label expected actual
assert_eq() {
    if [ "$2" != "$3" ]; then
        fail "$1: expected '$2', got '$3'"
    fi
}

# dry_run route reason destructive disposition sql [allow_destructive_table]
#
# Demo mode prints the routed plan. Check mode asserts the statement's
# route, first decision reason, destructive flag, and the report's
# disposition from the JSON plan report. Dry-run never writes, so these
# rows can rerun in any order. A destructive statement dry-runs to a plan
# only under --allow-destructive, so its row names the table to
# acknowledge; refused_destructive covers the unacknowledged form.
#
# Exit code: an execute-disposition plan exits 0; any plan that would not
# execute (rewrite-required, unavailable, refuse) exits with the refusal
# code 2 — the binary under test is always this tree's build, so the
# contract is pinned exactly.
dry_run() {
    local route="$1" reason="$2" destructive="$3" disposition="$4" sql="$5" out status=0
    local ack=()
    if [ -n "${6:-}" ]; then
        ack=(--allow-destructive "$6")
    fi
    # A copy-and-swap row takes the flags its run takes — the preview
    # route opened and the free disk declared, as execute_copy_swap runs
    # it — since the dry run runs the route's preflight under them;
    # refused_closed_copy_swap covers the closed form.
    if [ "$route" = copy-and-swap ]; then
        ack+=(--copy-and-swap --free-disk 2GiB)
    fi
    step "$sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --dry-run --json --alter "$sql" ${ack[@]+"${ack[@]}"}) || status=$?
        if [ "$disposition" = execute ]; then
            assert_eq "dry-run exit of [$sql]" 0 "$status"
        else
            assert_eq "dry-run refusal exit of [$sql]" 2 "$status"
        fi
        assert_eq "plan format_version of [$sql]" 63 "$(jq -r '.format_version' <<<"$out")"
        assert_eq "disposition of [$sql]" "$disposition" "$(jq -r '.disposition' <<<"$out")"
        assert_eq "route of [$sql]" "$route" "$(jq -r '.statements[0].route' <<<"$out")"
        assert_eq "reason of [$sql]" "$reason" "$(jq -r '.statements[0].decisions[0].reason' <<<"$out")"
        assert_eq "destructive of [$sql]" "$destructive" "$(jq -r '.statements[0].destructive' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --dry-run --alter "$sql" ${ack[@]+"${ack[@]}"} || echo "(exit $?)"
    fi
}

# refused_destructive sql
#
# A statement that discards data runs only when --allow-destructive names
# its table. Without it, the dry run and the apply both end in the
# destructive-change verdict (class by-design) and the refusal exit code 2;
# the dry run prints that verdict, not a plan report, so it carries no
# format_version. Nothing runs either way, so the row can rerun.
refused_destructive() {
    local sql="$1" out status=0
    step "refuse (destructive, unacknowledged): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --dry-run --json --alter "$sql") || status=$?
        assert_eq "destructive dry-run exit of [$sql]" 2 "$status"
        assert_eq "destructive dry-run outcome of [$sql]" refused "$(jq -r '.outcome' <<<"$out")"
        assert_eq "destructive dry-run reason of [$sql]" destructive-change "$(jq -r '.reason' <<<"$out")"
        assert_eq "destructive dry-run class of [$sql]" by-design "$(jq -r '.class' <<<"$out")"
        assert_eq "destructive dry-run format_version of [$sql]" null "$(jq -r '.format_version' <<<"$out")"
        status=0
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql") || status=$?
        assert_eq "destructive exit of [$sql]" 2 "$status"
        assert_eq "destructive outcome of [$sql]" refused "$(jq -r '.outcome' <<<"$out")"
        assert_eq "destructive reason of [$sql]" destructive-change "$(jq -r '.reason' <<<"$out")"
        assert_eq "destructive class of [$sql]" by-design "$(jq -r '.class' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --alter "$sql"             || echo "(refused, exit $? — expected: a destructive statement needs --allow-destructive naming its table)"
    fi
}

# refused_closed_copy_swap sql
#
# A statement the planner routes to copy-and-swap runs only when
# --copy-and-swap opens the preview route. Without it, the dry run and the
# apply both end in the copy-and-swap-refused verdict with cause
# copy-and-swap-not-enabled and the refusal exit code 2; the dry run prints
# that verdict, not a plan report. Nothing runs either way, so the row can
# rerun.
refused_closed_copy_swap() {
    local sql="$1" out status=0
    step "refuse (copy-and-swap route closed): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --dry-run --json --alter "$sql") || status=$?
        assert_eq "closed-route dry-run exit of [$sql]" 2 "$status"
        assert_eq "closed-route dry-run outcome of [$sql]" refused "$(jq -r '.outcome' <<<"$out")"
        assert_eq "closed-route dry-run reason of [$sql]" copy-and-swap-refused "$(jq -r '.reason' <<<"$out")"
        assert_eq "closed-route dry-run cause of [$sql]" copy-and-swap-not-enabled "$(jq -r '.cause' <<<"$out")"
        status=0
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql") || status=$?
        assert_eq "closed-route exit of [$sql]" 2 "$status"
        assert_eq "closed-route outcome of [$sql]" refused "$(jq -r '.outcome' <<<"$out")"
        assert_eq "closed-route reason of [$sql]" copy-and-swap-refused "$(jq -r '.reason' <<<"$out")"
        assert_eq "closed-route cause of [$sql]" copy-and-swap-not-enabled "$(jq -r '.cause' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --dry-run --alter "$sql" || echo "(refused, exit $? — expected: copy-and-swap is in preview and needs --copy-and-swap)"
    fi
}

# execute_destructive table sql
#
# Runs a statement that discards data under the --allow-destructive
# acknowledgement and requires the executed-natively verdict with exit 0
# and the allowed_destructive audit field, for the table the
# acknowledgement named.
execute_destructive() {
    local table="$1" sql="$2" out status=0
    step "execute (allow destructive on $table): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql" --allow-destructive "$table" 2>/dev/null) || status=$?
        assert_eq "acknowledged destructive exit of [$sql]" 0 "$status"
        assert_eq "outcome of [$sql]" executed-natively "$(jq -r '.outcome' <<<"$out")"
        assert_eq "allowed_destructive of [$sql]" true "$(jq -r '.allowed_destructive' <<<"$out")"
        assert_eq "table of [$sql]" "$table" "$(jq -r '.table' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --alter "$sql" --allow-destructive "$table"
    fi
}

# execute_native steps fragment sql
#
# Runs the schema change for real and requires the executed-natively
# verdict plus the shape of what actually ran. The verdict's executed_sql
# is present only when the engine substituted a safer sequence, so
# steps=0 pins an as-written run and steps>0 pins the substitution — the
# step count and a distinguishing fragment (CONCURRENTLY, NOT VALID),
# never literal SQL, because the exact steps are the engine's to choose.
# The step shape is stable here because the demo compose pins one
# PostgreSQL major.
execute_native() {
    local steps="$1" fragment="$2" sql="$3" out status=0
    step "execute: $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql") || status=$?
        assert_eq "exit of [$sql]" 0 "$status"
        assert_eq "outcome of [$sql]" "executed-natively" "$(jq -r '.outcome' <<<"$out")"
        assert_eq "substituted steps of [$sql]" "$steps" "$(jq -r '.executed_sql | length' <<<"$out")"
        if [ -n "$fragment" ]; then
            case "$(jq -r '.executed_sql | join("; ")' <<<"$out")" in
            *"$fragment"*) ;;
            *) fail "executed_sql of [$sql]: expected it to contain '$fragment'" ;;
            esac
        fi
    else
        "$PGS" migrate --url "$PG_DSN" --alter "$sql"
    fi
}

# execute_copy_swap sql
#
# Runs a schema change the planner routes to copy-and-swap and requires the
# route's own outcome and exit 0. --copy-and-swap opens the route, which is
# a preview and stays closed without it. The free-disk declaration is the
# route's admission for the shadow table and its indexes and, on a live run,
# the WAL the 1GiB default slot lag ceiling lets the slot retain; the demo
# tables are tiny, so the figure only has to exceed that ceiling. The
# compose database runs with logical decoding on, so the run streams the
# source's writes through a replication slot the way it does against a
# production server.
execute_copy_swap() {
    local sql="$1" out status=0
    step "execute (copy-and-swap): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --copy-and-swap --free-disk 2GiB --alter "$sql") || status=$?
        assert_eq "exit of [$sql]" 0 "$status"
        assert_eq "outcome of [$sql]" "executed-via-copy-and-swap" "$(jq -r '.outcome' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --copy-and-swap --free-disk 2GiB --alter "$sql"
    fi
}

# execute_data_fault table sql
#
# Runs a copy-and-swap change whose statement the seeded data cannot
# satisfy — one row will not fit the narrowed type — and requires the
# failed verdict coded data-fault for the table, the operational exit code
# 1 (not the refusal's 2: the planner accepted the statement; the rows
# rejected it), and no --force in play. The run abandons itself before it
# returns, so the next copy-and-swap on the same table finds no shadow,
# no replication slot, and no checkpoint row of the faulted run's — which
# the row that follows this one in run_exec shows by succeeding.
execute_data_fault() {
    local table="$1" sql="$2" out status=0
    step "execute (copy-and-swap, expect a data fault): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --copy-and-swap --free-disk 2GiB --alter "$sql" 2>/dev/null) || status=$?
        assert_eq "data-fault exit of [$sql]" 1 "$status"
        assert_eq "outcome of [$sql]" "failed" "$(jq -r '.outcome' <<<"$out")"
        assert_eq "code of [$sql]" "data-fault" "$(jq -r '.code' <<<"$out")"
        assert_eq "table of [$sql]" "$table" "$(jq -r '.table' <<<"$out")"
        assert_eq "forced of [$sql]" false "$(jq -r '.forced // false' <<<"$out")"
        assert_eq "abandoned of [$sql]" true "$(jq -r '.abandoned // false' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --copy-and-swap --free-disk 2GiB --alter "$sql" \
            || echo "(exit $? — expected 1: a row will not fit the new type; the run abandoned itself and dropped its shadow, slot, and checkpoint row)"
    fi
}

# execute_refused reason sql
#
# Runs a schema change the engine must refuse and requires the refusal
# verdict, its reason, and the distinct refusal exit code.
execute_refused() {
    local reason="$1" sql="$2" out status=0
    step "execute (expect refusal): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql") || status=$?
        assert_eq "refusal exit of [$sql]" 2 "$status"
        assert_eq "outcome of [$sql]" "refused" "$(jq -r '.outcome' <<<"$out")"
        assert_eq "refusal reason of [$sql]" "$reason" "$(jq -r '.reason' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --alter "$sql" \
            || echo "(refused, exit $? — expected: the engine does not carry this operation yet)"
    fi
}

# execute_accepted table allowed_destructive sql
#
# Runs a gate-refused blocking index statement under the --accept-blocking
# acknowledgement plus --allow-destructive (which a DROP INDEX needs and a
# REINDEX ignores), and requires the without-online-safety verdict: its own
# exit code 3 (never 0, which stays exclusive to online-safe execution),
# the passthrough marker, whether the verdict records an acknowledged loss,
# and the table the acknowledgements named. The statement budget is spelled
# on the command line because the flag refuses to inherit the default as
# the accepted outage bound.
execute_accepted() {
    local table="$1" allowed="$2" sql="$3" out status=0
    step "execute (accept blocking and the loss on $table): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql" \
            --accept-blocking "$table" --allow-destructive "$table" --statement-timeout 30s) || status=$?
        assert_eq "accepted exit of [$sql]" 3 "$status"
        assert_eq "outcome of [$sql]" "executed-without-online-safety" "$(jq -r '.outcome' <<<"$out")"
        assert_eq "blocking_passthrough of [$sql]" true "$(jq -r '.blocking_passthrough' <<<"$out")"
        assert_eq "allowed_destructive of [$sql]" "$allowed" "$(jq -r '.allowed_destructive // false' <<<"$out")"
        assert_eq "table of [$sql]" "$table" "$(jq -r '.table' <<<"$out")"
        assert_eq "statement_timeout of [$sql]" 30s "$(jq -r '.statement_timeout' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --alter "$sql" --accept-blocking "$table" --allow-destructive "$table" \
            --statement-timeout 30s \
            || echo "(exit $? — expected 3: committed without an online-safety guarantee)"
    fi
}

# execute_accepted_needs_loss table sql
#
# The same DROP INDEX under --accept-blocking alone: accepting the lock is
# not accepting the loss, so it is refused (exit 2, destructive-change) and
# nothing runs.
execute_accepted_needs_loss() {
    local table="$1" sql="$2" out status=0
    step "execute (accept blocking only on $table): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql" \
            --accept-blocking "$table" --statement-timeout 30s) || status=$?
        assert_eq "refusal exit of [$sql]" 2 "$status"
        assert_eq "reason of [$sql]" "destructive-change" "$(jq -r '.reason' <<<"$out")"
        assert_eq "table of [$sql]" "$table" "$(jq -r '.table' <<<"$out")"
        assert_eq "index_usage.idx_scan is a number in [$sql]" number "$(jq -r '.index_usage.idx_scan | type' <<<"$out")"
    else
        "$PGS" migrate --url "$PG_DSN" --alter "$sql" --accept-blocking "$table" --statement-timeout 30s \
            || echo "(refused, exit $? — expected 2: a dropped index also needs --allow-destructive)"
    fi
}

# execute_accept_mismatch wrong_table sql
#
# The acknowledgement names the table the statement locks; naming another
# table is a usage error (exit 1) that prints no verdict and executes
# nothing, the same contract as a mismatched --force.
execute_accept_mismatch() {
    local table="$1" sql="$2" out status=0
    step "execute (accept blocking on the wrong table $table): $sql"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" migrate --url "$PG_DSN" --json --alter "$sql" \
            --accept-blocking "$table" --statement-timeout 30s 2>/dev/null) || status=$?
        assert_eq "mismatch exit of [$sql]" 1 "$status"
        assert_eq "mismatch output of [$sql]" "" "$out"
    else
        "$PGS" migrate --url "$PG_DSN" --alter "$sql" --accept-blocking "$table" --statement-timeout 30s \
            || echo "(exit $? — expected 1: the acknowledgement must name the locked table; nothing ran)"
    fi
}

# diff_plan desired_file statement_count first_sql_fragment
diff_plan() {
    local desired="$1" count="$2" fragment="$3" out status=0
    step "diff --desired $desired"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public --json) || status=$?
        assert_eq "diff exit of [$desired]" 0 "$status"
        assert_eq "diff format_version of [$desired]" 63 "$(jq -r '.format_version' <<<"$out")"
        assert_eq "statement count of [$desired]" "$count" "$(jq -r '.statements | length' <<<"$out")"
        case "$(jq -r '.statements[0].sql' <<<"$out")" in
        *"$fragment"*) ;;
        *) fail "first statement of [$desired]: expected it to contain '$fragment'" ;;
        esac
    else
        "$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public || echo "(exit $?)"
    fi
}

# diff_advisory desired_file statement_count advisory_kind
#
# A desired file for the seeded table that carries an invalid index (the
# leftover of the failed unique build in seed.sql). The diff never drops an
# unfinished build, so the plan carries an advisory naming it instead
# (plan.Report.Advisories, schemadiff.AdvisoryKinds()): the rebuild kind when
# the desired file names the index, the undeclared kind when it does not —
# in which case the plan has zero statements but is not silent about the
# leftover. The advisory sits outside the statements and the fingerprint, so
# the exit code stays 0.
diff_advisory() {
    local desired="$1" count="$2" kind="$3" out status=0
    step "diff --desired $desired (expect advisory)"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public --json) || status=$?
        assert_eq "diff exit of [$desired]" 0 "$status"
        assert_eq "diff format_version of [$desired]" 63 "$(jq -r '.format_version' <<<"$out")"
        assert_eq "diff disposition of [$desired]" execute "$(jq -r '.disposition' <<<"$out")"
        assert_eq "statement count of [$desired]" "$count" "$(jq -r '.statements | length' <<<"$out")"
        assert_eq "advisory count of [$desired]" 1 "$(jq -r '.advisories | length' <<<"$out")"
        assert_eq "advisory kind of [$desired]" "$kind" "$(jq -r '.advisories[0].kind' <<<"$out")"
        assert_eq "advisory index of [$desired]" contacts_email_key "$(jq -r '.advisories[0].index' <<<"$out")"
    else
        "$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public || echo "(exit $?)"
    fi
}

# diff_refused desired_file cause
#
# A greenfield desired file whose create shape the create path refuses: the
# plan exits with the refusal code 2, the aggregate disposition is refuse, and
# the refused statement carries the create path's typed cause
# (plan.Statement.Cause, executor.CreateShapeCauses()) so a consumer can
# render or branch on it without recomputing the shape check.
diff_refused() {
    local desired="$1" cause="$2" out status=0 class=capability-boundary
    case "$cause" in
    if-not-exists|duplicate-name|concurrently) class=by-design ;;
    multiple-operations) class=invariant-violation ;;
    esac
    step "diff --desired $desired (expect refusal)"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public --json) || status=$?
        assert_eq "diff refusal exit of [$desired]" 2 "$status"
        assert_eq "diff format_version of [$desired]" 63 "$(jq -r '.format_version' <<<"$out")"
        assert_eq "diff disposition of [$desired]" refuse "$(jq -r '.disposition' <<<"$out")"
        assert_eq "diff reason of [$desired]" unsupported-statement "$(jq -r '.statements[0].reason' <<<"$out")"
        assert_eq "diff class of [$desired]" "$class" "$(jq -r '.statements[0].class' <<<"$out")"
        assert_eq "diff cause of [$desired]" "$cause" "$(jq -r '.statements[0].cause' <<<"$out")"
    else
        "$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public \
            || echo "(refused, exit $? — expected: the create path refuses this shape)"
    fi
}

run_pull() {
    heading "Existing database onboarding: export a baseline and prove zero diff"
    local out_dir file_count desired out status
    out_dir=$(mktemp -d "${TMPDIR:-/tmp}/pg-sprite-pull.XXXXXX")

    step "pull --schema public --out $out_dir"
    status=0
    if [ "$CHECK" = 1 ]; then
        "$PGS" pull --url "$PG_DSN" --schema public --out "$out_dir" >/dev/null || status=$?
        assert_eq "pull exit" 0 "$status"
        file_count=$(find "$out_dir" -maxdepth 1 -type f -name '*.sql' | wc -l | tr -d ' ')
        # One file per table in demo/seed.sql (contacts, orders, users).
        assert_eq "pulled file count" 3 "$file_count"
    else
        "$PGS" pull --url "$PG_DSN" --schema public --out "$out_dir" || echo "(exit $?)"
    fi

    # Every exported file re-diffs to zero statements. The one table carrying
    # an invalid index (contacts, seeded that way) does too, because pull
    # leaves the index out of its file; the plan's invalid-index-undeclared
    # advisory names the entry, so the unfinished build stays visible
    # (docs/pull.md).
    for desired in "$out_dir"/*.sql; do
        step "zero-diff proof: $desired"
        status=0
        if [ "$CHECK" = 1 ]; then
            out=$("$PGS" diff --url "$PG_DSN" --schema public --desired "$desired" --json) || status=$?
            assert_eq "diff exit of [$desired]" 0 "$status"
            # Plan report contract version (plan.FormatVersion), same pin as diff_plan.
            assert_eq "diff format_version of [$desired]" 63 "$(jq -r '.format_version' <<<"$out")"
            assert_eq "diff disposition of [$desired]" execute "$(jq -r '.disposition' <<<"$out")"
            case "$(basename "$desired")" in
            contacts.sql)
                assert_eq "zero diff of [$desired]" 0 "$(jq -r '.statements | length' <<<"$out")"
                assert_eq "advisory kind of [$desired]" invalid-index-undeclared "$(jq -r '.advisories[0].kind' <<<"$out")"
                assert_eq "advisory index of [$desired]" contacts_email_key "$(jq -r '.advisories[0].index' <<<"$out")"
                ;;
            *)
                assert_eq "zero diff of [$desired]" 0 "$(jq -r '.statements | length' <<<"$out")"
                assert_eq "no advisories of [$desired]" 0 "$(jq -r '.advisories | length' <<<"$out")"
                ;;
            esac
        else
            "$PGS" diff --url "$PG_DSN" --schema public --desired "$desired" || echo "(exit $?)"
        fi
    done
    rm -rf "$out_dir"
}

run_dryrun() {
    heading "Classification: one statement per route and reason (dry-run, no writes)"
    #       route          reason                 destructive disposition
    dry_run native         metadata-only          false execute     "ALTER TABLE users ADD COLUMN bio text"
    dry_run native         fast-default           false execute     "ALTER TABLE users ADD COLUMN tier text DEFAULT 'free'"
    dry_run native         binary-coercible       false execute     "ALTER TABLE users ALTER COLUMN name TYPE varchar(100)"
    dry_run native         safer-idiom            false execute     "ALTER TABLE users ALTER COLUMN email SET NOT NULL"
    dry_run native         safer-idiom            false execute     "CREATE INDEX idx_users_email ON users (email)"
    dry_run native         online-idiom           false execute     "CREATE INDEX CONCURRENTLY idx_users_email ON users (email)"
    dry_run native         safer-idiom            false execute     "ALTER TABLE users ADD CONSTRAINT users_name_nonempty CHECK (char_length(name) > 0)"
    dry_run native         safer-idiom            false execute     "ALTER TABLE users ADD CONSTRAINT users_email_uniq UNIQUE (email)"
    dry_run native         safer-idiom            false rewrite-required "ALTER TABLE users ADD COLUMN nick text UNIQUE"
    dry_run copy-and-swap  type-rewrite           false execute     "ALTER TABLE orders ALTER COLUMN user_id TYPE bigint"
    dry_run native         fast-default           false execute     "ALTER TABLE users ADD COLUMN joined timestamptz DEFAULT now()"
    dry_run copy-and-swap  volatile-default       false unavailable "ALTER TABLE users ADD COLUMN started timestamptz DEFAULT clock_timestamp()"
    dry_run native         app-breaking-rename    false rewrite-required "ALTER TABLE users RENAME COLUMN name TO full_name"
    dry_run native         metadata-only          true  execute     "ALTER TABLE users DROP COLUMN status" public.users
    dry_run copy-and-swap  relocation             false unavailable "ALTER TABLE users SET TABLESPACE pg_default"
    dry_run refuse         unsupported-operation  false refuse      "ALTER TABLE users ENABLE ROW LEVEL SECURITY"
    refused_destructive "ALTER TABLE users DROP COLUMN status"
    refused_closed_copy_swap "ALTER TABLE orders ALTER COLUMN user_id TYPE bigint"
}

review_rls() {
    local out status=0
    step "Review RLS changes without executing them"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" diff --url "$PG_DSN" --desired desired/users-rls.sql --schema public --json) || status=$?
        assert_eq "RLS review exit" 2 "$status"
        assert_eq "RLS review outcome" refused "$(jq -r '.outcome' <<<"$out")"
        assert_eq "RLS review version" 1 "$(jq -r '.row_security_review.version' <<<"$out")"
        assert_eq "RLS review changes" 2 "$(jq '.row_security_review.changes | length' <<<"$out")"
        assert_eq "RLS policy impact" may-widen "$(jq -r '.row_security_review.changes[1].access_impact' <<<"$out")"
        assert_eq "RLS table unchanged" false "$(jq '.row_security_review.table_changed' <<<"$out")"
    else
        "$PGS" diff --url "$PG_DSN" --desired desired/users-rls.sql --schema public || echo "(exit $?)"
    fi
}

run_diff() {
    review_rls
    heading "Declarative front door: routed convergence plans (read-only)"
    diff_plan desired/users_v2.sql 2 "ADD COLUMN bio"
    diff_plan desired/widgets_v1.sql 2 "CREATE TABLE"
    diff_advisory desired/contacts_rebuild.sql 1 invalid-index-rebuild
    diff_advisory desired/contacts_no_index.sql 0 invalid-index-undeclared
    diff_refused desired/gadgets_if_not_exists.sql if-not-exists
    diff_refused_foreign_key desired/widget_owners_fk.sql
}

# A project that keeps foreign keys out of its schema plans with
# --refuse-foreign-keys: a new table that declares one is refused (exit 2,
# reason foreign-key-refused, class project-rule) before anything runs.
diff_refused_foreign_key() {
    local desired="$1" out status=0
    step "diff --desired $desired --refuse-foreign-keys (expect refusal)"
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public --refuse-foreign-keys --json) || status=$?
        assert_eq "foreign-key refusal exit of [$desired]" 2 "$status"
        assert_eq "diff format_version of [$desired]" 63 "$(jq -r '.format_version' <<<"$out")"
        assert_eq "foreign-key disposition of [$desired]" refuse "$(jq -r '.disposition' <<<"$out")"
        assert_eq "foreign-key reason of [$desired]" foreign-key-refused "$(jq -r '.statements[0].reason' <<<"$out")"
        assert_eq "foreign-key class of [$desired]" project-rule "$(jq -r '.statements[0].class' <<<"$out")"
    else
        "$PGS" diff --url "$PG_DSN" --desired "$desired" --schema public --refuse-foreign-keys \
            || echo "(refused, exit $? — expected: this run refuses foreign keys)"
    fi
}

run_offline() {
    heading "Offline commands (no database)"
    local out status

    step "capabilities"
    status=0
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" capabilities --json) || status=$?
        assert_eq "capabilities exit" 0 "$status"
        # The JSON version is the release stamp --version prints. Comparing
        # the two also catches a renamed or omitted key, which jq -r renders
        # as the literal string "null" rather than as empty output.
        assert_eq "capabilities version" "$("$PGS" --version)" "$(jq -r '.version' <<<"$out")"
        if [ "$(jq -r '.capabilities | length' <<<"$out")" -le 40 ]; then
            fail "capabilities: expected more than 40 rows"
        fi
    else
        "$PGS" capabilities
    fi

    # lint gates: risky.sql carries exactly one error-severity finding (the
    # refused operation), so it exits 2, the refusal code, and the count is
    # knowable — a vague "something failed" check would also pass on a
    # missing binary, which exits 1 or 127.
    step "lint risky.sql"
    status=0
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" lint --json risky.sql) || status=$?
        assert_eq "lint exit" 2 "$status"
        assert_eq "lint format_version" 14 "$(jq -r '.format_version' <<<"$out")"
        assert_eq "lint errors" 1 "$(jq -r '.errors' <<<"$out")"
    else
        "$PGS" lint risky.sql || echo "(exit $? — error findings gate, by design)"
    fi

    # suggest advises: always exits zero; the fixture is fixed, so the
    # suggestion count is knowable.
    step "suggest risky.sql"
    status=0
    if [ "$CHECK" = 1 ]; then
        out=$("$PGS" suggest --json risky.sql) || status=$?
        assert_eq "suggest exit" 0 "$status"
        assert_eq "suggest format_version" 7 "$(jq -r '.format_version' <<<"$out")"
        assert_eq "suggest count" 2 "$(jq -r '.suggestions | length' <<<"$out")"
    else
        "$PGS" suggest risky.sql || echo "(exit $?)"
    fi

    # fmt refuses commented input (the deparser would silently drop the
    # comments), so the tour feeds it a comment-free statement.
    step "fmt (stdin)"
    status=0
    out=$(echo "create table users (id bigint generated by default as identity primary key, name varchar(50));" | "$PGS" fmt) || status=$?
    if [ "$CHECK" = 1 ]; then
        assert_eq "fmt exit" 0 "$status"
        if [ -z "$out" ]; then
            fail "fmt: expected canonicalized output"
        fi
    else
        printf '%s\n' "$out"
        if [ "$status" != 0 ]; then
            echo "(exit $status)"
        fi
    fi
}

run_rls_apply() {
    step "Apply a complete RLS definition"
    local out status=0
    out=$("$PGS" migrate --url "$PG_DSN" --schema demo_security --desired desired-rls.sql --dry-run --json) || status=$?
    if [ "$CHECK" = 1 ]; then
        assert_eq "RLS preview exit" 2 "$status"
        assert_eq "RLS preview class" capability-boundary "$(jq -r '.class' <<<"$out")"
        assert_eq "RLS preview changes" true "$(jq '.row_security_review.changes | length > 0' <<<"$out")"
    else
        printf '%s\n' "$out"
    fi
    status=0
    out=$("$PGS" migrate --url "$PG_DSN" --schema demo_security --desired desired-rls.sql --json) || status=$?
    if [ "$CHECK" = 1 ]; then
        assert_eq "RLS apply exit" 0 "$status"
        assert_eq "RLS apply outcome" executed-natively "$(jq -r '.outcome' <<<"$out")"
        assert_eq "RLS committed statements" 2 "$(jq '.executed_sql | length' <<<"$out")"
    else
        printf '%s\n' "$out"
    fi
    status=0
    out=$("$PGS" migrate --url "$PG_DSN" --schema demo_security --desired desired-rls.sql --json) || status=$?
    if [ "$CHECK" = 1 ]; then
        assert_eq "RLS repeat exit" 0 "$status"
        assert_eq "RLS repeat statements" 0 "$(jq '.executed_sql // [] | length' <<<"$out")"
    else
        printf '%s\n' "$out"
    fi
}

run_exec() {
    heading "Real executions against the seeded tables (make demo reseeds each run)"
    run_rls_apply
    #              steps fragment
    execute_native 0     ""            "ALTER TABLE users ADD COLUMN bio text"
    execute_native 1     CONCURRENTLY  "CREATE INDEX idx_users_email ON users (email)"
    execute_native 4     "NOT VALID"   "ALTER TABLE users ALTER COLUMN email SET NOT NULL"
    # A genuine rewrite runs through copy-and-swap: the shadow is built,
    # filled, verified, and swapped in under the source's name while the
    # retained source is dropped. It runs before the DROP INDEX rows so the
    # swap carries orders_total_idx across for them to drop.
    execute_copy_swap                   "ALTER TABLE orders ALTER COLUMN user_id TYPE bigint"
    # A data fault: the seed plants one note wider than varchar(32), so the
    # copy meets a row the narrowed type will not hold. The run abandons
    # itself; the widening that follows runs through copy-and-swap on the
    # same table, which it could not if the faulted run had left its
    # shadow, its slot, or its checkpoint row behind.
    execute_data_fault      public.orders   "ALTER TABLE orders ALTER COLUMN note TYPE varchar(32)"
    execute_copy_swap                       "ALTER TABLE orders ALTER COLUMN note TYPE varchar(200)"
    execute_refused backend-unavailable "ALTER TABLE users ADD COLUMN started timestamptz DEFAULT clock_timestamp()"
    # The plain DROP INDEX is refused (the concurrent drop is the safe
    # idiom); the acknowledgement runs it anyway under budgets. The mismatch
    # runs first so the index is still there to drop afterwards.
    execute_refused         index-statement "DROP INDEX orders_total_idx"
    execute_accept_mismatch public.users    "DROP INDEX orders_total_idx"
    execute_accepted_needs_loss public.orders "DROP INDEX orders_total_idx"
    execute_accepted        public.orders true  "DROP INDEX orders_total_idx"
    execute_accepted        public.orders false "REINDEX TABLE orders"
    # A drop discards the column's values, so it is refused until the
    # acknowledgement names the table, then runs natively.
    refused_destructive                     "ALTER TABLE users DROP COLUMN status"
    execute_destructive     public.users    "ALTER TABLE users DROP COLUMN status"
}

case "$section" in
dryrun)  run_dryrun ;;
diff)    run_diff ;;
pull)    run_pull ;;
offline) run_offline ;;
exec)    run_exec ;;
all)     run_dryrun; run_diff; run_pull; run_offline; run_exec ;;
*)
    echo "usage: tour.sh [dryrun|diff|pull|offline|exec|all]" >&2
    exit 64
    ;;
esac

if [ "$CHECK" = 1 ]; then
    if [ "$failures" -gt 0 ]; then
        printf '\ndemo tour: %d check(s) failed\n' "$failures" >&2
        exit 1
    fi
    printf '\ndemo tour: all checks passed\n'
elif [ "$section" = all ]; then
    heading "Tour complete"
    echo "Every statement above was classified before anything ran. The"
    echo "executions committed online — where the submitted form would have"
    echo "blocked, pg-sprite ran the safer native sequence instead; a genuine"
    echo "rewrite went through copy-and-swap; one whose rows would not fit the new"
    echo "type abandoned itself and dropped its shadow, slot, and checkpoint row —"
    echo "and the changes it cannot"
    echo "yet do safely were refused before they could hurt."
fi
