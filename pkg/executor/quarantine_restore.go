package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrRestoreNameTaken means a name a quarantined table needs back in its
// schema is held there: by a relation of the table's own name, made since
// the quarantine, or of the name of one of its indexes or owned sequences,
// or by a type or statistics object of the same name. The table is never
// moved in beside it. Nothing was moved. The outcome is permanent until
// the holder of the name is removed or renamed.
var ErrRestoreNameTaken = errors.New("a name the restored table needs is taken in its schema")

// QuarantinedForeignKey is one foreign key a table quarantine dropped: a
// key from the table to another table. Name is the constraint's name and
// Definition its definition as the reviewed definition lists it, the
// server's pg_get_constraintdef read under the search_path a plan reads
// under, the table's schema then public. That definition names the
// referenced table without its schema when the table was found on that
// path, so ReferencedSchema records the schema the referenced table is in,
// empty when it is the quarantined table's own schema; the restore adds the
// key to the table in that schema, whatever table of the same name another
// schema on the path holds by then. QuarantinedForeignKeys reads them from
// the table's model.
type QuarantinedForeignKey struct {
	Name             string
	Definition       string
	ReferencedSchema string
}

// QuarantinedForeignKeys returns the foreign keys ExecuteQuarantineTable
// drops from the table m models: each of its foreign keys to another
// table, in m's order. A caller reads them from the model it renders the
// reviewed definition from, and keeps them with it for
// ExecuteRestoreQuarantinedTable.
func QuarantinedForeignKeys(m schemadiff.Model) []QuarantinedForeignKey {
	var keys []QuarantinedForeignKey
	for _, con := range m.Constraints {
		if !con.ForeignKey || con.References == nil {
			continue
		}
		selfReference := con.References.Schema == "" && con.References.Table == m.Table
		if selfReference {
			continue
		}
		keys = append(keys, QuarantinedForeignKey{Name: con.Name, Definition: con.Def, ReferencedSchema: con.References.Schema})
	}
	return keys
}

// RestoredForeignKeyNotValidatedError means a quarantined table was moved
// back into its schema with a foreign key added NOT VALID, and that key's
// VALIDATE CONSTRAINT failed: a row references a row of the other table
// deleted while the table was quarantined, or the validation ran out of its
// budget. The table stays restored and the key stays NOT VALID: it holds
// for every write from now on, but not for the rows it was not validated
// over. Correct the rows, then validate the key with
// ALTER TABLE ... VALIDATE CONSTRAINT. Err is the validation's failure,
// the server's *pgconn.PgError or the *BudgetError among it.
type RestoredForeignKeyNotValidatedError struct {
	// Table is the restored table's sanitized qualified name.
	Table string
	// Constraint is the name of the foreign key left NOT VALID.
	Constraint string
	Err        error
}

func (e *RestoredForeignKeyNotValidatedError) Error() string {
	return fmt.Sprintf("%s is restored, but its foreign key %s stays NOT VALID: %v",
		e.Table, pgx.Identifier{e.Constraint}.Sanitize(), e.Err)
}

func (e *RestoredForeignKeyNotValidatedError) Unwrap() error { return e.Err }

// ExecuteRestoreQuarantinedTable moves a table ExecuteQuarantineTable moved
// into the schema quarantine back into schema, under the budget b,
// retrying a lock timeout under retry, and adds back the foreign keys the
// quarantine dropped. table is the table's name, which the quarantine
// kept; foreignKeys are the keys to other tables its reviewed definition
// lists, which the quarantine dropped and does not record, so the caller
// keeps them with the definition. The quarantine schema stays, empty;
// ExecutePurgeQuarantine is the call that drops a quarantined table.
//
// Before the move it waits outside the lock queue, as ExecuteDropTable
// does, for readers and writers of the quarantined table and writers of
// each table a foreign key references. Then, in one transaction, it takes
// the table's ACCESS EXCLUSIVE lock, moves the table back with
// ALTER TABLE ... SET SCHEMA, moves the extended statistics objects of the
// table that the quarantine schema holds into schema, and adds each foreign
// key NOT VALID, which checks no existing row, so the table never comes
// back without its keys on new writes. A statistics object that was in
// another schema than the table's before the quarantine comes back to the
// table's schema. Each key that was valid when it was reviewed is then
// validated, each in a transaction of its own under b, which takes SHARE
// UPDATE EXCLUSIVE on the table and blocks neither reads nor writes; a key
// reviewed NOT VALID stays NOT VALID.
//
// A name the table, one of its indexes or owned sequences, its row type, or
// a statistics object needs that is taken in schema refuses the restore
// with ErrRestoreNameTaken, and a quarantined table that no longer exists
// with ErrTableNotFound; neither moves anything. Each foreign key whose
// validation fails returns a *RestoredForeignKeyNotValidatedError naming
// it, joined with errors.Join: errors.As reaches only the first, so a
// caller that records every key to revisit walks the join's
// Unwrap() []error. The table stays restored. A foreign
// key whose definition is not one FOREIGN KEY constraint is refused as
// ErrInvariantViolation before the database is touched. A COMMIT that does
// not return success reports *CommitOutcomeUnknownError: read whether
// schema.table exists before retrying.
func ExecuteRestoreQuarantinedTable(ctx context.Context, pool *pgxpool.Pool, schema, table, quarantine string, foreignKeys []QuarantinedForeignKey, b Budget, retry RetryPolicy) error {
	if err := validateQuarantineCall(schema, table, quarantine, b, retry); err != nil {
		return fmt.Errorf("restore quarantined table: %w", err)
	}
	keys, err := restoredForeignKeys(schema, table, foreignKeys)
	if err != nil {
		return err
	}
	// INV: LK-2 — the move takes ACCESS EXCLUSIVE on the quarantined table
	// and each key it adds SHARE ROW EXCLUSIVE on the table it references,
	// so the move requests its locks once no long-lived reader or writer
	// holds a conflicting one, and ends without requesting them when one is
	// still there after HolderWait.
	held := []lockedTable{{schema: quarantine, table: table, descendants: true, modes: readAndWriteLockModes()}}
	for _, key := range keys {
		// An unqualified reference names a table in the one schema the
		// key's search_path lists.
		if held, err = withReferencedTables(key.add, key.searchPath[0], held); err != nil {
			return err
		}
	}
	if err := awaitLockQueue(ctx, pool, held, retry.HolderWait, systemHolderWaitClock(), trackerHolderWaitReport(nil)); err != nil {
		return fmt.Errorf("restore quarantined table: %w", err)
	}
	err = executeWithLockRetry(ctx, retry, func(ctx context.Context) error {
		return exclusiveTableAttempt(ctx, pool, quarantine, table, b, tableMoved, func(ctx context.Context, tx pgx.Tx, target string) error {
			return moveBack(ctx, tx, target, schema, keys, b)
		})
	}, sleepContext)
	if err != nil {
		return err
	}
	return validateRestoredForeignKeys(ctx, pool, schema, table, keys, b, retry)
}

// validateQuarantineCall refuses the arguments of a restore or a purge that
// name no table or no live schema, a bad quarantine schema, or budgets the
// executor cannot run under, before the database is touched.
func validateQuarantineCall(schema, table, quarantine string, b Budget, retry RetryPolicy) error {
	if err := b.validate(); err != nil {
		return err
	}
	if err := retry.validate(); err != nil {
		return err
	}
	if schema == "" || table == "" {
		return fmt.Errorf("%w: a quarantined table needs its schema and its name, got %q.%q", ErrInvariantViolation, schema, table)
	}
	return validateQuarantine(schema, quarantine)
}

// restoredForeignKey is one foreign key a restore adds back: the statement
// that adds it NOT VALID, and the statement that validates it, nil when
// the reviewed key was NOT VALID and stays so. Both run under searchPath,
// on which the server resolves the referenced table to the one the key
// referenced and prints the key's definition back as it was reviewed.
type restoredForeignKey struct {
	name       string
	definition string
	add        statement.Statement
	validate   *statement.Statement
	searchPath []string
}

// restoredForeignKeys builds, for each reviewed foreign key, the
// statements that add it back to schema.table. The definition is parsed
// with the statement that carries it, and refused unless the statement is
// exactly one ADD CONSTRAINT of a FOREIGN KEY under the key's own name, so
// a definition cannot carry another command or another constraint.
func restoredForeignKeys(schema, table string, foreignKeys []QuarantinedForeignKey) ([]restoredForeignKey, error) {
	keys := make([]restoredForeignKey, 0, len(foreignKeys))
	for _, fk := range foreignKeys {
		key, err := restoreForeignKey(schema, table, fk)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// restoreForeignKey builds the statements that add fk back to the table
// schema.table.
func restoreForeignKey(schema, table string, fk QuarantinedForeignKey) (restoredForeignKey, error) {
	target := pgx.Identifier{schema, table}.Sanitize()
	if fk.Name == "" || fk.Definition == "" {
		return restoredForeignKey{}, fmt.Errorf("%w: a restored foreign key needs its name and its definition, got %q: %q",
			ErrInvariantViolation, fk.Name, fk.Definition)
	}
	// INV: ST-7 — a definition reaches the server only inside one parsed
	// statement that adds one FOREIGN KEY, under the key's own name, to the
	// restored table.
	name := pgx.Identifier{fk.Name}.Sanitize()
	sql := "ALTER TABLE " + target + " ADD CONSTRAINT " + name + " " + fk.Definition
	ops, err := statement.ParseOps(sql)
	if err != nil {
		return restoredForeignKey{}, fmt.Errorf("%w: foreign key %s: %w", ErrInvariantViolation, fk.Name, err)
	}
	if !addsOneForeignKey(ops, fk.Name) {
		return restoredForeignKey{}, fmt.Errorf("%w: the definition of foreign key %s is not one FOREIGN KEY constraint: %q",
			ErrInvariantViolation, fk.Name, fk.Definition)
	}
	notValid, _, err := statement.AddNotValid(sql, statement.ConstraintNaming{})
	if err != nil {
		return restoredForeignKey{}, fmt.Errorf("%w: add foreign key %s NOT VALID: %w", ErrInvariantViolation, fk.Name, err)
	}
	add, err := statement.ParseOne(notValid)
	if err != nil {
		return restoredForeignKey{}, fmt.Errorf("%w: add foreign key %s NOT VALID: %w", ErrInvariantViolation, fk.Name, err)
	}
	refs, err := statement.ForeignKeyReferencedTables(sql)
	if err != nil {
		return restoredForeignKey{}, fmt.Errorf("%w: read the table foreign key %s references: %w", ErrInvariantViolation, fk.Name, err)
	}
	if len(refs) != 1 {
		return restoredForeignKey{}, fmt.Errorf("%w: foreign key %s references %d tables, not one: %q",
			ErrInvariantViolation, fk.Name, len(refs), fk.Definition)
	}
	key := restoredForeignKey{name: fk.Name, definition: fk.Definition, add: add, searchPath: foreignKeySearchPath(schema, fk, refs[0])}
	if ops[0].NotValid {
		return key, nil
	}
	validate, err := statement.ParseOne("ALTER TABLE " + target + " VALIDATE CONSTRAINT " + name)
	if err != nil {
		return restoredForeignKey{}, fmt.Errorf("%w: validate foreign key %s: %w", ErrInvariantViolation, fk.Name, err)
	}
	key.validate = &validate
	return key, nil
}

// foreignKeySearchPath is the search_path the foreign key fk of a table in
// schema is added back and validated under. A definition that names the
// referenced table with its schema runs under pg_catalog alone, on which
// the server prints every table with its schema, as the definition does. A
// definition that names it without one runs under the referenced table's
// schema alone, which resolves the name to the table the key referenced,
// and prints it back without the schema, as the definition does.
func foreignKeySearchPath(schema string, fk QuarantinedForeignKey, ref statement.TableName) []string {
	if ref.Schema != "" {
		return []string{"pg_catalog"}
	}
	if fk.ReferencedSchema != "" {
		return []string{fk.ReferencedSchema}
	}
	return []string{schema}
}

// addsOneForeignKey reports whether ops is exactly one ADD CONSTRAINT of a
// FOREIGN KEY named name.
func addsOneForeignKey(ops []statement.Op, name string) bool {
	return len(ops) == 1 &&
		ops[0].Kind == statement.OpAddConstraint &&
		ops[0].Constraint == statement.ConstraintForeignKey &&
		ops[0].Name == name
}

// moveBack moves the quarantined table target, and the extended statistics
// of it that its quarantine schema holds, into schema, then adds keys NOT
// VALID, under the lock the caller holds.
func moveBack(ctx context.Context, tx pgx.Tx, target, schema string, keys []restoredForeignKey, b Budget) error {
	dest := pgx.Identifier{schema}.Sanitize()
	quarantined, err := quarantinedStatistics(ctx, tx, target, b)
	if err != nil {
		return err
	}
	// The table comes back only under the names it left with: a name taken
	// in schema is the server's refusal, and nothing moves.
	if _, err := tx.Exec(ctx, "ALTER TABLE "+target+" SET SCHEMA "+dest); err != nil {
		return restoreMoveError(err, b, "ALTER TABLE "+target+" SET SCHEMA "+dest)
	}
	for _, stat := range quarantined {
		statement := "ALTER STATISTICS " + stat.Sanitize() + " SET SCHEMA " + dest
		if _, err := tx.Exec(ctx, statement); err != nil {
			return restoreMoveError(err, b, statement)
		}
	}
	return addForeignKeysNotValid(ctx, tx, keys, b)
}

// addForeignKeysNotValid adds keys NOT VALID to the table moved back, each
// under its own search_path, so a table a definition names unqualified
// resolves to the table the key referenced.
func addForeignKeysNotValid(ctx context.Context, tx pgx.Tx, keys []restoredForeignKey, b Budget) error {
	for _, key := range keys {
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(key.searchPath...)); err != nil {
			return fmt.Errorf("set the search_path foreign key %s is added under: %w", key.name, err)
		}
		if _, err := tx.Exec(ctx, key.add.SQL()); err != nil {
			if budgetErr := asBudgetError(err, b); budgetErr != nil {
				return fmt.Errorf("%s: %w", key.add.SQL(), budgetErr)
			}
			return fmt.Errorf("%s; nothing was moved: %w", key.add.SQL(), err)
		}
	}
	return nil
}

// quarantinedStatistics reads the extended statistics objects of target
// that target's own schema, the quarantine, holds: the ones the quarantine
// moved there with it.
func quarantinedStatistics(ctx context.Context, tx pgx.Tx, target string, b Budget) ([]pgx.Identifier, error) {
	// INV: CO-9 — every catalog name and operator in this query is
	// pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT n.nspname::pg_catalog.text, s.stxname::pg_catalog.text
		FROM pg_catalog.pg_statistic_ext s
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) s.stxnamespace
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) s.stxrelid
		WHERE s.stxrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
		  AND s.stxnamespace OPERATOR(pg_catalog.=) c.relnamespace
		ORDER BY s.stxname`, target)
	if err != nil {
		return nil, dropTableError(err, b, tableMoved, "read the extended statistics of "+target)
	}
	statistics, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pgx.Identifier, error) {
		var schema, name string
		err := row.Scan(&schema, &name)
		return pgx.Identifier{schema, name}, err
	})
	if err != nil {
		return nil, dropTableError(err, b, tableMoved, "read the extended statistics of "+target)
	}
	return statistics, nil
}

// restoreMoveError types a failed move of a restore: a name taken in the
// table's schema, by an object that existed or by one another session
// committed while the move ran, is ErrRestoreNameTaken; anything else is
// typed as a table drop's statement is.
func restoreMoveError(err error, b Budget, what string) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case sqlstateDuplicateTable, sqlstateDuplicateObject, sqlstateUniqueViolation:
			return fmt.Errorf("%s: %w; nothing was moved: %w", what, ErrRestoreNameTaken, err)
		}
	}
	return dropTableError(err, b, tableMoved, what)
}

// validateRestoredForeignKeys validates each key that was valid when it was
// reviewed, each in its own bounded transaction, and returns a
// *RestoredForeignKeyNotValidatedError for each that failed, joined. A
// failed validation leaves its key NOT VALID and goes on to the next. A
// validation whose COMMIT did not return success may have validated the
// key, so it is returned as the *CommitOutcomeUnknownError it is.
func validateRestoredForeignKeys(ctx context.Context, pool *pgxpool.Pool, schema, table string, keys []restoredForeignKey, b Budget, retry RetryPolicy) error {
	target := pgx.Identifier{schema, table}.Sanitize()
	var failed []error
	for _, key := range keys {
		if key.validate == nil {
			continue
		}
		validate := *key.validate
		// The key validated is the one added back: it is read again under
		// the validation's own lock and refused unless it still has the
		// reviewed definition, which it now carries NOT VALID.
		added := schemadiff.ConstraintValidation{Constraint: key.name, Def: key.definition + " NOT VALID"}
		check := func(ctx context.Context, tx pgx.Tx) error {
			return refuseValidatedConstraintDrift(ctx, tx, validate, added)
		}
		err := executeWithLockRetry(ctx, retry, func(ctx context.Context) error {
			return executeBoundedAttemptAs(ctx, pool, validate, b, key.searchPath, "", check, nil)
		}, sleepContext)
		if err == nil {
			continue
		}
		if _, unknown := errors.AsType[*CommitOutcomeUnknownError](err); unknown {
			return fmt.Errorf("validate foreign key %s of the restored %s: %w", key.name, target, err)
		}
		failed = append(failed, &RestoredForeignKeyNotValidatedError{Table: target, Constraint: key.name, Err: err})
	}
	return errors.Join(failed...)
}
