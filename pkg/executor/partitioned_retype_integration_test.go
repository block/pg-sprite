package executor

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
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

// codeKeyCopies creates eventsRetypeTree and builds the copies of its
// partitioned index events_code_day_key, returned with that index.
func (f attachProofFixture) codeKeyCopies(t *testing.T) (retypeIndex, []retypeIndexCopy) {
	t.Helper()
	f.exec(t, eventsRetypeTree)
	copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
	require.NoError(t, err)
	return f.retypeIndexes(t, "events")["events_code_day_key"], copies
}

// swapCodeKeyCopies runs the swap alone for sql, a retype of events.code,
// with copies, built for events_code_day_key, whose index is root.
func (f attachProofFixture) swapCodeKeyCopies(t *testing.T, sql string, root retypeIndex, copies []retypeIndexCopy) error {
	t.Helper()
	st, err := statement.ParseOne(fmt.Sprintf(sql, f.schema))
	require.NoError(t, err)
	swap := retypeSwap{tableOID: f.tableOID(t, "events"), schema: f.schema, table: "events", columns: []string{"code"},
		searchPath: AttemptSearchPath(f.schema, nil)}
	swap.addCopies(retypeIndexNode{oid: root.oid, schema: f.schema, name: "events_code_day_key"}, copies)
	return executeBoundedAttemptAs(t.Context(), f.pool, st, retypeBudget, swap.searchPath, "", swap.before, swap.after)
}

// requireCodeKeySwapRefused runs the swap of events.code to varchar(20)
// with copies built for root, requires it to refuse with
// ErrRetypeTreeChanged and the column to keep its type, and returns the
// refusal.
func (f attachProofFixture) requireCodeKeySwapRefused(t *testing.T, root retypeIndex, copies []retypeIndexCopy) error {
	t.Helper()
	err := f.swapCodeKeyCopies(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`, root, copies)
	require.ErrorIs(t, err, ErrRetypeTreeChanged)
	assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	return err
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
// keeps its type and the partitioned index stays as it was. The report is
// the zero report, although the run built three copies that stay.
func TestRetypePartitionedColumnRollsBackARetypeThatRebuildsTheCopies(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]

		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(5)`)

		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.Zero(t, rep, "a failed retype reports nothing")
		assert.Equal(t, 3, f.retypeCopyCount(t), "the copies the run built stay")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}

// An index with an expression or a predicate is rebuilt by ALTER COLUMN
// TYPE even where the statement relabels a plain key index, so the swap
// could only roll back after every copy was built. The retype refuses
// before it builds anything and leaves the column as it was.
func TestRetypePartitionedColumnRefusesAnExpressionIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			DROP INDEX %[1]s.events_code_day_key;
			CREATE INDEX events_lower_code_idx ON %[1]s.events (lower(code), day)`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Zero(t, f.retypeCopyCount(t), "no copy was built")
	})
}

// A partial index whose predicate reads another column is rebuilt too, so
// it is refused the same way: the key reads code, and the predicate makes
// the server rebuild it.
func TestRetypePartitionedColumnRefusesAPartialIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			DROP INDEX %[1]s.events_code_day_key;
			CREATE INDEX events_code_day_idx ON %[1]s.events (code, day)
				WHERE region <> 'test'`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Zero(t, f.retypeCopyCount(t), "no copy was built")
	})
}

// A leaf index that is its partition's replica identity would hand that
// role to nothing, since the copy that replaces it is a new index, so the
// retype refuses before it builds anything.
func TestRetypePartitionedColumnRefusesAReplicaIdentityIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `ALTER TABLE %[1]s.events_2026 REPLICA IDENTITY USING INDEX events_2026_code_region_day_idx`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Zero(t, f.retypeCopyCount(t), "no copy was built")
	})
}

// A leaf index its partition is clustered on would lose that mark to the
// copy that replaces it, so the retype refuses before it builds anything.
func TestRetypePartitionedColumnRefusesAClusteringIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `ALTER TABLE %[1]s.events_2026 CLUSTER ON events_2026_code_region_day_idx`)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Zero(t, f.retypeCopyCount(t), "no copy was built")
	})
}

// A copy dropped after it was built leaves its leaf with nothing to attach,
// so the swap refuses before it drops anything. A rerun builds that copy
// again and keeps the other two.
func TestRetypeSwapRefusesACopyThatIsGone(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		root, copies := f.codeKeyCopies(t)
		f.exec(t, `DROP INDEX %[1]s.`+pgx.Identifier{copies[0].index.name}.Sanitize())

		err := f.swapAttempt(t, f.pool, root.oid, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Equal(t, CodePartitionedRetypeTreeChanged, OutcomeCode(err))
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")

		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)
		require.NoError(t, err)
		assert.Equal(t, []RetypedPartitionedIndex{{Schema: f.schema, Index: "events_code_day_key", Copies: 3, CopiesBuilt: 1}}, rep.Indexes)
	})
}

// A copy renamed after it was built is not the copy the swap built under
// that name, so the swap refuses before it drops anything, as for a copy
// that is gone.
func TestRetypeSwapRefusesARenamedCopy(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		root, copies := f.codeKeyCopies(t)
		f.exec(t, `ALTER INDEX %[1]s.`+pgx.Identifier{copies[0].index.name}.Sanitize()+` RENAME TO renamed_copy_idx`)

		err := f.swapAttempt(t, f.pool, root.oid, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Contains(t, err.Error(), "is gone")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	})
}

// A copy that is no longer valid cannot stand for its leaf's index, so the
// swap refuses before it drops anything. The test marks the copy invalid in
// pg_index, as an interrupted rebuild would leave it, which needs a
// superuser.
func TestRetypeSwapRefusesAnInvalidCopy(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		root, copies := f.codeKeyCopies(t)
		_, err := f.pool.Exec(t.Context(), `
			UPDATE pg_catalog.pg_index
			   SET indisvalid = false
			 WHERE indexrelid = $1::pg_catalog.oid`, copies[0].index.oid)
		require.NoError(t, err)

		err = f.swapAttempt(t, f.pool, root.oid, copies)

		require.ErrorIs(t, err, ErrRetypeTreeChanged)
		assert.Contains(t, err.Error(), "no longer valid")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
	})
}

// A fault inside the swap's last step: an event trigger raises on the first
// ALTER INDEX that attaches an index under the recreated partitioned index,
// after the partitioned index was dropped, the column retyped, and the
// partitioned index created again. The transaction rolls back whole: the
// column keeps its type, the partitioned index keeps its OID, each leaf
// keeps its attached, valid index, and the copies stay. With the trigger
// off, a rerun attaches those copies and builds none.
func TestRetypeSwapRollsBackAFaultAfterTheStatement(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		leafIndexes := map[string]retypeIndex{}
		for _, leaf := range []string{"events_2026", "events_2027_eu", "events_2027_rest"} {
			leafIndexes[leaf] = attachedOne(t, f.retypeIndexes(t, leaf))
		}
		testutil.InstallEventTrigger(t, f.pool, testutil.DDLCommandEnd, f.schema, "fail_alter_index", fmt.Sprintf(`
			IF EXISTS (
				SELECT FROM pg_catalog.pg_event_trigger_ddl_commands() c
				 WHERE c.command_tag = 'ALTER INDEX'
				   AND c.schema_name = %s
			) THEN
				RAISE EXCEPTION 'injected fault inside the swap';
			END IF;`, quoteLiteral(f.schema)))

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "the injected fault stopped the swap: %v", err)
		assert.Equal(t, "P0001", pgErr.Code)
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid)
		for leaf, before := range leafIndexes {
			after := attachedOne(t, f.retypeIndexes(t, leaf))
			assert.Equal(t, before.oid, after.oid, "%s keeps its index", leaf)
			assert.True(t, after.valid, leaf)
		}
		assert.Equal(t, 3, f.retypeCopyCount(t), "the copies stay")

		testutil.DisableEventTrigger(t, f.pool, f.schema, "fail_alter_index")
		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)
		require.NoError(t, err)
		assert.Equal(t, []RetypedPartitionedIndex{{Schema: f.schema, Index: "events_code_day_key", Copies: 3, CopiesBuilt: 0}}, rep.Indexes)
		assert.Equal(t, "character varying(20)", f.columnTypeOf(t, "events", "code"))
	})
}

// The swap runs on a session whose default_tablespace names another
// tablespace, which the copies were not built under. The partitioned index
// and events_2027's index it creates again still land in the database's
// default tablespace, where the indexes they replace were.
func TestRetypeSwapCreatesThePartitionedIndexesInTheDefaultTablespace(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		tablespace := testutil.NewTablespace(t, f.pool, f.schema)
		root, copies := f.codeKeyCopies(t)
		u, err := url.Parse(f.url)
		require.NoError(t, err)
		q := u.Query()
		q.Set("options", "-cdefault_tablespace="+tablespace)
		u.RawQuery = q.Encode()
		pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: u.String()})
		require.NoError(t, err)
		t.Cleanup(pool.Close)

		require.NoError(t, f.swapAttempt(t, pool, root.oid, copies))

		assert.Equal(t, "character varying(20)", f.columnTypeOf(t, "events", "code"))
		for _, index := range []string{"events_code_day_key", "events_2027_code_region_day_idx"} {
			var spc uint32
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT reltablespace FROM pg_class WHERE oid = $1::regclass`,
				pgx.Identifier{f.schema, index}.Sanitize()).Scan(&spc))
			assert.Zero(t, spc, "%s is in the database's default tablespace", index)
		}
	})
}

// swapAttempt runs the swap once on pool, with copies standing for the
// partitioned index rootOID's leaves.
func (f attachProofFixture) swapAttempt(t *testing.T, pool *pgxpool.Pool, rootOID uint32, copies []retypeIndexCopy) error {
	t.Helper()
	st, err := statement.ParseOne(fmt.Sprintf(`ALTER TABLE %s.events ALTER COLUMN code TYPE varchar(20)`, f.schema))
	require.NoError(t, err)
	swap := retypeSwap{tableOID: f.tableOID(t, "events"), schema: f.schema, table: "events", columns: []string{"code"},
		copies: map[uint32][]retypeIndexCopy{rootOID: copies}, searchPath: AttemptSearchPath(f.schema, nil)}
	return executeBoundedAttemptAs(t.Context(), pool, st, retypeBudget, swap.searchPath, "", swap.before, swap.after)
}

// retypeCopyCount is the number of copies under the copy prefix on the
// fixture's leaves.
func (f attachProofFixture) retypeCopyCount(t *testing.T) int {
	t.Helper()
	n := 0
	for _, leaf := range []string{"events_2026", "events_2027_eu", "events_2027_rest"} {
		for name := range f.retypeIndexes(t, leaf) {
			if strings.HasPrefix(name, retypeCopyNamePrefix) {
				n++
			}
		}
	}
	return n
}

// quoteLiteral quotes s as a SQL string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// A partition created after the copies were built has none, so the swap
// refuses before it drops anything: the column keeps its type and the
// partitioned index stays as it was. A rerun copies the new partition.
func TestRetypeSwapRefusesAPartitionTheCopiesDoNotCover(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		root, copies := f.codeKeyCopies(t)
		f.exec(t, `CREATE TABLE %[1]s.events_2028 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`)

		err := f.requireCodeKeySwapRefused(t, root, copies)

		assert.Equal(t, CodePartitionedRetypeTreeChanged, OutcomeCode(err))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")

		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)
		require.NoError(t, err)
		assert.Equal(t, []RetypedPartitionedIndex{{Schema: f.schema, Index: "events_code_day_key", Copies: 4, CopiesBuilt: 1}}, rep.Indexes)
	})
}

// A partitioned index on code created after the copies were built has no
// copies, so the swap refuses before it drops anything. The refusal names
// the index gained since the copies were built, so an operator can tell
// which index appeared.
func TestRetypeSwapRefusesAPartitionedIndexTheCopiesWereNotBuiltFor(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		root, copies := f.codeKeyCopies(t)
		f.exec(t, `CREATE INDEX events_code_idx ON %[1]s.events (code)`)

		err := f.requireCodeKeySwapRefused(t, root, copies)

		assert.Contains(t, err.Error(), fmt.Sprintf(
			`of the partitioned indexes reading code, gained ["%s.events_code_idx"]`, f.schema))
		assert.NotContains(t, err.Error(), "lost")
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
	})
}

// A partitioned index dropped and created again under its name after the
// copies were built is a new index the copies were not built for, so the
// swap refuses before it drops anything. Both sides of the change carry
// the same name, so the refusal says the index was created again rather
// than show two lists that read as equal.
func TestRetypeSwapRefusesAPartitionedIndexCreatedAgainUnderItsName(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		root, copies := f.codeKeyCopies(t)
		f.exec(t, `DROP INDEX %[1]s.events_code_day_key`)
		f.exec(t, `CREATE UNIQUE INDEX events_code_day_key ON %[1]s.events (code, region, day)`)

		err := f.requireCodeKeySwapRefused(t, root, copies)

		assert.Contains(t, err.Error(), fmt.Sprintf(
			`of the partitioned indexes reading code, gained ["%[1]s.events_code_day_key"]; lost ["%[1]s.events_code_day_key"]; %[1]s.events_code_day_key was dropped and created again under the same name`,
			f.schema))
	})
}
