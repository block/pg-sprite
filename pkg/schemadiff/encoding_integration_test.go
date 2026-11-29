package schemadiff_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// A table in a LATIN1 database whose default and check hold non-ASCII text
// round-trips: the server converts between LATIN1 and the UTF-8 the pool
// speaks, so the database stores the characters the SQL wrote and the
// rendered file holds them as a UTF-8 database's would.
func TestRenderRoundTripsNonASCIITextInALatin1Database(t *testing.T) {
	url := testutil.NewDatabaseWithEncoding(t, testutil.StartPostgres(t), "LATIN1")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.cafes (
		id bigint PRIMARY KEY,
		name text NOT NULL DEFAULT 'café',
		city text CHECK (city <> 'Zürich')
	);
	INSERT INTO %[1]s.cafes (id) VALUES (1)`, schema))
	require.NoError(t, err)

	var stored []byte
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT pg_catalog.convert_to(name, 'LATIN1') FROM %s.cafes`, schema)).Scan(&stored))
	assert.Equal(t, []byte("caf\xe9"), stored, "the database stores é as one LATIN1 byte")

	live, _, changes := roundTrip(t, pool, schema, "cafes")
	assert.Empty(t, changes)
	rendered, err := schemadiff.Render(live)
	require.NoError(t, err)
	assert.Contains(t, rendered, "'café'")
	assert.Contains(t, rendered, "'Zürich'")
}

// A SQL_ASCII database stores bytes without declaring their encoding, and
// pg-sprite's sessions take them as stored, so a default holding a byte that
// is not valid UTF-8 introspects as those bytes. It has no UTF-8 form, so
// Render refuses the table with the encoding verdict, and a caller that
// skips the table says why.
func TestRenderNamesTextThatIsNotValidUTF8InASQLASCIIDatabase(t *testing.T) {
	url := testutil.NewDatabaseWithEncoding(t, testutil.StartPostgres(t), "SQL_ASCII")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`DO $$ BEGIN
		EXECUTE pg_catalog.format('CREATE TABLE %%I.cafes (id bigint PRIMARY KEY, name text NOT NULL DEFAULT %%L)',
			'%s', pg_catalog.convert_from('\x636166e9'::bytea, 'SQL_ASCII'));
	END $$`, schema))
	require.NoError(t, err)

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "cafes")
	require.NoError(t, err)
	_, err = schemadiff.Render(live)
	require.ErrorIs(t, err, schemadiff.ErrUnrenderableEncoding)
	verdict, ok := schemadiff.RenderRefusal(err)
	require.True(t, ok, "a caller that names render refusals names this one")
	assert.Equal(t, schemadiff.ErrUnrenderableEncoding, verdict)
	assert.Contains(t, err.Error(), "cannot be written as UTF-8")
}
