package schemadiff_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// diffSerialTable introspects t and diffs it against the desired file.
func diffSerialTable(t *testing.T, pool *pgxpool.Pool, schema, desiredSQL string) ([]schemadiff.Change, error) {
	t.Helper()
	ds, err := statement.ParseDesired(desiredSQL)
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "t")
	require.NoError(t, err)
	desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)
	return schemadiff.Diff(schema, live, desired)
}

// A serial widened to bigint by hand keeps its integer sequence, which stops
// issuing values at the integer limit. A bigserial file against it is
// refused and names the ALTER SEQUENCE that converges it; once that runs,
// the same file plans nothing.
func TestDiffRefusesAWidenedSerialWithAnIntegerSequence(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.t (id serial PRIMARY KEY, v text);
 ALTER TABLE %[1]s.t ALTER COLUMN id TYPE bigint`, schema))
	require.NoError(t, err)
	const file = "CREATE TABLE t (id bigserial PRIMARY KEY, v text)"

	_, err = diffSerialTable(t, pool, schema, file)
	require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange)
	refusal, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CauseSerialSequenceType, refusal.Cause)
	assert.Equal(t, `unsupported schema change: column "id" owns a sequence of type integer, but the desired column's sequence is bigint, and changing the column's type never retypes its sequence; run ALTER SEQUENCE `+schema+`.t_id_seq AS bigint on the target first`, err.Error())
	assert.Equal(t, &schemadiff.SerialSequenceType{Column: "id", Sequence: schema + ".t_id_seq", Live: "integer", Desired: "bigint", DesiredColumn: "bigint", DesiredSerial: "bigserial", Widens: true}, refusal.SerialSequence)

	// The statement the refusal names runs as written, on any search_path.
	_, err = pool.Exec(t.Context(), "ALTER SEQUENCE "+schema+".t_id_seq AS bigint")
	require.NoError(t, err)
	changes, err := diffSerialTable(t, pool, schema, file)
	require.NoError(t, err)
	assert.Empty(t, changes)
}

// Widening a serial to bigserial in the file would retype the column and
// leave its sequence integer, so it is refused the same way. With the
// sequence widened first, the plan retypes the column alone.
func TestDiffRefusesWideningASerialWhoseSequenceStaysInteger(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id serial PRIMARY KEY, v text)", schema))
	require.NoError(t, err)
	const file = "CREATE TABLE t (id bigserial PRIMARY KEY, v text)"

	_, err = diffSerialTable(t, pool, schema, file)
	refusal, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CauseSerialSequenceType, refusal.Cause)
	assert.Contains(t, err.Error(), "Run ALTER SEQUENCE "+schema+".t_id_seq AS bigint on the target, then plan again")
	assert.Equal(t, &schemadiff.SerialSequenceType{Column: "id", Sequence: schema + ".t_id_seq", Live: "integer", Desired: "bigint", DesiredColumn: "bigint", DesiredSerial: "bigserial", Widens: true, ColumnRetyped: true}, refusal.SerialSequence,
		"the refusal says the column is retyped next, so a consumer can name that step up front")

	_, err = pool.Exec(t.Context(), fmt.Sprintf("ALTER SEQUENCE %s.t_id_seq AS bigint", schema))
	require.NoError(t, err)
	changes, err := diffSerialTable(t, pool, schema, file)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, schemadiff.ChangeAlterType, changes[0].Kind)
	assert.Equal(t, `ALTER TABLE "`+schema+`"."t" ALTER COLUMN "id" TYPE bigint`, changes[0].SQL)
}

// A serial whose sequence alone was widened, ahead of widening the column,
// against a file that still says serial, is refused with both ways out:
// widen the column in the file, or narrow the sequence back while its values
// still fit. Narrowing it back converges the same file to an empty plan.
func TestDiffRefusesASerialWhoseSequenceAloneWasWidened(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.t (id serial PRIMARY KEY, v text);
 ALTER SEQUENCE %[1]s.t_id_seq AS bigint`, schema))
	require.NoError(t, err)
	const file = "CREATE TABLE t (id serial PRIMARY KEY, v text)"

	_, err = diffSerialTable(t, pool, schema, file)
	refusal, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CauseSerialSequenceType, refusal.Cause)
	assert.Equal(t, `unsupported schema change: column "id" owns a sequence of type bigint, but the desired column's sequence is integer; declare the column bigserial in the file to widen the column to match, or, if the sequence has issued no value past the integer maximum, run ALTER SEQUENCE `+schema+`.t_id_seq AS integer on the target`, err.Error())
	assert.Equal(t, &schemadiff.SerialSequenceType{Column: "id", Sequence: schema + ".t_id_seq", Live: "bigint", Desired: "integer", DesiredColumn: "integer", DesiredSerial: "serial"}, refusal.SerialSequence)

	_, err = pool.Exec(t.Context(), "ALTER SEQUENCE "+schema+".t_id_seq AS integer")
	require.NoError(t, err)
	changes, err := diffSerialTable(t, pool, schema, file)
	require.NoError(t, err)
	assert.Empty(t, changes)
}
