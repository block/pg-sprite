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
	// partition constraint, or the server records no partition constraint
	// for the attached table, so there was nothing to check: a DEFAULT
	// partition with no other partition beside it, under a parent that has
	// no partition constraint of its own.
	AttachScanSkipped AttachScan = "skipped"
	// AttachScanNotSkipped says the server did not confirm the constraint
	// implied, so the ATTACH may have read the table's rows, or its
	// partitions', under ACCESS EXCLUSIVE. For a partitioned table the
	// server reports each partition it skipped rather than the table, so a
	// table whose partitions were all skipped, or that shares its name with
	// a partition below it, is reported not skipped although its rows may
	// not have been read.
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

// impliedNotices is what an ATTACH's session keeps of its skipped-scan
// notices of one kind: how many the server sent and the first one's
// message, which is all attachScanOf reads. A tree of any size costs one
// count and one message per kind.
type impliedNotices struct {
	count int
	first string
}

func (k *impliedNotices) add(message string) {
	if k.count == 0 {
		k.first = message
	}
	k.count++
}

// attachNotices is what the session kept of the ATTACH's notices: the
// skipped-scan notices for a table and for a DEFAULT partition.
type attachNotices struct {
	table, deflt impliedNotices
}

// attachScanOf reads whether the ATTACH skipped the scan of the relation
// named name, the kind of relation named by prefix, from the notices of
// that kind its session received. The server sends one such notice for the
// relation it was asked to check when that relation's constraints imply the
// partition constraint, and otherwise one for each partition below it whose
// own constraints do, so the scan is skipped only when the notice of its
// kind is the relation's alone: a partition of the same name in another
// schema cannot pass for it.
func attachScanOf(notices impliedNotices, prefix, name string) AttachScan {
	if notices.count == 1 && notices.first == prefix+`"`+name+`"`+attachImpliedSuffix {
		return AttachScanSkipped
	}
	return AttachScanNotSkipped
}

// attachScanFacts is what the server records, inside the ATTACH's
// transaction, that the notices alone cannot tell.
type attachScanFacts struct {
	// partitionConstraint is false when the attached table has no
	// partition constraint, so the ATTACH checked nothing and the server
	// sent no notice.
	partitionConstraint bool
	// tableNameBelow and defaultNameBelow are set when a partition below
	// the table, or below the DEFAULT partition, has the same unqualified
	// name, so its notice reads as the table's own.
	tableNameBelow, defaultNameBelow bool
}

// attachScanFactsSQL reads, for the attached table $1 named $2 and the
// DEFAULT partition $3 named $4, whether the table has a partition
// constraint and whether a partition below either shares its name. A
// DEFAULT partition of 0, when the parent has none, has no tree. Every
// relation, function, and operator is pg_catalog-qualified (CO-9).
const attachScanFactsSQL = `SELECT
		pg_catalog.pg_get_partition_constraintdef($1::pg_catalog.oid) IS NOT NULL,
		EXISTS (SELECT 1
		          FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) tree
		          JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tree.relid
		         WHERE tree.level OPERATOR(pg_catalog.>) 0
		           AND c.relname OPERATOR(pg_catalog.=) $2::pg_catalog.name),
		EXISTS (SELECT 1
		          FROM pg_catalog.pg_partition_tree($3::pg_catalog.oid::pg_catalog.regclass) tree
		          JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tree.relid
		         WHERE tree.level OPERATOR(pg_catalog.>) 0
		           AND c.relname OPERATOR(pg_catalog.=) $4::pg_catalog.name)`

// readAttachScanFacts reads the attached table's scan facts. It runs after
// the ATTACH, under the locks it holds, so the tree it reads is the one the
// ATTACH checked.
func readAttachScanFacts(ctx context.Context, q querier, t attachPartitionTarget) (attachScanFacts, error) {
	var f attachScanFacts
	err := q.QueryRow(ctx, attachScanFactsSQL, t.bound.tableOID, t.bound.table, t.deflt.tableOID, t.deflt.table).
		Scan(&f.partitionConstraint, &f.tableNameBelow, &f.defaultNameBelow)
	if err != nil {
		return f, fmt.Errorf("read what the attach of %s checked: %w", t.bound.qualified(), err)
	}
	return f, nil
}

// scans reads from the notices the ATTACH's session received whether it
// skipped the scan of the table and of the DEFAULT partition. A table
// without a partition constraint is checked against nothing, and the server
// then reports nothing either. A notice that a partition of the same name
// below the table could have sent is not read as the table's.
func (t attachPartitionTarget) scans(notices attachNotices, facts attachScanFacts) (table, deflt AttachScan) {
	table = attachScanOf(notices.table, attachTableImpliedPrefix, t.bound.table)
	if facts.tableNameBelow {
		table = AttachScanNotSkipped
	}
	if !facts.partitionConstraint {
		table = AttachScanSkipped
	}
	deflt = AttachScanNoDefaultPartition
	if t.hasDefault() {
		deflt = attachScanOf(notices.deflt, attachDefaultImpliedPrefix, t.deflt.table)
		if facts.defaultNameBelow {
			deflt = AttachScanNotSkipped
		}
	}
	return table, deflt
}

// attachNoticeCollector keeps the skipped-scan notices a session receives
// and drops every other notice, so the DEBUG1 messages the ATTACH asks for
// cost no memory while it holds its locks.
type attachNoticeCollector struct {
	mu   sync.Mutex
	kept attachNotices
}

func (c *attachNoticeCollector) add(_ *pgconn.PgConn, notice *pgconn.Notice) {
	c.keep(notice.Message)
}

func (c *attachNoticeCollector) keep(message string) {
	if !strings.HasSuffix(message, attachImpliedSuffix) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case strings.HasPrefix(message, attachTableImpliedPrefix):
		c.kept.table.add(message)
	case strings.HasPrefix(message, attachDefaultImpliedPrefix):
		c.kept.deflt.add(message)
	}
}

func (c *attachNoticeCollector) notices() attachNotices {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kept
}

// collectAttachNotices runs attempt on a session of its own, opened as pool
// opens its sessions, and returns the skipped-scan notices the server sent
// it. A pooled connection hands notices only to the handler its pool was
// built with, so the ATTACH runs here for the run to read them.
func collectAttachNotices(ctx context.Context, pool *pgxpool.Pool, attempt func(session *pgx.Conn) error) (notices attachNotices, err error) {
	collected := &attachNoticeCollector{}
	conn, err := dbconn.ConnectPoolSession(ctx, pool, collected.add)
	if err != nil {
		return attachNotices{}, fmt.Errorf("open the attach's session: %w", err)
	}
	defer func() {
		// The close sends the server a Terminate, which a wedged socket can
		// hold, so it is capped as the executor's other session cleanups
		// are. pgconn shuts the socket however the close ends, so the
		// session is gone either way, and a close that fails after the
		// attempt succeeded leaves the attempt's outcome standing: the
		// ATTACH committed, and the error would report a stopped attach
		// that in fact ran.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
		defer cancel()
		if closeErr := conn.Close(closeCtx); closeErr != nil && err != nil {
			err = errors.Join(err, fmt.Errorf("close the attach's session: %w", closeErr))
		}
	}()
	if err := attempt(conn); err != nil {
		return attachNotices{}, err
	}
	return collected.notices(), nil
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
