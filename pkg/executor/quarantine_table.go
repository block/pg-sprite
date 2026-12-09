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

// ExecuteQuarantineTable keeps one reviewed table recoverable in place of
// dropping it: in a single transaction it creates the schema quarantine and
// moves the table into it with ALTER TABLE ... SET SCHEMA, under the budget
// b, retrying a lock timeout under retry. A caller has already admitted the
// table's drop as destructive; definition is the one its plan recorded with
// schemadiff.DroppedTableDefinition, and quarantine is a schema name no
// schema bears, of at most 63 bytes, which the caller records so that it can
// restore the table or drop it later.
//
// The table keeps its name, its rows, its owner, and every object the move
// carries with it: its indexes, constraints, triggers, policies, and the
// sequences its columns own. Restoring it is
//
//	ALTER TABLE quarantine.table SET SCHEMA schema
//
// and dropping it for good is DROP SCHEMA quarantine CASCADE, once nothing
// else has been put in the schema. Two things the move leaves where they
// are: an extended statistics object stays in its own schema, still on the
// table, and a publication that lists the table keeps listing it.
//
// Each attempt makes every check ExecuteDropTable makes, under the same
// lock, and refuses with the same errors, moving nothing. Before the move it
// also runs the table's DROP TABLE in a savepoint and rolls it back: the
// move would carry along a view that reads the table, or another table's
// foreign key to it, where the drop is refused, so the quarantine is refused
// in exactly the cases the drop would be (ErrDroppedTableHasDependents).
// A quarantine schema that exists is refused as ErrQuarantineSchemaExists.
// The role needs CREATE on the database, to create the schema. A COMMIT
// that does not return success reports *CommitOutcomeUnknownError: the
// table may have moved, so the caller inspects the catalog before retrying.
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
// then creates the schema quarantine and moves target into it.
func quarantineTableStatement(quarantine string) removeTable {
	return func(ctx context.Context, tx pgx.Tx, target string, b Budget) error {
		// INV: RF-10 — nothing the plan did not review is touched: a view
		// or another table's foreign key would follow the table into the
		// quarantine, where the drop refuses them, so the drop is tried
		// first and rolled back, and the server judges the dependents
		// exactly as it judges a drop.
		if _, err := tx.Exec(ctx, "SAVEPOINT pgsprite_quarantine_probe"); err != nil {
			return dropTableError(err, b, "open the drop probe of "+target)
		}
		if _, err := tx.Exec(ctx, "DROP TABLE "+target); err != nil {
			return dropTableError(err, b, "DROP TABLE "+target+" (rolled back, to prove the table can be dropped)")
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT pgsprite_quarantine_probe"); err != nil {
			return dropTableError(err, b, "roll back the drop probe of "+target)
		}
		dest := pgx.Identifier{quarantine}.Sanitize()
		if _, err := tx.Exec(ctx, "CREATE SCHEMA "+dest); err != nil {
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateDuplicateSchema {
				return fmt.Errorf("%w: %s; nothing was moved: %w", ErrQuarantineSchemaExists, dest, err)
			}
			return dropTableError(err, b, "CREATE SCHEMA "+dest)
		}
		if _, err := tx.Exec(ctx, "ALTER TABLE "+target+" SET SCHEMA "+dest); err != nil {
			return dropTableError(err, b, "ALTER TABLE "+target+" SET SCHEMA "+dest)
		}
		return nil
	}
}
