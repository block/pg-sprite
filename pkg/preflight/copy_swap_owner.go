package preflight

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ownerBuildHint, ownerFinishHint, and ownerDiscardHint explain an owner
// schema refusal, naming the step the owner runs: a run that builds the
// shadow, a run that finishes a committed swap, and a discard.
const (
	ownerBuildHint   = "copy-and-swap builds the shadow table as the table's owner, so the owner needs the access itself; a grant to the engine role does not cover it"
	ownerFinishHint  = "finishing the committed swap needs the table's owner to hold USAGE on the schema itself, since a run that does not keep the retained old table drops it as the owner; a grant to the engine role does not cover it"
	ownerDiscardHint = "the discard drops the shadow table as its owner, so the owner needs USAGE on the schema itself; a grant to the engine role does not cover it"
)

// CheckCopySwapOwnerUsage verifies that the table's owner holds USAGE on
// the table's schema, and nothing more: what a discard of a stopped run
// needs, since it drops the shadow as the owner and creates nothing
// (package schemachange's Runner.Discard calls it before it drops one).
// DROP TABLE names the shadow through its schema, which needs USAGE there
// even for the relation's owner. A missing USAGE is a *PrivilegeError
// naming the owner and the grant that satisfies it, as
// CheckCopySwapEnvironment's owner refusal is; an owner or schema the
// catalog no longer has is an error naming which one, fail-closed. The
// read is pg_catalog-qualified, so it does not depend on the pool's
// search_path, and it writes nothing.
func CheckCopySwapOwnerUsage(ctx context.Context, pool *pgxpool.Pool, shape CopySwapShape) error {
	if shape.zero() {
		return fmt.Errorf("%w: zero copy-and-swap shape", ErrCopySwapProofMismatch)
	}
	return checkOwnerSchema(ctx, pool, shape.OwnerRole(), shape.Schema(), shape.Table(), false, ownerDiscardHint)
}

// CheckShadowOwnerUsage verifies that owner, the role a checkpoint row
// records as the shadow's owner, holds USAGE on schema: what a discard of a
// run on a table since dropped needs before it drops the shadow as that
// role (package schemachange's Runner.DiscardGone calls it), since no table
// stands to prove an owner from. table is the dropped table's name, which
// errors name. Refusals and errors are CheckCopySwapOwnerUsage's.
func CheckShadowOwnerUsage(ctx context.Context, pool *pgxpool.Pool, owner, schema, table string) error {
	return checkOwnerSchema(ctx, pool, owner, schema, table, false, ownerDiscardHint)
}

// checkOwnerSchema verifies that owner, the role the shadow build, the
// cutover, and the drops of the shadow and the retained source run SET
// LOCAL ROLE to, holds USAGE on schema, and CREATE there too when
// needCreate is set; hint says which step needs it. Every one of those steps names
// a relation through the schema, which needs USAGE; the shadow build's
// CREATE TABLE ... (LIKE ...) also creates the shadow in it, which needs
// CREATE. The privilege ladder proves the engine role's access to the
// schema, which the owner's need not match — a CREATE granted to the
// engine role directly is not the owner's. A privilege held through a
// role the owner inherits, or through PUBLIC, counts, as it does for the
// server. A missing privilege is a *PrivilegeError naming the owner and
// the grant that satisfies it; an owner or schema the catalog no longer
// has is an error naming which one, fail-closed.
func checkOwnerSchema(ctx context.Context, pool *pgxpool.Pool, owner, schema, table string, needCreate bool, hint string) error {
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
	// A door that creates nothing is judged on USAGE alone.
	createOK := create || !needCreate
	if refusal := ownerSchemaRefusal(owner, schema, usage, createOK, hint); refusal != nil {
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
// explaining why with hint, or nil when it holds both. createOK is true
// when the owner holds CREATE or the caller does not need it.
func ownerSchemaRefusal(owner, schema string, usage, createOK bool, hint string) *PrivilegeError {
	var missing, checks []string
	if !usage {
		missing = append(missing, "USAGE")
		checks = append(checks, fmt.Sprintf("has_schema_privilege(%s, %s, 'USAGE')", owner, schema))
	}
	if !createOK {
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
