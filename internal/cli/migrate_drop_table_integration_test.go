package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// dropTableFixture starts a server and a fresh schema holding old_widgets,
// the table a pull request deleted the desired file of:
//
//	CREATE TABLE old_widgets (
//	  id bigint PRIMARY KEY,
//	  name text NOT NULL
//	);
//	CREATE INDEX old_widgets_name_idx ON old_widgets (name);
//
// with two rows in it.
func dropTableFixture(t *testing.T) (string, string, *pgxpool.Pool) {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.old_widgets (
		  id bigint PRIMARY KEY,
		  name text NOT NULL
		);
		CREATE INDEX old_widgets_name_idx ON %[1]s.old_widgets (name);
		INSERT INTO %[1]s.old_widgets VALUES (1, 'sprocket'), (2, 'gear');`, schema))
	require.NoError(t, err)
	return url, schema, pool
}

// dropTableCommand parses a migrate --drop-table command line for table,
// with --json unless text is asked for.
func dropTableCommand(t *testing.T, url, table string, args ...string) *MigrateCmd {
	t.Helper()
	root := New("test")
	parser, err := kong.New(root, kong.Vars{"version": "test"})
	require.NoError(t, err)
	argv := []string{"migrate", "--url", url, "--drop-table", table, "--json"}
	_, err = parser.Parse(append(argv, args...))
	require.NoError(t, err)
	return &root.Migrate
}

// previewDropTable runs the dry run and returns its JSON preview and exit
// code.
func previewDropTable(t *testing.T, cmd *MigrateCmd) (migrate.DropTablePreview, int) {
	t.Helper()
	cmd.DryRun = true
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	code, _ := exitStatus(err)
	var p migrate.DropTablePreview
	require.NoError(t, json.Unmarshal([]byte(out.String()), &p), "output: %s, error: %v", out.String(), err)
	return p, code
}

// runDropTable runs the command and returns its JSON verdict, exit code, and
// error.
func runDropTable(t *testing.T, cmd *MigrateCmd) (verdict.Verdict, int, error) {
	t.Helper()
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	code, _ := exitStatus(err)
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v), "output: %s, error: %v", out.String(), err)
	return v, code, err
}

// tableStands reports whether schema.table is still a relation.
func tableStands(t *testing.T, pool *pgxpool.Pool, schema, table string) bool {
	t.Helper()
	var stands bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, schema+"."+table).Scan(&stands))
	return stands
}

// A pull request deletes old_widgets' desired file. The dry run prints what
// the drop removes, the fingerprint to pin, and the command with both
// acknowledgements, and refuses (exit 2) because it carries neither. A run
// without them is refused the same way and drops nothing; a dry run with
// them previews the drop the run makes; the run with them drops the table,
// its index, and its rows.
func TestMigrateDropTableDropsAReviewedTable(t *testing.T) {
	url, schema, pool := dropTableFixture(t)
	table := schema + ".old_widgets"

	reviewed, code := previewDropTable(t, dropTableCommand(t, url, table))
	assert.Equal(t, 2, code, "a dry run without the acknowledgements is refused")
	assert.Equal(t, migrate.DropTableFormatVersion, reviewed.FormatVersion)
	assert.True(t, reviewed.TableExists)
	assert.True(t, reviewed.Destructive)
	assert.Equal(t, "DROP TABLE "+table, reviewed.Statement)
	assert.Equal(t, router.DispositionRefuse, reviewed.Disposition)
	assert.Equal(t, verdict.ReasonDestructiveChange, reviewed.Reason)
	assert.Empty(t, reviewed.Code)
	assert.Equal(t, `table old_widgets
column id: attnum 1: bigint NOT NULL
  with constraint old_widgets_pkey: PRIMARY KEY (id)
column name: attnum 2: text NOT NULL
  with index old_widgets_name_idx: CREATE INDEX old_widgets_name_idx ON `+table+` USING btree (name)
constraint old_widgets_pkey: PRIMARY KEY (id)
index old_widgets_name_idx: CREATE INDEX old_widgets_name_idx ON old_widgets USING btree (name)
`, reviewed.Definition, "the definition lists everything the drop removes")
	require.True(t, strings.HasPrefix(reviewed.Fingerprint, "sha256:"))
	acks := []string{"--expect-fingerprint", reviewed.Fingerprint, "--allow-destructive", table}
	assert.Contains(t, reviewed.Detail, "--expect-fingerprint "+reviewed.Fingerprint+" --allow-destructive "+table)

	t.Run("the text dry run prints the definition and the command to run", func(t *testing.T) {
		cmd := dropTableCommand(t, url, table)
		cmd.JSON, cmd.DryRun = false, true
		var out strings.Builder
		require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
		assert.Contains(t, out.String(), "  column name: attnum 2: text NOT NULL\n")
		assert.Contains(t, out.String(), "fingerprint:\n  "+reviewed.Fingerprint+"\n")
		assert.Contains(t, out.String(), "  pg-sprite migrate --drop-table "+table+" "+strings.Join(acks, " ")+"\n")
	})

	t.Run("a run without the acknowledgements is refused and drops nothing", func(t *testing.T) {
		v, code, err := runDropTable(t, dropTableCommand(t, url, table))
		require.ErrorIs(t, err, verdict.ErrRefused)
		assert.Equal(t, 2, code)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonDestructiveChange, v.Reason)
		assert.Equal(t, table, v.Table)
		assert.True(t, tableStands(t, pool, schema, "old_widgets"))
	})

	t.Run("the acknowledgement needs the pin", func(t *testing.T) {
		root := New("test")
		parser, err := kong.New(root, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = parser.Parse([]string{"migrate", "--url", url, "--drop-table", table, "--allow-destructive", table})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--allow-destructive with --drop-table requires --expect-fingerprint")
	})

	t.Run("an acknowledgement naming another table is a usage error", func(t *testing.T) {
		cmd := dropTableCommand(t, url, table, "--expect-fingerprint", reviewed.Fingerprint, "--allow-destructive", schema+".widgets")
		err := cmd.run(t.Context(), &strings.Builder{})
		require.ErrorIs(t, err, migrate.ErrAllowDestructiveMismatch)
		assert.True(t, tableStands(t, pool, schema, "old_widgets"))
	})

	t.Run("a dry run with the acknowledgements previews the drop", func(t *testing.T) {
		p, code := previewDropTable(t, dropTableCommand(t, url, table, acks...))
		assert.Equal(t, 0, code)
		assert.Equal(t, router.DispositionExecute, p.Disposition)
		assert.Empty(t, p.Reason)
		assert.Equal(t, reviewed.Fingerprint, p.Fingerprint)
		assert.True(t, tableStands(t, pool, schema, "old_widgets"))
	})

	v, code, err := runDropTable(t, dropTableCommand(t, url, table, acks...))
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.True(t, v.AllowedDestructive)
	assert.Equal(t, "DROP TABLE "+table, v.Statement)
	assert.False(t, tableStands(t, pool, schema, "old_widgets"), "the reviewed table is gone")
	assert.False(t, tableStands(t, pool, schema, "old_widgets_name_idx"), "its index went with it")
}

// The table gains a column after the review. The run pinned to the
// reviewed fingerprint reads a different definition and is refused with
// plan-fingerprint-mismatch (exit 2), dropping nothing; the new dry run
// prints the new definition and its own fingerprint.
func TestMigrateDropTableRefusesATableChangedSinceReview(t *testing.T) {
	url, schema, pool := dropTableFixture(t)
	table := schema + ".old_widgets"
	reviewed, _ := previewDropTable(t, dropTableCommand(t, url, table))

	_, err := pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.old_widgets ADD COLUMN weight int`, schema))
	require.NoError(t, err)

	v, code, err := runDropTable(t, dropTableCommand(t, url, table,
		"--expect-fingerprint", reviewed.Fingerprint, "--allow-destructive", table))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonPlanFingerprintMismatch, v.Reason)
	assert.Contains(t, v.Detail, reviewed.Fingerprint)
	assert.True(t, tableStands(t, pool, schema, "old_widgets"), "a refused drop drops nothing")

	again, _ := previewDropTable(t, dropTableCommand(t, url, table))
	assert.NotEqual(t, reviewed.Fingerprint, again.Fingerprint)
	assert.Contains(t, again.Definition, "column weight: attnum 3: integer\n")
}

// A table something else depends on is never dropped: the drop never says
// CASCADE, so PostgreSQL would refuse it. The dry run names the dependents
// under the executor's dropped-table-has-dependents code (exit 2), and the
// run pinned to that very preview fails with the same code and sentinel
// (exit 1), as executor.ExecuteDropTable reports it, dropping nothing. A
// view that reads the table and another table's foreign key are both such
// dependents.
func TestMigrateDropTableRefusesATableWithDependents(t *testing.T) {
	cases := []struct {
		name      string
		dependent string
		names     string
	}{
		{
			name:      "a view reads it",
			dependent: `CREATE VIEW %[1]s.widget_names AS SELECT name FROM %[1]s.old_widgets`,
			names:     "view %[1]s.widget_names",
		},
		{
			name: "another table's foreign key references it",
			dependent: `CREATE TABLE %[1]s.orders (
			  id bigint PRIMARY KEY,
			  widget_id bigint REFERENCES %[1]s.old_widgets (id)
			)`,
			names: "constraint orders_widget_id_fkey on table %[1]s.orders",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, schema, pool := dropTableFixture(t)
			table := schema + ".old_widgets"
			_, err := pool.Exec(t.Context(), fmt.Sprintf(tc.dependent, schema))
			require.NoError(t, err)

			p, code := previewDropTable(t, dropTableCommand(t, url, table))
			assert.Equal(t, 2, code)
			assert.Equal(t, router.DispositionRefuse, p.Disposition)
			assert.Equal(t, executor.CodeDroppedTableHasDependents, p.Code)
			assert.Equal(t, []string{fmt.Sprintf(tc.names, schema)}, p.Dependents)

			v, code, err := runDropTable(t, dropTableCommand(t, url, table,
				"--expect-fingerprint", p.Fingerprint, "--allow-destructive", table))
			require.ErrorIs(t, err, executor.ErrDroppedTableHasDependents)
			assert.Equal(t, 1, code)
			assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
			assert.Equal(t, string(executor.CodeDroppedTableHasDependents), v.Code)
			assert.True(t, tableStands(t, pool, schema, "old_widgets"), "a refused drop drops nothing")
		})
	}
}

// A partitioned table and a partition are refused with the codes the
// executor gives them: dropping the parent would drop its partitions, and
// dropping a partition removes rows its parent holds. Neither is dropped.
// A name no table bears is refused as table-not-found.
func TestMigrateDropTableRefusesWhatItCannotDrop(t *testing.T) {
	url, schema, pool := dropTableFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
		  id bigint NOT NULL,
		  created date NOT NULL
		) PARTITION BY RANGE (created);
		CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
		  FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');`, schema))
	require.NoError(t, err)

	cases := []struct {
		table string
		code  executor.Code
		err   error
	}{
		{"events", executor.CodeDroppedObjectHasDescendants, executor.ErrDroppedObjectHasDescendants},
		{"events_2026", executor.CodeDroppedTableHasParent, executor.ErrDroppedTableHasParent},
		{"no_such_table", executor.CodeTableNotFound, executor.ErrTableNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.table, func(t *testing.T) {
			table := schema + "." + tc.table
			p, code := previewDropTable(t, dropTableCommand(t, url, table))
			assert.Equal(t, 2, code)
			assert.Equal(t, tc.code, p.Code)

			v, code, err := runDropTable(t, dropTableCommand(t, url, table,
				"--expect-fingerprint", "sha256:any", "--allow-destructive", table))
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, 1, code)
			assert.Equal(t, string(tc.code), v.Code)
		})
	}
	assert.True(t, tableStands(t, pool, schema, "events"))
	assert.True(t, tableStands(t, pool, schema, "events_2026"))
}

// A copy-and-swap run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// stopped in verifying leaves a shadow, a write fence, and a checkpoint row
// standing on orders. Dropping orders under it is refused with
// copy-and-swap-run-stopped, in the dry run and in the run with both
// acknowledgements, and orders stands: the drop would strand the stopped
// run's pieces, and the discard is the way out the refusal names.
func TestMigrateDropTableRefusesATableUnderAStoppedCopySwapRun(t *testing.T) {
	url, schema, pool := stoppedOrders(t)
	table := schema + ".orders"

	p, code := previewDropTable(t, dropTableCommand(t, url, table))
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, p.Reason)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, p.Cause)

	cmd := dropTableCommand(t, url, table, "--expect-fingerprint", p.Fingerprint, "--allow-destructive", table)
	var out strings.Builder
	requireStoppedRunRefusal(t, cmd.run(t.Context(), &out), out.String())
	assert.True(t, tableStands(t, pool, schema, "orders"))
}

// After the review, a deploy drops old_widgets and creates it again from
// its schema file with the same definition, then loads rows into it:
//
//	DROP TABLE old_widgets;
//	CREATE TABLE old_widgets (
//	  id bigint PRIMARY KEY,
//	  name text NOT NULL
//	);
//	CREATE INDEX old_widgets_name_idx ON old_widgets (name);
//
// The definition reads the same, but the table is another one: the
// fingerprint covers the table's oid, so the run pinned to the review is
// refused with plan-fingerprint-mismatch (exit 2) and drops nothing.
func TestMigrateDropTableRefusesATableRecreatedSinceReview(t *testing.T) {
	url, schema, pool := dropTableFixture(t)
	table := schema + ".old_widgets"
	reviewed, _ := previewDropTable(t, dropTableCommand(t, url, table))

	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		DROP TABLE %[1]s.old_widgets;
		CREATE TABLE %[1]s.old_widgets (
		  id bigint PRIMARY KEY,
		  name text NOT NULL
		);
		CREATE INDEX old_widgets_name_idx ON %[1]s.old_widgets (name);
		INSERT INTO %[1]s.old_widgets SELECT g, 'live-' || g FROM generate_series(1, 5000) g;`, schema))
	require.NoError(t, err)

	again, _ := previewDropTable(t, dropTableCommand(t, url, table))
	assert.Equal(t, reviewed.Definition, again.Definition, "the recreated table has the reviewed definition")
	var oid uint32
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`, table).Scan(&oid))
	assert.Equal(t, oid, again.OID)
	assert.NotEqual(t, reviewed.OID, again.OID)

	v, code, err := runDropTable(t, dropTableCommand(t, url, table,
		"--expect-fingerprint", reviewed.Fingerprint, "--allow-destructive", table))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonPlanFingerprintMismatch, v.Reason)
	assert.True(t, tableStands(t, pool, schema, "old_widgets"), "a table created after the review is not dropped")
}

// A run that pins the reviewed fingerprint but does not name the table in
// --allow-destructive has not accepted the loss of its rows, so it is
// refused with destructive-change (exit 2) and drops nothing.
func TestMigrateDropTableFingerprintAloneDropsNothing(t *testing.T) {
	url, schema, pool := dropTableFixture(t)
	table := schema + ".old_widgets"
	p, _ := previewDropTable(t, dropTableCommand(t, url, table))

	v, code, err := runDropTable(t, dropTableCommand(t, url, table, "--expect-fingerprint", p.Fingerprint))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonDestructiveChange, v.Reason)
	assert.True(t, tableStands(t, pool, schema, "old_widgets"))
}

// Two schemas each hold an old_widgets with the same definition:
//
//	CREATE TABLE old_widgets (id bigint);
//
// A fingerprint reviewed for one schema's table does not drop the other's:
// the run is refused with plan-fingerprint-mismatch (exit 2) and drops
// nothing.
func TestMigrateDropTableFingerprintBindsTheSchema(t *testing.T) {
	url, schema, pool := dropTableFixture(t)
	other := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		DROP TABLE %[1]s.old_widgets;
		CREATE TABLE %[1]s.old_widgets (id bigint);
		CREATE TABLE %[2]s.old_widgets (id bigint);`, schema, other))
	require.NoError(t, err)
	reviewed, _ := previewDropTable(t, dropTableCommand(t, url, schema+".old_widgets"))

	otherTable := other + ".old_widgets"
	v, code, err := runDropTable(t, dropTableCommand(t, url, otherTable,
		"--expect-fingerprint", reviewed.Fingerprint, "--allow-destructive", otherTable))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonPlanFingerprintMismatch, v.Reason)
	assert.True(t, tableStands(t, pool, other, "old_widgets"))
}
