package executor

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests run the online retype of a partitioned table's column on
// eventsRetypeTree: the copies, then the swap that drops the partitioned
// index, retypes the column, and attaches the copies in its place.

var (
	retypeBudget = Budget{LockTimeout: time.Second, StatementTimeout: 10 * time.Second}
	retypeRetry  = RetryPolicy{MaxAttempts: 1, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second}
)

// retype runs RetypePartitionedColumn for sql on events.
func (f attachProofFixture) retype(t *testing.T, sql string) (PartitionedRetypeReport, error) {
	t.Helper()
	st, err := statement.ParseOne(fmt.Sprintf(sql, f.schema))
	require.NoError(t, err)
	pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
	require.NoError(t, err)
	return RetypePartitionedColumn(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, st, retypeBudget, retypeRetry, attachIndexBudget, RunStep{})
}

// swapCodeKeyCopies runs the swap alone for sql, a retype of events.code,
// with copies, built for events_code_day_key, whose index is root.
func (f attachProofFixture) swapCodeKeyCopies(t *testing.T, sql string, root retypeIndex, copies []retypeIndexCopy) error {
	t.Helper()
	st, err := statement.ParseOne(fmt.Sprintf(sql, f.schema))
	require.NoError(t, err)
	swap := retypeSwap{tableOID: f.tableOID(t, "events"), schema: f.schema, table: "events", columns: []string{"code"},
		copies:     map[uint32][]retypeIndexCopy{root.oid: copies},
		builtFor:   map[uint32]string{root.oid: f.schema + ".events_code_day_key"},
		searchPath: AttemptSearchPath(f.schema, nil)}
	return executeBoundedAttemptAs(t.Context(), f.pool, st, retypeBudget, swap.searchPath, "", swap.before, swap.after)
}

// columnTypeOf is the column's type as format_type prints it.
func (f attachProofFixture) columnTypeOf(t *testing.T, table, column string) string {
	t.Helper()
	var typ string
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT format_type(atttypid, atttypmod) FROM pg_attribute
		 WHERE attrelid = $1::regclass AND attname = $2`,
		pgx.Identifier{f.schema, table}.Sanitize(), column).Scan(&typ))
	return typ
}

// indexComment is the index's comment, or empty.
func (f attachProofFixture) indexComment(t *testing.T, index string) string {
	t.Helper()
	var comment *string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT obj_description($1::regclass, 'pg_class')`,
		pgx.Identifier{f.schema, index}.Sanitize()).Scan(&comment))
	if comment == nil {
		return ""
	}
	return *comment
}

// The retype widens code from varchar(10) to varchar(20). The copies an
// earlier step built become the leaves' indexes, under the names the
// replaced indexes had, with their storage untouched, so the swap rebuilt
// nothing; the partitioned index and events_2027's index under it come
// back under their names and comments, valid, and still enforce
// uniqueness.
func TestRetypePartitionedColumnAttachesTheCopiesItBuilt(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			COMMENT ON INDEX %[1]s.events_code_day_key IS 'one code per region and day';
			COMMENT ON INDEX %[1]s.events_2026_code_region_day_idx IS 'the 2026 leaf''s'`)
		leafNames := map[string]string{}
		for _, leaf := range []string{"events_2026", "events_2027_eu", "events_2027_rest"} {
			for name, idx := range f.retypeIndexes(t, leaf) {
				leafNames[leaf] = name
				require.NotEmpty(t, idx.attachedTo)
			}
		}
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		built := map[string]retypeIndex{}
		for _, cp := range copies {
			built[cp.partition.name] = f.retypeIndexes(t, cp.partition.name)[cp.index.name]
		}

		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)
		require.NoError(t, err)

		assert.Equal(t, []RetypedPartitionedIndex{{Schema: f.schema, Index: "events_code_day_key", Copies: 3, CopiesBuilt: 0}}, rep.Indexes)
		assert.Equal(t, "character varying(20)", f.columnTypeOf(t, "events", "code"))
		for leaf, name := range leafNames {
			indexes := f.retypeIndexes(t, leaf)
			assert.Len(t, indexes, 1, "only the copy is left on %s", leaf)
			got, ok := indexes[name]
			require.True(t, ok, "%s's index keeps the name %s", leaf, name)
			assert.Equal(t, built[leaf].filenode, got.filenode, "the copy on %s kept its storage", leaf)
			assert.True(t, got.valid)
		}
		assert.Equal(t, "events_code_day_key", f.retypeIndexes(t, "events_2026")[leafNames["events_2026"]].attachedTo)
		assert.Equal(t, "events_2027_code_region_day_idx", f.retypeIndexes(t, "events_2027_eu")[leafNames["events_2027_eu"]].attachedTo)
		middle := f.retypeIndexes(t, "events_2027")["events_2027_code_region_day_idx"]
		assert.Equal(t, "events_code_day_key", middle.attachedTo)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		assert.True(t, root.valid)
		assert.True(t, root.unique)
		assert.Equal(t, "one code per region and day", f.indexComment(t, "events_code_day_key"))
		assert.Equal(t, "the 2026 leaf's", f.indexComment(t, leafNames["events_2026"]))

		_, err = f.pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.events VALUES (4, 'b', 'us', '2027-04-01')`, f.schema))
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "the duplicate is refused: %v", err)
		assert.Equal(t, "23505", pgErr.Code)
	})
}

// A retype to text, another type the column relabels to, builds the
// copies itself in a run that finds none.
func TestRetypePartitionedColumnBuildsTheCopiesWhenThereAreNone(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)

		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE text`)
		require.NoError(t, err)

		assert.Equal(t, []RetypedPartitionedIndex{{Schema: f.schema, Index: "events_code_day_key", Copies: 3, CopiesBuilt: 3}}, rep.Indexes)
		assert.Equal(t, "text", f.columnTypeOf(t, "events", "code"))
		assert.True(t, f.retypeIndexes(t, "events")["events_code_day_key"].valid)
		for _, leaf := range []string{"events_2026", "events_2027_eu", "events_2027_rest"} {
			for name := range f.retypeIndexes(t, leaf) {
				assert.False(t, strings.HasPrefix(name, retypeCopyNamePrefix), "%s's copy took its index's name", leaf)
			}
		}
	})
}

// A leaf index with storage parameters of its own would lose them to the
// copy, which has the partitioned index's, so the retype refuses before it
// builds anything and leaves the column as it was.
func TestRetypePartitionedColumnRefusesALeafIndexWithItsOwnStorageParameters(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `ALTER INDEX %[1]s.events_2026_code_region_day_idx SET (fillfactor = 70)`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		for name := range f.retypeIndexes(t, "events_2026") {
			assert.False(t, strings.HasPrefix(name, retypeCopyNamePrefix), "no copy was built")
		}
	})
}

// A second partitioned index on code, created ON ONLY and never filled, is
// invalid, so the retype cannot carry it across. It sorts after
// events_code_day_key, and the retype checks every index before it builds
// the first copy, so it refuses with the shape code having built no copy
// of events_code_day_key either.
func TestRetypePartitionedColumnRefusesAnInvalidPartitionedIndexBeforeAnyCopy(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `CREATE INDEX events_code_only ON ONLY %[1]s.events (code)`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Equal(t, CodePartitionedRetypeIndexShape, OutcomeCode(err))
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		for _, leaf := range []string{"events_2026", "events_2027_eu", "events_2027_rest"} {
			for name := range f.retypeIndexes(t, leaf) {
				assert.False(t, strings.HasPrefix(name, retypeCopyNamePrefix), "no copy was built on %s", leaf)
			}
		}
	})
}

// Shortening the varchar rewrites the table, which rebuilds the copies
// under the swap's lock. The caller routes only a relabel here, so the swap
// treats a rebuilt copy as a broken invariant and rolls back: the column
// keeps its type and the partitioned index stays as it was.
func TestRetypePartitionedColumnRollsBackARetypeThatRebuildsTheCopies(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(5)`)

		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}

// A partition created after the copies were built has none, so the swap
// refuses before it drops anything: the column keeps its type and the
// partitioned index stays as it was. A rerun copies the new partition.
func TestRetypeSwapRefusesAPartitionTheCopiesDoNotCover(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		f.exec(t, `CREATE TABLE %[1]s.events_2028 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`)

		err = f.swapCodeKeyCopies(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`, root, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")

		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)
		require.NoError(t, err)
		assert.Equal(t, []RetypedPartitionedIndex{{Schema: f.schema, Index: "events_code_day_key", Copies: 4, CopiesBuilt: 1}}, rep.Indexes)
	})
}

// A partitioned index on code created after the copies were built has no
// copies, so the swap refuses before it drops anything. The refusal names
// the indexes that read code now and the one the copies were built for, so
// an operator can tell which index appeared.
func TestRetypeSwapRefusesAPartitionedIndexTheCopiesWereNotBuiltFor(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		f.exec(t, `CREATE INDEX events_code_idx ON %[1]s.events (code)`)

		err = f.swapCodeKeyCopies(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`, root, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Contains(t, err.Error(), fmt.Sprintf(
			`the partitioned indexes reading code are ["%[1]s.events_code_day_key" "%[1]s.events_code_idx"]; the copies were built for ["%[1]s.events_code_day_key"]`,
			f.schema))
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}
