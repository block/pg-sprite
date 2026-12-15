package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/lint"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// cliOutputExamplesDoc is the human-facing examples page these tests keep
// honest: its JSON blocks are generated output, not prose, so rebuilding
// them through the real pipeline must reproduce them exactly.
const cliOutputExamplesDoc = "../../docs/cli-output-examples.md"

// docServerVersion is the server the examples were captured against; the
// reports carry it verbatim, so the reproduction must too.
const docServerVersion = "16.14 (Debian 16.14-1.pgdg13+1)"

// usersFacts mirrors the doc's users table (id bigint PRIMARY KEY,
// email text) as the classifier facts a live introspection would yield.
func usersFacts() planner.Facts {
	return planner.Facts{ColumnTypes: map[string]string{"id": "bigint", "email": "text"}}
}

// eventsFacts mirrors the doc's partitioned events table.
func eventsFacts() planner.Facts {
	return planner.Facts{ColumnTypes: map[string]string{"id": "bigint", "created": "date"}}
}

// alterReport rebuilds a migrate --dry-run plan report the way runDryRun
// does: canonicalize, classify with facts, route, convert.
func alterReport(t *testing.T, sql, schema, table string, facts planner.Facts) plan.Report {
	t.Helper()
	canonical, err := statement.Canonical(sql)
	require.NoError(t, err)
	classified, err := planner.Classify(canonical, facts)
	require.NoError(t, err)
	routed := router.Route([]planner.Plan{classified})

	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = schema, table, docServerVersion
	exists := true
	report.TableExists = &exists
	report.Disposition = routed.Disposition
	for _, rs := range routed.Statements {
		ps, err := plan.FromRouted(rs)
		require.NoError(t, err)
		report.Statements = append(report.Statements, ps)
	}
	report.Fingerprint = plan.Fingerprint(report.Statements)
	return report
}

// The doc's --json example outputs are captured pipeline output, not prose:
// rebuilding each one through the same classify-and-route pipeline must
// reproduce the published JSON exactly (up to JSON equivalence). Examples
// of text-only commands are prose and stay outside this check. If this
// fails, regenerate the examples in docs/cli-output-examples.md.
func TestCLIOutputExamplesMatchPipelineOutput(t *testing.T) {
	raw, err := os.ReadFile(cliOutputExamplesDoc)
	require.NoError(t, err)
	blocks := regexp.MustCompile("(?s)```console\n\\$ pg-sprite [^\n]*--json\n(.*?)```").FindAllStringSubmatch(string(raw), -1)
	require.Len(t, blocks, 28, "the doc publishes twenty-eight captured --json outputs")

	// A live plan proves the added column against the server; a nullable
	// column with no default is added in place, so the plan marks it
	// catalog-only.
	noteFacts := usersFacts()
	noteFacts.AddColumnProofs = map[string]statement.AddColumnProof{"note": statement.AddColumnInPlace}
	metadataOnly := alterReport(t, "ALTER TABLE users ADD COLUMN note text",
		"public", "users", noteFacts)
	saferIdiom := alterReport(t, "ALTER TABLE users ADD CONSTRAINT users_email_key UNIQUE (email)",
		"public", "users", usersFacts())
	executed := verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: "ALTER TABLE public.users ADD CONSTRAINT users_email_key UNIQUE (email)",
		Table:     "public.users",
		Detail:    "the submitted form blocks; pg-sprite ran the safer native sequence instead — all 2 steps committed",
		ExecutedSQL: []string{
			`CREATE UNIQUE INDEX CONCURRENTLY "users_email_key" ON "public"."users" ("email")`,
			`ALTER TABLE "public"."users" ADD CONSTRAINT "users_email_key" UNIQUE USING INDEX "users_email_key"`,
		},
	}
	// The commented statement's verdict is captured from a run of the
	// statement the doc shows; the comment is gone from its statement.
	commentsRemoved := verdict.Verdict{
		Outcome:         verdict.OutcomeExecuted,
		Statement:       "ALTER TABLE public.users ADD COLUMN note text",
		Table:           "public.users",
		Detail:          "committed within budgets (lock 3s, statement 30s): the change was effectively instant",
		CommentsRemoved: true,
	}
	acceptedBlocking, err := (verdict.Verdict{
		Statement:  "DROP INDEX public.users_email_idx",
		Table:      "public.users",
		SaferIdiom: "DROP INDEX CONCURRENTLY",
	}).WithAcceptedBlocking(
		verdict.ByDesign(verdict.ReasonIndexStatement).WithSite(verdict.RefusalSiteIndexSingleRelation),
		3*time.Second, 10*time.Minute)
	require.NoError(t, err)
	acceptedBlocking.AllowedDestructive = true
	rewriteRequired := alterReport(t, "ALTER TABLE users ADD COLUMN nickname text UNIQUE",
		"public", "users", usersFacts())
	copyAndSwapRouted := alterReport(t, "ALTER TABLE users ALTER COLUMN id TYPE text",
		"public", "users", usersFacts())
	// The failed verdict is captured from a run: a CHECK whose NOT VALID
	// step commits and whose VALIDATE step then meets a violating row. Its
	// detail is the migrate package's rendering of a mid-sequence failure.
	failedSequence := verdict.Verdict{
		Outcome:       verdict.OutcomeFailed,
		Code:          string(executor.CodeDataFault),
		SQLState:      "23514",
		ServerError:   `check constraint "users_email_lower" of relation "users" is violated by some row`,
		FailedStep:    2,
		FailedStepSQL: `ALTER TABLE "public"."users" VALIDATE CONSTRAINT "users_email_lower"`,
		Statement:     "ALTER TABLE public.users ADD CONSTRAINT users_email_lower CHECK (email = lower(email))",
		Table:         "public.users",
		Detail: "sequence step 2 of 2 failed; the 1 committed steps' state remains — " +
			"the planner sequence's partial-failure contract says how a retry resumes",
		ExecutedSQL: []string{
			"ALTER TABLE public.users ADD CONSTRAINT users_email_lower CHECK (email = lower(email)) NOT VALID",
		},
	}
	// The data-fault verdict is captured from the demo tour's narrowing of
	// orders.note: the seeded long note fails the chunk's insert, and the
	// detail is the migrate package's rendering of the abandoned run.
	dataFault := verdict.Verdict{
		Outcome:   verdict.OutcomeFailed,
		Code:      string(executor.CodeDataFault),
		Statement: "ALTER TABLE public.orders ALTER COLUMN note TYPE varchar(32)",
		Table:     "public.orders",
		Detail: "the copy-and-swap run stopped: run public.orders: copy-and-swap run on public.orders abandoned on a data fault: " +
			"copy chunk [2001, 4000] of public.orders into _pgsprite_c74da4a21f58f903_new: " +
			"ERROR: value too long for type character varying(32) (SQLSTATE 22001); " +
			"the server rejected the rows as the statement would shape them, so the run was abandoned: " +
			"the shadow is dropped, its replication slot is dropped, and the checkpoint row is deleted; " +
			"correct the data or the statement, then run it again, which starts from the beginning",
		Abandoned: true,
	}
	// The partitioned data-fault verdict is the one
	// TestMigrateReportsDuplicateRowsInAPartitionAsADataFault captures: a
	// duplicate (id, created_at) in February stops the unique build there,
	// and the detail is the migrate package's rendering of its typed field.
	partitionedDataFault := verdict.Verdict{
		Outcome:     verdict.OutcomeFailed,
		Code:        string(executor.CodeDataFault),
		SQLState:    "23505",
		ServerError: `could not create unique index "events_id_uq_p16397"`,
		Statement:   "CREATE UNIQUE INDEX events_id_uq ON public.events (id, created_at)",
		Table:       "public.events",
		Detail: `the rows of partition "public"."events_2026_02" violate index "public"."events_id_uq_p16397", ` +
			"so its concurrent build failed and every rerun meets the same rows until they are corrected; " +
			"the partitioned unique index build stopped there and removed every index it had made — the index of public.events, " +
			`the partition indexes attached to it, and the failed build's invalid index "public"."events_id_uq_p16397" — ` +
			"so no partition created later inherits it: correct the rows, then run the same statement again; " +
			"it builds the index from the beginning, and a partition whose rows break the index stops the build and removes what it made the same way",
		PartitionedIndexFault: &verdict.PartitionedIndexFault{
			Index:     `"public"."events_id_uq_p16397"`,
			Partition: `"public"."events_2026_02"`,
			Resumable: true,
			Unwound:   true,
		},
	}
	// The changed-source refusal is a live run's, stopped in verifying and
	// then met by a column added by hand; its detail is the migrate
	// package's rendering of what the run leaves, and standing_run the
	// same leftovers typed, which TestMigrateJSONNamesTheSlotAStoppedLiveRunLeaves
	// reads from a real run.
	sourceChanged := verdict.Verdict{
		Statement: "ALTER TABLE public.orders ALTER COLUMN user_id TYPE bigint",
		Table:     "public.orders",
		Detail: "public.orders changed since this run built its shadow (for example a column or index added by hand); " +
			"the stopped run cannot resume, and it leaves shadow table public." + schemachange.ShadowName("public", "orders") + ", " +
			"replication slot pgsprite_a725d037, which retains WAL on the server until it is dropped, publication pgsprite_a725d037, " +
			"and the checkpoint row in phase verifying; " +
			"start over by running the same pg-sprite migrate command with --restart public.orders, " +
			"or abandon the run without running the change with pg-sprite discard public.orders",
		StandingRun: &verdict.StandingRun{
			Shadow:      `"public"."` + schemachange.ShadowName("public", "orders") + `"`,
			Hold:        verdict.StandingHoldSlot,
			Slot:        "pgsprite_a725d037",
			Publication: `"pgsprite_a725d037"`,
			Phase:       "verifying",
		},
	}.WithRefusal(verdict.Environmental(verdict.ReasonCopyAndSwapRefused).WithCause(verdict.Cause(schemachange.CauseResumeSourceChanged)))
	// The mode-mismatch verdict is captured from a run: a --block-writes
	// retype of orders stopped mid-copy, then run again without the flag.
	// Its detail is the migrate package's rendering of the refusal, which
	// TestBlockWritesRunStoppedMidCopyNamesTheWayOut pins.
	modeMismatch := verdict.Verdict{
		Statement: "ALTER TABLE public.orders ALTER COLUMN qty TYPE bigint",
		Table:     "public.orders",
		Detail: "a copy-and-swap run of this statement on public.orders stopped with the table's writes blocked, " +
			"and this run would stream writes through a replication slot instead, so it cannot continue that run; " +
			"finish the stopped run by running this statement with migrate --alter, --copy-and-swap, and --block-writes public.orders " +
			"(migrate.Run with CopySwapOptions.BlockWrites; desired-state execution takes no block-writes acknowledgement), " +
			"or abandon it with pg-sprite discard public.orders (schemachange.Runner.Discard); " +
			"until then the source stays fenced and every application write to it fails with SQLSTATE 55006; nothing was executed",
		WritesBlocked: true,
	}.WithRefusal(verdict.Environmental(verdict.ReasonCopyAndSwapRefused).WithCause("resume-mode-mismatch"))
	// The cutover a reader outlasted is captured from a run that blocked
	// writes; lock_holder and attempts are the migrate package's record of
	// the holder and the swap attempts the error carries, and the detail
	// its rendering of the stopped run.
	cutoverHolder := migrate.WithServerError(verdict.Verdict{
		Outcome:   verdict.OutcomeFailed,
		Code:      string(executor.CodeBudgetLockExceeded),
		Attempts:  5,
		Statement: "ALTER TABLE public.orders ALTER COLUMN qty TYPE bigint",
		Table:     "public.orders",
		Detail: "the copy-and-swap run stopped: run public.orders: cutover rolled back: cutover lock retries exhausted after 5 attempts on public.orders: " +
			`backend 4123 (idle in transaction, transaction open for 1m2s, application "reporting", query started 1m1s ago) ` +
			"held a lock on public.orders at every read of the 3s the step waited, the last read included, so the step did not request its lock and no reader or writer queued behind it; " +
			"any checkpoint row it saved remains and the source stays fenced against writes until the same statement is run again, which resumes from the row",
		WritesBlocked: true,
	}, &executor.LingeringHolderError{
		PID:             4123,
		Table:           "public.orders",
		Watched:         2951036417 * time.Nanosecond,
		State:           "idle in transaction",
		TransactionAge:  62 * time.Second,
		ApplicationName: "reporting",
		QueryAge:        61 * time.Second,
	})
	// The executed verdict is captured from a run; its detail is the
	// verdict's own rendering of the verification pass and the retained
	// source's fate, which the migrate package's tests pin.
	executedViaCopyAndSwap := verdict.Verdict{
		Outcome:   verdict.OutcomeExecutedViaCopyAndSwap,
		Statement: "ALTER TABLE users ALTER COLUMN id TYPE text",
		Table:     "public.users",
		Detail: "verified 1000 rows in 2 chunks; the retained source is dropped; " +
			"the new table was analyzed before the swap, so the planner has its statistics",
		SwapLSN: "0/1A2B3C8",
		Verification: &verdict.Verification{
			Rows:   1000,
			Chunks: 2,
		},
		StatisticsRefresh: &verdict.StatisticsRefresh{Columns: []string{"id"}, Refreshed: true},
	}
	// The --keep-old run's verdict names the retained source it kept, in
	// the detail and as retained_table; the migrate package's tests pin
	// the detail's wording and the derived name.
	keptOld := `"public"."` + schemachange.OldName("public", "orders") + `"`
	executedKeepingOld := verdict.Verdict{
		Outcome:   verdict.OutcomeExecutedViaCopyAndSwap,
		Statement: "ALTER TABLE orders ALTER COLUMN qty TYPE bigint",
		Table:     "public.orders",
		Detail: "verified 1000 rows in 2 chunks; the retained source is kept as " + keptOld +
			"; DROP TABLE " + keptOld + " removes it with its indexes once it is no longer needed, " +
			"and a later copy-and-swap of this table is refused until then; " +
			"the new table was analyzed before the swap, so the planner has its statistics",
		SwapLSN: "0/1A2B3C8",
		Verification: &verdict.Verification{
			Rows:   1000,
			Chunks: 2,
		},
		RetainedTable:     keptOld,
		StatisticsRefresh: &verdict.StatisticsRefresh{Columns: []string{"qty"}, Refreshed: true},
	}
	// A live plan proves the default against the server; clock_timestamp()
	// is computed per row, so the probe reports the default rewrites.
	volatileDefaultFacts := usersFacts()
	volatileDefaultFacts.AddColumnProofs = map[string]statement.AddColumnProof{"joined": statement.AddColumnDefaultRewrites}
	backendUnavailable := alterReport(t, "ALTER TABLE users ADD COLUMN joined timestamptz DEFAULT clock_timestamp()",
		"public", "users", volatileDefaultFacts)

	// A CREATE INDEX on the partitioned events table is routed to the
	// partitioned index build; the executed verdict is captured from a run,
	// and its detail is the migrate package's rendering of the build.
	partitionedBuild := alterReport(t, "CREATE INDEX events_created_idx ON events (created)",
		"public", "events", eventsFacts())
	require.NoError(t, plan.RoutePartitionedParent(&partitionedBuild, 16))
	partitionedBuild.Fingerprint = plan.Fingerprint(partitionedBuild.Statements)
	partitionedBuilt := verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: "CREATE INDEX events_created_idx ON public.events USING btree (created)",
		Table:     "public.events",
		Detail: "the table is partitioned, so pg-sprite built index events_created_idx partition by partition " +
			"and attached each one: 2 partitions, 2 given an index by this run; the index is valid",
	}

	// Adopting an index as a constraint stays refused on a partitioned parent.
	partitioned := alterReport(t, "ALTER TABLE events ADD CONSTRAINT events_pkey PRIMARY KEY USING INDEX events_id_idx",
		"public", "events", eventsFacts())
	require.NoError(t, plan.RoutePartitionedParent(&partitioned, 16))
	partitioned.Fingerprint = plan.Fingerprint(partitioned.Statements)

	destructive := alterReport(t, "ALTER TABLE users DROP COLUMN email",
		"public", "users", usersFacts())
	// Without the acknowledgement the dry run ends in the apply's refusal
	// verdict instead of the plan report above.
	dropEmail, err := statement.ParseOne("ALTER TABLE users DROP COLUMN email")
	require.NoError(t, err)
	dropEmailCanonical, err := statement.Canonical(dropEmail.SQL())
	require.NoError(t, err)
	dropEmailClassified, err := planner.Classify(dropEmailCanonical, usersFacts())
	require.NoError(t, err)
	destructiveRefused, refused, err := migrate.AdmitDestructive(dropEmail, "public",
		router.Route([]planner.Plan{dropEmailClassified}).Statements[0], "")
	require.NoError(t, err)
	require.True(t, refused)

	// A desired file that no longer has the note column: the dry run ends in
	// the refused plan, whose fingerprint cannot be pinned, and carries the
	// one a run pins.
	ordersFacts := planner.Facts{ColumnTypes: map[string]string{"id": "bigint", "user_id": "bigint", "note": "text"}}
	dropNote := alterReport(t, "ALTER TABLE public.orders DROP note", "public", "orders", ordersFacts)
	dropNote.Source = plan.SourceDiff
	for i := range dropNote.Statements {
		dropNote.Statements[i].Kind = schemadiff.ChangeDropColumn
		dropNote.Statements[i].Drops = &schemadiff.DroppedObject{
			Kind: schemadiff.DroppedColumn, Name: "note", Definition: "attnum 3: text",
		}
	}
	dropNote.Fingerprint = plan.Fingerprint(dropNote.Statements)
	// The dropped column changes the table's row type, which a live diff
	// reports (schemadiff.RowTypeAdvisories).
	dropNote.Advisories = []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "note", Change: schemadiff.ColumnDropped}}
	plan.RefuseDestructive(&dropNote)

	lintReport, err := lint.Check("CREATE INDEX users_email_idx ON users (email);\n" +
		"ALTER TABLE users ADD CONSTRAINT users_email_key UNIQUE (email);\n")
	require.NoError(t, err)

	diff := plan.NewReport(plan.SourceDiff)
	diff.Schema, diff.Table, diff.ServerVersion = "public", "users", docServerVersion
	exists := true
	diff.TableExists = &exists
	canonical, err := statement.Canonical("ALTER TABLE public.users ADD COLUMN nickname text")
	require.NoError(t, err)
	classified, err := planner.Classify(canonical, usersFacts())
	require.NoError(t, err)
	routed := router.Route([]planner.Plan{classified})
	diff.Disposition = routed.Disposition
	for _, rs := range routed.Statements {
		ps, err := plan.FromRouted(rs)
		require.NoError(t, err)
		ps.Kind = schemadiff.ChangeAddColumn
		diff.Statements = append(diff.Statements, ps)
	}
	diff.Fingerprint = plan.Fingerprint(diff.Statements)
	diff.Advisories = []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "nickname", Change: schemadiff.ColumnAdded}}

	// A partitions file whose parent holds February under another bound and
	// an undeclared March plans nothing, as PlanPartitions reports it: the
	// parent is the report's table, and the advisories carry the bounds as
	// the server prints them.
	partitionsDiff := plan.NewReport(plan.SourceDiff)
	partitionsDiff.Schema, partitionsDiff.Table, partitionsDiff.ServerVersion = "public", "events", docServerVersion
	partitionsDiff.TableExists = &exists
	partitionsDiff.Disposition = router.DispositionExecute
	partitionsDiff.Advisories = []schemadiff.Advisory{
		{
			Kind:         schemadiff.AdvisoryPartitionBoundDiffers,
			Partition:    "events_2026_02",
			Bound:        "FOR VALUES FROM ('2026-02-01') TO ('2026-02-15')",
			DesiredBound: "FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')",
		},
		{
			Kind:      schemadiff.AdvisoryPartitionUndeclared,
			Partition: "events_2026_03",
			Bound:     "FOR VALUES FROM ('2026-03-01') TO ('2026-04-01')",
		},
	}
	partitionsDiff.Fingerprint = partitionsDiff.ComputeFingerprint()
	// writeJSON prints an empty plan's statements as [], not null.
	partitionsDiff.Statements = []plan.Statement{}

	_, typeFileErr := statement.ParseDesiredFile("CREATE DOMAIN account_email AS text;\n")
	typeFileRefused, ok := migrate.DesiredFileRefusal(typeFileErr, "")
	require.True(t, ok, "a domain file is a desired-file refusal: %v", typeFileErr)

	var lintDesiredOut strings.Builder
	lintDesiredErr := (&LintCmd{Desired: true, JSON: true}).runLint(strings.NewReader(
		"CREATE TABLE events (id bigint NOT NULL, at date NOT NULL) PARTITION BY RANGE (at);\n"+
			"CREATE TABLE events_2026 PARTITION OF events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');\n"), &lintDesiredOut)
	require.ErrorIs(t, lintDesiredErr, verdict.ErrRefused)
	var partitionsRefused verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(lintDesiredOut.String()), &partitionsRefused))

	accounts, err := statement.ParseDesiredFile("CREATE TABLE accounts (\n  id bigint PRIMARY KEY,\n  status text NOT NULL\n);\n")
	require.NoError(t, err)
	_, tunedErr := schemadiff.Diff("app",
		schemadiff.Model{Table: "accounts", Options: []string{"fillfactor=70"}},
		schemadiff.Model{Table: "accounts"})
	tunedRefused, ok := migrate.DesiredFileRefusal(tunedErr, accounts.Statements()[0].SQL())
	require.True(t, ok, "a storage parameter difference is a desired-file refusal: %v", tunedErr)

	want := []any{metadataOnly, saferIdiom, executed, commentsRemoved, acceptedBlocking, failedSequence, dataFault, partitionedDataFault, sourceChanged, modeMismatch, cutoverHolder, rewriteRequired,
		copyAndSwapRouted, executedViaCopyAndSwap, executedKeepingOld, backendUnavailable, partitionedBuild, partitionedBuilt, partitioned,
		destructiveRefused, destructive, dropNote, lintReport, partitionsRefused, diff, partitionsDiff, typeFileRefused, tunedRefused}
	for i, w := range want {
		marshaled, err := json.Marshal(w)
		require.NoError(t, err)
		assert.JSONEq(t, blocks[i][1], string(marshaled),
			"docs/cli-output-examples.md example %d drifted from pipeline output", i+1)
	}
}

// The capabilities example is the one --json block the doc truncates with
// `| head`, so it is not a complete JSON document and the check above cannot
// see it. It is still captured output: the published lines must be exactly
// what the command prints first, byte for byte, for a "dev" build.
func TestCLIOutputExamplesCapabilitiesHeadMatchesCommand(t *testing.T) {
	raw, err := os.ReadFile(cliOutputExamplesDoc)
	require.NoError(t, err)
	blocks := regexp.MustCompile("(?s)```console\n\\$ pg-sprite capabilities --json \\| head\n(.*?)```").FindAllStringSubmatch(string(raw), -1)
	require.Len(t, blocks, 1, "the doc publishes one truncated capabilities --json output")
	published := strings.Split(strings.TrimSuffix(blocks[0][1], "\n"), "\n")

	cmd := CapabilitiesCmd{JSON: true, version: "dev"}
	var out bytes.Buffer
	require.NoError(t, cmd.run(&out))
	printed := strings.Split(out.String(), "\n")
	require.Greater(t, len(printed), len(published))

	assert.Equal(t, printed[:len(published)], published,
		"docs/cli-output-examples.md capabilities example drifted from command output")
}
