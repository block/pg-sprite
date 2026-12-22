package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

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

// The executed verdict's detail names each table the ATTACH may have
// scanned under ACCESS EXCLUSIVE, since a scan the server did not confirm
// skipping may still have been skipped, and says nothing was scanned when
// the server skipped both scans.
func TestOnlineAttachDetailNamesTheTablesTheAttachScanned(t *testing.T) {
	rep := executor.AttachPartitionReport{
		Schema: "app", Table: "events_2026", Attached: true,
		TableScan: executor.AttachScanSkipped, DefaultScan: executor.AttachScanSkipped,
	}
	assert.Equal(t, "in one brief transaction that scanned and built nothing", attachTransactionDetail(rep))

	rep.TableScan = executor.AttachScanNotSkipped
	assert.Equal(t, "in one brief transaction that built nothing and may have scanned app.events_2026 under ACCESS EXCLUSIVE, "+
		"because PostgreSQL did not confirm that the proof CHECK implies the bound", attachTransactionDetail(rep))

	rep.TableScan, rep.DefaultScan = executor.AttachScanSkipped, executor.AttachScanNotSkipped
	assert.Equal(t, "in one brief transaction that built nothing and may have scanned the DEFAULT partition under ACCESS EXCLUSIVE, "+
		"because PostgreSQL did not confirm that the proof CHECK implies the bound", attachTransactionDetail(rep))

	rep.TableScan = executor.AttachScanNotSkipped
	assert.Equal(t, "in one brief transaction that built nothing and may have scanned app.events_2026 and the DEFAULT partition under ACCESS EXCLUSIVE, "+
		"because PostgreSQL did not confirm that the proof CHECK implies the bound", attachTransactionDetail(rep))
}

// A table lock the session cannot confirm was never taken, so the failed
// verdict says nothing was created and that a rerun stops the same way,
// rather than the resume detail of a stop after earlier steps committed.
func TestOnlineAttachFailureVerdictSaysTheLockWasNeverTaken(t *testing.T) {
	st, err := statement.ParseOne(eventsAttach2026)
	require.NoError(t, err)

	v := onlineAttachFailureVerdict(st, fmt.Errorf("attach: %w", dbconn.ErrSessionStartHidden))
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeTableLockUnconfirmed), v.Code)
	assert.Equal(t, sessionStartHiddenDetail("online attach"), v.Detail)

	other := onlineAttachFailureVerdict(st, errors.New("connection reset"))
	assert.Equal(t, "the online attach stopped before it attached the table; what earlier steps gave the table stays, "+
		"so run the same statement again to resume from it", other.Detail)
}
