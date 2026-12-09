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

// ErrSequenceCreateMismatch means a CREATE SEQUENCE did not create, in its
// own transaction, the sequence the engine proved absent with the parameters
// the statement declares, owned by the role the creation proof names. The
// attempt rolled back, so nothing was created.
var ErrSequenceCreateMismatch = errors.New("the CREATE SEQUENCE did not create the sequence the engine checked")

// ExecuteSequenceCreate runs a CREATE SEQUENCE as bounded attempts under
// transaction-local budgets, retrying only lock_timeout failures, bounded by
// retry. A new sequence is used by nothing yet, so the statement waits on no
// session that reads or writes data.
//
// It accepts only an AbsentTarget and a CreationRole minted for the same
// schema, and a statement that names the proof's relation, unqualified or
// qualified by the proof's schema. Each attempt pins its search_path to that
// schema alone, so an unqualified name lands there and nowhere else, and
// runs under the proof's owner when it names one. Before the commit the
// attempt confirms that this transaction created exactly that sequence in
// that schema, with the statement's parameters, owned by the expected role,
// and rolls back with ErrSequenceCreateMismatch otherwise (ST-7, ST-9).
//
// A name another session took after the proof was minted is the server's
// duplicate_table, returned as ErrCreateCollision: nothing was created, and
// a fresh plan sees the relation that now holds the name.
func ExecuteSequenceCreate(ctx context.Context, pool *pgxpool.Pool, at preflight.AbsentTarget, cr preflight.CreationRole, st statement.Statement, b Budget, retry RetryPolicy) error {
	if err := b.validate(); err != nil {
		return err
	}
	if err := retry.validate(); err != nil {
		return err
	}
	if st.Kind() != statement.KindCreateSequence {
		return fmt.Errorf("%w: ExecuteSequenceCreate runs CREATE SEQUENCE, got %s", ErrInvariantViolation, st.Kind())
	}
	// INV: ST-7 — the proofs are re-verified at the point of use: only
	// CheckTableAbsent mints an AbsentTarget with a name, and only
	// CheckCreatePrivileges mints a CreationRole with a schema.
	if at.Schema() == "" || at.Table() == "" {
		return fmt.Errorf("%w: ST-7: relation absence proof carries no verified target", ErrInvariantViolation)
	}
	if cr.Schema() != at.Schema() {
		return fmt.Errorf("%w: ST-7: creation privileges were verified in %q but relation absence in %q",
			ErrInvariantViolation, cr.Schema(), at.Schema())
	}
	ref := st.Sequence()
	if ref.Name != at.Table() || (ref.Schema != "" && ref.Schema != at.Schema()) {
		return fmt.Errorf("%w: ST-7: the statement creates %s, but absence was verified for %s",
			ErrInvariantViolation, tableNameText(ref), pgx.Identifier{at.Schema(), at.Table()}.Sanitize())
	}
	owner := ""
	if cr.SetsRole() {
		owner = cr.Owner()
	}
	err := executeWithLockRetry(ctx, retry, func(ctx context.Context) error {
		after := func(ctx context.Context, tx pgx.Tx) error {
			return confirmSequenceCreated(ctx, tx, at, st.CreatedSequence(), cr.Owner())
		}
		return executeBoundedAttemptAs(ctx, pool, st, b, []string{at.Schema()}, owner, nil, after)
	}, sleepContext)
	return asCreateCollision(err)
}

// confirmSequenceCreated runs after the CREATE SEQUENCE, in its transaction,
// and refuses unless this transaction created the sequence
// at.Schema().at.Table() with exactly params, owned by owner. A row the
// transaction wrote carries its transaction ID as xmin; pg_current_xact_id
// adds the epoch above the 32-bit ID that xmin stores, so the comparison
// drops it.
//
// INV: CO-9 — every function, operator, relation, and type is
// pg_catalog-qualified, so a planted overload on the search_path cannot
// change which rows the check reads.
func confirmSequenceCreated(ctx context.Context, tx pgx.Tx, at preflight.AbsentTarget, params statement.SequenceParams, owner string) error {
	const q = `
		SELECT c.relkind OPERATOR(pg_catalog.=) 'S',
		       c.xmin::pg_catalog.text::pg_catalog.int8 OPERATOR(pg_catalog.=)
		           (pg_catalog.pg_current_xact_id()::pg_catalog.text::pg_catalog.int8 OPERATOR(pg_catalog.%) 4294967296),
		       pg_catalog.pg_get_userbyid(c.relowner)::pg_catalog.text,
		       pg_catalog.format_type(s.seqtypid, NULL),
		       s.seqstart, s.seqmin, s.seqmax, s.seqincrement, s.seqcache, s.seqcycle
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		JOIN pg_catalog.pg_sequence s ON s.seqrelid OPERATOR(pg_catalog.=) c.oid
		WHERE n.nspname OPERATOR(pg_catalog.=) $1
		  AND c.relname OPERATOR(pg_catalog.=) $2`
	qualified := pgx.Identifier{at.Schema(), at.Table()}.Sanitize()
	var isSequence, created bool
	var actualOwner string
	var actual statement.SequenceParams
	err := tx.QueryRow(ctx, q, at.Schema(), at.Table()).Scan(&isSequence, &created, &actualOwner,
		&actual.DataType, &actual.Start, &actual.Min, &actual.Max, &actual.Increment, &actual.Cache, &actual.Cycle)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: no sequence %s exists after the statement; nothing was created", ErrSequenceCreateMismatch, qualified)
	}
	if err != nil {
		return fmt.Errorf("confirm the CREATE SEQUENCE created sequence %s: %w", qualified, err)
	}
	switch {
	case !created:
		return fmt.Errorf("%w: %s was not created by this statement; nothing was created", ErrSequenceCreateMismatch, qualified)
	case !isSequence:
		return fmt.Errorf("%w: %s is not a sequence; nothing was created", ErrSequenceCreateMismatch, qualified)
	case actual != params:
		return fmt.Errorf("%w: %s holds %+v, and the statement declares %+v; nothing was created",
			ErrSequenceCreateMismatch, qualified, actual, params)
	case owner != "" && actualOwner != owner:
		// INV: ST-9 — a sequence created under a named owner must be born
		// owned by it; a mismatch fails closed and is never repaired.
		return fmt.Errorf("%w: %s is owned by %q, not %q; nothing was created",
			ErrSequenceCreateMismatch, qualified, actualOwner, owner)
	}
	return nil
}

// tableNameText renders a relation name as the statement spelled it.
func tableNameText(ref statement.TableName) string {
	if ref.Schema == "" {
		return pgx.Identifier{ref.Name}.Sanitize()
	}
	return pgx.Identifier{ref.Schema, ref.Name}.Sanitize()
}
