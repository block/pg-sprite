package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// A run refused for a write window the caller did not accept has added
// nothing, so it has no DEFAULT proof to take off. The refusal returns at
// once even while a reader holds the DEFAULT partition, instead of waiting
// out the holder wait to lock a partition that carries no proof.
func TestAttachPartitionOnlineRefusesTheWriteWindowAtOnceBesideAReaderOfTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		reader, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, reader.Rollback(context.WithoutCancel(t.Context()))) })
		_, err = reader.Exec(t.Context(), "SELECT count(*) FROM "+f.schema+".orders_default")
		require.NoError(t, err)
		// The holder wait is far longer than the refusal may take, so a run
		// that waited for the reader before returning fails the bound below.
		const holderWait = 30 * time.Second
		o := attachFlowOptions
		o.AcceptDefaultWriteWindow = false
		o.HolderWait = holderWait

		start := time.Now()
		rep, err := f.attachOnline(t, f.pool, attachOrders2027Online, o, RunStep{})
		elapsed := time.Since(start)

		require.ErrorIs(t, err, ErrAttachPartitionDefaultWindow)
		assert.Less(t, elapsed, holderWait/2, "the refusal does not wait for the reader of the DEFAULT partition")
		assert.Empty(t, rep.Steps)
		assert.Empty(t, f.proofConstraints(t, "orders_2027"))
		assert.Empty(t, f.proofConstraints(t, "orders_default"))
	})
}

// Every refusal the attach makes before it gives the table anything adds no
// DEFAULT proof either, so it returns at once beside a reader of the
// DEFAULT partition, as the write window's refusal does. Here the window is
// accepted and the table is refused for a nullable composite column the
// parent declares NOT NULL, which the constraint step could not set
// without a scan.
func TestAttachPartitionOnlineRefusesBeforeAnyStepAtOnceBesideAReaderOfTheDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TYPE %[1]s.pair AS (
				a int,
				b int
			);
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				p %[1]s.pair NOT NULL,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
			CREATE TABLE %[1]s.events_2027 (
				id bigint,
				p %[1]s.pair,
				day date
			)`)
		reader, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, reader.Rollback(context.WithoutCancel(t.Context()))) })
		_, err = reader.Exec(t.Context(), "SELECT count(*) FROM "+f.schema+".events_default")
		require.NoError(t, err)
		// The holder wait is far longer than the refusal may take, so a run
		// that waited for the reader before returning fails the bound below.
		const holderWait = 30 * time.Second
		o := attachFlowOptions
		o.AcceptDefaultWriteWindow = true
		o.HolderWait = holderWait

		start := time.Now()
		rep, err := f.attachOnlineTo(t, "events", f.pool, attachEvents2027Online, o, RunStep{})
		elapsed := time.Since(start)

		require.ErrorIs(t, err, errAttachColumnRowType)
		assert.Equal(t, CodeAttachPartitionColumnRowType, OutcomeCode(err))
		assert.Less(t, elapsed, holderWait/2, "the refusal does not wait for the reader of the DEFAULT partition")
		assert.Empty(t, rep.Steps)
		assert.Empty(t, f.proofConstraints(t, "events_default"))
	})
}

// A run stopped by a COMMIT of its DEFAULT proof whose outcome is unknown
// may still be committing it: the ADD holds the DEFAULT partition and is
// not yet visible to other sessions, so a read without a lock sees no proof
// a moment before it lands. Only a refusal that comes before the run adds
// anything, the write window's among them, returns without the lock; this
// stop takes
// the locked path, which queues behind the ADD and, when its lock_timeout
// runs out first, reports the CHECK the DEFAULT partition may still carry.
// The in-flight COMMIT is modelled by a session that has added the proof
// and not committed.
func TestAttachPartitionWithdrawLocksTheDefaultPartitionAfterAnUnknownProofCommit(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAttachParent)
		target := f.attachTarget(t, attachProofDefault)
		attach, ok, err := statement.AttachedPartition(attachEvents2027Unqualified)
		require.NoError(t, err)
		require.True(t, ok)
		committing, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, committing.Rollback(context.WithoutCancel(t.Context()))) })
		_, err = committing.Exec(t.Context(), target.deflt.addSQL())
		require.NoError(t, err)
		flow := attachPartitionFlow{
			pool:   f.pool,
			attach: attach,
			opts:   AttachPartitionOptions{HolderWait: time.Second},
			rep:    &AttachPartitionReport{},
		}
		cause := &CommitOutcomeUnknownError{Err: errors.New("the connection was lost during COMMIT")}

		err = flow.withdrawDefaultProof(t.Context(), target, cause)

		require.ErrorIs(t, err, cause)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "the locked path ran and its lock request timed out behind the ADD: %v", err)
		assert.Equal(t, "55P03", pgErr.Code)
		assert.Contains(t, err.Error(), target.deflt.dropSQL(), "the operator is handed the statement that drops the CHECK")
	})
}

// A DEFAULT proof an earlier run left still refuses the writes the parent
// routes there inside the new bound, so a run refused for the write window
// takes it off before it returns, as every stopped run does.
func TestAttachPartitionOnlineRefusingTheWriteWindowDropsADefaultProofAnEarlierRunLeft(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		leftover := f.defaultProofOn(t, "orders_default")
		_, err := f.pool.Exec(t.Context(), leftover.addSQL())
		require.NoError(t, err)
		require.Equal(t, []string{leftover.name()}, f.proofConstraints(t, "orders_default"))
		o := attachFlowOptions
		o.AcceptDefaultWriteWindow = false

		rep, err := f.attachOnline(t, f.pool, attachOrders2027Online, o, RunStep{})

		require.ErrorIs(t, err, ErrAttachPartitionDefaultWindow)
		assert.Equal(t, []AttachPartitionStep{
			{Kind: AttachPartitionStepDefaultProof, Name: leftover.name(), Action: attachPartitionStepDropped},
		}, rep.Steps)
		assert.Empty(t, f.proofConstraints(t, "orders_default"))
		assert.Empty(t, f.partitionBound(t, "orders_2027"))
	})
}
