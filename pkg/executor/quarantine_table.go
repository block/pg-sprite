package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
)

// ErrQuarantineSchemaExists means the schema a reviewed table drop was to
// move the table into already exists. Each quarantine names a schema of its
// own, so an existing one is another quarantine's, or a schema someone
// else made; the table is never moved in beside what it holds. Nothing was
// moved. The outcome is permanent for that name.
var ErrQuarantineSchemaExists = errors.New("the quarantine schema already exists")

// sqlstateDuplicateSchema is the server's refusal of CREATE SCHEMA for a
// name a schema already bears.
const sqlstateDuplicateSchema = "42P06"

// sqlstateUniqueViolation is the server's refusal of a write that would
// duplicate a unique key. CREATE SCHEMA reports it, in place of
// sqlstateDuplicateSchema, when another session created the same name and
// committed while this one was creating it.
const sqlstateUniqueViolation = "23505"

// ExecuteQuarantineTable keeps one reviewed table recoverable in place of
// dropping it: in a single transaction it creates the schema quarantine and
// moves the table into it with ALTER TABLE ... SET SCHEMA, under the budget
// b, retrying a lock timeout under retry. A caller has already admitted the
// table's drop as destructive; definition is the one its plan recorded with
// schemadiff.DroppedTableDefinition, and quarantine is a schema name no
// schema bears, of at most 63 bytes, which the caller records so that it can
// restore the table or drop it later. The arguments are positional in the
// same order as ExecuteDropTable's, with quarantine last; schema and
// quarantine are both schema names, so pass them by name in the caller.
//
// The live schema is left as the drop would leave it. The table moves with
// its name, its rows, its owner, and what ALTER TABLE ... SET SCHEMA carries
// with it: its indexes, constraints, triggers, policies, and the sequences
// its columns own. Its extended statistics objects are moved into the
// quarantine too, since the drop would remove them from the live schema.
// Its foreign keys to other tables are dropped in the same transaction, as
// the drop would drop them, so the tables they referenced take deletes and
// updates as if the table were gone; a foreign key to itself stays. Dropping
// a foreign key takes the same lock on the referenced table that the drop
// takes, under the same budget.
//
// Restoring the table is
//
//	ALTER TABLE quarantine.table SET SCHEMA schema
//
// then, for each foreign key definition lists, ALTER TABLE ... ADD
// CONSTRAINT ... NOT VALID and VALIDATE CONSTRAINT, since rows it referenced
// may have been deleted meanwhile; ALTER STATISTICS ... SET SCHEMA moves the
// statistics back. Dropping it for good is DROP TABLE quarantine.table and
// then DROP SCHEMA quarantine, both without CASCADE, so an object someone
// made on the quarantined table since refuses the cleanup rather than
// vanishing. A publication that lists the table keeps listing it.
//
// Each attempt makes every check ExecuteDropTable makes, under the same
// lock, and refuses with the same errors, moving nothing. Before the move it
// also runs the table's DROP TABLE in a savepoint and rolls it back, so the
// server judges dependents exactly as it judges the drop: a view that reads
// the table, which would keep reading the quarantined rows, or another
// table's foreign key to it, refuses the quarantine as the drop is refused
// (ErrDroppedTableHasDependents). That probe fires the database's sql_drop
// and ddl_command_end event triggers; their writes roll back with it, but a
// trigger with an effect outside the database runs for a table that is not
// dropped. A quarantine schema that exists is refused as
// ErrQuarantineSchemaExists. The role needs CREATE on the database, to
// create the schema, which it then owns with no grants to other roles. A
// COMMIT that does not return success reports *CommitOutcomeUnknownError:
// the table may have moved, so the caller reads whether quarantine.table
// exists before retrying.
func ExecuteQuarantineTable(ctx context.Context, pool *pgxpool.Pool, schema, table, definition, quarantine string, b Budget, retry RetryPolicy) error {
	if err := validateQuarantine(schema, quarantine); err != nil {
		return err
	}
	return executeDropTable(ctx, pool, schema, table, definition, b, retry, nil, quarantineTableStatement(quarantine))
}

// ExecuteQuarantineTableWithProgress runs ExecuteQuarantineTable, with the
// same checks and the same refusals, while updating tracker as one
// optimistic step, as ExecuteDropTableWithProgress does for a drop.
func ExecuteQuarantineTableWithProgress(ctx context.Context, pool *pgxpool.Pool, schema, table, definition, quarantine string, b Budget, retry RetryPolicy, tracker *progress.Tracker) (err error) {
	if tracker == nil {
		return fmt.Errorf("%w: progress tracker is required", ErrInvariantViolation)
	}
	if err := validateQuarantine(schema, quarantine); err != nil {
		return err
	}
	tracker.Start(1, progress.OperationOptimistic)
	tracker.StartStep(1, progress.OperationOptimistic,
		"ALTER TABLE "+pgx.Identifier{schema, table}.Sanitize()+" SET SCHEMA "+pgx.Identifier{quarantine}.Sanitize())
	defer func() { tracker.Finish(err) }()
	return executeDropTable(ctx, pool, schema, table, definition, b, retry, tracker, quarantineTableStatement(quarantine))
}

// validateQuarantine refuses a quarantine schema name that is empty, that
// is the table's own schema, or that the server would truncate, so the
// table is moved under exactly the name the caller records.
func validateQuarantine(schema, quarantine string) error {
	switch {
	case quarantine == "":
		return fmt.Errorf("%w: a table quarantine needs the schema to move the table into", ErrInvariantViolation)
	case quarantine == schema:
		return fmt.Errorf("%w: the quarantine schema %q is the table's own schema", ErrInvariantViolation, quarantine)
	case len(quarantine) > maxIdentifierBytes:
		return fmt.Errorf("%w: the quarantine schema name %q is %d bytes, and the server keeps only the first %d",
			ErrInvariantViolation, quarantine, len(quarantine), maxIdentifierBytes)
	}
	return nil
}

// quarantineTableStatement proves that target's DROP TABLE would succeed,
// drops target's foreign keys to other tables, then creates the schema
// quarantine and moves target and its extended statistics into it.
func quarantineTableStatement(quarantine string) removeTable {
	return removeTable{outcome: tableMoved, run: func(ctx context.Context, tx pgx.Tx, target string, b Budget) error {
		// INV: RF-10 — nothing the plan did not review is touched: a view
		// that reads the table or another table's foreign key to it would
		// keep depending on the quarantined copy, where the drop refuses
		// them, so the drop is tried first and rolled back, and the server
		// judges the dependents exactly as it judges a drop.
		if _, err := tx.Exec(ctx, "SAVEPOINT pgsprite_quarantine_probe"); err != nil {
			return dropTableError(err, b, tableMoved, "open the drop probe of "+target)
		}
		if _, err := tx.Exec(ctx, "DROP TABLE "+target); err != nil {
			return dropTableError(err, b, tableMoved, "DROP TABLE "+target+" (rolled back, to prove the table can be dropped)")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT pgsprite_quarantine_probe"); err != nil {
			return dropTableError(err, b, tableMoved, "roll back the drop probe of "+target)
		}
		if err := dropOutgoingForeignKeys(ctx, tx, target, b); err != nil {
			return err
		}
		dest := pgx.Identifier{quarantine}.Sanitize()
		if _, err := tx.Exec(ctx, "CREATE SCHEMA "+dest); err != nil {
			if isSchemaTaken(err) {
				return fmt.Errorf("%w: %s; %s: %w", ErrQuarantineSchemaExists, dest, tableMoved.nothing(), err)
			}
			return dropTableError(err, b, tableMoved, "CREATE SCHEMA "+dest)
		}
		if err := moveExtendedStatistics(ctx, tx, target, dest, b); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "ALTER TABLE "+target+" SET SCHEMA "+dest); err != nil {
			return dropTableError(err, b, tableMoved, "ALTER TABLE "+target+" SET SCHEMA "+dest)
		}
		return nil
	}}
}

// isSchemaTaken reports whether CREATE SCHEMA failed because the name is
// taken: by a schema that existed, or by one another session committed
// while this one was creating it.
func isSchemaTaken(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return false
	}
	return pgErr.Code == sqlstateDuplicateSchema || pgErr.Code == sqlstateUniqueViolation
}

// dropOutgoingForeignKeys drops target's foreign keys to other tables, as
// the drop would, so the quarantined copy no longer constrains the tables
// they reference. A foreign key from target to itself only constrains the
// quarantined rows and moves with them.
func dropOutgoingForeignKeys(ctx context.Context, tx pgx.Tx, target string, b Budget) error {
	// INV: CO-9 — every catalog name and operator in this query is
	// pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT c.conname::pg_catalog.text
		FROM pg_catalog.pg_constraint c
		WHERE c.conrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
		  AND c.contype OPERATOR(pg_catalog.=) 'f'
		  AND c.confrelid OPERATOR(pg_catalog.<>) c.conrelid
		ORDER BY c.conname`, target)
	if err != nil {
		return dropTableError(err, b, tableMoved, "read the foreign keys of "+target)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return dropTableError(err, b, tableMoved, "read the foreign keys of "+target)
	}
	for _, name := range names {
		statement := "ALTER TABLE " + target + " DROP CONSTRAINT " + pgx.Identifier{name}.Sanitize()
		if _, err := tx.Exec(ctx, statement); err != nil {
			return dropTableError(err, b, tableMoved, statement)
		}
	}
	return nil
}

// moveExtendedStatistics moves target's extended statistics objects into
// dest. ALTER TABLE ... SET SCHEMA leaves them in their own schema, where
// the drop would remove them, and where they would keep their names from a
// table made again under the same statistics names.
func moveExtendedStatistics(ctx context.Context, tx pgx.Tx, target, dest string, b Budget) error {
	// INV: CO-9 — every catalog name and operator in this query is
	// pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT n.nspname::pg_catalog.text, s.stxname::pg_catalog.text
		FROM pg_catalog.pg_statistic_ext s
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) s.stxnamespace
		WHERE s.stxrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
		ORDER BY n.nspname, s.stxname`, target)
	if err != nil {
		return dropTableError(err, b, tableMoved, "read the extended statistics of "+target)
	}
	statistics, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pgx.Identifier, error) {
		var schema, name string
		err := row.Scan(&schema, &name)
		return pgx.Identifier{schema, name}, err
	})
	if err != nil {
		return dropTableError(err, b, tableMoved, "read the extended statistics of "+target)
	}
	for _, stat := range statistics {
		statement := "ALTER STATISTICS " + stat.Sanitize() + " SET SCHEMA " + dest
		if _, err := tx.Exec(ctx, statement); err != nil {
			return dropTableError(err, b, tableMoved, statement)
		}
	}
	return nil
}
