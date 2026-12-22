package cli

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The text rendering is this renderer's own unit test: the layout below is
// the reviewed shape of the human diff report, so the substitution case is
// asserted whole. The framing names migrate as the executor — diff never
// runs anything — and closes with the diff/sql/apply pointers instead of
// the dry run's dry-run/apply pair.
func TestDiffTextSaferIdiomSubstitution(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE ("email")`,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "add unique constraint",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonSaferIdiom,
		}},
		ExecSQL: []string{
			`CREATE UNIQUE INDEX CONCURRENTLY "u" ON "users" ("email")`,
			`ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE USING INDEX "u"`,
		},
		Execution: planner.ExecutionAutocommit,
	})

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/users.sql"}))
	assert.Equal(t, `statement 1:
  ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE ("email");

warning[safer-idiom]:
  add unique constraint — holds a blocking lock on the table for the whole
  operation — writes (and for some forms reads) wait until it finishes

note:
  pg-sprite migrate will run a safer online sequence instead:
  1. CREATE UNIQUE INDEX CONCURRENTLY "u" ON "users" ("email");
  2. ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE USING INDEX "u";

note:
  each step commits on its own — not transactionally equivalent, and the
  sequence must not run inside a transaction block

docs:
  `+onlineDDLReferenceURL+`#safer-idiom

plan:
  public.users (PostgreSQL 16.10) — 1 statement, 2 steps to run, 0 refused

diff:
  nothing was executed

sql:
  re-run with --sql to print the plan as an executable SQL script

apply:
  pg-sprite migrate --schema public --desired schema/users.sql
  runs the plan in order, refusing blocking forms and substituting safer
  online sequences, then plans again to confirm nothing is left
`, out.String())
}

// The apply pointer pins the fingerprint the report prints, so the run
// executes the reviewed plan or nothing, and carries the schema-resolution
// flags the plan was derived under: the fingerprint covers the extension
// schemas, so a run without them could never match the pin. A path that is
// not one shell word is quoted.
func TestDiffTextApplyPinsTheFingerprint(t *testing.T) {
	report := desiredReport(false)
	report.Statements[0].ExecSQL = []string{report.Statements[0].SQL}
	report.Statements[0].Backend = router.BackendNative
	report.ExtensionSchemas = []string{"extensions"}
	report.Fingerprint = report.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report,
		diffFraming{desired: "my schema/orders.sql", foreignKeySchemas: []string{"auth", "billing"}}))
	assert.True(t, strings.HasSuffix(out.String(), `
fingerprint:
  `+report.Fingerprint+`

diff:
  nothing was executed

sql:
  re-run with --sql to print the plan as an executable SQL script

apply:
  pg-sprite migrate --schema app --desired 'my schema/orders.sql' --extension-schema extensions --foreign-key-schema auth,billing --expect-fingerprint `+report.Fingerprint+`
  runs the plan in order, refusing blocking forms and substituting safer
  online sequences, then plans again to confirm nothing is left; the pin
  refuses, executing nothing, a plan that changed since this review
`), out.String())
}

// A plan that discards live structure points at the pinned run and names
// the acknowledgement the run also needs, without adding it to the command:
// the reader decides on the drop, not the copied line.
func TestDiffTextApplyNamesTheDestructiveAcknowledgement(t *testing.T) {
	report := desiredReport(true)
	for i := range report.Statements {
		report.Statements[i].ExecSQL = []string{report.Statements[i].SQL}
		report.Statements[i].Backend = router.BackendNative
	}
	report.Fingerprint = report.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/orders.sql"}))
	assert.True(t, strings.HasSuffix(out.String(), `
apply:
  pg-sprite migrate --schema app --desired schema/orders.sql --expect-fingerprint `+report.Fingerprint+`
  runs the plan in order, refusing blocking forms and substituting safer
  online sequences, then plans again to confirm nothing is left; the pin
  refuses, executing nothing, a plan that changed since this review; the
  plan discards live structure, so the run also needs --allow-destructive
  app.orders — review the drops above first
`), out.String())
}

// The destructive acknowledgement names the table as one shell word, so a
// schema with a space pastes back as the single argument the run takes.
func TestDiffTextApplyQuotesTheDestructiveAcknowledgement(t *testing.T) {
	report := desiredReport(true)
	report.Schema = "sales ops"
	for i := range report.Statements {
		report.Statements[i].ExecSQL = []string{report.Statements[i].SQL}
		report.Statements[i].Backend = router.BackendNative
	}
	report.Fingerprint = report.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/orders.sql"}))
	assert.Contains(t, strings.Join(strings.Fields(out.String()), " "), "the run also needs --allow-destructive 'sales ops.orders' — review the drops above first")
}

// A plan with one runnable statement and one refused statement runs
// nothing, since admission refuses a plan whole, so the report prints no
// command for it.
func TestDiffTextMixedRefusedPlanDropsApply(t *testing.T) {
	report := desiredReport(false)
	report.Statements[0].ExecSQL = []string{report.Statements[0].SQL}
	report.Statements[0].Backend = router.BackendNative
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE app.orders ADD COLUMN joined timestamptz DEFAULT now()`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionUnavailable,
	})
	report.Disposition = router.DispositionUnavailable
	report.Fingerprint = report.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/orders.sql"}))
	text := out.String()
	assert.Contains(t, text, "2 statements, 1 step to run, 1 refused\n")
	assert.NotContains(t, text, "apply:")
}

// A plan that drops a column and routes another statement to copy-and-swap
// is refused by every run, whatever it acknowledges: the drop would commit
// before the copy-and-swap step is checked. The report gives that refusal
// instead of a command and flags that cannot make it run.
func TestDiffTextDropWithCopySwapGivesTheRefusalNotACommand(t *testing.T) {
	report := desiredReport(true)
	report.Statements[0].ExecSQL = []string{report.Statements[0].SQL}
	report.Statements[0].Backend = router.BackendNative
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE app.orders ALTER COLUMN qty TYPE bigint`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
	})
	report.Fingerprint = report.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/orders.sql"}))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.NotContains(t, text, "apply:")
	assert.NotContains(t, text, "--allow-destructive app.orders")
	assert.Contains(t, text, "no run accepts this plan as it stands: planned statement 2 discards live structure "+
		"(ALTER TABLE app.orders DROP COLUMN legacy) and planned statement 3 (ALTER TABLE app.orders ALTER COLUMN qty TYPE bigint) routes to copy-and-swap")
}

// migrate --desired --dry-run renders its preview through the same report:
// it closes with dry-run, not diff, and since migrate has no --sql it points
// at the diff that prints the script, with the same file and flags.
func TestDiffTextDryRunLabelsTheResult(t *testing.T) {
	report := desiredReport(false)
	report.Statements[0].ExecSQL = []string{report.Statements[0].SQL}
	report.Statements[0].Backend = router.BackendNative
	report.Fingerprint = report.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/orders.sql", dryRun: true}))
	assert.True(t, strings.HasSuffix(out.String(), `
fingerprint:
  `+report.Fingerprint+`

dry-run:
  nothing was executed

sql:
  pg-sprite diff --schema app --desired schema/orders.sql --sql
  prints the plan as an executable SQL script

apply:
  pg-sprite migrate --schema app --desired schema/orders.sql --expect-fingerprint `+report.Fingerprint+`
  runs the plan in order, refusing blocking forms and substituting safer
  online sequences, then plans again to confirm nothing is left; the pin
  refuses, executing nothing, a plan that changed since this review
`), out.String())
}

// A plan that routes a statement to copy-and-swap points at migrate as any
// executable plan does, and names what migrate needs to run that statement:
// without --copy-and-swap it refuses it, and without --free-disk the
// route's preflight does.
func TestDiffTextCopyAndSwapApplyNamesTheRouteFlags(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "app", "orders", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "app"."orders" ALTER COLUMN "qty" TYPE bigint`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "ALTER COLUMN qty TYPE int8",
			Route:     planner.RouteCopyAndSwap,
			Reason:    planner.ReasonTypeRewrite,
		}},
	})

	report.Fingerprint = report.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/orders.sql"}))
	assert.True(t, strings.HasSuffix(out.String(), `
apply:
  pg-sprite migrate --schema app --desired schema/orders.sql --expect-fingerprint `+report.Fingerprint+`
  runs the plan in order, refusing blocking forms and substituting safer
  online sequences, then plans again to confirm nothing is left; the pin
  refuses, executing nothing, a plan that changed since this review; a
  copy-and-swap statement also needs --copy-and-swap, which opens the
  preview route, and --free-disk SIZE, the free space on the table's
  volume
`), out.String())
}

// A missing table is diff's greenfield case, not an error: the report leads
// with a note that the plan creates the table from the full desired schema,
// and points at migrate --desired, whose create path runs that plan.
func TestDiffTextGreenfieldLeadsWithNote(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "widgets", "16.10"
	report.Disposition = router.DispositionExecute
	missing := false
	report.TableExists = &missing
	sql := `CREATE TABLE "public"."widgets" ("id" bigint PRIMARY KEY)`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionAutocommit,
	})

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{desired: "schema/widgets.sql"}))
	text := out.String()
	assert.True(t, strings.HasPrefix(text, "note:\n  the table public.widgets does not exist — the plan creates it from the\n  full desired schema\n"),
		"the greenfield note must lead the report: %s", text)
	assert.Contains(t, text, "statement 1:\n  "+sql+";\n")
	assert.Contains(t, text, "note:\n  runs as written\n")
	assert.Contains(t, text, "plan:\n  public.widgets (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	assert.Contains(t, text, "apply:\n  pg-sprite migrate --schema public --desired schema/widgets.sql\n")
	assert.Contains(t, text, "sql:\n  re-run with --sql")
	assert.NotContains(t, text, "error[table-not-found]")
}

// A greenfield plan the create path refuses by shape must not promise the
// create the refusal beneath it withdraws: the leading note says the plan
// is refused, the refused statement carries the create path's own cause as
// a trailing note, and the report counts it refused.
func TestDiffTextGreenfieldRefusedNoteAndCause(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "child", "16.10"
	report.Disposition = router.DispositionRefuse
	missing := false
	report.TableExists = &missing
	sql := `CREATE TABLE "public"."child" PARTITION OF "public"."parent" FOR VALUES IN (1)`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Cause:       executor.CreateShapePartitionOf,
	})

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	text := out.String()
	assert.True(t, strings.HasPrefix(text, "note:\n  the table public.child does not exist — the plan is the full desired\n  schema, and a statement in it is refused, so nothing would be created\n"),
		"the greenfield note must say the plan is refused: %s", text)
	assert.NotContains(t, text, "the plan creates it")
	assert.Contains(t, text, "error[unsupported-statement]:\n  refused — ")
	assert.Contains(t, text, "note:\n  refusal class: capability-boundary\n",
		"the diff text renderer names the class the JSON report carries")
	assert.Contains(t, text, "note:\n  the create path refuses this statement: PARTITION OF attaches a\n  partition to a parent the absence proof does not cover, locking that\n  parent\n")
	assert.Contains(t, text, "1 statement, 0 steps to run, 1 refused\n")
	assert.NotContains(t, text, "apply:")
	assert.True(t, diffRefused(report))
}

// A refused greenfield statement that carries no create-shape cause renders
// its typed refusal alone — the renderer never invents an explanation.
func TestDiffTextGreenfieldRefusedWithoutCause(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "child", "16.10"
	report.Disposition = router.DispositionRefuse
	missing := false
	report.TableExists = &missing
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `CREATE TABLE "public"."child" ("id" int)`,
		Route:       planner.RouteNative,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
	})

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	assert.NotContains(t, out.String(), "the create path refuses this statement")
	assert.Contains(t, out.String(), "error[unsupported-statement]:\n  refused — ")
}

// The --sql script is copy-pasteable, so a refused statement is annotated
// as refused and emitted as a comment — never as a bare statement a reader
// could run past the gate the engine enforces.
func TestPlanTextCommentsOutRefusedStatement(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "child", "16.10"
	report.Disposition = router.DispositionRefuse
	missing := false
	report.TableExists = &missing
	refusedSQL := `CREATE TABLE "public"."child" PARTITION OF "public"."parent" FOR VALUES IN ('a
b')`
	indexSQL := `CREATE INDEX "child_id_idx" ON "public"."child" ("id")`
	report.Statements = append(report.Statements,
		plan.Statement{
			SQL:         refusedSQL,
			Route:       planner.RouteNative,
			Disposition: router.DispositionRefuse,
			Reason:      verdict.ReasonUnsupportedStatement,
			Cause:       executor.CreateShapePartitionOf,
			Decisions: []planner.Decision{{
				Operation: "create table",
				Route:     planner.RouteNative,
				Reason:    planner.ReasonMetadataOnly,
			}},
		},
		plan.Statement{
			SQL:         indexSQL,
			Route:       planner.RouteNative,
			Backend:     router.BackendNative,
			Disposition: router.DispositionExecute,
			ExecSQL:     []string{indexSQL},
			Execution:   planner.ExecutionAutocommit,
			Decisions: []planner.Decision{{
				Operation: "create index",
				Route:     planner.RouteNative,
				Reason:    planner.ReasonMetadataOnly,
			}},
		},
	)

	var out strings.Builder
	require.NoError(t, writePlanText(&out, report))
	text := out.String()
	assert.Contains(t, text, "-- native (metadata-only): refused — the engine will not run it\n"+
		"-- the create path refuses this statement: "+executor.CreateShapePartitionOf.Description()+"\n"+
		"-- "+strings.ReplaceAll(refusedSQL, "\n", "\n-- ")+";\n")
	assert.Contains(t, text, "-- native (metadata-only)\n"+indexSQL+";\n")
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		if strings.HasPrefix(line, "--") {
			continue
		}
		assert.Equal(t, indexSQL+";", line, "the only bare statement is the executable one")
	}
}

// diff --sql never prints a partitioned index build as runnable SQL. The
// engine builds and attaches each partition's index in turn; the statement
// run by hand would leave the partitions unindexed, or fail on the name of
// the unfinished build it resumes. Both a new build and a resumed one are
// commented out and point the reader at migrate.
func TestPlanTextCommentsOutAPartitionedIndexBuild(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	for _, sql := range []string{
		`CREATE INDEX events_name_idx ON ONLY app.events USING btree (name)`,
		`CREATE INDEX events_at_idx ON ONLY app.events USING btree (at)`,
	} {
		report.Statements = append(report.Statements, plan.Statement{
			SQL:         sql,
			Route:       planner.RouteNative,
			Backend:     router.BackendNative,
			Disposition: router.DispositionExecute,
			ExecSQL:     []string{sql},
			Execution:   planner.ExecutionPartitionedIndexBuild,
			Decisions: []planner.Decision{{
				Operation: "create index",
				Route:     planner.RouteNative,
				Reason:    planner.ReasonMetadataOnly,
			}},
		})
	}

	var out strings.Builder
	require.NoError(t, writePlanText(&out, report))
	text := out.String()
	for _, ps := range report.Statements {
		assert.Contains(t, text, "-- only the engine runs this build, one partition at a time: use pg-sprite migrate --desired or pg-sprite migrate --alter\n"+
			"-- "+ps.SQL+";\n")
	}
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		assert.True(t, line == "" || strings.HasPrefix(line, "--"), "no build is runnable as written: %q", line)
	}
}

// diff --sql never prints a partitioned key build as runnable SQL either.
// Run by hand, the ADD PRIMARY KEY builds every partition's index under
// ACCESS EXCLUSIVE on the whole tree; the engine gives each partition the
// key online and then adds the parent's constraint, which adopts them.
func TestPlanTextCommentsOutAPartitionedKeyBuild(t *testing.T) {
	const sql = `ALTER TABLE app.events ADD CONSTRAINT events_pkey PRIMARY KEY (id, created_at)`
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Statements = []plan.Statement{{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionPartitionedKeyBuild,
		Decisions: []planner.Decision{{
			Operation: "ADD CONSTRAINT events_pkey",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonSaferIdiom,
		}},
	}}

	var out strings.Builder
	require.NoError(t, writePlanText(&out, report))
	text := out.String()
	assert.Contains(t, text, "-- only the engine runs this build, one partition at a time: use pg-sprite migrate --desired or pg-sprite migrate --alter\n"+
		"-- "+sql+";\n")
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		assert.True(t, line == "" || strings.HasPrefix(line, "--"), "no build is runnable as written: %q", line)
	}
}

// diff --sql never prints a partitioned foreign key build as runnable SQL:
// run by hand, the ADD CONSTRAINT validates every partition while it holds
// SHARE ROW EXCLUSIVE on the whole tree. It is commented out and points the
// reader at migrate.
func TestPlanTextCommentsOutAPartitionedForeignKeyBuild(t *testing.T) {
	const sql = `ALTER TABLE app.events ADD CONSTRAINT events_account_fk FOREIGN KEY (account_id) REFERENCES app.accounts(id)`
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Statements = []plan.Statement{{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionPartitionedForeignKeyBuild,
		Decisions: []planner.Decision{{
			Operation: "add foreign key",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonSaferIdiom,
		}},
	}}

	var out strings.Builder
	require.NoError(t, writePlanText(&out, report))
	text := out.String()
	assert.Contains(t, text, "-- only the engine runs this build, one partition at a time while the table keeps taking writes, then a brief ACCESS EXCLUSIVE lock on the referenced table: use pg-sprite migrate --desired or pg-sprite migrate --alter\n"+
		"-- "+sql+";\n")
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		assert.True(t, line == "" || strings.HasPrefix(line, "--"), "no build is runnable as written: %q", line)
	}
}

// diff --sql never prints the online partitioned retype as runnable SQL:
// run by hand, the ALTER COLUMN TYPE rebuilds every partition's index under
// ACCESS EXCLUSIVE on the whole tree. It is commented out and points the
// reader at migrate.
func TestPlanTextCommentsOutAPartitionedRetype(t *testing.T) {
	const sql = `ALTER TABLE app.events ALTER COLUMN note TYPE character varying(20)`
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Statements = []plan.Statement{{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionPartitionedRetype,
		Decisions: []planner.Decision{{
			Operation: "alter column note type",
			Route:     planner.RouteCopyAndSwap,
			Reason:    planner.ReasonTypeRewrite,
		}},
	}}

	var out strings.Builder
	require.NoError(t, writePlanText(&out, report))
	text := out.String()
	assert.Contains(t, text, "-- "+sql+";\n")
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		assert.True(t, line == "" || strings.HasPrefix(line, "--"), "the retype is not runnable as written: %q", line)
	}
	// A line break inside the statement does not end the comment.
	for _, ending := range []string{"\r", "\n", "\r\n"} {
		t.Run(fmt.Sprintf("%q", ending), func(t *testing.T) {
			var out strings.Builder
			require.NoError(t, writeChangeText(&out, plan.Statement{
				SQL:         `ALTER TABLE app.events` + ending + `ALTER COLUMN note TYPE character varying(20)`,
				Disposition: router.DispositionExecute,
				Execution:   planner.ExecutionPartitionedRetype,
			}))
			_, err := statement.ParseDesired(out.String())
			require.ErrorIs(t, err, statement.ErrEmptyDesired)
		})
	}
}

// The proven drop of an unfinished partitioned index build's leftover is
// commented out of the text plan: run as written, the plain DROP INDEX skips
// the proof that no build of the index is still running.
func TestPlanTextCommentsOutAnUnfinishedPartitionedIndexDrop(t *testing.T) {
	const sql = `DROP INDEX app.events_region_ref_key`
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Statements = []plan.Statement{{
		SQL:         sql,
		Kind:        schemadiff.ChangeDropIndex,
		Destructive: true,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionUnfinishedPartitionedIndexDrop,
		Decisions: []planner.Decision{{
			Operation:   "drop index",
			Route:       planner.RouteNative,
			Reason:      planner.ReasonSaferIdiom,
			Destructive: true,
		}},
	}}

	var out strings.Builder
	require.NoError(t, writePlanText(&out, report))
	text := out.String()
	assert.Contains(t, text, "-- only the engine runs this drop, once it has proven no build of the index is still running: use pg-sprite migrate --desired\n"+
		"-- "+sql+";\n")
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		assert.True(t, line == "" || strings.HasPrefix(line, "--"), "no drop is runnable as written: %q", line)
	}
}

// A greenfield index build renders as the metadata-only note the planner
// already gives the CREATE TABLE — never as the safer-idiom warning that
// would tell the reader a table nobody reads yet is about to be locked.
func TestDiffTextGreenfieldIndexRendersMetadataOnly(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "widgets", "16.10"
	report.Disposition = router.DispositionExecute
	missing := false
	report.TableExists = &missing
	sql := `CREATE INDEX "widgets_name_idx" ON "public"."widgets" USING btree ("name")`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Kind:        schemadiff.ChangeCreateIndex,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "create index",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonMetadataOnly,
		}},
		ExecSQL:   []string{sql},
		Execution: planner.ExecutionAutocommit,
	})

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	text := out.String()
	assert.Contains(t, text, "statement 1:\n  "+sql+";\n")
	assert.Contains(t, text, "note[metadata-only]:\n  create index — a brief catalog-only change")
	assert.Contains(t, text, "note:\n  runs as written\n")
	assert.Contains(t, text, "docs:\n  "+onlineDDLReferenceURL+"#metadata-only\n")
	assert.NotContains(t, text, "warning[safer-idiom]")
	assert.NotContains(t, text, "#safer-idiom")
	assert.NotContains(t, text, "safer online sequence")
}

// A converged table renders a single plan entry — no statements, no
// execution pointers.
func TestDiffTextNoChanges(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	assert.Equal(t, `plan:
  public.users (PostgreSQL 16.10) — no changes; the live table matches the desired schema
`, out.String())
}

// An empty plan over a table carrying an invalid index the diff declined to
// drop must not read as converged: the advisory renders as a warning coded
// with its typed kind, the docs entry points at the runbook, and the plan
// line says what the table carries instead of claiming a match.
func TestDiffTextEmptyPlanWithAdvisoryIsNotConverged(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Advisories = []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "users_email_idx_ccnew"},
	}

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	text := out.String()
	assert.True(t, strings.HasPrefix(text, "warning[invalid-index-undeclared]:\n  index \"users_email_idx_ccnew\" is an unfinished concurrent build"),
		"the advisory leads with its typed kind as the rule code: %s", text)
	assert.Contains(t, text, "docs:\n  "+invalidIndexRunbookURL+"\n")
	assert.Contains(t, text, "plan:\n  public.users (PostgreSQL 16.10) — no changes to run; the live table carries 1 unfinished index build the plan leaves alone\n")
	assert.NotContains(t, text, "matches the desired schema")
	assert.NotContains(t, text, "apply:", "nothing to run, so no apply pointer")
}

// partitionsFileAdvisories are what a partitions file's diff reports when
// the parent holds February under another bound than the file's and holds
// March, which the file does not declare.
func partitionsFileAdvisories() []schemadiff.Advisory {
	return []schemadiff.Advisory{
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
}

// partitionsFileReport is the empty plan a partitions file's diff reports
// for the events parent with partitionsFileAdvisories.
func partitionsFileReport() plan.Report {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "events", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Advisories = partitionsFileAdvisories()
	return report
}

// An empty plan for a partitions file whose parent holds partitions the
// file does not match is not converged either: each advisory renders as a
// warning coded with its kind, the plan line counts partition differences
// rather than unfinished index builds, and no invalid-index runbook is
// pointed at.
func TestDiffTextEmptyPlanWithPartitionAdvisories(t *testing.T) {
	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, partitionsFileReport(), diffFraming{}))
	text := out.String()
	assert.True(t, strings.HasPrefix(text, "warning[partition-bound-differs]:\n  partition \"events_2026_02\" (live FOR VALUES FROM"), text)
	assert.Contains(t, text, "warning[partition-undeclared]:\n  partition \"events_2026_03\" (FOR VALUES FROM")
	assert.Contains(t, text, "plan:\n  public.events (PostgreSQL 16.10) — no changes to run; the live table has every partition the file declares and 2 partition differences the plan leaves alone\n")
	assert.NotContains(t, text, "unfinished index build")
	assert.NotContains(t, text, invalidIndexRunbookURL)
}

// The --sql script of that empty plan says the same in comment lines: a
// note that the table has every declared partition and partitions the file
// does not match, then one comment per advisory.
func TestPlanTextCommentsPartitionAdvisories(t *testing.T) {
	var out strings.Builder
	require.NoError(t, writePlanText(&out, partitionsFileReport()))
	assert.Equal(t, "-- no changes to run; the live table has every partition the file declares and partitions the file does not match, which the plan leaves alone\n"+
		`-- partition-bound-differs: partition "events_2026_02" (live FOR VALUES FROM ('2026-02-01') TO ('2026-02-15'); file FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')) `+
		schemadiff.AdvisoryPartitionBoundDiffers.Description()+"\n"+
		`-- partition-undeclared: partition "events_2026_03" (FOR VALUES FROM ('2026-03-01') TO ('2026-04-01')) `+
		schemadiff.AdvisoryPartitionUndeclared.Description()+"\n", out.String())
}

// Only a list made entirely of partition advisories takes the partitions
// wording: an empty list, or one with an invalid-index advisory in it,
// keeps the table wording.
func TestPartitionAdvisories(t *testing.T) {
	assert.True(t, partitionAdvisories(partitionsFileAdvisories()))
	assert.False(t, partitionAdvisories(nil))
	mixed := append(partitionsFileAdvisories(), schemadiff.Advisory{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "events_created_idx_ccnew"})
	assert.False(t, partitionAdvisories(mixed))
}

// A rebuild advisory rides alongside the create it explains: the statement
// renders as usual, and the warning after it says the create completes
// only through the proven-removal path. The plan stays executable — the
// warning changes neither the counts nor the apply pointer.
func TestDiffTextRebuildAdvisoryFollowsStatements(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	sql := `CREATE UNIQUE INDEX "users_email_key" ON "public"."users" USING btree ("email")`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Kind:        schemadiff.ChangeCreateIndex,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "create index",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonSaferIdiom,
		}},
		ExecSQL:   []string{`CREATE UNIQUE INDEX CONCURRENTLY "users_email_key" ON "public"."users" USING btree ("email")`},
		Execution: planner.ExecutionAutocommit,
	})
	report.Advisories = []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexRebuild, Index: "users_email_key"},
	}

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	text := out.String()
	statementAt := strings.Index(text, "statement 1:\n  "+sql+";\n")
	advisoryAt := strings.Index(text, "warning[invalid-index-rebuild]:\n  index \"users_email_key\" is an unfinished concurrent build")
	planAt := strings.Index(text, "plan:\n  public.users (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	require.NotEqual(t, -1, statementAt, text)
	require.NotEqual(t, -1, advisoryAt, text)
	require.NotEqual(t, -1, planAt, text)
	assert.Less(t, statementAt, advisoryAt, "the advisory follows the statements it explains")
	assert.Less(t, advisoryAt, planAt, "the advisory precedes the plan summary")
	assert.Contains(t, text, "docs:\n  "+invalidIndexRunbookURL+"\n")
	assert.Contains(t, text, "apply:", "the plan is still executable")
}

// A column change renders its row-type-change warning after the statement,
// with the docs entry pointing at the guide to what the application sees.
// Beside an invalid-index advisory, one docs entry lists both pages. The
// plan stays executable: the counts and the apply pointer are unchanged.
func TestDiffTextRowTypeChangeAdvisoryPointsAtTheGuide(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	sql := `ALTER TABLE public.users ADD COLUMN note text`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Kind:        schemadiff.ChangeAddColumn,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "ADD COLUMN note",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonMetadataOnly,
		}},
		ExecSQL:   []string{sql},
		Execution: planner.ExecutionAutocommit,
	})
	report.Advisories = []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "note", Change: schemadiff.ColumnAdded}}

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	text := out.String()
	statementAt := strings.Index(text, "statement 1:\n  "+sql+";\n")
	advisoryAt := strings.Index(text, "warning[row-type-change]:\n  column \"note\" is added by the plan")
	planAt := strings.Index(text, "plan:\n  public.users (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	require.NotEqual(t, -1, statementAt, text)
	require.NotEqual(t, -1, advisoryAt, text)
	require.NotEqual(t, -1, planAt, text)
	assert.Less(t, statementAt, advisoryAt, "the advisory follows the statement that changes the column")
	assert.Less(t, advisoryAt, planAt, "the advisory precedes the plan summary")
	assert.Contains(t, text, "docs:\n  "+rowTypeChangeGuideURL+"\n")
	assert.NotContains(t, text, invalidIndexRunbookURL)
	assert.Contains(t, text, "apply:", "the plan is still executable")

	report.Advisories = append([]schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "users_email_idx_ccnew"},
	}, report.Advisories...)
	out.Reset()
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	assert.Contains(t, out.String(), "docs:\n  "+invalidIndexRunbookURL+"\n  "+rowTypeChangeGuideURL+"\n")

	report.Advisories = append(report.Advisories,
		schemadiff.Advisory{Kind: schemadiff.AdvisoryRowTypeChange, Column: "legacy", Change: schemadiff.ColumnDropped})
	out.Reset()
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	assert.Equal(t, 2, strings.Count(out.String(), "warning[row-type-change]:"), "one warning per column")
	assert.Equal(t, 1, strings.Count(out.String(), rowTypeChangeGuideURL), "the guide is linked once however many columns change")
}

// The guide's row-type-change warnings in docs/cli.md are what diff prints
// for an added and a dropped column.
func TestCLIGuideRowTypeChangeWarningsMatchTheRenderer(t *testing.T) {
	raw, err := os.ReadFile("../../docs/cli.md")
	require.NoError(t, err)
	for _, a := range []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryRowTypeChange, Column: "status", Change: schemadiff.ColumnAdded},
		{Kind: schemadiff.AdvisoryRowTypeChange, Column: "note", Change: schemadiff.ColumnDropped},
	} {
		var out strings.Builder
		w := &stickyWriter{out: &out}
		writeAdvisoryDiagnostics(w, []schemadiff.Advisory{a})
		require.NoError(t, w.err)
		assert.True(t, strings.Contains(string(raw), out.String()),
			"docs/cli.md shows the %s warning for column %q as diff prints it:\n%s", a.Change, a.Column, out.String())
	}
}

// The --sql script carries advisories as comment lines only, and an empty
// plan with an advisory does not claim the table matches.
func TestPlanTextCommentsAdvisories(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	exists := true
	report.TableExists = &exists
	report.Advisories = []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "users_email_idx_ccnew"},
	}

	var out strings.Builder
	require.NoError(t, writePlanText(&out, report))
	text := out.String()
	assert.Equal(t, "-- no changes to run; the live table carries an unfinished index build the plan leaves alone\n"+
		"-- invalid-index-undeclared: index \"users_email_idx_ccnew\" "+schemadiff.AdvisoryInvalidIndexUndeclared.Description()+"\n", text)

	sql := `CREATE INDEX "users_email_idx" ON "public"."users" USING btree ("email")`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Kind:        schemadiff.ChangeCreateIndex,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionAutocommit,
		Decisions: []planner.Decision{{
			Operation: "create index",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonMetadataOnly,
		}},
	})
	report.Advisories[0] = schemadiff.Advisory{Kind: schemadiff.AdvisoryInvalidIndexRebuild, Index: "users_email_idx"}
	out.Reset()
	require.NoError(t, writePlanText(&out, report))
	text = out.String()
	assert.True(t, strings.HasSuffix(text, sql+";\n-- invalid-index-rebuild: index \"users_email_idx\" "+schemadiff.AdvisoryInvalidIndexRebuild.Description()+"\n"), text)
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		if strings.HasPrefix(line, "--") {
			continue
		}
		assert.Equal(t, sql+";", line, "the only bare statement is the planned create")
	}
}

// A plan containing a statement this build cannot execute renders the same
// leading error diagnostic as the dry run, counts it refused, and drops the
// apply pointer — there is nothing migrate would run.
func TestDiffTextRefusedStatementDropsApply(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionUnavailable
	exists := true
	report.TableExists = &exists
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "users" ADD COLUMN "joined" timestamptz DEFAULT now()`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionUnavailable,
		Decisions: []planner.Decision{{
			Operation: "add column joined",
			Route:     planner.RouteCopyAndSwap,
			Reason:    planner.ReasonVolatileDefault,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, report, diffFraming{}))
	text := out.String()
	assert.Contains(t, text, "error[backend-unavailable]:\n  refused — needs the copy-and-swap backend")
	assert.Contains(t, text, "1 statement, 0 steps to run, 1 refused\n")
	assert.Contains(t, text, "sql:\n  re-run with --sql")
	assert.NotContains(t, text, "apply:")
	assert.True(t, diffRefused(report))
}

// Desired-state execution rejects --block-writes, so a desired plan's
// copy-and-swap note points offline mode at migrate --alter for its table,
// while the imperative dry run of the same statement, which takes the flag
// itself, names the offline run it took.
func TestDiffTextCopyAndSwapNotePointsOfflineModeAtAlter(t *testing.T) {
	statement := plan.Statement{
		SQL:         `ALTER TABLE "orders" ALTER COLUMN "qty" TYPE bigint`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "alter column type",
			Route:     planner.RouteCopyAndSwap,
			Reason:    planner.ReasonTypeRewrite,
		}},
	}
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }

	desired := plan.NewReport(plan.SourceDiff)
	desired.Schema, desired.Table, desired.ServerVersion = "app", "orders", "16.10"
	desired.Disposition = router.DispositionExecute
	exists := true
	desired.TableExists = &exists
	desired.Statements = append(desired.Statements, statement)
	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, desired, diffFraming{}))
	text := flat(out.String())
	assert.Contains(t, text, "offline mode, which blocks the table's writes until the swap, runs one statement at a time with pg-sprite migrate --alter --block-writes app.orders")
	assert.NotContains(t, text, "--block-writes instead")

	imperative := plan.NewReport(plan.SourceAlter)
	imperative.Schema, imperative.Table, imperative.ServerVersion = "app", "orders", "16.10"
	imperative.Disposition = router.DispositionExecute
	imperative.Statements = append(imperative.Statements, statement)
	out.Reset()
	require.NoError(t, writeDryRunTextWithCopySwapFlags(&out, palette{}, imperative, copySwapRunFlags{blockWrites: "app.orders", freeDisk: 1 << 30}))
	text = flat(out.String())
	assert.Contains(t, text, "offline (--block-writes): every write to app.orders fails with SQLSTATE 55006")
	assert.NotContains(t, text, "migrate --alter --block-writes")
}

// A desired-state dry run ran the route's preflight once against the live
// table, as the run's admission does. A copy-and-swap statement the plan
// leads with says the preflight ran for it; one a statement planned before
// it changes the table for says the run checks it again at execution time,
// against the table that statement leaves. Either way the text names the
// flags the preflight ran under. diff runs no preflight and says so.
func TestDiffTextCopyAndSwapNoteSaysWhichPreflightTheDryRunRan(t *testing.T) {
	retype := plan.Statement{
		SQL:         `ALTER TABLE "app"."orders" ALTER COLUMN "qty" TYPE bigint`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "ALTER COLUMN qty TYPE int8",
			Route:     planner.RouteCopyAndSwap,
			Reason:    planner.ReasonTypeRewrite,
		}},
	}
	addColumn := plan.Statement{
		SQL:         `ALTER TABLE "app"."orders" ADD COLUMN "note" text`,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{`ALTER TABLE "app"."orders" ADD COLUMN "note" text`},
	}
	report := func(statements ...plan.Statement) plan.Report {
		r := plan.NewReport(plan.SourceDiff)
		r.Schema, r.Table, r.ServerVersion = "app", "orders", "16.10"
		r.Disposition = router.DispositionExecute
		exists := true
		r.TableExists = &exists
		r.Statements = statements
		return r
	}
	render := func(r plan.Report, flags *copySwapRunFlags) string {
		var out strings.Builder
		require.NoError(t, writeDiffText(&out, palette{}, r, diffFraming{desired: "schema/orders.sql", preflight: flags}))
		return strings.Join(strings.Fields(out.String()), " ")
	}
	flags := &copySwapRunFlags{freeDisk: 10 << 30, keepOld: true}
	ran := "this dry run ran the route's preflight under this command's flags against the live table — privileges, the table's shape, logical decoding, free disk — as the run does before any planned statement executes, and wrote nothing"
	atRunTime := "the statements planned before this one change the table first, so the run checks this statement's preflight again at execution time, against the table they leave, which this dry run cannot read, and refuses it there with those statements already committed when it fails"

	first := render(report(retype), flags)
	assert.Contains(t, first, ran+"; the run reads it again before this statement executes")
	assert.NotContains(t, first, atRunTime)
	assert.Contains(t, first, "free disk (--free-disk): 10.0 GiB declared, which the preflight found covers the space this run still needs, that ceiling included")
	assert.Contains(t, first, "the old table is kept under its _old name after the swap, for you to drop (--keep-old)")
	// The dry run took the run's flags, so the run is the same command line.
	assert.True(t, strings.HasSuffix(first, "apply: re-run without --dry-run"), first)

	later := render(report(addColumn, retype), flags)
	assert.Contains(t, later, ran+"; "+atRunTime)
	assert.NotContains(t, later, "the run reads it again before this statement executes")
	assert.True(t, strings.HasSuffix(later, "apply: re-run without --dry-run"), later)

	diff := render(report(addColumn, retype), nil)
	assert.Contains(t, diff, "the route's preflight — free disk, logical decoding, triggers, dependent views, publication membership — is not part of this dry run")
	assert.NotContains(t, diff, ran)
	assert.NotContains(t, diff, "copy-and-swap: -")
	assert.Contains(t, diff, "apply: pg-sprite migrate --schema app --desired schema/orders.sql ")
	assert.True(t, strings.HasSuffix(diff, "a copy-and-swap statement also needs --copy-and-swap, which opens the preview route, and --free-disk SIZE, the free space on the table's volume"), diff)
}

// The refusal exit contract keys off the report's disposition, and a
// greenfield plan (missing table) does not refuse — for diff that is the
// normal create-the-table case, unlike the dry run's table-not-found error.
func TestDiffRefusedIgnoresMissingTable(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Disposition = router.DispositionExecute
	missing := false
	report.TableExists = &missing
	assert.False(t, diffRefused(report))

	report.Disposition = router.DispositionRefuse
	assert.True(t, diffRefused(report))
}
