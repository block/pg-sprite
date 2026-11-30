package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
)

// stoppedRetype is a copy-and-swap run of a retype that blocked the
// table's writes — its row names no slot or publication — stopped in
// verifying, before its swap, where a restart could still discard it, with
// its fence standing on the table.
var stoppedRetype = stoppedRun{
	cp: checkpoint.Checkpoint{
		Statement: `ALTER TABLE shop.orders ALTER COLUMN qty TYPE bigint`,
		Phase:     checkpoint.PhaseVerifying,
	},
	found:  true,
	fenced: true,
}

// The declarative door's remedy is a command that runs: resuming the
// stopped statement needs the copy-and-swap route opened, and without
// --copy-and-swap the resume is refused copy-and-swap-not-enabled; a run
// that blocked writes is resumed only with --block-writes too, which the
// imperative door takes.
func TestDesiredRunStoppedDetailNamesTheFlagThatOpensTheRoute(t *testing.T) {
	detail := desiredRunStoppedDetail("the live table matches the desired schema", "shop", "orders", stoppedLiveRetype)
	assert.Contains(t, detail, "run that statement again with migrate --alter and --copy-and-swap to finish it")
	detail = desiredRunStoppedDetail("the live table matches the desired schema", "shop", "orders", stoppedRetype)
	assert.Contains(t, detail, "run that statement again with migrate --alter, --copy-and-swap, and --block-writes shop.orders to finish it")
}

// The declarative door offers the discard beside the finish, which also
// clears a run whose table was dropped since, as the row security doors
// meet it on a reviewed create; a run stopped in cutover may have committed
// its swap, which a discard does not undo, so it is offered only the
// finish.
func TestDesiredRunStoppedDetailOffersTheDiscardBeforeCutover(t *testing.T) {
	detail := desiredRunStoppedDetail("the file's row security runs on the table in one transaction", "shop", "orders", stoppedRetype)
	assert.Contains(t, detail, "or pg-sprite discard shop.orders to drop what it left without running it")
	cutover := stoppedRetype
	cutover.cp.Phase = checkpoint.PhaseCutover
	detail = desiredRunStoppedDetail("the file's row security runs on the table in one transaction", "shop", "orders", cutover)
	assert.NotContains(t, detail, "pg-sprite discard")
}

// A create over a dropped table's stopped run names the discard that takes
// the run by the table's name, and warns that the shadow may hold the only
// copy of the rows it copied. A cutover row's discard is refused, since no
// table is left to say whether its swap committed, so its detail keeps the
// retained source and gives the removal by hand instead.
func TestCreateOverStoppedRunDetailNamesTheDiscardExceptForACutoverRow(t *testing.T) {
	shadow := `"shop"."` + schemachange.ShadowName("shop", "orders") + `"`
	old := `"shop"."` + schemachange.OldName("shop", "orders") + `"`
	detail := createOverStoppedRunDetail("shop", "orders", stoppedLiveRetype)
	assert.Contains(t, detail, "run pg-sprite discard shop.orders (Runner.DiscardGone)")
	assert.Contains(t, detail, shadow+" may be the last copy of the rows the run copied")
	assert.NotContains(t, detail, "pgsprite_checkpoint", "the discard deletes the row")

	cutover := stoppedRetype
	cutover.cp.Phase = checkpoint.PhaseCutover
	detail = createOverStoppedRunDetail("shop", "orders", cutover)
	assert.Contains(t, detail, "pg-sprite discard refuses this run")
	assert.Contains(t, detail, old+" is the table's rows before the change, and the only copy left, so keep it")
	assert.Contains(t, detail, "pgsprite.pgsprite_checkpoint")
}

// The restart is offered only to a statement that can route to
// copy-and-swap; an index rename or drop never can, so its refusal names
// only finishing the stopped run.
func TestStoppedRunDetailOffersTheRestartOnlyToARestartableStatement(t *testing.T) {
	assert.Contains(t, stoppedRunDetail("shop.orders", stoppedRetype, true), "run it with --copy-and-swap --restart shop.orders")
	assert.NotContains(t, stoppedRunDetail("shop.orders", stoppedRetype, false), "--restart")
}

// The detail is the CLI operator's: it names the CLI's flags and the
// discard command for the stopped table, and none of the library's option
// names, which a library host has no use for in prose and a CLI operator
// cannot type.
func TestStoppedRunDetailNamesOnlyCLIFlagsAndCommands(t *testing.T) {
	for _, restartable := range []bool{true, false} {
		detail := stoppedRunDetail("shop.orders", stoppedRetype, restartable)
		assert.Contains(t, detail, "pg-sprite discard shop.orders", "restartable=%v", restartable)
		assert.NotContains(t, detail, "CopySwapOptions", "restartable=%v", restartable)
		assert.NotContains(t, detail, "Enabled", "restartable=%v", restartable)
	}
}

// A run stopped in cutover may have committed its swap, which neither a
// restart nor a discard undoes, so only finishing it is offered.
func TestStoppedRunDetailOffersOnlyFinishingAStoppedCutover(t *testing.T) {
	cutover := stoppedRetype
	cutover.cp.Phase = checkpoint.PhaseCutover
	detail := stoppedRunDetail("shop.orders", cutover, true)
	assert.Contains(t, detail, "run the stopped statement again with migrate --alter, --copy-and-swap, and --block-writes shop.orders to finish it, then run this one")
	assert.NotContains(t, detail, "--restart")
	assert.NotContains(t, detail, "pg-sprite discard")
}

// stoppedLiveRetype is stoppedRetype made by a live run: its row names the
// slot and publication it streams through.
var stoppedLiveRetype = stoppedRun{
	cp: checkpoint.Checkpoint{
		Statement:       stoppedRetype.cp.Statement,
		Phase:           checkpoint.PhaseVerifying,
		SlotName:        "pgsprite_a725d037",
		PublicationName: "pgsprite_a725d037",
	},
	found: true,
}

// A stopped run in cutover may have committed its swap, which neither a
// discard nor a restart undoes, so its refusal offers only the finish;
// before cutover the discard is offered too. A stopped run that blocked
// writes is finished only with --block-writes, and its fence stands — on
// the source, or after a committed swap on the retained copy — which the
// verdict reports; a live run's refusal names neither.
func TestStoppedRunVerdictKeysItsWayOutOnTheRowsModeAndPhase(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE shop.orders ADD COLUMN extra integer`)
	require.NoError(t, err)
	cutover := stoppedRetype
	cutover.cp.Phase = checkpoint.PhaseCutover

	v := copySwapRunStoppedVerdict(st, "shop.orders", stoppedRetype, false)
	assert.True(t, v.WritesBlocked)
	assert.Contains(t, v.Detail, "run the stopped statement again with migrate --alter, --copy-and-swap, and --block-writes shop.orders to finish it")
	assert.Contains(t, v.Detail, "or abandon the stopped run without running its change with pg-sprite discard shop.orders")
	assert.Contains(t, v.Detail, "until then the source stays fenced and every application write to it fails with SQLSTATE 55006")

	v = copySwapRunStoppedVerdict(st, "shop.orders", cutover, true)
	assert.True(t, v.WritesBlocked)
	assert.NotContains(t, v.Detail, "pg-sprite discard")
	assert.NotContains(t, v.Detail, "--restart")
	assert.Contains(t, v.Detail, "until then the source, or after a committed swap its retained copy, stays fenced")

	unfenced := stoppedRetype
	unfenced.fenced = false
	v = copySwapRunStoppedVerdict(st, "shop.orders", unfenced, false)
	assert.False(t, v.WritesBlocked, "a row whose fence the catalog does not show leaves the table taking writes")
	assert.Contains(t, v.Detail, "run the stopped statement again with migrate --alter, --copy-and-swap, and --block-writes shop.orders to finish it")
	assert.Contains(t, v.Detail, "the checkpoint row remains, but no write fence stands on the source, so the table takes writes meanwhile")
	assert.NotContains(t, v.Detail, "stays fenced")

	v = copySwapRunStoppedVerdict(st, "shop.orders", stoppedLiveRetype, false)
	assert.False(t, v.WritesBlocked, "a live run fences nothing")
	assert.Contains(t, v.Detail, "run the stopped statement again to finish it")
	assert.Contains(t, v.Detail, "or abandon the stopped run without running its change with pg-sprite discard shop.orders")
	assert.NotContains(t, v.Detail, "--block-writes")
}

// The mode mismatch's way out is keyed on the stopped row's phase: before
// cutover a discard abandons the run, and in cutover the swap may have
// committed, so only the finish is offered and the fence is placed on the
// source or its retained copy. Its finish names migrate --alter, which
// takes the acknowledgement on either door's table.
func TestModeMismatchVerdictKeysTheDiscardOnThePhase(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE shop.orders ALTER COLUMN qty TYPE bigint`)
	require.NoError(t, err)
	r, ok := shadowRefusal(schemachange.CauseResumeModeMismatch)
	require.True(t, ok)

	v := modeMismatchVerdict(st, r, holdSlot, true, checkpoint.PhaseCopying)
	assert.True(t, v.WritesBlocked)
	assert.Contains(t, v.Detail, "running this statement with migrate --alter, --copy-and-swap, and --block-writes shop.orders")
	assert.Contains(t, v.Detail, "or abandon it with pg-sprite discard shop.orders")
	assert.Contains(t, v.Detail, "until then the source stays fenced")

	v = modeMismatchVerdict(st, r, holdSlot, true, checkpoint.PhaseCutover)
	assert.True(t, v.WritesBlocked)
	assert.NotContains(t, v.Detail, "pg-sprite discard")
	assert.Contains(t, v.Detail, "its swap may already have committed")
	assert.Contains(t, v.Detail, "until then the source, or after a committed swap its retained copy, stays fenced")

	v = modeMismatchVerdict(st, r, holdSlot, false, checkpoint.PhaseCopying)
	assert.False(t, v.WritesBlocked, "a stopped run whose fence the catalog does not show leaves the table taking writes")
	assert.Contains(t, v.Detail, "the checkpoint row remains, but no write fence stands on the source, so the table takes writes meanwhile")
	assert.NotContains(t, v.Detail, "stays fenced")

	v = modeMismatchVerdict(st, r, holdFence, false, checkpoint.PhaseCutover)
	assert.False(t, v.WritesBlocked)
	assert.NotContains(t, v.Detail, "pg-sprite discard")
	assert.Contains(t, v.Detail, "without --block-writes")
}
