package schemadiff

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrNonExtensionObject is returned when a desired table uses an object in an
// extension schema that no extension installs. The file reaches an extension
// schema so it can name an extension's types, functions and operator classes,
// not an application's own objects that happen to share the schema. The
// catalog keeps no record of how the file wrote a name, so the rule holds
// whether the file names the object bare or qualified with its schema.
var ErrNonExtensionObject = errors.New("the table uses an object in an extension schema that no extension installs")

// NonExtensionObjectError is [ErrNonExtensionObject] for one object.
type NonExtensionObjectError struct {
	// Schema is the extension schema the object is in.
	Schema string
	// Object is the object as pg_describe_object names it, such as
	// "function make_id()".
	Object string
}

func (e *NonExtensionObjectError) Error() string {
	return fmt.Sprintf("%v: %s in schema %s; move it out of that schema, or stop listing the schema as an extension schema", ErrNonExtensionObject, e.Object, e.Schema)
}

// Unwrap returns [ErrNonExtensionObject].
func (e *NonExtensionObjectError) Unwrap() error { return ErrNonExtensionObject }

// extensionMembersQuery lists the objects in an extension schema that the
// table, or an index, column default, constraint or policy on it, depends on
// and that no extension installs. An array type counts as its element type's,
// since the server records only the element as the extension's member.
const extensionMembersQuery = `
WITH t AS (
  SELECT c.oid FROM pg_catalog.pg_class c
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND c.relname = $2
), owned(classid, objid) AS (
  SELECT 'pg_catalog.pg_class'::pg_catalog.regclass, t.oid FROM t
  UNION ALL SELECT 'pg_catalog.pg_class'::pg_catalog.regclass, i.indexrelid FROM pg_catalog.pg_index i JOIN t ON i.indrelid = t.oid
  UNION ALL SELECT 'pg_catalog.pg_attrdef'::pg_catalog.regclass, d.oid FROM pg_catalog.pg_attrdef d JOIN t ON d.adrelid = t.oid
  UNION ALL SELECT 'pg_catalog.pg_constraint'::pg_catalog.regclass, k.oid FROM pg_catalog.pg_constraint k JOIN t ON k.conrelid = t.oid
  UNION ALL SELECT 'pg_catalog.pg_policy'::pg_catalog.regclass, p.oid FROM pg_catalog.pg_policy p JOIN t ON p.polrelid = t.oid
)
SELECT DISTINCT ref.schema, pg_catalog.pg_describe_object(d.refclassid, d.refobjid, 0)
FROM owned o
JOIN pg_catalog.pg_depend d ON d.classid = o.classid AND d.objid = o.objid AND d.deptype = 'n'
CROSS JOIN LATERAL pg_catalog.pg_identify_object(d.refclassid, d.refobjid, 0) ref
WHERE ref.schema = ANY($3)
  AND NOT EXISTS (
    SELECT FROM pg_catalog.pg_depend e
    WHERE e.deptype = 'e' AND e.classid = d.refclassid AND e.objid = d.refobjid)
  AND NOT EXISTS (
    SELECT FROM pg_catalog.pg_type a
    JOIN pg_catalog.pg_depend e ON e.deptype = 'e' AND e.classid = 'pg_catalog.pg_type'::pg_catalog.regclass AND e.objid = a.typelem
    WHERE d.refclassid = 'pg_catalog.pg_type'::pg_catalog.regclass AND a.oid = d.refobjid AND a.typelem <> 0)
ORDER BY 1, 2`

// ConfirmExtensionMembers proves that everything table depends on in one of
// extensionSchemas is an extension's own object: the table, its indexes,
// column defaults, constraints and policies. A desired file's unqualified
// names reach those schemas so it can name an extension's objects the way
// the target's own sessions do; an application object that shares such a
// schema stays out of reach, and finding one refuses the file with a
// [*NonExtensionObjectError] naming the first. It runs in tx, after the
// file's statements and before anything commits, so the scratch build that
// plans the table and the create that runs it hold to the same rule.
func ConfirmExtensionMembers(ctx context.Context, tx pgx.Tx, schema, table string, extensionSchemas []string) error {
	if len(extensionSchemas) == 0 {
		return nil
	}
	var refSchema, object string
	err := tx.QueryRow(ctx, extensionMembersQuery, schema, table, extensionSchemas).Scan(&refSchema, &object)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read what %s.%s depends on in extension schemas %v: %w", schema, table, extensionSchemas, err)
	}
	return &NonExtensionObjectError{Schema: refSchema, Object: object}
}
