package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
)

// The constraint step of an online ATTACH PARTITION. The attach refuses a
// table that lacks a CHECK constraint of the parent, under the parent's
// name and validated, or that allows NULL in a column the parent declares
// NOT NULL. Neither is fixed online by the plain statements: ADD CONSTRAINT
// ... CHECK and SET NOT NULL each scan the table under ACCESS EXCLUSIVE.
// This file gives the table both first, while writes go on:
//
//   - each CHECK of the parent is added under its name NOT VALID, then
//     validated under SHARE UPDATE EXCLUSIVE (ensureAttachProof). The copy
//     is validated even when the parent's own CHECK is NOT VALID: the step
//     is deliberately stricter there than the attach;
//   - the columns the parent declares NOT NULL share one helper CHECK (the
//     AND of each column's IS NOT NULL, as the server prints it), added NOT
//     VALID and validated the same way, so the table is scanned once
//     however many columns there are. Each column is then SET NOT NULL in
//     a brief transaction, which the validated CHECK lets skip its scan,
//     and the helper is dropped once every column is NOT NULL.
//
// Every step reads the catalog and decides, so a rerun resumes, and a helper
// left behind by a stop after SET NOT NULL is dropped by the next call.
//
// The table may itself be partitioned. Each CHECK, and the helper, then
// reaches every partition below it (attach_proof.go), SET NOT NULL recurses
// and skips each partition's scan on its copy of the validated helper, and
// dropping the helper drops every copy.

var (
	// errAttachColumnMissing is returned when the table lacks a column the
	// parent declares NOT NULL, which the attach would refuse anyway.
	errAttachColumnMissing = errors.New("the table lacks a column of the partitioned parent")
	// errAttachNotNullNotValid is returned for a column whose not-null
	// constraint is NOT VALID (PostgreSQL 18), on the table or on a
	// partition below it. Setting it NOT NULL would validate the table's
	// under ACCESS EXCLUSIVE, and leaves a partition's NOT VALID.
	errAttachNotNullNotValid = errors.New("the column's not-null constraint is NOT VALID")
	// errAttachColumnRowType is returned for a nullable column of a
	// composite type the parent declares NOT NULL. Its IS NOT NULL is the
	// row test, true only when every field is non-null, so a helper CHECK
	// would refuse rows the attach takes and would not let SET NOT NULL
	// skip its scan.
	errAttachColumnRowType = errors.New("the column is of a composite type, which the step cannot set NOT NULL without a scan")
	// errAttachParentChanged is returned when the parent's CHECKs or NOT
	// NULL columns changed while the step ran. What the step finished
	// stays, and a rerun brings the table to the parent as it is now.
	errAttachParentChanged = errors.New("the partitioned parent's constraints changed while the step ran")
)

// attachConstraintAction says what the step did for one of the parent's
// constraints.
type attachConstraintAction string

const (
	// attachConstraintFound: the table already carried it.
	attachConstraintFound attachConstraintAction = "found"
	// attachConstraintValidated: a CHECK under the parent's name was NOT
	// VALID, and the step validated it.
	attachConstraintValidated attachConstraintAction = "validated"
	// attachConstraintAdded: the step added the CHECK and validated it.
	attachConstraintAdded attachConstraintAction = "added"
	// attachConstraintSetNotNull: the step proved the column holds no NULL
	// and set it NOT NULL.
	attachConstraintSetNotNull attachConstraintAction = "set-not-null"
)

// attachConstraintResult is what the step did for one CHECK or NOT NULL
// column of the parent.
type attachConstraintResult struct {
	// check is the CHECK's name, or empty for a NOT NULL column.
	check string
	// column is the NOT NULL column, or empty for a CHECK.
	column string
	action attachConstraintAction
}

// attachTable is the table an attach will attach, as resolved when the run
// began.
type attachTable struct {
	oid    uint32
	schema string
	name   string
	// partitioned is true for a partitioned table, whose partitions the
	// attach makes sub-partitions of the parent.
	partitioned bool
}

func (t attachTable) qualified() string { return qualifiedName(t.schema, t.name) }

// node is the table as the index, key, and foreign key steps take it: a
// standalone table of its kind.
func (t attachTable) node() partitionNode {
	if t.partitioned {
		return standalonePartitionedTable(t.oid, t.schema, t.name)
	}
	return standaloneTable(t.oid, t.schema, t.name)
}

// proof is an attach proof of kind on the table.
func (t attachTable) proof(kind attachProofKind, expr, constraint string) attachProof {
	return attachProof{kind: kind, tableOID: t.oid, schema: t.schema, table: t.name, expr: expr, constraint: constraint}
}

// ensureAttachConstraints gives the table every CHECK constraint of the
// parent, then every NOT NULL the parent declares, and returns what it did
// for each, CHECKs first. Each validation is bounded by b. It stops at the
// first error and keeps what it finished. Once done, it reads the parent
// again and returns errAttachParentChanged when its constraints are no
// longer the ones the step gave the table. The caller holds the parent's
// advisory table lock (LK-1).
func ensureAttachConstraints(ctx context.Context, pool *pgxpool.Pool, parentOID uint32, table attachTable, b ValidateBudget,
	holderWait time.Duration, tracker *progress.Tracker, started attachProofStatementStarted) ([]attachConstraintResult, error) {
	tx := briefTx{pool: pool}
	want, err := readAttachParent(ctx, tx, parentOID, table)
	if err != nil {
		return nil, err
	}
	checks, notNulls := want.checks, want.notNulls
	results := make([]attachConstraintResult, 0, len(checks)+len(notNulls))
	for _, c := range checks {
		res, err := ensureAttachProof(ctx, pool, table.proof(attachProofParent, c.expr, c.name), b, holderWait, tracker, started)
		if err != nil {
			return results, fmt.Errorf("give %s the parent's CHECK %s: %w", table.qualified(), c.name, err)
		}
		results = append(results, attachConstraintResult{check: c.name, action: checkAction(res.action)})
	}
	notNullResults, err := ensureAttachNotNulls(ctx, pool, tx, table, notNulls, b, holderWait, tracker, started)
	results = append(results, notNullResults...)
	if err != nil {
		return results, err
	}
	now, err := readAttachParent(ctx, tx, parentOID, table)
	if err != nil {
		return results, err
	}
	if !now.equal(want) {
		return results, fmt.Errorf("%w: the parent of %s now has CHECKs %v and NOT NULL columns %v; rerun to bring the table to them",
			errAttachParentChanged, table.qualified(), now.checks, now.notNulls)
	}
	return results, nil
}

// attachParentConstraints is what the attach requires of the table from the
// parent: its CHECKs and its NOT NULL columns.
type attachParentConstraints struct {
	checks   []parentCheck
	notNulls []string
}

func (c attachParentConstraints) equal(o attachParentConstraints) bool {
	return slices.Equal(c.checks, o.checks) && slices.Equal(c.notNulls, o.notNulls)
}

// readAttachParent proves the parent is still a partitioned table and
// reads its CHECKs and NOT NULL columns (ST-7): a parent dropped since the
// run resolved it is not a parent with no constraints.
func readAttachParent(ctx context.Context, tx briefTx, parentOID uint32, table attachTable) (attachParentConstraints, error) {
	var c attachParentConstraints
	err := tx.read(ctx, "read the constraints of the partitioned parent of "+table.qualified(), func(ctx context.Context, q querier) error {
		var relkind string
		err := q.QueryRow(ctx, parentRelkindSQL, parentOID).Scan(&relkind)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: ST-7: the partitioned parent %d of %s no longer exists", ErrInvariantViolation, parentOID, table.qualified())
		}
		if err != nil {
			return fmt.Errorf("prove the partitioned parent %d of %s: %w", parentOID, table.qualified(), err)
		}
		if relkind != "p" {
			return fmt.Errorf("%w: ST-7: the parent %d of %s is of kind %q, not a partitioned table", ErrInvariantViolation, parentOID, table.qualified(), relkind)
		}
		if c.checks, err = readParentChecks(ctx, q, parentOID); err != nil {
			return err
		}
		c.notNulls, err = readParentNotNullColumns(ctx, q, parentOID)
		return err
	})
	return c, err
}

// parentRelkindSQL reads a relation's kind by OID. Every relation and
// operator is pg_catalog-qualified (CO-9).
const parentRelkindSQL = `SELECT relkind::pg_catalog.text FROM pg_catalog.pg_class WHERE oid OPERATOR(pg_catalog.=) $1`

// checkAction is the proof step's action as the constraint step reports it.
func checkAction(a attachProofAction) attachConstraintAction {
	switch a {
	case attachProofAdded:
		return attachConstraintAdded
	case attachProofValidated:
		return attachConstraintValidated
	default:
		return attachConstraintFound
	}
}

// ensureAttachNotNulls brings the columns to NOT NULL online: one helper
// CHECK, validated once, proves that none of them holds a NULL, each
// nullable column's SET NOT NULL then skips its scan, and the helper is
// dropped once every column is NOT NULL. Every column is read, and a column
// the table lacks, a NOT VALID not-null constraint, or a nullable column of
// a composite type refused, before anything is added. A CHECK under the
// helper's name with another expression is refused, and neither used as
// the proof nor dropped (decideAttachProof). It returns what it did for
// each column, in the parent's column order, up to the first error.
//
// The helper's name is derived from the columns it covers, so a helper a
// stopped run left for another set of columns, because the parent's NOT
// NULL columns changed before the rerun, is not this one: it is not used as
// the proof, and is dropped with the one-column helpers of an older release
// once every column is NOT NULL (dropLeftAttachHelpers).
func ensureAttachNotNulls(ctx context.Context, pool *pgxpool.Pool, tx briefTx, table attachTable, columns []string, b ValidateBudget,
	holderWait time.Duration, tracker *progress.Tracker, started attachProofStatementStarted) ([]attachConstraintResult, error) {
	read := make([]attachColumn, len(columns))
	for i, column := range columns {
		col, err := readAttachColumn(ctx, tx, table, column)
		if err != nil {
			return nil, fmt.Errorf("make column %q of %s NOT NULL: %w", column, table.qualified(), err)
		}
		read[i] = col
	}
	results := make([]attachConstraintResult, 0, len(columns))
	helper, covered := attachNotNullHelper(table, read)
	if !covered {
		// No column, or every column a composite one already NOT NULL: there
		// is nothing to set, and only a helper an earlier run left to drop.
		for _, column := range columns {
			results = append(results, attachConstraintResult{column: column, action: attachConstraintFound})
		}
		return results, dropLeftAttachHelpers(ctx, pool, tx, table, holderWait, tracker, started)
	}
	var nullable []string
	for i, column := range columns {
		if !read[i].notNull {
			nullable = append(nullable, column)
		}
	}
	if len(nullable) > 0 {
		if _, err := ensureAttachProof(ctx, pool, helper, b, holderWait, tracker, started); err != nil {
			return nil, fmt.Errorf("prove columns %q of %s hold no NULL: %w", nullable, table.qualified(), err)
		}
	}
	for i, column := range columns {
		if read[i].notNull {
			results = append(results, attachConstraintResult{column: column, action: attachConstraintFound})
			continue
		}
		if err := setAttachColumnNotNull(ctx, pool, tx, helper, column, holderWait, tracker, started); err != nil {
			return results, fmt.Errorf("make column %q of %s NOT NULL: %w", column, table.qualified(), err)
		}
		results = append(results, attachConstraintResult{column: column, action: attachConstraintSetNotNull})
	}
	if err := dropAttachHelper(ctx, pool, tx, helper, holderWait, tracker, started); err != nil {
		return results, fmt.Errorf("drop the NOT NULL helper of %s: %w", table.qualified(), err)
	}
	if err := dropLeftAttachHelpers(ctx, pool, tx, table, holderWait, tracker, started); err != nil {
		return results, err
	}
	return results, nil
}

// dropLeftAttachHelpers drops every not-null helper an earlier run left on
// the table for another set of columns: one stopped before the parent's NOT
// NULL columns changed, or a one-column helper of an older release. Each
// would go on refusing a NULL in a column the parent may allow. A CHECK is
// taken for a helper only when its name is the one the step derives from its
// expression, so a constraint the step did not add is never dropped. It runs
// once every column the parent requires is NOT NULL, so no helper is still
// needed as a proof.
func dropLeftAttachHelpers(ctx context.Context, pool *pgxpool.Pool, tx briefTx, table attachTable,
	holderWait time.Duration, tracker *progress.Tracker, started attachProofStatementStarted) error {
	var left []attachProof
	err := tx.read(ctx, "list the NOT NULL helpers left on "+table.qualified(), func(ctx context.Context, q querier) error {
		var err error
		left, err = readAttachNotNullHelpers(ctx, q, table)
		return err
	})
	if err != nil {
		return err
	}
	for _, helper := range left {
		if err := dropAttachHelper(ctx, pool, tx, helper, holderWait, tracker, started); err != nil {
			return fmt.Errorf("drop the NOT NULL helper %s left on %s: %w", helper.name(), table.qualified(), err)
		}
	}
	return nil
}

// attachNotNullHelpersSQL lists the table's CHECKs whose name starts with
// the not-null helper's prefix, with their expressions as the server prints
// them, in name order. Every relation, operator, and function is
// pg_catalog-qualified (CO-9).
const attachNotNullHelpersSQL = `SELECT conname::pg_catalog.text, pg_catalog.pg_get_expr(conbin, conrelid)
	  FROM pg_catalog.pg_constraint
	 WHERE conrelid OPERATOR(pg_catalog.=) $1
	   AND contype OPERATOR(pg_catalog.=) 'c'
	   AND pg_catalog.starts_with(conname::pg_catalog.text, $2)
	 ORDER BY conname`

// attachNotNullHelper is the helper CHECK for the columns: the AND of each
// column's IS NOT NULL, in the parent's column order, as the server prints
// it, so readAttachProof finds it by its text; with one column, that
// column's IS NOT NULL alone. It covers the columns already NOT NULL too, so
// its expression, and the name derived from it, stay the same on a rerun
// after a stop between two SET NOT NULLs. A composite column is left out: it
// is reached here only already NOT NULL, and its IS NOT NULL is the row
// test, which a row with a NULL field fails. It reports false when no
// column is left.
func attachNotNullHelper(table attachTable, columns []attachColumn) (attachProof, bool) {
	terms := attachNotNullTerms(columns)
	switch len(terms) {
	case 0:
		return attachProof{}, false
	case 1:
		return table.proof(attachProofNotNull, terms[0], ""), true
	default:
		return table.proof(attachProofNotNull, "("+strings.Join(terms, " AND ")+")", ""), true
	}
}

// attachNotNullTerms is each non-composite column's IS NOT NULL, as the
// server prints it inside a CHECK.
func attachNotNullTerms(columns []attachColumn) []string {
	terms := make([]string, 0, len(columns))
	for _, c := range columns {
		if c.rowType {
			continue
		}
		terms = append(terms, "("+c.printed+" IS NOT NULL)")
	}
	return terms
}

// setAttachColumnNotNull waits outside the lock queue, then sets the column
// NOT NULL on the validated helper's proof (setAttachNotNull).
func setAttachColumnNotNull(ctx context.Context, pool *pgxpool.Pool, tx briefTx, helper attachProof, column string,
	holderWait time.Duration, tracker *progress.Tracker, started attachProofStatementStarted) error {
	setSQL := "ALTER TABLE " + pgx.Identifier{helper.schema, helper.table}.Sanitize() +
		" ALTER COLUMN " + pgx.Identifier{column}.Sanitize() + " SET NOT NULL"
	// INV: LK-2 — SET NOT NULL takes ACCESS EXCLUSIVE, so it requests its
	// lock once no long-lived reader or writer holds the table, or once
	// holderWait runs out.
	if _, err := waitOutsideLockQueue(ctx, pool, helper.lockedTables(), holderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
		return err
	}
	reportAttachProofStatement(started, progress.OperationBrief, setSQL)
	return setAttachNotNull(ctx, tx, helper, column, setSQL)
}

// attachColumn is one column of the table as the step reads it.
type attachColumn struct {
	notNull  bool
	notValid bool
	// printed is the column's name as the server prints it in an
	// expression (quote_ident), so the helper CHECK's expression is the
	// text pg_get_expr returns for it.
	printed string
	// rowType: the column's type is composite, or a domain over one.
	rowType bool
}

// readAttachColumn reads the column in a brief transaction of its own
// (checkAttachColumn).
func readAttachColumn(ctx context.Context, tx briefTx, table attachTable, column string) (attachColumn, error) {
	var c attachColumn
	err := tx.read(ctx, "read column "+column+" of "+table.qualified(), func(ctx context.Context, q querier) error {
		var err error
		c, err = checkAttachColumn(ctx, q, table, column)
		return err
	})
	return c, err
}

// checkAttachColumn reads the column the parent declares NOT NULL. A column
// the table lacks, a NOT VALID not-null constraint, and a nullable column of
// a composite type are refused.
func checkAttachColumn(ctx context.Context, q querier, table attachTable, column string) (attachColumn, error) {
	var c attachColumn
	err := q.QueryRow(ctx, attachColumnSQL, table.oid, column).Scan(&c.notNull, &c.notValid, &c.printed, &c.rowType)
	if errors.Is(err, pgx.ErrNoRows) {
		return attachColumn{}, fmt.Errorf("%w: %s has no column %q", errAttachColumnMissing, table.qualified(), column)
	}
	if err != nil {
		return attachColumn{}, fmt.Errorf("read column %q of %s: %w", column, table.qualified(), err)
	}
	if c.notValid {
		return attachColumn{}, fmt.Errorf("%w: column %q of %s", errAttachNotNullNotValid, column, table.qualified())
	}
	if c.rowType && !c.notNull {
		return attachColumn{}, fmt.Errorf("%w: column %q of %s", errAttachColumnRowType, column, table.qualified())
	}
	return c, nil
}

// setAttachNotNull runs SET NOT NULL in one brief transaction. Under the
// table's lock it proves the table and that the helper CHECK is still there,
// with the helper's expression, and validated, so the statement skips its
// scan; it reads back the column NOT NULL before the commit. The readback
// also refuses a NOT VALID not-null on the table or any partition below it:
// readAttachColumn checked that before this transaction, and one added since
// survives the statement, which by then holds every partition's lock.
func setAttachNotNull(ctx context.Context, tx briefTx, helper attachProof, column, setSQL string) error {
	return tx.run(ctx, "set column "+column+" of "+helper.qualified()+" NOT NULL", catalogReadPath(), true,
		func(ctx context.Context, tx pgx.Tx) error {
			// INV: ST-7 — the table, and its constraints, stay as proven
			// until the transaction ends.
			if err := lockAndProveAttachProofTable(ctx, tx, helper); err != nil {
				return err
			}
			state, _, err := readAttachProof(ctx, tx, helper)
			if err != nil {
				return err
			}
			if state != attachProofDone {
				return fmt.Errorf("%w: ST-7: the helper CHECK %s on %s is in state %d before SET NOT NULL, want validated",
					ErrInvariantViolation, helper.name(), helper.qualified(), state)
			}
			// INV: LK-2 — the validated helper CHECK implies the column holds
			// no NULL, so the statement scans nothing, under the pool's
			// lock_timeout and statement_timeout.
			if _, err := tx.Exec(ctx, setSQL); err != nil {
				return err
			}
			var c attachColumn
			if err := tx.QueryRow(ctx, attachColumnSQL, helper.tableOID, column).Scan(&c.notNull, &c.notValid, &c.printed, &c.rowType); err != nil {
				return fmt.Errorf("read back column %q of %s: %w", column, helper.qualified(), err)
			}
			if !c.notNull {
				return fmt.Errorf("%w: column %q of %s allows NULL after SET NOT NULL", ErrInvariantViolation, column, helper.qualified())
			}
			if c.notValid {
				return fmt.Errorf("%w: column %q of %s", errAttachNotNullNotValid, column, helper.qualified())
			}
			return nil
		})
}

// dropAttachHelper drops the helper CHECK when one is there
// (dropAttachProof), reporting the statement only when it runs.
func dropAttachHelper(ctx context.Context, pool *pgxpool.Pool, tx briefTx, helper attachProof,
	holderWait time.Duration, tracker *progress.Tracker, started attachProofStatementStarted) error {
	var present bool
	if err := tx.read(ctx, "inspect the helper CHECK of "+helper.qualified(), func(ctx context.Context, q querier) error {
		state, _, err := readAttachProof(ctx, q, helper)
		present = state != attachProofAddNeeded
		return err
	}); err != nil || !present {
		return err
	}
	reportAttachProofStatement(started, progress.OperationBrief, helper.dropSQL())
	return dropAttachProof(ctx, pool, helper, holderWait, tracker)
}

// attachColumnSQL reads whether a column refuses NULL; whether a not-null
// constraint on it is NOT VALID (only PostgreSQL 18 catalogs one), on the
// table or, for a partitioned table, on any partition below it, where SET
// NOT NULL on the table leaves it NOT VALID; its name as the server prints
// it; and whether its type is composite, following a domain down to its
// base type. A partition's column is matched by name, because its attnum
// may differ. pg_partition_tree lists nothing for a table that is not
// partitioned, so the table itself is listed apart. Every relation,
// operator, and function is pg_catalog-qualified (CO-9).
const attachColumnSQL = `SELECT a.attnotnull,
	       EXISTS (
	         SELECT 1 FROM pg_catalog.pg_constraint k
	           JOIN pg_catalog.pg_attribute d
	             ON d.attrelid OPERATOR(pg_catalog.=) k.conrelid
	            AND d.attnum OPERATOR(pg_catalog.=) k.conkey[1]
	          WHERE k.conrelid IN (
	                  SELECT a.attrelid
	                  UNION
	                  SELECT t.relid FROM pg_catalog.pg_partition_tree(a.attrelid::pg_catalog.regclass) t)
	            AND d.attname OPERATOR(pg_catalog.=) a.attname
	            AND k.contype::pg_catalog.text OPERATOR(pg_catalog.=) 'n'
	            AND NOT k.convalidated),
	       pg_catalog.quote_ident(a.attname::pg_catalog.text),
	       (WITH RECURSIVE chain AS (
	          SELECT y.typtype, y.typbasetype
	            FROM pg_catalog.pg_type y
	           WHERE y.oid OPERATOR(pg_catalog.=) a.atttypid
	          UNION ALL
	          SELECT y.typtype, y.typbasetype
	            FROM pg_catalog.pg_type y
	            JOIN chain ON y.oid OPERATOR(pg_catalog.=) chain.typbasetype
	           WHERE chain.typtype::pg_catalog.text OPERATOR(pg_catalog.=) 'd')
	        SELECT pg_catalog.bool_or(typtype::pg_catalog.text OPERATOR(pg_catalog.=) 'c') FROM chain)
	  FROM pg_catalog.pg_attribute a
	 WHERE a.attrelid OPERATOR(pg_catalog.=) $1
	   AND a.attname OPERATOR(pg_catalog.=) $2
	   AND a.attnum OPERATOR(pg_catalog.>) 0
	   AND NOT a.attisdropped`

// parentCheck is one CHECK constraint of the parent.
type parentCheck struct {
	name string
	expr string
}

// parentChecksSQL lists the parent's CHECK constraints with their
// expressions as the server prints them. Every relation, operator, and
// function is pg_catalog-qualified (CO-9).
const parentChecksSQL = `SELECT conname::pg_catalog.text, pg_catalog.pg_get_expr(conbin, conrelid)
	  FROM pg_catalog.pg_constraint
	 WHERE conrelid OPERATOR(pg_catalog.=) $1
	   AND contype OPERATOR(pg_catalog.=) 'c'
	 ORDER BY conname`

func readParentChecks(ctx context.Context, q querier, parentOID uint32) ([]parentCheck, error) {
	rows, err := q.Query(ctx, parentChecksSQL, parentOID)
	if err != nil {
		return nil, fmt.Errorf("list the CHECK constraints of table %d: %w", parentOID, err)
	}
	checks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (parentCheck, error) {
		var c parentCheck
		err := row.Scan(&c.name, &c.expr)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("list the CHECK constraints of table %d: %w", parentOID, err)
	}
	return checks, nil
}

// parentNotNullSQL lists the parent's columns that refuse NULL, in column
// order. Every relation and operator is pg_catalog-qualified (CO-9).
const parentNotNullSQL = `SELECT attname::pg_catalog.text
	  FROM pg_catalog.pg_attribute
	 WHERE attrelid OPERATOR(pg_catalog.=) $1
	   AND attnum OPERATOR(pg_catalog.>) 0
	   AND NOT attisdropped
	   AND attnotnull
	 ORDER BY attnum`

func readParentNotNullColumns(ctx context.Context, q querier, parentOID uint32) ([]string, error) {
	rows, err := q.Query(ctx, parentNotNullSQL, parentOID)
	if err != nil {
		return nil, fmt.Errorf("list the NOT NULL columns of table %d: %w", parentOID, err)
	}
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list the NOT NULL columns of table %d: %w", parentOID, err)
	}
	return columns, nil
}
