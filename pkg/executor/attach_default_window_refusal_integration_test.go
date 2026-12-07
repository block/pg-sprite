package executor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
