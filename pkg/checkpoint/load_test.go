package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
)

// recordingSleep stands in for the wait between attempts and records every
// backoff it was asked for.
type recordingSleep struct{ waits []time.Duration }

func (s *recordingSleep) sleep(_ context.Context, d time.Duration) error {
	s.waits = append(s.waits, d)
	return nil
}

// A session the server ended from outside it is transient for the
// checkpoint read alone: the engine-wide classifier keeps those codes
// terminal, because a write they interrupt has an ambiguous outcome.
func TestReadRetryableWidensTheEngineClassifierForServerEndedSessions(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		read bool
	}{
		{"admin_shutdown (terminated backend)", &pgconn.PgError{Code: "57P01"}, true},
		{"crash_shutdown", &pgconn.PgError{Code: "57P02"}, true},
		{"cannot_connect_now (server in recovery)", &pgconn.PgError{Code: "57P03"}, true},
		{"connection closed while waiting for the answer", fmt.Errorf("load: %w", pgconn.ErrConnClosed), true},
		{"database_dropped", &pgconn.PgError{Code: "57P04"}, false},
		{"query_canceled", &pgconn.PgError{Code: "57014"}, false},
		{"undefined_table", &pgconn.PgError{Code: "42P01"}, false},
		{"plain error", errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.read, readRetryable(tc.err), "read classification")
			assert.False(t, dbconn.Retryable(tc.err), "the engine-wide classifier must not retry a write through this")
		})
	}
	for _, tc := range []struct {
		name string
		code string
	}{
		{"lock_not_available", "55P03"},
		{"connection_exception", "08006"},
	} {
		t.Run(tc.name+" stays transient for reads too", func(t *testing.T) {
			err := &pgconn.PgError{Code: tc.code}
			assert.True(t, dbconn.Retryable(err))
			assert.True(t, readRetryable(err))
		})
	}
}

// A transient error is retried with a linearly growing backoff until the
// read succeeds; the attempt that succeeds is not followed by a wait.
func TestRetryTransientRetriesThroughTransientErrors(t *testing.T) {
	sleep := &recordingSleep{}
	calls := 0
	err := retryTransient(t.Context(), 5, 10*time.Millisecond, func(context.Context) error {
		calls++
		if calls < 3 {
			return &pgconn.PgError{Code: "57P01"}
		}
		return nil
	}, sleep.sleep)
	require.NoError(t, err)
	assert.Equal(t, 3, calls)
	assert.Equal(t, []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}, sleep.waits)
}

// No row is not a transient error: the read completed. It returns after one
// attempt, unwrapped, so Load can turn it into ErrNotFound.
func TestRetryTransientReturnsNoRowsAtOnce(t *testing.T) {
	sleep := &recordingSleep{}
	calls := 0
	err := retryTransient(t.Context(), 5, 10*time.Millisecond, func(context.Context) error {
		calls++
		return pgx.ErrNoRows
	}, sleep.sleep)
	assert.ErrorIs(t, err, pgx.ErrNoRows)
	assert.Equal(t, 1, calls)
	assert.Empty(t, sleep.waits)
}

// A permanent error — the table is missing — is not retried either.
func TestRetryTransientReturnsPermanentErrorAtOnce(t *testing.T) {
	sleep := &recordingSleep{}
	calls := 0
	err := retryTransient(t.Context(), 5, 10*time.Millisecond, func(context.Context) error {
		calls++
		return &pgconn.PgError{Code: "42P01"}
	}, sleep.sleep)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42P01", pgErr.Code)
	assert.Equal(t, 1, calls)
	assert.Empty(t, sleep.waits)
}

// Exhausting the attempts returns the last transient error, still
// classifiable, after attempts-1 waits.
func TestRetryTransientExhaustsItsAttempts(t *testing.T) {
	sleep := &recordingSleep{}
	calls := 0
	err := retryTransient(t.Context(), 3, time.Millisecond, func(context.Context) error {
		calls++
		return &pgconn.PgError{Code: "08006"}
	}, sleep.sleep)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "08006", pgErr.Code)
	assert.Equal(t, 3, calls)
	assert.Equal(t, []time.Duration{time.Millisecond, 2 * time.Millisecond}, sleep.waits)
	assert.NotErrorIs(t, err, pgx.ErrNoRows)
}

// A context that ends during a wait stops the retries with the context's
// error, carrying the last read error for the operator.
func TestRetryTransientStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	err := retryTransient(ctx, 5, time.Millisecond, func(context.Context) error {
		calls++
		return &pgconn.PgError{Code: "57P01"}
	}, func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	})
	assert.ErrorIs(t, err, context.Canceled)
	var pgErr *pgconn.PgError
	assert.ErrorAs(t, err, &pgErr)
	assert.Equal(t, 1, calls)
}

// fakeRow answers one Scan from a fixed value list or with an error.
type fakeRow struct {
	values []any
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.values) {
		return errors.New("fakeRow: column count mismatch")
	}
	for i, d := range dest {
		switch d := d.(type) {
		case *int32:
			*d = r.values[i].(int32)
		case *string:
			*d = r.values[i].(string)
		case *pgtype.Int8:
			*d = r.values[i].(pgtype.Int8)
		case *time.Time:
			*d = r.values[i].(time.Time)
		case *[]byte:
			*d = r.values[i].([]byte)
		case *pgtype.Text:
			*d = r.values[i].(pgtype.Text)
		default:
			return errors.New("fakeRow: unsupported destination")
		}
	}
	return nil
}

// fakeQuerier serves a scripted sequence of rows, one per QueryRow call.
type fakeQuerier struct {
	rows  []fakeRow
	calls int
}

func (q *fakeQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	row := q.rows[q.calls]
	q.calls++
	return row
}

var (
	stampedAt = time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	wantFP    = Fingerprints{Source: "src-a", Target: "tgt-a"}
)

// storedRow is the row the fakes serve: a copy stopped at key 1000 with
// changes applied through 16/B374D848.
func storedRow() fakeRow {
	return fakeRow{values: []any{
		FormatVersion, "_pgsprite_orders_new", "pgsprite_0a1b2c3d", "pgsprite_0a1b2c3d",
		pgtype.Int8{Int64: 1000, Valid: true}, "16/B374D848", wantFP.Source, wantFP.Target, "copying", stampedAt,
		[]byte(`{"shadow_table": "_pgsprite_orders_new"}`),
		pgtype.Text{String: "ALTER TABLE app.orders ALTER COLUMN id TYPE bigint", Valid: true},
		[]byte(nil),
	}}
}

// guardFor is the guard Load reads under: the whole identity for want.
func guardFor(want Fingerprints) rowGuard {
	return func(r row) *IncompatibleError { return r.incompatibility(want) }
}

func newTestStore(t *testing.T, sleep SleepFunc) *Store {
	t.Helper()
	return &Store{opts: Options{Clock: fixedClock{stampedAt}, LoadAttempts: 3, LoadBackoff: time.Millisecond, Sleep: sleep}}
}

// Two terminated-backend errors followed by a good read resume from the
// stored row; every column comes back typed.
func TestLoadRetriesATerminatedBackendAndDecodesTheRow(t *testing.T) {
	sleep := &recordingSleep{}
	q := &fakeQuerier{rows: []fakeRow{
		{err: &pgconn.PgError{Code: "57P01"}},
		{err: &pgconn.PgError{Code: "08006"}},
		storedRow(),
	}}
	cp, err := newTestStore(t, sleep.sleep).load(t.Context(), q, "app", "orders", guardFor(wantFP))
	require.NoError(t, err)
	assert.Equal(t, 3, q.calls)
	assert.Len(t, sleep.waits, 2)
	assert.Equal(t, Checkpoint{
		Schema: "app", Table: "orders", ShadowTable: "_pgsprite_orders_new",
		SlotName: "pgsprite_0a1b2c3d", PublicationName: "pgsprite_0a1b2c3d",
		Watermark: copier.NewWatermark(1000), LastAppliedLSN: decode.LSN(0x00000016b374d848),
		SourceFingerprint: "src-a", TargetFingerprint: "tgt-a", Phase: PhaseCopying, UpdatedAt: stampedAt,
		ShadowProof: json.RawMessage(`{"shadow_table": "_pgsprite_orders_new"}`),
		Statement:   "ALTER TABLE app.orders ALTER COLUMN id TYPE bigint",
	}, cp)
}

// A blip that outlasts the attempts is an error that is neither ErrNotFound
// nor IncompatibleError: the caller must not start fresh on it (ST-2).
func TestLoadExhaustedRetriesIsNeitherNotFoundNorIncompatible(t *testing.T) {
	sleep := &recordingSleep{}
	q := &fakeQuerier{rows: []fakeRow{
		{err: &pgconn.PgError{Code: "57P01"}},
		{err: &pgconn.PgError{Code: "57P01"}},
		{err: &pgconn.PgError{Code: "57P01"}},
	}}
	_, err := newTestStore(t, sleep.sleep).load(t.Context(), q, "app", "orders", guardFor(wantFP))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFound)
	var incompatible *IncompatibleError
	assert.False(t, errors.As(err, &incompatible))
	var pgErr *pgconn.PgError
	assert.ErrorAs(t, err, &pgErr)
	assert.Equal(t, 3, q.calls)
}

// No row is ErrNotFound after a single read.
func TestLoadReportsNoRowAsNotFound(t *testing.T) {
	sleep := &recordingSleep{}
	q := &fakeQuerier{rows: []fakeRow{{err: pgx.ErrNoRows}}}
	_, err := newTestStore(t, sleep.sleep).load(t.Context(), q, "app", "orders", guardFor(wantFP))
	assert.ErrorIs(t, err, ErrNotFound)
	assert.Equal(t, 1, q.calls)
	assert.Empty(t, sleep.waits)
}

// The format version is judged before the fingerprints: a row in another
// format is incompatible even when its fingerprint columns happen to match,
// because their meaning is not trusted. Among the fingerprints, the source
// is judged before the target.
func TestRowIncompatibilityOrdersFormatThenSourceThenTarget(t *testing.T) {
	base := row{schema: "app", table: "orders", formatVersion: FormatVersion, sourceFingerprint: "src-a", targetFingerprint: "tgt-a", phase: PhaseCopying.String()}

	assert.Nil(t, base.incompatibility(wantFP))

	other := base
	other.formatVersion = FormatVersion + 1
	other.sourceFingerprint = "src-b"
	assert.Equal(t, &IncompatibleError{Schema: "app", Table: "orders", Mismatch: MismatchFormat, Have: fmt.Sprint(FormatVersion + 1), Want: fmt.Sprint(FormatVersion),
		Stored: Identity{FormatVersion: FormatVersion + 1, Fingerprints: Fingerprints{Source: "src-b", Target: "tgt-a"}}},
		other.incompatibility(wantFP))

	other = base
	other.sourceFingerprint = "src-b"
	other.targetFingerprint = "tgt-b"
	assert.Equal(t, &IncompatibleError{Schema: "app", Table: "orders", Mismatch: MismatchSource, Have: "src-b", Want: "src-a",
		Stored: Identity{FormatVersion: FormatVersion, Fingerprints: Fingerprints{Source: "src-b", Target: "tgt-b"}}},
		other.incompatibility(wantFP))

	other = base
	other.targetFingerprint = "tgt-b"
	assert.Equal(t, &IncompatibleError{Schema: "app", Table: "orders", Mismatch: MismatchTarget, Have: "tgt-b", Want: "tgt-a",
		Stored: Identity{FormatVersion: FormatVersion, Fingerprints: Fingerprints{Source: "src-a", Target: "tgt-b"}}},
		other.incompatibility(wantFP))
}

// A row in a phase this engine does not know is the typed mismatch Load and
// Inspect report, judged after the identity: the stored phase name is what
// the row carries, this engine's side is the names it knows, and the row's
// identity rides along for Delete. A row in another format is reported as
// that, whatever phase name it carries, since its phase column is not
// trusted to mean the same thing.
func TestRowIncompatibilityReportsAnUnknownPhaseAfterTheIdentity(t *testing.T) {
	stored := row{schema: "app", table: "orders", formatVersion: FormatVersion, sourceFingerprint: "src-a", targetFingerprint: "tgt-a", phase: "settling"}
	want := &IncompatibleError{Schema: "app", Table: "orders", Mismatch: MismatchPhase, Have: "settling",
		Want: "copying, catching_up, reconciling, verifying, cutover, done, failed", Stored: stored.identity()}
	assert.Equal(t, want, stored.incompatibility(wantFP))
	assert.Equal(t, want, stored.formatIncompatibility())

	known := stored
	known.phase = PhaseReconciling.String()
	assert.Nil(t, known.incompatibility(wantFP))
	assert.Nil(t, known.formatIncompatibility())

	otherStatement := stored
	otherStatement.targetFingerprint = "tgt-b"
	assert.Equal(t, MismatchTarget, otherStatement.incompatibility(wantFP).Mismatch)

	otherFormat := stored
	otherFormat.formatVersion = FormatVersion + 1
	assert.Equal(t, MismatchFormat, otherFormat.incompatibility(wantFP).Mismatch)
	assert.Equal(t, MismatchFormat, otherFormat.formatIncompatibility().Mismatch)
}

// Delete judges the row against the identity the caller was shown, so a
// row in the caller's format but written by another statement is reported
// with that statement's fingerprint; the identity Save writes for a
// checkpoint is the one Delete accepts for its own row.
func TestRowIncompatibleWithJudgesTheWholeIdentity(t *testing.T) {
	stored := row{schema: "app", table: "orders", formatVersion: FormatVersion, sourceFingerprint: "src-a", targetFingerprint: "tgt-a", phase: PhaseCopying.String()}
	assert.Nil(t, stored.incompatibleWith(Identity{FormatVersion: FormatVersion, Fingerprints: wantFP}))

	cp := Checkpoint{SourceFingerprint: "src-a", TargetFingerprint: "tgt-a"}
	assert.Nil(t, stored.incompatibleWith(cp.Identity()))

	shown := Identity{FormatVersion: FormatVersion, Fingerprints: Fingerprints{Source: "src-a", Target: "tgt-old"}}
	assert.Equal(t, &IncompatibleError{Schema: "app", Table: "orders", Mismatch: MismatchTarget, Have: "tgt-a", Want: "tgt-old",
		Stored: stored.identity()}, stored.incompatibleWith(shown))

	shown.FormatVersion = FormatVersion + 1
	assert.Equal(t, MismatchFormat, stored.incompatibleWith(shown).Mismatch)
}

// Inspect's guard judges the format and the phase, never the fingerprints:
// a row of any statement in this format and a known phase is admitted, and
// a row in another format is the same typed mismatch Load reports,
// carrying the row's own identity for Delete.
func TestRowFormatIncompatibilityIgnoresTheFingerprints(t *testing.T) {
	stored := row{schema: "app", table: "orders", formatVersion: FormatVersion, sourceFingerprint: "src-other", targetFingerprint: "tgt-other", phase: PhaseCopying.String()}
	assert.Nil(t, stored.formatIncompatibility())

	stored.formatVersion = FormatVersion + 1
	assert.Equal(t, &IncompatibleError{Schema: "app", Table: "orders", Mismatch: MismatchFormat,
		Have: fmt.Sprint(FormatVersion + 1), Want: fmt.Sprint(FormatVersion), Stored: stored.identity()},
		stored.formatIncompatibility())
}

// A NULL shadow_proof decodes to an empty proof: the run has no shadow to
// prove yet. A NULL statement decodes to none: the row was written by an
// engine that did not record it.
func TestRowCheckpointDecodesNullShadowProofAndStatementAsNone(t *testing.T) {
	r := row{formatVersion: FormatVersion, lastAppliedLSN: "0/0", phase: "copying"}
	cp, err := r.checkpoint()
	require.NoError(t, err)
	assert.Empty(t, cp.ShadowProof)
	assert.Empty(t, cp.Statement)
}

// Load judges compatibility on the row it read, so a different statement's
// row surfaces as a typed IncompatibleError, not as a Checkpoint.
func TestLoadReportsAnotherStatementsRowAsIncompatible(t *testing.T) {
	q := &fakeQuerier{rows: []fakeRow{storedRow()}}
	_, err := newTestStore(t, (&recordingSleep{}).sleep).load(t.Context(), q, "app", "orders", guardFor(Fingerprints{Source: "src-a", Target: "tgt-other"}))
	var incompatible *IncompatibleError
	require.ErrorAs(t, err, &incompatible)
	assert.Equal(t, MismatchTarget, incompatible.Mismatch)
	assert.Equal(t, "tgt-a", incompatible.Have)
	assert.Equal(t, "tgt-other", incompatible.Want)
	assert.NotErrorIs(t, err, ErrNotFound)
}

// A NULL watermark decodes to the zero Watermark: nothing has landed.
func TestRowCheckpointDecodesNullWatermarkAsNothingLanded(t *testing.T) {
	r := row{formatVersion: FormatVersion, lastAppliedLSN: "0/0", phase: "copying"}
	cp, err := r.checkpoint()
	require.NoError(t, err)
	assert.False(t, cp.Watermark.Valid())
	assert.Equal(t, decode.LSN(0), cp.LastAppliedLSN)
}

// A value Save cannot have written is an invariant violation, not a resume
// point: a phase name String never produces, or an LSN that does not parse.
func TestRowCheckpointRefusesValuesSaveCannotHaveWritten(t *testing.T) {
	bad := row{formatVersion: FormatVersion, lastAppliedLSN: "0/0", phase: "paused"}
	_, err := bad.checkpoint()
	assert.ErrorIs(t, err, ErrInvariantViolation)

	bad = row{formatVersion: FormatVersion, lastAppliedLSN: "not-an-lsn", phase: "copying"}
	_, err = bad.checkpoint()
	assert.ErrorIs(t, err, ErrInvariantViolation)
}

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }
