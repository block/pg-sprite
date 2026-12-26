package decode_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
)

const (
	// streamWait bounds one Next call; a quiet table yields a progress
	// delivery after it.
	streamWait = 200 * time.Millisecond
	// streamDeadline bounds how long a test waits for a change or a
	// position it has caused the server to produce.
	streamDeadline = 15 * time.Second
)

// fixtureStream is a stream the fixture opened. It keeps the fixture so a
// helper that gives up waiting on the stream can report what the server
// side of it was doing (see walsenderReport).
type fixtureStream struct {
	*decode.Stream
	f slotFixture
}

// openStream opens the route's stream from a position and arranges for it
// to be closed after the test.
func (f slotFixture) openStream(t *testing.T, from decode.LSN) fixtureStream {
	t.Helper()
	return f.openStreamWith(t, f.cfg, from)
}

// openStreamWith is openStream on a connection built from cfg instead of
// the fixture's own, for a test that needs a hook on the dial.
func (f slotFixture) openStreamWith(t *testing.T, cfg dbconn.Config, from decode.LSN) fixtureStream {
	t.Helper()
	var stream *decode.Stream
	var err error
	if f.target.Tree() {
		stream, err = decode.OpenTreeStream(t.Context(), cfg, f.pool, f.leaves, from)
	} else {
		stream, err = decode.OpenStream(t.Context(), cfg, f.pool, f.target, from)
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		// A test that already closed the stream leaves a closed connection
		// behind, whose second close is a no-op.
		if err := stream.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("close stream: %v", err)
		}
	})
	return fixtureStream{Stream: stream, f: f}
}

// failDeadline fails the test because the stream did not produce what the
// caller waited for within the stream deadline, with the walsender's side
// of the story attached: a stream that is quiet because the walsender is
// asleep, is still starting, or has sent nothing but keepalives are
// different failures the client cannot tell apart from the silence.
func (s fixtureStream) failDeadline(t *testing.T, what string) {
	t.Helper()
	require.FailNow(t, what, s.f.walsenderReport(t, s.Stream))
}

// nextChange reads deliveries until one carries a change, within the
// stream deadline.
func nextChange(t *testing.T, stream fixtureStream) decode.ChangeEvent {
	t.Helper()
	return *nextChangeDelivery(t, stream).Change
}

// nextChangeDelivery reads deliveries until one carries a change, within
// the stream deadline, and returns the whole delivery.
func nextChangeDelivery(t *testing.T, stream fixtureStream) decode.Delivery {
	t.Helper()
	deadline := time.Now().Add(streamDeadline)
	for time.Now().Before(deadline) {
		d, err := stream.Next(t.Context(), streamWait)
		require.NoError(t, err)
		if d.Change != nil {
			return d
		}
	}
	stream.failDeadline(t, "no change was delivered before the stream deadline")
	return decode.Delivery{}
}

// nextChanges reads n changes in stream order.
func nextChanges(t *testing.T, stream fixtureStream, n int) []decode.ChangeEvent {
	t.Helper()
	changes := make([]decode.ChangeEvent, 0, n)
	for range n {
		changes = append(changes, nextChange(t, stream))
	}
	return changes
}

// assertSameChange asserts two streams decoded the same change. The
// delivered position a change arrives with belongs to the stream that
// delivered it — a keepalive between transactions raises it — so it is
// left out of the comparison.
func assertSameChange(t *testing.T, want, got decode.ChangeEvent) {
	t.Helper()
	want.Delivered, got.Delivered = 0, 0
	assert.Equal(t, want, got)
}

// nextError reads deliveries until the stream fails, within the stream
// deadline, and returns the error that ended it.
func nextError(t *testing.T, stream fixtureStream) error {
	t.Helper()
	deadline := time.Now().Add(streamDeadline)
	for time.Now().Before(deadline) {
		if _, err := stream.Next(t.Context(), streamWait); err != nil {
			return err
		}
	}
	stream.failDeadline(t, "the stream did not fail before the stream deadline")
	return nil
}

// awaitDelivered reads progress until the stream has delivered at least the
// position, within the stream deadline; a change arriving meanwhile fails
// the test, since the caller expects a quiet table.
func awaitDelivered(t *testing.T, stream fixtureStream, atLeast decode.LSN) {
	t.Helper()
	deadline := time.Now().Add(streamDeadline)
	for time.Now().Before(deadline) {
		d, err := stream.Next(t.Context(), streamWait)
		require.NoError(t, err)
		require.Nil(t, d.Change, "the table is expected to be quiet")
		if d.Delivered >= atLeast {
			return
		}
	}
	stream.failDeadline(t, fmt.Sprintf("the stream did not deliver %s before the stream deadline", atLeast))
}

// exec runs one statement on the fixture's pool.
func (f slotFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(sql, f.schema), args...)
	require.NoError(t, err)
}

// confirmedFlush is the position the server has recorded for the slot.
func (f slotFixture) confirmedFlush(t *testing.T, slot *decode.Slot) decode.LSN {
	t.Helper()
	status, found, err := decode.InspectSlot(t.Context(), f.pool, slot.Name())
	require.NoError(t, err)
	require.True(t, found)
	return status.ConfirmedFlushLSN
}

// assertConfirmedFlushBecomes polls until the server's recorded position
// for the slot equals want; a status update is applied by the walsender
// after it is received, not synchronously with the client's send. The
// stream is the one that confirmed, so a timeout reports its walsender.
func (s fixtureStream) assertConfirmedFlushBecomes(t *testing.T, slot *decode.Slot, want decode.LSN) {
	t.Helper()
	reached := assert.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.Equal(collect, want, s.f.confirmedFlush(t, slot))
	}, streamDeadline, 50*time.Millisecond)
	if !reached {
		s.failDeadline(t, fmt.Sprintf("the slot did not reach %s before the stream deadline", want))
	}
}

// assertWALSenderFlushBecomes polls until the walsender holding the slot
// records want as the position the client last reported flushed, which
// proves the server has read a status update before the test asks what the
// server did with it. The stream is the one that confirmed, so a timeout
// reports its walsender.
func (s fixtureStream) assertWALSenderFlushBecomes(t *testing.T, slot *decode.Slot, want decode.LSN) {
	t.Helper()
	reached := assert.EventuallyWithT(t, func(collect *assert.CollectT) {
		var text *string
		err := s.f.pool.QueryRow(t.Context(), `
			SELECT r.flush_lsn::text
			FROM pg_catalog.pg_stat_replication AS r
			JOIN pg_catalog.pg_replication_slots AS s ON s.active_pid = r.pid
			WHERE s.slot_name = $1`, slot.Name()).Scan(&text)
		if !assert.NoError(collect, err) || !assert.NotNil(collect, text, "the walsender has read no status update") {
			return
		}
		got, err := decode.ParseLSN(*text)
		if assert.NoError(collect, err) {
			assert.Equal(collect, want, got)
		}
	}, streamDeadline, 50*time.Millisecond)
	if !reached {
		s.failDeadline(t, fmt.Sprintf("the walsender did not record %s as flushed before the stream deadline", want))
	}
}

// slotWALSenderHasReply reports whether the walsender holding the slot has
// received a status report from its client: reply_time is null until the
// first one arrives. A slot no walsender holds has received none.
func (f slotFixture) slotWALSenderHasReply(t *testing.T, slot *decode.Slot) bool {
	t.Helper()
	var replied bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT COALESCE(bool_or(r.reply_time IS NOT NULL), false)
		FROM pg_catalog.pg_stat_replication AS r
		JOIN pg_catalog.pg_replication_slots AS s ON s.active_pid = r.pid
		WHERE s.slot_name = $1`, slot.Name()).Scan(&replied))
	return replied
}

// walSenderReply is what the walsender holding a slot last heard from its
// client: when the last status report arrived, and the flush position it
// carried — absent until a report carries one, and again after a report
// that carries none.
type walSenderReply struct {
	at    time.Time
	flush *decode.LSN
}

// slotWALSenderReply reads the slot's walsender's record of the last status
// report; a slot whose walsender has received none has a zero time.
func (f slotFixture) slotWALSenderReply(t *testing.T, slot *decode.Slot) walSenderReply {
	t.Helper()
	var (
		at    *time.Time
		flush *string
	)
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT r.reply_time, r.flush_lsn::text
		FROM pg_catalog.pg_stat_replication AS r
		JOIN pg_catalog.pg_replication_slots AS s ON s.active_pid = r.pid
		WHERE s.slot_name = $1`, slot.Name()).Scan(&at, &flush))
	reply := walSenderReply{}
	if at != nil {
		reply.at = *at
	}
	if flush != nil {
		lsn, err := decode.ParseLSN(*flush)
		require.NoError(t, err)
		reply.flush = &lsn
	}
	return reply
}

// awaitWALSenderReply reads progress from a quiet table until the walsender
// holding the slot has received a status report from the stream, within
// the stream deadline; a change arriving meanwhile fails the test. The
// first Next calls can return the keepalive the walsender sends as it
// starts streaming, so the wait is not guaranteed to run out on any one
// of them.
func awaitWALSenderReply(t *testing.T, stream fixtureStream, slot *decode.Slot) {
	t.Helper()
	deadline := time.Now().Add(streamDeadline)
	for time.Now().Before(deadline) {
		d, err := stream.Next(t.Context(), streamWait)
		require.NoError(t, err)
		require.Nil(t, d.Change, "the table is expected to be quiet")
		if stream.f.slotWALSenderHasReply(t, slot) {
			return
		}
	}
	stream.failDeadline(t, "the walsender received no status report before the stream deadline")
}

// column is one present text column of a decoded change.
func column(name, value string) decode.Column {
	return decode.PresentColumn(name, value)
}

// absentColumn is a column pgoutput omitted as an unchanged TOAST value.
func absentColumn(name string) decode.Column {
	return decode.AbsentColumn(name)
}
