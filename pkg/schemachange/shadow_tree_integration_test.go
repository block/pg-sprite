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
// role on a long-lived database.
type shadowTreeFixture struct {
	pool   *pgxpool.Pool
	schema string
	owner  string
}

func newShadowTreeFixture(t *testing.T) shadowTreeFixture {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var owner string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT current_user`).Scan(&owner))
	return shadowTreeFixture{pool: pool, schema: testutil.NewSchema(t, pool), owner: owner}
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

	tree, err := buildShadowTree(t.Context(), tx, f.schema, "orders", f.owner)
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
	reader := f.schema + "_reader"
	_, err := f.pool.Exec(t.Context(), `CREATE ROLE `+reader)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+reader+"; DROP ROLE "+reader)
		assert.NoError(t, err)
	})
	f.exec(t, `ALTER DEFAULT PRIVILEGES IN SCHEMA %[1]s GRANT SELECT ON TABLES TO %[1]s_reader`)
	tx := f.begin(t)

	tree, err := buildShadowTree(t.Context(), tx, f.schema, "orders", f.owner)
	require.NoError(t, err)

	got := map[string]string{}
	for _, p := range tree.partitions {
		var identity, comment string
		var readable bool
		require.NoError(t, tx.QueryRow(t.Context(), `
			SELECT relreplident::text, COALESCE(obj_description(oid, 'pg_class'), ''), has_table_privilege($2, oid, 'SELECT')
			  FROM pg_class WHERE oid = $1`, p.shadowOID, reader).Scan(&identity, &comment, &readable))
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
	f.exec(t, `GRANT SELECT (region) ON %s.orders_low TO PUBLIC`)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, f.schema, "orders", f.owner)
	refusal, ok := errors.AsType[*RefusalError](err)
	require.True(t, ok, "a refusal: %v", err)
	assert.Equal(t, CauseShadowPartitionLocal, refusal.Cause)
	s := f.schema
	assert.Equal(t, "partition "+s+".orders_low has CHECK constraint orders_low_positive, grants on column region, index orders_low_region; "+
		"partition "+s+".orders_mid_eu has default on column note; "+
		"partition "+s+".orders_rest has storage parameters; "+
		"a shadow partition has only what its parent gives it", refusal.Detail)

	var created int
	require.NoError(t, tx.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname LIKE '\_pgsprite\_%'`, f.schema).Scan(&created))
	assert.Zero(t, created, "nothing is created before the refusal")
}

// A relation already wearing a shadow partition's name is a shadow this
// build did not create, so the build refuses it rather than build beside
// it.
func TestBuildShadowTreeRefusesAnExistingShadowPartition(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	f.exec(t, `CREATE TABLE %s.`+ShadowName(f.schema, "orders_mid_eu")+` (id bigint)`)
	tx := f.begin(t)

	_, err := buildShadowTree(t.Context(), tx, f.schema, "orders", f.owner)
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
	tree, err := buildShadowTree(t.Context(), tx, f.schema, "orders", f.owner)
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
