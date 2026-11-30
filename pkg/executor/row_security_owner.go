package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/preflight"
)

// ErrRowSecurityRefused means the declaration, target shape, or privileges must
// change before retrying. Wrapped causes retain the specific admission failure.
var ErrRowSecurityRefused = errors.New("row security change refused")

// ErrRowSecurityTableShape marks a refusal caused by the live table's shape,
// such as a partitioned parent or an unlogged table, rather than by the
// declaration or by privileges. It wraps the renderer's verdict, which
// schemadiff.RenderRefusal reads back.
var ErrRowSecurityTableShape = errors.New("the row security path does not support this table shape")

// ErrRowSecurityPrivileges identifies a missing grant, distinct from unsupported declarations.
var ErrRowSecurityPrivileges = errors.New("insufficient row security privileges")

// ErrRowSecurityOwnerRequired identifies a missing table-ownership privilege.
var ErrRowSecurityOwnerRequired = errors.New("connect as the table owner or a role inheriting its privileges")

// ErrRowSecurityDatabaseCreateRequired identifies the grant needed for scratch inspection.
var ErrRowSecurityDatabaseCreateRequired = errors.New("grant CREATE on the database to the execution role for scratch inspection")

func checkRowSecurityPrivileges(ctx context.Context, tx pgx.Tx, schema, table string) error {
	var owner bool
	// INV: CO-9 — every relation, function, and operator is pg_catalog-qualified.
	err := tx.QueryRow(ctx, `
		SELECT pg_catalog.pg_has_role(current_user, c.relowner, 'USAGE')
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2`,
		schema, table).Scan(&owner)
	target := pgx.Identifier{schema, table}.Sanitize()
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check row security owner for %s: %w", target, ErrTableNotFound)
	}
	if err != nil {
		return fmt.Errorf("check row security owner for %s: %w", target, err)
	}
	if !owner {
		return fmt.Errorf("row security on %s requires owner privileges: %w: %w: %w", target, ErrRowSecurityRefused, ErrRowSecurityPrivileges, ErrRowSecurityOwnerRequired)
	}
	return checkScratchPrivilege(ctx, tx, schema, target)
}

// checkScratchPrivilege refuses before any DDL when the session cannot build
// the scratch schema the row security is inspected in: it needs USAGE on the
// target schema, then CREATE on the database (preflight.CheckPlanPrivileges).
// The refusal carries the *preflight.PrivilegeError naming the grant, beside
// the row security sentinels callers already match, and only the database
// grant carries ErrRowSecurityDatabaseCreateRequired.
func checkScratchPrivilege(ctx context.Context, tx pgx.Tx, schema, target string) error {
	err := preflight.CheckPlanPrivileges(ctx, tx, schema)
	if err == nil {
		return nil
	}
	privErr, ok := errors.AsType[*preflight.PrivilegeError](err)
	if !ok {
		return fmt.Errorf("check row security scratch access for %s: %w", target, err)
	}
	if privErr.Tier == preflight.TierPlan {
		return fmt.Errorf("row security on %s requires CREATE on the database for scratch inspection: %w: %w: %w: %w",
			target, ErrRowSecurityRefused, ErrRowSecurityPrivileges, ErrRowSecurityDatabaseCreateRequired, privErr)
	}
	return fmt.Errorf("row security on %s requires USAGE on its schema: %w: %w: %w",
		target, ErrRowSecurityRefused, ErrRowSecurityPrivileges, privErr)
}
