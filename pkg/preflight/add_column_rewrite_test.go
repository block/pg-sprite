package preflight

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// The server refusing the probe table is told apart by SQLSTATE: a
// server that accepts no writes, and a role without TEMPORARY, are each
// ErrAddColumnProbeUnavailable naming its own fix, and keep the server's
// error. Any other failure to create the table is not.
func TestProbeTableErrorNamesTheFix(t *testing.T) {
	cases := []struct {
		name        string
		code        string
		unavailable bool
		fix         string
	}{
		{"read-only server", sqlstateReadOnlySQLTransaction, true, "plan the change against the primary"},
		{"role without TEMPORARY", sqlstateInsufficientPrivilege, true, "grant TEMPORARY on the database"},
		{"disk full", "53100", false, "create the probe table"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := &pgconn.PgError{Code: tc.code, Message: "refused"}
			err := probeTableError(server)
			assert.Equal(t, tc.unavailable, errors.Is(err, ErrAddColumnProbeUnavailable))
			assert.ErrorIs(t, err, error(server))
			assert.Contains(t, err.Error(), tc.fix)
		})
	}
}

// fakeProbeTx answers a probe's statements by their leading keyword: a
// statement with an entry in fail returns that error, and every statement
// is recorded in order. A query whose position among the queries has an
// entry in failQuery returns that error; any other scans as zero values.
type fakeProbeTx struct {
	pgx.Tx
	fail      map[string]error
	failQuery map[int]error
	ran       []string
	queries   int
}

// fakeRow scans as zero values, or returns err.
type fakeRow struct{ err error }

func (r fakeRow) Scan(...any) error { return r.err }

func (f *fakeProbeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	f.ran = append(f.ran, sql)
	f.queries++
	return fakeRow{err: f.failQuery[f.queries-1]}
}

func (f *fakeProbeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.ran = append(f.ran, sql)
	for prefix, err := range f.fail {
		if strings.HasPrefix(sql, prefix) {
			return pgconn.CommandTag{}, err
		}
	}
	return pgconn.CommandTag{}, nil
}

const (
	createProbe   = "CREATE TEMPORARY TABLE"
	rollbackProbe = "ROLLBACK TO SAVEPOINT pgsprite_probe"
)

// A catalog lock the probe table's creation cannot take at once proves
// nothing about the column: the savepoint is rolled back so the
// transaction stays usable, and the error is ErrAddColumnProbeLocked,
// keeping the server's error.
func TestCreateProbeTableOnACatalogLockRollsBackAndIsLocked(t *testing.T) {
	server := &pgconn.PgError{Code: sqlstateLockNotAvailable, Message: "canceling statement due to lock timeout"}
	tx := &fakeProbeTx{fail: map[string]error{createProbe: server}}

	err := createProbeTable(t.Context(), tx, "probe")

	require.ErrorIs(t, err, ErrAddColumnProbeLocked)
	assert.ErrorIs(t, err, error(server))
	assert.NotErrorIs(t, err, ErrAddColumnProbeUnavailable)
	require.Len(t, tx.ran, 2)
	assert.Equal(t, rollbackProbe, tx.ran[1])
}

// When the savepoint cannot be rolled back after the lock, the
// transaction is unusable for the next probe, so that failure is returned
// and the column is not read as merely unproven.
func TestCreateProbeTableWhoseRollbackFailsIsNotLocked(t *testing.T) {
	rollback := errors.New("connection reset")
	tx := &fakeProbeTx{fail: map[string]error{
		createProbe:   &pgconn.PgError{Code: sqlstateLockNotAvailable},
		rollbackProbe: rollback,
	}}

	err := createProbeTable(t.Context(), tx, "probe")

	require.ErrorIs(t, err, rollback)
	assert.NotErrorIs(t, err, ErrAddColumnProbeLocked)
}

// A server that refuses the probe table for another reason is still
// probeTableError's: a read-only server is ErrAddColumnProbeUnavailable,
// not a lock, and nothing is rolled back for it here.
func TestCreateProbeTableOnAReadOnlyServerIsUnavailable(t *testing.T) {
	tx := &fakeProbeTx{fail: map[string]error{createProbe: &pgconn.PgError{Code: sqlstateReadOnlySQLTransaction}}}

	err := createProbeTable(t.Context(), tx, "probe")

	require.ErrorIs(t, err, ErrAddColumnProbeUnavailable)
	assert.NotErrorIs(t, err, ErrAddColumnProbeLocked)
	assert.Equal(t, []string{tx.ran[0]}, tx.ran, "no savepoint rollback for a refusal")
}

// The add-column proof reads a locked probe table creation as the column
// being unproven, which routes it off the native path, rather than
// failing the plan.
func TestProveAddColumnIsUnprovenWhenTheProbeTableIsLocked(t *testing.T) {
	tx := &fakeProbeTx{fail: map[string]error{createProbe: &pgconn.PgError{Code: sqlstateLockNotAvailable}}}

	proof, err := proveAddColumn(t.Context(), tx, "probe", "note", "ALTER TABLE pg_temp.probe ADD COLUMN note text")

	require.NoError(t, err)
	assert.Equal(t, statement.AddColumnUnproven, proof)
}

// The NULL-fill probe has no safe default answer, so a locked probe table
// creation fails it with ErrAddColumnProbeLocked.
func TestProbeFillsNullFailsWhenTheProbeTableIsLocked(t *testing.T) {
	tx := &fakeProbeTx{fail: map[string]error{createProbe: &pgconn.PgError{Code: sqlstateLockNotAvailable}}}

	filled, err := probeFillsNull(t.Context(), tx, "probe", "ALTER TABLE pg_temp.probe ADD COLUMN note text NOT NULL")

	require.ErrorIs(t, err, ErrAddColumnProbeLocked)
	assert.False(t, filled)
}

// The probe reads the probe table's catalog rows before and after the
// ALTER, by query position below.
const (
	readBefore = iota
	readAfter
	readRunsUserCode
)

// A catalog lock that a read around the probe's ALTER cannot take at once
// proves nothing about the column either: the savepoint is rolled back so
// the transaction stays usable, the error is ErrAddColumnProbeLocked
// keeping the server's error, and the add-column proof reads it as
// unproven.
func TestProbeReadOnACatalogLockRollsBackAndIsUnproven(t *testing.T) {
	for name, read := range map[string]int{
		"storage before the ALTER": readBefore,
		"column after the ALTER":   readAfter,
		"what the column runs":     readRunsUserCode,
	} {
		t.Run(name, func(t *testing.T) {
			server := &pgconn.PgError{Code: sqlstateLockNotAvailable, Message: "canceling statement due to lock timeout"}
			tx := &fakeProbeTx{failQuery: map[int]error{read: server}}

			_, err := probeRewrite(t.Context(), tx, "probe", "note", func(ident string) string {
				return "ALTER TABLE " + ident + " ADD COLUMN note text"
			})

			require.ErrorIs(t, err, ErrAddColumnProbeLocked)
			assert.ErrorIs(t, err, error(server))
			assert.Equal(t, rollbackProbe, tx.ran[len(tx.ran)-1])

			tx = &fakeProbeTx{failQuery: map[int]error{read: server}}
			proof, err := proveAddColumn(t.Context(), tx, "probe", "note", "ALTER TABLE pg_temp.probe ADD COLUMN note text")
			require.NoError(t, err)
			assert.Equal(t, statement.AddColumnUnproven, proof)
		})
	}
}

// Any other failure of a read around the ALTER is returned as it is: it
// is not a lock, and the plan fails on it.
func TestProbeReadFailureThatIsNotALockFails(t *testing.T) {
	server := &pgconn.PgError{Code: "53100", Message: "could not extend file"}
	tx := &fakeProbeTx{failQuery: map[int]error{readAfter: server}}

	_, err := probeRewrite(t.Context(), tx, "probe", "note", func(ident string) string {
		return "ALTER TABLE " + ident + " ADD COLUMN note text"
	})

	require.ErrorIs(t, err, error(server))
	assert.NotErrorIs(t, err, ErrAddColumnProbeLocked)
}
