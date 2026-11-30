package preflight

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// ExpressionProof is what the server proved about the expressions an ALTER
// TABLE stores in the catalog without reading the table's rows: the
// defaults its SET DEFAULT subcommands set and the CHECK constraints it
// adds. PostgreSQL parses each such expression under the table's lock and
// coerces its literals to their types, and for a type a user defined that
// runs the type's input function, which can read any table. An expression
// that resolves to nothing a user defined runs only built-in code, once,
// whatever the table's size.
type ExpressionProof struct {
	// DefaultsRunNoUserCode maps each column a SET DEFAULT sets to whether
	// the server proved the new default evaluates nothing a user defined:
	// the column's type and everything the default refers to are built in,
	// or an enum, and no built-in it calls reads a table. A column absent
	// from the map is unproven too.
	DefaultsRunNoUserCode map[string]bool
	// ChecksRunNoUserCode maps the name of each CHECK the statement adds,
	// as the statement spells it (empty for an unnamed one), to whether the
	// server proved it refers to nothing a user defined. Where the
	// statement adds several under one name, every one must be proven.
	ChecksRunNoUserCode map[string]bool
}

// Merge adds other's proofs to p, keeping a CHECK name proven only when
// both prove it.
func (p *ExpressionProof) Merge(other ExpressionProof) {
	for column, clean := range other.DefaultsRunNoUserCode {
		if p.DefaultsRunNoUserCode == nil {
			p.DefaultsRunNoUserCode = map[string]bool{}
		}
		p.DefaultsRunNoUserCode[column] = clean
	}
	for name, clean := range other.ChecksRunNoUserCode {
		if p.ChecksRunNoUserCode == nil {
			p.ChecksRunNoUserCode = map[string]bool{}
		}
		if existing, ok := p.ChecksRunNoUserCode[name]; ok {
			clean = clean && existing
		}
		p.ChecksRunNoUserCode[name] = clean
	}
}

// ProveExpressions has the server prove, for each SET DEFAULT and ADD
// CONSTRAINT ... CHECK subcommand of the ALTER TABLE in sql against
// schema.table, whether the expression it stores evaluates anything a user
// defined.
//
// Each subcommand runs alone (statement.ExpressionProbes) against a
// temporary table created LIKE schema.table, which copies the table's
// columns and their types and nothing else, inside a savepoint of a
// transaction that is always rolled back. The objects the stored
// expression depends on are then read from pg_depend, with the same rule
// as the add-column proof (runsUserCodeQuery): anything with an OID past
// the built-in catalog other than an enum type is user code. A default is
// judged with its column's type, since coercing to that type is what runs
// the input function.
//
// Creating the probe table reads the live table's definition under ACCESS
// SHARE, which conflicts with nothing but an ACCESS EXCLUSIVE lock. The
// probe never waits for a lock: like the add-column proof it runs under a
// one-millisecond lock_timeout. A probe the server refuses for any reason
// (a lock it cannot take at once, a role without TEMPORARY, a read-only
// server, or an expression the server rejects) proves nothing, and the
// subcommand stays unproven; the real statement meets the same refusal
// when it runs. Only a failure of the probe's own transaction is returned
// as an error.
func ProveExpressions(ctx context.Context, pool *pgxpool.Pool, schema, table, sql string) (ExpressionProof, error) {
	probeTable, err := probeTableName()
	if err != nil {
		return ExpressionProof{}, err
	}
	probes, err := statement.ExpressionProbes(sql, "pg_temp", probeTable)
	if errors.Is(err, statement.ErrNotAlterTable) {
		// A rename or another statement that is not an ALTER TABLE
		// command list sets no default and adds no CHECK.
		return ExpressionProof{}, nil
	}
	if err != nil {
		return ExpressionProof{}, fmt.Errorf("build expression probes for %s: %w", qualifiedName(schema, table), err)
	}
	if len(probes) == 0 {
		return ExpressionProof{}, nil
	}
	st, err := statement.ParseOne(sql)
	if err != nil {
		return ExpressionProof{}, fmt.Errorf("parse statement for %s: %w", qualifiedName(schema, table), err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return ExpressionProof{}, fmt.Errorf("begin expression probe for %s: %w", qualifiedName(schema, table), err)
	}
	// Never committed: rollback is the cleanup on success and failure
	// alike, and drops the temporary table with it.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	// The same path the native executor runs the statement under, as for
	// the add-column proof.
	setup := "SET LOCAL lock_timeout = 1"
	if st.Schema() != "" {
		setup += "; " + dbconn.LocalSearchPath(st.Schema(), "public")
	}
	if _, err := tx.Exec(ctx, setup); err != nil {
		return ExpressionProof{}, fmt.Errorf("set up the expression probe for %s: %w", qualifiedName(schema, table), err)
	}

	proof := ExpressionProof{DefaultsRunNoUserCode: map[string]bool{}, ChecksRunNoUserCode: map[string]bool{}}
	source := pgx.Identifier{schema, table}.Sanitize()
	probeIdent := pgx.Identifier{"pg_temp", probeTable}.Sanitize()
	for _, probe := range probes {
		clean, err := probeExpression(ctx, tx, source, probeIdent, probeTable, probe)
		if err != nil {
			return ExpressionProof{}, fmt.Errorf("probe %q for %s: %w", probe.SQL, qualifiedName(schema, table), err)
		}
		if probe.Column != "" {
			proof.DefaultsRunNoUserCode[probe.Column] = clean
			continue
		}
		if existing, ok := proof.ChecksRunNoUserCode[probe.Constraint]; ok {
			clean = clean && existing
		}
		proof.ChecksRunNoUserCode[probe.Constraint] = clean
	}
	if err := tx.Rollback(ctx); err != nil {
		return ExpressionProof{}, fmt.Errorf("roll back expression probe for %s: %w", qualifiedName(schema, table), err)
	}
	return proof, nil
}

// errProbeRefused marks a probe statement the server refused, which proves
// nothing about the expression.
var errProbeRefused = errors.New("the server refused the probe")

// probeExpression runs one probe inside its own savepoint and reports
// whether the expression it stored evaluates nothing a user defined. The
// savepoint is rolled back either way. A refused probe reports false with
// no error; only a savepoint that cannot be opened or rolled back is an
// error.
func probeExpression(ctx context.Context, tx pgx.Tx, source, probeIdent, probeTable string, probe statement.ExpressionProbe) (bool, error) {
	if _, err := tx.Exec(ctx, "SAVEPOINT pgsprite_expression_probe"); err != nil {
		return false, fmt.Errorf("open the probe savepoint: %w", err)
	}
	clean, err := runExpressionProbe(ctx, tx, source, probeIdent, probeTable, probe)
	if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT pgsprite_expression_probe"); rollbackErr != nil {
		return false, fmt.Errorf("roll back the probe savepoint: %w", rollbackErr)
	}
	if errors.Is(err, errProbeRefused) {
		return false, nil
	}
	return clean, err
}

// runExpressionProbe creates the probe table, runs the probe's subcommand on
// it, and reads what the stored expression depends on. A statement the
// server refuses wraps errProbeRefused.
func runExpressionProbe(ctx context.Context, tx pgx.Tx, source, probeIdent, probeTable string, probe statement.ExpressionProbe) (bool, error) {
	if _, err := tx.Exec(ctx, "CREATE TEMPORARY TABLE "+pgx.Identifier{probeTable}.Sanitize()+" (LIKE "+source+")"); err != nil {
		return false, fmt.Errorf("%w: create the probe table: %w", errProbeRefused, err)
	}
	if _, err := tx.Exec(ctx, probe.SQL); err != nil {
		return false, fmt.Errorf("%w: %w", errProbeRefused, err)
	}
	var runsUserCode bool
	var err error
	if probe.Column != "" {
		err = tx.QueryRow(ctx, runsUserCodeQuery, probeIdent, probe.Column).Scan(&runsUserCode)
	} else {
		err = tx.QueryRow(ctx, checkRunsUserCodeQuery, probeIdent).Scan(&runsUserCode)
	}
	if err != nil {
		return false, fmt.Errorf("%w: read what the probe's expression refers to: %w", errProbeRefused, err)
	}
	return !runsUserCode, nil
}

// checkRunsUserCodeQuery reports whether a CHECK constraint on the probe
// table $1 refers to anything defined outside the built-in catalog, by the
// rule of runsUserCodeQuery. The probe table carries no CHECK but the one
// the probe added. A column the expression reads is a pg_class reference
// and is left out: reading it runs no code, and the operator or function
// applied to it is a reference of its own.
//
// INV: CO-9 — pg_catalog-qualified like the probe's other reads.
const checkRunsUserCodeQuery = `WITH refs AS (
	SELECT dep.refclassid, dep.refobjid FROM pg_catalog.pg_constraint k
	JOIN pg_catalog.pg_depend dep ON dep.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_constraint'::pg_catalog.regclass
	  AND dep.objid OPERATOR(pg_catalog.=) k.oid
	WHERE k.conrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
	  AND k.contype OPERATOR(pg_catalog.=) 'c'
	  AND dep.refclassid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_class'::pg_catalog.regclass
	  AND dep.refclassid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_collation'::pg_catalog.regclass
	UNION ALL
	SELECT 'pg_catalog.pg_proc'::pg_catalog.regclass, f.id[1]::pg_catalog.oid FROM pg_catalog.pg_constraint k
	CROSS JOIN LATERAL pg_catalog.regexp_matches(k.conbin::pg_catalog.text, ` + calledFunctionPattern + `, 'g') AS f(id)
	WHERE k.conrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
	  AND k.contype OPERATOR(pg_catalog.=) 'c'
)
` + refsRunUserCode

// CheckedColumns names the columns of schema.table that a CHECK constraint
// reads, on the table or on any of its partitions or inheritance children.
// PostgreSQL checks every such constraint against every row again when the
// column's type changes, even when the change rewrites nothing, so a type
// change on one of these columns reads the whole table.
func CheckedColumns(ctx context.Context, pool *pgxpool.Pool, schema, table string) (map[string]bool, error) {
	// INV: CO-9 — every function, operator, and relation is
	// pg_catalog-qualified, and the table is found by name, not through
	// the session search_path.
	const q = `
		WITH RECURSIVE tree(relid) AS (
			SELECT c.oid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
		)
		SELECT DISTINCT a.attname
		FROM tree t
		JOIN pg_catalog.pg_constraint k
		  ON k.conrelid OPERATOR(pg_catalog.=) t.relid
		 AND k.contype OPERATOR(pg_catalog.=) 'c'
		JOIN pg_catalog.pg_attribute a
		  ON a.attrelid OPERATOR(pg_catalog.=) t.relid
		 AND a.attnum OPERATOR(pg_catalog.=) ANY (k.conkey)
		 AND NOT a.attisdropped`
	return readColumnSet(ctx, pool, q, "checked", schema, table)
}

// ValidatedNotNullColumns names the columns of schema.table that a
// validated CHECK (column IS NOT NULL) covers on the table and on every
// partition and inheritance child below it. PostgreSQL 12 and later take
// such a constraint as proof that no row holds NULL, so ALTER COLUMN ... SET
// NOT NULL on one of these columns reads no row. A constraint that is NOT
// VALID, or missing from one table of the tree, proves nothing.
func ValidatedNotNullColumns(ctx context.Context, pool *pgxpool.Pool, schema, table string) (map[string]bool, error) {
	// INV: CO-9 — pg_catalog-qualified, the table found by name.
	const q = `
		WITH RECURSIVE tree(relid) AS (
			SELECT c.oid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
		), root AS (
			SELECT c.oid AS relid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
		)
		SELECT a.attname
		FROM root r
		JOIN pg_catalog.pg_attribute a
		  ON a.attrelid OPERATOR(pg_catalog.=) r.relid
		 AND a.attnum OPERATOR(pg_catalog.>) 0
		 AND NOT a.attisdropped
		WHERE NOT EXISTS (
			SELECT FROM tree t
			WHERE NOT EXISTS (
				SELECT FROM pg_catalog.pg_constraint k
				JOIN pg_catalog.pg_attribute ta
				  ON ta.attrelid OPERATOR(pg_catalog.=) t.relid
				 AND ta.attname OPERATOR(pg_catalog.=) a.attname
				WHERE k.conrelid OPERATOR(pg_catalog.=) t.relid
				  AND k.contype OPERATOR(pg_catalog.=) 'c'
				  AND k.convalidated
				  AND pg_catalog.pg_get_constraintdef(k.oid) OPERATOR(pg_catalog.=)
				      ('CHECK ((' OPERATOR(pg_catalog.||) pg_catalog.quote_ident(ta.attname::pg_catalog.text) OPERATOR(pg_catalog.||) ' IS NOT NULL))')
			)
		)`
	return readColumnSet(ctx, pool, q, "validated not-null", schema, table)
}

// NotNullColumns names the columns of schema.table that are already NOT NULL
// on the table and on every partition and inheritance child below it, so
// ALTER COLUMN ... SET NOT NULL on one of them changes nothing. From
// PostgreSQL 18 a column can carry a NOT VALID NOT NULL constraint, which
// still sets attnotnull, and SET NOT NULL then validates it by reading every
// row; such a column, or one that allows NULL on one table of the tree, is
// left out.
func NotNullColumns(ctx context.Context, pool *pgxpool.Pool, schema, table string) (map[string]bool, error) {
	// INV: CO-9 — pg_catalog-qualified, the table found by name.
	const q = `
		WITH RECURSIVE tree(relid) AS (
			SELECT c.oid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
		), root AS (
			SELECT c.oid AS relid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
		)
		SELECT a.attname
		FROM root r
		JOIN pg_catalog.pg_attribute a
		  ON a.attrelid OPERATOR(pg_catalog.=) r.relid
		 AND a.attnum OPERATOR(pg_catalog.>) 0
		 AND NOT a.attisdropped
		WHERE NOT EXISTS (
			SELECT FROM tree t
			WHERE NOT EXISTS (
				SELECT FROM pg_catalog.pg_attribute ta
				WHERE ta.attrelid OPERATOR(pg_catalog.=) t.relid
				  AND ta.attname OPERATOR(pg_catalog.=) a.attname
				  AND NOT ta.attisdropped
				  AND ta.attnotnull
				  AND NOT EXISTS (
					SELECT FROM pg_catalog.pg_constraint k
					WHERE k.conrelid OPERATOR(pg_catalog.=) t.relid
					  AND k.contype OPERATOR(pg_catalog.=) 'n'
					  AND NOT k.convalidated
					  AND ta.attnum OPERATOR(pg_catalog.=) ANY (k.conkey)
				  )
			)
		)`
	return readColumnSet(ctx, pool, q, "not-null", schema, table)
}

// readColumnSet runs q, which selects column names for schema.table, and
// returns them as a set.
func readColumnSet(ctx context.Context, pool *pgxpool.Pool, q, what, schema, table string) (map[string]bool, error) {
	rows, err := pool.Query(ctx, q, schema, table)
	if err != nil {
		return nil, fmt.Errorf("read the %s columns of %s: %w", what, qualifiedName(schema, table), err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read the %s columns of %s: %w", what, qualifiedName(schema, table), err)
	}
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set, nil
}
