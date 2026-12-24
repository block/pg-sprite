package executor

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests are the read-back a stopped online partitioned retype names
// its leftover copies from: it names what a rerun reuses or drops, and only
// that, so its DROP statements never reach an index that is not the
// retype's.

// codeKeyStop builds the copies of eventsRetypeTree's events_code_day_key
// and returns the stop of a retype that read that index and built them.
func (f attachProofFixture) codeKeyStop(t *testing.T) (retypeStop, []retypeIndexCopy) {
	t.Helper()
	root, copies := f.codeKeyCopies(t)
	node := retypeIndexNode{oid: root.oid, schema: f.schema, name: "events_code_day_key", tableOID: f.tableOID(t, "events")}
	return retypeStop{roots: []retypeIndexNode{node}, known: copies}, copies
}

// readBackNames is the quoted qualified name of each copy the read-back of
// stop names, in its order.
func (f attachProofFixture) readBackNames(t *testing.T, stop retypeStop) []string {
	t.Helper()
	left, err := stop.standingCopies(t.Context(), briefTx{pool: f.pool})
	require.NoError(t, err)
	names := make([]string, 0, len(left))
	for _, cp := range left {
		names = append(names, pgx.Identifier{cp.Schema, cp.Index}.Sanitize())
		assert.Equal(t, "DROP INDEX CONCURRENTLY "+names[len(names)-1], cp.Drop)
	}
	return names
}

// copyNameOf is the quoted qualified name of the copy on partition.
func copyNameOf(copies []retypeIndexCopy, partition string) string {
	for _, cp := range copies {
		if cp.partition.name == partition {
			return pgx.Identifier{cp.index.schema, cp.index.name}.Sanitize()
		}
	}
	return ""
}

// An index of another definition under a copy's name, such as a unique
// index an operator created there, is not a copy: findCopy refuses to use
// it, and the read-back leaves it out, so no DROP is offered for it.
func TestRetypeReadBackLeavesOutAnotherIndexUnderACopysName(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		stop, copies := f.codeKeyStop(t)
		taken := copyNameOf(copies, "events_2026")
		f.exec(t, fmt.Sprintf(`
			DROP INDEX %[1]s;
			CREATE UNIQUE INDEX %[2]s ON %%[1]s.events_2026 (id)`, taken, pgx.Identifier{copies[0].index.name}.Sanitize()))

		names := f.readBackNames(t, stop)

		assert.Equal(t, []string{copyNameOf(copies, "events_2027_eu"), copyNameOf(copies, "events_2027_rest")}, names)
	})
}

// A recovery renames an invalid copy to its quarantine name before it drops
// it, so a stop during that drop leaves the quarantined index. The
// read-back names it with its DROP, as a rerun's copy step would drop it.
func TestRetypeReadBackNamesAnIndexARecoveryQuarantined(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		stop, copies := f.codeKeyStop(t)
		f.exec(t, `
			INSERT INTO %[1]s.events VALUES
				(4, 'a', 'us', '2026-05-01')`)
		_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE UNIQUE INDEX CONCURRENTLY events_2026_code_key ON %s.events_2026 (code)`, f.schema))
		require.Error(t, err, "the duplicate codes leave the build's index invalid")
		oid := f.retypeIndexes(t, "events_2026")["events_2026_code_key"].oid
		quarantined := quarantineName(oid)
		f.exec(t, `ALTER INDEX %[1]s.events_2026_code_key RENAME TO `+quarantined)

		names := f.readBackNames(t, stop)

		assert.Equal(t, []string{
			copyNameOf(copies, "events_2026"),
			pgx.Identifier{f.schema, quarantined}.Sanitize(),
			copyNameOf(copies, "events_2027_eu"),
			copyNameOf(copies, "events_2027_rest"),
		}, names)
	})
}

// A partition detached after its copy was built is no longer in the tree
// the read-back walks, but the copy stands on it. The read-back finds it
// again by the OID the run recorded and names it after the tree's copies.
func TestRetypeReadBackNamesACopyOnAPartitionDetachedSince(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		stop, copies := f.codeKeyStop(t)
		f.exec(t, `ALTER TABLE %[1]s.events DETACH PARTITION %[1]s.events_2026`)

		names := f.readBackNames(t, stop)

		assert.Equal(t, []string{
			copyNameOf(copies, "events_2027_eu"),
			copyNameOf(copies, "events_2027_rest"),
			copyNameOf(copies, "events_2026"),
		}, names)
	})
}
