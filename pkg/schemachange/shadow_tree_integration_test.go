package schemachange

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// shadowTreeFixture is a throwaway schema on a superuser pool, which owns
// everything it creates, so the tree build runs as the owner. owner is the
// role the pool connects as: postgres on a test container, the configured
// role on a long-lived database. reader is a throwaway role a test grants
// to or hands a partition to; it is created before the schema, so the
// schema, and everything granted to it there, is dropped first.
type shadowTreeFixture struct {
	pool   *pgxpool.Pool
	schema string
	owner  string
	reader string
}

func newShadowTreeFixture(t *testing.T) shadowTreeFixture {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var owner string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT current_user`).Scan(&owner))
	reader := testutil.NewRole(t, pool, "")
	return shadowTreeFixture{pool: pool, schema: testutil.NewSchema(t, pool), owner: owner, reader: reader}
}

// shadowTreeRemedy ends every shadow-partition-local detail: why the
// partition is refused and what the operator changes before running again.
const shadowTreeRemedy = "a shadow partition has only what its parent gives it, " +
	"so give the root what the partitions carry, or remove it from them, then run the schema change again"

// requirePartitionLocal asserts that err is a shadow-partition-local
// refusal with detail.
func requirePartitionLocal(t *testing.T, err error, detail string) {
	t.Helper()
	refusal, ok := errors.AsType[*RefusalError](err)
	require.True(t, ok, "a refusal: %v", err)
	assert.Equal(t, CauseShadowPartitionLocal, refusal.Cause)
	assert.Equal(t, detail, refusal.Detail)
}

// countShadows counts the relations in the fixture schema wearing the
// engine's shadow prefix, as tx sees them.
func (f shadowTreeFixture) countShadows(t *testing.T, tx pgx.Tx) int {
	t.Helper()
	var created int
	require.NoError(t, tx.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname LIKE '\_pgsprite\_%'`, f.schema).Scan(&created))
	return created
}

// exec runs DDL with %s standing for the fixture schema.
func (f shadowTreeFixture) exec(t *testing.T, ddl string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(ddl, f.schema))
	require.NoError(t, err)
}

// begin opens a transaction the test rolls back, so every shadow it builds
// is gone when the test ends.
func (f shadowTreeFixture) begin(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := tx.Rollback(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("roll back shadow tree transaction: %v", err)
		}
	})
	return tx
}

// ordersTree is a two-level tree: a range root with a DEFAULT partition
// and a list sub-partitioned partition, a primary key and a plain index on
// the root, which PostgreSQL clones onto every partition.
const ordersTree = `
	CREATE TABLE %[1]s.orders (
		id bigint NOT NULL,
		region text NOT NULL,
		note text DEFAULT 'none',
		PRIMARY KEY (id, region)
	) PARTITION BY RANGE (id);
	CREATE INDEX orders_note ON %[1]s.orders (note);
	CREATE TABLE %[1]s.orders_low PARTITION OF %[1]s.orders
		FOR VALUES FROM (0) TO (100);
	CREATE TABLE %[1]s.orders_mid PARTITION OF %[1]s.orders
		FOR VALUES FROM (100) TO (200)
		PARTITION BY LIST (region);
	CREATE TABLE %[1]s.orders_mid_eu PARTITION OF %[1]s.orders_mid
		FOR VALUES IN ('eu');
	CREATE TABLE %[1]s.orders_rest PARTITION OF %[1]s.orders
		DEFAULT`

// The shadow tree mirrors the source tree partition for partition: the same
// bounds, the DEFAULT partition, the sub-partition's own key, and the
// root's indexes cloned onto every shadow partition. A row written through
// the shadow root lands in the shadow of the partition the source routes it
// to, and a statement run on the shadow root reaches every shadow
// partition, which is how the user's schema change will reach them.
func TestBuildShadowTreeMirrorsTheSourceTree(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	tx := f.begin(t)

	tree, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	require.NoError(t, err)

	assert.Equal(t, ShadowName(f.schema, "orders"), tree.shadowRoot)
	var got []string
	for _, p := range tree.partitions {
		got = append(got, fmt.Sprintf("%s under %s: %s %s", p.source, p.parent, p.bound, p.partitionKey))
		assert.Equal(t, ShadowName(f.schema, p.source), p.shadow)
	}
	assert.Equal(t, []string{
		"orders_low under orders: FOR VALUES FROM ('0') TO ('100') ",
		"orders_mid under orders: FOR VALUES FROM ('100') TO ('200') LIST (region)",
		"orders_rest under orders: DEFAULT ",
		"orders_mid_eu under orders_mid: FOR VALUES IN ('eu') ",
	}, got, "parents before their partitions, by name within a level")

	for _, p := range tree.partitions {
		var sourceIndexes, shadowIndexes int
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT count(*) FROM pg_index WHERE indrelid = $1`, p.sourceOID).Scan(&sourceIndexes))
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT count(*) FROM pg_index WHERE indrelid = $1`, p.shadowOID).Scan(&shadowIndexes))
		assert.Equal(t, 2, sourceIndexes, "the key's and orders_note's clones on %s", p.source)
		assert.Equal(t, sourceIndexes, shadowIndexes, "shadow of %s", p.source)
	}

	shadowRoot := pgx.Identifier{f.schema, tree.shadowRoot}.Sanitize()
	_, err = tx.Exec(t.Context(), `INSERT INTO `+shadowRoot+` (id, region) VALUES (150, 'eu'), (7, 'us'), (900, 'us')`)
	require.NoError(t, err)
	landed := map[string]string{}
	rows, err := tx.Query(t.Context(), `SELECT tableoid::regclass::text, id FROM `+shadowRoot+` ORDER BY id`)
	require.NoError(t, err)
	for rows.Next() {
		var relation string
		var id int64
		require.NoError(t, rows.Scan(&relation, &id))
		landed[fmt.Sprint(id)] = relation
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]string{
		"7":   f.schema + "." + ShadowName(f.schema, "orders_low"),
		"150": f.schema + "." + ShadowName(f.schema, "orders_mid_eu"),
		"900": f.schema + "." + ShadowName(f.schema, "orders_rest"),
	}, landed)
	var note string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT note FROM `+shadowRoot+` WHERE id = 7`).Scan(&note))
	assert.Equal(t, "none", note, "the root's column default reached the shadow partitions")

	_, err = tx.Exec(t.Context(), `ALTER TABLE `+shadowRoot+` ADD COLUMN note_len int GENERATED ALWAYS AS (length(note)) STORED`)
	require.NoError(t, err)
	var withColumn int
	require.NoError(t, tx.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_partition_tree($1::regclass) t
		JOIN pg_attribute a ON a.attrelid = t.relid AND a.attname = 'note_len'`, shadowRoot).Scan(&withColumn))
	assert.Equal(t, 5, withColumn, "the shadow root and its four partitions")
}

// CREATE TABLE ... PARTITION OF gives a shadow partition DEFAULT replica
// identity, no comment, and the grants the owner's default privileges name,
// so the build gives each shadow partition, at every depth, its source
// partition's: orders_low's FULL replica identity, which a decoder reads
// its old rows by, and orders_mid_eu's comment. The default privileges,
// set after the source tree was created, would grant a reader SELECT on
// every shadow partition; the build resets each to its source partition's
// grants, which give the reader nothing.
func TestBuildShadowTreeMirrorsEachPartitionsReplicaIdentityCommentAndGrants(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `ALTER TABLE %s.orders_low REPLICA IDENTITY FULL`)
	f.exec(t, `COMMENT ON TABLE %s.orders_mid_eu IS 'orders shipped to the EU'`)
	f.exec(t, `ALTER DEFAULT PRIVILEGES IN SCHEMA %s GRANT SELECT ON TABLES TO `+f.reader)
	tx := f.begin(t)

	tree, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	require.NoError(t, err)

	got := map[string]string{}
	for _, p := range tree.partitions {
		var identity, comment string
		var readable bool
		require.NoError(t, tx.QueryRow(t.Context(), `
			SELECT relreplident::text, COALESCE(obj_description(oid, 'pg_class'), ''), has_table_privilege($2, oid, 'SELECT')
			  FROM pg_class WHERE oid = $1`, p.shadowOID, f.reader).Scan(&identity, &comment, &readable))
		got[p.source] = fmt.Sprintf("identity %s, comment %q, reader may select: %t", identity, comment, readable)
	}
	assert.Equal(t, map[string]string{
		"orders_low":    `identity f, comment "", reader may select: false`,
		"orders_mid":    `identity d, comment "", reader may select: false`,
		"orders_mid_eu": `identity d, comment "orders shipped to the EU", reader may select: false`,
		"orders_rest":   `identity d, comment "", reader may select: false`,
	}, got)
}

// A partition carrying something of its own that its shadow partition would
// not get from the shadow parent is refused before anything is created,
// naming every partition and what it carries, so the swap never puts a
// partition without it in its place.
func TestBuildShadowTreeRefusesWhatAPartitionCarriesOfItsOwn(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `CREATE INDEX orders_low_region ON %s.orders_low (region)`)
	f.exec(t, `ALTER TABLE %s.orders_low ADD CONSTRAINT orders_low_positive CHECK (id >= 0)`)
	f.exec(t, `ALTER TABLE %s.orders_mid_eu ALTER COLUMN note SET DEFAULT 'eu'`)
	f.exec(t, `ALTER TABLE %s.orders_rest SET (fillfactor = 70)`)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	s := f.schema
	requirePartitionLocal(t, err, "partition "+s+".orders_low has CHECK constraint orders_low_positive, index orders_low_region; "+
		"partition "+s+".orders_mid_eu has default on column note; "+
		"partition "+s+".orders_rest has storage parameters; "+shadowTreeRemedy)
	assert.Zero(t, f.countShadows(t, tx), "nothing is created before the refusal")
}

// A partition's own NOT NULL, its row-level security, and a policy on a
// partition that does not enable row-level security are each refused: a
// shadow partition gets NOT NULL only from its parent and no policy at all.
func TestBuildShadowTreeRefusesNotNullAndRowSecurityOfAPartition(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `ALTER TABLE %s.orders_low ALTER COLUMN note SET NOT NULL`)
	f.exec(t, `ALTER TABLE %s.orders_rest ENABLE ROW LEVEL SECURITY`)
	f.exec(t, `CREATE POLICY mid_only ON %s.orders_mid USING (true)`)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	s := f.schema
	requirePartitionLocal(t, err, "partition "+s+".orders_low has NOT NULL on column note; "+
		"partition "+s+".orders_mid has row-level security; "+
		"partition "+s+".orders_rest has row-level security; "+shadowTreeRemedy)
}

// Each of these is kept per table by the plain route's fidelity snapshot,
// and a shadow partition created under its shadow parent has none of them,
// so a partition that carries one alone is refused before anything is
// created.
func TestBuildShadowTreeRefusesTableMetadataOfAPartition(t *testing.T) {
	for _, c := range []struct {
		name, ddl, carries string
	}{{
		name:    "column comment",
		ddl:     `COMMENT ON COLUMN %s.orders_low.note IS 'free text'`,
		carries: "a comment on a column",
	}, {
		name:    "replica identity nothing",
		ddl:     `ALTER TABLE %s.orders_low REPLICA IDENTITY NOTHING`,
		carries: "a replica identity other than DEFAULT or FULL",
	}, {
		name:    "TOAST storage parameters",
		ddl:     `ALTER TABLE %s.orders_low SET (toast.autovacuum_enabled = false)`,
		carries: "TOAST storage parameters",
	}, {
		name:    "column storage",
		ddl:     `ALTER TABLE %s.orders_low ALTER COLUMN note SET STORAGE EXTERNAL`,
		carries: "storage on column note",
	}, {
		name:    "column compression",
		ddl:     `ALTER TABLE %s.orders_low ALTER COLUMN note SET COMPRESSION pglz`,
		carries: "compression on column note",
	}, {
		name:    "column statistics target",
		ddl:     `ALTER TABLE %s.orders_low ALTER COLUMN note SET STATISTICS 1000`,
		carries: "statistics target on column note",
	}, {
		name: "extended statistics object",
		ddl: `
			CREATE STATISTICS %[1]s.orders_low_dep (dependencies)
				ON note, region
				FROM %[1]s.orders_low`,
		carries: "statistics object orders_low_dep",
	}} {
		t.Run(c.name, func(t *testing.T) {
			f := newShadowTreeFixture(t)
			f.exec(t, ordersTree)
			f.exec(t, c.ddl)
			tx := f.begin(t)

			_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
			requirePartitionLocal(t, err, "partition "+f.schema+".orders_low has "+c.carries+"; "+shadowTreeRemedy)
			assert.Zero(t, f.countShadows(t, tx), "nothing is created before the refusal")
		})
	}
}

// The shadow tree is created by one role, so a partition owned by another
// role than the root's would change owner at the swap; it is refused, even
// though the role building the tree owns the root.
func TestBuildShadowTreeRefusesAPartitionOwnedByAnotherRole(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `ALTER TABLE %s.orders_low OWNER TO `+f.reader)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	requirePartitionLocal(t, err, "partition "+f.schema+".orders_low has an owner other than the root's; "+shadowTreeRemedy)
}

// The build gives each shadow partition its source partition's table
// grants, so orders_mid_eu's grant and orders_rest's privilege revoked from
// the owner are carried; a grant on one of a partition's columns is not,
// and is refused once the tree is built and its grants compared. The
// refusal leaves the shadows only in the transaction, which the caller
// rolls back.
func TestBuildShadowTreeRefusesColumnGrantsOnAPartition(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `GRANT SELECT ON %s.orders_mid_eu TO `+f.reader)
	f.exec(t, `GRANT SELECT (id) ON %s.orders_low TO `+f.reader)
	f.exec(t, `REVOKE DELETE ON %s.orders_rest FROM `+pgx.Identifier{f.owner}.Sanitize())
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	s := f.schema
	requirePartitionLocal(t, err, "partition "+s+".orders_low has grants that differ from its shadow partition's; "+shadowTreeRemedy)
}

// A grant revoked again leaves a partition's recorded grants non-empty but
// its effective grants the default, which its shadow partition has too, so
// the tree builds.
func TestBuildShadowTreeBuildsATreeWhoseGrantWasRevokedAgain(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `GRANT SELECT ON %s.orders_low TO `+f.reader)
	f.exec(t, `REVOKE SELECT ON %s.orders_low FROM `+f.reader)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	require.NoError(t, err)
}

// A schema whose default privileges grant every new table to a role gives
// each shadow partition the grants it gave its source partition, so the
// tree builds although every partition has grants.
func TestBuildShadowTreeBuildsATreeInASchemaWithDefaultPrivileges(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, `ALTER DEFAULT PRIVILEGES IN SCHEMA %s GRANT SELECT ON TABLES TO `+f.reader)
	f.exec(t, ordersTree)
	tx := f.begin(t)

	tree, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	require.NoError(t, err)
	assert.Len(t, tree.partitions, 4)
	var granted int
	require.NoError(t, tx.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_class c
		WHERE c.oid = ANY ($1) AND has_table_privilege($2, c.oid, 'SELECT')`,
		shadowOIDs(tree), f.reader).Scan(&granted))
	assert.Equal(t, 4, granted, "every shadow partition grants SELECT to the reader")
}

// testTree names a tree root for a build and judges its leaf count with
// admit.
type testTree struct {
	schema, root string
	admit        func(leaves int64) error
}

func (t testTree) Schema() string                    { return t.schema }
func (t testTree) Table() string                     { return t.root }
func (t testTree) AdmitLeafCount(leaves int64) error { return t.admit(leaves) }

// anySizeTree names a tree root admitted at any size, for tests about
// something other than the leaf ceiling.
func anySizeTree(schema, root string) testTree {
	return testTree{schema: schema, root: root, admit: func(int64) error { return nil }}
}

// The build judges the leaves of the list it read, the list it is about to
// mirror, before it creates anything: ordersTree's three leaves are
// counted, orders_mid holding none of its own, and a refusal leaves no
// shadow behind.
func TestBuildShadowTreeJudgesTheLeavesItReadBeforeCreating(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	tx := f.begin(t)
	tooMany := errors.New("more leaves than the ceiling")
	var judged int64
	tree := testTree{schema: f.schema, root: "orders", admit: func(leaves int64) error {
		judged = leaves
		return tooMany
	}}

	_, err := buildShadowTree(t.Context(), tx, tree, f.owner)
	require.ErrorIs(t, err, tooMany)
	assert.Equal(t, int64(3), judged, "orders_low, orders_mid_eu, and orders_rest")
	assert.Zero(t, f.countShadows(t, tx), "nothing is created")
}

// shadowOIDs lists the tree's shadow partitions.
func shadowOIDs(tree shadowTree) []uint32 {
	oids := make([]uint32, len(tree.partitions))
	for i, p := range tree.partitions {
		oids[i] = p.shadowOID
	}
	return oids
}

// A shadow tree whose relations are not owned by the role the caller names
// is refused: the build ran under another role than the source's owner.
func TestBuildShadowTreeRefusesAShadowTreeTheNamedOwnerDoesNotOwn(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), "someone_else")
	refusal, ok := errors.AsType[*RefusalError](err)
	require.True(t, ok, "a refusal: %v", err)
	assert.Equal(t, CauseShadowOwner, refusal.Cause)
}

// A root keyed on a function in the user's schema, with a HASH
// sub-partitioned partition, builds: the key is printed schema-qualified
// under the catalog-only search_path, so the shadow root's key names the
// same function, and each hash partition keeps its modulus and remainder.
func TestBuildShadowTreeMirrorsAFunctionKeyAndHashSubPartitions(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, `
		CREATE FUNCTION %[1]s.bucket(id bigint) RETURNS int
			LANGUAGE sql IMMUTABLE
			RETURN id / 100;
		CREATE TABLE %[1]s.events (
			id bigint NOT NULL,
			body text
		) PARTITION BY RANGE (%[1]s.bucket(id));
		CREATE TABLE %[1]s.events_old PARTITION OF %[1]s.events
			FOR VALUES FROM (0) TO (5);
		CREATE TABLE %[1]s.events_new PARTITION OF %[1]s.events
			FOR VALUES FROM (5) TO (10)
			PARTITION BY HASH (id);
		CREATE TABLE %[1]s.events_new_0 PARTITION OF %[1]s.events_new
			FOR VALUES WITH (MODULUS 2, REMAINDER 0);
		CREATE TABLE %[1]s.events_new_1 PARTITION OF %[1]s.events_new
			FOR VALUES WITH (MODULUS 2, REMAINDER 1)`)
	tx := f.begin(t)

	tree, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "events"), f.owner)
	require.NoError(t, err)

	var got []string
	for _, p := range tree.partitions {
		got = append(got, fmt.Sprintf("%s under %s: %s %s", p.source, p.parent, p.bound, p.partitionKey))
	}
	assert.Equal(t, []string{
		"events_new under events: FOR VALUES FROM (5) TO (10) HASH (id)",
		"events_old under events: FOR VALUES FROM (0) TO (5) ",
		"events_new_0 under events_new: FOR VALUES WITH (modulus 2, remainder 0) ",
		"events_new_1 under events_new: FOR VALUES WITH (modulus 2, remainder 1) ",
	}, got)
	var sourceKey, shadowKey string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT pg_get_partkeydef($1), pg_get_partkeydef($2)`,
		tree.rootOID, tree.shadowRootOID).Scan(&sourceKey, &shadowKey))
	assert.Equal(t, "RANGE ("+f.schema+".bucket(id))", shadowKey)
	assert.Equal(t, sourceKey, shadowKey)
}

// LIKE does not carry a table's tablespace, so the shadow root is created
// in the root's, and every shadow partition, created without one, lands in
// it as its source partition did.
func TestBuildShadowTreeKeepsTheRootTablespace(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	f := newShadowTreeFixture(t)
	tablespace := testutil.NewTablespace(t, f.pool, f.schema)
	f.exec(t, `
		CREATE TABLE %[1]s.orders (
			id bigint NOT NULL,
			note text
		) PARTITION BY RANGE (id) TABLESPACE `+tablespace+`;
		CREATE TABLE %[1]s.orders_low PARTITION OF %[1]s.orders
			FOR VALUES FROM (0) TO (100);
		CREATE TABLE %[1]s.orders_high PARTITION OF %[1]s.orders
			FOR VALUES FROM (100) TO (200)`)
	tx := f.begin(t)

	tree, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	require.NoError(t, err)

	var places []string
	require.NoError(t, tx.QueryRow(t.Context(), `
		SELECT array_agg(COALESCE(ts.spcname::text, '<default>') ORDER BY c.relname)
		FROM pg_partition_tree($1::oid::regclass) t
		JOIN pg_class c ON c.oid = t.relid
		LEFT JOIN pg_tablespace ts ON ts.oid = c.reltablespace`, tree.shadowRootOID).Scan(&places))
	assert.Equal(t, []string{tablespace, tablespace, tablespace}, places, "the shadow root and both shadow partitions")
}

// A relation already wearing a shadow partition's name is a shadow this
// build did not create, so the build refuses it rather than build beside
// it.
func TestBuildShadowTreeRefusesAnExistingShadowPartition(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `CREATE TABLE %s.`+ShadowName(f.schema, "orders_mid_eu")+` (id bigint)`)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	require.ErrorIs(t, err, ErrShadowExists)
}

// The proof is read again after the user's statement runs on the shadow
// root: a shadow tree that still mirrors the source re-proves as it was,
// and one that lost a shadow partition since the build fails closed, so a
// statement that changed the shadow tree's shape cannot leave a leaf
// without its pair.
func TestReproveShadowTreeRefusesAShadowTreeThatChanged(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	tx := f.begin(t)
	tree, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, "orders"), f.owner)
	require.NoError(t, err)

	again, err := reproveShadowTree(t.Context(), tx, tree, f.owner)
	require.NoError(t, err)
	assert.Equal(t, tree, again)

	_, err = tx.Exec(t.Context(), `ALTER TABLE `+pgx.Identifier{f.schema, tree.shadowRoot}.Sanitize()+
		` DETACH PARTITION `+pgx.Identifier{f.schema, ShadowName(f.schema, "orders_low")}.Sanitize())
	require.NoError(t, err)
	_, err = reproveShadowTree(t.Context(), tx, tree, f.owner)
	require.ErrorIs(t, err, ErrInvariantViolation)
}
