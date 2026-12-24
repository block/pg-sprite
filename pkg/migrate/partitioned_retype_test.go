package migrate

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
)

// The failed verdict of an online partitioned retype says what an operator
// can rely on about the column. The column and the partitioned indexes
// change only in the swap's one transaction, so a stop before it leaves
// them unchanged. An unknown COMMIT, and a table lock lost while the retype
// ran, which replaces whatever the swap returned, its success included,
// leave the outcome unknown: those verdicts never claim the column is
// unchanged and send the operator to inspect it first.
func TestPartitionedRetypeFailureVerdictSaysWhatTheColumnIs(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE app.events ALTER COLUMN note TYPE varchar(20)`)
	require.NoError(t, err)
	lockLost := fmt.Errorf("%w (LK-1): %w: %w", executor.ErrInvariantViolation, dbconn.ErrTableLockLost, errors.New("lock session closed"))
	commit := &executor.CommitOutcomeUnknownError{Err: errors.New("commit the swap: context canceled")}

	unknown := map[string]error{
		"a COMMIT whose outcome is unknown": fmt.Errorf("swap: %w", commit),
		// The lock helper keeps the interrupted step's error as text only,
		// so the unknown COMMIT is no longer in the chain.
		"a lock lost with the swap's COMMIT in flight": fmt.Errorf("%w; the step that was running then failed: %s", lockLost, commit.Error()),
		"a lock lost after the swap committed":         lockLost,
	}
	for name, err := range unknown {
		t.Run(name, func(t *testing.T) {
			v := partitionedRetypeFailureVerdict(st, err)
			assert.Contains(t, v.Detail, "outcome unknown")
			assert.Contains(t, v.Detail, "inspect the column's type and the indexes of app.events and its partitions")
			assert.NotContains(t, v.Detail, "are unchanged")
		})
	}

	t.Run("a stop before the swap on a cause a rerun clears", func(t *testing.T) {
		v := partitionedRetypeFailureVerdict(st, fmt.Errorf("build a copy: %w", executor.ErrCancelledExternally))
		assert.Equal(t, string(executor.CodeCancelledExternally), v.Code)
		assert.Contains(t, v.Detail, "stopped before its swap committed; the column and the partitioned indexes of app.events are unchanged")
		assert.Contains(t, v.Detail, "no index copy stands on the partitions: run the same statement again")
	})
	t.Run("a stop on a cause a rerun does not clear", func(t *testing.T) {
		v := partitionedRetypeFailureVerdict(st, fmt.Errorf("take the lock: %w", executor.ErrTableLockUnconfirmed))
		require.True(t, executor.Code(v.Code).Permanent(), "code %s", v.Code)
		assert.Contains(t, v.Detail, "a cause that a rerun does not clear ("+v.Code+")")
		assert.Contains(t, v.Detail, "the column and the partitioned indexes of app.events are unchanged")
		assert.Contains(t, v.Detail, "fix the cause the error names")
	})
	t.Run("a lock session that cannot read when it started", func(t *testing.T) {
		v := partitionedRetypeFailureVerdict(st, fmt.Errorf("open the lock session: %w", dbconn.ErrSessionStartHidden))
		assert.Equal(t, sessionStartHiddenDetail("online partitioned retype"), v.Detail)
	})
}

// ordersNoteCopies are the copies of orders_note_idx a stopped retype left
// on two partitions of billing.orders.
var ordersNoteCopies = []executor.PartitionedRetypeCopy{
	{Schema: "billing", Index: "pgsprite_retype_0d6011ba8566d257_p16391", Table: "orders_2026", OID: 16400,
		Drop: `DROP INDEX CONCURRENTLY "billing"."pgsprite_retype_0d6011ba8566d257_p16391"`},
	{Schema: "billing", Index: "pgsprite_retype_0d6011ba8566d257_p16396", Table: "orders_2027", OID: 16401,
		Drop: `DROP INDEX CONCURRENTLY "billing"."pgsprite_retype_0d6011ba8566d257_p16396"`},
}

func ordersNoteRetype(t *testing.T) statement.Statement {
	t.Helper()
	st, err := statement.ParseOne("ALTER TABLE billing.orders ALTER COLUMN note TYPE varchar(20)")
	require.NoError(t, err)
	return st
}

// A retype that stopped before its swap with copies standing names each
// copy in RetypeIndexCopies and, in the detail, the DROP INDEX CONCURRENTLY
// that removes it, beside the rerun that reuses them.
func TestPartitionedRetypeFailureVerdictNamesTheCopiesLeft(t *testing.T) {
	stopErr := &executor.PartitionedRetypeStoppedError{Err: executor.ErrRetypeTreeChanged, Copies: ordersNoteCopies}

	v := partitionedRetypeFailureVerdict(ordersNoteRetype(t), stopErr)

	assert.Equal(t, string(executor.CodePartitionedRetypeTreeChanged), v.Code)
	assert.Equal(t, []string{
		`"billing"."pgsprite_retype_0d6011ba8566d257_p16391"`,
		`"billing"."pgsprite_retype_0d6011ba8566d257_p16396"`,
	}, v.RetypeIndexCopies)
	assert.Contains(t, v.Detail, `run the same statement again, which reuses them, or, with no run on billing.orders in progress, drop each one: `+
		`DROP INDEX CONCURRENTLY "billing"."pgsprite_retype_0d6011ba8566d257_p16391"; `+
		`DROP INDEX CONCURRENTLY "billing"."pgsprite_retype_0d6011ba8566d257_p16396";`)
}

// A retype whose swap COMMIT has an unknown outcome may have attached the
// copies, so its verdict names none and advises no drop, even when the
// copies were read back standing.
func TestPartitionedRetypeFailureVerdictAdvisesNoDropOnAnUnknownCommit(t *testing.T) {
	unknown := &executor.CommitOutcomeUnknownError{Err: errors.New("connection reset")}
	stopErr := &executor.PartitionedRetypeStoppedError{Err: unknown, Copies: ordersNoteCopies}

	v := partitionedRetypeFailureVerdict(ordersNoteRetype(t), stopErr)

	assert.Nil(t, v.RetypeIndexCopies)
	assert.NotContains(t, v.Detail, "DROP INDEX")
	assert.Contains(t, v.Detail, "outcome unknown")
}

// A swap-time refusal of an index's shape after the copies were built names
// the copies and how to remove them, and no longer says nothing was built;
// a refusal with no copy standing still does.
func TestPartitionedRetypeShapeDetailNamesTheCopiesLeft(t *testing.T) {
	shape := fmt.Errorf("%w: billing.orders_2026_note_idx is the index billing.orders_2026 is clustered on", executor.ErrRetypeIndexShape)

	withCopies := partitionedRetypeShapeDetail("billing.orders", &executor.PartitionedRetypeStoppedError{Err: shape, Copies: ordersNoteCopies})
	assert.NotContains(t, withCopies, "nothing was built")
	assert.Contains(t, withCopies, `DROP INDEX CONCURRENTLY "billing"."pgsprite_retype_0d6011ba8566d257_p16396";`)

	assert.Contains(t, partitionedRetypeShapeDetail("billing.orders", shape), "; nothing was built\n")
}
