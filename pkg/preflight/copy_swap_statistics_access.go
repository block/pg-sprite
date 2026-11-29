package preflight

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// statisticsAccess is one extended-statistics object on the target table
// and what the role the swap runs as may do to it.
type statisticsAccess struct {
	schema      string
	name        string
	tableSchema string
	owner       string
	// schemaUsage reports USAGE on the object's own schema, without which
	// the swap cannot name the object there to rename it.
	schemaUsage bool
	// schemaCreate reports CREATE on the object's own schema, which both
	// ALTER STATISTICS … RENAME and … SET SCHEMA into it need.
	schemaCreate bool
	// owns reports ownership of the object, directly or through an
	// inheriting membership, which every ALTER STATISTICS needs.
	owns bool
}

// CheckCopySwapStatisticsAccess verifies that the swap can carry every
// extended-statistics object on schema.table (search_path resolution when
// schema is empty). The swap runs as the table's owner, the role the
// engine takes on with SET ROLE, and renames each source object to its
// derived old name where it lives; for an object outside the table's
// schema it also moves the shadow's copy, which LIKE created in the
// table's schema, into the object's schema and renames it there.
// PostgreSQL lets only the object's owner rename or move it, both need
// CREATE on the schema the object ends up in, and naming the object in
// its schema needs USAGE there, unless the role is a superuser. A missing
// access would otherwise surface as a rolled-back swap after the whole
// copy.
//
// The owner's USAGE and CREATE are checked on every object's schema, the
// table's own included: the privilege ladder checks the table's schema for
// the engine role, which a direct grant satisfies while the owner holds
// nothing there. Objects are checked in name order and the first miss is
// refused, so a table with several objects the owner lacks access to is
// provisioned one refusal at a time. A missing access is a
// *PrivilegeError whose Hint names the object; nothing is written either
// way. role is the proof CheckPrivileges minted at TierCopyAndSwap, whose
// owner is the role the swap runs as.
func CheckCopySwapStatisticsAccess(ctx context.Context, pool *pgxpool.Pool, schema, table string, role PrivilegedRole) error {
	if role.Tier() != TierCopyAndSwap || role.Owner() == "" {
		return fmt.Errorf("check statistics access for %s: role proof is not a copy-and-swap proof", qualifiedName(schema, table))
	}
	objects, err := readStatisticsAccess(ctx, pool, schema, table, role.Owner())
	if err != nil {
		return err
	}
	// INV: ST-6 — every grant the swap's statistics renames and moves need
	// is verified against the live catalog before the first write.
	for _, s := range objects {
		if !s.schemaUsage {
			return statisticsSchemaRefusal(s, role.Owner(), "USAGE")
		}
		if !s.schemaCreate {
			return statisticsSchemaRefusal(s, role.Owner(), "CREATE")
		}
		if !s.owns {
			return statisticsOwnerRefusal(s, role.Owner())
		}
	}
	return nil
}

// readStatisticsAccess lists the target's extended-statistics objects in
// name order, each with the access owner holds on it.
func readStatisticsAccess(ctx context.Context, pool *pgxpool.Pool, schema, table, owner string) ([]statisticsAccess, error) {
	// INV: CO-9 — every function, operator, relation, and type is
	// pg_catalog-qualified, so a planted overload on the session's
	// search_path cannot answer a privilege probe true.
	const q = `
		SELECT sn.nspname::pg_catalog.text,
		       s.stxname::pg_catalog.text,
		       tn.nspname::pg_catalog.text,
		       r.rolname::pg_catalog.text,
		       pg_catalog.has_schema_privilege($3::pg_catalog.name, sn.oid, 'USAGE'),
		       pg_catalog.has_schema_privilege($3::pg_catalog.name, sn.oid, 'CREATE'),
		       pg_catalog.pg_has_role($3::pg_catalog.name, s.stxowner, 'USAGE')
		FROM pg_catalog.pg_statistic_ext s
		JOIN pg_catalog.pg_namespace sn ON sn.oid OPERATOR(pg_catalog.=) s.stxnamespace
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) s.stxrelid
		JOIN pg_catalog.pg_namespace tn ON tn.oid OPERATOR(pg_catalog.=) c.relnamespace
		JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) s.stxowner
		WHERE s.stxrelid OPERATOR(pg_catalog.=) pg_catalog.to_regclass(
			CASE WHEN $1 OPERATOR(pg_catalog.=) '' THEN pg_catalog.quote_ident($2)
			     ELSE pg_catalog.quote_ident($1) OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2) END)
		ORDER BY s.stxname, sn.nspname`
	rows, err := pool.Query(ctx, q, schema, table, owner)
	if err != nil {
		return nil, fmt.Errorf("read statistics access for %s: %w", qualifiedName(schema, table), err)
	}
	objects, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (statisticsAccess, error) {
		var s statisticsAccess
		err := row.Scan(&s.schema, &s.name, &s.tableSchema, &s.owner, &s.schemaUsage, &s.schemaCreate, &s.owns)
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("read statistics access for %s: %w", qualifiedName(schema, table), err)
	}
	return objects, nil
}

// statisticsSchemaRefusal is the refusal for an object on whose schema the
// swap's role lacks privilege, USAGE or CREATE. The grant targets the
// owning role, the one the swap runs as, as the index-build rung's grant
// does.
func statisticsSchemaRefusal(s statisticsAccess, owner, privilege string) *PrivilegeError {
	what := fmt.Sprintf("the swap renames statistics object %s.%s in the table's schema as the table's owner %s", s.schema, s.name, owner)
	if s.schema != s.tableSchema {
		what = fmt.Sprintf("statistics object %s.%s lives outside the table's schema %s; the swap renames it and moves the new table's copy into %s as the table's owner %s",
			s.schema, s.name, s.tableSchema, s.schema, owner)
	}
	return &PrivilegeError{
		Tier:  TierCopyAndSwap,
		Check: fmt.Sprintf("has_schema_privilege(%s, %s, '%s')", owner, s.schema, privilege),
		Grant: fmt.Sprintf("GRANT %s ON SCHEMA %s TO %s",
			privilege, pgx.Identifier{s.schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()),
		Hint: fmt.Sprintf("%s, which needs USAGE and CREATE on %s, held by the owner itself: a grant to the engine role alone does not reach the owner",
			what, s.schema),
	}
}

// statisticsOwnerRefusal is the refusal for an object the swap's role does
// not own. It is reached only once the owner holds USAGE and CREATE on the
// object's schema, which ALTER STATISTICS … OWNER TO needs of the new
// owner, so its remedy runs as printed. The remedy hands the object to the
// table's owner rather than granting the owner membership in the object's
// owner, which would hand it everything that role holds.
func statisticsOwnerRefusal(s statisticsAccess, owner string) *PrivilegeError {
	return &PrivilegeError{
		Tier:  TierCopyAndSwap,
		Check: fmt.Sprintf("pg_has_role(%s, %s, 'USAGE')", owner, s.owner),
		Grant: fmt.Sprintf("ALTER STATISTICS %s OWNER TO %s",
			pgx.Identifier{s.schema, s.name}.Sanitize(), pgx.Identifier{owner}.Sanitize()),
		Hint: fmt.Sprintf("statistics object %s.%s is owned by %s, and only its owner can rename it; the swap renames it as the table's owner %s",
			s.schema, s.name, s.owner, owner),
	}
}
