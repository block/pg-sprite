package applier_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/applier"
	"github.com/block/pg-sprite/pkg/decode"
)

// switchLeaves reports a reading of every leaf's copy that a test changes
// while the catch-up runs.
type switchLeaves struct {
	mu     sync.Mutex
	leaves applier.LeafPositions
}

func (s *switchLeaves) LeafPositions() applier.LeafPositions {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leaves
}

func (s *switchLeaves) set(leaves applier.LeafPositions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaves = leaves
}

// A tree's catch-up keeps a batch a constraint refuses while any leaf is
// still to be copied, since that leaf's copy could still resolve it, and
// ends with the refusal once every leaf has landed (CO-6). The shadow leaf
// of events_low carries a unique index on note that the source does not,
// and its copy already holds note 'taken' under key 2; an UPDATE gives key
// 4, in the same leaf, that note too. With events_high_a and events_high_b
// unreached, the refused batch is requeued every cycle and the slot is not
// confirmed past it. Once every leaf reads as landed, Run returns
// ErrBatchDeferred, and the shadow never takes key 4's change.
func TestTreeCatchupHoldsARefusedBatchUntilEveryLeafLands(t *testing.T) {
	f := newTreeFixture(t)
	f.createEventsTree(t)
	f.exec(t, `CREATE UNIQUE INDEX ON %[1]s._shadow_events_low (note)`)
	f.exec(t, `INSERT INTO %[1]s._shadow_events (id, note) VALUES (2, 'taken'), (4, 'event 4')`)
	run := f.openTreeRun(t)
	landed := allLanded()
	leaves := &switchLeaves{leaves: applier.LeafPositions{"events_low": landed, "events_high_a": {}, "events_high_b": {}}}
	catchup, err := applier.NewTreeCatchup(run.stream, run.flusher, leaves, applier.CatchupOptions{Interval: 50 * time.Millisecond})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- catchup.Run(ctx, f.pool) }()

	f.exec(t, `UPDATE %[1]s.events SET note = 'taken' WHERE id = 4`)
	refused := currentWALLSN(t, f)
	treeCatchupRun{catchup, done}.awaitStatus(t, "requeue the refused batch on two cycles", func(s applier.Status) bool {
		return s.BatchesDeferred >= 2
	})
	held := catchup.Status()
	assert.Less(t, held.Confirmed, refused, "the slot is not confirmed past the refused change")
	assert.Equal(t, 1, held.Buffered, "key 4's image waits in the buffer")

	leaves.set(applier.LeafPositions{"events_low": landed, "events_high_a": landed, "events_high_b": landed})
	const endDeadline = 30 * time.Second
	select {
	case err := <-done:
		require.ErrorIs(t, err, applier.ErrBatchDeferred)
	case <-time.After(endDeadline):
		t.Fatalf("catch-up did not end on the refusal within %s once every leaf landed; last status %+v", endDeadline, catchup.Status())
	}
	var note string
	shadowLow := pgx.Identifier{f.schema, "_shadow_events_low"}.Sanitize()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT note FROM `+shadowLow+` WHERE id = 4`).Scan(&note))
	assert.Equal(t, "event 4", note, "the refused change never reached the shadow")
}

// currentWALLSN is the server's write position now.
func currentWALLSN(t *testing.T, f treeFixture) decode.LSN {
	t.Helper()
	var text string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT pg_current_wal_lsn()::text`).Scan(&text))
	lsn, err := decode.ParseLSN(text)
	require.NoError(t, err)
	return lsn
}

// treeCatchupRun is a tree's catch-up and the channel its Run returns on.
type treeCatchupRun struct {
	catchup *applier.Catchup
	done    chan error
}

// awaitStatus polls the catch-up's status until ready holds, failing if
// Run returns first or the deadline passes.
func (r treeCatchupRun) awaitStatus(t *testing.T, what string, ready func(applier.Status) bool) {
	t.Helper()
	const statusDeadline = 30 * time.Second
	deadline := time.NewTimer(statusDeadline)
	defer deadline.Stop()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		s := r.catchup.Status()
		if ready(s) {
			return
		}
		select {
		case err := <-r.done:
			t.Fatalf("catch-up returned before it could %s: %v", what, err)
		case <-deadline.C:
			t.Fatalf("catch-up did not %s within %s; last status %+v", what, statusDeadline, s)
		case <-poll.C:
		}
	}
}
