package preflight

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// storedDefault is what the server stored for a column added to the probe
// table with its type alone and its default set afterwards, a default it
// does not evaluate.
type storedDefault struct {
	// typeName is the type the server resolved for the column, as
	// format_type renders it on the probe's search_path.
	typeName string
	// safeToEvaluate is true when evaluating the default reads no data
	// (see defaultSafeToEvaluateQuery).
	safeToEvaluate bool
}

// defaultSafeToEvaluateQuery reports, for column $2 of the probe table $1,
// the type the server resolved for it and whether its stored default is
// safe to evaluate on the live database while a change is only being
// planned. The default, as a pull request or a desired schema file spells
// it, runs under the engine's role, so a function it calls could read any
// table that role can read, and the probe's answer, or its error, would
// carry what it read. It is safe when everything it calls is a built-in
// that reads no data:
//
//   - nothing it depends on was defined outside the built-in catalog, but
//     an enum type or an array of one (the refs a user defined, as
//     refsRunUserCode reads them); a domain counts, since its checks run
//     on the default's value;
//   - every built-in function it calls, directly or through an operator,
//     is IMMUTABLE, which reads nothing but its arguments; or VOLATILE,
//     which the server never evaluates to add a column, since it rewrites
//     the table to compute the default for each row and the probe table
//     has none; or STABLE only for date and time: it returns a date, time,
//     or interval and takes nothing but dates, times, intervals, and text,
//     which is what reading the clock, the session's time zone, and server
//     timestamps takes. Every other STABLE built-in, such as table_to_xml,
//     current_setting, or a statistics reader, can read data.
//
// A cast through text, such as (now()::text)::regclass, calls the target
// type's input function, which appears nowhere in the default either. For a
// built-in type, the input functions that are not IMMUTABLE, such as
// regclassin, read only the system catalogs, which the engine's role can
// read anyway, so evaluating them reads no data. The input function of any
// other type is not built-in, and the column's own type is counted below.
//
// Built-ins that compare or hash values of any type, such as array or row
// equality, call the equality or hash function of the element's default
// operator class, which appears nowhere in the default itself. Those are
// built-in for every built-in type and enum unless a user defined one, so
// a database with a user-defined default btree or hash operator class for
// a built-in type or an enum evaluates no default.
//
// When the column has a default of its own, $3, the column's type counts
// as one the default uses: evaluating the default converts it to that
// type. Converting a literal to a type defined outside the built-in
// catalog, such as an extension's citext, runs that type's input function,
// and for an array, row, or range of a domain it runs the domain's checks.
// The stored copy spells every string literal as
// NULL, so a default that is a bare literal leaves no stored default to
// read the type from.
//
// A default with no function call, a literal or CURRENT_TIMESTAMP, is
// safe. A column with no default is safe too: whatever its domain
// supplies is the schema's own, not the statement's.
//
// INV: CO-9 — pg_catalog-qualified like the probe's other reads.
const defaultSafeToEvaluateQuery = `WITH col AS (
	SELECT a.attrelid, a.attnum, a.atttypid, a.atttypmod FROM pg_catalog.pg_attribute a
	WHERE a.attrelid OPERATOR(pg_catalog.=) $1::pg_catalog.regclass
	  AND a.attname OPERATOR(pg_catalog.=) $2
), def AS (
	SELECT d.oid, d.adbin FROM col
	JOIN pg_catalog.pg_attrdef d ON d.adrelid OPERATOR(pg_catalog.=) col.attrelid
	  AND d.adnum OPERATOR(pg_catalog.=) col.attnum
), refs AS (
	SELECT dep.refclassid, dep.refobjid FROM def
	JOIN pg_catalog.pg_depend dep ON dep.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass
	  AND dep.objid OPERATOR(pg_catalog.=) def.oid
	WHERE dep.refclassid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_class'::pg_catalog.regclass
	  AND dep.refclassid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_collation'::pg_catalog.regclass
	UNION ALL
	SELECT 'pg_catalog.pg_proc'::pg_catalog.regclass, f.id[1]::pg_catalog.oid FROM def
	CROSS JOIN LATERAL pg_catalog.regexp_matches(def.adbin::pg_catalog.text, ` + calledOrOperatorFunctionPattern + `, 'g') AS f(id)
	UNION ALL
	SELECT 'pg_catalog.pg_type'::pg_catalog.regclass, col.atttypid FROM col WHERE $3::pg_catalog.bool
)
SELECT pg_catalog.format_type(col.atttypid, col.atttypmod),
	NOT (` + refsRunUserCode + `) AND NOT EXISTS (` + stableBuiltinReadsData + `)
	AND NOT EXISTS (` + userDefaultOperatorClassForBuiltinCode + `)
FROM col`

// calledOrOperatorFunctionPattern matches each function a stored
// expression tree calls, by a function call (funcid) or through an
// operator (opfuncid), capturing its OID.
const calledOrOperatorFunctionPattern = `':(?:op)?funcid ([0-9]+)'`

// stableBuiltinReadsData completes a query whose refs CTE lists the
// objects an expression evaluates: it selects each STABLE function among
// them that is not date and time arithmetic, which defaultSafeToEvaluateQuery
// counts as one that can read data. Date and time arithmetic returns a
// date, time, or interval (type category D or T) and takes only those and
// strings (S).
const stableBuiltinReadsData = `SELECT 1 FROM refs r
	JOIN pg_catalog.pg_proc p ON r.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_proc'::pg_catalog.regclass
	  AND p.oid OPERATOR(pg_catalog.=) r.refobjid
	WHERE p.provolatile OPERATOR(pg_catalog.=) 's'
	  AND NOT (
		EXISTS (
			SELECT 1 FROM pg_catalog.pg_type t
			WHERE t.oid OPERATOR(pg_catalog.=) p.prorettype
			  AND (t.typcategory OPERATOR(pg_catalog.=) 'D' OR t.typcategory OPERATOR(pg_catalog.=) 'T'))
		AND NOT EXISTS (
			SELECT 1 FROM pg_catalog.unnest(p.proargtypes::pg_catalog.oid[]) AS arg(oid)
			JOIN pg_catalog.pg_type t ON t.oid OPERATOR(pg_catalog.=) arg.oid
			WHERE t.typcategory OPERATOR(pg_catalog.<>) 'D' AND t.typcategory OPERATOR(pg_catalog.<>) 'T'
			  AND t.typcategory OPERATOR(pg_catalog.<>) 'S'))`

// userDefaultOperatorClassForBuiltinCode selects each user-defined default
// btree or hash operator class whose input type is a built-in type or an
// enum, whose functions built-in comparisons and hashes of that type call.
// A user-defined type other than an enum is never evaluated anyway.
const userDefaultOperatorClassForBuiltinCode = `SELECT 1 FROM pg_catalog.pg_opclass oc
	JOIN pg_catalog.pg_am am ON am.oid OPERATOR(pg_catalog.=) oc.opcmethod
	JOIN pg_catalog.pg_type t ON t.oid OPERATOR(pg_catalog.=) oc.opcintype
	WHERE oc.oid OPERATOR(pg_catalog.>=) ` + firstNormalObjectIDLiteral + `::pg_catalog.oid
	  AND oc.opcdefault
	  AND am.amname OPERATOR(pg_catalog.=) ANY ('{btree,hash}'::pg_catalog.name[])
	  AND (t.oid OPERATOR(pg_catalog.<) ` + firstNormalObjectIDLiteral + `::pg_catalog.oid
	       OR t.typtype OPERATOR(pg_catalog.=) 'e')`

// storeDefault runs store, which adds column to a fresh probe table with
// its type alone and sets its default without evaluating it, inside a
// savepoint, and reads what the server stored. Nothing the statement
// wrote is evaluated. A lock the probe cannot take at once is
// ErrAddColumnProbeLocked. The savepoint is rolled back either way.
func storeDefault(ctx context.Context, tx pgx.Tx, probeTable, column, store string, hasDefault bool) (storedDefault, error) {
	if _, err := tx.Exec(ctx, "SAVEPOINT pgsprite_probe"); err != nil {
		return storedDefault{}, fmt.Errorf("open the probe savepoint: %w", err)
	}
	if err := createProbeTable(ctx, tx, probeTable); err != nil {
		return storedDefault{}, err
	}
	stored, err := readStoredDefault(ctx, tx, pgx.Identifier{"pg_temp", probeTable}.Sanitize(), column, store, hasDefault)
	if err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != sqlstateLockNotAvailable {
			return storedDefault{}, err
		}
		stored, err = storedDefault{}, fmt.Errorf("%w: %w", ErrAddColumnProbeLocked, err)
	}
	if _, rollbackErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT pgsprite_probe"); rollbackErr != nil {
		return storedDefault{}, fmt.Errorf("roll back the probe savepoint: %w", rollbackErr)
	}
	return stored, err
}

// readStoredDefault runs store on the probe table and reads the column's
// type and whether its default is safe to evaluate.
func readStoredDefault(ctx context.Context, tx pgx.Tx, probeIdent, column, store string, hasDefault bool) (storedDefault, error) {
	if _, err := tx.Exec(ctx, store); err != nil {
		return storedDefault{}, err
	}
	var stored storedDefault
	if err := tx.QueryRow(ctx, defaultSafeToEvaluateQuery, probeIdent, column, hasDefault).Scan(&stored.typeName, &stored.safeToEvaluate); err != nil {
		return storedDefault{}, fmt.Errorf("read what the default of column %q calls: %w", column, err)
	}
	return stored, nil
}
