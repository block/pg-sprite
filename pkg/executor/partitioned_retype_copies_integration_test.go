package executor

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/progress"
)

// These tests build the standalone copies an online retype of a partitioned
// table's column stands on: one per leaf partition, at every depth, of the
// index the partitioned index attaches there.

// eventsRetypeTree is events by day, with events_2027 partitioned again by
// region into a list partition and a DEFAULT one, a unique partitioned
// index over (code, region, day) that reads the varchar(10) column a retype
// would widen, and a row in every leaf.
const eventsRetypeTree = `
	CREATE TABLE %[1]s.events (
		id bigint NOT NULL,
		code varchar(10) NOT NULL,
		region text NOT NULL,
		day date NOT NULL
	) PARTITION BY RANGE (day);
	CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
		FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
	CREATE TABLE %[1]s.events_2027 PARTITION OF %[1]s.events
		FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')
		PARTITION BY LIST (region);
	CREATE TABLE %[1]s.events_2027_eu PARTITION OF %[1]s.events_2027
		FOR VALUES IN ('eu');
	CREATE TABLE %[1]s.events_2027_rest PARTITION OF %[1]s.events_2027
		DEFAULT;
	CREATE UNIQUE INDEX events_code_day_key ON %[1]s.events (code, region, day);
	INSERT INTO %[1]s.events VALUES
		(1, 'a', 'eu', '2026-03-01'),
		(2, 'a', 'eu', '2027-03-01'),
		(3, 'b', 'us', '2027-04-01')`

// retypeIndex is one index of a partition as the catalog holds it.
type retypeIndex struct {
	oid         uint32
	valid       bool
	unique      bool
	attachedTo  string
	usingClause string
	filenode    uint32
}

// retypeIndexes lists the partition's indexes by name: validity,
// uniqueness, the partitioned index each is attached to (empty for a
// standalone one), the definition from USING on, and the storage file.
func (f attachProofFixture) retypeIndexes(t *testing.T, table string) map[string]retypeIndex {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `
		SELECT c.relname, c.oid, i.indisvalid, i.indisunique, COALESCE(p.relname, ''),
		       substr(pg_get_indexdef(c.oid), strpos(pg_get_indexdef(c.oid), ' USING ')), c.relfilenode
		  FROM pg_index i
		  JOIN pg_class c ON c.oid = i.indexrelid
		  LEFT JOIN pg_inherits h ON h.inhrelid = c.oid
		  LEFT JOIN pg_class p ON p.oid = h.inhparent
		 WHERE i.indrelid = $1::regclass`, pgx.Identifier{f.schema, table}.Sanitize())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]retypeIndex{}
	for rows.Next() {
		var name string
		var r retypeIndex
		require.NoError(t, rows.Scan(&name, &r.oid, &r.valid, &r.unique, &r.attachedTo, &r.usingClause, &r.filenode))
		out[name] = r
	}
	require.NoError(t, rows.Err())
	return out
}

// attachedOne returns the partition's index attached to a partitioned
// index: the root's for a leaf under the root, events_2027's own for a
// leaf under it.
func attachedOne(t *testing.T, indexes map[string]retypeIndex) retypeIndex {
	t.Helper()
	for _, r := range indexes {
		if r.attachedTo != "" {
			return r
		}
	}
	require.FailNow(t, "no attached index")
	return retypeIndex{}
}

// Every leaf, the one under the root and the two under events_2027, gets a
// valid unique copy attached to nothing, under the derived name, with the
// definition of the index attached there; the partitioned index and what is
// attached to it are left as they were. A rerun finds every copy and builds
// none.
func TestBuildRetypeIndexCopiesCopiesEveryLeafsIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)

		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		tracker.Start(3, progress.OperationAdmitting)
		tracker.StartStep(2, progress.OperationConcurrentIndex, "ALTER TABLE events ALTER COLUMN code TYPE varchar(20)")

		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, tracker)
		require.NoError(t, err)
		snapshot, err := tracker.Progress(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 2, snapshot.Step, "the copies report as the run's step")
		assert.Equal(t, 3, snapshot.TotalSteps, "the copies add no steps to the run")

		var leaves []string
		for _, cp := range copies {
			leaves = append(leaves, cp.partition.name)
			assert.True(t, cp.built, cp.partition.name)
			indexes := f.retypeIndexes(t, cp.partition.name)
			name := retypeCopyName(f.schema, "events_code_day_key", f.tableOID(t, cp.partition.name))
			assert.Equal(t, name, cp.index.name)
			copied, ok := indexes[name]
			require.True(t, ok, "the copy is on %s", cp.partition.name)
			attached := attachedOne(t, indexes)
			assert.Equal(t, retypeIndex{oid: cp.index.oid, valid: true, unique: true, usingClause: attached.usingClause, filenode: copied.filenode}, copied)
			assert.Len(t, indexes, 2, "the attached index and its copy")
		}
		assert.ElementsMatch(t, []string{"events_2026", "events_2027_eu", "events_2027_rest"}, leaves)
		assert.Equal(t, "events_2026", leaves[0], "the leaf under the root comes first")

		again, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		require.Len(t, again, len(copies))
		for i, cp := range again {
			assert.False(t, cp.built, cp.partition.name)
			assert.Equal(t, copies[i].index.oid, cp.index.oid)
		}
	})
}

// The copies are what the retype attaches in place of the rebuilt indexes:
// with the partitioned index dropped, the column widened, and the index
// created again ON ONLY at both levels, each copy attaches and keeps its
// storage file, so nothing was rebuilt, and the partitioned index is valid
// and still unique.
func TestBuildRetypeIndexCopiesAttachUnderTheRecreatedIndexWithoutARebuild(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		filenodes := map[string]uint32{}
		for _, cp := range copies {
			filenodes[cp.index.name] = f.retypeIndexes(t, cp.partition.name)[cp.index.name].filenode
		}

		var swap strings.Builder
		swap.WriteString(`
			BEGIN;
			DROP INDEX %[1]s.events_code_day_key;
			ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20);
			CREATE UNIQUE INDEX events_code_day_key ON ONLY %[1]s.events (code, region, day);
			CREATE UNIQUE INDEX events_2027_code_day_key ON ONLY %[1]s.events_2027 (code, region, day);
			ALTER INDEX %[1]s.events_code_day_key ATTACH PARTITION %[1]s.events_2027_code_day_key;`)
		for _, cp := range copies {
			parent := "events_code_day_key"
			if cp.partition.name != "events_2026" {
				parent = "events_2027_code_day_key"
			}
			swap.WriteString("\nALTER INDEX %[1]s." + parent + " ATTACH PARTITION %[1]s." + cp.index.name + ";")
		}
		swap.WriteString("\nCOMMIT;")
		f.exec(t, swap.String())

		for _, cp := range copies {
			after := f.retypeIndexes(t, cp.partition.name)[cp.index.name]
			assert.Equal(t, filenodes[cp.index.name], after.filenode, "the copy on %s kept its storage", cp.partition.name)
			assert.NotEmpty(t, after.attachedTo)
		}
		root := f.retypeIndexes(t, "events")["events_code_day_key"]
		assert.True(t, root.valid)
		assert.True(t, root.unique)
		_, err = f.pool.Exec(t.Context(), `INSERT INTO `+pgx.Identifier{f.schema, "events"}.Sanitize()+` VALUES (4, 'a', 'eu', '2027-03-01')`)
		require.Error(t, err, "the recreated index still enforces uniqueness")
	})
}

// An invalid index under a copy's derived name, with the copy's definition,
// is the debris of a build that did not finish. The run proves it
// abandoned, drops it, and builds the copy again under the same name.
func TestBuildRetypeIndexCopiesRecoversTheDebrisOfAStoppedBuild(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		name := retypeCopyName(f.schema, "events_code_day_key", f.tableOID(t, "events_2026"))
		f.exec(t, `CREATE UNIQUE INDEX `+name+` ON %[1]s.events_2026 (code, region, day);
			UPDATE pg_catalog.pg_index SET indisvalid = false WHERE indexrelid = '%[1]s.`+name+`'::regclass`)
		debris := f.retypeIndexes(t, "events_2026")[name]
		require.False(t, debris.valid)

		copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)

		copied := f.retypeIndexes(t, "events_2026")[name]
		assert.True(t, copied.valid)
		assert.NotEqual(t, debris.oid, copied.oid, "the debris was dropped and the copy built again")
		assert.Equal(t, copied.oid, copies[0].index.oid)
		assert.True(t, copies[0].built)
	})
}

// A relation that is not the copy holding a copy's name is left to its
// owner: the run is refused with the name-taken error and builds nothing.
// The name is held on the last leaf, so the two leaves before it would
// have been built had the names not all been judged first.
func TestBuildRetypeIndexCopiesRefusesANameHeldByAnotherRelation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		name := retypeCopyName(f.schema, "events_code_day_key", f.tableOID(t, "events_2027_rest"))
		f.exec(t, `CREATE TABLE %[1]s.`+name+` (id bigint)`)

		_, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.ErrorIs(t, err, ErrPartitionedIndexNameTaken)
		for _, leaf := range []string{"events_2026", "events_2027_eu", "events_2027_rest"} {
			for idx := range f.retypeIndexes(t, leaf) {
				assert.False(t, strings.HasPrefix(idx, retypeCopyNamePrefix), "no copy on %s", leaf)
			}
		}
	})
}

// Indexes the retype cannot copy partition by partition are refused before
// anything is built: a constraint's index, whose partitions' indexes back
// constraints a copy would not; a partitioned index left invalid by a build
// that did not finish, which some partition has no index attached under;
// and a plain table's index.
func TestBuildRetypeIndexCopiesRefusesIndexesItCannotCopy(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			ALTER TABLE %[1]s.events ADD CONSTRAINT events_pkey PRIMARY KEY (id, region, day);
			CREATE INDEX events_id_idx ON ONLY %[1]s.events (id);
			CREATE TABLE %[1]s.notes (
				id bigint,
				body text
			);
			CREATE INDEX notes_body_idx ON %[1]s.notes (body)`)

		for _, index := range []string{"events_pkey", "events_id_idx", "notes_body_idx"} {
			_, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, index, attachIndexBudget, nil)
			require.ErrorIs(t, err, ErrRetypeIndexShape, index)
		}
		for idx := range f.retypeIndexes(t, "events_2026") {
			assert.False(t, strings.HasPrefix(idx, retypeCopyNamePrefix), "no copy was built")
		}
	})
}

// events_2027's own partitioned index, attached under the root's, is
// refused: copies of it would cover only events_2027's leaves, under names
// a run on the root's index does not look for.
func TestBuildRetypeIndexCopiesRefusesAPartitionedIndexAttachedToAnother(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		sub := attachedOne(t, f.retypeIndexes(t, "events_2027"))
		var subName string
		require.NoError(t, f.pool.QueryRow(t.Context(),
			`SELECT relname FROM pg_catalog.pg_class WHERE oid = $1`, sub.oid).Scan(&subName))

		_, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, subName, attachIndexBudget, nil)
		require.ErrorIs(t, err, ErrRetypeIndexShape)
		for _, leaf := range []string{"events_2027_eu", "events_2027_rest"} {
			for idx := range f.retypeIndexes(t, leaf) {
				assert.False(t, strings.HasPrefix(idx, retypeCopyNamePrefix), "no copy on %s", leaf)
			}
		}
	})
}

// Two partitioned indexes on one table copy to different names on every
// partition, so the second index's run builds copies of its own instead of
// finding the first's.
func TestBuildRetypeIndexCopiesNamesTwoIndexesOnOnePartitionApart(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `CREATE INDEX events_code_idx ON %[1]s.events (code)`)

		first, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		second, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_idx", attachIndexBudget, nil)
		require.NoError(t, err)

		require.Len(t, second, len(first))
		for i := range first {
			assert.NotEqual(t, first[i].index.name, second[i].index.name, first[i].partition.name)
			assert.True(t, second[i].built, "the second index's copy on %s is its own", first[i].partition.name)
		}
	})
}

// Two partitioned indexes named idx, one on the root and one created
// directly on events_2027 in another schema, both cover the leaf
// events_2027_eu there. The schema is part of the copy's name, so each
// index's run builds its own copy on that leaf.
func TestBuildRetypeIndexCopiesNamesSameNamedIndexesInTwoSchemasApart(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		other := testutil.NewSchema(t, f.pool)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				code varchar(10) NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE `+other+`.events_2027 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')
				PARTITION BY LIST (region);
			CREATE TABLE `+other+`.events_2027_eu PARTITION OF `+other+`.events_2027
				FOR VALUES IN ('eu');
			CREATE INDEX idx ON %[1]s.events (code, day);
			CREATE INDEX idx ON `+other+`.events_2027 (code, day)`)

		root, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "idx", attachIndexBudget, nil)
		require.NoError(t, err)
		sub, err := buildRetypeIndexCopies(t.Context(), f.pool, other, "idx", attachIndexBudget, nil)
		require.NoError(t, err)

		require.Len(t, root, 1)
		require.Len(t, sub, 1)
		assert.Equal(t, root[0].partition.oid, sub[0].partition.oid, "both copy events_2027_eu")
		assert.NotEqual(t, root[0].index.name, sub[0].index.name)
		assert.True(t, sub[0].built, "the second index's copy is its own")
	})
}

// A foreign table in the tree refuses the run before any copy is built. The
// index is not unique because a unique one stops the server from creating
// the foreign partition at all.
func TestBuildRetypeIndexCopiesRefusesAForeignTablePartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			DROP INDEX %[1]s.events_code_day_key;
			CREATE INDEX events_code_idx ON %[1]s.events (code)`)
		wrapper := "fdw_" + f.schema
		f.exec(t, `CREATE FOREIGN DATA WRAPPER fdw_%[1]s`)
		t.Cleanup(func() {
			_, err := f.pool.Exec(context.WithoutCancel(t.Context()), `DROP FOREIGN DATA WRAPPER IF EXISTS `+wrapper+` CASCADE`)
			assert.NoError(t, err)
		})
		f.exec(t, `CREATE SERVER srv_%[1]s FOREIGN DATA WRAPPER fdw_%[1]s`)
		f.exec(t, `
			CREATE FOREIGN TABLE %[1]s.events_2028 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')
				SERVER srv_%[1]s`)

		_, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_idx", attachIndexBudget, nil)
		require.ErrorIs(t, err, ErrForeignTablePartition)
		for idx := range f.retypeIndexes(t, "events_2026") {
			assert.False(t, strings.HasPrefix(idx, retypeCopyNamePrefix), "no copy was built")
		}
	})
}

// A partition whose detach did not finish refuses the run before any copy
// is built.
func TestBuildRetypeIndexCopiesRefusesAPartitionWhoseDetachDidNotFinish(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			UPDATE pg_catalog.pg_inherits
			   SET inhdetachpending = true
			 WHERE inhrelid = '%[1]s.events_2027_eu'::regclass`)

		_, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.ErrorIs(t, err, ErrPartitionDetachPending)
		for idx := range f.retypeIndexes(t, "events_2026") {
			assert.False(t, strings.HasPrefix(idx, retypeCopyNamePrefix), "no copy was built")
		}
	})
}

// An index whose leaf indexes are in a tablespace is refused: a copy is
// built from a definition that names no tablespace, so after the swap the
// leaf's index would stand in the default one.
func TestBuildRetypeIndexCopiesRefusesAnIndexInATablespace(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		tablespace := testutil.NewTablespace(t, f.pool, f.schema)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			CREATE INDEX events_code_idx ON %[1]s.events (code, day)
				TABLESPACE `+tablespace)

		_, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_idx", attachIndexBudget, nil)
		require.ErrorIs(t, err, ErrRetypeIndexShape)
		for idx := range f.retypeIndexes(t, "events_2026") {
			assert.False(t, strings.HasPrefix(idx, retypeCopyNamePrefix), "no copy was built")
		}
	})
}

// A session whose default_tablespace names a tablespace other than the
// database's is refused: every copy would be built there while the leaf
// indexes it replaces are in the database's default tablespace. Set to the
// database's own default tablespace, the same session builds every copy.
func TestBuildRetypeIndexCopiesRefusesASessionDefaultTablespace(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		tablespace := testutil.NewTablespace(t, f.pool, f.schema)
		f.exec(t, eventsRetypeTree)
		poolWithDefault := func(defaultTablespace string) *pgxpool.Pool {
			u, err := url.Parse(f.url)
			require.NoError(t, err)
			q := u.Query()
			q.Set("options", "-cdefault_tablespace="+defaultTablespace)
			u.RawQuery = q.Encode()
			pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: u.String()})
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			return pool
		}

		_, err := buildRetypeIndexCopies(t.Context(), poolWithDefault(tablespace), f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.ErrorIs(t, err, ErrRetypeIndexShape)
		for idx := range f.retypeIndexes(t, "events_2026") {
			assert.False(t, strings.HasPrefix(idx, retypeCopyNamePrefix), "no copy was built")
		}

		copies, err := buildRetypeIndexCopies(t.Context(), poolWithDefault("pg_default"), f.schema, "events_code_day_key", attachIndexBudget, nil)
		require.NoError(t, err)
		assert.Len(t, copies, 3)
	})
}
