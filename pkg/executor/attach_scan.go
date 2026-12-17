package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// AttachScan says whether an online attach's ATTACH read a table's rows to
// check them against its partition constraint, which it does under ACCESS
// EXCLUSIVE.
type AttachScan string

const (
	// AttachScanSkipped says the ATTACH read none of the table's rows. The
	// server reported that the table's validated constraints imply its
	// partition constraint, or the table has no partition constraint to
	// check: a DEFAULT partition of a parent with no other partition, the
	// parent not itself a partition.
	AttachScanSkipped AttachScan = "skipped"
	// AttachScanNotSkipped says the server did not report the constraint
	// implied, so the ATTACH read the table's rows, or its partitions',
	// under ACCESS EXCLUSIVE: the server did not take the proof CHECK as
	// implying the bound.
	AttachScanNotSkipped AttachScan = "not-skipped"
	// AttachScanNoDefaultPartition says the parent has no DEFAULT partition for
	// the ATTACH to check, or the table is attached as that partition.
	AttachScanNoDefaultPartition AttachScan = "no-default-partition"
)

// The server reports that an ATTACH skipped a scan only in these DEBUG1
// notices (QueuePartitionConstraintValidation), one per relation it did not
// scan, named unqualified and quoted without escaping. A notice carries no
// SQLSTATE or relation field to match instead, so the message text is the
// only signal there is; the server writes it with errmsg_internal, which
// lc_messages does not translate. Every supported major sends the same text,
// which the tests check on each; a major that rewords it reads as a scan.
const (
	attachTableImpliedPrefix   = "partition constraint for table "
	attachDefaultImpliedPrefix = "updated partition constraint for default partition "
	attachImpliedSuffix        = " is implied by existing constraints"
)

// attachScanOf reads whether the ATTACH skipped the scan of the relation
// named name from the notices its session received, the kind of relation
// named by prefix. The server sends one such notice for the relation it was
// asked to check when that relation's constraints imply the partition
// constraint, and otherwise one for each partition below it whose own
// constraints do, so the scan is skipped only when the notice of its kind is
// the relation's alone: a partition of the same name in another schema
// cannot pass for it.
func attachScanOf(notices []string, prefix, name string) AttachScan {
	var ofKind []string
	for _, n := range notices {
		if strings.HasPrefix(n, prefix) && strings.HasSuffix(n, attachImpliedSuffix) {
			ofKind = append(ofKind, n)
		}
	}
	if len(ofKind) == 1 && ofKind[0] == prefix+`"`+name+`"`+attachImpliedSuffix {
		return AttachScanSkipped
	}
	return AttachScanNotSkipped
}

// scans reads from the notices the ATTACH's session received whether it
// skipped the scan of the table and of the DEFAULT partition. A table
// without a partition constraint is checked against nothing, and the server
// then reports nothing either.
func (t attachPartitionTarget) scans(notices []string, noPartitionConstraint bool) (table, deflt AttachScan) {
	table = attachScanOf(notices, attachTableImpliedPrefix, t.bound.table)
	if noPartitionConstraint {
		table = AttachScanSkipped
	}
	deflt = AttachScanNoDefaultPartition
	if t.hasDefault() {
		deflt = attachScanOf(notices, attachDefaultImpliedPrefix, t.deflt.table)
	}
	return table, deflt
}

// attachNotices collects the messages of the notices a session receives.
type attachNotices struct {
	mu       sync.Mutex
	messages []string
}

func (n *attachNotices) add(_ *pgconn.PgConn, notice *pgconn.Notice) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.messages = append(n.messages, notice.Message)
}

func (n *attachNotices) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.messages...)
}

// collectAttachNotices runs attempt on a session of its own, opened as pool
// opens its sessions, and returns the messages of the notices the server
// sent it. A pooled connection hands notices only to the handler its pool
// was built with, so the ATTACH runs here for the run to read them.
func collectAttachNotices(ctx context.Context, pool *pgxpool.Pool, attempt func(session *pgx.Conn) error) (notices []string, err error) {
	collected := &attachNotices{}
	conn, err := dbconn.ConnectPoolSession(ctx, pool, collected.add)
	if err != nil {
		return nil, fmt.Errorf("open the attach's session: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(context.WithoutCancel(ctx)); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the attach's session: %w", closeErr))
		}
	}()
	if err := attempt(conn); err != nil {
		return nil, err
	}
	return collected.all(), nil
}

// askForScanNotices sets client_min_messages to debug1 for the rest of tx,
// so the server sends the ATTACH's DEBUG1 notices of the scans it skips
// however the session is set up.
func askForScanNotices(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "SET LOCAL client_min_messages = debug1"); err != nil {
		return fmt.Errorf("ask for the attach's scan notices: %w", err)
	}
	return nil
}
