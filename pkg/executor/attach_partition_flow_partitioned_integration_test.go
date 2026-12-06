package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// orders2028ById is a table to attach to ordersAttachParent's orders for
// 2028, itself partitioned by id, which the parent's primary key holds,
// with none of the parent's constraints or indexes anywhere in its tree.
const orders2028ById = `
	CREATE TABLE %[1]s.orders_2028 (
		id bigint,
		day date,
		region text,
		total int,
		customer_id bigint
	) PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.orders_2028_low PARTITION OF %[1]s.orders_2028
		FOR VALUES FROM (0) TO (100);
	CREATE TABLE %[1]s.orders_2028_high PARTITION OF %[1]s.orders_2028
		FOR VALUES FROM (100) TO (MAXVALUE);
	INSERT INTO %[1]s.orders_2028 VALUES
		(4, '2028-02-01', 'eu', 3, 10),
		(500, '2028-08-01', 'us', 9, 11)`

const attachOrders2028Online = `ALTER TABLE %[1]s.orders
	ATTACH PARTITION orders_2028
	FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`

const orders2028Bound = "FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')"

// A partitioned table is attached online like a plain one: the run proves
// the bound and gives the parent's constraints, key, index, and foreign key
// to its whole tree, so the ATTACH, which makes its partitions
// sub-partitions of the parent, scans and builds nothing. A rerun finds the
// partition and gives it nothing.
func TestAttachPartitionOnlineAttachesAPartitionedTableWithoutAScan(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, orders2028ById)
		pool, notices := f.debugPool(t)

		rep, err := f.attachOnline(t, pool, attachOrders2028Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		// The two proofs are named after the run, so they are matched by
		// kind and action; every other step by its name too.
		var proofs, steps []AttachPartitionStep
		for _, s := range rep.Steps {
			if s.Kind == AttachPartitionStepBoundProof || s.Kind == AttachPartitionStepDefaultProof {
				proofs = append(proofs, AttachPartitionStep{Kind: s.Kind, Action: s.Action})
				continue
			}
			steps = append(steps, s)
		}
		assert.Equal(t, []AttachPartitionStep{
			{Kind: AttachPartitionStepBoundProof, Action: "added"},
			{Kind: AttachPartitionStepDefaultProof, Action: "added"},
		}, proofs)
		assert.Equal(t, []AttachPartitionStep{
			{Kind: AttachPartitionStepCheck, Name: "orders_total_check", Action: "added"},
			{Kind: AttachPartitionStepNotNull, Name: "id", Action: "set-not-null"},
			{Kind: AttachPartitionStepNotNull, Name: "day", Action: "set-not-null"},
			{Kind: AttachPartitionStepNotNull, Name: "region", Action: "set-not-null"},
			{Kind: AttachPartitionStepIndex, Name: "orders_pkey", Action: "keyed"},
			{Kind: AttachPartitionStepIndex, Name: "orders_region_idx", Action: "built"},
			{Kind: AttachPartitionStepForeignKey, Name: "orders_customer_fkey", Action: "added"},
		}, steps)
		assert.True(t, rep.Attached)
		assert.Equal(t, orders2028Bound, rep.Bound)

		// What the server reports after the DEFAULT partition's proof is
		// validated is the ATTACH, which scans neither table: the table's
		// proof implies the bound for its whole tree.
		got := notices()
		last := lastIndex(got, `verifying table "orders_default"`)
		require.GreaterOrEqual(t, last, 0, "the DEFAULT partition's proof was validated: %q", got)
		assert.Equal(t, []string{
			`partition constraint for table "orders_2028" is implied by existing constraints`,
			`updated partition constraint for default partition "orders_default" is implied by existing constraints`,
		}, got[last+1:])
		assert.Equal(t, orders2028Bound, f.partitionBound(t, "orders_2028"))
		assert.Empty(t, f.proofConstraints(t, "orders_2028"))
		assert.Empty(t, f.proofConstraints(t, "orders_default"))
		// Every partition below the table holds the parent's key and foreign
		// key, attached under the table's. The key's build names each
		// partition's after the table's and the partition's OID, as the
		// foreign key's build does before PostgreSQL 18; from 18 the table's
		// NOT VALID foreign key reaches its partitions under its own name.
		table := f.parentOIDOf(t, "orders_2028")
		for _, leaf := range []string{"orders_2028_low", "orders_2028_high"} {
			fk := fmt.Sprintf("orders_customer_fkey_p%d_p%d", table, f.parentOIDOf(t, leaf))
			if f.serverMajor(t) >= 18 {
				fk = fmt.Sprintf("orders_customer_fkey_p%d", table)
			}
			assert.Equal(t, map[string]bool{
				"orders_total_check": false,
				fmt.Sprintf("orders_pkey_p%d_p%d", table, f.parentOIDOf(t, leaf)): true,
				fk: true,
			}, f.constraintNames(t, leaf), leaf)
		}

		again, err := f.attachOnline(t, f.pool, attachOrders2028Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.False(t, again.Attached)
		assert.Equal(t, orders2028Bound, again.Bound)
		assert.Empty(t, again.Steps)
	})
}

// A rerun on a partitioned table already attached finds it, and so does
// the dry run, even after its tree came to hold what a first run refuses,
// here a partition whose detach has not finished: there is nothing left to
// attach, so the tree is not judged.
func TestAttachPartitionOnlineFindsAnAttachedPartitionedTableWhoseTreeChanged(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, orders2028ById)
		_, err := f.attachOnline(t, f.pool, attachOrders2028Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		f.exec(t, `UPDATE pg_catalog.pg_inherits SET inhdetachpending = true
			WHERE inhrelid = '%[1]s.orders_2028_high'::regclass`)

		again, err := f.attachOnline(t, f.pool, attachOrders2028Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.False(t, again.Attached)
		assert.Equal(t, orders2028Bound, again.Bound)
		assert.Empty(t, again.Steps)

		opensWindow, err := AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachOrders2028Online, f.schema), true)
		require.NoError(t, err)
		assert.False(t, opensWindow, "nothing is attached, so no write window opens")
	})
}

// A partitioned table's attach that stopped on its rows leaves its bound
// proof NOT VALID on the table, inherited by every partition below it. The
// leftovers list names it on the table, and the drop takes it off the
// whole tree.
func TestDropAttachLeftoversTakesOffAPartitionedTablesBoundProof(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, orders2028ById)
		f.exec(t, `INSERT INTO %[1]s.orders_2028 VALUES (7, '2030-06-01', 'eu', 1, 10)`)
		_, err := f.attachOnline(t, f.pool, attachOrders2028Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachProofViolation)
		bound := f.proofConstraints(t, "orders_2028")
		require.Len(t, bound, 1)
		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "orders", preflight.NoSizeLimit)
		require.NoError(t, err)
		sql := fmt.Sprintf(attachOrders2028Online, f.schema)

		left, err := AttachLeftovers(t.Context(), f.pool, pt, sql)
		require.NoError(t, err)
		want := []AttachLeftover{{Kind: AttachLeftoverBoundProof, Schema: f.schema, Table: "orders_2028", Constraint: bound[0], Validated: false}}
		assert.Equal(t, want, left)

		dropped, err := DropAttachLeftovers(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, sql, left, attachFlowOptions.HolderWait)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		for _, rel := range []string{"orders_2028", "orders_2028_low", "orders_2028_high"} {
			assert.Empty(t, f.proofConstraints(t, rel), rel)
		}
	})
}

// A partitioned table is refused before anything is added when its tree
// holds what the run cannot prepare: a foreign table, whose rows the bound
// proof's CHECK is marked validated on without reading them, and a
// partition whose detach has not finished, which the attach leaves out when
// it pairs indexes.
func TestAttachPartitionOnlineRefusesAPartitionedTableItCannotPrepare(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("a foreign table below the table", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, ordersAttachParent)
			f.exec(t, orders2028ById)
			f.exec(t, `CREATE FOREIGN DATA WRAPPER fdw_%[1]s`)
			t.Cleanup(func() {
				_, err := f.pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP FOREIGN DATA WRAPPER IF EXISTS fdw_%s CASCADE`, f.schema))
				assert.NoError(t, err)
			})
			f.exec(t, `CREATE SERVER srv_%[1]s FOREIGN DATA WRAPPER fdw_%[1]s;
				CREATE FOREIGN TABLE %[1]s.orders_2028_fx PARTITION OF %[1]s.orders_2028
					FOR VALUES FROM (MINVALUE) TO (0) SERVER srv_%[1]s`)

			rep, err := f.attachOnline(t, f.pool, attachOrders2028Online, attachFlowOptions, RunStep{})
			require.ErrorIs(t, err, ErrAttachPartitionTable)
			assert.Empty(t, rep.Steps)
			assert.Empty(t, f.proofConstraints(t, "orders_2028"))
		})

		t.Run("a partition whose detach has not finished", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, ordersAttachParent)
			f.exec(t, orders2028ById)
			// A DETACH PARTITION ... CONCURRENTLY stopped after its first
			// transaction leaves exactly this mark.
			f.exec(t, `UPDATE pg_catalog.pg_inherits SET inhdetachpending = true
				WHERE inhrelid = '%[1]s.orders_2028_high'::regclass`)

			rep, err := f.attachOnline(t, f.pool, attachOrders2028Online, attachFlowOptions, RunStep{})
			require.ErrorIs(t, err, ErrAttachPartitionTable)
			assert.Empty(t, rep.Steps)
			assert.Empty(t, f.proofConstraints(t, "orders_2028"))
		})
	})
}
