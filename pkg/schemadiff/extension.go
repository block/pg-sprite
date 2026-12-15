package schemadiff

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// Extension is a live extension: its name, the schema its objects live in,
// and the version installed.
type Extension struct {
	Name    string
	Schema  string
	Version string
}

// IntrospectExtension reads the installed extension name. An extension is
// named by the database alone, so no schema qualifies the lookup. A
// database without it is reported with [CauseExtensionMissing], an
// [*UnsupportedChangeError] a plan answers with [CreateExtension].
func IntrospectExtension(ctx context.Context, db *pgxpool.Pool, name string) (Extension, error) {
	// INV: CO-9 — every catalog relation, operator, and type is
	// pg_catalog-qualified, so a planted object on the session's
	// search_path cannot change which extension the read describes.
	const q = `
		SELECT n.nspname::pg_catalog.text, e.extversion
		FROM pg_catalog.pg_extension e
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) e.extnamespace
		WHERE e.extname OPERATOR(pg_catalog.=) $1`
	live := Extension{Name: name}
	err := db.QueryRow(ctx, q, name).Scan(&live.Schema, &live.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return Extension{}, unsupported(CauseExtensionMissing,
			"%w: extension %s is not installed", ErrUnsupportedChange, pgx.Identifier{name}.Sanitize())
	}
	if err != nil {
		return Extension{}, fmt.Errorf("introspect extension %s: %w", pgx.Identifier{name}.Sanitize(), err)
	}
	return live, nil
}

// DiffExtension derives the statements that converge the live extension
// onto the desired one. The schema and the version are compared only when
// the file declares them, since an undeclared one is left to the server; a
// live extension that holds every declared attribute needs nothing, so the
// result is empty. One that differs is refused with [CauseExtensionChanged],
// naming each attribute that differs: moving an extension (ALTER EXTENSION
// ... SET SCHEMA) and changing its version (ALTER EXTENSION ... UPDATE) run
// the extension's own scripts, which a plan does not derive.
func DiffExtension(live Extension, desired statement.DesiredExtension) ([]Change, error) {
	if live.Name != desired.Name() {
		return nil, fmt.Errorf("%w: live extension %q, desired %q", ErrDifferentTypes, live.Name, desired.Name())
	}
	spec := desired.Spec()
	var differences []string
	if spec.Schema != "" && live.Schema != spec.Schema {
		differences = append(differences, fmt.Sprintf("schema %s (file: %s)", live.Schema, spec.Schema))
	}
	if spec.Version != "" && live.Version != spec.Version {
		differences = append(differences, fmt.Sprintf("version %s (file: %s)", live.Version, spec.Version))
	}
	if len(differences) == 0 {
		return nil, nil
	}
	return nil, unsupported(CauseExtensionChanged,
		"%w: extension %s differs from its file in %s; a plan does not move or update an installed extension (ALTER EXTENSION ... SET SCHEMA or UPDATE)",
		ErrUnsupportedChange, pgx.Identifier{live.Name}.Sanitize(), strings.Join(differences, ", "))
}

// ExtensionAvailability is what the server offers for installing an
// extension at the version a file declares, or at its default version when
// the file declares none.
type ExtensionAvailability struct {
	// Version is the version the server would install.
	Version string
	// FixedSchema is the schema the extension's control file requires it
	// to be installed in; empty when the control file leaves it to the
	// statement.
	FixedSchema string
}

// CheckExtensionAvailable reads whether the server can install the desired
// extension without installing anything the file does not declare. An
// extension the server does not offer (no row in
// pg_available_extensions), or a declared version it does not offer, is
// refused with [CauseExtensionUnavailable]: its files must be installed on
// the server. An extension that requires another one the database lacks is
// refused with [CauseExtensionRequiresMissing], naming each: the file does
// not declare it, and CASCADE is not run. Both are [*UnsupportedChangeError]
// values, and the check executes nothing.
func CheckExtensionAvailable(ctx context.Context, db *pgxpool.Pool, spec statement.ExtensionSpec) (ExtensionAvailability, error) {
	quoted := pgx.Identifier{spec.Name}.Sanitize()
	// INV: CO-9 — the catalog views, functions, operators, and types are
	// pg_catalog-qualified.
	const defaultVersion = `
		SELECT a.default_version
		FROM pg_catalog.pg_available_extensions a
		WHERE a.name OPERATOR(pg_catalog.=) $1`
	var offered *string
	err := db.QueryRow(ctx, defaultVersion, spec.Name).Scan(&offered)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExtensionAvailability{}, unsupported(CauseExtensionUnavailable,
			"%w: the server offers no extension %s (pg_available_extensions); install its files on the server first",
			ErrUnsupportedChange, quoted)
	}
	if err != nil {
		return ExtensionAvailability{}, fmt.Errorf("read available extension %s: %w", quoted, err)
	}
	version := spec.Version
	if version == "" {
		if offered == nil {
			return ExtensionAvailability{}, unsupported(CauseExtensionUnavailable,
				"%w: extension %s has no default version on the server; declare a VERSION it offers",
				ErrUnsupportedChange, quoted)
		}
		version = *offered
	}
	const versionRow = `
		SELECT v.schema::pg_catalog.text,
		       ARRAY(SELECT r::pg_catalog.text
		             FROM pg_catalog.unnest(v.requires) AS r
		             WHERE NOT EXISTS (SELECT FROM pg_catalog.pg_extension e
		                               WHERE e.extname OPERATOR(pg_catalog.=) r))
		FROM pg_catalog.pg_available_extension_versions v
		WHERE v.name OPERATOR(pg_catalog.=) $1
		  AND v.version OPERATOR(pg_catalog.=) $2`
	var fixedSchema *string
	var missing []string
	err = db.QueryRow(ctx, versionRow, spec.Name, version).Scan(&fixedSchema, &missing)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExtensionAvailability{}, unsupported(CauseExtensionUnavailable,
			"%w: the server offers extension %s but not at version %s (pg_available_extension_versions)",
			ErrUnsupportedChange, quoted, version)
	}
	if err != nil {
		return ExtensionAvailability{}, fmt.Errorf("read available version %s of extension %s: %w", version, quoted, err)
	}
	if len(missing) > 0 {
		return ExtensionAvailability{}, unsupported(CauseExtensionRequiresMissing,
			"%w: extension %s requires %s, which the database lacks; declare each in its own file and converge it first",
			ErrUnsupportedChange, quoted, strings.Join(missing, ", "))
	}
	available := ExtensionAvailability{Version: version}
	if fixedSchema != nil {
		available.FixedSchema = *fixedSchema
	}
	return available, nil
}

// CreateExtension derives the statement that installs the desired extension
// when the database lacks it: one CREATE EXTENSION, canonical and kind
// [ChangeCreateExtension], that names schema, where the extension's objects
// are created, and the version the file declares, if any. IF NOT EXISTS is
// not carried: the plan is derived only for a database that lacks the
// extension, and execution confirms that it created it. Creating an
// extension locks no table a session already uses.
func CreateExtension(schema string, desired statement.DesiredExtension) ([]Change, error) {
	sql := fmt.Sprintf("CREATE EXTENSION %s SCHEMA %s",
		pgx.Identifier{desired.Name()}.Sanitize(), pgx.Identifier{schema}.Sanitize())
	if version := desired.Spec().Version; version != "" {
		sql += " VERSION " + quoteLiteral(version)
	}
	canonical, err := statement.Canonical(sql)
	if err != nil {
		return nil, fmt.Errorf("canonicalize derived statement %q: %w", sql, err)
	}
	return []Change{{SQL: canonical, Kind: ChangeCreateExtension}}, nil
}
