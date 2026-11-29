package schemadiff_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/internal/testutil/modeltest"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// columnStorageSince is the first PostgreSQL release whose column definition
// can declare a storage mode.
const columnStorageSince = 160000

func serverVersionNum(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var version int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version))
	return version
}

// diffAgainstFile introspects the live table and diffs it against the
// desired file.
func diffAgainstFile(t *testing.T, pool *pgxpool.Pool, schema, table, file string) ([]schemadiff.Change, error) {
	t.Helper()
	ds, err := statement.ParseDesired(file)
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, table)
	require.NoError(t, err)
	desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)
	return schemadiff.Diff(schema, live, desired)
}

// A file that declares a compression method the live column does not have,
// or leaves out the one it has, is refused and names the clause that makes
// the file match, instead of planning no change.
func TestDiffRefusesAColumnCompressionDifference(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.plain (id bigint PRIMARY KEY, body text);
 CREATE TABLE %[1]s.tuned (id bigint PRIMARY KEY, body text COMPRESSION pglz)`, schema))
	require.NoError(t, err)

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "tuned")
	require.NoError(t, err)
	assert.Equal(t, "pglz", live.Columns[1].Compression)

	_, err = diffAgainstFile(t, pool, schema, "plain", "CREATE TABLE plain (id bigint PRIMARY KEY, body text COMPRESSION pglz)")
	requireColumnStorageRefusal(t, err, `column "body" compression differs between live (default) and desired (pglz); remove the COMPRESSION clause from the column in the desired file`)

	_, err = diffAgainstFile(t, pool, schema, "tuned", "CREATE TABLE tuned (id bigint PRIMARY KEY, body text)")
	requireColumnStorageRefusal(t, err, `column "body" compression differs between live (pglz) and desired (default); declare COMPRESSION pglz on the column in the desired file`)

	changes, err := diffAgainstFile(t, pool, schema, "tuned", "CREATE TABLE tuned (id bigint PRIMARY KEY, body text COMPRESSION pglz)")
	require.NoError(t, err)
	assert.Empty(t, changes, "a file that declares the live method plans no change")
}

// A file that differs from several live columns is refused once, naming
// every column and the clause each needs, so the file is fixed in one pass.
func TestDiffRefusesEveryColumnStorageDifferenceAtOnce(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.doc (id bigint PRIMARY KEY, body text COMPRESSION pglz, note text, meta text COMPRESSION pglz)", schema))
	require.NoError(t, err)

	_, err = diffAgainstFile(t, pool, schema, "doc", "CREATE TABLE doc (id bigint PRIMARY KEY, body text, note text, meta text)")
	requireColumnStorageRefusal(t, err, `column "body" compression differs between live (pglz) and desired (default); declare COMPRESSION pglz on the column in the desired file; `+
		`column "meta" compression differs between live (pglz) and desired (default); declare COMPRESSION pglz on the column in the desired file`)
}

// On a server whose column definition can declare a storage mode, a file
// whose mode differs from the live column's is refused the same way.
func TestDiffRefusesAColumnStorageDifference(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	if version := serverVersionNum(t, pool); version < columnStorageSince {
		t.Skipf("a column definition declares STORAGE from PostgreSQL 16; server reports %d", version)
	}
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.plain (id bigint PRIMARY KEY, body text);
 CREATE TABLE %[1]s.tuned (id bigint PRIMARY KEY, body text);
 ALTER TABLE %[1]s.tuned ALTER COLUMN body SET STORAGE MAIN`, schema))
	require.NoError(t, err)

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "plain")
	require.NoError(t, err)
	assert.Empty(t, live.Columns[1].Storage, "a column at its type's storage mode records none")

	_, err = diffAgainstFile(t, pool, schema, "plain", "CREATE TABLE plain (id bigint PRIMARY KEY, body text STORAGE MAIN)")
	requireColumnStorageRefusal(t, err, `column "body" storage differs between live (default) and desired (MAIN); remove the STORAGE clause from the column in the desired file`)

	_, err = diffAgainstFile(t, pool, schema, "tuned", "CREATE TABLE tuned (id bigint PRIMARY KEY, body text)")
	requireColumnStorageRefusal(t, err, `column "body" storage differs between live (MAIN) and desired (default); declare STORAGE MAIN on the column in the desired file`)

	changes, err := diffAgainstFile(t, pool, schema, "tuned", "CREATE TABLE tuned (id bigint PRIMARY KEY, body text STORAGE MAIN)")
	require.NoError(t, err)
	assert.Empty(t, changes, "a file that declares the live mode plans no change")
}

// An added column carries its declared storage mode and compression method,
// and the column it adds introspects back to the file's declaration.
func TestDiffAddsAColumnWithItsCompressionAndStorage(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	clauses, want := "COMPRESSION pglz", `ADD COLUMN "body" text COMPRESSION pglz`
	if serverVersionNum(t, pool) >= columnStorageSince {
		clauses, want = "STORAGE MAIN COMPRESSION pglz", `ADD COLUMN "body" text STORAGE MAIN COMPRESSION pglz`
	}

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.t (id bigint PRIMARY KEY)`, schema))
	require.NoError(t, err)
	file := "CREATE TABLE t (id bigint PRIMARY KEY, body text " + clauses + ")"
	changes, err := diffAgainstFile(t, pool, schema, "t", file)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, schemadiff.ChangeAddColumn, changes[0].Kind)
	assert.Contains(t, changes[0].SQL, want)

	_, err = pool.Exec(t.Context(), changes[0].SQL)
	require.NoError(t, err)
	changes, err = diffAgainstFile(t, pool, schema, "t", file)
	require.NoError(t, err)
	assert.Empty(t, changes, "the added column must match the file it was planned from")
}

// Export writes a declared compression method and, where the server can
// declare one, a storage mode, so the baseline materializes to the same
// columns and diffs to nothing.
func TestRenderRoundTripsColumnCompressionAndStorage(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.t (id bigint PRIMARY KEY, body text COMPRESSION pglz COLLATE "C", raw bytea);
 ALTER TABLE %[1]s.t ALTER COLUMN raw SET STORAGE EXTERNAL`, schema))
	require.NoError(t, err)

	live, desired, changes := roundTrip(t, pool, schema, "t")
	assert.Equal(t, "pglz", live.Columns[1].Compression)
	if serverVersionNum(t, pool) >= columnStorageSince {
		assert.Equal(t, "EXTERNAL", live.Columns[2].Storage)
	} else {
		assert.Empty(t, live.Columns[2].Storage, "a server that cannot declare a storage mode records none")
	}
	assert.Equal(t, modeltest.Comparable(live), modeltest.Comparable(desired), "rendered output must introspect back to the identical model")
	assert.Empty(t, changes)
}

func requireColumnStorageRefusal(t *testing.T, err error, detail string) {
	t.Helper()
	require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange)
	var refusal *schemadiff.UnsupportedChangeError
	require.True(t, errors.As(err, &refusal), "%v", err)
	assert.Equal(t, schemadiff.CauseColumnStorage, refusal.Cause)
	assert.Contains(t, err.Error(), detail)
}

// Changing a column's type sets its compression method back to the
// default, whatever the new type, so a file that declares a method on a
// retyped column is refused with the one statement that changes both, and a
// file that declares none plans the retype and converges.
func TestDiffRetypesAColumnAgainstItsCompression(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.code (id bigint PRIMARY KEY, code varchar(40) COMPRESSION pglz);
 CREATE TABLE %[1]s.doc (id bigint PRIMARY KEY, body text COMPRESSION pglz);
 CREATE TABLE %[1]s.counter (id bigint PRIMARY KEY, hits numeric COMPRESSION pglz)`, schema))
	require.NoError(t, err)

	kept := "CREATE TABLE code (id bigint PRIMARY KEY, code varchar(80) COMPRESSION pglz)"
	_, err = diffAgainstFile(t, pool, schema, "code", kept)
	requireColumnStorageRefusal(t, err, fmt.Sprintf(`column "code" changes type, which sets its compression back to the default, so the desired COMPRESSION pglz would not hold; run ALTER TABLE "%[1]s"."code" ALTER COLUMN "code" TYPE character varying(80), ALTER COLUMN "code" SET COMPRESSION pglz on the target first`, schema))

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.code ALTER COLUMN code TYPE character varying(80), ALTER COLUMN code SET COMPRESSION pglz`, schema))
	require.NoError(t, err, "the advised statement runs")
	changes, err := diffAgainstFile(t, pool, schema, "code", kept)
	require.NoError(t, err)
	assert.Empty(t, changes, "the advised statement makes the column match the file")

	for table, file := range map[string]string{
		"doc":     "CREATE TABLE doc (id bigint PRIMARY KEY, body varchar(200))",
		"counter": "CREATE TABLE counter (id bigint PRIMARY KEY, hits integer)",
	} {
		changes, err := diffAgainstFile(t, pool, schema, table, file)
		require.NoError(t, err, table)
		require.NotEmpty(t, changes, table)
		for _, change := range changes {
			_, err = pool.Exec(t.Context(), change.SQL)
			require.NoError(t, err, change.SQL)
		}
		changes, err = diffAgainstFile(t, pool, schema, table, file)
		require.NoError(t, err, table)
		assert.Empty(t, changes, "%s: a retype with no declared method converges the compression to the default", table)
	}
}

// Changing a column's type sets its storage mode back to the new type's
// default, so a file that declares a mode on a retyped column is refused
// with the one statement that changes both, and a file that declares none
// plans the retype.
func TestDiffRetypesAColumnAgainstItsStorage(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	if version := serverVersionNum(t, pool); version < columnStorageSince {
		t.Skipf("a column definition declares STORAGE from PostgreSQL 16; server reports %d", version)
	}
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.doc (id bigint PRIMARY KEY, body varchar(100));
 ALTER TABLE %[1]s.doc ALTER COLUMN body SET STORAGE MAIN`, schema))
	require.NoError(t, err)

	_, err = diffAgainstFile(t, pool, schema, "doc", "CREATE TABLE doc (id bigint PRIMARY KEY, body text STORAGE MAIN)")
	requireColumnStorageRefusal(t, err, fmt.Sprintf(`column "body" changes type, which sets its storage back to the new type's default, so the desired STORAGE MAIN would not hold; run ALTER TABLE "%[1]s"."doc" ALTER COLUMN "body" TYPE text, ALTER COLUMN "body" SET STORAGE MAIN on the target first`, schema))

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.doc ALTER COLUMN body TYPE text, ALTER COLUMN body SET STORAGE MAIN`, schema))
	require.NoError(t, err, "the advised statement runs")
	changes, err := diffAgainstFile(t, pool, schema, "doc", "CREATE TABLE doc (id bigint PRIMARY KEY, body text STORAGE MAIN)")
	require.NoError(t, err)
	assert.Empty(t, changes, "the advised statement makes the column match the file")

	file := "CREATE TABLE doc (id bigint PRIMARY KEY, body varchar(300))"
	changes, err = diffAgainstFile(t, pool, schema, "doc", file)
	require.NoError(t, err)
	require.NotEmpty(t, changes)
	for _, change := range changes {
		_, err = pool.Exec(t.Context(), change.SQL)
		require.NoError(t, err, change.SQL)
	}
	changes, err = diffAgainstFile(t, pool, schema, "doc", file)
	require.NoError(t, err)
	assert.Empty(t, changes, "a retype with no declared mode converges the storage to the new type's default")
}
