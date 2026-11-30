package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrEnumTypeCreateMismatch means a CREATE TYPE ... AS ENUM did not create,
// in its own transaction, the enum type the engine proved absent with the
// labels the statement declares, owned by the role the creation proof
// names. The attempt rolled back, so nothing was created.
var ErrEnumTypeCreateMismatch = errors.New("the CREATE TYPE did not create the enum type the engine checked")

// ExecuteEnumTypeCreate runs a CREATE TYPE ... AS ENUM as bounded attempts
// under transaction-local budgets, retrying only lock_timeout failures,
// bounded by retry. A new type is used by no table yet, so the statement
// waits on no session that reads or writes data.
//
// It accepts only an AbsentType and a CreationRole minted for the same
// schema, and a statement that names the proof's type, unqualified or
// qualified by the proof's schema. Each attempt pins its search_path to that
// schema alone, so an unqualified name lands there and nowhere else, and
// runs under the proof's owner when it names one. Before the commit the
// attempt confirms that this transaction created exactly that type in that
// schema, as an enum with the statement's labels in declared order, owned by
// the expected role, and rolls back with ErrEnumTypeCreateMismatch
// otherwise (ST-7, ST-9).
//
// A name another session took after the proof was minted is the server's
// duplicate_object, returned as ErrCreateCollision: nothing was created, and
// a fresh plan sees the type that now holds the name.
func ExecuteEnumTypeCreate(ctx context.Context, pool *pgxpool.Pool, at preflight.AbsentType, cr preflight.CreationRole, st statement.Statement, b Budget, retry RetryPolicy) error {
	if err := b.validate(); err != nil {
		return err
	}
	if err := retry.validate(); err != nil {
		return err
	}
	if st.Kind() != statement.KindCreateEnumType {
		return fmt.Errorf("%w: ExecuteEnumTypeCreate runs CREATE TYPE ... AS ENUM, got %s", ErrInvariantViolation, st.Kind())
	}
	// INV: ST-7 — the proofs are re-verified at the point of use: only
	// CheckTypeAbsent mints an AbsentType with a name, and only
	// CheckCreatePrivileges mints a CreationRole with a schema.
	if at.Schema() == "" || at.Name() == "" {
		return fmt.Errorf("%w: ST-7: type absence proof carries no verified target", ErrInvariantViolation)
	}
	if cr.Schema() != at.Schema() {
		return fmt.Errorf("%w: ST-7: creation privileges were verified in %q but type absence in %q",
			ErrInvariantViolation, cr.Schema(), at.Schema())
	}
	ref := st.EnumType()
	if ref.Name != at.Name() || (ref.Schema != "" && ref.Schema != at.Schema()) {
		return fmt.Errorf("%w: ST-7: the statement creates %s, but absence was verified for %s.%s",
			ErrInvariantViolation, typeNameText(ref), at.Schema(), at.Name())
	}
	owner := ""
	if cr.SetsRole() {
		owner = cr.Owner()
	}
	err := executeWithLockRetry(ctx, retry, func(ctx context.Context) error {
		after := func(ctx context.Context, tx pgx.Tx) error {
			return confirmEnumTypeCreated(ctx, tx, at, st.CreatedEnumLabels(), cr.Owner())
		}
		return executeBoundedAttemptAs(ctx, pool, st, b, []string{at.Schema()}, owner, nil, after)
	}, sleepContext)
	return asCreateCollision(err)
}

// confirmEnumTypeCreated runs after the CREATE TYPE, in its transaction, and
// refuses unless this transaction created the enum type at.Schema().at.Name()
// with exactly labels, in order, owned by owner. A row the transaction wrote
// carries its transaction ID as xmin; pg_current_xact_id adds the epoch
// above the 32-bit ID that xmin stores, so the comparison drops it.
//
// INV: CO-9 — every function, operator, relation, and type is
// pg_catalog-qualified, so a planted overload on the search_path cannot
// change which rows the check reads.
func confirmEnumTypeCreated(ctx context.Context, tx pgx.Tx, at preflight.AbsentType, labels []string, owner string) error {
	const q = `
		SELECT t.typtype OPERATOR(pg_catalog.=) 'e',
		       t.xmin::pg_catalog.text::pg_catalog.int8 OPERATOR(pg_catalog.=)
		           (pg_catalog.pg_current_xact_id()::pg_catalog.text::pg_catalog.int8 OPERATOR(pg_catalog.%) 4294967296),
		       pg_catalog.pg_get_userbyid(t.typowner)::pg_catalog.text,
		       COALESCE(
		           (SELECT pg_catalog.array_agg(e.enumlabel::pg_catalog.text ORDER BY e.enumsortorder)
		            FROM pg_catalog.pg_enum e
		            WHERE e.enumtypid OPERATOR(pg_catalog.=) t.oid),
		           '{}'::pg_catalog.text[])
		FROM pg_catalog.pg_type t
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) t.typnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1
		  AND t.typname OPERATOR(pg_catalog.=) $2`
	qualified := pgx.Identifier{at.Schema(), at.Name()}.Sanitize()
	var isEnum, created bool
	var actualOwner string
	var actualLabels []string
	err := tx.QueryRow(ctx, q, at.Schema(), at.Name()).Scan(&isEnum, &created, &actualOwner, &actualLabels)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: no type %s exists after the statement; nothing was created", ErrEnumTypeCreateMismatch, qualified)
	}
	if err != nil {
		return fmt.Errorf("confirm the CREATE TYPE created enum type %s: %w", qualified, err)
	}
	switch {
	case !created:
		return fmt.Errorf("%w: %s was not created by this statement; nothing was created", ErrEnumTypeCreateMismatch, qualified)
	case !isEnum:
		return fmt.Errorf("%w: %s is not an enum type; nothing was created", ErrEnumTypeCreateMismatch, qualified)
	case !slices.Equal(actualLabels, labels):
		return fmt.Errorf("%w: %s has labels %q, and the statement declares %q; nothing was created",
			ErrEnumTypeCreateMismatch, qualified, actualLabels, labels)
	case owner != "" && actualOwner != owner:
		// INV: ST-9 — a type created under a named owner must be born
		// owned by it; a mismatch fails closed and is never repaired.
		return fmt.Errorf("%w: %s is owned by %q, not %q; nothing was created",
			ErrEnumTypeCreateMismatch, qualified, actualOwner, owner)
	}
	return nil
}

// typeNameText renders a type name as the statement spelled it.
func typeNameText(ref statement.TypeName) string {
	if ref.Schema == "" {
		return pgx.Identifier{ref.Name}.Sanitize()
	}
	return pgx.Identifier{ref.Schema, ref.Name}.Sanitize()
}
