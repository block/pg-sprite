package schemadiff

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// listEnumTypesSQL lists every enum type of a schema with its labels in sort
// order, except extension members, which belong to their extension. Every
// catalog relation, function, operator, and type is pg_catalog-qualified
// (CO-9), so a planted object on the session's search_path cannot change
// which types or labels the read describes.
const listEnumTypesSQL = `
	SELECT t.typname::pg_catalog.text,
	       COALESCE(
	           (SELECT pg_catalog.array_agg(e.enumlabel::pg_catalog.text ORDER BY e.enumsortorder)
	            FROM pg_catalog.pg_enum e
	            WHERE e.enumtypid OPERATOR(pg_catalog.=) t.oid),
	           '{}'::pg_catalog.text[])
	FROM pg_catalog.pg_type t
	JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) t.typnamespace
	WHERE n.nspname OPERATOR(pg_catalog.=) $1
	  AND t.typtype OPERATOR(pg_catalog.=) 'e'
	  AND NOT EXISTS (
	      SELECT 1
	      FROM pg_catalog.pg_depend d
	      WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_type'::pg_catalog.regclass
	        AND d.objid OPERATOR(pg_catalog.=) t.oid
	        AND d.deptype OPERATOR(pg_catalog.=) 'e')
	ORDER BY t.typname COLLATE pg_catalog."C"`

// ListEnumTypes returns every enum type of a live schema, sorted by name byte
// for byte on every server, each with its labels in the order PostgreSQL
// sorts them. Extension members are not listed; they come with their
// extension. A schema with no enum types, or one that does not exist, lists
// nothing.
//
// A caller that turns a live schema into desired files (an initial pull)
// writes each one with [RenderEnumType], since a database built from the
// table files alone lacks the types their columns use. The server stores the
// empty label, which a desired file cannot declare, so a type that has it
// fails the listing with [statement.ErrEnumLabel] instead of yielding a file
// the parser refuses.
func ListEnumTypes(ctx context.Context, db *pgxpool.Pool, schema string) ([]EnumType, error) {
	rows, err := db.Query(ctx, listEnumTypesSQL, schema)
	if err != nil {
		return nil, fmt.Errorf("list enum types in schema %q: %w", schema, err)
	}
	defer rows.Close()

	types := make([]EnumType, 0)
	for rows.Next() {
		enumType := EnumType{Schema: schema}
		if err := rows.Scan(&enumType.Name, &enumType.Labels); err != nil {
			return nil, fmt.Errorf("scan enum type in schema %q: %w", schema, err)
		}
		if slices.Contains(enumType.Labels, "") {
			return nil, fmt.Errorf("%w: enum type %q in schema %q has the empty label, which a desired file cannot declare; rename it with ALTER TYPE ... RENAME VALUE",
				statement.ErrEnumLabel, enumType.Name, schema)
		}
		types = append(types, enumType)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read enum types in schema %q: %w", schema, err)
	}
	return types, nil
}

// RenderEnumType returns the desired file that declares enumType: one CREATE
// TYPE ... AS ENUM listing its labels in sort order. The type is named
// without its schema, which a desired file takes from where it is kept, and
// [statement.ParseDesiredFile] admits the file as that type.
func RenderEnumType(enumType EnumType) string {
	return "CREATE TYPE " + statement.QuoteIdent(enumType.Name) + " AS ENUM " + quoteLabels(enumType.Labels) + ";\n"
}
