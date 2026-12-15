package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrExtensionCreateMismatch means a CREATE EXTENSION did not install, in its
// own transaction, the extension the engine proved absent: in the schema the
// proof names, at the version the statement declares, and owned by the
// named create owner when there is one. The attempt rolled back, so nothing
// was installed.
var ErrExtensionCreateMismatch = errors.New("the CREATE EXTENSION did not install the extension the engine checked")

// ExecuteExtensionCreate runs a plain CREATE EXTENSION as bounded attempts
// under transaction-local budgets, retrying only lock_timeout failures,
// bounded by retry. A new extension's objects are used by nothing yet, so
// the statement waits on no session that reads or writes a table.
//
// It accepts only an AbsentExtension and a statement that installs the
// proof's extension, naming the proof's schema or none. Each attempt pins
// its search_path to that schema alone, so an extension the statement places
// in no schema lands there, and runs under owner when owner is not empty.
// Before the commit the attempt confirms that this transaction installed
// exactly that extension in that schema, at the declared version when the
// statement declares one, and owned by owner when owner is not empty, and
// rolls back with ErrExtensionCreateMismatch otherwise (ST-7, ST-9). With no
// named owner the extension's owner is the server's choice, such as a
// platform role that owns every extension it installs, and is not asserted.
//
// An extension another session installed after the proof was minted is the
// server's duplicate_object, returned as ErrCreateCollision: nothing was
// installed. A role the server does not let create the extension is the
// server's insufficient_privilege error, returned as is.
func ExecuteExtensionCreate(ctx context.Context, pool *pgxpool.Pool, ae preflight.AbsentExtension, owner string, st statement.Statement, b Budget, retry RetryPolicy) error {
	if err := b.validate(); err != nil {
		return err
	}
	if err := retry.validate(); err != nil {
		return err
	}
	if st.Kind() != statement.KindCreateExtension {
		return fmt.Errorf("%w: ExecuteExtensionCreate runs CREATE EXTENSION, got %s", ErrInvariantViolation, st.Kind())
	}
	// INV: ST-7 — the proof is re-verified at the point of use: only
	// CheckExtensionAbsent mints an AbsentExtension with a name.
	if ae.Schema() == "" || ae.Name() == "" {
		return fmt.Errorf("%w: ST-7: extension absence proof carries no verified target", ErrInvariantViolation)
	}
	spec := st.Extension()
	if spec.Name != ae.Name() || (spec.Schema != "" && spec.Schema != ae.Schema()) {
		return fmt.Errorf("%w: ST-7: the statement installs extension %s in schema %q, but absence was verified for %s in %s",
			ErrInvariantViolation, pgx.Identifier{spec.Name}.Sanitize(), spec.Schema,
			pgx.Identifier{ae.Name()}.Sanitize(), pgx.Identifier{ae.Schema()}.Sanitize())
	}
	err := executeWithLockRetry(ctx, retry, func(ctx context.Context) error {
		after := func(ctx context.Context, tx pgx.Tx) error {
			return confirmExtensionCreated(ctx, tx, ae, spec.Version, owner)
		}
		return executeBoundedAttemptAs(ctx, pool, st, b, []string{ae.Schema()}, owner, nil, after)
	}, sleepContext)
	return asCreateCollision(err)
}

// confirmExtensionCreated runs after the CREATE EXTENSION, in its
// transaction, and refuses unless this transaction installed extension
// ae.Name() in ae.Schema(), at version when version is not empty, owned by
// owner when owner is not empty. A row the transaction wrote carries its
// transaction ID as xmin; pg_current_xact_id adds the epoch above the
// 32-bit ID that xmin stores, so the comparison drops it.
//
// INV: CO-9 — every function, operator, relation, and type is
// pg_catalog-qualified, so a planted overload on the search_path cannot
// change which rows the check reads.
func confirmExtensionCreated(ctx context.Context, tx pgx.Tx, ae preflight.AbsentExtension, version, owner string) error {
	const q = `
		SELECT e.xmin::pg_catalog.text::pg_catalog.int8 OPERATOR(pg_catalog.=)
		           (pg_catalog.pg_current_xact_id()::pg_catalog.text::pg_catalog.int8 OPERATOR(pg_catalog.%) 4294967296),
		       n.nspname::pg_catalog.text,
		       e.extversion,
		       pg_catalog.pg_get_userbyid(e.extowner)::pg_catalog.text
		FROM pg_catalog.pg_extension e
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) e.extnamespace
		WHERE e.extname OPERATOR(pg_catalog.=) $1`
	quoted := pgx.Identifier{ae.Name()}.Sanitize()
	var created bool
	var schema, actualVersion, actualOwner string
	err := tx.QueryRow(ctx, q, ae.Name()).Scan(&created, &schema, &actualVersion, &actualOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: no extension %s is installed after the statement; nothing was installed", ErrExtensionCreateMismatch, quoted)
	}
	if err != nil {
		return fmt.Errorf("confirm the CREATE EXTENSION installed extension %s: %w", quoted, err)
	}
	switch {
	case !created:
		return fmt.Errorf("%w: %s was not installed by this statement; nothing was installed", ErrExtensionCreateMismatch, quoted)
	case schema != ae.Schema():
		return fmt.Errorf("%w: %s was installed in schema %s, not %s; nothing was installed",
			ErrExtensionCreateMismatch, quoted, pgx.Identifier{schema}.Sanitize(), pgx.Identifier{ae.Schema()}.Sanitize())
	case version != "" && actualVersion != version:
		return fmt.Errorf("%w: %s was installed at version %s, and the statement declares %s; nothing was installed",
			ErrExtensionCreateMismatch, quoted, actualVersion, version)
	case owner != "" && actualOwner != owner:
		// INV: ST-9 — an extension created under a named owner must be born
		// owned by it; a mismatch fails closed and is never repaired.
		return fmt.Errorf("%w: %s is owned by %q, not %q; nothing was installed",
			ErrExtensionCreateMismatch, quoted, actualOwner, owner)
	}
	return nil
}
