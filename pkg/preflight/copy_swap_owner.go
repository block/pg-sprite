package preflight

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ownerBuildHint and ownerDropHint explain an owner schema refusal: the
// first for a run that builds the shadow, the second for a door that only
// drops relations in the schema as the owner.
const (
	ownerBuildHint = "copy-and-swap builds the shadow table as the table's owner, so the owner needs the access itself; a grant to the engine role does not cover it"
	ownerDropHint  = "copy-and-swap drops the shadow table, or the retained source of a committed swap, as the table's owner, so the owner needs USAGE on the schema itself; a grant to the engine role does not cover it"
)

// CheckCopySwapOwnerUsage verifies that owner, the owner of schema.table,
// holds USAGE on schema, and nothing more: what a discard of a stopped run
// needs, since it drops the shadow as the owner and creates nothing
// (package schemachange's Runner.Discard calls it with the table's shape
// proof, and Runner.DiscardGone with the owner and schema a dropped
// table's checkpoint row records, before either drops a shadow). The
// arguments are names, not a proof, because a dropped table has no shape
// to prove; an empty one is an error wrapping ErrCopySwapProofMismatch.
// DROP TABLE names the shadow through its schema, which needs USAGE there
// even for the relation's owner. A missing USAGE is a *PrivilegeError
// naming the owner and the grant that satisfies it, as
// CheckCopySwapEnvironment's owner refusal is; an owner or schema the
// catalog no longer has is an error naming which one, fail-closed. The
// read is pg_catalog-qualified, so it does not depend on the pool's
// search_path, and it writes nothing.
func CheckCopySwapOwnerUsage(ctx context.Context, pool *pgxpool.Pool, owner, schema, table string) error {
	if owner == "" || schema == "" || table == "" {
		return fmt.Errorf("%w: the owner, schema, and table to check must all be named", ErrCopySwapProofMismatch)
	}
	return checkCopySwapOwnerSchema(ctx, pool, owner, schema, table, false)
}

// checkCopySwapOwnerSchema verifies that the table's owner, the role the
// shadow build, the cutover, and the drops of the shadow and the retained
// source run SET LOCAL ROLE to, holds USAGE on the table's schema, and
// CREATE there too when needCreate is set. Every one of those steps names
// a relation through the schema, which needs USAGE; the shadow build's
// CREATE TABLE ... (LIKE ...) also creates the shadow in it, which needs
// CREATE. The privilege ladder proves the engine role's access to the
// schema, which the owner's need not match — a CREATE granted to the
// engine role directly is not the owner's. A privilege held through a
// role the owner inherits, or through PUBLIC, counts, as it does for the
// server. A missing privilege is a *PrivilegeError naming the owner and
// the grant that satisfies it; an owner or schema the catalog no longer
// has is an error naming which one, fail-closed.
func checkCopySwapOwnerSchema(ctx context.Context, pool *pgxpool.Pool, owner, schema, table string, needCreate bool) error {
	// INV: CO-9 — pg_catalog-qualified like every privilege probe.
	const q = `
		SELECT pg_catalog.has_schema_privilege(r.oid, n.oid, 'USAGE'),
		       pg_catalog.has_schema_privilege(r.oid, n.oid, 'CREATE')
		FROM pg_catalog.pg_roles r, pg_catalog.pg_namespace n
		WHERE r.rolname OPERATOR(pg_catalog.=) $1
		  AND n.nspname OPERATOR(pg_catalog.=) $2`
	var usage, create bool
	err := pool.QueryRow(ctx, q, owner, schema).Scan(&usage, &create)
	if errors.Is(err, pgx.ErrNoRows) {
		return ownerOrSchemaGone(ctx, pool, owner, schema, table)
	}
	if err != nil {
		return fmt.Errorf("check owner %s's access to schema %s: %w", owner, schema, err)
	}
	// INV: ST-6 — the owner's schema access is proven before the first
	// write, so a shadow build or drop the owner cannot run is refused here
	// rather than failing with permission denied after the preflight
	// passed.
	hint := ownerBuildHint
	if !needCreate {
		// A door that creates nothing is judged on USAGE alone.
		create = true
		hint = ownerDropHint
	}
	if refusal := ownerSchemaRefusal(owner, schema, usage, create, hint); refusal != nil {
		return refusal
	}
	return nil
}

// ownerOrSchemaGone is the error for an owner or schema the catalog no
// longer has, naming which is gone: a dropped role and a dropped schema
// have different remedies.
func ownerOrSchemaGone(ctx context.Context, pool *pgxpool.Pool, owner, schema, table string) error {
	// INV: CO-9 — pg_catalog-qualified like every privilege probe.
	const q = `
		SELECT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname OPERATOR(pg_catalog.=) $1),
		       EXISTS (SELECT FROM pg_catalog.pg_namespace WHERE nspname OPERATOR(pg_catalog.=) $2)`
	var ownerExists, schemaExists bool
	if err := pool.QueryRow(ctx, q, owner, schema).Scan(&ownerExists, &schemaExists); err != nil {
		return fmt.Errorf("check owner %s's access to schema %s: %w", owner, schema, err)
	}
	return ownerOrSchemaGoneError(owner, schema, table, ownerExists, schemaExists)
}

// ownerOrSchemaGoneError words the error for ownerOrSchemaGone from what
// the catalog still has.
func ownerOrSchemaGoneError(owner, schema, table string, ownerExists, schemaExists bool) error {
	prefix := fmt.Sprintf("check owner %s's access to schema %s", owner, schema)
	switch {
	case !ownerExists && !schemaExists:
		return fmt.Errorf("%s: neither the owner role nor the schema of %s exists any longer", prefix, qualifiedName(schema, table))
	case !ownerExists:
		return fmt.Errorf("%s: the owner role of %s no longer exists", prefix, qualifiedName(schema, table))
	case !schemaExists:
		return fmt.Errorf("%s: the schema of %s no longer exists", prefix, qualifiedName(schema, table))
	default:
		// Both exist now, so one was dropped and created again between the
		// two reads; the check runs again with the next run.
		return fmt.Errorf("%s: the owner or the schema of %s changed while it was checked", prefix, qualifiedName(schema, table))
	}
}

// ownerSchemaRefusal is the refusal for an owner missing USAGE, CREATE, or
// both on the schema, granting exactly the privileges it lacks and
// explaining why with hint, or nil when it holds both. A caller that does
// not need CREATE passes create true.
func ownerSchemaRefusal(owner, schema string, usage, create bool, hint string) *PrivilegeError {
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
		Hint: hint,
	}
}
