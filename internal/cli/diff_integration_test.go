package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// newDiffCmd builds a DiffCmd with the flag defaults kong would apply,
// pointing at a desired-state file written for the test.
func newDiffCmd(t *testing.T, url, schema, desiredSQL string) *DiffCmd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "schema.sql")
	require.NoError(t, os.WriteFile(path, []byte(desiredSQL), 0o600))
	return &DiffCmd{
		DBFlags: DBFlags{
			URL:              url,
			LockTimeout:      3 * time.Second,
			StatementTimeout: 30 * time.Second,
		},
		Desired: path,
		Schema:  schema,
	}
}

func TestDiffPrintsOrderedPlanJSON(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.events (id bigint PRIMARY KEY, name varchar(20), legacy int)", schema))
	require.NoError(t, err)

	cmd := newDiffCmd(t, url, schema,
		"CREATE TABLE events (id bigint PRIMARY KEY, name varchar(50) NOT NULL);\n"+
			"CREATE INDEX events_name_idx ON events (name);")
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, plan.FormatVersion, report.FormatVersion)
	assert.Equal(t, plan.SourceDiff, report.Source)
	assert.Equal(t, schema, report.Schema)
	assert.Equal(t, "events", report.Table)
	require.NotNil(t, report.TableExists)
	assert.True(t, *report.TableExists)

	var sqls []string
	var kinds []schemadiff.ChangeKind
	var destructive []bool
	for _, ch := range report.Statements {
		sqls = append(sqls, ch.SQL)
		kinds = append(kinds, ch.Kind)
		destructive = append(destructive, ch.Destructive)
	}
	// Diff-derived SQL is canonicalized through the engine's parser, so both
	// front doors report the same rendering for equivalent statements.
	assert.Equal(t, []string{
		fmt.Sprintf("ALTER TABLE %s.events DROP legacy", schema),
		fmt.Sprintf("ALTER TABLE %s.events ALTER COLUMN name TYPE varchar(50)", schema),
		fmt.Sprintf("ALTER TABLE %s.events ALTER COLUMN name SET NOT NULL", schema),
		fmt.Sprintf("CREATE INDEX events_name_idx ON %s.events USING btree (name)", schema),
	}, sqls)
	assert.Equal(t, []schemadiff.ChangeKind{
		schemadiff.ChangeDropColumn,
		schemadiff.ChangeAlterType,
		schemadiff.ChangeSetNotNull,
		schemadiff.ChangeCreateIndex,
	}, kinds)
	assert.Equal(t, []bool{true, false, false, false}, destructive)

	// Every derived statement is classified and routed: the widen is proven
	// binary-coercible by the live facts, SET NOT NULL and CREATE INDEX
	// carry their safer native sequences, and the whole plan would execute.
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	routes := make([]planner.Route, 0, len(report.Statements))
	for _, ch := range report.Statements {
		routes = append(routes, ch.Route)
		assert.Equal(t, router.BackendNative, ch.Backend, ch.SQL)
		assert.Equal(t, router.DispositionExecute, ch.Disposition, ch.SQL)
		require.NotEmpty(t, ch.Decisions, ch.SQL)
	}
	assert.Equal(t, []planner.Route{
		planner.RouteNative, planner.RouteNative, planner.RouteNative, planner.RouteNative,
	}, routes)
	assert.Equal(t, planner.ReasonBinaryCoercible, report.Statements[1].Decisions[0].Reason,
		"live column types must feed the classifier")
	assert.Equal(t, planner.ReasonSaferIdiom, report.Statements[2].Decisions[0].Reason)
	assert.NotEqual(t, []string{report.Statements[2].SQL}, report.Statements[2].ExecSQL,
		"SET NOT NULL carries its safer native sequence")
	assert.Equal(t, planner.ReasonSaferIdiom, report.Statements[3].Decisions[0].Reason)
	require.Len(t, report.Statements[3].ExecSQL, 1)
	assert.NotEqual(t, report.Statements[3].SQL, report.Statements[3].ExecSQL[0],
		"CREATE INDEX carries its concurrent rewrite")
}

// A desired state that needs a table rewrite routes to the copy-and-swap
// backend, and the routed plan says execution would run it there: no
// native SQL is listed, because the shadow-table engine runs the gated
// statement rather than a native sequence.
func TestDiffRoutesRewriteToCopyAndSwap(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.events (id int PRIMARY KEY)", schema))
	require.NoError(t, err)

	cmd := newDiffCmd(t, url, schema, "CREATE TABLE events (id bigint PRIMARY KEY)")
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out),
		"a plan execution would run exits with the success code")

	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	ch := report.Statements[0]
	assert.Equal(t, planner.RouteCopyAndSwap, ch.Route)
	assert.Equal(t, router.BackendCopyAndSwap, ch.Backend)
	assert.Equal(t, router.DispositionExecute, ch.Disposition)
	assert.Empty(t, ch.ExecSQL, "the copy-and-swap backend lists no native SQL")
	require.Len(t, ch.Decisions, 1)
	assert.Equal(t, planner.ReasonTypeRewrite, ch.Decisions[0].Reason)
}

// diff must never write: the live table is bit-identical before and after.
func TestDiffNeverWrites(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.events (id bigint PRIMARY KEY, legacy int)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.events SELECT g, g FROM generate_series(1, 10) g", schema))
	require.NoError(t, err)

	cmd := newDiffCmd(t, url, schema, "CREATE TABLE events (id bigint PRIMARY KEY, name text)")
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var cols int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM information_schema.columns WHERE table_schema = $1 AND table_name = 'events'`,
		schema).Scan(&cols))
	assert.Equal(t, 2, cols, "diff must not change the live table")
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(),
		fmt.Sprintf("SELECT count(*) FROM %s.events", schema)).Scan(&rows))
	assert.Equal(t, 10, rows, "diff must not touch data")
}

func TestDiffNoChangesEmptyPlan(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.events (id bigint PRIMARY KEY, name text NOT NULL)", schema))
	require.NoError(t, err)

	cmd := newDiffCmd(t, url, schema, "CREATE TABLE events (id bigint PRIMARY KEY, name text NOT NULL)")
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	require.NotNil(t, report.TableExists)
	assert.True(t, *report.TableExists)
	assert.Empty(t, report.Statements)
}

func TestDiffMissingTableEmitsFullDesiredSchema(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	cmd := newDiffCmd(t, url, schema,
		"CREATE TABLE events (id bigint PRIMARY KEY);\nCREATE INDEX events_id_idx ON events (id);")
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	require.NotNil(t, report.TableExists)
	assert.False(t, *report.TableExists)
	var sqls []string
	for _, ch := range report.Statements {
		sqls = append(sqls, ch.SQL)
	}
	assert.Equal(t, []string{
		fmt.Sprintf("CREATE TABLE %s.events (id bigint PRIMARY KEY)", schema),
		fmt.Sprintf("CREATE INDEX events_id_idx ON %s.events USING btree (id)", schema),
	}, sqls)
}

// A greenfield desired file the create path refuses by shape exits with the
// refusal code in every rendering, the JSON report carries the typed
// refusal, and the text report names the create path's own cause — the
// same explanation the executor would give — so the author can tell an
// INHERITS refusal apart from any other unsupported shape. (A file of a
// PARTITION OF alone is a partitions file, which plans the partition's
// online create instead.)
func TestDiffGreenfieldCreateShapeRefusal(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.parent (id int, region text)", schema))
	require.NoError(t, err)
	desired := "CREATE TABLE child () INHERITS (parent);"

	cmd := newDiffCmd(t, url, schema, desired)
	cmd.JSON = true
	var out strings.Builder
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	require.NotNil(t, report.TableExists)
	assert.False(t, *report.TableExists)
	assert.Equal(t, router.DispositionRefuse, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, router.DispositionRefuse, report.Statements[0].Disposition)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, report.Statements[0].Reason)
	assert.Equal(t, executor.CreateShapeInherits, report.Statements[0].Cause,
		"the JSON report names the create path's cause so a consumer renders it without recomputing the check")
	assert.Empty(t, report.Statements[0].ExecSQL)

	text := newDiffCmd(t, url, schema, desired)
	var textOut strings.Builder
	require.ErrorIs(t, text.run(t.Context(), &textOut), verdict.ErrRefused)
	assert.Contains(t, textOut.String(), "the create path refuses this statement: INHERITS")
	assert.NotContains(t, textOut.String(), "the plan creates it")
}

func TestDiffTextPlanIsExecutableSQL(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.events (id bigint PRIMARY KEY, legacy int)", schema))
	require.NoError(t, err)

	cmd := newDiffCmd(t, url, schema, "CREATE TABLE events (id bigint PRIMARY KEY, name text NOT NULL)")
	cmd.SQL = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	// The --sql plan is an executable script: running it converges the table.
	_, err = pool.Exec(t.Context(), out.String())
	require.NoError(t, err, "text plan must be executable SQL: %s", out.String())

	cmd2 := newDiffCmd(t, url, schema, "CREATE TABLE events (id bigint PRIMARY KEY, name text NOT NULL)")
	cmd2.JSON = true
	var out2 strings.Builder
	require.NoError(t, cmd2.run(t.Context(), &out2))
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out2.String()), &report))
	assert.Empty(t, report.Statements, "executing the text plan must converge the table")
}
