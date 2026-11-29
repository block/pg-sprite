package preflight

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// checkCopySwapOwnerSchema verifies that the table's owner, the role every
// writing step of the route runs SET LOCAL ROLE to, holds USAGE and CREATE
// on the table's schema: the shadow build's CREATE TABLE ... (LIKE ...)
// runs as the owner, resolves the source through the schema, and creates
// the shadow in it. The privilege ladder proves the engine role's access to
// the schema, which the owner's need not match — a CREATE granted to the
// engine role directly is not the owner's. A missing privilege is a
// *PrivilegeError naming the owner and the grant that satisfies it; an
// owner or schema the catalog no longer has is an error, fail-closed.
func checkCopySwapOwnerSchema(ctx context.Context, pool *pgxpool.Pool, shape CopySwapShape) error {
	// INV: CO-9 — pg_catalog-qualified like every privilege probe.
	const q = `
		SELECT pg_catalog.has_schema_privilege(r.oid, n.oid, 'USAGE'),
		       pg_catalog.has_schema_privilege(r.oid, n.oid, 'CREATE')
		FROM pg_catalog.pg_roles r, pg_catalog.pg_namespace n
		WHERE r.rolname OPERATOR(pg_catalog.=) $1
		  AND n.nspname OPERATOR(pg_catalog.=) $2`
	owner, schema := shape.OwnerRole(), shape.Schema()
	var usage, create bool
	err := pool.QueryRow(ctx, q, owner, schema).Scan(&usage, &create)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check owner %s's access to schema %s: the owner or the schema of %s no longer exists",
			owner, schema, qualifiedName(schema, shape.Table()))
	}
	if err != nil {
		return fmt.Errorf("check owner %s's access to schema %s: %w", owner, schema, err)
	}
	// INV: ST-6 — the owner's schema access is proven before the first
	// write, so a shadow build the owner cannot run is refused here rather
	// than failing with permission denied after the preflight passed.
	if refusal := ownerSchemaRefusal(owner, schema, usage, create); refusal != nil {
		return refusal
	}
	return nil
}

// ownerSchemaRefusal is the refusal for an owner missing USAGE, CREATE, or
// both on the schema, granting exactly the privileges it lacks, or nil
// when it holds both.
func ownerSchemaRefusal(owner, schema string, usage, create bool) *PrivilegeError {
	var missing, checks []string
	if !usage {
		missing = append(missing, "USAGE")
		checks = append(checks, fmt.Sprintf("has_schema_privilege(%s, %s, 'USAGE')", owner, schema))
	}
	if !create {
		missing = append(missing, "CREATE")
		checks = append(checks, fmt.Sprintf("has_schema_privilege(%s, %s, 'CREATE')", owner, schema))
	}
	if len(missing) == 0 {
		return nil
	}
	return &PrivilegeError{
		Tier:  TierCopyAndSwap,
		Owner: owner,
		Check: strings.Join(checks, " AND "),
		Grant: fmt.Sprintf("GRANT %s ON SCHEMA %s TO %s",
			strings.Join(missing, ", "), pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()),
		Hint: "copy-and-swap builds the shadow table as the table's owner, so the owner needs the access itself; a grant to the engine role does not cover it",
	}
}
