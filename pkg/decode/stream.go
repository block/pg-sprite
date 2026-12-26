package decode

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
)

// ErrUnsupportedChange is returned when the stream decodes a change to the
// target table that the route does not replay row by row — a TRUNCATE. The
// shadow cannot be brought back into step by applying rows, so the stream
// stops and the route decides whether to restart the copy.
var ErrUnsupportedChange = errors.New("the source table received a change the route does not replay")

// ErrStreamEnded is returned when the server ends replication in an orderly
// way — a shutdown with the slot intact — rather than with an error. This
// is the clean resume ST-4 separates from slot loss: the slot survives with
// a position at or below the last confirm (a confirm that only moves the
// slot's confirmed position is not always written out before a shutdown),
// and a new stream started from the caller's own checkpoint continues where
// this one stopped, since the server forwards a start that lies below the
// slot's position.
var ErrStreamEnded = errors.New("the server ended the replication stream")

// protocolVersion is the pgoutput protocol the stream speaks: version 1,
// which every supported server offers, without streaming of in-progress
// transactions, so every change the stream yields has already committed.
const protocolVersion = "1"

// Delivery is what one call to Stream.Next yields: a decoded change, or
// nothing but a position when the server reported progress without a change
// — a transaction's commit, or a keepalive while the table is quiet.
type Delivery struct {
	// Change is the decoded row change; nil for a progress-only delivery.
	Change *ChangeEvent
	// Delivered is the stream's position after this delivery: every
	// transaction that committed at or below it has been yielded in full,
	// so it is the ceiling of what the caller may confirm. A change's own
	// LSN can lie below it, since a transaction is sent when it commits,
	// not when its rows were written. For a change delivery it equals
	// Change.Delivered.
	Delivered LSN
}

// Stream decodes the route's slot into ChangeEvents. It owns one replication
// connection from the start position onwards and keeps two positions: what
// it has delivered to the caller, and what the caller has confirmed applied,
// which is the only position it ever reports to the server (ST-4 — the
// slot's confirmed position is the resume point, so it moves only on the
// caller's word). Both positions order transactions by their commit: a
// transaction is sent whole when it commits, so a change's own LSN can lie
// below either of them.
//
// A Stream's methods are called from one goroutine, its owner. The stream
// also runs a heartbeat of its own, from OpenStream until Close or until
// the stream fails: whenever no report has left the stream for a fraction
// of the server's wal_sender_timeout, it sends the confirmed position, the
// same report a keepalive reply carries, so the server does not end the
// stream while the owner is away from Next — in a flush, waiting on a
// pool. The heartbeat and the owner's Next, Confirm, and Close take turns
// on the connection under one mutex; Next holds it for its whole wait and
// answers keepalives itself. The heartbeat answers for the owner whatever
// the owner is doing, so the server does not end a stream its owner
// neither reads nor closes: the stream keeps its connection, its
// walsender, and its hold on the slot until Close. The server's fast
// shutdown waits for the stream to confirm everything it was sent, so the
// caller confirms Delivered whenever it holds nothing unapplied, and
// closes a stream that can neither confirm nor make progress rather than
// keep it open.
type Stream struct {
	// mu serializes every use of conn — Next's receive and its reports,
	// Confirm's report, the heartbeat's report, and Close — and guards
	// confirmed, failed, and lastReport, which the heartbeat reads or
	// writes. The owner's own reads of confirmed need no lock, since only
	// the owner writes it.
	mu       sync.Mutex
	conn     *pgconn.PgConn
	slotName string
	target   preflight.CopySwapTarget
	// start is the position decoding was requested from; a transaction
	// that committed above it may carry changes written below it.
	start     LSN
	delivered LSN
	confirmed LSN
	// clock times the reports for the heartbeat.
	clock progress.Clock
	// lastReport is when the last report left the stream, or when
	// replication started before the first.
	lastReport time.Time
	// heartbeat owns the heartbeat's goroutine; stopHeartbeat, closed once
	// through stopOnce, stops it, and heartbeatDone closes when it has
	// returned. The channels are unset on a stream that never started one.
	heartbeat     sync.WaitGroup
	stopHeartbeat chan struct{}
	heartbeatDone chan struct{}
	stopOnce      sync.Once
	// serverWALEnd is the walsender's send position from its last
	// keepalive; a change does not move it, since a change's XLogData
	// carries only the change's own position.
	serverWALEnd LSN
	// relations holds each relation as pgoutput last described it, by OID:
	// the target table for a plain table's stream, each leaf partition
	// that has had a change for a partition tree's. It is empty until the
	// first change arrives.
	relations map[uint32]*relation
	// leaves maps each leaf partition of a partition tree's target to its
	// name, as the run read them (ReadTreeLeaves); it is nil for a plain
	// table's stream.
	leaves        map[uint32]string
	inTransaction bool
	// xid is the transaction being yielded, from its BEGIN; every change
	// inside it is stamped with it.
	xid uint32
	// failed is the error that ended the stream, returned from then on.
	failed error
}

// OpenStream starts decoding the target's slot from a position, on a fresh
// replication connection built from cfg and proven to be a session of the
// catalog session's cluster on the target's database — a database of the
// target's name on another cluster holds a slot of the same derived name,
// whose rows would otherwise arrive as this target's changes. catalog is
// the pool, or one connection of the caller's for a caller that holds a
// pool connection open while it opens the stream and must not wait on
// the pool for a second. The position is the
// slot's consistent point for a first run or
// the checkpointed applied position for a resume; the server replays every
// transaction that committed above the slot's confirmed position, so a
// resume sees again what it applied but never confirmed. The exported
// snapshot of a Slot is unaffected, since the slot's own connection is not
// used. The caller closes the stream on every path: until Close, its
// heartbeat keeps the connection answered and the slot held. A partition
// tree's root opens with OpenTreeStream instead.
func OpenStream(ctx context.Context, cfg dbconn.Config, catalog dbconn.RowQuerier, target preflight.CopySwapTarget, from LSN) (*Stream, error) {
	if target.Tree() {
		return nil, fmt.Errorf("%w: ST-3: %s.%s is a partition tree's root, whose stream opens with the run's leaves",
			ErrInvariantViolation, target.Schema(), target.Table())
	}
	return openStream(ctx, cfg, catalog, TreeLeaves{target: target}, from)
}

// OpenTreeStream is OpenStream for a partition tree's root: the stream
// decodes the run's leaves, which the run read once for the root with
// ReadTreeLeaves, and names on each change the leaf it was written to.
// Before it starts, it reads the tree's leaves again and refuses with
// ErrSourceTreeChanged when they are no longer the run's, so a partition
// attached between two streams of a run never joins the second.
func OpenTreeStream(ctx context.Context, cfg dbconn.Config, catalog dbconn.RowQuerier, leaves TreeLeaves, from LSN) (*Stream, error) {
	if !leaves.target.Tree() {
		return nil, fmt.Errorf("%w: ST-3: a tree's stream opens with the leaves ReadTreeLeaves read for its root, and these were not", ErrInvariantViolation)
	}
	return openStream(ctx, cfg, catalog, leaves, from)
}

// openStream opens the stream for OpenStream and OpenTreeStream on
// run.target; run carries no leaves for a plain table.
func openStream(ctx context.Context, cfg dbconn.Config, catalog dbconn.RowQuerier, run TreeLeaves, from LSN) (*Stream, error) {
	target := run.target
	name, err := decodingName(target)
	if err != nil {
		return nil, err
	}
	if from == 0 {
		return nil, fmt.Errorf("%w: ST-4: stream from slot %s has no start position", ErrInvariantViolation, name)
	}

	conn, err := dbconn.ConnectReplication(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open stream from slot %s: %w", name, err)
	}
	// INV: ST-3 — the slot is named for the target's database on the
	// catalog session's cluster; a connection anywhere else would decode
	// another database's slot of the same name.
	identity, err := proveSameServer(ctx, conn, catalog)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open stream from slot %s: %w", name, err), conn.Close(ctx))
	}
	if identity.database != target.Database() {
		return nil, errors.Join(fmt.Errorf("%w: ST-3: replication connection is on database %q, the target is in %q",
			ErrInvariantViolation, identity.database, target.Database()), conn.Close(ctx))
	}

	if target.Tree() {
		// INV: ST-3 — a tree's stream decodes the run's leaves, and opens
		// only while they are still the tree's.
		if err := requireRunLeaves(ctx, catalog, run); err != nil {
			return nil, errors.Join(fmt.Errorf("open stream from slot %s: %w", name, err), conn.Close(ctx))
		}
	}

	senderTimeout, err := readSenderTimeout(ctx, conn)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open stream from slot %s: %w", name, err), conn.Close(ctx))
	}

	err = pglogrepl.StartReplication(ctx, conn, name, pglogrepl.LSN(from), pglogrepl.StartReplicationOptions{
		Mode: pglogrepl.LogicalReplication,
		PluginArgs: []string{
			"proto_version '" + protocolVersion + "'",
			"publication_names " + quoteLiteral(name),
		},
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("start replication from slot %s at %s: %w", name, from, err), conn.Close(ctx))
	}
	clock := progress.WallClock{}
	s := &Stream{conn: conn, slotName: name, target: target, start: from, delivered: from, clock: clock, lastReport: clock.Now(),
		relations: make(map[uint32]*relation), leaves: run.byOID}
	s.startHeartbeat(context.WithoutCancel(ctx), heartbeatInterval(senderTimeout))
	return s, nil
}

// quoteLiteral renders s as a SQL string literal for a replication command,
// which takes its options as literals rather than parameters.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// Slot is the name of the slot the stream decodes, so a caller can inspect
// the slot it is confirming to.
func (s *Stream) Slot() string { return s.slotName }

// Start is the position decoding was requested from. The server never
// decodes from below the slot's confirmed position, so a request below it
// is forwarded there; what the stream was actually sent first shows in the
// first delivery's position.
func (s *Stream) Start() LSN { return s.start }

// Delivered is the position every transaction yielded so far committed at
// or below, and the ceiling of what the caller may confirm.
func (s *Stream) Delivered() LSN { return s.delivered }

// ServerWALEnd is the walsender's send position from its last keepalive —
// the end of the last record it decoded — and never less than Delivered. A
// change does not move it: a change's XLogData carries the change's own
// position, which under commit ordering can lie below Delivered. Delivered
// subtracted from it is a lower bound on the stream's lag, not the lag
// itself: while the walsender works through a backlog, most of the backlog
// is WAL it has not decoded yet, so the figure stays small exactly when the
// stream is furthest behind. Lag against the server's WAL end is measured
// on a pool, against pg_current_wal_lsn(). Delivered until the server
// reports.
func (s *Stream) ServerWALEnd() LSN { return max(s.serverWALEnd, s.delivered) }

// Next yields the next delivery: a decoded change, or a progress-only
// delivery when a transaction commits or the server sends a keepalive. When
// nothing arrives within wait it yields the current position with no
// change, so a quiet table never blocks the caller for longer than wait. A
// keepalive that asks for a reply is answered with the confirmed position,
// never the server's own. An error from the server, a change the stream
// cannot decode, a report the connection cannot carry, or the server ending
// replication (ErrStreamEnded) ends the stream: the error is returned now
// and from every later call.
//
// A wait that runs out is also reported to the server, with the confirmed
// position, so the stream is never silent for longer than wait. Each wait
// that runs out costs one report, so on a quiet table wait is also the
// report interval: a caller that polls with a short wait sends a message
// per call, and before the first Confirm each report draws a keepalive back.
// The report is what wakes a walsender that missed the signal for committed
// WAL: the walsender registers for that signal only after it has checked
// the flush position, and a commit that lands in between is noticed only on
// its next wake — a message from the client, or its own keepalive tick at
// half wal_sender_timeout. Logical replication subscribers mask the same
// gap by reporting their status on an interval; the stream reports on the
// caller's wait instead, so the changes it is owed arrive within wait, not
// within half wal_sender_timeout. The report's write is bounded by neither
// wait nor ctx: a peer that has stopped reading can hold the call until the
// socket's send buffer is full and then fails.
func (s *Stream) Next(ctx context.Context, wait time.Duration) (Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != nil {
		return Delivery{}, s.failed
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		msg, err := s.conn.ReceiveMessage(waitCtx)
		if err != nil {
			if waitElapsed(ctx, waitCtx, err) {
				if err := s.sendStatus(ctx, s.confirmed); err != nil {
					return Delivery{}, s.fail(err)
				}
				return s.progress(), nil
			}
			return Delivery{}, s.fail(fmt.Errorf("receive from slot %s: %w", s.slotName, err))
		}
		delivery, yielded, err := s.handleMessage(ctx, msg)
		if err != nil {
			return Delivery{}, s.fail(err)
		}
		if yielded {
			return delivery, nil
		}
	}
}

// handleMessage dispatches one message the connection received in copy-both
// mode. yielded is true when the message produces a delivery.
func (s *Stream) handleMessage(ctx context.Context, msg pgproto3.BackendMessage) (Delivery, bool, error) {
	switch msg := msg.(type) {
	case *pgproto3.CopyData:
		return s.handleCopyData(ctx, msg.Data)
	case *pgproto3.ErrorResponse:
		pgErr := pgconn.ErrorResponseToPgError(msg)
		return Delivery{}, false, fmt.Errorf("stream from slot %s: %w", s.slotName, pgErr)
	case *pgproto3.CopyDone, *pgproto3.CommandComplete:
		// The server leaves copy-both mode when it shuts down with the
		// slot intact.
		return Delivery{}, false, fmt.Errorf("%w: slot %s at %s", ErrStreamEnded, s.slotName, s.confirmed)
	case *pgproto3.NoticeResponse:
		return s.handleNotice(msg)
	case *pgproto3.ParameterStatus:
		// An asynchronous message the connection has already recorded.
		return Delivery{}, false, nil
	default:
		return Delivery{}, false, fmt.Errorf("%w: ST-4: stream from slot %s received %T outside of copy-both mode",
			ErrInvariantViolation, s.slotName, msg)
	}
}

// warningSeverity is the unlocalized severity of a notice the walsender
// sends when it will not send something.
const warningSeverity = "WARNING"

// handleNotice takes one notice the server sent in copy-both mode. A notice
// below warning is informational. A warning is the walsender saying it will
// not send something — the changes under a publication it skipped loading —
// and is the stream's one chance to stop before a keepalive moves Delivered
// past them.
func (s *Stream) handleNotice(msg *pgproto3.NoticeResponse) (Delivery, bool, error) {
	if msg.SeverityUnlocalized != warningSeverity {
		return Delivery{}, false, nil
	}
	// INV: ST-4 — a change the walsender withheld is never delivered, so a
	// position past it must not be either.
	pgErr := pgconn.ErrorResponseToPgError((*pgproto3.ErrorResponse)(msg))
	return Delivery{}, false, fmt.Errorf("%w: ST-4: stream from slot %s: the server will withhold changes: %w",
		ErrInvariantViolation, s.slotName, pgErr)
}

// waitElapsed reports whether a receive error is only the wait running out:
// the wait's own deadline passed while the caller's context is still live,
// which leaves the connection usable.
func waitElapsed(ctx, waitCtx context.Context, err error) bool {
	return pgconn.Timeout(err) && errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
}

// handleCopyData dispatches one replication message. yielded is true when
// the message produces a delivery.
func (s *Stream) handleCopyData(ctx context.Context, data []byte) (delivery Delivery, yielded bool, err error) {
	if len(data) == 0 {
		return Delivery{}, false, fmt.Errorf("%w: ST-4: stream from slot %s received an empty replication message",
			ErrInvariantViolation, s.slotName)
	}
	switch data[0] {
	case pglogrepl.PrimaryKeepaliveMessageByteID:
		keepalive, err := pglogrepl.ParsePrimaryKeepaliveMessage(data[1:])
		if err != nil {
			return Delivery{}, false, fmt.Errorf("stream from slot %s: keepalive: %w", s.slotName, err)
		}
		return s.handleKeepalive(ctx, keepalive)
	case pglogrepl.XLogDataByteID:
		xld, err := pglogrepl.ParseXLogData(data[1:])
		if err != nil {
			return Delivery{}, false, fmt.Errorf("stream from slot %s: WAL data: %w", s.slotName, err)
		}
		return s.handleWALData(xld)
	default:
		return Delivery{}, false, fmt.Errorf("%w: ST-4: stream from slot %s received replication message %q",
			ErrInvariantViolation, s.slotName, data[0])
	}
}

// handleKeepalive records the server's position, delivers it when it is
// safe to, and answers a reply request. Between transactions the keepalive
// position is one every transaction sent so far committed below, so it is
// delivered; inside a transaction it is not, since the transaction being
// sent commits above it and has not been yielded in full.
func (s *Stream) handleKeepalive(ctx context.Context, keepalive pglogrepl.PrimaryKeepaliveMessage) (Delivery, bool, error) {
	s.serverWALEnd = LSN(keepalive.ServerWALEnd)
	// INV: ST-4 — Delivered never names a position a transaction not yet
	// yielded in full committed at or below.
	if !s.inTransaction {
		s.raiseDelivered(s.serverWALEnd)
	}
	if keepalive.ReplyRequested {
		if err := s.sendStatus(ctx, s.confirmed); err != nil {
			return Delivery{}, false, err
		}
	}
	return s.progress(), true, nil
}

// handleWALData decodes one pgoutput message. The carrying WAL position is
// the change's LSN; the delivered position it arrives with is the stream's
// at that moment, which lies below the transaction's commit. The message's
// server position is not the walsender's: for logical decoding the server
// writes the record's own position into both fields, so only a keepalive
// moves ServerWALEnd.
func (s *Stream) handleWALData(xld pglogrepl.XLogData) (Delivery, bool, error) {
	msg, err := pglogrepl.Parse(xld.WALData)
	if err != nil {
		return Delivery{}, false, fmt.Errorf("%w: stream from slot %s at %s: %w",
			ErrInvariantViolation, s.slotName, LSN(xld.WALStart), err)
	}
	switch msg := msg.(type) {
	case *pglogrepl.BeginMessage:
		if s.inTransaction {
			return Delivery{}, false, fmt.Errorf("%w: ST-4: stream from slot %s at %s: BEGIN inside a transaction",
				ErrInvariantViolation, s.slotName, LSN(xld.WALStart))
		}
		s.inTransaction = true
		s.xid = msg.Xid
		return Delivery{}, false, nil
	case *pglogrepl.CommitMessage:
		if !s.inTransaction {
			return Delivery{}, false, fmt.Errorf("%w: ST-4: stream from slot %s at %s: COMMIT outside a transaction",
				ErrInvariantViolation, s.slotName, LSN(xld.WALStart))
		}
		s.inTransaction = false
		s.raiseDelivered(LSN(msg.TransactionEndLSN))
		return s.progress(), true, nil
	case *pglogrepl.RelationMessage:
		return Delivery{}, false, s.recordRelation(msg)
	case *pglogrepl.InsertMessage:
		ev, err := s.decodeInsert(msg, LSN(xld.WALStart))
		return s.deliverChange(ev, err)
	case *pglogrepl.UpdateMessage:
		ev, err := s.decodeUpdate(msg, LSN(xld.WALStart))
		return s.deliverChange(ev, err)
	case *pglogrepl.DeleteMessage:
		ev, err := s.decodeDelete(msg, LSN(xld.WALStart))
		return s.deliverChange(ev, err)
	case *pglogrepl.TruncateMessage:
		return Delivery{}, false, fmt.Errorf("%w: TRUNCATE of %s at %s",
			ErrUnsupportedChange, s.truncatedRelations(msg), LSN(xld.WALStart))
	case *pglogrepl.TypeMessage, *pglogrepl.OriginMessage:
		return Delivery{}, false, nil
	default:
		return Delivery{}, false, fmt.Errorf("%w: ST-4: stream from slot %s at %s: pgoutput message %T",
			ErrInvariantViolation, s.slotName, LSN(xld.WALStart), msg)
	}
}

// deliverChange stamps a decoded change with the delivered position it
// arrives with and the transaction it belongs to, and wraps it as a
// delivery; a decoding error yields nothing.
func (s *Stream) deliverChange(ev *ChangeEvent, err error) (Delivery, bool, error) {
	if err != nil {
		return Delivery{}, false, err
	}
	ev.Delivered = s.delivered
	ev.Xid = s.xid
	return Delivery{Change: ev, Delivered: s.delivered}, true, nil
}

// truncatedRelations names the relations a TRUNCATE emptied: the target
// for a plain table's stream, and for a partition tree's each leaf by the
// name the run read it under, or by OID when it is not one of the run's.
func (s *Stream) truncatedRelations(msg *pglogrepl.TruncateMessage) string {
	if s.leaves == nil {
		return fmt.Sprintf("%s.%s", s.target.Schema(), s.target.Table())
	}
	named := make([]string, 0, len(msg.RelationIDs))
	for _, id := range msg.RelationIDs {
		if name, ok := s.leaves[id]; ok {
			named = append(named, fmt.Sprintf("%s.%s", s.target.Schema(), name))
			continue
		}
		named = append(named, fmt.Sprintf("relation %d", id))
	}
	return strings.Join(named, ", ")
}

// recordRelation checks a relation message against what it must describe
// and against the description the stream already holds for that relation;
// a second description that differs is a shape change.
func (s *Stream) recordRelation(msg *pglogrepl.RelationMessage) error {
	want, err := s.expectedRelation(msg)
	if err != nil {
		return err
	}
	rel, err := newRelation(msg, want)
	if err != nil {
		return err
	}
	if s.leaves != nil {
		rel.partition = want.Table()
	}
	if held, ok := s.relations[rel.id]; ok && !held.sameShape(rel) {
		return fmt.Errorf("%w: %s.%s", ErrSourceShapeChanged, msg.Namespace, msg.RelationName)
	}
	s.relations[rel.id] = rel
	return nil
}

// expectedRelation is what a relation message must describe: the target
// table for a plain table's stream, and for a partition tree's the run's
// leaf partition of the message's OID. An OID that is not one of the run's
// leaves, and a leaf the message names otherwise than the run read it, one
// renamed or moved to another schema since, are ErrSourceTreeChanged.
func (s *Stream) expectedRelation(msg *pglogrepl.RelationMessage) (relationTarget, error) {
	if s.leaves == nil {
		return s.target, nil
	}
	name, ok := s.leaves[msg.RelationID]
	if !ok {
		return nil, fmt.Errorf("%w: stream for the tree rooted at %s.%s decoded relation %s.%s, OID %d, which is not one of the run's leaf partitions",
			ErrSourceTreeChanged, s.target.Schema(), s.target.Table(), msg.Namespace, msg.RelationName, msg.RelationID)
	}
	if msg.Namespace != s.target.Schema() || msg.RelationName != name {
		return nil, fmt.Errorf("%w: stream for the tree rooted at %s.%s decoded leaf %s.%s, OID %d, as %s.%s",
			ErrSourceTreeChanged, s.target.Schema(), s.target.Table(), s.target.Schema(), name, msg.RelationID, msg.Namespace, msg.RelationName)
	}
	return leafTarget{schema: s.target.Schema(), table: name, pkColumn: s.target.PKColumn(), oid: msg.RelationID}, nil
}

// changeRelation is the relation a change message refers to, which must be
// one the stream holds a description of and must arrive inside a
// transaction.
func (s *Stream) changeRelation(relationID uint32, lsn LSN) (*relation, error) {
	if !s.inTransaction {
		return nil, fmt.Errorf("%w: ST-4: stream from slot %s at %s: change outside a transaction",
			ErrInvariantViolation, s.slotName, lsn)
	}
	if len(s.relations) == 0 {
		return nil, fmt.Errorf("%w: ST-4: stream from slot %s at %s: change before any relation",
			ErrInvariantViolation, s.slotName, lsn)
	}
	rel, ok := s.relations[relationID]
	if !ok {
		return nil, fmt.Errorf("%w: ST-3: stream from slot %s at %s: change to relation %d, which no relation message described",
			ErrInvariantViolation, s.slotName, lsn, relationID)
	}
	return rel, nil
}

func (s *Stream) decodeInsert(msg *pglogrepl.InsertMessage, lsn LSN) (*ChangeEvent, error) {
	rel, err := s.changeRelation(msg.RelationID, lsn)
	if err != nil {
		return nil, err
	}
	columns, err := decodeColumns(rel, msg.Tuple)
	if err != nil {
		return nil, fmt.Errorf("insert at %s: %w", lsn, err)
	}
	key, err := decodeKey(rel, msg.Tuple)
	if err != nil {
		return nil, fmt.Errorf("insert at %s: %w", lsn, err)
	}
	return &ChangeEvent{Kind: Insert, LSN: lsn, Partition: rel.partition, Key: key, Columns: columns}, nil
}

// decodeUpdate reads the new image and, when pgoutput sent an old tuple —
// the key under DEFAULT replica identity when it changed, the whole row
// under FULL — the key the row had, which is reported as OldKey only when
// it differs (CO-4: a key-moving UPDATE is a deletion and an image).
func (s *Stream) decodeUpdate(msg *pglogrepl.UpdateMessage, lsn LSN) (*ChangeEvent, error) {
	rel, err := s.changeRelation(msg.RelationID, lsn)
	if err != nil {
		return nil, err
	}
	columns, err := decodeColumns(rel, msg.NewTuple)
	if err != nil {
		return nil, fmt.Errorf("update at %s: %w", lsn, err)
	}
	key, err := decodeKey(rel, msg.NewTuple)
	if err != nil {
		return nil, fmt.Errorf("update at %s: %w", lsn, err)
	}
	ev := &ChangeEvent{Kind: Update, LSN: lsn, Partition: rel.partition, Key: key, Columns: columns}
	if msg.OldTuple != nil {
		oldKey, err := decodeKey(rel, msg.OldTuple)
		if err != nil {
			return nil, fmt.Errorf("update at %s: old tuple: %w", lsn, err)
		}
		if oldKey != key {
			ev.OldKey = &oldKey
		}
	}
	return ev, nil
}

// decodeDelete reads the deleted row's key from the old tuple, which both
// admitted replica identities send.
func (s *Stream) decodeDelete(msg *pglogrepl.DeleteMessage, lsn LSN) (*ChangeEvent, error) {
	rel, err := s.changeRelation(msg.RelationID, lsn)
	if err != nil {
		return nil, err
	}
	key, err := decodeKey(rel, msg.OldTuple)
	if err != nil {
		return nil, fmt.Errorf("delete at %s: %w", lsn, err)
	}
	return &ChangeEvent{Kind: Delete, LSN: lsn, Partition: rel.partition, Key: key}, nil
}

// raiseDelivered moves the delivered position forward; a position already
// passed is left alone.
func (s *Stream) raiseDelivered(lsn LSN) {
	if lsn > s.delivered {
		s.delivered = lsn
	}
}

// progress is the delivery for a position with no change.
func (s *Stream) progress() Delivery { return Delivery{Delivered: s.delivered} }

// fail records the error that ended the stream and returns it.
func (s *Stream) fail(err error) error {
	s.failed = err
	return err
}

// Close stops the heartbeat and ends the replication connection. The slot
// persists with the position last confirmed. A heartbeat report held in
// its write by a server that has stopped reading holds Close until ctx
// ends; Close then closes the connection's socket under the write and
// returns ctx's cause together with whatever the close itself returned,
// so a Close with a deadline returns by it.
func (s *Stream) Close(ctx context.Context) error {
	stopErr := s.endHeartbeat(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.conn.Close(ctx); err != nil {
		return errors.Join(stopErr, fmt.Errorf("close stream from slot %s: %w", s.slotName, err))
	}
	return stopErr
}
