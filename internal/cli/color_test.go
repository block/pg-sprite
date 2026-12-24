package cli

import (
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/lint"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// stripSGR removes every ANSI SGR sequence the palette can emit, so the
// parity tests can compare a colored rendering with its plain layout.
func stripSGR(s string) string {
	for _, seq := range []string{ansiError, ansiWarning, ansiNote, ansiHelp, ansiBold, ansiReset} {
		s = strings.ReplaceAll(s, seq, "")
	}
	return s
}

// devNull returns an *os.File that isTerminal reports as a terminal:
// /dev/null is a character device, exactly the mode bit the detection
// checks, so it stands in for a tty in tests.
func devNull(t *testing.T) *os.File {
	t.Helper()
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	return f
}

func TestColorEnabledExplicitModesWin(t *testing.T) {
	// always colors even a non-terminal buffer; never stays plain even on
	// a character device with a color-friendly environment.
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	var buf strings.Builder
	assert.True(t, colorEnabled("always", &buf))
	assert.False(t, colorEnabled("never", devNull(t)))
}

func TestColorAutoDetectsTerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	var buf strings.Builder
	assert.False(t, colorEnabled("auto", &buf), "a buffer is not a terminal")
	assert.True(t, colorEnabled("auto", devNull(t)), "a character device is")
}

func TestColorAutoRespectsNoColor(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	assert.False(t, colorEnabled("auto", devNull(t)))
}

func TestColorAutoRespectsDumbTerm(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	assert.False(t, colorEnabled("auto", devNull(t)))
}

// The colored rendering is the plain rendering with SGR sequences around
// the labels and nothing else: stripping the escape codes must reproduce
// the plain layout byte for byte, so color can never change wrapping,
// indentation, or blank-line placement.
func TestLintTextColorWrapsLabelsOnly(t *testing.T) {
	report, err := lint.Check("ALTER TABLE t DROP COLUMN legacy")
	require.NoError(t, err)

	var plain, colored strings.Builder
	require.NoError(t, writeLintText(&plain, palette{}, "change.sql", report, false))
	require.NoError(t, writeLintText(&colored, palette{enabled: true}, "change.sql", report, false))

	assert.Contains(t, colored.String(), ansiWarning)
	assert.Contains(t, colored.String(), ansiBold)
	assert.Equal(t, plain.String(), stripSGR(colored.String()))
}

// saferIdiomReport builds the substitution fixture the renderer parity
// tests share: one blocking statement the planner replaces with its
// concurrent sequence, exercising the warning, note, docs, and plan labels.
func saferIdiomReport(source plan.Source) plan.Report {
	report := plan.NewReport(source)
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
	return report
}

// The dry-run renderer shares lint's invariant: stripping the escape codes
// from the colored rendering must reproduce the plain layout byte for byte.
func TestDryRunTextColorWrapsLabelsOnly(t *testing.T) {
	report := saferIdiomReport(plan.SourceAlter)

	var plain, colored strings.Builder
	require.NoError(t, writeDryRunText(&plain, palette{}, report))
	require.NoError(t, writeDryRunText(&colored, palette{enabled: true}, report))

	assert.Contains(t, colored.String(), ansiWarning)
	assert.Contains(t, colored.String(), ansiBold)
	assert.Equal(t, plain.String(), stripSGR(colored.String()))
}

// The diff renderer shares lint's invariant: stripping the escape codes
// from the colored rendering must reproduce the plain layout byte for byte.
func TestDiffTextColorWrapsLabelsOnly(t *testing.T) {
	report := saferIdiomReport(plan.SourceDiff)
	exists := true
	report.TableExists = &exists

	var plain, colored strings.Builder
	require.NoError(t, writeDiffText(&plain, palette{}, report, diffFraming{}))
	require.NoError(t, writeDiffText(&colored, palette{enabled: true}, report, diffFraming{}))

	assert.Contains(t, colored.String(), ansiWarning)
	assert.Contains(t, colored.String(), ansiBold)
	assert.Equal(t, plain.String(), stripSGR(colored.String()))
}

// The suggest renderer shares lint's invariant: stripping the escape codes
// from the colored rendering must reproduce the plain layout byte for byte.
func TestSuggestTextColorWrapsLabelsOnly(t *testing.T) {
	report, err := suggest.Advise("CREATE INDEX t_c_idx ON t (c)")
	require.NoError(t, err)

	var plain, colored strings.Builder
	require.NoError(t, writeSuggestText(&plain, palette{}, "change.sql", report))
	require.NoError(t, writeSuggestText(&colored, palette{enabled: true}, "change.sql", report))

	assert.Contains(t, colored.String(), ansiBold)
	assert.Equal(t, plain.String(), stripSGR(colored.String()))
}

// fullVerdict populates every exported field of Verdict at once —
// semantically impossible as a single verdict, which is the point: it
// makes the renderer parity lock structural rather than fixture-vigilant.
// The reflection check fails when a field is added to Verdict without
// setting it here, so a field rendered by only one of the two renderers
// cannot slip past the parity test in a shape no realistic fixture sets.
func fullVerdict(t *testing.T) verdict.Verdict {
	t.Helper()
	v := verdict.Verdict{
		Outcome:                   verdict.OutcomeFailed,
		Reason:                    verdict.ReasonIndexStatement,
		Class:                     verdict.ClassNoOnlineSafetyProblem,
		Owner:                     verdict.OwnerDirectOperator,
		Cause:                     verdict.CauseLockBudget,
		Code:                      "lock-budget-exceeded",
		FailedStep:                2,
		FailedStepSQL:             `ALTER TABLE "t" VALIDATE CONSTRAINT "c"`,
		Attempts:                  3,
		Statement:                 "ALTER TABLE t ADD COLUMN c int",
		Table:                     "public.t",
		Detail:                    "every field populated for the renderer parity lock",
		SaferIdiom:                "DROP INDEX CONCURRENTLY",
		Guidance:                  suggest.GuidanceUniqueIndexThenConstraint,
		DependentViews:            []string{`"public"."v"`},
		DependentPolicies:         []string{`"p" ON "public"."t"`},
		DependentTriggers:         []string{`"tr" ON "public"."t"`},
		DependentRules:            []string{`"r" ON "public"."t"`},
		DependentPublications:     []string{`"pub"`},
		DependentGeneratedColumns: []string{`"public"."t"."g"`},
		PartitionKeyTables:        []string{`"public"."t"`},
		NotNullFromType:           `"public"."positive_qty"`,
		ConstrainedType:           `"public"."positive_qty"`,
		ColumnLimit:               &preflight.ColumnNumbers{Fullest: []preflight.FullTable{{Name: `"public"."t"`, Root: true}}},
		ExecutedSQL:               []string{`ALTER TABLE "t" ADD CONSTRAINT "c" CHECK (x > 0) NOT VALID`},
		SQLState:                  "23514",
		ServerError:               `check constraint "c" of relation "t" is violated by some row`,
		Forced:                    true,
		AllowedDestructive:        true,
		CommentsRemoved:           true,
		BlockingPassthrough:       true,
		WritesBlocked:             true,
		SwapLSN:                   "0/1A2B3C8",
		Verification:              &verdict.Verification{Rows: 1000, Chunks: 2, Settled: 1, Unsettled: 1, Carried: 1},
		RetainedTable:             `"public"."_pgsprite_0000000000000000_old"`,
		SlotLag:                   &verdict.SlotLag{Slot: "pgsprite_x", RetainedBytes: 3 << 20, UnconfirmedBytes: 1 << 20, CeilingBytes: 1 << 20, SuggestedCeilingBytes: 8 << 20, Resumable: true},
		TableCreated:              true,
		AlreadyDetached:           true,
		AttachScans:               &verdict.AttachScans{Table: "skipped", DefaultPartition: "not-skipped"},
		AlreadyNotNull:            true,
		ExtensionSchemas:          []string{"extensions"},
		Abandoned:                 true,
		LockTimeout:               "3s",
		StatementTimeout:          "10m",
		StatisticsRefresh:         &verdict.StatisticsRefresh{Columns: []string{"c"}, Pending: `ANALYZE "t"`},
		IndexUsage:                &verdict.IndexUsage{IdxScans: 7, Unique: true, TrackCounts: true},
		LockHolder:                &verdict.LockHolder{PID: 4123, Table: "public.t", Held: 3 * time.Second},
		RunLockHolders:            []verdict.RunLockHolder{{PID: 4124, ApplicationName: "relay", Mode: verdict.RunLockModeShared}},
		PartitionedIndexFault:     &verdict.PartitionedIndexFault{Build: verdict.PartitionedBuildKey, Index: `"public"."t_uq_p16397"`, Partition: `"public"."t_2026_02"`, Resumable: true},
		PartitionedIndexCancel:    &verdict.PartitionedIndexCancel{Kept: []string{`"public"."t_uq"`}},
		PartitionedIndexLockLost: &verdict.PartitionedIndexLockLost{Remaining: []verdict.PartitionedIndexLeftover{
			{Index: `"public"."t_uq"`, Table: `"public"."t"`, Partitioned: true, Drop: `DROP INDEX "public"."t_uq"`},
		}},
		StandingRun:        &verdict.StandingRun{Shadow: `"public"."_pgsprite_0000000000000000_new"`, Hold: verdict.StandingHoldSlot, Slot: "pgsprite_x", Publication: `"pgsprite_x"`, Phase: "verifying"},
		PartitionedIndexes: []preflight.PartitionedIndex{{Name: `"public"."t_pkey"`, Kind: preflight.PartitionedIndexConstraint, Constraint: `"t_pkey"`}},
		RetypeIndexCopies:  []string{`"public"."pgsprite_retype_0123456789abcdef_p16423"`},
		RefusedStatements: []verdict.RefusedStatement{
			{Statement: 2, Line: 6, Column: 1, Detail: "statement kind not allowed in a desired schema: COMMENT ON TABLE t IS 'x'"},
			{Statement: 3, Line: 8, Column: 3, Detail: "statement kind not allowed in a desired schema: CREATE FUNCTION f() ..."},
		},
		Causes: []verdict.RefusalCause{
			{Cause: "copy-and-swap-triggers", Class: verdict.ClassCapabilityBoundary, Detail: "the table has 1 user trigger (tr)", NextStep: "make this change another way"},
		},
		PartitionDefaultTablespace: `"archive"`,
	}
	rv := reflect.ValueOf(v)
	for i := range rv.NumField() {
		if rv.Type().Field(i).PkgPath != "" {
			continue
		}
		require.False(t, rv.Field(i).IsZero(),
			"Verdict field %s is zero in the all-fields fixture; set it so the renderer parity lock covers it",
			rv.Type().Field(i).Name)
	}
	return v
}

// The styled verdict rendering is pinned to verdict.String twice over: the
// plain rendering must match it byte for byte (plus the trailing newline
// emit always wrote), and stripping the escape codes from the colored
// rendering must reproduce the plain layout — so the two renderings cannot
// drift and color can never change the verdict's shape.
func TestVerdictTextColorWrapsLabelsOnly(t *testing.T) {
	verdicts := []verdict.Verdict{
		{
			Outcome:   verdict.OutcomeExecuted,
			Table:     "public.users",
			Statement: `ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE ("email")`,
			ExecutedSQL: []string{
				`CREATE UNIQUE INDEX CONCURRENTLY "u" ON "users" ("email")`,
				`ALTER TABLE "users" ADD CONSTRAINT "u" UNIQUE USING INDEX "u"`,
			},
		},
		{
			Outcome:    verdict.OutcomeRefused,
			Reason:     verdict.ReasonIndexStatement,
			Statement:  "DROP INDEX i",
			Detail:     "a plain DROP INDEX takes ACCESS EXCLUSIVE on the table; the concurrent drop does not",
			SaferIdiom: "DROP INDEX CONCURRENTLY",
		},
		{
			Outcome:       verdict.OutcomeFailed,
			Code:          "lock-budget-exceeded",
			Statement:     "ALTER TABLE t ADD COLUMN c int",
			Attempts:      3,
			Forced:        true,
			FailedStep:    2,
			FailedStepSQL: `ALTER TABLE "t" VALIDATE CONSTRAINT "c"`,
			ExecutedSQL:   []string{`ALTER TABLE "t" ADD CONSTRAINT "c" CHECK (x > 0) NOT VALID`},
		},
		{Outcome: verdict.Outcome("mystery"), Statement: "SELECT 1"},
		{
			Outcome:   verdict.OutcomeFailed,
			Code:      "slot-lag-exceeded",
			Cause:     verdict.CauseSlotLagWALRetained,
			Statement: "ALTER TABLE t ALTER COLUMN v TYPE bigint",
			Detail:    "stopped: the first line\nthe second line\nthe third line",
		},
		fullVerdict(t),
	}
	for _, v := range verdicts {
		var plain, colored strings.Builder
		require.NoError(t, writeVerdictText(&plain, palette{}, v))
		require.NoError(t, writeVerdictText(&colored, palette{enabled: true}, v))

		assert.Equal(t, v.String()+"\n", plain.String())
		assert.NotEqual(t, plain.String(), colored.String())
		assert.Equal(t, plain.String(), stripSGR(colored.String()))
	}
}

// The machine outputs are contracts: --color=always must not leak escape
// sequences into any of them. The offline commands run at the command
// level with the flag set; the database-backed surfaces (diff --json,
// diff --sql, migrate --dry-run --json) are exercised through the exact
// renderers their commands dispatch to, which take no palette by
// construction — this pins that property against a refactor that threads
// one "for consistency".
func TestMachineOutputsStayPlainUnderColorAlways(t *testing.T) {
	dryRunReport := saferIdiomReport(plan.SourceAlter)
	diffReport := saferIdiomReport(plan.SourceDiff)
	exists := true
	diffReport.TableExists = &exists

	cases := []struct {
		name string
		emit func(out io.Writer) error
	}{
		{"lint --json", func(out io.Writer) error {
			cmd := LintCmd{OutputFlags: OutputFlags{Color: "always"}, JSON: true}
			return cmd.runLint(strings.NewReader("ALTER TABLE t DROP COLUMN legacy"), out)
		}},
		{"suggest --json", func(out io.Writer) error {
			cmd := SuggestCmd{OutputFlags: OutputFlags{Color: "always"}, JSON: true}
			return cmd.runSuggest(strings.NewReader("CREATE INDEX t_c_idx ON t (c)"), out)
		}},
		{"diff --json", func(out io.Writer) error { return writeJSON(out, diffReport) }},
		{"diff --sql", func(out io.Writer) error { return writePlanText(out, diffReport) }},
		{"migrate --dry-run --json", func(out io.Writer) error { return writeJSON(out, dryRunReport) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			require.NoError(t, tc.emit(&out))
			require.NotEmpty(t, out.String())
			assert.NotContains(t, out.String(), "\x1b[")
		})
	}
}

func TestPaletteSeverityStyles(t *testing.T) {
	p := palette{enabled: true}
	assert.Equal(t, ansiError+"error:"+ansiReset, p.severity("error", "error:"))
	assert.Equal(t, ansiWarning+"warning[x]:"+ansiReset, p.severity("warning", "warning[x]:"))
	assert.Equal(t, ansiNote+"note:"+ansiReset, p.severity("note", "note:"))
	assert.Equal(t, ansiHelp+"help:"+ansiReset, p.severity("help", "help:"))
	// An unknown severity is still visible, never invisible.
	assert.Equal(t, ansiBold+"odd:"+ansiReset, p.severity("odd", "odd:"))
	assert.Equal(t, "error:", palette{}.severity("error", "error:"))
}
