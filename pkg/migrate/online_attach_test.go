package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

const eventsAttach2026 = `
	ALTER TABLE app.events
	    ATTACH PARTITION app.events_2026
	    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`

// The online attach's upfront stops are refusals: a table the operator can
// fix is environmental. A DEFAULT partition's write window is refused apart,
// by design, naming the acknowledgement that accepts it. Any other stop,
// such as a lost lock session, is not a refusal and ends in a failed
// verdict.
func TestOnlineAttachRefusalClassifiesTheUpfrontStops(t *testing.T) {
	r, ok := onlineAttachRefusal(fmt.Errorf("attach: %w", executor.ErrAttachPartitionTable))
	require.True(t, ok)
	assert.Equal(t, verdict.Environmental(verdict.ReasonUnsupportedStatement), r)

	st, err := statement.ParseOne(eventsAttach2026)
	require.NoError(t, err)
	v := defaultWindowRefusalVerdict(st, fmt.Errorf("attach: %w", executor.ErrAttachPartitionDefaultWindow))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, verdict.ClassByDesign, v.Class)
	assert.Equal(t, verdict.CauseDefaultWriteWindow, v.Cause, "a host routes the opt-in on the cause, not the detail")
	assert.Contains(t, v.Detail, "--accept-default-write-window app.events")
	assert.Contains(t, v.Detail, `Options.AcceptDefaultWriteWindow = "app.events"`)
	assert.Contains(t, v.Detail, "nothing was added to either table")

	_, ok = onlineAttachRefusal(fmt.Errorf("attach: %w", dbconn.ErrTableLockLost))
	assert.False(t, ok, "a stop after the attach began is a failed verdict, not a refusal")
}

// An ATTACH that PostgreSQL scanned, because it did not take a proof as
// implying the bound, still attached the table: the executed verdict
// carries which scan ran, in the executor's tokens, under attach_scans. A
// run that found the table attached ran no ATTACH and carries none.
func TestOnlineAttachVerdictCarriesTheScansOfTheAttach(t *testing.T) {
	rep := executor.AttachPartitionReport{
		ParentSchema: "app", Parent: "events", Schema: "app", Table: "events_2026",
		Bound:       "FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')",
		Attached:    true,
		TableScan:   executor.AttachScanNotSkipped,
		DefaultScan: executor.AttachScanSkipped,
	}
	v := verdict.Verdict{Outcome: verdict.OutcomeExecuted, Statement: eventsAttach2026, AttachScans: attachScans(rep)}
	out, err := v.JSON()
	require.NoError(t, err)
	var decoded struct {
		AttachScans map[string]string `json:"attach_scans"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, map[string]string{"table": "not-skipped", "default_partition": "skipped"}, decoded.AttachScans)

	rep.Attached, rep.TableScan, rep.DefaultScan = false, "", ""
	assert.Nil(t, attachScans(rep))
}

// The executed verdict's detail names each table the ATTACH scanned under
// ACCESS EXCLUSIVE, and says nothing was scanned when the server skipped
// both scans.
func TestOnlineAttachDetailNamesTheTablesTheAttachScanned(t *testing.T) {
	rep := executor.AttachPartitionReport{
		Schema: "app", Table: "events_2026", Attached: true,
		TableScan: executor.AttachScanSkipped, DefaultScan: executor.AttachScanSkipped,
	}
	assert.Equal(t, "in one brief transaction that scanned and built nothing", attachTransactionDetail(rep))

	rep.TableScan = executor.AttachScanNotSkipped
	assert.Equal(t, "in one brief transaction that built nothing but may have scanned app.events_2026 under ACCESS EXCLUSIVE, "+
		"because PostgreSQL did not confirm it took the proof CHECK as implying the bound", attachTransactionDetail(rep))

	rep.TableScan, rep.DefaultScan = executor.AttachScanSkipped, executor.AttachScanNotSkipped
	assert.Equal(t, "in one brief transaction that built nothing but may have scanned the DEFAULT partition under ACCESS EXCLUSIVE, "+
		"because PostgreSQL did not confirm it took the proof CHECK as implying the bound", attachTransactionDetail(rep))

	rep.TableScan = executor.AttachScanNotSkipped
	assert.Equal(t, "in one brief transaction that built nothing but may have scanned app.events_2026 and the DEFAULT partition under ACCESS EXCLUSIVE, "+
		"because PostgreSQL did not confirm it took the proof CHECK as implying the bound", attachTransactionDetail(rep))
}

// A table lock the session cannot confirm was never taken, so the failed
// verdict says nothing was created and that a rerun stops the same way,
// rather than the resume detail of a stop after earlier steps committed.
func TestOnlineAttachFailureVerdictSaysTheLockWasNeverTaken(t *testing.T) {
	st, err := statement.ParseOne(eventsAttach2026)
	require.NoError(t, err)

	v := onlineAttachFailureVerdict(st, executor.AttachPartitionReport{}, fmt.Errorf("attach: %w", dbconn.ErrSessionStartHidden))
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeTableLockUnconfirmed), v.Code)
	assert.Equal(t, sessionStartHiddenDetail("online attach"), v.Detail)

	other := onlineAttachFailureVerdict(st, executor.AttachPartitionReport{}, errors.New("connection reset"))
	assert.Equal(t, "the online attach stopped before it attached the table; what earlier steps gave the table stays, "+
		"so run the same statement again to resume from it", other.Detail)
}

const pt150SaAttach = `
	ALTER TABLE app.pt150
	    ATTACH PARTITION app.pt150_sa
	    FOR VALUES IN ('sa')`

// pt150SaStopped is what the attach of app.pt150_sa reports once it
// resolved the table, which is itself partitioned.
var pt150SaStopped = executor.AttachPartitionReport{ParentSchema: "app", Parent: "pt150", Schema: "app", Table: "pt150_sa"}

// An attach stopped while its index step built the parent's unique index on
// app.pt150_sa, a partitioned table, carries the partitioned build's own
// typed account of its ON ONLY indexes, in the same fields the build's
// verdict uses: partitioned_index_cancel after a stop by the caller or from
// outside, partitioned_index_lock_lost after a lost lock. The detail names the
// same indexes, from the same error, and the code is unchanged.
func TestOnlineAttachFailureVerdictCarriesItsPartitionedIndexStepsLeftovers(t *testing.T) {
	st, err := statement.ParseOne(pt150SaAttach)
	require.NoError(t, err)
	tableIndex := `"app"."pt150_b_region_uq_p16500"`

	t.Run("a caller's cancel", func(t *testing.T) {
		stopped := fmt.Errorf("build the index of partition app.pt150_sa_low: %w: %w", executor.ErrCancelledByCaller, context.Canceled)
		v := onlineAttachFailureVerdict(st, pt150SaStopped, &executor.PartitionedIndexCancelError{Err: stopped, Cause: context.Canceled,
			Removed: []string{tableIndex}})
		assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
		assert.Equal(t, &verdict.PartitionedIndexCancel{Removed: []string{tableIndex}}, v.PartitionedIndexCancel)
		assert.Nil(t, v.PartitionedIndexLockLost)
		assert.Contains(t, v.Detail, `the caller stopped the online attach while it built the parent's index on "app"."pt150_sa"`)
		assert.Contains(t, v.Detail, "it removed "+tableIndex)
	})
	t.Run("a cancel from outside, with the index left", func(t *testing.T) {
		stopped := fmt.Errorf("build the index of partition app.pt150_sa_low: %w", executor.ErrCancelledExternally)
		v := onlineAttachFailureVerdict(st, pt150SaStopped, &executor.PartitionedIndexCancelError{Err: stopped,
			Remaining: []string{tableIndex}, Unwind: errors.New("the cleanup after the stop ran out of its budget")})
		assert.Equal(t, string(executor.CodeCancelledExternally), v.Code)
		assert.Equal(t, &verdict.PartitionedIndexCancel{Remaining: []string{tableIndex}}, v.PartitionedIndexCancel)
		assert.Nil(t, v.PartitionedIndexLockLost)
		assert.Contains(t, v.Detail, "cancelled from outside pg-sprite")
		assert.Contains(t, v.Detail, "to back out, run DROP INDEX "+tableIndex)
	})
	t.Run("a lost lock", func(t *testing.T) {
		lockLost := fmt.Errorf("%w (LK-1): %w: keepalive failed", executor.ErrInvariantViolation, dbconn.ErrTableLockLost)
		v := onlineAttachFailureVerdict(st, pt150SaStopped, &executor.PartitionedIndexLockLostError{Err: lockLost,
			Leftovers: []executor.PartitionedIndexLeftover{
				{Schema: "app", Index: "pt150_b_region_uq_p16500", Table: "pt150_sa", OID: 16520, Partitioned: true, Drop: "DROP INDEX " + tableIndex},
				{Schema: "app", Index: "pt150_b_region_uq_p16500_p16503", Table: "pt150_sa_low", OID: 16521,
					Drop: `DROP INDEX CONCURRENTLY "app"."pt150_b_region_uq_p16500_p16503"`},
			}})
		assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
		assert.Equal(t, &verdict.PartitionedIndexLockLost{Remaining: []verdict.PartitionedIndexLeftover{
			{Index: tableIndex, Table: `"app"."pt150_sa"`, Partitioned: true, Drop: "DROP INDEX " + tableIndex},
			{Index: `"app"."pt150_b_region_uq_p16500_p16503"`, Table: `"app"."pt150_sa_low"`, Drop: `DROP INDEX CONCURRENTLY "app"."pt150_b_region_uq_p16500_p16503"`},
		}}, v.PartitionedIndexLockLost)
		assert.Nil(t, v.PartitionedIndexCancel)
		assert.Contains(t, v.Detail, "the table lock of app.pt150 was lost")
		assert.Contains(t, v.Detail, "dropped no index", "the DEFAULT partition's proof CHECK may still be dropped after the loss")
		assert.Contains(t, v.Detail, `run DROP INDEX CONCURRENTLY "app"."pt150_b_region_uq_p16500_p16503"`)
		assert.Contains(t, v.Detail, "or remove the indexes named")
	})
	// A lock lost with no index of the build left names none, so the detail
	// does not ask to remove the indexes named.
	t.Run("a lost lock that left no index", func(t *testing.T) {
		lockLost := fmt.Errorf("%w (LK-1): %w: keepalive failed", executor.ErrInvariantViolation, dbconn.ErrTableLockLost)
		v := onlineAttachFailureVerdict(st, pt150SaStopped, &executor.PartitionedIndexLockLostError{Err: lockLost})
		assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
		assert.Nil(t, v.PartitionedIndexLockLost)
		assert.Contains(t, v.Detail, "then run the same statement again to resume")
		assert.NotContains(t, v.Detail, "remove the indexes named")
	})
}

// The attach's other stops keep their verdicts and fill neither field: a
// data fault the index step's unique build unwound, and a plain table's
// concurrent build cancelled from outside, which leaves only its own invalid
// index for the rerun.
func TestOnlineAttachFailureVerdictFillsNoPartitionedIndexFieldForOtherStops(t *testing.T) {
	st, err := statement.ParseOne(pt150SaAttach)
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		err  error
		code executor.Code
	}{
		"a data fault the build unwound": {
			err: &executor.PartitionedIndexUnwindError{
				Fault: fmt.Errorf("build the index of partition app.pt150_sa_high: %w", &executor.InvalidIndexError{
					Schema: "app", Index: "pt150_b_region_uq_p16500_p16504", Table: "pt150_sa_high",
					Build:   &pgconn.PgError{Code: "23505", Message: `could not create unique index "pt150_b_region_uq_p16500_p16504"`},
					Cleanup: executor.ErrBuildLeftInvalidIndex,
				}),
				Removed: []string{`"app"."pt150_b_region_uq_p16500"`, `"app"."pt150_b_region_uq_p16500_p16504"`},
			},
			code: executor.CodeDataFault,
		},
		"a plain table's build cancelled from outside": {
			err: fmt.Errorf("give app.events_2027 the index of events_id_idx: %w", &executor.InvalidIndexError{
				Schema: "app", Index: "events_id_idx_p16600", Table: "events_2027",
				Build: executor.ErrCancelledExternally, Cleanup: executor.ErrBuildLeftInvalidIndex,
			}),
			code: executor.CodeInvalidIndexOwnLeftover,
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := onlineAttachFailureVerdict(st, pt150SaStopped, tc.err)
			assert.Equal(t, string(tc.code), v.Code)
			assert.Nil(t, v.PartitionedIndexCancel)
			assert.Nil(t, v.PartitionedIndexLockLost)
		})
	}
}
