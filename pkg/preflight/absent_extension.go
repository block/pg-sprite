package preflight

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrExtensionExists is returned when the extension a CREATE EXTENSION
// installs is already installed in the database, in any schema and at any
// version: an extension's name is unique across the database.
var ErrExtensionExists = errors.New("the extension is already installed")

// AbsentExtension proves an extension is not installed and the schema its
// objects are to be created in exists, so a CREATE EXTENSION of that name
// has nothing to collide with. It can only be constructed by
// CheckExtensionAbsent in this package.
//
// Like AbsentType it is time-of-check and session-scoped: mint it inside the
// apply, on the session that will run the CREATE EXTENSION, and never carry
// it across a plan/apply boundary. The create path re-verifies it at the
// point of use: a proof whose Name() is empty is the forgeable zero value.
type AbsentExtension struct {
	schema string
	name   string
}

// Schema returns the schema verified to exist, where the extension's
// objects are created.
func (a AbsentExtension) Schema() string { return a.schema }

// Name returns the verified-absent extension name.
func (a AbsentExtension) Name() string { return a.name }

// CheckExtensionAbsent verifies that schema exists and that no extension
// named name is installed. An empty schema resolves to the session's
// creation schema, current_schema(), which is where a CREATE EXTENSION that
// names no schema puts a relocatable extension's objects; the proof records
// the resolved schema. An installed extension is ErrExtensionExists, a
// schema that does not exist is ErrSchemaNotFound, and an unresolvable
// creation schema is ErrNoCreationSchema. The facts come from one catalog
// snapshot, which is visible regardless of privileges; whether the role may
// create the extension is the server's question when the statement runs.
// Nothing locks the name, so the create path still treats the server's
// duplicate_object as a collision.
func CheckExtensionAbsent(ctx context.Context, pool rowQuerier, schema, name string) (AbsentExtension, error) {
	if name == "" {
		return AbsentExtension{}, fmt.Errorf("check absence of extension in schema %q: empty extension name", schema)
	}
	// One row always comes back: the LEFT JOINs turn a missing schema and
	// an absent extension into NULL columns. pg_extension is unique on
	// extname, so the extension join matches at most once.
	//
	// INV: CO-9 — every relation, function, operator, and type is
	// pg_catalog-qualified, so a planted operator on the session's
	// search_path cannot report an installed extension as absent.
	const q = `
		SELECT s.nspname::pg_catalog.text,
		       n.nspname IS NOT NULL,
		       en.nspname::pg_catalog.text
		FROM (SELECT CASE WHEN $1 OPERATOR(pg_catalog.=) '' THEN pg_catalog.current_schema() ELSE $1 END AS nspname) s
		LEFT JOIN pg_catalog.pg_namespace n ON n.nspname OPERATOR(pg_catalog.=) s.nspname
		LEFT JOIN pg_catalog.pg_extension e ON e.extname OPERATOR(pg_catalog.=) $2
		LEFT JOIN pg_catalog.pg_namespace en ON en.oid OPERATOR(pg_catalog.=) e.extnamespace`
	var targetSchema, installedIn *string
	var schemaExists bool
	if err := pool.QueryRow(ctx, q, schema, name).Scan(&targetSchema, &schemaExists, &installedIn); err != nil {
		return AbsentExtension{}, fmt.Errorf("check absence of extension %s: %w", pgx.Identifier{name}.Sanitize(), err)
	}
	if installedIn != nil {
		return AbsentExtension{}, fmt.Errorf("%w: extension %s is installed in schema %s",
			ErrExtensionExists, pgx.Identifier{name}.Sanitize(), pgx.Identifier{*installedIn}.Sanitize())
	}
	if targetSchema == nil {
		// Only an unqualified check can land here: current_schema() is
		// NULL when the search_path names no usable schema.
		return AbsentExtension{}, fmt.Errorf("resolve creation schema for extension %s: %w", pgx.Identifier{name}.Sanitize(), ErrNoCreationSchema)
	}
	if !schemaExists {
		return AbsentExtension{}, fmt.Errorf("%w: schema %s does not exist", ErrSchemaNotFound, *targetSchema)
	}
	return AbsentExtension{schema: *targetSchema, name: name}, nil
}
