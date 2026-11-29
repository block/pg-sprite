package applier_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/applier"
)

// A SQL_ASCII row can hold bytes that are valid in no encoding. The stream
// prints such a row as stored and the catch-up writes it back as stored, so
// an update and an insert carrying such bytes during copy-and-swap converge
// like any other write instead of ending the stream.
func TestCatchupCarriesBytesThatAreNotValidUTF8OnASQLASCIIDatabase(t *testing.T) {
	f := newCatchupFixtureWithEncoding(t, 200, "SQL_ASCII")
	run := startCatchup(t, f, applier.CatchupOptions{})
	run.copy(t)

	table := f.table.Qualified()
	_, err := f.pool.Exec(t.Context(), `UPDATE `+table+` SET blob = pg_catalog.convert_from('\xff'::bytea, 'SQL_ASCII') WHERE id = (SELECT pg_catalog.min(id) FROM `+table+`)`)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO `+table+` (uniq, amount, label, blob) VALUES (1000000, 1, pg_catalog.convert_from('\x6e6f7465ff'::bytea, 'SQL_ASCII'), pg_catalog.convert_from('\x636166e9'::bytea, 'SQL_ASCII'))`)
	require.NoError(t, err)
	end := f.currentWALLSN(t)
	run.awaitStatus(t, "apply both writes and confirm past them", func(s applier.Status) bool {
		return s.Applied >= 2 && s.Confirmed >= end && s.WALEnd >= end
	})

	run.stop(t)
	f.assertConverged(t, run.shadow)
}
