package executor

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// The online CREATE TABLE ... PARTITION OF. The plain statement takes
// ACCESS EXCLUSIVE on the parent, so it waits behind every reader and
// writer of the tree and every query queued behind it waits too. This flow
// creates the table standalone, with the parent's columns, which locks the
// parent only to read it, and then runs the online attach of that table
// with the CREATE's own bound, which locks the parent SHARE UPDATE
// EXCLUSIVE.

// AttachPartitionStepTable is the table the online create of a partition
// creates before it attaches it.
const AttachPartitionStepTable AttachPartitionStepKind = "table"

// The Action of the table step.
const (
	createPartitionTableCreated = "created"
	createPartitionTableFound   = "found"
)

// CreatePartitionOnline runs a reviewed CREATE TABLE name PARTITION OF
// schema.parent FOR VALUES ... online, and returns once the table is a
// partition of the parent.
//
// The statement is a bare CREATE TABLE ... PARTITION OF the
// statement.CreatedPartition reads, on the preflighted partitioned table; a
// statement in another form is refused with statement.ErrCreatePartitionShape
// before anything runs. An unqualified name creates the table in the
// parent's schema, where the plain statement, run under AttemptSearchPath of
// that schema, would create it. Under the parent's advisory table lock
// (LK-1) the run:
//
//  1. creates the table, when it does not exist, as CREATE TABLE name (LIKE
//     parent ...) with the parent's columns, their defaults, generation
//     expressions, storage, and compression, and its CHECK constraints; the
//     table holds no rows, so the CHECKs it is given are validated at once.
//     Identity is not copied: a table of its own would draw on a sequence of
//     its own, and the attach gives the column the parent's identity on the
//     servers whose partitions carry it;
//  2. runs the online attach of that table with the CREATE's own bound (see
//     AttachPartitionOnline), which gives it the parent's indexes and
//     foreign keys and attaches it without a scan.
//
// A rerun resumes: a table of that name found standalone and empty, as a
// run that stopped before the attach left it, is attached; one found
// attached to the parent is reported as found. A table of that name that
// holds rows is refused with ErrAttachPartitionTable, before anything is
// changed: the plain statement creates a new, empty partition, and would
// fail on a name already taken.
//
// The report is the attach's, with the table step first.
func CreatePartitionOnline(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string, o AttachPartitionOptions) (AttachPartitionReport, error) {
	return createPartitionAt(ctx, cfg, pool, pt, sql, o, nil, 0)
}

// CreatePartitionOnlineAsStep is CreatePartitionOnline reported to the run
// step at, as AttachPartitionOnlineAsStep is.
func CreatePartitionOnlineAsStep(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string, o AttachPartitionOptions, at RunStep) (AttachPartitionReport, error) {
	if err := at.validate(); err != nil {
		return AttachPartitionReport{}, err
	}
	return createPartitionAt(ctx, cfg, pool, pt, sql, o, at.Tracker, at.Step)
}

func createPartitionAt(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string, o AttachPartitionOptions, tracker *progress.Tracker, runStep int) (AttachPartitionReport, error) {
	created, ok, err := statement.CreatedPartition(sql)
	if err != nil {
		return AttachPartitionReport{ParentSchema: pt.Schema(), Parent: pt.Table()}, err
	}
	if !ok {
		return AttachPartitionReport{ParentSchema: pt.Schema(), Parent: pt.Table()},
			fmt.Errorf("%w: not a single CREATE TABLE ... PARTITION OF", statement.ErrCreatePartitionShape)
	}
	return attachPartitionWith(ctx, cfg, pool, pt, created.AttachSQL, true, o, tracker, runStep)
}

// createTable creates the table the attach takes, or finds it, and records
// which in the report.
func (f attachPartitionFlow) createTable(ctx context.Context) error {
	schema := f.attach.Schema
	if schema == "" {
		schema = f.attach.ParentSchema
	}
	table := pgx.Identifier{schema, f.attach.Name}.Sanitize()
	action := createPartitionTableFound
	err := briefTx{pool: f.pool}.run(ctx, "create the table "+table, f.searchPath, true, func(ctx context.Context, tx pgx.Tx) error {
		found, ok, err := relationByName(ctx, tx, schema, f.attach.Name)
		if err != nil {
			return err
		}
		if ok {
			return refuseTableWithRows(ctx, tx, found)
		}
		create := createPartitionTableSQL(table, pgx.Identifier{f.attach.ParentSchema, f.attach.Parent}.Sanitize())
		f.started(progress.OperationBrief, create)
		if _, err := tx.Exec(ctx, create); err != nil {
			return fmt.Errorf("create the table %s: %w", table, err)
		}
		action = createPartitionTableCreated
		return nil
	})
	if err != nil {
		return err
	}
	f.record(AttachPartitionStepTable, f.attach.Name, action)
	return nil
}

// refuseTableWithRows refuses a standalone plain table that holds rows. Any
// other relation found under the name is left to the attach, which refuses
// what is not a standalone plain table with the parent's columns and finds
// a table already attached to the parent.
func refuseTableWithRows(ctx context.Context, tx pgx.Tx, found relationFacts) error {
	if found.relkind != "r" || found.isPartition {
		return nil
	}
	table := pgx.Identifier{found.schema, found.name}.Sanitize()
	var rows bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM ONLY "+table+")").Scan(&rows); err != nil {
		return fmt.Errorf("read whether %s holds rows: %w", table, err)
	}
	if rows {
		return fmt.Errorf("%w: %s already exists and holds rows, and the CREATE makes a new, empty partition",
			ErrAttachPartitionTable, table)
	}
	return nil
}

// createPartitionTableSQL creates table standalone with parent's columns:
// what CREATE TABLE ... PARTITION OF gives a partition before it attaches
// it, less the identity, which the attach gives.
func createPartitionTableSQL(table, parent string) string {
	return "CREATE TABLE " + table + " (LIKE " + parent +
		" INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING STORAGE INCLUDING COMPRESSION INCLUDING CONSTRAINTS)"
}
