package executor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The online create of a DEFAULT partition runs beside the parent's readers
// and writers. Creating the table takes ACCESS SHARE on the parent, the
// attach SHARE UPDATE EXCLUSIVE, and neither conflicts with a reader's
// ACCESS SHARE or a writer's ROW EXCLUSIVE; the ACCESS EXCLUSIVE locks the
// run takes are on the new table alone, which no one else holds, and a
// DEFAULT bound adds no proof to any other table.

// One session has read events and another has written a row to it, and
// both transactions stay open, holding their locks on events and
// events_2026 throughout. The online create of events_rest as the DEFAULT
// partition completes under them: had any step queued behind either
// session, it would have failed on its lock budget, or waited out a holder
// wait far longer than the run, before the holders end. Both then commit,
// and the writer's row is in events_2026.
//
// The parent has no index. The index step builds each of the parent's
// indexes concurrently, and PostgreSQL's concurrent build waits for every
// transaction in the database whose snapshot is older than the build, open
// readers and writers of the parent among them; that wait belongs to the
// build, under its own budget, not to a lock on the parent.
func TestCreatePartitionOnlineMakesTheDefaultPartitionWhileAReaderAndAWriterHoldTheParent(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date NOT NULL,
				CONSTRAINT events_day_known CHECK (day >= '2000-01-01')
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			INSERT INTO %[1]s.events VALUES (1, '2026-03-01')`)

		reader, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = reader.Rollback(context.WithoutCancel(t.Context())) })
		var rows int
		require.NoError(t, reader.QueryRow(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s.events`, f.schema)).Scan(&rows))
		require.Equal(t, 1, rows)
		writer, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = writer.Rollback(context.WithoutCancel(t.Context())) })
		_, err = writer.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.events VALUES (2, '2026-04-01')`, f.schema))
		require.NoError(t, err)

		// A holder wait longer than the run may take, so a wait on either
		// session would show in its duration.
		o := attachFlowOptions
		o.HolderWait = 2 * time.Minute
		rep, err := f.createOnlineWith(t, createEventsRestOnline, o)
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Less(t, rep.Duration, o.HolderWait)
		assert.Equal(t, "DEFAULT", f.partitionBound(t, "events_rest"))

		require.NoError(t, reader.Commit(t.Context()))
		require.NoError(t, writer.Commit(t.Context()))
		assert.Equal(t, 1, f.rowsOnly(t, "events_2026", 2))
	})
}
