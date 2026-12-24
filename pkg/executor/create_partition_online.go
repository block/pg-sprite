package executor

import (
	"context"
	"errors"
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
// schema.parent FOR VALUES ... or DEFAULT online, and returns once the table
// is a partition of the parent.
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
//     expressions, storage, and compression, and its CHECK constraints, in
//     the tablespace and with the table access method the parent records
//     for its partitions, as PARTITION OF places it, read in the create's
//     transaction under the ACCESS SHARE lock on the parent the LIKE
//     needs, so a change of the parent's placement either commits before
//     the read or waits for the create; the table holds no rows, so the
//     CHECKs it is given are validated at once. A role without CREATE on
//     that tablespace, other than the database's default, is refused by
//     the server (SQLSTATE 42501), as the plain statement is, and nothing
//     is created; the refusal carries no code of its own
//     (CodeExecutionFailed), and the server's error stays in the chain.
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
// holds rows, and a partitioned table of that name, are refused with
// ErrAttachPartitionTable, before anything is changed: the plain statement
// creates a new, empty plain partition, and would fail on a name already
// taken. So is one that other tables inherit from, whose children's rows
// the emptiness check of the table alone does not see. The table must still
// be empty and plain when the ATTACH takes its lock, so rows a writer adds
// before then are refused the same way. A resume takes any empty standalone
// plain table of that name whose columns match the parent's by name, type,
// and collation, not only one a stopped run made: one created by hand with
// other defaults, storage, or column order, or in another tablespace or with
// another access method, is attached as it is, where it is.
//
// A relation under the name that is not a plain table, and then the
// refusals that depend only on the parent, a parent that is not a
// partitioned table, a DEFAULT partition whose rows the exclusion proof cannot
// prove or whose write window was not accepted, a bound the attach cannot
// prove, and a parent index or key the attach cannot give the table, are
// refused before the table is created, so they leave nothing behind.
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
	report := AttachPartitionReport{ParentSchema: pt.Schema(), Parent: pt.Table()}
	created, ok, err := statement.CreatedPartition(sql)
	// A statement of another shape is the attach's shape refusal, so it
	// carries that refusal's permanent code.
	if errors.Is(err, statement.ErrCreatePartitionShape) {
		return report, fmt.Errorf("%w: %w", ErrAttachPartitionUnsupportedShape, err)
	}
	if err != nil {
		return report, err
	}
	if !ok {
		return report, fmt.Errorf("%w: %w: not a single CREATE TABLE ... PARTITION OF",
			ErrAttachPartitionUnsupportedShape, statement.ErrCreatePartitionShape)
	}
	return attachPartitionWith(ctx, cfg, pool, pt, created.AttachSQL, true, o, tracker, runStep)
}

// createTable creates the table the attach takes, or finds it, and records
// which in the report.
func (f attachPartitionFlow) createTable(ctx context.Context) error {
	schema := partitionSchema(f.attach)
	if _, err := f.refuseParent(ctx, schema); err != nil {
		return err
	}
	if f.opts.afterParentChecked != nil {
		f.opts.afterParentChecked()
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
		parent := pgx.Identifier{f.attach.ParentSchema, f.attach.Parent}.Sanitize()
		tablespace, accessMethod, err := lockParentPlacement(ctx, tx, parent)
		if err != nil {
			return err
		}
		create := createPartitionTableSQL(table, parent, tablespace, accessMethod)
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

// refuseTableWithRows refuses, at the create step, what refuseParent
// refuses of a relation under the name, for one that took the name after
// refuseParent read it, and a standalone plain table that holds rows. A
// partitioned table is refused even as a partition. Any other relation that
// is already a partition is left to the attach, which finds a table already
// attached to the parent and refuses one of another parent.
func refuseTableWithRows(ctx context.Context, tx pgx.Tx, found relationFacts) error {
	if err := refusePartitionedTable(found); err != nil {
		return err
	}
	if found.isPartition {
		return nil
	}
	if err := refuseNameKind(found); err != nil {
		return err
	}
	return requireNoRows(ctx, tx, found.schema, found.name)
}

// refuseNameKind refuses a relation under the partition's name that the
// online create never takes: a partitioned table (refusePartitionedTable),
// and any relation that is not a table, such as an index, a view, a
// materialized view, or a foreign table, which the attach would refuse
// too. A plain table passes, for the create step to read for rows.
func refuseNameKind(found relationFacts) error {
	if err := refusePartitionedTable(found); err != nil {
		return err
	}
	if found.relkind == "r" {
		return nil
	}
	return fmt.Errorf("%w: %s is %s, and the online create makes a new, empty plain table; %s",
		ErrAttachPartitionTable, pgx.Identifier{found.schema, found.name}.Sanitize(), describeRelation(found), freeTheNameRemedy)
}

// refusePartitionedTable refuses a partitioned table under the partition's
// name. The CREATE makes a new, empty plain table, so a partitioned table is
// not one it would create, and its partitions may hold rows the emptiness
// check, which reads the table alone, does not see.
func refusePartitionedTable(found relationFacts) error {
	if found.relkind != "p" {
		return nil
	}
	return fmt.Errorf("%w: %s is a partitioned table, and the online create makes a new, empty plain table; %s",
		ErrAttachPartitionTable, pgx.Identifier{found.schema, found.name}.Sanitize(), freeTheNameRemedy)
}

// freeTheNameRemedy tells the operator how to get past a relation under the
// partition's name that the online create refuses.
const freeTheNameRemedy = "rename or drop it, or give the partition another name"

// requireCreatedTableEmpty refuses, under the ATTACH's lock, the table the
// online create attaches when it holds rows: a writer may have added rows
// since the create step read it. It reads the table by the OID the attach
// resolved, under that OID's current name, so a rename is followed. Its
// kind needs no second read: the attach refused a partitioned table when
// it resolved this OID, and no statement turns a relation of one kind into
// another in place, while a relation that replaced the name has another
// OID, which the ATTACH's own proof of its names refuses.
func requireCreatedTableEmpty(ctx context.Context, tx pgx.Tx, oid uint32) error {
	found, ok, err := relationByOID(ctx, tx, oid)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: the table %d to attach does not exist under the ATTACH's lock", ErrAttachPartitionTable, oid)
	}
	return requireNoRows(ctx, tx, found.schema, found.name)
}

// requireNoRows refuses the table schema.table, not its partitions, when it
// holds rows: the CREATE makes a new, empty partition.
func requireNoRows(ctx context.Context, q querier, schema, name string) error {
	table := pgx.Identifier{schema, name}.Sanitize()
	var rows bool
	if err := q.QueryRow(ctx, "SELECT EXISTS (SELECT FROM ONLY "+table+")").Scan(&rows); err != nil {
		return fmt.Errorf("read whether %s holds rows: %w", table, err)
	}
	if rows {
		return fmt.Errorf("%w: %s holds rows, and the CREATE makes a new, empty partition",
			ErrAttachPartitionTable, table)
	}
	return nil
}

// refuseParent returns, before the table is created, the refusals the run
// can make without creating it: a relation under the name that the create
// never takes, then those that depend only on the parent, a parent that is
// not a partitioned table, a DEFAULT partition whose rows the exclusion
// proof cannot prove or whose write window the caller did not accept, a
// DEFAULT partition at all for a DEFAULT bound, a bound the attach cannot
// prove, and a parent index or key the attach cannot give the table
// (requireCreatedPartitionIndexesSupported). Each would otherwise
// stop the run after the create, and leave an empty table under the name
// for the operator to drop. A table under the name that is already a
// partition is left to the attach, which finds a table a finished run
// attached, or refuses one of another parent. Any other relation under the
// name that is not a plain table is refused first, as
// ErrAttachPartitionTable (refuseNameKind), before the parent is read. A
// standalone table under the name, which a stopped run leaves and its rerun
// attaches, is read like a table still to create, so the dry run of a
// resume reports the window the attach opens, and is also refused for a
// column the constraint step could not set NOT NULL
// (requireAttachNotNullsSupported), since the create step takes it as it is.
// opensWindow reports a DEFAULT partition whose write window the caller
// accepted, which the attach will open; it is false when a partition
// already stands under the name.
func (f attachPartitionFlow) refuseParent(ctx context.Context, schema string) (opensWindow bool, err error) {
	var parentNode partitionNode
	// standalone is the plain table found under the name, which the create
	// step takes as it is; its oid is 0 when the create will make one.
	var standalone attachTable
	err = briefTx{pool: f.pool}.run(ctx, "resolve the parent of the partition", f.searchPath, false, func(ctx context.Context, tx pgx.Tx) error {
		found, exists, err := relationByName(ctx, tx, schema, f.attach.Name)
		if err != nil {
			return err
		}
		if exists && found.isPartition {
			return nil
		}
		// A relation the create never takes is refused before the parent is
		// read, so a refusal that depends on the parent, such as the DEFAULT
		// partition's write window, is never the one reported for it.
		if exists {
			if err := refuseNameKind(found); err != nil {
				return err
			}
			standalone = attachTable{oid: found.oid, schema: found.schema, name: found.name}
		}
		parent, err := f.resolveParent(ctx, tx)
		if err != nil {
			return err
		}
		parentNode = partitionNode{oid: parent.oid, schema: parent.schema, name: parent.name, relkind: parent.relkind}
		deflt, err := readAttachDefault(ctx, tx, parent)
		if err != nil {
			return err
		}
		if deflt.oid == 0 {
			return nil
		}
		// A DEFAULT bound opens no window, and the attach refuses a second
		// DEFAULT partition; refusing it here keeps the table uncreated. It
		// is refused before the existing one's tree is read, which only a
		// FOR VALUES bound proves.
		if f.attach.Bound.Default {
			return secondDefaultPartition(deflt)
		}
		if err := requireAttachDefaultTree(ctx, tx, deflt.oid, qualifiedName(deflt.schema, deflt.name)); err != nil {
			return err
		}
		opensWindow = true
		return f.refuseDefaultWindow(qualifiedName(deflt.schema, deflt.name))
	})
	if err != nil {
		return false, err
	}
	// No parent was read: a partition already stands under the name.
	if parentNode.oid == 0 {
		return false, nil
	}
	if _, _, err = deriveAttachBoundCheck(ctx, briefTx{pool: f.pool}, parentNode.oid, f.attach.Bound); err != nil {
		return false, err
	}
	err = briefTx{pool: f.pool}.run(ctx, "read the parent's indexes and NOT NULL columns", f.searchPath, false, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireStandaloneNotNullsSupported(ctx, tx, parentNode.oid, standalone); err != nil {
			return err
		}
		return requireCreatedPartitionIndexesSupported(ctx, tx, parentNode)
	})
	if err != nil {
		return false, err
	}
	return opensWindow, nil
}

// AdmitCreatePartitionParent is the dry run's reading of the online create
// of a partition's refusals before it creates the table, for a bare
// CREATE TABLE schema.name PARTITION OF schema.parent FOR VALUES ... or
// DEFAULT, read from the live catalog on pool without the parent's lock: the
// checks the run makes before it creates the table, in its order. A
// relation under the partition's name that is not a plain table, and not
// already a partition, is ErrAttachPartitionTable before anything of the
// parent is read. A parent that is not a partitioned table is
// ErrNotPartitionedTable, a DEFAULT partition whose rows the exclusion proof
// cannot prove, or any DEFAULT partition for a DEFAULT bound, is
// ErrAttachPartitionTable, one whose write window acceptDefaultWindow does
// not accept is ErrAttachPartitionDefaultWindow, a bound the attach cannot
// prove carries CodeAttachPartitionBoundUnprovable, and a parent index or key
// the attach cannot give the table carries CodeAttachPartitionIndexUnsupported.
// A partition already under the
// name is admitted, as the run leaves it to the attach; a standalone table
// under the name, a stopped run's, is read like a table still to create.
// opensWindow reports
// that the run will open the DEFAULT partition's write window, which only
// an accepted window admits.
func AdmitCreatePartitionParent(ctx context.Context, pool *pgxpool.Pool, sql string, acceptDefaultWindow bool) (opensWindow bool, err error) {
	created, ok, err := statement.CreatedPartition(sql)
	if errors.Is(err, statement.ErrCreatePartitionShape) {
		return false, fmt.Errorf("%w: %w", ErrAttachPartitionUnsupportedShape, err)
	}
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("%w: %w: not a single CREATE TABLE ... PARTITION OF",
			ErrAttachPartitionUnsupportedShape, statement.ErrCreatePartitionShape)
	}
	attach, err := admitAttachPartitionShape(created.AttachSQL)
	if err != nil {
		return false, err
	}
	f := attachPartitionFlow{
		pool:       pool,
		attach:     attach,
		create:     true,
		searchPath: AttemptSearchPath(attach.ParentSchema, nil),
		opts:       AttachPartitionOptions{AcceptDefaultWriteWindow: acceptDefaultWindow},
	}
	return f.refuseParent(ctx, partitionSchema(attach))
}

// partitionSchema is the schema the online create makes its table in: the
// one the CREATE names, or, for an unqualified name, the parent's.
func partitionSchema(attach statement.AttachPartition) string {
	if attach.Schema == "" {
		return attach.ParentSchema
	}
	return attach.Schema
}

// lockParentPlacement locks the parent alone ACCESS SHARE in tx, not its
// partitions, whose placement it does not read, and then reads the
// tablespace and table access method it records for its partitions.
// The LIKE that creates the table would take the same lock only when it
// runs, so read before it, the placement could be one a SET TABLESPACE or
// SET ACCESS METHOD on the parent replaces before the LIKE runs, which
// would leave the table where the parent no longer places its partitions.
func lockParentPlacement(ctx context.Context, tx pgx.Tx, parent string) (tablespace, accessMethod string, err error) {
	if _, err := tx.Exec(ctx, "LOCK TABLE ONLY "+parent+" IN ACCESS SHARE MODE"); err != nil {
		return "", "", fmt.Errorf("lock %s to read its tablespace and access method: %w", parent, err)
	}
	if err := tx.QueryRow(ctx, parentPlacementSQL, parent).Scan(&tablespace, &accessMethod); err != nil {
		return "", "", fmt.Errorf("read the tablespace and access method of %s: %w", parent, err)
	}
	return tablespace, accessMethod, nil
}

// parentPlacementSQL reads the tablespace and table access method a
// partitioned parent records for the partitions created under it, each
// empty when it records none. Only PostgreSQL 17 and later record an access
// method on a partitioned table.
const parentPlacementSQL = `
SELECT COALESCE(t.spcname, ''), COALESCE(a.amname, '')
  FROM pg_catalog.pg_class c
  LEFT JOIN pg_catalog.pg_tablespace t ON t.oid = c.reltablespace
  LEFT JOIN pg_catalog.pg_am a ON a.oid = c.relam
 WHERE c.oid = $1::pg_catalog.regclass`

// createPartitionTableSQL creates table standalone with parent's columns:
// what CREATE TABLE ... PARTITION OF gives a partition before it attaches
// it, less the identity, which the attach gives. The partition takes the
// parent's tablespace and access method when the parent records one, as
// PARTITION OF gives it; otherwise default_tablespace and
// default_table_access_method choose, for both.
func createPartitionTableSQL(table, parent, tablespace, accessMethod string) string {
	sql := "CREATE TABLE " + table + " (LIKE " + parent +
		" INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING STORAGE INCLUDING COMPRESSION INCLUDING CONSTRAINTS)"
	if accessMethod != "" {
		sql += " USING " + pgx.Identifier{accessMethod}.Sanitize()
	}
	if tablespace != "" {
		sql += " TABLESPACE " + pgx.Identifier{tablespace}.Sanitize()
	}
	return sql
}
