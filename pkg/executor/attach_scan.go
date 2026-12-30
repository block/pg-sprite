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
	// AttachScanNotSkipped says the server did not report the constraint
	// implied, so the ATTACH may have read the table's rows, or its
	// partitions', under ACCESS EXCLUSIVE: the server did not confirm it
	// took the proof CHECK as implying the bound. For a partitioned table
	// the server reports each partition it skipped rather than the table,
	// so a table whose partitions were all skipped, or that shares its
	// name with a partition below it, is reported not skipped although
	// its rows may not have been read.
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
func (t attachPartitionTarget) scans(notices []string, facts attachScanFacts) (table, deflt AttachScan) {
	table = attachScanOf(notices, attachTableImpliedPrefix, t.bound.table)
	if facts.tableNameBelow {
		table = AttachScanNotSkipped
	}
	if !facts.partitionConstraint {
		table = AttachScanSkipped
	}
	deflt = AttachScanNoDefaultPartition
	if t.hasDefault() {
		deflt = attachScanOf(notices, attachDefaultImpliedPrefix, t.deflt.table)
		if facts.defaultNameBelow {
			deflt = AttachScanNotSkipped
		}
	}
	return table, deflt
}

// attachNotices collects the messages of the notices a session receives
// that say a scan was skipped, at most two of each kind: attachScanOf reads
// a kind's scan as skipped only when it holds exactly one notice, so a
// third changes nothing, and the collection stays bounded however many
// partitions the server reports or other DEBUG1 messages it sends.
type attachNotices struct {
	mu       sync.Mutex
	messages []string
	perKind  map[string]int
}

// attachNoticesPerKind is how many notices of one kind attachNotices keeps.
const attachNoticesPerKind = 2

func (n *attachNotices) add(_ *pgconn.PgConn, notice *pgconn.Notice) {
	kind, ok := attachNoticeKind(notice.Message)
	if !ok {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.perKind == nil {
		n.perKind = map[string]int{}
	}
	if n.perKind[kind] == attachNoticesPerKind {
		return
	}
	n.perKind[kind]++
	n.messages = append(n.messages, notice.Message)
}

// attachNoticeKind is the prefix of a notice that says a scan was skipped,
// and false for every other notice.
func attachNoticeKind(message string) (string, bool) {
	if !strings.HasSuffix(message, attachImpliedSuffix) {
		return "", false
	}
	for _, prefix := range []string{attachTableImpliedPrefix, attachDefaultImpliedPrefix} {
		if strings.HasPrefix(message, prefix) {
			return prefix, true
		}
	}
	return "", false
}

func (n *attachNotices) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.messages...)
}

// collectAttachNotices runs attempt on a session of its own, opened as pool
// opens its sessions, and returns the messages of the notices the server
// sent it that say a scan was skipped (attachNotices). A pooled connection
// hands notices only to the handler its pool was built with, so the ATTACH
// runs here for the run to read them.
func collectAttachNotices(ctx context.Context, pool *pgxpool.Pool, attempt func(session *pgx.Conn) error) (notices []string, err error) {
	collected := &attachNotices{}
	conn, err := dbconn.ConnectPoolSession(ctx, pool, collected.add)
	if err != nil {
		return nil, fmt.Errorf("open the attach's session: %w", err)
	}
	defer func() {
		// The close outlives a stopped run, bounded as every other cleanup
		// is, so a wedged socket cannot hold the run open. Over TLS the
		// bound is sessionCleanupTimeout plus crypto/tls's own wait to send
		// close_notify, which fails the close with an error. pgconn shuts
		// the socket however the close ends, so the session is gone either
		// way, and a close that fails after the attempt succeeded leaves
		// the attempt's outcome standing: the ATTACH committed, and the
		// error would report a stopped attach that in fact ran. pkg/executor
		// has no logger, so that close error is dropped.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
		defer cancel()
		if closeErr := conn.Close(closeCtx); closeErr != nil && err != nil {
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
