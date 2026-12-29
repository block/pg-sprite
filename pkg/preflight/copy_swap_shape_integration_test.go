package preflight_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// copySwapShapeFixture is a schema and a superuser pool: the superuser is a
// SET-usable member of every role, so the copy-and-swap tier proof is minted
// without provisioning and the tests isolate the shape checks.
type copySwapShapeFixture struct {
	serverURL string
	pool      *pgxpool.Pool
	schema    string
}

func newCopySwapShapeFixture(t *testing.T) copySwapShapeFixture {
	t.Helper()
	serverURL := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return copySwapShapeFixture{serverURL: serverURL, pool: pool, schema: testutil.NewSchema(t, pool)}
}

// exec runs DDL with %s standing for the fixture schema.
func (f copySwapShapeFixture) exec(t *testing.T, ddl string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(ddl, f.schema))
	require.NoError(t, err)
}

// check mints the tier proof and runs the shape check on table.
func (f copySwapShapeFixture) check(t *testing.T, table string) (preflight.CopySwapShape, error) {
	t.Helper()
	role, err := preflight.CheckPrivileges(t.Context(), f.pool, f.schema, table, preflight.Requirement{Tier: preflight.TierCopyAndSwap})
	require.NoError(t, err)
	return preflight.CheckCopySwapShape(t.Context(), f.pool, f.schema, table, role)
}

// A plain table with one bigint primary key and DEFAULT replica identity is
// the shape v1 supports; the proof carries the resolved schema, the key
// column and type, the catalog owner, and the table's catalog OID — the
// identity a consumer handed the table by name checks it against.
func TestCheckCopySwapShapeAcceptsSingleIntegerKey(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY,
			note text
		)`)

	target, err := f.check(t, "orders")
	require.NoError(t, err)
	assert.Equal(t, f.schema, target.Schema())
	assert.Equal(t, "orders", target.Table())
	assert.Equal(t, "id", target.PKColumn())
	assert.Equal(t, preflight.PKBigint, target.PKType())
	assert.NotEmpty(t, target.OwnerRole())

	var oid uint32
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT $1::regclass::oid`, f.schema+".orders").Scan(&oid))
	assert.Equal(t, oid, target.OID())
}

// REPLICA IDENTITY FULL is the other supported identity: every decoded
// change carries the whole old row, which is a superset of the key.
func TestCheckCopySwapShapeAcceptsReplicaIdentityFull(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.events (
			id integer PRIMARY KEY,
			payload jsonb
		)`)
	f.exec(t, `ALTER TABLE %s.events REPLICA IDENTITY FULL`)

	target, err := f.check(t, "events")
	require.NoError(t, err)
	assert.Equal(t, preflight.PKInteger, target.PKType())
}

// An UNLOGGED source cannot use a permanent LIKE shadow without changing its
// durability at cutover, so the shape gate refuses it.
func TestCheckCopySwapShapeRefusesUnloggedTable(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE UNLOGGED TABLE %s.events (
			id bigint PRIMARY KEY,
			payload jsonb
		)`)

	_, err := f.check(t, "events")
	requireCopySwapCause(t, err, preflight.CopySwapCauseUnlogged)
}

// FORCE ROW LEVEL SECURITY subjects the owner to the table's policies, and
// the copier runs as the owner: its reads of the source would be filtered
// and its writes into the policy-carrying shadow rejected, so the shape gate
// refuses. Enabled-but-not-forced RLS is accepted because the owner bypasses
// it.
func TestCheckCopySwapShapeRefusesForceRowLevelSecurity(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.accounts (
			id bigint PRIMARY KEY,
			balance numeric
		)`)
	f.exec(t, `ALTER TABLE %s.accounts ENABLE ROW LEVEL SECURITY`)
	_, err := f.check(t, "accounts")
	require.NoError(t, err, "enabled row-level security does not bind the owner")

	f.exec(t, `ALTER TABLE %s.accounts FORCE ROW LEVEL SECURITY`)
	_, err = f.check(t, "accounts")
	requireCopySwapCause(t, err, preflight.CopySwapCauseForceRLS)
}

// An unqualified target resolves through search_path and the proof still
// carries the catalog schema, so the shadow's deterministic names never
// depend on the session.
func TestCheckCopySwapShapeResolvesSchemaForUnqualifiedTarget(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.items (
			id smallint PRIMARY KEY
		)`)
	pool := testutil.NewCatalogShadowingPool(t, f.serverURL, f.schema)

	role, err := preflight.CheckPrivileges(t.Context(), pool, "", "items", preflight.Requirement{Tier: preflight.TierCopyAndSwap})
	require.NoError(t, err)
	target, err := preflight.CheckCopySwapShape(t.Context(), pool, "", "items", role)
	require.NoError(t, err)
	assert.Equal(t, f.schema, target.Schema())
	assert.Equal(t, preflight.PKSmallint, target.PKType())
}

func requireCopySwapCause(t *testing.T, err error, want preflight.CopySwapRefusalCause) {
	t.Helper()
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, want, shapeErr.Cause)
	assert.NotEmpty(t, shapeErr.Detail)
}

// A uuid key is outside the integer family the chunker ranges over.
func TestCheckCopySwapShapeRefusesNonIntegerKey(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.sessions (
			id uuid PRIMARY KEY
		)`)

	_, err := f.check(t, "sessions")
	requireCopySwapCause(t, err, preflight.CopySwapCausePKUnsupported)
}

// A composite key has no single chunk column; a table without a primary
// key has none at all. Both report the key-column count that decided it.
func TestCheckCopySwapShapeRefusesCompositeAndMissingKey(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.memberships (
			user_id bigint,
			group_id bigint,
			PRIMARY KEY (user_id, group_id)
		)`)
	f.exec(t, `
		CREATE TABLE %s.heap (
			id bigint,
			note text
		)`)

	_, err := f.check(t, "memberships")
	requireCopySwapCause(t, err, preflight.CopySwapCausePKUnsupported)
	_, err = f.check(t, "heap")
	requireCopySwapCause(t, err, preflight.CopySwapCausePKUnsupported)
}

// A DEFERRABLE primary key is checked at the end of each statement, so one
// statement can move a row onto a key another row still holds and the decoded
// stream no longer has one row per key, which the applier's buffer relies on.
// The server also will not use a deferrable key as the DEFAULT replica
// identity, so every UPDATE on the published table would fail. Both the FULL
// and the DEFAULT identity forms are refused, whichever way the constraint is
// initially timed.
func TestCheckCopySwapShapeRefusesDeferrablePrimaryKey(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.slots_full (
			id bigint PRIMARY KEY DEFERRABLE INITIALLY IMMEDIATE,
			label text
		)`)
	f.exec(t, `ALTER TABLE %s.slots_full REPLICA IDENTITY FULL`)
	f.exec(t, `
		CREATE TABLE %s.slots_default (
			id bigint PRIMARY KEY DEFERRABLE INITIALLY DEFERRED,
			label text
		)`)

	_, err := f.check(t, "slots_full")
	requireCopySwapCause(t, err, preflight.CopySwapCausePKUnsupported)
	_, err = f.check(t, "slots_default")
	requireCopySwapCause(t, err, preflight.CopySwapCausePKUnsupported)
}

// REPLICA IDENTITY NOTHING strips the key from decoded UPDATE and DELETE
// events; a named index is outside v1 even when it is the key's own index,
// and is a cause of its own, naming the index, since other decoders of the
// table may rely on it.
func TestCheckCopySwapShapeRefusesNothingAndIndexReplicaIdentity(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.audit (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `ALTER TABLE %s.audit REPLICA IDENTITY NOTHING`)
	f.exec(t, `
		CREATE TABLE %s.keyed (
			id bigint PRIMARY KEY,
			code text NOT NULL
		)`)
	f.exec(t, `CREATE UNIQUE INDEX keyed_code_idx ON %s.keyed (code)`)
	f.exec(t, `ALTER TABLE %s.keyed REPLICA IDENTITY USING INDEX keyed_code_idx`)

	_, err := f.check(t, "audit")
	requireCopySwapCause(t, err, preflight.CopySwapCauseReplicaIdentity)
	_, err = f.check(t, "keyed")
	requireCopySwapCause(t, err, preflight.CopySwapCauseReplicaIdentityIndex)
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, "replica identity is index keyed_code_idx; DEFAULT or FULL is required", shapeErr.Detail)
}

// requireOnlyCopySwapCause requires a shape refusal with exactly one cause,
// want, whose detail is the given one.
func requireOnlyCopySwapCause(t *testing.T, err error, want preflight.CopySwapRefusalCause, detail string) {
	t.Helper()
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	require.Len(t, shapeErr.Causes, 1, "causes: %+v", shapeErr.Causes)
	assert.Equal(t, want, shapeErr.Causes[0].Cause)
	assert.Equal(t, detail, shapeErr.Causes[0].Detail)
}

// A foreign key in either direction is bound to the table's OID and would
// follow the retained old table through the rename swap. The refusal names
// the key and the table at its other end, and the referencing key is not
// reported again as a generic dependent of the referenced table.
func TestCheckCopySwapShapeRefusesForeignKeysInEitherDirection(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.parents (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.children (
			id bigint PRIMARY KEY,
			parent_id bigint REFERENCES %[1]s.parents (id)
		)`)

	_, err := f.check(t, "parents")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCauseForeignKeys,
		"1 foreign key references the table: children_parent_id_fkey on "+f.schema+".children")
	_, err = f.check(t, "children")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCauseForeignKeys,
		"1 foreign key leaves it: children_parent_id_fkey to "+f.schema+".parents")
}

// A user trigger and a rewrite rule are OID-bound dependents; the
// foreign-key-installed internal triggers are not counted here because the
// foreign-key cause owns them.
func TestCheckCopySwapShapeRefusesTriggersAndRules(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.triggered (
			id bigint PRIMARY KEY,
			updated_at timestamptz
		)`)
	f.exec(t, `
		CREATE FUNCTION %s.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.updated_at := now();
			RETURN NEW;
		END $$`)
	f.exec(t, `CREATE TRIGGER touch_row BEFORE UPDATE ON %s.triggered FOR EACH ROW EXECUTE FUNCTION %[1]s.touch()`)
	f.exec(t, `
		CREATE TABLE %s.ruled (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `CREATE RULE no_delete AS ON DELETE TO %s.ruled DO INSTEAD NOTHING`)

	_, err := f.check(t, "triggered")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCauseTriggers, "the table has 1 user trigger (touch_row)")
	_, err = f.check(t, "ruled")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCauseTriggers, "the table has 1 rule (no_delete)")
}

// A trigger whose function lives in the engine's schema is the engine's
// own and does not refuse the table, so a run that re-proves its table
// while the engine's trigger is in place passes; a user trigger on the
// same table still refuses it. The fixture gets its own database because
// it creates the engine schema.
func TestCheckCopySwapShapeSetsAsideTheEnginesOwnTrigger(t *testing.T) {
	f := newCopySwapShapeFixtureInOwnDatabase(t)
	_, err := f.pool.Exec(t.Context(), `CREATE SCHEMA `+preflight.EngineSchema)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `
		CREATE FUNCTION `+preflight.EngineSchema+`.fence() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RETURN NULL;
		END $$`)
	require.NoError(t, err)
	f.exec(t, `
		CREATE TABLE %s.fenced (
			id bigint PRIMARY KEY,
			updated_at timestamptz
		)`)
	f.exec(t, `CREATE TRIGGER engine_fence BEFORE INSERT ON %s.fenced FOR EACH STATEMENT EXECUTE FUNCTION `+preflight.EngineSchema+`.fence()`)

	_, err = f.check(t, "fenced")
	require.NoError(t, err)

	f.exec(t, `
		CREATE FUNCTION %s.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.updated_at := now();
			RETURN NEW;
		END $$`)
	f.exec(t, `CREATE TRIGGER touch_row BEFORE UPDATE ON %s.fenced FOR EACH ROW EXECUTE FUNCTION %[1]s.touch()`)
	_, err = f.check(t, "fenced")
	requireCopySwapCause(t, err, preflight.CopySwapCauseTriggers)
}

// A partitioned parent, one of its partitions, and both ends of a classic
// inheritance tree are all refused as partitioned.
func TestCheckCopySwapShapeRefusesPartitioningAndInheritance(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.measurements (
			id bigint NOT NULL,
			taken_at date NOT NULL,
			PRIMARY KEY (id, taken_at)
		) PARTITION BY RANGE (taken_at)`)
	f.exec(t, `CREATE TABLE %s.measurements_2026 PARTITION OF %[1]s.measurements FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`)
	f.exec(t, `
		CREATE TABLE %s.base (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.derived (
			extra text
		) INHERITS (%[1]s.base)`)

	for _, table := range []string{"measurements", "measurements_2026", "base"} {
		_, err := f.check(t, table)
		requireCopySwapCause(t, err, preflight.CopySwapCausePartitioned)
	}
	// The inheritance child has no primary key of its own, but the tree
	// membership is decided first so the refusal names the real cause.
	_, err := f.check(t, "derived")
	requireCopySwapCause(t, err, preflight.CopySwapCausePartitioned)
}

// An inheritance parent is refused for its tree alone: its child, which
// the catalog records as a dependent of the parent, is not named a second
// time as a generic dependent.
func TestCheckCopySwapShapeNamesAnInheritanceChildOnce(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.base (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.derived (
			extra text
		) INHERITS (%[1]s.base)`)

	_, err := f.check(t, "base")
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	require.Len(t, shapeErr.Causes, 1, "the child is named by the tree cause only: %v", shapeErr.Causes)
	assert.Equal(t, preflight.CopySwapCausePartitioned, shapeErr.Causes[0].Cause)
}

// A partition tree's root is refused as partitioned and, beside that, for
// each partition the tree copy-and-swap could never rebuild: a foreign
// table, whose rows live on another server, and a partition in another
// schema than the root's, at any depth. A sub-partitioned partition in the
// tree is refused as a partition, naming its root, and for the same tree
// causes, read from that root, so its refusal says the root is refused too. The tree has no primary key, since PostgreSQL
// refuses a foreign partition under a parent with a unique index. The
// wrapper has no handler: defining the foreign table needs none, and
// nothing here reads through it.
func TestCheckCopySwapShapeNamesTheTreeCausesFromTheRoot(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	archive := testutil.NewSchema(t, f.pool)
	wrapper := f.schema + "_fdw"
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`CREATE FOREIGN DATA WRAPPER %[1]s; CREATE SERVER %[1]s FOREIGN DATA WRAPPER %[1]s`, wrapper))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), "DROP FOREIGN DATA WRAPPER IF EXISTS "+wrapper+" CASCADE")
		if err != nil {
			t.Logf("drop foreign data wrapper %s: %v", wrapper, err)
		}
	})

	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint NOT NULL,
			region text NOT NULL
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.events_recent PARTITION OF %[1]s.events FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `
		CREATE TABLE %s.events_old PARTITION OF %[1]s.events
			FOR VALUES FROM (0) TO (1000)
			PARTITION BY LIST (region)`)
	_, err = f.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.events_old_eu PARTITION OF %s.events_old
			FOR VALUES IN ('eu')`, archive, f.schema))
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE FOREIGN TABLE %s.events_old_us PARTITION OF %s.events_old
			FOR VALUES IN ('us')
			SERVER %s`, f.schema, f.schema, wrapper))
	require.NoError(t, err)

	_, err = f.check(t, "events")
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, preflight.CopySwapCausePartitioned, shapeErr.Cause, "the tree cause stays the primary one")
	treeCauses := map[preflight.CopySwapRefusalCause]string{}
	for _, c := range shapeErr.Causes {
		treeCauses[c.Cause] = c.Detail
	}
	assert.Equal(t, "1 partition is a foreign table: "+f.schema+".events_old_us",
		treeCauses[preflight.CopySwapCausePartitionForeign], "found two levels down")
	assert.Equal(t, "1 partition is in another schema than the tree's root: "+archive+".events_old_eu",
		treeCauses[preflight.CopySwapCausePartitionSchema], "found two levels down")
	assert.NotContains(t, treeCauses, preflight.CopySwapCausePartitionTarget, "the root is not a partition")

	_, err = f.check(t, "events_old")
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, preflight.CopySwapCausePartitioned, shapeErr.Cause)
	var causes []preflight.CopySwapRefusalCause
	for _, c := range shapeErr.Causes {
		causes = append(causes, c.Cause)
	}
	assert.Equal(t, []preflight.CopySwapRefusalCause{
		preflight.CopySwapCausePartitioned,
		preflight.CopySwapCausePartitionTarget,
		preflight.CopySwapCausePartitionForeign,
		preflight.CopySwapCausePartitionSchema,
		preflight.CopySwapCausePKUnsupported,
	}, causes, "a partition is judged as one, with its root's tree causes, and its missing key as any table's")
	assert.Equal(t, "1 partition is a foreign table: "+f.schema+".events_old_us", shapeErr.Causes[2].Detail)
	assert.Equal(t, "the table is a partition of the tree rooted at "+f.schema+".events", shapeErr.Causes[1].Detail)

	// A leaf partition has no partitions of its own: its tree causes come
	// from its root's tree alone.
	_, err = f.check(t, "events_recent")
	require.ErrorAs(t, err, &shapeErr)
	leafCauses := map[preflight.CopySwapRefusalCause]string{}
	for _, c := range shapeErr.Causes {
		leafCauses[c.Cause] = c.Detail
	}
	assert.Equal(t, "1 partition is a foreign table: "+f.schema+".events_old_us",
		leafCauses[preflight.CopySwapCausePartitionForeign], "read from the root")
	assert.Equal(t, "1 partition is in another schema than the tree's root: "+archive+".events_old_eu",
		leafCauses[preflight.CopySwapCausePartitionSchema], "read from the root")

	// The dry run's proof-free check reads the same facts.
	err = preflight.CheckCopySwapPartitioning(t.Context(), f.pool, f.schema, "events")
	require.ErrorAs(t, err, &shapeErr)
	assert.Contains(t, shapeErr.Error(), string(preflight.CopySwapCausePartitionForeign))
}

// A tree root is refused for what is defined on its partitions themselves,
// at any depth, each object named with the partition it is on: a trigger, a
// rule, a foreign key in either direction, a view, a publication, and a
// leaf's replica identity and forced row security. What PostgreSQL clones
// onto every partition from the root is named once, as the root's: the
// row trigger, the outgoing foreign key, and the clones of an incoming
// one, which are neither foreign keys of their own nor generic dependents.
func TestCheckCopySwapShapeNamesWhatIsOnTheTreesPartitions(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	publication := f.schema + "_leaf_pub"
	f.exec(t, `
		CREATE TABLE %s.ref (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.ev (
			id bigint PRIMARY KEY,
			r bigint REFERENCES %[1]s.ref (id),
			body text
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.ev_a PARTITION OF %[1]s.ev FOR VALUES FROM (0) TO (100)`)
	f.exec(t, `
		CREATE TABLE %s.ev_b PARTITION OF %[1]s.ev
			FOR VALUES FROM (100) TO (200)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.ev_b1 PARTITION OF %[1]s.ev_b FOR VALUES FROM (100) TO (150)`)
	f.exec(t, `
		CREATE FUNCTION %s.touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RETURN NEW;
		END $$`)
	f.exec(t, `CREATE TRIGGER parent_trg BEFORE INSERT ON %s.ev FOR EACH ROW EXECUTE FUNCTION %[1]s.touch()`)
	f.exec(t, `CREATE TRIGGER leaf_trg BEFORE INSERT ON %s.ev_a FOR EACH ROW EXECUTE FUNCTION %[1]s.touch()`)
	f.exec(t, `CREATE RULE leaf_rule AS ON DELETE TO %s.ev_b1 DO INSTEAD NOTHING`)
	f.exec(t, `ALTER TABLE %s.ev_b1 ADD CONSTRAINT leaf_fk FOREIGN KEY (r) REFERENCES %[1]s.ref (id)`)
	f.exec(t, `
		CREATE TABLE %s.child (
			id bigint PRIMARY KEY,
			ev_id bigint REFERENCES %[1]s.ev (id)
		)`)
	f.exec(t, `
		CREATE TABLE %s.direct (
			id bigint PRIMARY KEY,
			ev_a_id bigint CONSTRAINT direct_fk REFERENCES %[1]s.ev_a (id)
		)`)
	f.exec(t, `CREATE VIEW %s.v_leaf AS SELECT id FROM %[1]s.ev_a`)
	f.exec(t, `ALTER TABLE %s.ev_a REPLICA IDENTITY NOTHING`)
	f.exec(t, `ALTER TABLE %s.ev_a FORCE ROW LEVEL SECURITY`)
	f.exec(t, `CREATE PUBLICATION `+publication+` FOR TABLE %s.ev_a`)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), "DROP PUBLICATION IF EXISTS "+publication)
		if err != nil {
			t.Logf("drop publication %s: %v", publication, err)
		}
	})

	_, err := f.check(t, "ev")
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	details := map[preflight.CopySwapRefusalCause]string{}
	var causes []preflight.CopySwapRefusalCause
	for _, c := range shapeErr.Causes {
		causes = append(causes, c.Cause)
		details[c.Cause] = c.Detail
	}
	s := f.schema
	assert.Equal(t, []preflight.CopySwapRefusalCause{
		preflight.CopySwapCauseForceRLS,
		preflight.CopySwapCausePartitioned,
		preflight.CopySwapCauseForeignKeys,
		preflight.CopySwapCauseTriggers,
		preflight.CopySwapCauseDependentViews,
		preflight.CopySwapCausePublicationMember,
		preflight.CopySwapCauseReplicaIdentity,
	}, causes, "no generic dependent: the clones, the view, and the rule are each named by their own cause")
	assert.Equal(t, "partition "+s+".ev_a has FORCE ROW LEVEL SECURITY; the owner-run copier would be subject to its policies",
		details[preflight.CopySwapCauseForceRLS])
	assert.Equal(t, "2 foreign keys reference the table: child_ev_id_fkey on "+s+".child, direct_fk on "+s+".direct into partition "+s+".ev_a; "+
		"2 foreign keys leave it: ev_r_fkey to "+s+".ref, leaf_fk on partition "+s+".ev_b1 to "+s+".ref",
		details[preflight.CopySwapCauseForeignKeys])
	assert.Equal(t, "the tree has 2 user triggers (parent_trg on the table, leaf_trg on partition "+s+".ev_a) and 1 rule (leaf_rule on partition "+s+".ev_b1)",
		details[preflight.CopySwapCauseTriggers])
	assert.Equal(t, "view "+s+".v_leaf over partition "+s+".ev_a selects from the table", details[preflight.CopySwapCauseDependentViews])
	assert.Equal(t, "1 publication other than the engine's own publishes the table: "+publication+" for partition "+s+".ev_a",
		details[preflight.CopySwapCausePublicationMember])
	assert.Equal(t, "replica identity is NOTHING on partition "+s+".ev_a; DEFAULT or FULL is required",
		details[preflight.CopySwapCauseReplicaIdentity])

	// The plain table the tree references names each referencing key once:
	// the root's and the one defined on a partition, not the root's clones.
	_, err = f.check(t, "ref")
	require.ErrorAs(t, err, &shapeErr)
	require.Len(t, shapeErr.Causes, 1)
	assert.Equal(t, "2 foreign keys reference the table: ev_r_fkey on "+s+".ev, leaf_fk on "+s+".ev_b1", shapeErr.Causes[0].Detail)
}

// shapeCauses requires a shape refusal and returns each of its causes by
// cause.
func shapeCauses(t *testing.T, err error) map[preflight.CopySwapRefusalCause]preflight.CopySwapShapeCause {
	t.Helper()
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	causes := map[preflight.CopySwapRefusalCause]preflight.CopySwapShapeCause{}
	for _, c := range shapeErr.Causes {
		causes[c.Cause] = c
	}
	return causes
}

// A tree's own foreign keys are named once, as keys that leave it. A
// self-referencing key on the root is one key, though PostgreSQL clones it
// onto the referencing side once for each partition it can point at, and a
// key from a leaf to its own root is named as the leaf's, not again as a
// key referencing the table.
func TestCheckCopySwapShapeNamesATreesOwnForeignKeysOnce(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.ev (
			id bigint PRIMARY KEY,
			parent_id bigint REFERENCES %[1]s.ev (id)
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.ev_a PARTITION OF %[1]s.ev FOR VALUES FROM (0) TO (100)`)
	f.exec(t, `CREATE TABLE %s.ev_b PARTITION OF %[1]s.ev FOR VALUES FROM (100) TO (200)`)
	f.exec(t, `CREATE TABLE %s.ev_c PARTITION OF %[1]s.ev FOR VALUES FROM (200) TO (300)`)
	f.exec(t, `
		CREATE TABLE %s.up (
			id bigint PRIMARY KEY,
			up bigint
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.up_a PARTITION OF %[1]s.up FOR VALUES FROM (0) TO (100)`)
	f.exec(t, `ALTER TABLE %s.up_a ADD CONSTRAINT leaf_to_root FOREIGN KEY (up) REFERENCES %[1]s.up (id)`)
	s := f.schema

	_, err := f.check(t, "ev")
	assert.Equal(t, "1 foreign key leaves it: ev_parent_id_fkey to "+s+".ev",
		shapeCauses(t, err)[preflight.CopySwapCauseForeignKeys].Detail)

	_, err = f.check(t, "up")
	assert.Equal(t, "1 foreign key leaves it: leaf_to_root on partition "+s+".up_a to "+s+".up",
		shapeCauses(t, err)[preflight.CopySwapCauseForeignKeys].Detail)
}

// The settings and objects a tree's leaves carry are each read from the
// leaf and named with it: an UNLOGGED leaf, a leaf whose replica identity
// is an index, a key from one leaf to another (named once, as one that
// leaves the tree), a materialized view over a leaf, and a column of a
// leaf's row type in another table.
func TestCheckCopySwapShapeNamesTheLeafFactsOfATree(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.ev (
			id bigint PRIMARY KEY,
			body text NOT NULL,
			peer bigint
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.ev_a PARTITION OF %[1]s.ev FOR VALUES FROM (0) TO (100)`)
	f.exec(t, `CREATE TABLE %s.ev_b PARTITION OF %[1]s.ev FOR VALUES FROM (100) TO (200)`)
	f.exec(t, `CREATE UNIQUE INDEX ev_b_body ON %s.ev_b (body)`)
	f.exec(t, `ALTER TABLE %s.ev_b REPLICA IDENTITY USING INDEX ev_b_body`)
	f.exec(t, `ALTER TABLE %s.ev_a SET UNLOGGED`)
	f.exec(t, `ALTER TABLE %s.ev_a ADD CONSTRAINT leaf_to_leaf FOREIGN KEY (peer) REFERENCES %[1]s.ev_b (id)`)
	f.exec(t, `CREATE MATERIALIZED VIEW %s.mv AS SELECT id FROM %[1]s.ev_a`)
	f.exec(t, `
		CREATE TABLE %s.holder (
			r %[1]s.ev_a
		)`)
	s := f.schema

	_, err := f.check(t, "ev")
	causes := shapeCauses(t, err)
	assert.Equal(t, "partition "+s+".ev_a is UNLOGGED; the copy-and-swap shadow must be permanent",
		causes[preflight.CopySwapCauseUnlogged].Detail)
	assert.Equal(t, "replica identity is index ev_b_body on partition "+s+".ev_b; DEFAULT or FULL is required",
		causes[preflight.CopySwapCauseReplicaIdentityIndex].Detail)
	assert.Equal(t, "1 foreign key leaves it: leaf_to_leaf on partition "+s+".ev_a to "+s+".ev_b",
		causes[preflight.CopySwapCauseForeignKeys].Detail)
	assert.Equal(t, "materialized view "+s+".mv over partition "+s+".ev_a selects from the table",
		causes[preflight.CopySwapCauseDependentViews].Detail)
	assert.Equal(t, "1 object depends on the table or its row type and would follow the retained old table: column r of table "+s+".holder via partition "+s+".ev_a",
		causes[preflight.CopySwapCauseDependents].Detail)
}

// A partitioned partition's REPLICA IDENTITY NOTHING and FORCE ROW LEVEL
// SECURITY are its own: PostgreSQL carries neither to the leaves under it,
// so the tree check reads them on the middle node, as it does on the root,
// and names that node, which is the table to run ALTER TABLE on.
func TestCheckCopySwapShapeReadsTheSettingsOfAPartitionedPartition(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.ev (
			id bigint PRIMARY KEY
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.ev_a PARTITION OF %[1]s.ev FOR VALUES FROM (0) TO (100)`)
	f.exec(t, `
		CREATE TABLE %s.ev_b PARTITION OF %[1]s.ev
			FOR VALUES FROM (100) TO (200)
			PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.ev_b1 PARTITION OF %[1]s.ev_b FOR VALUES FROM (100) TO (150)`)
	f.exec(t, `ALTER TABLE %s.ev_b REPLICA IDENTITY NOTHING`)
	f.exec(t, `ALTER TABLE %s.ev_b FORCE ROW LEVEL SECURITY`)
	s := f.schema

	_, err := f.check(t, "ev")
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, preflight.CopySwapCauseForceRLS, shapeErr.Cause, "the security cause is decided first")
	causes := shapeCauses(t, err)
	require.Len(t, causes, 3, "causes: %+v", shapeErr.Causes)
	assert.Equal(t, "partition "+s+".ev_b has FORCE ROW LEVEL SECURITY; the owner-run copier would be subject to its policies",
		causes[preflight.CopySwapCauseForceRLS].Detail)
	assert.Equal(t, "the table is a partitioned parent", causes[preflight.CopySwapCausePartitioned].Detail)
	identity := causes[preflight.CopySwapCauseReplicaIdentity]
	assert.Equal(t, "replica identity is NOTHING on partition "+s+".ev_b; DEFAULT or FULL is required", identity.Detail,
		"the leaf ev_b1 under it keeps DEFAULT and is not named")
	assert.Equal(t, "run ALTER TABLE "+s+".ev_b REPLICA IDENTITY DEFAULT with a short lock_timeout: "+
		"it changes only the catalog, under a brief ACCESS EXCLUSIVE lock", identity.NextStep)
}

// The engine's own trigger on a partition, whose function lives in the
// engine's schema, is set aside as it is on a plain table: the tree is
// refused as partitioned and for nothing else.
func TestCheckCopySwapShapeSetsAsideTheEnginesOwnTriggerOnAPartition(t *testing.T) {
	f := newCopySwapShapeFixtureInOwnDatabase(t)
	_, err := f.pool.Exec(t.Context(), `CREATE SCHEMA `+preflight.EngineSchema)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `
		CREATE FUNCTION `+preflight.EngineSchema+`.fence() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RETURN NULL;
		END $$`)
	require.NoError(t, err)
	f.exec(t, `
		CREATE TABLE %s.ev (
			id bigint PRIMARY KEY
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.ev_a PARTITION OF %[1]s.ev FOR VALUES FROM (0) TO (100)`)
	f.exec(t, `CREATE TRIGGER engine_fence BEFORE INSERT ON %s.ev_a FOR EACH STATEMENT EXECUTE FUNCTION `+preflight.EngineSchema+`.fence()`)

	_, err = f.check(t, "ev")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCausePartitioned, "the table is a partitioned parent")
}

// The tree causes are read from the catalog alone, taking no lock on the
// partitions they describe: with another session holding ACCESS EXCLUSIVE
// on a sibling, as a DETACH or a rewrite does, a leaf's dry-run check, its
// full shape check, and the root's, which reads every partition and the
// keys that reference the tree, still return the typed refusal at once
// rather than queue behind that lock.
func TestCheckCopySwapShapeReadsTheTreeWithoutLockingItsPartitions(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s.events_a PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `CREATE TABLE %s.events_b PARTITION OF %[1]s.events FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `
		CREATE TABLE %s.event_refs (
			event_id bigint REFERENCES %[1]s.events (id)
		)`)

	holder, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := holder.Rollback(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("release the sibling's lock: %v", err)
		}
	})
	_, err = holder.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE %s.events_b IN ACCESS EXCLUSIVE MODE`, f.schema))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = preflight.CheckCopySwapPartitioning(ctx, f.pool, f.schema, "events_a")
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr, "the dry run's check waited on the sibling's lock")
	assert.Equal(t, preflight.CopySwapCausePartitioned, shapeErr.Cause)

	_, err = f.check(t, "events_a")
	require.ErrorAs(t, err, &shapeErr, "the shape check waited on the sibling's lock")
	assert.Contains(t, shapeErr.Error(), string(preflight.CopySwapCausePartitionTarget))

	_, err = f.check(t, "events")
	require.ErrorAs(t, err, &shapeErr, "the root's shape check waited on the sibling's lock")
	assert.Contains(t, shapeErr.Error(), "event_refs_event_id_fkey on "+f.schema+".event_refs")
}

// A foreign key from a table to itself is one foreign key: it is named once,
// as one that leaves the table, and counted in the singular.
func TestCheckCopySwapShapeNamesASelfReferencingForeignKeyOnce(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.tree (
			id bigint PRIMARY KEY,
			parent_id bigint,
			CONSTRAINT tree_parent_fk FOREIGN KEY (parent_id) REFERENCES %[1]s.tree (id)
		)`)

	_, err := f.check(t, "tree")
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	require.Len(t, shapeErr.Causes, 1)
	assert.Equal(t, preflight.CopySwapCauseForeignKeys, shapeErr.Causes[0].Cause)
	assert.Equal(t, "1 foreign key leaves it: tree_parent_fk to "+f.schema+".tree", shapeErr.Causes[0].Detail)
	assert.Contains(t, shapeErr.Causes[0].NextStep, "rather than drop it for the run")
}

// The proof-free partition check a dry run calls returns the shape check's
// own refusal for every member of a partition or inheritance tree, and
// nothing for a table outside one: a keyless table, which the shape check
// refuses for its key, and a supported table alike, since the rest of the
// shape is the route's preflight to decide.
func TestCheckCopySwapPartitioningClaimsOnlyTablesInATree(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.measurements (
			id bigint NOT NULL,
			taken_at date NOT NULL,
			PRIMARY KEY (id, taken_at)
		) PARTITION BY RANGE (taken_at)`)
	f.exec(t, `CREATE TABLE %s.measurements_2026 PARTITION OF %[1]s.measurements FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`)
	f.exec(t, `
		CREATE TABLE %s.base (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.derived (
			extra text
		) INHERITS (%[1]s.base)`)
	f.exec(t, `
		CREATE TABLE %s.keyless (
			note text
		)`)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY,
			note text
		)`)

	for _, table := range []string{"measurements", "measurements_2026", "base", "derived"} {
		_, shapeErr := f.check(t, table)
		err := preflight.CheckCopySwapPartitioning(t.Context(), f.pool, f.schema, table)
		requireCopySwapCause(t, err, preflight.CopySwapCausePartitioned)
		assert.Equal(t, shapeErr, err, "%s: the partition check must give the shape check's refusal", table)
	}
	_, err := f.check(t, "keyless")
	requireCopySwapCause(t, err, preflight.CopySwapCausePKUnsupported)
	for _, table := range []string{"keyless", "orders"} {
		assert.NoError(t, preflight.CheckCopySwapPartitioning(t.Context(), f.pool, f.schema, table), table)
	}
}

// A member of a partition or inheritance tree that is also UNLOGGED or
// forces row security is refused by the shape check for that whole-table
// fact, which it decides before the tree. The partition check gives a tree
// member that same refusal, so a dry run of it refuses as the run does;
// an UNLOGGED table outside any tree is still the route's preflight to
// refuse.
func TestCheckCopySwapPartitioningGivesATreeMemberItsEarlierRefusal(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.measurements (
			id bigint NOT NULL,
			taken_at date NOT NULL,
			PRIMARY KEY (id, taken_at)
		) PARTITION BY RANGE (taken_at)`)
	f.exec(t, `ALTER TABLE %s.measurements ENABLE ROW LEVEL SECURITY`)
	f.exec(t, `ALTER TABLE %s.measurements FORCE ROW LEVEL SECURITY`)
	f.exec(t, `
		CREATE TABLE %s.base (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE UNLOGGED TABLE %s.derived (
			extra text
		) INHERITS (%[1]s.base)`)
	f.exec(t, `
		CREATE UNLOGGED TABLE %s.scratch (
			id bigint PRIMARY KEY
		)`)

	for table, cause := range map[string]preflight.CopySwapRefusalCause{
		"measurements": preflight.CopySwapCauseForceRLS,
		"derived":      preflight.CopySwapCauseUnlogged,
	} {
		_, shapeErr := f.check(t, table)
		requireCopySwapCause(t, shapeErr, cause)
		err := preflight.CheckCopySwapPartitioning(t.Context(), f.pool, f.schema, table)
		assert.Equal(t, shapeErr, err, "%s: the partition check must give the shape check's refusal", table)
	}
	_, err := f.check(t, "scratch")
	requireCopySwapCause(t, err, preflight.CopySwapCauseUnlogged)
	assert.NoError(t, preflight.CheckCopySwapPartitioning(t.Context(), f.pool, f.schema, "scratch"))
}

// A view or materialized view selecting from the table is an OID-bound
// dependent: its rewrite rule would keep reading the retained old table
// after the swap. A view over an unrelated table does not count against it.
func TestCheckCopySwapShapeRefusesDependentViews(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.viewed (
			id bigint PRIMARY KEY,
			amount numeric
		)`)
	f.exec(t, `CREATE VIEW %s.viewed_totals AS SELECT sum(amount) AS total FROM %[1]s.viewed`)
	f.exec(t, `
		CREATE TABLE %s.materialized (
			id bigint PRIMARY KEY,
			amount numeric
		)`)
	f.exec(t, `CREATE MATERIALIZED VIEW %s.materialized_totals AS SELECT sum(amount) AS total FROM %[1]s.materialized`)
	f.exec(t, `
		CREATE TABLE %s.unviewed (
			id bigint PRIMARY KEY
		)`)

	_, err := f.check(t, "viewed")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCauseDependentViews,
		"view "+f.schema+".viewed_totals selects from the table")
	_, err = f.check(t, "materialized")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCauseDependentViews,
		"materialized view "+f.schema+".materialized_totals selects from the table")
	_, err = f.check(t, "unviewed")
	require.NoError(t, err, "a view over another table is not this table's dependent")
}

// Any publication other than the engine's own for the table is a dependent:
// explicit membership is bound to the table's OID, so subscribers would keep
// following the old table, and a FOR ALL TABLES publication would publish
// the shadow's copy writes. Only the publication wearing the exact name the
// route derives for the table is set aside; a publication that merely wears
// the engine prefix is somebody else's. The test runs in a database of its
// own: a FOR ALL TABLES publication makes every UPDATE and DELETE in its
// database demand a replica identity, which must not reach tables other
// tests share.
func TestCheckCopySwapShapeRefusesPublicationsOtherThanTheEngineOwn(t *testing.T) {
	f := newCopySwapShapeFixtureInOwnDatabase(t)
	f.exec(t, `
		CREATE TABLE %s.published (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.engine_published (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.prefix_published (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.unpublished (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `CREATE PUBLICATION pub_explicit FOR TABLE %s.published`)
	f.exec(t, `CREATE PUBLICATION pgsprite_0badf00d FOR TABLE %s.prefix_published`)
	f.exec(t, `CREATE PUBLICATION `+preflight.CopySwapDecodingName(f.database(t), f.schema, "engine_published")+` FOR TABLE %s.engine_published`)

	_, err := f.check(t, "published")
	requireCopySwapCause(t, err, preflight.CopySwapCausePublicationMember)
	_, err = f.check(t, "prefix_published")
	requireCopySwapCause(t, err, preflight.CopySwapCausePublicationMember)
	_, err = f.check(t, "engine_published")
	require.NoError(t, err, "the engine's own publication for the table is not a dependent")
	_, err = f.check(t, "unpublished")
	require.NoError(t, err)

	_, err = f.pool.Exec(t.Context(), `CREATE PUBLICATION pub_all FOR ALL TABLES`)
	require.NoError(t, err)
	_, err = f.check(t, "unpublished")
	requireCopySwapCause(t, err, preflight.CopySwapCausePublicationMember)
	_, err = f.check(t, "engine_published")
	requireCopySwapCause(t, err, preflight.CopySwapCausePublicationMember)
}

// A FOR TABLES IN SCHEMA publication publishes every table in its schema,
// the shadow included, so a table in that schema is refused while a table
// in another schema is not. The form exists from PostgreSQL 15.
func TestCheckCopySwapShapeRefusesSchemaPublication(t *testing.T) {
	if major(t) < 15 {
		t.Skip("FOR TABLES IN SCHEMA publications exist from PostgreSQL 15")
	}
	f := newCopySwapShapeFixtureInOwnDatabase(t)
	f.exec(t, `
		CREATE TABLE %s.in_schema (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `CREATE PUBLICATION pub_schema FOR TABLES IN SCHEMA %s`)
	other := copySwapShapeFixture{serverURL: f.serverURL, pool: f.pool, schema: testutil.NewSchema(t, f.pool)}
	other.exec(t, `
		CREATE TABLE %s.elsewhere (
			id bigint PRIMARY KEY
		)`)

	_, err := f.check(t, "in_schema")
	requireCopySwapCause(t, err, preflight.CopySwapCausePublicationMember)
	_, err = other.check(t, "elsewhere")
	require.NoError(t, err, "a schema publication does not publish tables of other schemas")
}

// A FOR TABLES IN SCHEMA publication of a partition's schema publishes that
// partition though no pg_publication_rel row names it, so a tree root in
// another schema is refused for it, named with the partition. The form
// exists from PostgreSQL 15.
func TestCheckCopySwapShapeNamesASchemaPublicationOfAPartition(t *testing.T) {
	if major(t) < 15 {
		t.Skip("FOR TABLES IN SCHEMA publications exist from PostgreSQL 15")
	}
	f := newCopySwapShapeFixtureInOwnDatabase(t)
	archive := testutil.NewSchema(t, f.pool)
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY
		) PARTITION BY RANGE (id)`)
	f.exec(t, fmt.Sprintf(`CREATE TABLE %s.events_old PARTITION OF %%[1]s.events FOR VALUES FROM (0) TO (1000)`, archive))
	_, err := f.pool.Exec(t.Context(), `CREATE PUBLICATION pub_archive FOR TABLES IN SCHEMA `+archive)
	require.NoError(t, err)

	_, err = f.check(t, "events")

	causes := shapeCauses(t, err)
	assert.Contains(t, causes[preflight.CopySwapCausePublicationMember].Detail, "pub_archive for partition "+archive+".events_old")
}

// The replica identity next step quotes a partition's name as quote_ident
// does, so the statement runs as printed: a bare Events_A would fold to
// events_a and name another table.
func TestCheckCopySwapShapeQuotesAPartitionInTheReplicaIdentityStep(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY
		) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %s."Events_A" PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `ALTER TABLE %s."Events_A" REPLICA IDENTITY NOTHING`)

	_, err := f.check(t, "events")

	causes := shapeCauses(t, err)
	assert.Equal(t, `run ALTER TABLE `+f.schema+`."Events_A" REPLICA IDENTITY DEFAULT with a short lock_timeout: `+
		"it changes only the catalog, under a brief ACCESS EXCLUSIVE lock", causes[preflight.CopySwapCauseReplicaIdentity].NextStep)
}

// A subscription applying into the table binds it by OID: after the swap
// the apply worker would find no state for the new relation and skip its
// changes. The publisher is another database on the same cluster, with the
// slot created ahead of the subscription as same-cluster replication
// requires; a sibling table the subscription does not apply into is
// accepted.
func TestCheckCopySwapShapeRefusesSubscriptionTarget(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	publisherURL := testutil.NewDatabase(t, serverURL)
	publisher, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: publisherURL})
	require.NoError(t, err)
	t.Cleanup(publisher.Close)
	_, err = publisher.Exec(t.Context(), `
		CREATE TABLE public.applied (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)
	_, err = publisher.Exec(t.Context(), `CREATE PUBLICATION pub_applied FOR TABLE public.applied`)
	require.NoError(t, err)

	subscriberURL := testutil.NewDatabase(t, serverURL)
	subscriber, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: subscriberURL})
	require.NoError(t, err)
	t.Cleanup(subscriber.Close)
	_, err = subscriber.Exec(t.Context(), `
		CREATE TABLE public.applied (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)
	_, err = subscriber.Exec(t.Context(), `
		CREATE TABLE public.sibling (
			id bigint PRIMARY KEY
		)`)
	require.NoError(t, err)
	testutil.Subscribe(t, publisher, subscriber, publisherURL, "sub_applied", "pub_applied")
	f := copySwapShapeFixture{serverURL: subscriberURL, pool: subscriber, schema: "public"}

	_, err = f.check(t, "applied")
	requireOnlyCopySwapCause(t, err, preflight.CopySwapCauseSubscriptionTarget,
		"1 subscription applies changes into the table: sub_applied")
	_, err = f.check(t, "sibling")
	require.NoError(t, err, "a table the subscription does not apply into is not its target")
}

// Objects the named causes do not cover can still depend on the table's OID
// or its row type, and the swap carries none of them: a rule on another
// table writing into it, a SQL-standard function body reading it, a policy
// on another table whose expression consults it, and a column of its row
// type each follow the retained old table. Each is refused with the
// description the catalog gives the dependent.
func TestCheckCopySwapShapeRefusesDependentsTheSwapDoesNotCarry(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.audit (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.source (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `CREATE RULE log_insert AS ON INSERT TO %s.source DO ALSO INSERT INTO %[1]s.audit (id) VALUES (NEW.id)`)
	f.exec(t, `
		CREATE TABLE %s.counted (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE FUNCTION %s.count_rows() RETURNS bigint LANGUAGE sql
		BEGIN ATOMIC
			SELECT count(*) FROM %[1]s.counted;
		END`)
	f.exec(t, `
		CREATE TABLE %s.allowlist (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `
		CREATE TABLE %s.guarded (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `CREATE POLICY allowlisted ON %s.guarded USING (EXISTS (SELECT 1 FROM %[1]s.allowlist a WHERE a.id = guarded.id))`)
	f.exec(t, `
		CREATE TABLE %s.typed (
			id bigint PRIMARY KEY,
			label text
		)`)
	f.exec(t, `
		CREATE TABLE %s.snapshots (
			id bigint PRIMARY KEY,
			row_copy %[1]s.typed
		)`)

	for table, dependent := range map[string]string{
		"audit":     "rule log_insert on table " + f.schema + ".source",
		"counted":   "function " + f.schema + ".count_rows()",
		"allowlist": "policy allowlisted on table " + f.schema + ".guarded",
		"typed":     "column row_copy of table " + f.schema + ".snapshots",
	} {
		_, err := f.check(t, table)
		requireCopySwapCause(t, err, preflight.CopySwapCauseDependents)
		var shapeErr *preflight.UnsupportedCopySwapShapeError
		require.ErrorAs(t, err, &shapeErr)
		assert.Contains(t, shapeErr.Detail, dependent, table)
	}
}

// The table's own objects — its identity sequence, indexes, constraints,
// defaults, and policies — also depend on its OID, through edges the swap
// carries or recreates; they are not dependents, and neither is an object
// of another table that happens to live beside it.
func TestCheckCopySwapShapeAcceptsTheTablesOwnObjects(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.owned (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			amount numeric NOT NULL DEFAULT 0 CHECK (amount >= 0),
			owner_name text NOT NULL DEFAULT current_user,
			lower_name text GENERATED ALWAYS AS (lower(owner_name)) STORED
		)`)
	f.exec(t, `CREATE INDEX owned_lower_name_idx ON %s.owned (lower_name) WHERE amount > 0`)
	f.exec(t, `ALTER TABLE %s.owned ENABLE ROW LEVEL SECURITY`)
	f.exec(t, `CREATE POLICY own_rows ON %s.owned USING (owner_name = current_user)`)
	f.exec(t, `CREATE STATISTICS %s.owned_stats ON amount, owner_name FROM %[1]s.owned`)
	f.exec(t, `
		CREATE TABLE %s.neighbour (
			id bigint PRIMARY KEY
		)`)
	f.exec(t, `CREATE VIEW %s.neighbour_view AS SELECT id FROM %[1]s.neighbour`)

	_, err := f.check(t, "owned")
	require.NoError(t, err)
}

// The publication read resolves to the real catalog whatever the session's
// search_path says: an impostor pg_publication_tables ahead of pg_catalog
// that publishes nothing does not hide a FOR ALL TABLES publication.
func TestCheckCopySwapShapeIgnoresTheSessionSearchPath(t *testing.T) {
	f := newCopySwapShapeFixtureInOwnDatabase(t)
	f.exec(t, `
		CREATE TABLE %s.published (
			id bigint PRIMARY KEY
		)`)
	_, err := f.pool.Exec(t.Context(), `CREATE PUBLICATION pub_all FOR ALL TABLES`)
	require.NoError(t, err)
	f.exec(t, `
		CREATE VIEW %s.pg_publication_tables AS
		SELECT pubname, schemaname, tablename
		FROM pg_catalog.pg_publication_tables
		WHERE false`)
	shadowing := testutil.NewCatalogShadowingPool(t, f.serverURL, f.schema)

	role, err := preflight.CheckPrivileges(t.Context(), shadowing, f.schema, "published", preflight.Requirement{Tier: preflight.TierCopyAndSwap})
	require.NoError(t, err)
	_, err = preflight.CheckCopySwapShape(t.Context(), shadowing, f.schema, "published", role)
	requireCopySwapCause(t, err, preflight.CopySwapCausePublicationMember)
}

// database is the catalog's name for the database the fixture pool is on.
func (f copySwapShapeFixture) database(t *testing.T) string {
	t.Helper()
	var name string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT current_database()`).Scan(&name))
	return name
}

// major is the PostgreSQL major version under test.
func major(t *testing.T) int {
	t.Helper()
	v, err := strconv.Atoi(testutil.PGVersion())
	require.NoError(t, err)
	return v
}

// newCopySwapShapeFixtureInOwnDatabase is newCopySwapShapeFixture on a
// throwaway database, for fixtures whose database-wide objects must not
// touch the tables other tests share.
func newCopySwapShapeFixtureInOwnDatabase(t *testing.T) copySwapShapeFixture {
	t.Helper()
	serverURL := testutil.StartPostgres(t)
	databaseURL := testutil.NewDatabase(t, serverURL)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return copySwapShapeFixture{serverURL: databaseURL, pool: pool, schema: testutil.NewSchema(t, pool)}
}

// A proof verified below the copy-and-swap tier cannot mint a shape proof: the
// owner it carries was never proven SET-usable, so shadow objects could be
// created as the wrong role.
func TestCheckCopySwapShapeRejectsLowerTierProof(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.plain (
			id bigint PRIMARY KEY
		)`)
	role, err := preflight.CheckPrivileges(t.Context(), f.pool, f.schema, "plain", preflight.Requirement{Tier: preflight.TierAlterInPlace})
	require.NoError(t, err)

	_, err = preflight.CheckCopySwapShape(t.Context(), f.pool, f.schema, "plain", role)
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
	_, err = preflight.CheckCopySwapShape(t.Context(), f.pool, f.schema, "plain", preflight.PrivilegedRole{})
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
}

// A missing table is the same typed not-found the other preflight checks
// report, not a shape refusal.
func TestCheckCopySwapShapeReportsMissingTable(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.present (
			id bigint PRIMARY KEY
		)`)
	role, err := preflight.CheckPrivileges(t.Context(), f.pool, f.schema, "present", preflight.Requirement{Tier: preflight.TierCopyAndSwap})
	require.NoError(t, err)

	_, err = preflight.CheckCopySwapShape(t.Context(), f.pool, f.schema, "absent", role)
	require.ErrorIs(t, err, preflight.ErrTableNotFound)
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	assert.False(t, errors.As(err, &shapeErr))
}

// The plain recheck holds a table to its proof's key the same way: a key
// renamed away, with a non-unique column taking the old name, is refused.
func TestRecheckCopySwapShapeRefusesAPrimaryKeyRenamedAway(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY,
			note text
		)`)
	target, err := preflight.CheckCopySwap(t.Context(), f.pool, f.schema, "orders", unlimitedDisk)
	require.NoError(t, err)
	require.NoError(t, preflight.RecheckCopySwapShape(t.Context(), f.beginRecheck(t), target), "the unchanged table rechecks")

	f.exec(t, `ALTER TABLE %s.orders RENAME COLUMN id TO order_id`)
	f.exec(t, `ALTER TABLE %s.orders ADD COLUMN id bigint NOT NULL DEFAULT 0`)

	err = preflight.RecheckCopySwapShape(t.Context(), f.beginRecheck(t), target)
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
}
