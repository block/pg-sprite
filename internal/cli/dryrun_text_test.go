package cli

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// writeDryRunText renders report for a dry run that took no copy-and-swap
// flags.
func writeDryRunText(out io.Writer, pal palette, report plan.Report) error {
	return writeDryRunTextWithCopySwapFlags(out, pal, report, copySwapRunFlags{})
}

// The text rendering is this renderer's own unit test: the layout below is
// the reviewed shape of the human dry-run report, so the substitution case
// is asserted whole.
func TestDryRunTextSaferIdiomSubstitution(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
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
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	assert.Equal(t, `statement 1:
  ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE ("email");

warning[safer-idiom]:
  add unique constraint — holds a blocking lock on the table for the whole
  operation — writes (and for some forms reads) wait until it finishes

note:
  pg-sprite will run a safer online sequence instead:
  1. CREATE UNIQUE INDEX CONCURRENTLY "u" ON "users" ("email");
  2. ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE USING INDEX "u";

note:
  each step commits on its own — not transactionally equivalent, and the
  sequence must not run inside a transaction block

docs:
  `+onlineDDLReferenceURL+`#safer-idiom

plan:
  public.users (PostgreSQL 16.10) — 1 statement, 2 steps to run, 0 refused

dry-run:
  nothing was executed

apply:
  re-run without --dry-run
`, out.String())
}

// A statement whose submitted form is already safe runs as written: the
// classification is a note, no substitution prose, and the plan counts its
// single step.
func TestDryRunTextRunAsWritten(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	sql := `ALTER TABLE "users" ADD COLUMN "note" text`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "add column",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonMetadataOnly,
		}},
		ExecSQL:   []string{sql},
		Execution: planner.ExecutionAutocommit,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "note[metadata-only]:\n  add column — a brief catalog-only change")
	assert.Contains(t, text, "note:\n  runs as written\n")
	assert.Contains(t, text, "docs:\n  "+onlineDDLReferenceURL+"#metadata-only\n")
	assert.Contains(t, text, "plan:\n  public.users (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	assert.Contains(t, text, "apply:\n  re-run without --dry-run\n")
	assert.NotContains(t, text, "safer online sequence")
}

// A plan whose submitted statement's comments were removed opens with a note
// saying so, ahead of the statement it planned.
func TestDryRunTextSaysCommentsWereRemoved(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "t", "16.10"
	report.Disposition = router.DispositionExecute
	report.CommentsRemoved = true
	sql := `ALTER TABLE public.t ADD COLUMN note text`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "add column",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonMetadataOnly,
		}},
		ExecSQL:   []string{sql},
		Execution: planner.ExecutionAutocommit,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	assert.True(t, strings.HasPrefix(out.String(), "note:\n  the submitted statement's comments were removed before it was planned;\n"+
		"  this is the plan, and the fingerprint, of the statement without them\n\n"),
		"got:\n%s", out.String())
	assert.Contains(t, out.String(), "statement 1:\n  ALTER TABLE public.t ADD COLUMN note text;\n")
}

// A CREATE INDEX on a partitioned parent renders as one step that names the
// partition-by-partition build: the statement does not run as written, and
// the note says how an interrupted run continues.
func TestDryRunTextPartitionedIndexBuild(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "events", "16.10"
	report.Disposition = router.DispositionExecute
	sql := `CREATE INDEX "events_created_idx" ON "public"."events" ("created")`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionPartitionedIndexBuild,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	flat := strings.Join(strings.Fields(text), " ")
	assert.Contains(t, flat, "will build the index partition by partition instead of running the statement")
	assert.Contains(t, flat, "an interrupted run is resumed by running the same statement again")
	assert.Contains(t, text, "plan:\n  public.events (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	assert.NotContains(t, text, "runs as written")
}

// A dry run of a key on a partitioned table names the partitioned key build:
// the statement does not run as written, and the note says how an
// interrupted run continues.
func TestDryRunTextPartitionedKeyBuild(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "events", "16.10"
	report.Disposition = router.DispositionExecute
	sql := `ALTER TABLE "public"."events" ADD CONSTRAINT "events_pkey" PRIMARY KEY ("id", "created")`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionPartitionedKeyBuild,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	flat := strings.Join(strings.Fields(text), " ")
	assert.Contains(t, flat, "will add the constraint partition by partition instead of running the statement")
	assert.Contains(t, flat, "an interrupted run is resumed by running the same statement again")
	assert.Contains(t, text, "plan:\n  public.events (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	assert.NotContains(t, text, "runs as written")
}

// A dry run of a foreign key on a partitioned table names the partitioned
// foreign key build: the statement does not run as written, the parent's
// step holds ACCESS EXCLUSIVE on the referenced table, and the note says how
// an interrupted run continues.
func TestDryRunTextPartitionedForeignKeyBuild(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionExecute
	sql := `ALTER TABLE "app"."events" ADD CONSTRAINT "events_account_fk" FOREIGN KEY ("account_id") REFERENCES "app"."accounts" ("id")`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionPartitionedForeignKeyBuild,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	flat := strings.Join(strings.Fields(text), " ")
	assert.Contains(t, flat, "will add the foreign key partition by partition instead of running the statement")
	assert.Contains(t, flat, "holds ACCESS EXCLUSIVE on the referenced table")
	assert.Contains(t, flat, "an interrupted run is resumed by running the same statement again")
	assert.Contains(t, text, "plan:\n  app.events (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	assert.NotContains(t, text, "runs as written")
}

// copySwapRetypeReport is an executable plan that runs one column retype on
// public.users through copy-and-swap.
func copySwapRetypeReport() plan.Report {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "users" ALTER COLUMN "id" TYPE text`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "alter column type",
			Route:     planner.RouteCopyAndSwap,
			Reason:    planner.ReasonTypeRewrite,
		}},
	})
	return report
}

// partitionedRetypeReport is the plan of an ALTER COLUMN TYPE on a
// partitioned table that the run executes as the online partitioned retype:
// the decision keeps its copy-and-swap classification, and the statement
// carries the native route and backend with the partitioned-retype
// execution.
func partitionedRetypeReport() plan.Report {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "events", "16.10"
	report.Disposition = router.DispositionExecute
	sql := `ALTER TABLE "public"."events" ALTER COLUMN "note" TYPE varchar(25)`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{sql},
		Execution:   planner.ExecutionPartitionedRetype,
		Decisions: []planner.Decision{{
			Operation: "alter column type",
			Route:     planner.RouteCopyAndSwap,
			Reason:    planner.ReasonTypeRewrite,
		}},
	})
	return report
}

// A retype the run executes online renders as one step whose note names the
// online retype. The type-rewrite decision says what the statement as
// written would do and that pg-sprite does not run it, rather than state the
// blocking rebuild as what will happen, and there is no copy-and-swap entry.
func TestDryRunTextPartitionedRetype(t *testing.T) {
	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, partitionedRetypeReport()))
	text := out.String()
	flat := strings.Join(strings.Fields(text), " ")
	assert.Contains(t, flat, "note[type-rewrite]: alter column type — run as written, the column's new type rebuilds every partition's index on the column under an exclusive lock that blocks reads and writes; pg-sprite retypes it online instead")
	assert.NotContains(t, flat, "forces a full table rewrite")
	assert.Contains(t, flat, "will retype the column online instead of running the statement")
	assert.Contains(t, flat, "the run checks the table and privilege preflight, the connection the index builds dial, and the shape of each partition's index when it starts, so this plan does not promise them")
	assert.Contains(t, flat, "when the swap's COMMIT or the table's lock is lost, its outcome is unknown, so inspect the column's type and the indexes before running it again")
	assert.Contains(t, text, "plan:\n  public.events (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	assert.NotContains(t, text, "copy-and-swap:")
	assert.NotContains(t, flat, "does not use")
}

// Copy-and-swap's run flags on a retype the run executes online are named as
// unused: the retype fences no writes and builds no shadow table, so an
// operator who passed --block-writes learns that writes continue.
func TestDryRunTextPartitionedRetypeNamesTheCopySwapFlagsItIgnores(t *testing.T) {
	var out strings.Builder
	require.NoError(t, writeDryRunTextWithCopySwapFlags(&out, palette{}, partitionedRetypeReport(), copySwapRunFlags{
		blockWrites: "public.events",
		freeDisk:    5 << 30,
	}))
	flat := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, flat, "note: the online partitioned retype does not use --block-writes, --free-disk, which apply to a copy-and-swap: it builds no shadow table, and writes to the table continue while it builds the index copies")
	assert.NotContains(t, flat, "--keep-old")
}

// A copy-and-swap route the engine carries renders as one step: no literal
// SQL is listed, the notes say what the run does and that this dry run ran
// the route's preflight under its flags, the copy-and-swap entry names how
// the run with those flags runs it — offline under --block-writes, with the
// free disk the preflight checked, the old table kept under --keep-old, and
// a leftover discarded under --restart — and the apply footer is the
// command line without --dry-run, since the dry run took every flag the run
// needs.
func TestDryRunTextCopyAndSwapExecutes(t *testing.T) {
	var out strings.Builder
	require.NoError(t, writeDryRunTextWithCopySwapFlags(&out, palette{}, copySwapRetypeReport(), copySwapRunFlags{
		blockWrites: "public.users",
		freeDisk:    1 << 30,
		keepOld:     true,
		restart:     "public.users",
	}))
	text := out.String()
	flat := strings.Join(strings.Fields(text), " ")
	assert.Contains(t, text, "note[type-rewrite]:\n  alter column type — the column's new type forces a full table rewrite,\n  or a rebuild of every index on the column")
	assert.Contains(t, text, "note:\n  pg-sprite will run it as a copy-and-swap: build a shadow table")
	assert.Contains(t, flat, "this dry run ran the route's preflight under this command's flags", "the note says the route's preflight ran here")
	assert.NotContains(t, flat, "is not part of this dry run")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#type-rewrite\n")
	assert.Contains(t, flat, "copy-and-swap: - offline (--block-writes): every write to public.users fails with SQLSTATE 55006")
	assert.Contains(t, flat, "- free disk (--free-disk): 1.0 GiB declared, which the preflight found covers the space this run still needs")
	assert.Contains(t, flat, "- the old table is kept under its _old name after the swap, for you to drop (--keep-old)")
	assert.Contains(t, flat, "- an earlier run's leftover on public.users, if one stands, is discarded before the run starts over (--restart)")
	assert.NotContains(t, flat, "replication slot", "an offline run holds no slot")
	assert.Contains(t, text, "plan:\n  public.users (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
	assert.Contains(t, text, "apply:\n  re-run without --dry-run\n",
		"the dry run took the run's flags, so the run is this command line without --dry-run")
	assert.NotContains(t, text, "error[")
	assert.NotContains(t, text, "runs as written")
}

// A live copy-and-swap names the replication slot and the WAL the run lets
// it hold before it stops — the --slot-lag-ceiling default when unset —
// counts that ceiling in the space the preflight checked, and drops the
// old table without --keep-old.
func TestDryRunTextCopyAndSwapLive(t *testing.T) {
	var out strings.Builder
	require.NoError(t, writeDryRunTextWithCopySwapFlags(&out, palette{}, copySwapRetypeReport(), copySwapRunFlags{freeDisk: 50 << 30}))
	flat := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, flat, "copy-and-swap: - live: writes to public.users keep flowing and stream through a replication slot, "+
		"and a run that streams stops once the slot holds more than 1.0 GiB of WAL (the --slot-lag-ceiling default)")
	assert.Contains(t, flat, "- free disk (--free-disk): 50.0 GiB declared, which the preflight found covers the space this run still needs, that ceiling included")
	assert.Contains(t, flat, "- the old table is dropped before the run reports done")
	assert.NotContains(t, flat, "--restart")

	out.Reset()
	require.NoError(t, writeDryRunTextWithCopySwapFlags(&out, palette{}, copySwapRetypeReport(), copySwapRunFlags{freeDisk: 50 << 30, slotLagCeiling: 4 << 30}))
	flat = strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, flat, "more than 4.0 GiB of WAL (--slot-lag-ceiling)")
}

// A copy-and-swap route for an operation the engine does not carry yet is
// refused with the backend named, no SQL offered to run, and no apply
// footer.
func TestDryRunTextBackendUnavailable(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionUnavailable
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
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "error[backend-unavailable]:\n  refused — needs the copy-and-swap backend")
	assert.Contains(t, text, "note[volatile-default]:\n  add column joined — a default computed for every row forces a full table")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#backend-unavailable\n")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#volatile-default\n")
	assert.Contains(t, text, "plan:\n  public.users (PostgreSQL 16.10) — 1 statement, 0 steps to run, 1 refused\n")
	assert.NotContains(t, text, "pg-sprite will run")
	assert.NotContains(t, text, "apply:")
}

// A safer-idiom decision without a constructed rewrite is refused with the
// manual path named.
func TestDryRunTextRewriteRequired(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionRewriteRequired
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "users" ADD COLUMN "email" text UNIQUE`,
		Route:       planner.RouteNative,
		Disposition: router.DispositionRewriteRequired,
		Decisions: []planner.Decision{{
			Operation: "add column with inline constraint",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonSaferIdiom,
		}},
		Guidance: suggest.GuidanceAddColumnThenConstraint,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "error[rewrite-required]:\n  refused — blocks as written and no online")
	assert.Contains(t, text, "rewrite the change as separate")
	assert.Contains(t, text, "help[add-column-then-constraint]:\n",
		"the typed guidance renders as a help diagnostic with the code as its rule")
	assert.Contains(t, text, "add the plain column first,",
		"the help body carries the guidance prose (wrapped, so assert its head)")
	assert.Greater(t, strings.Index(text, "help[add-column-then-constraint]:"),
		strings.Index(text, "note[safer-idiom]:"),
		"the manual path trails the finding that explains it — help: after the diagnosis, compiler style")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#rewrite-required\n")
	assert.Contains(t, text, "  "+suggestReportURL+"#add-column-then-constraint\n",
		"guidance links its own per-code doc anchor alongside the diagnostic code anchors")
	assert.NotContains(t, text, "pg-sprite will run")
	assert.NotContains(t, text, "apply:")
}

// A rename is refused under the same rewrite-required code, but the refusal
// text names the application break rather than a blocking lock, and the help
// names the rollout the application can follow plus the override that runs
// the rename as written.
func TestDryRunTextAppBreakingRenameRefused(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionRewriteRequired
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "users" RENAME COLUMN "name" TO "full_name"`,
		Route:       planner.RouteNative,
		Disposition: router.DispositionRewriteRequired,
		Decisions: []planner.Decision{{
			Operation: "rename column",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonAppBreakingRename,
		}},
		Guidance: suggest.GuidanceExpandContractColumn,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "error[rewrite-required]:\n  refused — breaks every running application instance")
	assert.Contains(t, text, "run it as written with --force",
		"the refusal names the override, since the rename itself is a valid change the operator may accept (wrapped, so assert its head)")
	assert.NotContains(t, text, "no online replacement could be constructed",
		"a rename is not a blocking-lock refusal; the text must not say it is")
	assert.Contains(t, text, "help[expand-contract-column]:\n")
	assert.Greater(t, strings.Index(text, "help[expand-contract-column]:"),
		strings.Index(text, "note[app-breaking-rename]:"),
		"the manual path trails the finding that explains it")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#rewrite-required\n")
	assert.Contains(t, text, "  "+suggestReportURL+"#expand-contract-column\n")
	assert.NotContains(t, text, "pg-sprite will run")
	assert.NotContains(t, text, "apply:")
}

// A target-fact refusal carries its typed cause as the rule code, and a
// destructive statement carries the destructive warning alongside it.
func TestDryRunTextRefusalAndDestructive(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "users" DROP COLUMN "email"`,
		Destructive: true,
		Route:       planner.RouteNative,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedPartitionedParent,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{{
			Operation:   "drop column",
			Destructive: true,
			Route:       planner.RouteNative,
			Reason:      planner.ReasonMetadataOnly,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "error[unsupported-partitioned-parent]:\n  refused — the target is a partitioned table")
	assert.Contains(t, text, "note:\n  refusal class: capability-boundary\n",
		"the text renderer names the routing class the JSON report carries")
	assert.NotContains(t, text, "; owner:", "a capability-boundary refusal has no owner to name")
	assert.Contains(t, text, "warning[destructive]:\n  this change discards live data or structure")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#unsupported-partitioned-parent\n")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#destructive\n")
	assert.Contains(t, text, "1 refused\n")
}

// A dropped index or constraint names what keeps its uniqueness, its
// lookups or its rule under the destructive warning, so a reviewer reads
// that the drop lets no duplicate in, leaves queries an index to use, and
// leaves every row checked.
func TestDryRunTextNamesWhatKeepsADroppedIndex(t *testing.T) {
	cases := []struct {
		name                  string
		unique, lookups, rule string
		want                  []string
	}{
		{name: "lookups only", lookups: "posts_user_id_created_at_idx",
			want: []string{"note:\n  posts_user_id_created_at_idx answers the same lookups, and is in place\n  before this drop runs\n"}},
		{name: "uniqueness only", unique: "posts_tenant_slug_key",
			want: []string{"note:\n  posts_tenant_slug_key keeps the same uniqueness, and is in place before\n  this drop runs\n"}},
		{name: "one object keeps both", unique: "posts_slug_key", lookups: "posts_slug_key",
			want: []string{"note:\n  posts_slug_key keeps the same uniqueness and answers the same lookups,\n  and is in place before this drop runs\n"}},
		{name: "mixed-case name prints quoted", lookups: "Posts_Slug_Idx",
			want: []string{"note:\n  \"Posts_Slug_Idx\" answers the same lookups, and is in place before this\n  drop runs\n"}},
		{name: "a renamed rule", rule: "posts_author_fk",
			want: []string{"note:\n  posts_author_fk checks every row against the same rule, and is in place\n  before this drop runs\n"}},
		{name: "two objects", unique: "posts_slug_key", lookups: "posts_slug_idx",
			want: []string{
				"note:\n  posts_slug_key keeps the same uniqueness, and is in place before this\n  drop runs\n",
				"note:\n  posts_slug_idx answers the same lookups, and is in place before this\n  drop runs\n",
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := plan.NewReport(plan.SourceDiff)
			report.Schema, report.Table, report.ServerVersion = "public", "posts", "16.10"
			report.Disposition = router.DispositionExecute
			report.Statements = append(report.Statements, plan.Statement{
				SQL:              `DROP INDEX public.posts_slug_uq`,
				Destructive:      true,
				Route:            planner.RouteNative,
				Disposition:      router.DispositionExecute,
				UniquenessKeptBy: tc.unique,
				LookupsKeptBy:    tc.lookups,
				RuleKeptBy:       tc.rule,
			})

			var out strings.Builder
			require.NoError(t, writeDryRunText(&out, palette{}, report))
			text := out.String()
			assert.Contains(t, text, "warning[destructive]:\n  this change discards live data or structure\n")
			for _, want := range tc.want {
				assert.Contains(t, text, want)
			}
			assert.Equal(t, len(tc.want), strings.Count(text, "is in place"))
		})
	}
}

// A dropped index of a partitioned table has no concurrent form, so the
// refusal names the plain drop it is and the flags that run it, not the
// partitioned-table refusal every other statement gets.
func TestDryRunTextPartitionedIndexDropNamesThePlainDrop(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `DROP INDEX app.events_name_idx`,
		Kind:        schemadiff.ChangeDropIndex,
		Destructive: true,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedPartitionedParent,
		Class:       verdict.ClassByDesign,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, "PostgreSQL has no concurrent drop for an index of a partitioned table; "+
		"the drop is this plain DROP INDEX, which takes ACCESS EXCLUSIVE on the parent, every partition, "+
		"and every partition's index — run it with pg-sprite migrate --alter, --accept-blocking, "+
		"and --allow-destructive naming the table")
	assert.NotContains(t, text, "refused — the target is a partitioned table")

	// A desired plan that discloses the blocking drop names the flags a
	// pinned desired-state run takes it with.
	report.Statements[0].Execution = planner.ExecutionBlockingIndexDrop
	out.Reset()
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text = strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, "every partition's index — a run takes it only with --expect-fingerprint, "+
		"--allow-destructive and --accept-blocking naming the table, and an explicit --statement-timeout longer than --lock-timeout")
}

// A decision taken without live facts carries the conservative-classification
// note so the reader knows introspection could cheapen the plan.
func TestDryRunTextUnverifiedNote(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table = "public", "missing"
	report.Disposition = router.DispositionExecute
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "missing" ALTER COLUMN "c" TYPE text`,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation:  "alter column type",
			Route:      planner.RouteCopyAndSwap,
			Reason:     planner.ReasonTypeRewrite,
			Unverified: true,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	assert.Contains(t, out.String(), "note:\n  the table was not introspected")
}

// Every reason in the planner's closed set renders as prose, not as its
// token: an operator-facing impact line must never fall through to the
// typed value for a reason this build knows.
func TestDryRunTextImpactCoversAllReasons(t *testing.T) {
	for _, r := range planner.Reasons() {
		assert.NotEqual(t, string(r), impactText(r), "reason %s has no prose impact", r)
	}
}

// Every rule code the dry-run renderer can emit has a matching heading in
// the reference doc, so the docs: line lands on an entry rather than the
// top of the page. The set is closed: every planner reason, every verdict
// reason the dry run can carry, and the renderer's own codes.
func TestDryRunCodesHaveDocAnchors(t *testing.T) {
	raw, err := os.ReadFile("../../docs/postgres-online-ddl-reference.md")
	require.NoError(t, err)
	doc := string(raw)

	codes := []string{
		"rewrite-required",
		"backend-unavailable",
		"destructive",
		"table-not-found",
		string(verdict.ReasonUnsupportedStatement),
		string(verdict.ReasonUnsupportedPartitionedParent),
		string(verdict.ReasonDeclarativeForeignKey),
	}
	for _, r := range planner.Reasons() {
		codes = append(codes, string(r))
	}
	for _, c := range codes {
		assert.Contains(t, doc, "### `"+c+"`\n", "code %s has no reference entry", c)
	}
}

// A planner-level refusal renders the same typed token the run path's
// refusal verdict carries — unsupported-statement — and names the refused
// operation, so the two front doors describe one refusal identically.
func TestDryRunTextPlannerRefusalNamesOperation(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "users" SET UNLOGGED`,
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{{
			Operation: "unrecognized operation",
			Route:     planner.RouteRefuse,
			Reason:    planner.ReasonUnsupportedOperation,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "error[unsupported-statement]:\n  refused — the planner knows no safe path for unrecognized operation")
	assert.Contains(t, text, "note:\n  refusal class: capability-boundary\n")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#unsupported-statement\n")
	assert.NotContains(t, text, "error[refuse]")
}

// A refusal because views read the changed column names those views in
// the refusal itself, rather than the generic no-safe-path sentence, and
// the help line says what to do about them.
func TestDryRunTextDependentViewRefusalNamesTheViews(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "users", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.users DROP COLUMN email",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{{
			Operation:      "DROP COLUMN email",
			Destructive:    true,
			Route:          planner.RouteRefuse,
			Reason:         planner.ReasonDependentView,
			DependentViews: []string{`"app"."active_users"`, `"reports"."mail"`},
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, `error[unsupported-statement]: refused — DROP COLUMN email changes a column read by views "app"."active_users", "reports"."mail", and PostgreSQL refuses to retype or drop a column while a view reads it`)
	assert.Contains(t, text, "help: Drop or redefine those views first, then re-plan")
	assert.Contains(t, text, onlineDDLReferenceURL+"#dependent-view")
	assert.NotContains(t, text, "knows no safe path")
}

// A refusal because views read the changed column calls a materialized
// view by its kind, and the help gives the manual path the change takes
// with the views out of the way: for an in-place type change, recreating
// them around it in one transaction, where a materialized view also runs
// its query to fill itself again.
func TestDryRunTextDependentViewRefusalNamesMaterializedViews(t *testing.T) {
	for name, tc := range map[string]struct {
		fix        planner.DependentFix
		readers    []string
		views      []string
		refusal    string
		help       string
		notContain string
	}{
		"a materialized view on an in-place type change": {
			fix:     planner.DependentFixRecreateAroundChange,
			views:   []string{`"app"."mail"`},
			readers: []string{`"app"."mail_top"`, `"app"."mail"`},
			refusal: `ALTER COLUMN email TYPE varchar(100) changes a column read by materialized view "app"."mail", and PostgreSQL refuses`,
			help: "help: This type change runs in place, without rewriting the table. In one transaction, drop those materialized views, run the change, and recreate them. " +
				"Recreating a materialized view runs its query to fill it again while the transaction blocks the table. " +
				`Drop the views in this order: view "app"."mail_top", then materialized view "app"."mail", and recreate them in reverse. ` +
				"A dropped view loses its grants, comment, owner, options such as security_barrier, rules, INSTEAD OF triggers and column defaults, and a materialized view its indexes too, so recreate those with each view",
		},
		"a view and a materialized view on a type change that rewrites the table": {
			fix:        planner.DependentFixExpandContract,
			views:      []string{`"app"."active_users"`, `"app"."mail"`},
			refusal:    `ALTER COLUMN email TYPE varchar(100) changes a column read by view "app"."active_users" and materialized view "app"."mail", and PostgreSQL refuses`,
			help:       "point those views and materialized views at it and switch reads to it, then drop the old column once nothing uses it",
			notContain: "fill it again",
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := plan.NewReport(plan.SourceAlter)
			report.Schema, report.Table, report.ServerVersion = "app", "users", "16.10"
			report.Disposition = router.DispositionRefuse
			report.Statements = append(report.Statements, plan.Statement{
				SQL:         "ALTER TABLE app.users ALTER COLUMN email TYPE varchar(100)",
				Route:       planner.RouteRefuse,
				Disposition: router.DispositionRefuse,
				Reason:      verdict.ReasonUnsupportedStatement,
				Class:       verdict.ClassCapabilityBoundary,
				Decisions: []planner.Decision{{
					Operation:                  "ALTER COLUMN email TYPE varchar(100)",
					Route:                      planner.RouteRefuse,
					Reason:                     planner.ReasonDependentView,
					DependentViews:             tc.views,
					DependentMaterializedViews: []string{`"app"."mail"`},
					DependentViewDropOrder:     tc.readers,
					DependentFix:               tc.fix,
				}},
			})

			var out strings.Builder
			require.NoError(t, writeDryRunText(&out, palette{}, report))
			text := strings.Join(strings.Fields(out.String()), " ")
			assert.Contains(t, text, "error[unsupported-statement]: refused — "+tc.refusal)
			assert.Contains(t, text, tc.help)
			assert.NotContains(t, text, "drop or redefine those")
			if tc.notContain != "" {
				assert.NotContains(t, text, tc.notContain)
			}
		})
	}
}

// A refusal because row-level security policies read the changed column
// names those policies in the refusal itself, and the help line gives
// the manual path for the change: for an in-place type change, recreating
// them in the same transaction, so the table is never left without them.
func TestDryRunTextDependentPolicyRefusalNamesThePolicies(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "documents", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.documents ALTER COLUMN owner_id TYPE text",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{{
			Operation:         "ALTER COLUMN owner_id TYPE text",
			Route:             planner.RouteRefuse,
			Reason:            planner.ReasonDependentPolicy,
			DependentPolicies: []string{`"own_rows" ON "app"."documents"`},
			DependentFix:      planner.DependentFixRecreateAroundChange,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, `error[unsupported-statement]: refused — ALTER COLUMN owner_id TYPE text changes a column read by policy "own_rows" ON "app"."documents", and PostgreSQL refuses to retype or drop a column while a policy reads it`)
	assert.Contains(t, text, "help: This type change runs in place, without rewriting the table. In one transaction, drop those policies, run the change, and recreate them")
	assert.Contains(t, text, onlineDDLReferenceURL+"#dependent-policy")
	assert.NotContains(t, text, "knows no safe path")
	assert.NotContains(t, text, "those views")
}

// A refusal because a trigger, a generated column, or a partition key
// depends on the changed column names those objects in the refusal
// itself, and the help line gives the manual path for each. A second kind
// of dependent that also blocks the change is named in its own help line.
func TestDryRunTextHiddenDependentRefusalsNameTheObjects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision planner.Decision
		refusal  string
		help     string
		anchor   string
	}{
		{
			name: "trigger",
			decision: planner.Decision{
				Operation:         "ALTER COLUMN status TYPE varchar(64)",
				Reason:            planner.ReasonDependentTrigger,
				DependentTriggers: []string{`"audit_status" ON "app"."orders"`},
				DependentFix:      planner.DependentFixRecreateAroundChange,
			},
			refusal: `ALTER COLUMN status TYPE varchar(64) changes a column named by trigger "audit_status" ON "app"."orders", and PostgreSQL refuses to retype or drop a column while a trigger's UPDATE OF list or WHEN condition names it`,
			help:    "help: This type change runs in place, without rewriting the table. In one transaction, drop those triggers, run the change, and recreate them",
			anchor:  "#dependent-trigger",
		},
		{
			name: "rule",
			decision: planner.Decision{
				Kind:           statement.OpDropColumn,
				Operation:      "DROP COLUMN deleted_at",
				Reason:         planner.ReasonDependentRule,
				DependentRules: []string{`"orders_soft_delete" ON "app"."orders"`},
				DependentFix:   planner.DependentFixRewriteDependents,
			},
			refusal: `DROP COLUMN deleted_at changes a column read by rule "orders_soft_delete" ON "app"."orders", and PostgreSQL refuses to retype or drop a column while a rule reads it`,
			help:    "help: Change those rules so they no longer read the column, then re-plan the drop",
			anchor:  "#dependent-rule",
		},
		{
			name: "trigger and generated column",
			decision: planner.Decision{
				Operation:                 "ALTER COLUMN status TYPE varchar(64)",
				Reason:                    planner.ReasonDependentTrigger,
				DependentTriggers:         []string{`"audit_status" ON "app"."orders"`},
				DependentGeneratedColumns: []string{`"app"."orders"."status_upper"`},
				DependentFix:              planner.DependentFixRecreateAroundChange,
			},
			refusal: `ALTER COLUMN status TYPE varchar(64) changes a column named by trigger "audit_status" ON "app"."orders", and PostgreSQL refuses to retype or drop a column while a trigger's UPDATE OF list or WHEN condition names it`,
			help:    `help: The change is also blocked by generated column "app"."orders"."status_upper". ` + planner.GeneratedColumnHelp,
			anchor:  "#dependent-trigger",
		},
		{
			name: "publication",
			decision: planner.Decision{
				Kind:                  statement.OpDropColumn,
				Operation:             "DROP COLUMN amount",
				Reason:                planner.ReasonDependentPublication,
				DependentPublications: []string{`"orders_pub"`},
			},
			refusal: `DROP COLUMN amount changes a column named by publication "orders_pub", and PostgreSQL refuses to retype or drop a column while a publication's column list or row filter names it`,
			help:    "help: " + planner.PublicationHelp(statement.OpDropColumn),
			anchor:  "#dependent-publication",
		},
		{
			name: "generated column",
			decision: planner.Decision{
				Operation:                 "DROP COLUMN amount",
				Reason:                    planner.ReasonDependentGeneratedColumn,
				DependentGeneratedColumns: []string{`"app"."orders"."total_cents"`, `"app"."orders"."total_tax"`},
			},
			refusal: `DROP COLUMN amount changes a column read by generated columns "app"."orders"."total_cents", "app"."orders"."total_tax", and PostgreSQL refuses to retype or drop a column while a generated column reads it, except that PostgreSQL 14 drops the generated column along with a dropped column`,
			help:    "help: " + planner.GeneratedColumnHelp,
			anchor:  "#dependent-generated-column",
		},
		{
			name: "partition key",
			decision: planner.Decision{
				Operation:          "ALTER COLUMN created_at TYPE timestamptz",
				Reason:             planner.ReasonPartitionKey,
				PartitionKeyTables: []string{`"app"."orders"`},
			},
			refusal: `ALTER COLUMN created_at TYPE timestamptz changes a column in the partition key of "app"."orders", and PostgreSQL never retypes or drops a partition key column`,
			help:    "help: " + planner.PartitionKeyHelp,
			anchor:  "#partition-key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := plan.NewReport(plan.SourceAlter)
			report.Schema, report.Table, report.ServerVersion = "app", "orders", "16.10"
			report.Disposition = router.DispositionRefuse
			d := tc.decision
			d.Route = planner.RouteRefuse
			report.Statements = append(report.Statements, plan.Statement{
				SQL:         "ALTER TABLE app.orders " + d.Operation,
				Route:       planner.RouteRefuse,
				Disposition: router.DispositionRefuse,
				Reason:      verdict.ReasonUnsupportedStatement,
				Class:       verdict.ClassCapabilityBoundary,
				Decisions:   []planner.Decision{d},
			})

			var out strings.Builder
			require.NoError(t, writeDryRunText(&out, palette{}, report))
			text := strings.Join(strings.Fields(out.String()), " ")
			assert.Contains(t, text, "error[unsupported-statement]: refused — "+tc.refusal)
			assert.Contains(t, text, tc.help)
			assert.Contains(t, text, onlineDDLReferenceURL+tc.anchor)
			assert.NotContains(t, text, "knows no safe path")
		})
	}
}

// A refusal because a NOT NULL column with no default would leave the
// table's rows holding NULL says so, and the help line gives the two ways
// to add the column, once for a statement that adds two such columns.
func TestDryRunTextNotNullWithoutDefaultRefusalGivesTheManualPath(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "customers", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.customers ADD COLUMN tier text NOT NULL, ADD COLUMN plan text NOT NULL",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{{
			Operation: "ADD COLUMN tier",
			Route:     planner.RouteRefuse,
			Reason:    planner.ReasonNotNullWithoutDefault,
		}, {
			Operation: "ADD COLUMN plan",
			Route:     planner.RouteRefuse,
			Reason:    planner.ReasonNotNullWithoutDefault,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, "error[unsupported-statement]: refused — ADD COLUMN tier adds a NOT NULL column with no default to a table that holds rows, and PostgreSQL refuses it because every existing row would hold NULL")
	assert.Contains(t, text, "note[not-null-without-default]: ADD COLUMN plan — adds a NOT NULL column with no default")
	assert.Equal(t, 1, strings.Count(text, "help: "+planner.NotNullWithoutDefaultHelp))
	assert.Contains(t, text, onlineDDLReferenceURL+"#not-null-without-default")
	assert.NotContains(t, text, "knows no safe path")
}

// A NOT NULL column that takes its NOT NULL from its domain gets help that
// names the domain and says to use its base type, since neither manual
// path of a spelled NOT NULL exists for it; a spelled NOT NULL beside it
// still gets the shared help.
func TestDryRunTextNotNullFromItsDomainNamesTheDomain(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "customers", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.customers ADD COLUMN qty app.positive_qty, ADD COLUMN plan text NOT NULL",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{{
			Operation:       "ADD COLUMN qty",
			Route:           planner.RouteRefuse,
			Reason:          planner.ReasonNotNullWithoutDefault,
			NotNullFromType: "app.positive_qty",
		}, {
			Operation: "ADD COLUMN plan",
			Route:     planner.RouteRefuse,
			Reason:    planner.ReasonNotNullWithoutDefault,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Equal(t, 1, strings.Count(text, "help: "+planner.NotNullFromTypeHelp("app.positive_qty")))
	assert.Equal(t, 1, strings.Count(text, "help: "+planner.NotNullWithoutDefaultHelp))
}

// An added column of a domain with constraints needs a backend this build
// does not carry; the dry run says which domain forces the rewrite and the
// base-type path that avoids it.
func TestDryRunTextConstrainedDomainNamesTheBaseTypePath(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "customers", "16.10"
	report.Disposition = router.DispositionUnavailable
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.customers ADD COLUMN qty app.positive_qty DEFAULT 1",
		Route:       planner.RouteCopyAndSwap,
		Disposition: router.DispositionUnavailable,
		Backend:     router.BackendCopyAndSwap,
		Decisions: []planner.Decision{{
			Operation:       "ADD COLUMN qty",
			Route:           planner.RouteCopyAndSwap,
			Reason:          planner.ReasonTypeRewrite,
			ConstrainedType: "app.positive_qty",
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Equal(t, 1, strings.Count(text, "help: "+planner.ConstrainedTypeHelp("app.positive_qty")))
}

// The refusal sentence explains the first refused operation, the same one
// the run's verdict explains, even when a later operation is refused
// because views read its column; that operation's views still appear in
// its own diagnostic.
func TestDryRunTextRefusalLeadsWithTheFirstRefusedOperation(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "users", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.users DROP COLUMN ref, DROP COLUMN email",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{
			{Operation: "DROP COLUMN ref", Destructive: true, Route: planner.RouteRefuse, Reason: planner.ReasonReplicaIdentity},
			{
				Operation:      "DROP COLUMN email",
				Destructive:    true,
				Route:          planner.RouteRefuse,
				Reason:         planner.ReasonDependentView,
				DependentViews: []string{`"app"."active_users"`},
			},
		},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, "error[unsupported-statement]: refused — the planner knows no safe path for DROP COLUMN ref")
	assert.NotContains(t, text, "refused — DROP COLUMN email changes a column read by")
	assert.Contains(t, text, "DROP COLUMN email — changes a column a view reads")
	assert.Contains(t, text, "help: Drop or redefine those views first, then re-plan")
}

// A refused generated-expression change says why it cannot run, rather
// than the generic no-safe-path sentence, so the reader knows the drift is
// real and what applying it would cost.
func TestDryRunTextGeneratedExpressionRefusal(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "events", "17.6"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `ALTER TABLE "public"."events" ALTER COLUMN "name_upper" SET EXPRESSION AS (lower((name)::text))`,
		Kind:        schemadiff.ChangeSetGeneratedExpression,
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{{
			Operation: "unrecognized operation",
			Route:     planner.RouteRefuse,
			Reason:    planner.ReasonUnsupportedOperation,
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "error[unsupported-statement]:\n  refused — changing a stored generated column's expression recomputes\n  every row under an exclusive lock")
	assert.Contains(t, text, "no online path for it, so this change is shown for review only. SET\n  EXPRESSION needs PostgreSQL 17 or later; before that, the only path is\n  to drop and re-add the column, which also drops its indexes\n")
	assert.NotContains(t, text, "the planner knows no safe path")
}

// On a server older than PostgreSQL 17 the refused generated-expression
// change is printed as the drop and re-add that states it there, never as a
// SET EXPRESSION the server cannot run.
func TestDryRunTextGeneratedExpressionShowsDropAndAddBeforeSeventeen(t *testing.T) {
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Table, report.ServerVersion = "public", "orders", "16.4"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE public.orders ALTER COLUMN total SET EXPRESSION AS ((qty * price) + 1)",
		DropAndAdd:  "ALTER TABLE public.orders DROP total, ADD COLUMN total int GENERATED ALWAYS AS ((qty * price) + 1) STORED",
		Kind:        schemadiff.ChangeSetGeneratedExpression,
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	assert.Contains(t, out.String(), "  ALTER TABLE public.orders DROP total, ADD COLUMN total int GENERATED ALWAYS AS ((qty * price) + 1) STORED;\n")
	assert.NotContains(t, out.String(), "SET EXPRESSION AS")
}

// A refusal that names an owner renders class and owner on one note, so
// the human reading the text sees who the work is handed to; a statement
// the report leaves unclassified renders no class note at all rather than
// a blank one.
func TestDryRunTextRefusalClassAndOwner(t *testing.T) {
	statement := func(class verdict.Class, owner verdict.Owner) plan.Report {
		report := plan.NewReport(plan.SourceAlter)
		report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
		report.Disposition = router.DispositionRefuse
		report.Statements = append(report.Statements, plan.Statement{
			SQL:         `GRANT SELECT ON "users" TO reporting`,
			Route:       planner.RouteRefuse,
			Disposition: router.DispositionRefuse,
			Reason:      verdict.ReasonUnsupportedStatement,
			Class:       class,
			Owner:       owner,
		})
		return report
	}

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, statement(verdict.ClassNoOnlineSafetyProblem, verdict.OwnerProvisioning)))
	assert.Contains(t, out.String(), "note:\n  refusal class: no-online-safety-problem; owner: provisioning\n")

	out.Reset()
	require.NoError(t, writeDryRunText(&out, palette{}, statement("", "")))
	assert.NotContains(t, out.String(), "refusal class")
}

// A missing target table renders its own error diagnostic, keeps the
// apply footer off, and links the table-not-found reference entry: a plan
// classified from zero facts must not read as ready to apply.
func TestDryRunTextMissingTable(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "nosuchtable", "16.10"
	report.Disposition = router.DispositionExecute
	missing := false
	report.TableExists = &missing
	sql := `ALTER TABLE "nosuchtable" ADD COLUMN "z" integer`
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         sql,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "add column",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonMetadataOnly,
		}},
		ExecSQL:   []string{sql},
		Execution: planner.ExecutionAutocommit,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "error[table-not-found]:\n  the target table public.nosuchtable does not exist")
	assert.Contains(t, text, "  "+onlineDDLReferenceURL+"#table-not-found\n")
	assert.Contains(t, text, "dry-run:\n  nothing was executed\n")
	assert.NotContains(t, text, "apply:")
}

// A single-step substitution carries only the transaction-block caveat:
// the multi-step "each step commits on its own" wording would claim a
// sequence that does not exist.
func TestDryRunTextSingleStepSubstitutionNote(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "public", "users", "16.10"
	report.Disposition = router.DispositionExecute
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         `CREATE INDEX "users_email_idx" ON "users" ("email")`,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "create index",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonSaferIdiom,
		}},
		ExecSQL:   []string{`CREATE INDEX CONCURRENTLY "users_email_idx" ON "users" ("email")`},
		Execution: planner.ExecutionAutocommit,
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := out.String()
	assert.Contains(t, text, "note:\n  the substituted statement commits on its own and must not run inside a\n  transaction block\n")
	assert.NotContains(t, text, "each step commits on its own")
}

// The plan summary trims the server_version banner to the bare version:
// the packaging suffix belongs in the JSON report, not the one line that
// must stay scannable.
func TestDryRunTextTrimsServerVersionBanner(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table = "public", "users"
	report.ServerVersion = "16.14 (Debian 16.14-1.pgdg13+1)"
	report.Disposition = router.DispositionExecute

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	assert.Contains(t, out.String(), "public.users (PostgreSQL 16.14) —")
	assert.NotContains(t, out.String(), "Debian")
}

// A refused foreign-key drop says in words why it is not applied
// declaratively and names the one remedy its cause calls for, so the reader
// of the diff knows what to change. A report with no cause, such as one
// decoded from JSON, names every remedy.
func TestDryRunTextDeclarativeForeignKeyRefusalDisclosesUnsupported(t *testing.T) {
	const (
		changed      = "desired-state apply does not drop this foreign key: the file changes it under the same name on a partitioned table, which would leave writes checked against no key until the new one is added, so declare the changed key under a new name"
		columnFirst  = "desired-state apply does not drop this foreign key: the plan changes a column too, so it would drop this key before adding the new one, and writes in between would be checked against no key. Apply the column change on its own first, then the foreign key change"
		undeclarable = "desired-state apply does not drop this foreign key: a desired file cannot declare it, since it references another schema or its own table through a standalone unique index, so to remove it, run the statement with pg-sprite migrate --alter"
	)
	for _, tt := range []struct {
		name  string
		cause verdict.Cause
		want  string
	}{
		{"a key changed under the same name", verdict.CauseChangedForeignKey, changed},
		{"a key a column change drops first", verdict.CauseColumnFirstForeignKey, columnFirst},
		{"a key a desired file cannot declare", verdict.CauseUndeclarableForeignKey, undeclarable},
		{"a refusal with no cause", "", "desired-state apply does not drop this foreign key. " +
			"If the file changes it under the same name on a partitioned table, the drop would leave writes checked against no key until the new one is added, so declare the changed key under a new name; " +
			"if the plan also retypes a column, or drops one beside an added column that may rewrite the table, it would drop this key before adding the new one, so apply the column change on its own first, then the foreign key change; " +
			"if a desired file cannot declare it, since it references another schema or its own table through a standalone unique index, run the statement with pg-sprite migrate --alter to remove it"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := plan.NewReport(plan.SourceDiff)
			report.Schema, report.Table, report.ServerVersion = "public", "orders", "16.10"
			report.Disposition = router.DispositionRefuse
			report.Statements = append(report.Statements, plan.Statement{
				SQL:          "ALTER TABLE public.orders DROP CONSTRAINT orders_user_id_fkey",
				Kind:         schemadiff.ChangeDropForeignKey,
				Route:        planner.RouteNative,
				Disposition:  router.DispositionRefuse,
				Reason:       verdict.ReasonDeclarativeForeignKey,
				Class:        verdict.ClassCapabilityBoundary,
				RefusalCause: tt.cause,
			})

			var out strings.Builder
			require.NoError(t, writeDryRunText(&out, palette{}, report))
			// The renderer wraps prose; compare with whitespace collapsed.
			flat := strings.Join(strings.Fields(out.String()), " ")
			assert.Contains(t, flat, "error[declarative-foreign-key]: refused — "+tt.want)
			if tt.cause != "" {
				assert.NotContains(t, flat, "either the file", "only the remedy the cause calls for is named")
			}
		})
	}
}

// A column add refused at the column limit says why in the refusal
// sentence and in each add's own line, naming the partition that has used
// every number, and every such add of a statement shares one help line with
// that partition's rebuild.
func TestDryRunTextColumnLimitRefusal(t *testing.T) {
	numbers := &preflight.ColumnNumbers{Fullest: []preflight.FullTable{{Name: `"app"."events_1"`, Partition: true}}}
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.events ADD COLUMN kind text, ADD COLUMN note text",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassCapabilityBoundary,
		Decisions: []planner.Decision{
			{Operation: "ADD COLUMN kind", Route: planner.RouteRefuse, Reason: planner.ReasonColumnLimit, ColumnLimit: numbers},
			{Operation: "ADD COLUMN note", Route: planner.RouteRefuse, Reason: planner.ReasonColumnLimit, ColumnLimit: numbers},
		},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, `error[unsupported-statement]: refused — ADD COLUMN kind adds a column to a table whose partition "app"."events_1" has used all 1600 of PostgreSQL's column numbers, and a dropped column keeps its number until the table is rebuilt`)
	assert.Contains(t, text, `note[column-limit]: ADD COLUMN note — adds a column to a table whose partition "app"."events_1" has used all 1600 of PostgreSQL's column numbers; a dropped column keeps its number until the table is rebuilt`)
	assert.Equal(t, 1, strings.Count(text, "help: "+planner.ColumnLimitHelp(numbers)))
	assert.Contains(t, text, `help: Copy partition "app"."events_1" into a new table`)
	assert.Contains(t, text, onlineDDLReferenceURL+"#column-limit")
	assert.NotContains(t, text, "knows no safe path")
}

// A SET TABLESPACE refused because the role holds no CREATE on the
// tablespace carries reason insufficient-privileges, yet its refusal
// sentence is the planner decision's, naming the operation, with the help
// that clears it.
func TestDryRunTextTablespaceCreateDeniedRefusal(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.events SET TABLESPACE archive",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonInsufficientPrivileges,
		Class:       verdict.ClassEnvironmental,
		Decisions: []planner.Decision{
			{Operation: "SET TABLESPACE archive", Route: planner.RouteRefuse, Reason: planner.ReasonTablespaceCreateDenied},
		},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, `error[insufficient-privileges]: refused — SET TABLESPACE archive names a tablespace the connected role holds no CREATE privilege on, and PostgreSQL refuses it`)
	assert.Contains(t, text, "help: "+planner.TablespaceCreateDeniedHelp)
	assert.Contains(t, text, onlineDDLReferenceURL+"#tablespace-create-denied")
}

// A SET TABLESPACE on a partitioned parent naming a tablespace the server
// does not have is refused with its cause, the way to clear it, and the
// reference entry, like the denied grant above.
func TestDryRunTextTablespaceNotFoundRefusal(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "events", "16.10"
	report.Disposition = router.DispositionRefuse
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.events SET TABLESPACE archive",
		Route:       planner.RouteRefuse,
		Disposition: router.DispositionRefuse,
		Reason:      verdict.ReasonUnsupportedStatement,
		Class:       verdict.ClassEnvironmental,
		Decisions: []planner.Decision{
			{Operation: "SET TABLESPACE archive", Route: planner.RouteRefuse, Reason: planner.ReasonTablespaceNotFound},
		},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, `error[unsupported-statement]: refused — SET TABLESPACE archive names a tablespace the server does not have, and PostgreSQL refuses it`)
	assert.Contains(t, text, "help: "+planner.TablespaceNotFoundHelp)
	assert.Contains(t, text, onlineDDLReferenceURL+"#tablespace-not-found")
}

// A change that runs is still warned of when a trigger's function reads
// the column it drops, since PostgreSQL lets the drop break the trigger,
// and a trigger whose function cannot be checked is noted.
func TestDryRunTextWarnsOfATriggerWhoseFunctionReadsTheColumn(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "orders", "16.10"
	report.Disposition = router.DispositionExecute
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.orders DROP COLUMN updated_at",
		Route:       planner.RouteNative,
		Disposition: router.DispositionExecute,
		Destructive: true,
		Decisions: []planner.Decision{{
			Kind:              statement.OpDropColumn,
			Operation:         "DROP COLUMN updated_at",
			Route:             planner.RouteNative,
			Reason:            planner.ReasonMetadataOnly,
			Destructive:       true,
			TriggerReads:      []string{`"set_updated_at" ON "app"."orders" (function "app"."set_updated_at"() line 6)`},
			UncheckedTriggers: []string{`"audit" ON "app"."orders" (function "app"."audit"() runs dynamic SQL)`},
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, `warning: DROP COLUMN updated_at — trigger "set_updated_at" ON "app"."orders" (function "app"."set_updated_at"() line 6) reads the column, and PostgreSQL does not stop the change; change the trigger function first, or the trigger fails on every row it fires on`)
	assert.Contains(t, text, `note: trigger "audit" ON "app"."orders" (function "app"."audit"() runs dynamic SQL) may read the column; check its function before the change`)
}

// A plan that adds a column a publication sends, or creates a table one
// publishes, warns with the publications, the slots that may read them,
// and the order of work on the subscribers.
func TestDryRunTextWarnsOfThePublicationsANewColumnReaches(t *testing.T) {
	publications := []string{`"pub_all"`}
	slots := []string{`"sub_orders"`, `"sub_audit"`}
	for _, tc := range []struct {
		sql  string
		d    planner.Decision
		want string
	}{
		{
			sql: "ALTER TABLE app.orders ADD COLUMN note text",
			d: planner.Decision{
				Kind: statement.OpAddColumn, Operation: "ADD COLUMN note",
				Route: planner.RouteNative, Reason: planner.ReasonMetadataOnly,
				ReplicatingPublications: publications, ReplicationSlots: slots,
			},
			want: `warning: ADD COLUMN note — publication "pub_all" sends this column to logical replication, which pgoutput slots "sub_orders", "sub_audit" may be reading; a subscriber without the column stops at the first change that carries it, halting every table in its subscription; add the column on each subscriber first, then run the change here`,
		},
		{
			sql: "CREATE TABLE app.refunds (id bigint PRIMARY KEY)",
			d: planner.Decision{
				Kind: statement.OpCreateTable, Operation: "CREATE TABLE",
				Route: planner.RouteNative, Reason: planner.ReasonMetadataOnly,
				ReplicatingPublications: publications, ReplicationSlots: slots[:1],
			},
			want: `warning: CREATE TABLE — publication "pub_all" publishes every new table in this schema, which pgoutput slot "sub_orders" may be reading; a subscriber without the table stops at the first change to it, halting every table in its subscription; create the table on each subscriber first, run the change here, then run ALTER SUBSCRIPTION ... REFRESH PUBLICATION on each subscriber`,
		},
	} {
		report := plan.NewReport(plan.SourceAlter)
		report.Schema, report.Table, report.ServerVersion = "app", "orders", "16.10"
		report.Disposition = router.DispositionExecute
		report.Statements = append(report.Statements, plan.Statement{
			SQL: tc.sql, Route: planner.RouteNative, Disposition: router.DispositionExecute,
			Decisions: []planner.Decision{tc.d},
		})
		var out strings.Builder
		require.NoError(t, writeDryRunText(&out, palette{}, report))
		assert.Contains(t, strings.Join(strings.Fields(out.String()), " "), tc.want, tc.sql)
	}
}

// A change that stops a subscription's replication into the table warns
// with the publisher-first fix for the change, and one a later row can
// stall notes the rule to add on the publisher first.
func TestDryRunTextWarnsOfTheSubscriptionsAChangeStops(t *testing.T) {
	report := plan.NewReport(plan.SourceAlter)
	report.Schema, report.Table, report.ServerVersion = "app", "orders", "16.10"
	report.Disposition = router.DispositionExecute
	report.Statements = append(report.Statements, plan.Statement{
		SQL:         "ALTER TABLE app.orders DROP COLUMN note, ADD CONSTRAINT orders_kind_check CHECK (kind <> '')",
		Route:       planner.RouteNative,
		Disposition: router.DispositionExecute,
		Destructive: true,
		Decisions: []planner.Decision{{
			Kind:               statement.OpDropColumn,
			Operation:          "DROP COLUMN note",
			Route:              planner.RouteNative,
			Reason:             planner.ReasonMetadataOnly,
			Destructive:        true,
			StopsSubscriptions: []string{`"sub_orders"`},
		}, {
			Kind:                  statement.OpAddConstraint,
			Operation:             "ADD CONSTRAINT orders_kind_check CHECK",
			Route:                 planner.RouteNative,
			Reason:                planner.ReasonSaferIdiom,
			MayStallSubscriptions: []string{`"sub_orders"`, `"sub_audit"`},
		}},
	})

	var out strings.Builder
	require.NoError(t, writeDryRunText(&out, palette{}, report))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, `warning: DROP COLUMN note — replication into this table from subscription "sub_orders" stops on the first change the publisher sends that the table can no longer take; drop the column on the publisher first, or take it out of the publication, then run the change here`)
	assert.Contains(t, text, `note: ADD CONSTRAINT orders_kind_check CHECK — replication into this table from subscriptions "sub_orders", "sub_audit" stops at the first row the publisher sends that breaks the new rule; add the same rule on the publisher first, so it never sends a row that breaks it`)
}

// A retype whose copy-and-swap run stopped after its swap committed now
// classifies as metadata-only against the swapped-in table, but the run
// resumes the stopped copy-and-swap run instead. The report names the
// resume and the phase, and leaves out the current shape's classification,
// which describes a run that does not happen.
func TestDryRunTextNamesTheResumeOfAStoppedRun(t *testing.T) {
	r := plan.NewReport(plan.SourceAlter)
	r.Schema, r.Table, r.ServerVersion = "public", "orders", "16.10"
	r.Disposition = router.DispositionExecute
	r.Statements = []plan.Statement{{
		SQL:         `ALTER TABLE "orders" ALTER COLUMN "qty" TYPE bigint`,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		Decisions: []planner.Decision{{
			Operation: "ALTER COLUMN qty TYPE bigint",
			Route:     planner.RouteNative,
			Reason:    planner.ReasonMetadataOnly,
		}},
		ExecSQL:   []string{`ALTER TABLE "orders" ALTER COLUMN "qty" TYPE bigint`},
		Execution: planner.ExecutionAutocommit,
	}}
	require.NoError(t, plan.ResumeStoppedRun(&r, plan.Resume{Phase: "cutover", Mode: plan.ResumeOffline}))

	var out strings.Builder
	require.NoError(t, writeDryRunTextWithCopySwapFlags(&out, palette{}, r, copySwapRunFlags{blockWrites: "public.orders"}))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, "pg-sprite will resume the copy-and-swap run of this statement stopped in phase cutover")
	assert.NotContains(t, text, "will run it as a copy-and-swap")
	assert.NotContains(t, text, "metadata-only")
	assert.Contains(t, out.String(), "plan:\n  public.orders (PostgreSQL 16.10) — 1 statement, 1 step to run, 0 refused\n")
}

// A desired-state dry run whose plan starts with the statement of a stopped
// copy-and-swap run,
//
//	ALTER TABLE app.orders ALTER COLUMN qty TYPE bigint
//
// names the resume the run makes, as the imperative report does, in place
// of the copy-and-swap build a fresh run would start.
func TestDesiredDryRunTextNamesTheResumeOfAStoppedRun(t *testing.T) {
	r := plan.NewReport(plan.SourceDiff)
	r.Schema, r.Table = "app", "orders"
	r.Disposition = router.DispositionExecute
	r.Statements = []plan.Statement{{
		SQL:         "ALTER TABLE app.orders ALTER COLUMN qty TYPE bigint",
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
	}}
	require.NoError(t, plan.ResumeStoppedRun(&r, plan.Resume{Phase: "catching_up", Mode: plan.ResumeLive}))
	r.Fingerprint = r.ComputeFingerprint()

	var out strings.Builder
	require.NoError(t, writeDiffText(&out, palette{}, r, diffFraming{desired: "schema/orders.sql", dryRun: true, preflight: &copySwapRunFlags{}}))
	text := strings.Join(strings.Fields(out.String()), " ")
	assert.Contains(t, text, "pg-sprite migrate will resume the copy-and-swap run of this statement stopped in phase catching_up")
	assert.NotContains(t, text, "will run it as a copy-and-swap")
}
