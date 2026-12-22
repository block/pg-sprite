package preflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrAddColumnProbeUnavailable means the server refused the temporary
// table the add-column proof adds each column to: the server accepts no
// writes (a hot standby, or default_transaction_read_only), or the role
// lacks TEMPORARY on the database. Without the proof the plan cannot say
// whether adding the column rewrites the table, so it fails rather than
// guess.
var ErrAddColumnProbeUnavailable = errors.New("the add-column proof cannot create its temporary table")

// ErrAddColumnProbeLocked means an add-column probe needed a lock another
// session held, on a system catalog or on an object the column's type or
// default uses, and did not wait for it, so it proved nothing. The probe
// never opens the live table. AddColumnFillsNull returns it, since a NULL
// fill has no safe default answer; AddColumnRewrites does not, and reports
// the column as statement.AddColumnUnproven instead. A later attempt
// succeeds once the lock is released.
var ErrAddColumnProbeLocked = errors.New("the probe could not take a lock at once")

// AddColumnRewrites reports, for each column the ALTER TABLE in sql adds to
// schema.table, what the server proved about adding it: whether it
// rewrites the table, and if so whether the column's default or its type
// is the cause. The server answers, not the statement's shape: a constant
// DEFAULT still rewrites every row when the column's type is a domain with
// constraints, and a DEFAULT now() does not, because the server stores any
// non-volatile default in the catalog.
//
// Each column is added on its own (statement.AddColumnProbes) to an empty
// temporary table with no columns, inside a savepoint of a transaction that
// is always rolled back, and a rewrite shows as the probe table's storage
// being replaced (pg_relation_filenode changes). The probe rewrites exactly
// when schema.table would, since the decision depends on the added column's
// type and default, never on the table's rows or its other columns: a
// default cannot name a column, and a generated column, whose expression
// can, gets no probe. A column that rewrites is probed again with its type
// alone, as the server resolved it and with no default or identity, which
// tells a rewriting type from a rewriting default. The live table is never
// opened by the probe itself, and needs no privilege.
//
// Adding a column evaluates its default once, the way the real ALTER
// does, and the default comes from the statement, which a pull request or
// a desired schema file may have written. So the default is first stored
// on the probe table without being evaluated (AddColumnProbe.StoreSQL),
// and the column is probed as written only when the stored default calls
// nothing that can read data (see defaultSafeToEvaluateQuery). Otherwise
// the default is never evaluated: the column's type is probed alone, and
// the column is reported as statement.AddColumnTypeRewrites when the type
// rewrites the table and as statement.AddColumnDefaultNotProbed when it
// does not. A column added in place whose type resolves to anything a user
// defined, a domain with a default of its own for example, is reported as
// statement.AddColumnInPlaceRunsUserCode, so evaluating the domain's
// default and checks is never taken as catalog-only. A probe never waits
// for a lock:
// one that cannot be granted at once proves nothing, and the column is
// reported as statement.AddColumnUnproven. Each probe's savepoint is rolled
// back as soon as it is read, which releases whatever it locked.
//
// An ADD COLUMN IF NOT EXISTS for a column the table already has is skipped
// by the server, so it gets no proof and the column is absent from the
// result. A server that refuses the probe table returns
// ErrAddColumnProbeUnavailable. A probe that fails for any other reason,
// such as a column type that does not exist, is returned as an error,
// never read as an answer.
//
// newEnumTypes are the enum types the same change creates, or adds labels
// to, before sql runs, each with the labels it carries once the change has
// run. Each is created in the probe transaction's temporary schema, which
// the server searches first for a type name, so a column of such a type
// resolves as it will once the change has run. A type schema already holds
// is listed too: the probe's copy hides the live type of the same name for
// the probe alone, which is how a label the change adds resolves.
// When one cannot be created because a lock is not granted at once, every
// column is reported as statement.AddColumnUnproven.
func AddColumnRewrites(ctx context.Context, pool *pgxpool.Pool, schema, table, sql string, newEnumTypes ...statement.DesiredEnumType) (map[string]statement.AddColumnProof, error) {
	probeTable, err := probeTableName()
	if err != nil {
		return nil, err
	}
	probes, err := statement.AddColumnProbes(sql, "pg_temp", probeTable, enumTypeNames(newEnumTypes)...)
	if err != nil {
		return nil, fmt.Errorf("build add-column probes for %s: %w", qualifiedName(schema, table), err)
	}
	if len(probes) == 0 {
		return nil, nil
	}
	st, err := statement.ParseOne(sql)
	if err != nil {
		return nil, fmt.Errorf("parse add-column statement for %s: %w", qualifiedName(schema, table), err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin add-column probe for %s: %w", qualifiedName(schema, table), err)
	}
	// The probe transaction is never committed: rollback is the cleanup on
	// success and failure alike, and drops the temporary table with it.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()

	// The probes resolve the statement's unqualified names, a column's
	// type above all, on the path the native executor runs it under: the
	// statement's own schema then public, or the session's path when the
	// statement names no schema. A lock_timeout of one millisecond, the
	// smallest that is not "wait for ever", keeps a probe from queueing
	// behind another session's lock.
	setup := "SET LOCAL lock_timeout = 1"
	if st.Schema() != "" {
		setup += "; " + dbconn.LocalSearchPath(st.Schema(), "public")
	}
	if _, err := tx.Exec(ctx, setup); err != nil {
		return nil, fmt.Errorf("set up the add-column probe for %s: %w", qualifiedName(schema, table), err)
	}
	existing, err := existingColumns(ctx, tx, schema, table, probes)
	if err != nil {
		return nil, err
	}

	proofs := make(map[string]statement.AddColumnProof, len(probes))
	locked := false
	if err := createProbeEnumTypes(ctx, tx, newEnumTypes); errors.Is(err, ErrAddColumnProbeLocked) {
		locked = true
	} else if err != nil {
		return nil, err
	}
	for column, probe := range probes {
		if probe.IfNotExists && existing[column] {
			continue
		}
		if locked {
			proofs[column] = statement.AddColumnUnproven
			continue
		}
		proofs[column], err = proveAddColumn(ctx, tx, probeTable, column, probe)
		if err != nil {
			return nil, fmt.Errorf("add column %q of %s to the probe table: %w", column, qualifiedName(schema, table), err)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		return nil, fmt.Errorf("roll back add-column probe for %s: %w", qualifiedName(schema, table), err)
	}
	return proofs, nil
}

// SQLSTATEs the probe tells apart, beside insufficient_privilege:
// lock_not_available, raised when a lock is not granted within
// lock_timeout, and read_only_sql_transaction, raised by a hot standby or
// a read-only transaction.
const (
	sqlstateLockNotAvailable       = "55P03"
	sqlstateReadOnlySQLTransaction = "25006"
)

// proveAddColumn reports what the server proves about adding one column.
// The column's default is first stored without being evaluated; a default
// that is not safe to evaluate is never evaluated, and only the column's
// type is probed. Otherwise the probe adds the column as the statement
// does, and when that rewrites, a second probe adds the column's type
// alone to tell which one is the cause. A column added in place that is
// NOT NULL with no value for the existing rows is reported as
// statement.AddColumnInPlaceScans, since the server reads the whole table
// to check it, and one whose type evaluates code a user defined as
// statement.AddColumnInPlaceRunsUserCode, since that code can read any
// table. A probe that cannot take a lock at once leaves the column
// unproven.
func proveAddColumn(ctx context.Context, tx pgx.Tx, probeTable, column string, probe statement.AddColumnProbe) (statement.AddColumnProof, error) {
	stored, err := storeDefault(ctx, tx, probeTable, column, probe.StoreSQL, probe.HasDefault)
	switch {
	case errors.Is(err, ErrAddColumnProbeLocked):
		return statement.AddColumnUnproven, nil
	case err != nil:
		return "", fmt.Errorf("store the default of column %q without evaluating it: %w", column, err)
	case !stored.safeToEvaluate:
		return proveTypeAlone(ctx, tx, probeTable, column, stored.typeName, probe.HasDefault, statement.AddColumnDefaultNotProbed)
	}
	added, err := probeRewrite(ctx, tx, probeTable, column, func(string) string { return probe.SQL })
	switch {
	case errors.Is(err, ErrAddColumnProbeLocked):
		return statement.AddColumnUnproven, nil
	case err != nil:
		return "", err
	case !added.rewrites && added.checksNotNull:
		return statement.AddColumnInPlaceScans, nil
	case !added.rewrites && added.runsUserCode:
		return statement.AddColumnInPlaceRunsUserCode, nil
	case !added.rewrites:
		return statement.AddColumnInPlace, nil
	}
	return proveTypeAlone(ctx, tx, probeTable, column, added.typeName, probe.HasDefault, statement.AddColumnDefaultRewrites)
}

// proveTypeAlone adds column to the probe table with its type alone, with
// no default or identity, and reports statement.AddColumnTypeRewrites when
// that rewrites the table and otherwise when it does not. typeName is
// format_type's rendering of the type the server resolved for the column,
// quoted and qualified as needed for the probe's search_path, so it names
// the same type here. A serial or identity column reads back as its
// integer type, without the default its sequence supplies. A probe that
// cannot take a lock at once leaves the column unproven.
//
// When the column has a default of its own, hasDefault, the probe adds
// it with DEFAULT NULL: the column's own default replaces any default its
// domain declares, so the domain's is never evaluated, and a NULL default
// leaves the table's storage as the type alone does.
func proveTypeAlone(ctx context.Context, tx pgx.Tx, probeTable, column, typeName string, hasDefault bool, otherwise statement.AddColumnProof) (statement.AddColumnProof, error) {
	typeAlone, err := probeRewrite(ctx, tx, probeTable, column, func(probeIdent string) string {
		sql := "ALTER TABLE " + probeIdent + " ADD COLUMN " + pgx.Identifier{column}.Sanitize() + " " + typeName
		if hasDefault {
			sql += " DEFAULT NULL"
		}
		return sql
	})
	switch {
	case errors.Is(err, ErrAddColumnProbeLocked):
		return statement.AddColumnUnproven, nil
	case err != nil:
		return "", fmt.Errorf("add the type of column %q alone: %w", column, err)
	case typeAlone.rewrites:
		return statement.AddColumnTypeRewrites, nil
	default:
		return otherwise, nil
	}
}

// probeOutcome is what one probe read back after adding a column to the
// probe table.
type probeOutcome struct {
	// rewrites is true when adding the column replaced the table's storage.
	rewrites bool
	// checksNotNull is true when the column is NOT NULL and the server
	// stored no value for the rows a table already has: on a table with
	// storage it then reads every row to prove none exists, whether or not
	// it rewrites.
	checksNotNull bool
	// typeName is the type the server resolved for the column.
	typeName string
	// runsUserCode is true when the column's type, or anything its stored
	// default refers to, is defined outside PostgreSQL's built-in catalog
	// (see runsUserCodeQuery).
	runsUserCode bool
}

// firstNormalObjectIDLiteral is PostgreSQL's FirstNormalObjectId: every object
// initdb creates, the built-in catalog, has a lower OID, and every object
// created afterwards has this one or higher.
const firstNormalObjectIDLiteral = "16384"

// runsUserCodeQuery reports whether adding column $2 to the probe table $1
// evaluated something defined outside the built-in catalog. That is the
// column's type when it is a user-defined type other than an enum (or an
// array of one), since a domain brings its own default and checks and a
// composite or range can carry a domain; and anything the stored default
// depends on that a user defined, such as a function, operator, cast, or
// such a type; and a built-in that reads a whole table, which
// refsRunUserCode names. Other built-in functions, operators, and types
// run fixed code that reads no user table, and an enum's input reads only
// the catalog. A collation runs no SQL, and a relation the default
// depends on is one a regclass literal names, which is resolved from the
// catalog when the statement is parsed; reading it takes a function.
//
// INV: CO-9 — pg_catalog-qualified like the probe's other reads.
const runsUserCodeQuery = `WITH col AS (
	SELECT a.attrelid, a.attnum, a.atttypid FROM pg_catalog.pg_attribute a
	WHERE a.attrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
	  AND a.attname OPERATOR(pg_catalog.=) $2
), refs AS (
	SELECT 'pg_catalog.pg_type'::pg_catalog.regclass AS refclassid, col.atttypid AS refobjid FROM col
	UNION ALL
	SELECT dep.refclassid, dep.refobjid FROM col
	JOIN pg_catalog.pg_attrdef d ON d.adrelid OPERATOR(pg_catalog.=) col.attrelid
	  AND d.adnum OPERATOR(pg_catalog.=) col.attnum
	JOIN pg_catalog.pg_depend dep ON dep.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass
	  AND dep.objid OPERATOR(pg_catalog.=) d.oid
	WHERE dep.refclassid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_class'::pg_catalog.regclass
	  AND dep.refclassid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_collation'::pg_catalog.regclass
	UNION ALL
	SELECT 'pg_catalog.pg_proc'::pg_catalog.regclass, f.id[1]::pg_catalog.oid FROM col
	JOIN pg_catalog.pg_attrdef d ON d.adrelid OPERATOR(pg_catalog.=) col.attrelid
	  AND d.adnum OPERATOR(pg_catalog.=) col.attnum
	CROSS JOIN LATERAL pg_catalog.regexp_matches(d.adbin::pg_catalog.text, ` + calledFunctionPattern + `, 'g') AS f(id)
)
` + refsRunUserCode

// calledFunctionPattern matches each function a stored expression tree
// calls, capturing its OID. pg_depend never lists a built-in object, since
// the built-in catalog is pinned, so a built-in the expression calls is
// found only in the tree itself.
const calledFunctionPattern = `':funcid ([0-9]+)'`

// refsRunUserCode completes a query whose refs CTE lists the objects
// (refclassid, refobjid) an expression evaluates: it reports whether any of
// them was defined outside the built-in catalog, an enum type, or an array
// of a built-in or enum type, excepted. A built-in function that runs a
// query over a table counts too: the XML mapping functions table_to_xml,
// schema_to_xml, database_to_xml, and their xmlschema forms are STABLE, so
// a default that calls one is stored without a rewrite, yet evaluating it
// once reads every row of the tables it maps. Every other built-in that
// runs a query is VOLATILE, which rewrites the table and is never stored.
// Built-ins reach refs from the expression tree (calledFunctionPattern),
// not from pg_depend.
const refsRunUserCode = `SELECT EXISTS (
	SELECT 1 FROM refs r
	WHERE EXISTS (
		SELECT 1 FROM pg_catalog.pg_proc p
		WHERE r.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_proc'::pg_catalog.regclass
		  AND p.oid OPERATOR(pg_catalog.=) r.refobjid
		  AND p.proname OPERATOR(pg_catalog.~) '^(table|schema|database)_to_xml')
	OR r.refobjid OPERATOR(pg_catalog.>=) ` + firstNormalObjectIDLiteral + `::pg_catalog.oid
	  AND NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_type t
		LEFT JOIN pg_catalog.pg_type e ON t.typcategory OPERATOR(pg_catalog.=) 'A'
		  AND e.oid OPERATOR(pg_catalog.=) t.typelem
		WHERE r.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_type'::pg_catalog.regclass
		  AND t.oid OPERATOR(pg_catalog.=) r.refobjid
		  AND (t.typtype OPERATOR(pg_catalog.=) 'e' OR e.typtype OPERATOR(pg_catalog.=) 'e'
		       OR e.oid OPERATOR(pg_catalog.<) ` + firstNormalObjectIDLiteral + `::pg_catalog.oid)))`

// probeRewrite runs the ALTER that alter builds for the probe table's
// qualified name against a fresh probe table, inside a savepoint, and
// reports whether it replaced the table's storage, whether the server
// must read every row to check the column's NOT NULL, and the type it
// resolved for column. A lock the probe cannot take at once, whether the
// ALTER or one of the catalog reads around it needs it, is
// ErrAddColumnProbeLocked. The savepoint is rolled back either way,
// dropping the probe table and releasing its locks.
func probeRewrite(ctx context.Context, tx pgx.Tx, probeTable, column string, alter func(probeIdent string) string) (probeOutcome, error) {
	if _, err := tx.Exec(ctx, "SAVEPOINT pgsprite_probe"); err != nil {
		return probeOutcome{}, fmt.Errorf("open the probe savepoint: %w", err)
	}
	if err := createProbeTable(ctx, tx, probeTable); err != nil {
		return probeOutcome{}, err
	}
	outcome, err := alterProbeTable(ctx, tx, pgx.Identifier{"pg_temp", probeTable}.Sanitize(), column, alter)
	if err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != sqlstateLockNotAvailable {
			return probeOutcome{}, err
		}
		outcome, err = probeOutcome{}, fmt.Errorf("%w: %w", ErrAddColumnProbeLocked, err)
	}
	if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT pgsprite_probe"); rollbackErr != nil {
		return probeOutcome{}, fmt.Errorf("roll back the probe savepoint: %w", rollbackErr)
	}
	return outcome, err
}

// alterProbeTable reads the probe table's storage, runs the ALTER, and
// reads what it changed. Every step can meet a catalog lock another
// session holds, and probeRewrite decides what that means.
func alterProbeTable(ctx context.Context, tx pgx.Tx, probeIdent, column string, alter func(probeIdent string) string) (outcome probeOutcome, err error) {
	// INV: CO-9 — every function, operator, relation, and type in the
	// probe's reads is pg_catalog-qualified: the probe runs on the
	// statement's path, and a planted (oid, regclass) = there would
	// otherwise answer the attribute lookup.
	var before, after uint32
	if err := tx.QueryRow(ctx, "SELECT pg_catalog.pg_relation_filenode($1::pg_catalog.regclass)", probeIdent).Scan(&before); err != nil {
		return probeOutcome{}, fmt.Errorf("read the probe table's storage before adding column %q: %w", column, err)
	}
	if _, err := tx.Exec(ctx, alter(probeIdent)); err != nil {
		return probeOutcome{}, err
	}
	// atthasmissing is set when the server stored one value for every
	// existing row (a fast default). A NOT NULL column without it gets
	// NULL in those rows, so the server scans the table to prove it
	// has none; that scan replaces no storage, so the filenode alone
	// cannot show it.
	if err := tx.QueryRow(ctx, `SELECT pg_catalog.pg_relation_filenode($1::pg_catalog.regclass),
		pg_catalog.format_type(atttypid, atttypmod), attnotnull AND NOT atthasmissing
		FROM pg_catalog.pg_attribute
		WHERE attrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
		  AND attname OPERATOR(pg_catalog.=) $2`, probeIdent, column).Scan(&after, &outcome.typeName, &outcome.checksNotNull); err != nil {
		return probeOutcome{}, fmt.Errorf("read the probe table's storage after adding column %q: %w", column, err)
	}
	outcome.rewrites = before != after
	if err := tx.QueryRow(ctx, runsUserCodeQuery, probeIdent, column).Scan(&outcome.runsUserCode); err != nil {
		return probeOutcome{}, fmt.Errorf("read what adding column %q to the probe table evaluates: %w", column, err)
	}
	return outcome, nil
}

// createProbeTable creates the empty probe table inside the savepoint the
// caller opened. Creating it writes to the system catalogs, so a session
// that holds a lock on one of them, autovacuum truncating it among them,
// makes the creation's one-millisecond lock_timeout expire. That proves
// nothing about the column, so the savepoint is rolled back, which keeps
// the transaction usable for the next probe, and the error wraps
// ErrAddColumnProbeLocked. Any other failure is probeTableError's.
func createProbeTable(ctx context.Context, tx pgx.Tx, probeTable string) error {
	_, err := tx.Exec(ctx, "CREATE TEMPORARY TABLE "+pgx.Identifier{probeTable}.Sanitize()+" ()")
	if err == nil {
		return nil
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != sqlstateLockNotAvailable {
		return probeTableError(err)
	}
	if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT pgsprite_probe"); rollbackErr != nil {
		return fmt.Errorf("roll back the probe savepoint: %w", rollbackErr)
	}
	return fmt.Errorf("create the probe table: %w: %w", ErrAddColumnProbeLocked, err)
}

// enumTypeNames lists the names of types, in order.
func enumTypeNames(types []statement.DesiredEnumType) []string {
	names := make([]string, 0, len(types))
	for _, typ := range types {
		names = append(names, typ.Name())
	}
	return names
}

// createProbeEnumTypes creates each enum type the change creates or adds
// labels to in the session's temporary schema, which lives only as long as
// the probe transaction and which the server searches first for a type
// name, so the copy hides a live type of the same name. A
// creation that needs a lock it is not granted at once returns
// ErrAddColumnProbeLocked, and the transaction is then aborted and proves
// nothing. A server that refuses the temporary schema is probeTableError's.
func createProbeEnumTypes(ctx context.Context, tx pgx.Tx, types []statement.DesiredEnumType) error {
	for _, desired := range types {
		labels := desired.Labels()
		quoted := make([]string, len(labels))
		for i, label := range labels {
			quoted[i] = "'" + strings.ReplaceAll(label, "'", "''") + "'"
		}
		sql := "CREATE TYPE " + pgx.Identifier{"pg_temp", desired.Name()}.Sanitize() + " AS ENUM (" + strings.Join(quoted, ", ") + ")"
		if _, err := tx.Exec(ctx, sql); err != nil {
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateLockNotAvailable {
				return fmt.Errorf("create enum type %q for the probe: %w: %w", desired.Name(), ErrAddColumnProbeLocked, err)
			}
			return fmt.Errorf("create enum type %q for the probe: %w", desired.Name(), probeTableError(err))
		}
	}
	return nil
}

// probeTableError separates the server refusing the probe table, which
// only the deployment can fix, from any other failure to create it.
func probeTableError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case sqlstateReadOnlySQLTransaction:
			return fmt.Errorf("%w: the server accepts no writes; plan the change against the primary: %w", ErrAddColumnProbeUnavailable, err)
		case sqlstateInsufficientPrivilege:
			return fmt.Errorf("%w: grant TEMPORARY on the database to the role pg-sprite connects as: %w", ErrAddColumnProbeUnavailable, err)
		}
	}
	return fmt.Errorf("create the probe table: %w", err)
}

// existingColumns reads which of the columns an IF NOT EXISTS probe adds
// schema.table already has, from the catalog alone: it takes no lock on
// the table.
func existingColumns(ctx context.Context, tx pgx.Tx, schema, table string, probes map[string]statement.AddColumnProbe) (map[string]bool, error) {
	var names []string
	for column, probe := range probes {
		if probe.IfNotExists {
			names = append(names, column)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	// INV: CO-9 — pg_catalog-qualified like the probe's own reads.
	rows, err := tx.Query(ctx, `SELECT a.attname FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
		  AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
		  AND a.attname OPERATOR(pg_catalog.=) ANY($3)`, schema, table, names)
	if err != nil {
		return nil, fmt.Errorf("read the existing columns of %s: %w", qualifiedName(schema, table), err)
	}
	existing, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read the existing columns of %s: %w", qualifiedName(schema, table), err)
	}
	out := make(map[string]bool, len(existing))
	for _, name := range existing {
		out[name] = true
	}
	return out, nil
}

// probeTableName returns a temporary table name no other object in the
// session's temporary schema has. The table never outlives its
// transaction.
func probeTableName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate probe table name: %w", err)
	}
	return "pgsprite_probe_" + hex.EncodeToString(b[:]), nil
}
