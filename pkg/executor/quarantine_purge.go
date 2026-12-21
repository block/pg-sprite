package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/schemadiff"
)

// ErrQuarantineNotEmpty means the quarantine schema a purge drops holds an
// object other than the quarantined table and what goes with it: another
// table, a view, a function, a type, or any other object someone made in
// it since the quarantine. The purge never drops what it did not move
// there. Nothing was dropped. The outcome is permanent until the object is
// removed or moved out.
var ErrQuarantineNotEmpty = errors.New("the quarantine schema holds more than the quarantined table")

// ExecutePurgeQuarantine drops for good a table ExecuteQuarantineTable
// moved into the schema quarantine, and the schema with it, under the
// budget b, retrying a lock timeout under retry. table is the table's
// name, which the quarantine kept.
//
// It waits outside the lock queue, as ExecuteDropTable does, for readers
// and writers of the quarantined table. Then, in one transaction, it takes
// the table's ACCESS EXCLUSIVE lock and reads what the quarantine schema
// holds: the table, the sequences it owns, and its extended statistics
// objects are the quarantine's, as are its indexes, its TOAST table, and
// its row type, which the server keeps beside it. A table that has become a
// partition or an inheritance child of another table since the quarantine
// refuses the purge with ErrDroppedTableHasParent, as it refuses a reviewed
// table drop, since its rows are that table's rows too. Any other object in
// the schema refuses the purge with ErrQuarantineNotEmpty, naming it. It then
// runs DROP TABLE and DROP SCHEMA, both without CASCADE, so the server
// refuses rather than remove anything else: a view in another schema that
// reads the table, another table's foreign key to it, or any other object
// someone made on it since the quarantine refuses the purge with
// ErrDroppedTableHasDependents, as it refuses a reviewed table drop, and an
// object another session makes in the schema meanwhile refuses it with
// ErrQuarantineNotEmpty. A refused purge drops nothing. A quarantined table
// that no longer exists is refused with ErrTableNotFound. A COMMIT that
// does not return success reports *CommitOutcomeUnknownError: read whether
// the schema quarantine exists before retrying.
func ExecutePurgeQuarantine(ctx context.Context, pool *pgxpool.Pool, schema, table, quarantine string, b Budget, retry RetryPolicy) error {
	if err := validateQuarantineCall(schema, table, quarantine, b, retry); err != nil {
		return fmt.Errorf("purge quarantine: %w", err)
	}
	// INV: LK-2 — the purge takes ACCESS EXCLUSIVE on the quarantined
	// table, so it requests the lock once no long-lived reader or writer
	// holds one there, and ends without requesting it when one is still
	// there after HolderWait.
	held := []lockedTable{{schema: quarantine, table: table, descendants: true, modes: readAndWriteLockModes()}}
	if err := awaitLockQueue(ctx, pool, held, retry.HolderWait, systemHolderWaitClock(), trackerHolderWaitReport(nil)); err != nil {
		return fmt.Errorf("purge quarantine: %w", err)
	}
	return executeWithLockRetry(ctx, retry, func(ctx context.Context) error {
		return exclusiveTableAttempt(ctx, pool, quarantine, table, b, tableDropped, func(ctx context.Context, tx pgx.Tx, target string) error {
			return purge(ctx, tx, target, quarantine, table, b)
		})
	}, sleepContext)
}

// purge refuses a quarantine schema that holds anything beyond the table
// target, then drops target and the schema, without CASCADE, under the
// lock the caller holds on target.
func purge(ctx context.Context, tx pgx.Tx, target, quarantine, table string, b Budget) error {
	// INV: RF-10 — the purge removes only what the quarantine moved: a
	// table that is now a partition or an inheritance child of another
	// table, whose rows a plain DROP TABLE would take out of that table,
	// and any other object in the schema refuse it before anything is
	// dropped.
	if err := refusePurgedTableWithParent(ctx, tx, quarantine, table, target, b); err != nil {
		return err
	}
	others, err := quarantineStrangers(ctx, tx, target, quarantine, b)
	if err != nil {
		return err
	}
	if len(others) > 0 {
		return fmt.Errorf("%w: %s holds %s beside %s; nothing was dropped",
			ErrQuarantineNotEmpty, pgx.Identifier{quarantine}.Sanitize(), strings.Join(others, ", "), target)
	}
	if _, err := tx.Exec(ctx, "DROP TABLE "+target); err != nil {
		return dropTableError(err, b, tableDropped, "DROP TABLE "+target)
	}
	dest := pgx.Identifier{quarantine}.Sanitize()
	if _, err := tx.Exec(ctx, "DROP SCHEMA "+dest); err != nil {
		// An object another session made in the schema after the read
		// above makes the server refuse the drop, which rolls back the
		// table's drop with it.
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateDependentObjectsStillExist {
			return fmt.Errorf("DROP SCHEMA %s: %w; nothing was dropped: %w", dest, ErrQuarantineNotEmpty, err)
		}
		return dropTableError(err, b, tableDropped, "DROP SCHEMA "+dest)
	}
	return nil
}

// refusePurgedTableWithParent reads the quarantined table quarantine.table
// under the lock the caller holds and refuses it when it has become a
// partition or an inheritance child of another table since the quarantine,
// as a reviewed table drop refuses one: the server drops such a table
// without CASCADE, and its rows with it from the table above.
func refusePurgedTableWithParent(ctx context.Context, tx pgx.Tx, quarantine, table, target string, b Budget) error {
	m, err := schemadiff.IntrospectTx(ctx, tx, quarantine, table)
	if err != nil {
		return dropTableError(err, b, tableDropped, "read "+target+" before dropping it")
	}
	if hasParent(m) {
		return fmt.Errorf("%w: %s; dropping it removes rows the table above it holds; %s",
			ErrDroppedTableHasParent, target, tableDropped.nothing())
	}
	return nil
}

// quarantineStrangers describes, sorted, each object in the schema
// quarantine that DROP SCHEMA without CASCADE would refuse over, other than
// the table target, a sequence target owns, and an extended statistics
// object on target. Those are the objects that record a normal dependency
// on their schema; an index, a TOAST table, and a row type record theirs on
// their table instead, and go with it.
func quarantineStrangers(ctx context.Context, tx pgx.Tx, target, quarantine string, b Budget) ([]string, error) {
	// INV: CO-9 — every catalog name and operator in this query is
	// pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT pg_catalog.pg_describe_object(d.classid, d.objid, d.objsubid)
		FROM pg_catalog.pg_depend d
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) d.refobjid
		WHERE d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_namespace'::pg_catalog.regclass
		  AND n.nspname OPERATOR(pg_catalog.=) $2
		  AND d.deptype OPERATOR(pg_catalog.=) 'n'
		  AND NOT (d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		           AND d.objid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass)
		  AND NOT (d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		           AND EXISTS (SELECT 1 FROM pg_catalog.pg_depend owned
		                       WHERE owned.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                         AND owned.objid OPERATOR(pg_catalog.=) d.objid
		                         AND owned.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                         AND owned.refobjid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
		                         AND owned.deptype OPERATOR(pg_catalog.=) ANY (ARRAY['a', 'i']::pg_catalog."char"[])))
		  AND NOT (d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_statistic_ext'::pg_catalog.regclass
		           AND EXISTS (SELECT 1 FROM pg_catalog.pg_statistic_ext s
		                       WHERE s.oid OPERATOR(pg_catalog.=) d.objid
		                         AND s.stxrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass))
		ORDER BY 1`, target, quarantine)
	if err != nil {
		return nil, dropTableError(err, b, tableDropped, "read what "+pgx.Identifier{quarantine}.Sanitize()+" holds")
	}
	others, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, dropTableError(err, b, tableDropped, "read what "+pgx.Identifier{quarantine}.Sanitize()+" holds")
	}
	return others, nil
}
