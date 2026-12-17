package migrate

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
)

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
