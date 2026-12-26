package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
)

const (
	// FormatVersion is the row format Save writes and Load accepts. A row
	// carrying another value was written by an engine whose columns mean
	// something else, and is incompatible whatever its fingerprints say.
	// In this format a run that has built its shadow carries the shadow's
	// proof in the row, and the model fingerprints digest the table's
	// storage parameters and its columns' sequence declarations, compression
	// methods, and storage modes. What the fingerprints digest is part of
	// the format: a row whose fingerprints were computed another way would
	// otherwise surface as a fingerprint mismatch, blaming the run, rather
	// than as a row an older engine wrote.
	FormatVersion int32 = 4
	// SchemaName is the engine-owned schema the checkpoint table lives in.
	// It is the engine's, not the target's, so one table holds every
	// target's row (D3) and no target schema is written to. It is the same
	// schema the shape check treats as the engine's own.
	SchemaName = preflight.EngineSchema
	// TableName is the checkpoint table.
	TableName = "pgsprite_checkpoint"
	// DefaultLoadAttempts bounds how many times Load reads through a
	// transient error before it gives up.
	DefaultLoadAttempts = 5
	// DefaultLoadBackoff is the first wait between Load's attempts; later
	// waits grow linearly.
	DefaultLoadBackoff = 200 * time.Millisecond
)

// SleepFunc waits for d or until ctx is done, returning ctx's error in the
// latter case. Tests inject one that records instead of waiting.
type SleepFunc func(ctx context.Context, d time.Duration) error

// Options bounds the store. Zero values take the defaults: the wall clock,
// DefaultLoadAttempts, DefaultLoadBackoff, and a sleep that waits.
type Options struct {
	// Clock stamps UpdatedAt on every Save.
	Clock progress.Clock
	// LoadAttempts bounds how many reads Load makes through transient
	// errors (ST-2).
	LoadAttempts int
	// LoadBackoff is the wait after the first failed read; the n-th wait is
	// n times it.
	LoadBackoff time.Duration
	// Sleep performs the waits between Load's attempts.
	Sleep SleepFunc
}

func (o Options) withDefaults() Options {
	if o.Clock == nil {
		o.Clock = progress.WallClock{}
	}
	if o.LoadAttempts == 0 {
		o.LoadAttempts = DefaultLoadAttempts
	}
	if o.LoadBackoff == 0 {
		o.LoadBackoff = DefaultLoadBackoff
	}
	if o.Sleep == nil {
		o.Sleep = sleep
	}
	return o
}

// validate runs after withDefaults, so every field is set.
func (o Options) validate() error {
	if o.LoadAttempts < 1 {
		return fmt.Errorf("%w: load attempts %d is below one", ErrInvalidOptions, o.LoadAttempts)
	}
	if o.LoadBackoff < 0 {
		return fmt.Errorf("%w: load backoff %s is negative", ErrInvalidOptions, o.LoadBackoff)
	}
	return nil
}

// sleep is the default SleepFunc.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Store persists one Checkpoint per target in the target database (D3). Its
// statements are bounded by the pool's session lock_timeout and
// statement_timeout, which a pkg/dbconn pool sets.
type Store struct {
	pool *pgxpool.Pool
	opts Options
}

// NewStore prepares a store over pool. It refuses options that cannot bound
// a read. Any pool is accepted: the catalog reads Ensure makes, and the
// row statements of Load, Inspect, Save, and Delete, resolve their casts
// and comparisons to pg_catalog whatever the pool's search_path. Save and
// Delete first confirm the table lock through dbconn, whose comparisons
// resolve through the path, so a lookalike = on it makes them refuse
// rather than write. The session timeouts, the session-affinity proof, and
// the removal of a pg_catalog entry listed after a user schema are what
// dbconn.NewPool adds; a pool built another way supplies its own timeouts.
func NewStore(pool *pgxpool.Pool, opts Options) (*Store, error) {
	if pool == nil {
		return nil, fmt.Errorf("%w: pool is nil", ErrInvalidOptions)
	}
	opts = opts.withDefaults()
	if err := opts.validate(); err != nil {
		return nil, err
	}
	return &Store{pool: pool, opts: opts}, nil
}

// saveSQL is the one statement Save runs: insert the row, or update the
// existing row for the same target — but only when that row carries this
// run's format version and fingerprints. A row that carries another's is
// left untouched and the statement reports zero rows, which Save turns
// into IncompatibleError (ST-1, ST-2). The existing row must also stand in
// a phase this engine knows ($15 lists them): a row a newer engine of the
// same format left in a phase this one has no name for is left untouched
// the same way, and Save reports it on MismatchPhase.
//
// The shadow proof is write-once: a Save that carries none keeps the
// row's (COALESCE), and a Save that carries a proof other than the row's
// is refused by the guard like a foreign row, so a proof already written
// is never cleared or replaced by a later Save (ST-2). jsonb compares by
// value, so a proof re-rendered with other spacing or key order is the
// same proof to the guard. The statement is write-once the same way,
// compared as text. The cast and every comparison are spelled through
// pg_catalog, since the store runs on whatever pool the caller passes
// (CO-9).
// INV: CO-9
const saveSQL = "INSERT INTO " + tableIdent + ` (
	schema_name, table_name, format_version, shadow_table, slot_name, publication_name,
	watermark, last_applied_lsn, source_fingerprint, target_fingerprint, phase, updated_at, shadow_proof,
	statement, partition_progress
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::pg_catalog.pg_lsn, $9, $10, $11, $12, $13, $14, $16)
ON CONFLICT (schema_name, table_name) DO UPDATE SET
	shadow_table = EXCLUDED.shadow_table,
	slot_name = EXCLUDED.slot_name,
	publication_name = EXCLUDED.publication_name,
	watermark = EXCLUDED.watermark,
	last_applied_lsn = EXCLUDED.last_applied_lsn,
	phase = EXCLUDED.phase,
	updated_at = EXCLUDED.updated_at,
	shadow_proof = COALESCE(EXCLUDED.shadow_proof, ` + tableIdent + `.shadow_proof),
	statement = COALESCE(EXCLUDED.statement, ` + tableIdent + `.statement),
	partition_progress = EXCLUDED.partition_progress
WHERE ` + tableIdent + `.format_version OPERATOR(pg_catalog.=) EXCLUDED.format_version
	AND ` + tableIdent + `.source_fingerprint OPERATOR(pg_catalog.=) EXCLUDED.source_fingerprint
	AND ` + tableIdent + `.target_fingerprint OPERATOR(pg_catalog.=) EXCLUDED.target_fingerprint
	AND ` + tableIdent + `.phase OPERATOR(pg_catalog.=) ANY($15)
	AND (EXCLUDED.shadow_proof IS NULL
		OR ` + tableIdent + `.shadow_proof IS NULL
		OR ` + tableIdent + `.shadow_proof OPERATOR(pg_catalog.=) EXCLUDED.shadow_proof)
	AND (EXCLUDED.statement IS NULL
		OR ` + tableIdent + `.statement IS NULL
		OR ` + tableIdent + `.statement OPERATOR(pg_catalog.=) EXCLUDED.statement)`

// Save writes cp as the target's one row, atomically: a reader sees the
// previous record or this one, never a mix (ST-1). It refuses, with
// IncompatibleError, to write over a row that another statement or another
// row format owns, or one left in a phase this engine does not know; a run
// that means to start fresh calls Delete first (ST-2). The row's shadow
// proof is written once and then kept: a cp that carries no proof leaves
// the row's in place, and a cp that carries a different proof is refused
// with ErrInvariantViolation, because a different shadow is a fresh start,
// which goes through Delete (ST-2).
// The row's statement is kept the same way: written once, never cleared,
// and a cp that carries another statement's text is refused.
// The write runs under the target's table lock session and confirms, from
// its own transaction, that the session still holds the table (LK-1): a
// run whose lock went to another engine cannot stamp its stale state over
// the newer engine's row. UpdatedAt is taken from the store's clock, not
// from cp.
func (s *Store) Save(ctx context.Context, lock *dbconn.TableLockSession, cp Checkpoint) error {
	// INV: ST-1
	if err := cp.validate(); err != nil {
		return err
	}
	partitions, err := partitionProgressColumn(cp.PartitionProgress)
	if err != nil {
		return err
	}
	if err := requireTableLock(lock, cp.Schema, cp.Table); err != nil {
		return err
	}
	ctx, unbind := lock.Bind(ctx)
	defer unbind()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin save of checkpoint for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	defer func() {
		// Redundant safety closer: see Ensure.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return fmt.Errorf("save checkpoint for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	tag, err := tx.Exec(ctx, saveSQL,
		cp.Schema, cp.Table, FormatVersion, cp.ShadowTable, cp.SlotName, cp.PublicationName,
		watermarkColumn(cp.Watermark), cp.LastAppliedLSN.String(),
		cp.SourceFingerprint, cp.TargetFingerprint, cp.Phase.String(), s.opts.Clock.Now(),
		shadowProofColumn(cp.ShadowProof), statementColumn(cp.Statement), knownPhases(), partitions)
	if err != nil {
		return fmt.Errorf("save checkpoint for %s.%s: %w", cp.Schema, cp.Table, tableUnusable(err))
	}
	if tag.RowsAffected() == 0 {
		// INV: ST-2
		// The conflicting row is locked by the statement above for the rest
		// of this transaction, so the read sees exactly the row that refused
		// the update.
		stored, err := readRow(ctx, tx, cp.Schema, cp.Table)
		if err != nil {
			return fmt.Errorf("save checkpoint for %s.%s: refused by an existing row that could not be read back: %w", cp.Schema, cp.Table, err)
		}
		if incompatible := stored.incompatibility(cp.Fingerprints()); incompatible != nil {
			return incompatible
		}
		replaces, err := replacesProof(stored, cp)
		if err != nil {
			return fmt.Errorf("save checkpoint for %s.%s: %w", cp.Schema, cp.Table, err)
		}
		if replaces {
			return fmt.Errorf("%w: save of checkpoint for %s.%s carries a shadow proof other than the one the row holds; a different shadow is a fresh start, which goes through Delete", ErrInvariantViolation, cp.Schema, cp.Table)
		}
		if replacesStatement(stored, cp) {
			return fmt.Errorf("%w: save of checkpoint for %s.%s carries a statement other than the one the row holds; another statement is a fresh start, which goes through Delete", ErrInvariantViolation, cp.Schema, cp.Table)
		}
		return fmt.Errorf("%w: save of checkpoint for %s.%s updated no row although the existing row is compatible", ErrInvariantViolation, cp.Schema, cp.Table)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit save of checkpoint for %s.%s: %w", cp.Schema, cp.Table, err)
	}
	return nil
}

// watermarkColumn maps the copier's frontier onto the nullable bigint
// column: NULL when nothing has landed.
func watermarkColumn(w copier.Watermark) pgtype.Int8 {
	return pgtype.Int8{Int64: w.Value(), Valid: w.Valid()}
}

// deleteSQL removes the target's row, but only the row the caller was
// shown: one carrying the format version and fingerprints it names. A row
// that has since been replaced by another statement's is left in place and
// the statement reports zero rows. Its comparisons are spelled through
// pg_catalog for the same reason as Save's (CO-9).
// INV: CO-9
const deleteSQL = "DELETE FROM " + tableIdent + ` WHERE schema_name OPERATOR(pg_catalog.=) $1 AND table_name OPERATOR(pg_catalog.=) $2
	AND format_version OPERATOR(pg_catalog.=) $3 AND source_fingerprint OPERATOR(pg_catalog.=) $4 AND target_fingerprint OPERATOR(pg_catalog.=) $5`

// Delete removes the target's row so a fresh run can Save its own. It is
// the one deliberate step between an IncompatibleError and a fresh start,
// and it removes only the row with the Identity the caller was shown —
// IncompatibleError.Stored, or a loaded Checkpoint's Identity — so a row
// another engine wrote in the meantime survives and comes back as a new
// IncompatibleError (ST-2). It runs under the target's table lock like
// Save (LK-1), and it is idempotent: a target with no row is already in
// the state Delete produces.
func (s *Store) Delete(ctx context.Context, lock *dbconn.TableLockSession, schema, table string, stored Identity) error {
	if err := requireTableLock(lock, schema, table); err != nil {
		return err
	}
	ctx, unbind := lock.Bind(ctx)
	defer unbind()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin delete of checkpoint for %s.%s: %w", schema, table, err)
	}
	defer func() {
		// Redundant safety closer: see Ensure.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return fmt.Errorf("delete checkpoint for %s.%s: %w", schema, table, err)
	}
	tag, err := tx.Exec(ctx, deleteSQL, schema, table, stored.FormatVersion, stored.Fingerprints.Source, stored.Fingerprints.Target)
	if err != nil {
		return fmt.Errorf("delete checkpoint for %s.%s: %w", schema, table, tableUnusable(err))
	}
	if tag.RowsAffected() == 0 {
		// INV: ST-2
		// Either there is no row, which is the state Delete produces, or
		// the row is not the one the caller was shown.
		current, err := readRow(ctx, tx, schema, table)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete checkpoint for %s.%s: the row that refused the delete could not be read back: %w", schema, table, err)
		}
		if incompatible := current.incompatibleWith(stored); incompatible != nil {
			return incompatible
		}
		return fmt.Errorf("%w: delete of checkpoint for %s.%s removed no row although the existing row matches", ErrInvariantViolation, schema, table)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit delete of checkpoint for %s.%s: %w", schema, table, err)
	}
	return nil
}
