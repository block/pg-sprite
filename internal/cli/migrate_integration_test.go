package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	neturl "net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// newMigrateCmd builds a MigrateCmd with the flag defaults kong would apply.
func newMigrateCmd(url, alter string) *MigrateCmd {
	return &MigrateCmd{
		DBFlags: DBFlags{
			URL: url,
			SessionFlags: SessionFlags{
				LockTimeout:      3 * time.Second,
				StatementTimeout: 30 * time.Second,
			},
		},
		Alter:             alter,
		MaxTableSize:      1 << 30,
		IndexBuildTimeout: time.Minute,
		ValidateTimeout:   time.Minute,
	}
}

// Acceptance (i): an instant-eligible change runs and commits within budget.
func TestMigrateExecutesInstantChange(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema))
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, schema+".t", v.Table)

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'age'`, schema).Scan(&typ))
	assert.Equal(t, "integer", typ)
}

// A plain CREATE INDEX on a partitioned parent runs as the partition-aware
// index build. Every other routed index-building shape on a parent (a
// constraint, a USING INDEX adoption, or the same index when forced) is
// refused before any step runs, and leaf partitions and parent ALTERs that
// do not build indexes behave as they do on any table.
func TestMigratePartitionedTableAwareness(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	t.Run("parent explicit concurrent index builds per partition", func(t *testing.T) {
		schema := createPartitionFixture(t, pool)
		cmd := newMigrateCmd(url, fmt.Sprintf("CREATE INDEX CONCURRENTLY p_v_idx ON %s.p (v)", schema))
		cmd.JSON = true
		var out strings.Builder
		require.NoError(t, cmd.run(t.Context(), &out))
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		var valid int
		require.NoError(t, pool.QueryRow(t.Context(), `
			SELECT count(*) FROM pg_index i
			WHERE i.indrelid IN (to_regclass($1), to_regclass($2)) AND i.indisvalid`,
			schema+".p", schema+".p1").Scan(&valid))
		assert.Equal(t, 2, valid, "the parent index and the partition's index are both valid")
	})

	t.Run("forced parent plain index", func(t *testing.T) {
		schema := createPartitionFixture(t, pool)
		sql := fmt.Sprintf("CREATE INDEX p_v_idx ON %s.p (v)", schema)
		cmd := newMigrateCmd(url, sql)
		cmd.JSON = true
		cmd.Force = schema + ".p"
		var out strings.Builder
		err := cmd.run(t.Context(), &out)
		require.ErrorIs(t, err, verdict.ErrRefused)
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.ReasonUnsupportedPartitionedParent, v.Reason)
		assert.True(t, v.Forced)
	})

	t.Run("parent using index adoption", func(t *testing.T) {
		schema := createPartitionFixture(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX ix_p_id ON %s.p (id)", schema))
		require.NoError(t, err)
		cmd := newMigrateCmd(url,
			fmt.Sprintf("ALTER TABLE %s.p ADD CONSTRAINT p_pk PRIMARY KEY USING INDEX ix_p_id", schema))
		cmd.JSON = true
		var out strings.Builder
		err = cmd.run(t.Context(), &out)
		require.ErrorIs(t, err, verdict.ErrRefused)
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedPartitionedParent, v.Reason)
		var constraints int
		require.NoError(t, pool.QueryRow(t.Context(), `
			SELECT count(*) FROM pg_constraint
			WHERE conrelid = to_regclass($1) AND conname = 'p_pk'`, schema+".p").Scan(&constraints))
		assert.Zero(t, constraints, "refusal must not adopt the index")
	})

	t.Run("leaf index-building changes execute", func(t *testing.T) {
		schema := createPartitionFixture(t, pool)
		for _, sql := range []string{
			fmt.Sprintf("CREATE INDEX CONCURRENTLY p1_v_idx ON %s.p1 (v)", schema),
			fmt.Sprintf("ALTER TABLE %s.p1 ADD CONSTRAINT p1_id_unique UNIQUE (id)", schema),
		} {
			cmd := newMigrateCmd(url, sql)
			cmd.JSON = true
			var out strings.Builder
			require.NoError(t, cmd.run(t.Context(), &out))
			var v verdict.Verdict
			require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		}
	})

	t.Run("parent add column executes", func(t *testing.T) {
		schema := createPartitionFixture(t, pool)
		cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.p ADD COLUMN added int", schema))
		cmd.JSON = true
		var out strings.Builder
		require.NoError(t, cmd.run(t.Context(), &out))

		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		var columns int
		require.NoError(t, pool.QueryRow(t.Context(), `
			SELECT count(*) FROM information_schema.columns
			WHERE table_schema = $1 AND table_name IN ('p', 'p1') AND column_name = 'added'`, schema).Scan(&columns))
		assert.Equal(t, 2, columns)
	})

	t.Run("parent not valid foreign key follows server support", func(t *testing.T) {
		schema := createPartitionFixture(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.ref (id int PRIMARY KEY)", schema))
		require.NoError(t, err)
		cmd := newMigrateCmd(url, fmt.Sprintf(
			"ALTER TABLE %s.p ADD CONSTRAINT p_ref_fk FOREIGN KEY (id) REFERENCES %s.ref(id) NOT VALID", schema, schema))
		cmd.JSON = true
		var out strings.Builder
		err = cmd.run(t.Context(), &out)
		major, majorErr := dbconn.ServerMajor(t.Context(), pool)
		require.NoError(t, majorErr)
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		if major < 18 {
			require.ErrorIs(t, err, verdict.ErrRefused)
			assert.Equal(t, verdict.ReasonUnsupportedPartitionedParent, v.Reason)
		} else {
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		}
	})
}

func createPartitionFixture(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.p (id int, v text) PARTITION BY RANGE (id)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.p1 PARTITION OF %s.p FOR VALUES FROM (0) TO (100)", schema, schema))
	require.NoError(t, err)
	return schema
}

// ALTER TABLE ... RENAME COLUMN parses as a RenameStmt, not an
// AlterTableStmt, but is a table-targeted change the front door routes
// through rather than refusing as unsupported. It is then refused on its
// own merits — a rename breaks every application instance still using the
// old name the moment it commits — with the rollout the application can
// follow named in the verdict, and runs as written only when --force names
// the table.
func TestMigrateRenameColumnRefusedUnlessForced(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, a int)", schema))
	require.NoError(t, err)

	columnCount := func(column string) int {
		var n int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = $2`, schema, column).Scan(&n))
		return n
	}

	t.Run("refused without the override", func(t *testing.T) {
		cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t RENAME COLUMN a TO b", schema))
		cmd.JSON = true
		var out strings.Builder
		err := cmd.run(t.Context(), &out)
		require.ErrorIs(t, err, verdict.ErrRefused)

		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonRewriteRequired, v.Reason)
		assert.Equal(t, suggest.GuidanceExpandContractColumn, v.Guidance)
		assert.Equal(t, 1, columnCount("a"), "the refused rename must not touch the schema")
		assert.Zero(t, columnCount("b"))
	})

	t.Run("runs as written when --force names the table", func(t *testing.T) {
		cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t RENAME COLUMN a TO b", schema))
		cmd.JSON = true
		cmd.Force = schema + ".t"
		var out strings.Builder
		require.NoError(t, cmd.run(t.Context(), &out))

		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		assert.True(t, v.Forced, "the verdict must record the override")
		assert.Zero(t, columnCount("a"))
		assert.Equal(t, 1, columnCount("b"), "the rename must have committed")
	})
}

// A type rewrite routes to the copy-and-swap backend and runs end to end
// from this front door: the shadow table takes the new type, every row is
// carried, the retained source is dropped, and the one verdict says so.
// --block-writes keeps the run to the write fence, so the test server needs no
// logical decoding.
func TestMigrateRunsTypeRewriteViaCopyAndSwap(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id int PRIMARY KEY,
			v  text
		)`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, repeat('x', 100) FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN id TYPE bigint", schema))
	cmd.CopyAndSwap = true
	cmd.FreeDisk = byteSize(testutil.UnlimitedDisk)
	cmd.BlockWrites = schema + ".t"
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
	assert.Equal(t, schema+".t", v.Table)
	assert.False(t, v.Forced, "the copy-and-swap route is the planned path, not an override")
	assert.True(t, v.WritesBlocked, "the JSON verdict says the table was offline for writes while the run held it")

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'id'`, schema).Scan(&typ))
	assert.Equal(t, "bigint", typ, "the swapped-in table carries the new type")
	var count int
	require.NoError(t, pool.QueryRow(t.Context(),
		fmt.Sprintf("SELECT count(*) FROM %s.t", schema)).Scan(&count))
	assert.Equal(t, 1000, count, "every row is carried across the swap")
	var retained int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND c.relname LIKE '%\_old'`, schema).Scan(&retained))
	assert.Equal(t, 0, retained, "without --keep-old the retained source is dropped")
}

// With --keep-old the text verdict names the retained source exactly,
// quoted and schema-qualified, and the DROP TABLE that ends the rollback
// window, so the operator can drop it later without searching pg_class.
func TestMigrateKeepOldNamesTheRetainedTable(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id int PRIMARY KEY,
			v  text
		)`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, repeat('x', 100) FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN id TYPE bigint", schema))
	cmd.CopyAndSwap = true
	cmd.FreeDisk = byteSize(testutil.UnlimitedDisk)
	cmd.BlockWrites = schema + ".t"
	cmd.KeepOld = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	retained := pgx.Identifier{schema, schemachange.OldName(schema, "t")}.Sanitize()
	assert.Contains(t, out.String(), "the retained source is kept as "+retained+"; DROP TABLE "+retained+" removes it")
	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, retained).Scan(&exists))
	assert.True(t, exists, "the named table is the retained source")
}

// Without --copy-and-swap the route stays closed: a statement the planner
// routes to it is refused with the refusal exit code before the route's
// preflight reads the table, and the verdict names the opt-in's own cause
// so an operator or orchestrator can tell "not enabled" from "the table
// cannot take the route". The other policy flags are set here to show
// they open nothing on their own. Nothing about the table changes.
func TestMigrateCopyAndSwapIsClosedWithoutTheFlag(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id int PRIMARY KEY,
			v  text
		)`, schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN id TYPE bigint", schema))
	cmd.FreeDisk = byteSize(testutil.UnlimitedDisk)
	cmd.BlockWrites = schema + ".t"
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, v.Cause)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.False(t, v.WritesBlocked, "the closed route never put the fence on")

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'id'`, schema).Scan(&typ))
	assert.Equal(t, "integer", typ, "the refused change must not touch the schema")
	var shadows int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND c.relkind = 'r' AND c.relname <> 't'`, schema).Scan(&shadows))
	assert.Equal(t, 0, shadows, "no shadow table was built")
}

// Without --free-disk a copy-and-swap route is refused by its preflight
// before any session of the route opens: the verdict carries the route's
// own cause and nothing about the table changes.
func TestMigrateCopyAndSwapRefusesWithoutFreeDisk(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN id TYPE bigint", schema))
	cmd.CopyAndSwap = true
	cmd.BlockWrites = schema + ".t"
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseDiskHeadroom), v.Cause)

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'id'`, schema).Scan(&typ))
	assert.Equal(t, "integer", typ, "the refused change must not touch the schema")
}

// A copy-and-swap-routed operation the engine does not carry yet is
// refused up front — the planner classifies the volatile default as
// copy-and-swap before anything runs and the router finds no backend for
// it, so no attempt ever holds ACCESS EXCLUSIVE doing rewrite work.
func TestMigrateRefusesVolatileDefaultAsUnavailable(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, repeat('x', 100) FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf(
		"ALTER TABLE %s.t ADD COLUMN joined timestamptz DEFAULT clock_timestamp()", schema))
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonBackendUnavailable, v.Reason)
	assert.Equal(t, schema+".t", v.Table)

	var n int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'joined'`, schema).Scan(&n))
	assert.Equal(t, 0, n, "the refused change must not touch the schema")
	var count int
	require.NoError(t, pool.QueryRow(t.Context(),
		fmt.Sprintf("SELECT count(*) FROM %s.t", schema)).Scan(&count))
	assert.Equal(t, 1000, count, "the refused change must not touch the data")
}

// A blind attempt that cannot get its lock is cancelled by the lock budget
// and refused with the typed cause — the Phase 1 refusal contract, now
// reached through the routed execute path.
func TestMigrateRefusesOnLockBudgetContention(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)

	// An open transaction holding SHARE on the table, as a CREATE INDEX
	// does, makes the ALTER's ACCESS EXCLUSIVE unobtainable until rollback.
	// The step does not wait out a lock that strong, so it goes straight to
	// requesting its own.
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() {
		if err := tx.Rollback(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("rollback lock-holding transaction: %v", err)
		}
	}()
	_, err = tx.Exec(t.Context(), fmt.Sprintf("LOCK TABLE %s.t IN SHARE MODE", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema))
	cmd.LockTimeout = 100 * time.Millisecond
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonBudgetExceeded, v.Reason)
	assert.Equal(t, verdict.CauseLockBudget, v.Cause)
}

// The engine substitutes the planner's safer sequence by default: a direct
// SET NOT NULL runs as the NOT VALID + VALIDATE + SET NOT NULL + DROP
// scaffold sequence, the verdict reports what actually ran, and no scaffold
// constraint is left behind.
func TestMigrateSubstitutesSetNotNullSequence(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, 'v' FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema))
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Len(t, v.ExecutedSQL, 4, "the four-step SET NOT NULL sequence must be reported")

	var notNull bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT attnotnull FROM pg_attribute
		 WHERE attrelid = ($1 || '.t')::regclass AND attname = 'v'`, schema).Scan(&notNull))
	assert.True(t, notNull, "the column must be NOT NULL")
	var scaffolds int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_constraint con
		   JOIN pg_class c ON c.oid = con.conrelid
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = $1 AND c.relname = 't' AND con.contype = 'c'`, schema).Scan(&scaffolds))
	assert.Zero(t, scaffolds, "the scaffold CHECK constraint must be dropped")
}

// A substituted sequence that fails mid-way emits a failed verdict whose
// typed fields — the stable executor code, the failed step, and the
// committed prefix — let automation distinguish "nothing happened" from
// "partial state left behind" without parsing stderr prose. The run still
// returns an operational error, not a refusal.
func TestMigrateFailedSequenceEmitsFailedVerdict(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)
	// The NULL row makes the sequence's VALIDATE CONSTRAINT step fail after
	// the scaffold CHECK ... NOT VALID step has already committed.
	_, err = pool.Exec(t.Context(), fmt.Sprintf("INSERT INTO %s.t VALUES (1, NULL)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema))
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.Error(t, err, "an execution failure is an operational error")
	require.NotErrorIs(t, err, verdict.ErrRefused, "a failure is not a refusal")

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeDataFault), v.Code, "the null row fails the validation on every rerun")
	assert.Equal(t, 2, v.FailedStep, "the VALIDATE CONSTRAINT step is the second of the four")
	assert.Len(t, v.ExecutedSQL, 1, "exactly the scaffold step committed before the failure")
	assert.False(t, v.Forced)
	// The detail names the step, not the error that failed it, so the
	// error line keeps the whole error.
	_, pointed := errors.AsType[*printedFailureError](err)
	assert.False(t, pointed, "the verdict's detail does not hold the error")
	stderr, code := entryPointStderr(err)
	assert.Equal(t, exitFailed, code)
	assert.Contains(t, stderr, err.Error())

	// The verdict's committed prefix must describe real state: the scaffold
	// CHECK constraint survives the failed run.
	var scaffolds int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_constraint con
		   JOIN pg_class c ON c.oid = con.conrelid
		   JOIN pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = $1 AND c.relname = 't' AND con.contype = 'c'`, schema).Scan(&scaffolds))
	assert.Equal(t, 1, scaffolds, "the committed scaffold constraint must remain, per the partial-failure contract")
}

// A blocking CREATE INDEX is substituted with its concurrent build and
// driven to a verified valid index.
func TestMigrateSubstitutesBlockingCreateIndex(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, c int)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("CREATE INDEX t_c_idx ON %s.t (c)", schema))
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	require.Len(t, v.ExecutedSQL, 1, "the substituted concurrent build must be reported")

	var valid bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT i.indisvalid FROM pg_index i
		 WHERE i.indexrelid = ($1 || '.t_c_idx')::regclass`, schema).Scan(&valid))
	assert.True(t, valid, "the index must be built and valid")
}

// A submitted CREATE INDEX CONCURRENTLY is already the online idiom: the
// engine drives it directly, with no substitution to report.
func TestMigrateRunsSubmittedConcurrentIndexBuild(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, c int)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("CREATE INDEX CONCURRENTLY t_cic_idx ON %s.t (c)", schema))
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Empty(t, v.ExecutedSQL, "no substitution happened, so none is reported")

	var valid bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT i.indisvalid FROM pg_index i
		 WHERE i.indexrelid = ($1 || '.t_cic_idx')::regclass`, schema).Scan(&valid))
	assert.True(t, valid, "the index must be built and valid")
}

// A safer-idiom decision without a constructible rewrite (an inline
// constraint on ADD COLUMN) is refused as rewrite-required — running the
// submitted form would falsify the plan's own reason.
func TestMigrateRefusesInlineConstraintAsRewriteRequired(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN e int UNIQUE", schema))
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonRewriteRequired, v.Reason)

	var n int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'e'`, schema).Scan(&n))
	assert.Zero(t, n, "the refused change must not execute")
}

// R3: an unqualified statement is resolved once against the session's
// search_path and re-emitted qualified, so the substituted concurrent index
// build — which the executor refuses to run against an unqualified name —
// succeeds, and the verdict names the resolved relation.
func TestMigrateResolvesUnqualifiedTableViaSearchPath(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, c int)", schema))
	require.NoError(t, err)

	// The command's sessions resolve the bare name through search_path.
	u, err := neturl.Parse(url)
	require.NoError(t, err)
	q := u.Query()
	q.Set("options", "-csearch_path="+schema)
	u.RawQuery = q.Encode()
	cmd := newMigrateCmd(u.String(), "CREATE INDEX t_c_idx ON t (c)")
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, schema+".t", v.Table, "the verdict must carry the resolved qualified name")
	require.Len(t, v.ExecutedSQL, 1)
	assert.Contains(t, v.ExecutedSQL[0], schema+".t", "the executed SQL must be schema-qualified")

	var valid bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT i.indisvalid FROM pg_index i
		 WHERE i.indexrelid = ($1 || '.t_c_idx')::regclass`, schema).Scan(&valid))
	assert.True(t, valid, "the index must be built and valid")
}

// An unqualified name that resolves nowhere on the session search_path is an
// operational error before anything is classified or executed.
func TestMigrateUnresolvableTableIsAnError(t *testing.T) {
	url := testutil.StartPostgres(t)
	cmd := newMigrateCmd(url, "ALTER TABLE nowhere_to_be_found ADD COLUMN c int")
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, preflight.ErrTableNotFound)
	assert.Empty(t, out.String(), "no verdict is printed for an operational error")
}

// --force with the exact qualified-table acknowledgement runs the submitted
// form as-is: no substitution happens, the verdict records the override, and
// the change commits.
func TestMigrateForceRunsSubmittedFormOverSubstitution(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, 'v' FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema))
	cmd.Force = schema + ".t"
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.Forced, "the verdict must record the override")
	assert.Empty(t, v.ExecutedSQL, "the submitted form ran as-is; no substitution to report")

	var notNull bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT attnotnull FROM pg_attribute
		 WHERE attrelid = ($1 || '.t')::regclass AND attname = 'v'`, schema).Scan(&notNull))
	assert.True(t, notNull, "the forced change must have committed")
}

// --force also overrides the copy-and-swap route: the rewrite-carrying type
// change runs natively as a blind bounded attempt instead of through the
// shadow table, and commits on a small table.
func TestMigrateForceRunsTypeRewriteNatively(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN id TYPE bigint", schema))
	cmd.Force = schema + ".t"
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.Forced)

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'id'`, schema).Scan(&typ))
	assert.Equal(t, "bigint", typ, "the forced rewrite must have committed")
}

// A --force acknowledgement that does not name the resolved target table is
// a usage error: nothing executes.
func TestMigrateForceAckMismatchExecutesNothing(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema))
	cmd.Force = "wrong.table"
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.Error(t, err)
	require.NotErrorIs(t, err, verdict.ErrRefused, "an acknowledgement mismatch is a usage error, not a refusal")
	assert.Empty(t, out.String(), "no verdict is printed")

	var notNull bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT attnotnull FROM pg_attribute
		 WHERE attrelid = ($1 || '.t')::regclass AND attname = 'v'`, schema).Scan(&notNull))
	assert.False(t, notNull, "nothing must have executed")
}

// --force overrides routing only, never the executor's protections: the
// forced blind attempt is still size-guarded.
func TestMigrateForceKeepsSizeGuard(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, 'v' FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN id TYPE bigint", schema))
	cmd.Force = schema + ".t"
	cmd.MaxTableSize = 1
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.ReasonTableTooLarge, v.Reason)
	assert.True(t, v.Forced, "a refused forced attempt must still record the override machine-readably")

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'id'`, schema).Scan(&typ))
	assert.Equal(t, "integer", typ, "the guarded change must not have executed")
}

// The flagship force case from the design docs: a blocking CREATE INDEX,
// forced past its concurrent-build substitution, runs as-is as a blind
// bounded attempt and commits.
func TestMigrateForceRunsBlockingCreateIndex(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, c int)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("CREATE INDEX t_forced_idx ON %s.t (c)", schema))
	cmd.Force = schema + ".t"
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.Forced, "the verdict must record the override")
	assert.Empty(t, v.ExecutedSQL, "the submitted form ran as-is; no substitution to report")

	var valid bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT i.indisvalid FROM pg_index i
		 WHERE i.indexrelid = ($1 || '.t_forced_idx')::regclass`, schema).Scan(&valid))
	assert.True(t, valid, "the forced blocking build must have committed a valid index")
}

// A forced blind attempt that runs past its statement budget is cancelled
// and refused with the typed cause — the statement-budget refusal contract
// end to end — and the refusal still records the override.
//
// --statement-timeout is the session's statement_timeout, so it also bounds
// the reads the engine makes before it executes anything. The budget is
// therefore one those reads clear with room to spare on a loaded server,
// and the ALTER is made to outlast it by an event trigger that sleeps
// inside the statement, rather than by a table large enough that a rewrite
// takes longer than the budget, which a slow read could beat to it.
func TestMigrateForcedRewriteRefusedByStatementBudget(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id int PRIMARY KEY,
			v  text
		)`, schema))
	require.NoError(t, err)
	// Event triggers fire for every DDL in the database, so the sleep runs
	// only for this test's table.
	testutil.InstallEventTrigger(t, pool, testutil.DDLCommandEnd, schema, "outlast_budget", fmt.Sprintf(`
		IF EXISTS (
			SELECT FROM pg_catalog.pg_event_trigger_ddl_commands()
			WHERE object_identity OPERATOR(pg_catalog.=) '%s.t'
		) THEN
			PERFORM pg_catalog.pg_sleep(10);
		END IF;`, schema))

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN id TYPE bigint", schema))
	cmd.Force = schema + ".t"
	cmd.StatementTimeout = 3 * time.Second
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonBudgetExceeded, v.Reason)
	assert.Equal(t, verdict.CauseStatementBudget, v.Cause)
	assert.True(t, v.Forced, "a refused forced attempt must still record the override machine-readably")

	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT data_type FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'id'`, schema).Scan(&typ))
	assert.Equal(t, "integer", typ, "the cancelled attempt must not change the schema")
}

// A planner refusal (no known safe path) is not forceable: --force with a
// valid acknowledgement still ends in the refusal verdict and nothing
// executes.
func TestMigrateForceIgnoredForRefusedRoute(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, room int)", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf(
		"ALTER TABLE %s.t ADD CONSTRAINT ex EXCLUDE USING gist (room WITH =)", schema))
	cmd.Force = schema + ".t"
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.False(t, v.Forced, "nothing ran, and no override was honored")

	var n int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_constraint con
		   JOIN pg_class c ON c.oid = con.conrelid
		   JOIN pg_namespace ns ON ns.oid = c.relnamespace
		  WHERE ns.nspname = $1 AND c.relname = 't' AND con.conname = 'ex'`, schema).Scan(&n))
	assert.Zero(t, n, "the refused change must not execute")
}

// Statements the gate admits but the executor's static admission refuses end
// in a typed refusal verdict, not a raw operational error — the "exactly one
// verdict" contract holds for every gate-admitted statement, and nothing
// executes.
func TestMigrateRefusesExecutorAdmissionStatically(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	t.Run("unnamed index build", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, c int)", schema))
		require.NoError(t, err)

		cmd := newMigrateCmd(url, fmt.Sprintf("CREATE INDEX ON %s.t (c)", schema))
		cmd.JSON = true
		var out strings.Builder
		err = cmd.run(t.Context(), &out)
		require.ErrorIs(t, err, verdict.ErrRefused)

		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)

		var n int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_indexes WHERE schemaname = $1 AND tablename = 't' AND indexname <> 't_pkey'`,
			schema).Scan(&n))
		assert.Zero(t, n, "the refused build must not create an index")
	})

	t.Run("if not exists index build", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, c int)", schema))
		require.NoError(t, err)

		cmd := newMigrateCmd(url, fmt.Sprintf("CREATE INDEX IF NOT EXISTS t_c_idx ON %s.t (c)", schema))
		cmd.JSON = true
		var out strings.Builder
		err = cmd.run(t.Context(), &out)
		require.ErrorIs(t, err, verdict.ErrRefused)

		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)

		var n int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_indexes WHERE schemaname = $1 AND indexname = 't_c_idx'`,
			schema).Scan(&n))
		assert.Zero(t, n, "the refused build must not create an index")
	})

	t.Run("detach partition", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(
			"CREATE TABLE %s.p (id int PRIMARY KEY) PARTITION BY RANGE (id)", schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(
			"CREATE TABLE %s.p1 PARTITION OF %s.p FOR VALUES FROM (0) TO (100)", schema, schema))
		require.NoError(t, err)

		cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.p DETACH PARTITION p1", schema))
		cmd.JSON = true
		var out strings.Builder
		err = cmd.run(t.Context(), &out)
		require.ErrorIs(t, err, verdict.ErrRefused)

		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)

		var attached bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM pg_inherits
			  WHERE inhrelid = ($1 || '.p1')::regclass AND inhparent = ($1 || '.p')::regclass)`,
			schema).Scan(&attached))
		assert.True(t, attached, "the refused detach must leave the partition attached")
	})
}

// The size guard protects blind attempts only: a substituted safer sequence
// runs on a table above the threshold, because its long steps are online by
// design and its brief steps are budget-bounded.
func TestMigrateSizeGuardSkippedForSubstitutedSequence(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, 'v' FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v SET NOT NULL", schema))
	cmd.MaxTableSize = 1 // would refuse a blind attempt; must not gate the sequence
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.NotEmpty(t, v.ExecutedSQL)
}

// Acceptance (iii): a table above the size threshold skips the attempt and
// returns the same verdict class.
func TestMigrateSizeGuardSkipsAttempt(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %[1]s.t (id int PRIMARY KEY, v varchar(10)); CREATE INDEX ON %[1]s.t (v)", schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"INSERT INTO %s.t SELECT g, 'v' FROM generate_series(1, 1000) g", schema))
	require.NoError(t, err)

	// Widening a varchar is classified binary-coercible, but an index reads
	// the column, so nothing proves the change catalog-only: it runs as a
	// blind attempt and stays size-guarded.
	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ALTER COLUMN v TYPE varchar(20)", schema))
	cmd.MaxTableSize = 1 // guarantees the guard fires without a big fixture
	cmd.JSON = true
	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.ReasonTableTooLarge, v.Reason)

	// The attempt was skipped, so the column keeps its old type.
	var typ string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT format_type(atttypid, atttypmod) FROM pg_attribute
		 WHERE attrelid = ($1 || '.t')::regclass AND attname = 'v'`, schema).Scan(&typ))
	assert.Equal(t, "character varying(10)", typ, "the size guard must skip the attempt entirely")
}

// Changes PostgreSQL runs on the catalog alone, such as adding a nullable
// column or dropping one, run on a table above the size limit: what
// executes cannot rewrite or read the table, so its size cannot make the
// lock last longer.
func TestMigrateSizeGuardExemptsCatalogOnlyChanges(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	t.Run("add a nullable column", func(t *testing.T) {
		table := oversizedCatalogOnlyTable(t, pool)
		requireExecutedAboveSizeLimit(t, url, "ALTER TABLE "+table.Sanitize()+" ADD COLUMN age int", "")
		assert.Equal(t, []string{"id", "v", "note", "age"}, tableColumns(t, pool, table))
	})

	t.Run("add a column with a constant default", func(t *testing.T) {
		table := oversizedCatalogOnlyTable(t, pool)
		requireExecutedAboveSizeLimit(t, url, "ALTER TABLE "+table.Sanitize()+" ADD COLUMN score int DEFAULT 0", "")
		assert.Equal(t, []string{"id", "v", "note", "score"}, tableColumns(t, pool, table))
	})

	t.Run("drop a default", func(t *testing.T) {
		table := oversizedCatalogOnlyTable(t, pool)
		requireExecutedAboveSizeLimit(t, url, "ALTER TABLE "+table.Sanitize()+" ALTER COLUMN v DROP DEFAULT", "")
		var hasDefault bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT atthasdef FROM pg_catalog.pg_attribute
			 WHERE attrelid = $1::pg_catalog.regclass AND attname = 'v'`, table.Sanitize()).Scan(&hasDefault))
		assert.False(t, hasDefault)
	})

	t.Run("drop a column", func(t *testing.T) {
		table := oversizedCatalogOnlyTable(t, pool)
		requireExecutedAboveSizeLimit(t, url, "ALTER TABLE "+table.Sanitize()+" DROP COLUMN note", table[0]+"."+table[1])
		assert.Equal(t, []string{"id", "v"}, tableColumns(t, pool, table))
	})
}

// oversizedCatalogOnlyTable creates a table in a schema of its own, with
// rows enough that any non-zero size limit refuses a change the guard
// applies to.
func oversizedCatalogOnlyTable(t *testing.T, pool *pgxpool.Pool) pgx.Identifier {
	t.Helper()
	table := pgx.Identifier{testutil.NewSchema(t, pool), "t"}
	_, err := pool.Exec(t.Context(), "CREATE TABLE "+table.Sanitize()+" (id int PRIMARY KEY, v text DEFAULT 'x', note text)")
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), "INSERT INTO "+table.Sanitize()+" SELECT g, 'v', 'n' FROM generate_series(1, 1000) g")
	require.NoError(t, err)
	return table
}

// requireExecutedAboveSizeLimit runs sql through migrate with a one-byte
// size limit and requires that it executed. allowDestructive names the
// table a destructive change may touch, or is empty.
func requireExecutedAboveSizeLimit(t *testing.T, url, sql, allowDestructive string) {
	t.Helper()
	cmd := newMigrateCmd(url, sql)
	cmd.MaxTableSize = 1
	cmd.AllowDestructive = allowDestructive
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out), out.String())
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, out.String())
}

// tableColumns returns the table's live columns in order.
func tableColumns(t *testing.T, pool *pgxpool.Pool, table pgx.Identifier) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(),
		`SELECT attname::pg_catalog.text FROM pg_catalog.pg_attribute
		 WHERE attrelid = $1::pg_catalog.regclass AND attnum > 0 AND NOT attisdropped
		 ORDER BY attnum`, table.Sanitize())
	require.NoError(t, err)
	cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return cols
}

// A connected role without membership in the owning role is refused up
// front with a typed privilege verdict — instead of the server's mid-change
// "must be owner" error — and the same change executes once the exact
// membership the refusal names is granted.
func TestMigrateRefusesInsufficientPrivileges(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	defer admin.Close()

	owner := testutil.NewRole(t, admin, "NOLOGIN")
	const password = "engine-test-password"
	engine := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	schema := testutil.NewSchema(t, admin)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("ALTER TABLE %s.t OWNER TO %s",
		schema, pgx.Identifier{owner}.Sanitize()))
	require.NoError(t, err)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
		schema, pgx.Identifier{engine}.Sanitize()))
	require.NoError(t, err)

	u, err := neturl.Parse(serverURL)
	require.NoError(t, err)
	u.User = neturl.UserPassword(engine, password)
	cmd := newMigrateCmd(u.String(), fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema))
	cmd.JSON = true

	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
	assert.Equal(t, schema+".t", v.Table)

	// The detail carries the exact provisioning statement, and the fix
	// below executes that same statement — the closed loop the verdict
	// promises an operator. The expected grant is version-dependent: 16+
	// membership grants carry the INHERIT option explicitly.
	grant := fmt.Sprintf("GRANT %s TO %s",
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{engine}.Sanitize())
	var versionNum int
	require.NoError(t, admin.QueryRow(t.Context(),
		"SELECT current_setting('server_version_num')::int").Scan(&versionNum))
	if versionNum >= 160000 {
		grant += " WITH INHERIT TRUE"
	}
	assert.Contains(t, v.Detail, grant, "the refusal detail must name the exact remediation")

	_, err = admin.Exec(t.Context(), grant)
	require.NoError(t, err)

	out.Reset()
	require.NoError(t, cmd.run(t.Context(), &out))
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
}

// The privilege requirement follows the routed steps: a concurrent index
// build needs CREATE on the schema (Tier 2 of the engine-role contract), so
// a role that clears the owner-membership rung but whose owner lacks schema
// CREATE is refused before the build starts — not killed mid-build by the
// server. Applying the refusal's own Grant statement verbatim unlocks the
// build — the closed loop the verdict promises an operator.
func TestMigrateChecksPrivilegesAtRoutedTier(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	defer admin.Close()

	owner := testutil.NewRole(t, admin, "NOLOGIN")
	const password = "engine-test-password"
	engine := testutil.NewRole(t, admin, "LOGIN PASSWORD '"+password+"'")
	schema := testutil.NewSchema(t, admin)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, c int)", schema))
	require.NoError(t, err)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("ALTER TABLE %s.t OWNER TO %s",
		schema, pgx.Identifier{owner}.Sanitize()))
	require.NoError(t, err)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
		schema, pgx.Identifier{engine}.Sanitize()))
	require.NoError(t, err)
	// Tier 1 is satisfied up front: the engine is a member of the owning
	// role. Only the schema CREATE rung is missing.
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT %s TO %s",
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{engine}.Sanitize()))
	require.NoError(t, err)

	u, err := neturl.Parse(serverURL)
	require.NoError(t, err)
	u.User = neturl.UserPassword(engine, password)
	cmd := newMigrateCmd(u.String(), fmt.Sprintf("CREATE INDEX CONCURRENTLY t_c_idx ON %s.t (c)", schema))
	cmd.JSON = true

	var out strings.Builder
	err = cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
	assert.Equal(t, schema+".t", v.Table)

	grant := fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize())
	assert.Contains(t, v.Detail, grant, "the refusal detail must name the exact Tier-2 remediation")

	_, err = admin.Exec(t.Context(), grant)
	require.NoError(t, err)

	out.Reset()
	require.NoError(t, cmd.run(t.Context(), &out))
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
}

// Acceptance (iv): non-ALTER TABLE statements are refused with the safe-idiom
// pointer and never executed. The gate needs no database at all, except for
// a single-index DROP INDEX, whose refusal depends on whether the index is
// partitioned (TestMigrateDropIndexOfPartitionedTable).
func TestMigrateGateRefusesWithoutDatabase(t *testing.T) {
	tests := []struct {
		name       string
		alter      string
		reason     verdict.Reason
		saferIdiom string
	}{
		{"drop index cascade", "DROP INDEX i CASCADE", verdict.ReasonIndexStatement, ""},
		{"reindex", "REINDEX TABLE t", verdict.ReasonIndexStatement, "REINDEX ... CONCURRENTLY"},
		// The already-concurrent forms carry no safer idiom: suggesting the
		// statement the user submitted would loop a resubmitting automation.
		// CREATE INDEX (both forms) passes the gate: the blocking form is
		// substituted with its concurrent build, the concurrent form is
		// driven directly.
		{"drop several indexes concurrently", "DROP INDEX CONCURRENTLY i, j", verdict.ReasonIndexStatement, ""},
		{"reindex concurrently", "REINDEX TABLE CONCURRENTLY t", verdict.ReasonIndexStatement, ""},
		{"alter index", "ALTER INDEX i SET (fillfactor = 90)", verdict.ReasonUnsupportedStatement, ""},
		{"create table", "CREATE TABLE t (id int)", verdict.ReasonUnsupportedStatement, "pg-sprite diff --desired schema.sql"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// An unroutable URL proves the gate refuses before connecting.
			cmd := newMigrateCmd("postgres://nobody@localhost:1/nope", tt.alter)
			cmd.JSON = true
			var out strings.Builder
			err := cmd.run(t.Context(), &out)
			require.ErrorIs(t, err, verdict.ErrRefused)

			var v verdict.Verdict
			require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, tt.reason, v.Reason)
			assert.Equal(t, tt.saferIdiom, v.SaferIdiom)
		})
	}
}

func TestMigrateSurfacesParseErrors(t *testing.T) {
	cmd := newMigrateCmd("postgres://nobody@localhost:1/nope", "ALTER TABEL t ADD COLUMN x int")
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	require.Error(t, err)
	assert.NotErrorIs(t, err, verdict.ErrRefused, "a parse failure is an operational error, not a refusal")
}

// syncWriter guards the diagnostics buffer: pgx tracelog can write from pool
// housekeeping goroutines concurrently with the command's own lifecycle logs.
type syncWriter struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// --debug emits lifecycle events and pgx statement tracing on the diagnostics
// stream, and never leaks them into the command's stdout output; without the
// flag diagnostics are discarded entirely.
func TestMigrateDebugDiagnostics(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)

	t.Run("debug on", func(t *testing.T) {
		cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema))
		cmd.Debug = true
		cmd.JSON = true
		var diag syncWriter
		cmd.diagOut = &diag
		var out strings.Builder
		require.NoError(t, cmd.run(t.Context(), &out))

		// A strict decode of stdout proves diagnostics did not leak into the
		// command's output stream: any interleaved log line would break it.
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v),
			"stdout must carry exactly the verdict, nothing else")
		assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)

		assert.NotEmpty(t, diag.String(),
			"--debug must emit diagnostics on the diagnostics stream")
	})

	t.Run("debug off discards diagnostics", func(t *testing.T) {
		cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age2 int", schema))
		var diag syncWriter
		cmd.diagOut = &diag
		var out strings.Builder
		require.NoError(t, cmd.run(t.Context(), &out))
		assert.Empty(t, diag.String())
	})
}

// Both output modes report the empty case: a database where nothing ever
// ran has no checkpoint table, so the JSON says so with both lists empty,
// and the text says there is neither a session nor a stopped run. The test
// gets a database of its own — status scopes to the connected database,
// and on a shared server other tests' pg-sprite sessions would otherwise
// show up here.
func TestStatusReportsNoSessions(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))

	assert.Equal(t, statusReport{
		FormatVersion:   statusFormatVersion,
		Sessions:        []session{},
		CheckpointTable: checkpointTableAbsent,
		StoppedRuns:     []statusRun{},
	}, runStatusJSON(t, url))

	cmd := &StatusCmd{DBFlags: DBFlags{URL: url}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Equal(t, "no pg-sprite sessions or stopped runs; pg-sprite reap --dry-run lists any pgsprite_ slot no checkpoint row names\n", text.String())
}

// runStatusJSON runs status --json against url and decodes its report.
func runStatusJSON(t *testing.T, url string) statusReport {
	t.Helper()
	cmd := &StatusCmd{DBFlags: DBFlags{URL: url}, JSON: true}
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var report statusReport
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	return report
}

// pg_stat_activity nulls out state and query for other roles' backends when
// the viewer lacks pg_read_all_stats — the read-only-operator shape. status
// must render those sessions, not crash the scan.
func TestStatusHandlesOtherRolesSessions(t *testing.T) {
	superURL := testutil.StartPostgres(t)
	superPool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: superURL})
	require.NoError(t, err)
	t.Cleanup(superPool.Close)

	// Roles are cluster-global, so a unique name plus a cleanup drop keeps
	// a long-lived shared server reusable — even after a killed run that
	// never reached its cleanups.
	role := fmt.Sprintf("limited_%d", os.Getpid())
	_, err = superPool.Exec(t.Context(),
		"CREATE ROLE "+pgx.Identifier{role}.Sanitize()+" LOGIN PASSWORD 'limited-test-only'")
	require.NoError(t, err)
	t.Cleanup(func() {
		// t.Context is cancelled by cleanup time; strip the cancellation.
		_, err := superPool.Exec(context.WithoutCancel(t.Context()),
			"DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize())
		if err != nil {
			t.Logf("drop role %s: %v", role, err)
		}
	})

	// Hold a superuser pg-sprite session open on a pinned connection so
	// pg_stat_activity is guaranteed to contain a foreign-role row while
	// status runs.
	conn, err := superPool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	var pid int
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))

	u, err := neturl.Parse(superURL)
	require.NoError(t, err)
	u.User = neturl.UserPassword(role, "limited-test-only")

	sessions := runStatusJSON(t, u.String()).Sessions
	i := slices.IndexFunc(sessions, func(s session) bool { return s.PID == pid })
	require.GreaterOrEqual(t, i, 0, "the other role's session must be listed, not crash the scan")
}

// A pg-sprite session on another database of the same server belongs to
// another change: status scopes to the connected database.
func TestStatusScopesToConnectedDatabase(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	dbURL := testutil.NewDatabase(t, serverURL)

	// Hold a pg-sprite session open on the server's default database on a
	// pinned connection so pg_stat_activity is guaranteed to contain a
	// foreign-database row while status runs.
	otherPool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	defer otherPool.Close()
	conn, err := otherPool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	var pid int
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))

	sessions := runStatusJSON(t, dbURL).Sessions
	i := slices.IndexFunc(sessions, func(s session) bool { return s.PID == pid })
	assert.Equal(t, -1, i, "a session on another database must not be listed")
}

// A live pg-sprite session (any connection made through pkg/dbconn) is
// reported with its pid and per-session fields. The session is held open on a
// pinned connection so pg_stat_activity is guaranteed to contain it while
// status runs.
func TestStatusReportsActiveSession(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	var pid int
	// The marker alias makes the session's last-query text deterministic
	// for the field assertion below.
	require.NoError(t, conn.QueryRow(t.Context(),
		"SELECT pg_backend_pid() AS pgsprite_status_marker").Scan(&pid))

	sessions := runStatusJSON(t, url).Sessions
	i := slices.IndexFunc(sessions, func(s session) bool { return s.PID == pid })
	require.GreaterOrEqual(t, i, 0, "the held session must be listed")
	assert.Equal(t, "idle", sessions[i].State)
	assert.Contains(t, sessions[i].Query, "pgsprite_status_marker",
		"the session's last query must be reported")

	// The human rendering carries the same session.
	cmd := &StatusCmd{DBFlags: DBFlags{URL: url}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Contains(t, text.String(), strconv.Itoa(pid))
}
