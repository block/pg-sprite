package schemadiff_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/internal/testutil/modeltest"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// The definition a drop carries is read two ways that must agree: by Diff
// from the table it introspects, and by ReadDroppedObject from the catalog
// when execution checks the drop under the table's lock. A reviewed drop
// refuses on any difference, so the two renderings are identical for every
// kind of object a plan drops.
func TestReadDroppedObjectMatchesTheDropADiffPlans(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
		  id bigint PRIMARY KEY,
		  note text COLLATE "C" NOT NULL DEFAULT 'none',
		  qty integer NOT NULL,
		  CONSTRAINT t_qty_positive CHECK (qty > 0)
		);
		CREATE INDEX t_note_idx ON %[1]s.t (note)`, schema))
	require.NoError(t, err)

	for _, tc := range []struct {
		kind schemadiff.DroppedKind
		name string
	}{
		{schemadiff.DroppedIndex, "t_note_idx"},
		{schemadiff.DroppedConstraint, "t_qty_positive"},
		{schemadiff.DroppedColumn, "note"},
		{schemadiff.DroppedNotNull, "qty"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			planned := modeltest.PlannedDrop(t, pool, schema, "t", tc.kind, tc.name)
			live, found, err := schemadiff.ReadDroppedObject(t.Context(), pool, schema, "t", tc.kind, tc.name)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, planned, live)
		})
	}

	_, found, err := schemadiff.ReadDroppedObject(t.Context(), pool, schema, "t", schemadiff.DroppedIndex, "no_such_idx")
	require.NoError(t, err)
	assert.False(t, found, "an object the table does not have is not found")
	_, found, err = schemadiff.ReadDroppedObject(t.Context(), pool, schema, "no_such_table", schemadiff.DroppedColumn, "note")
	require.NoError(t, err)
	assert.False(t, found, "a table that does not exist has no object to find")
}

// A dropped column lists everything that goes with it, rendered with the
// definition that tells an object from another that took its name: indexes,
// constraints including another table's foreign key, owned and identity
// sequences, and any other dependent object such as extended statistics.
func TestDroppedColumnListsEveryDependent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  string
		column string
		want   []string
	}{
		{
			name:   "index",
			setup:  `CREATE INDEX t_note_idx ON %[1]s.t (note)`,
			column: "note",
			want:   []string{"index t_note_idx: CREATE INDEX t_note_idx ON SCHEMA.t USING btree (note)"},
		},
		{
			name:   "check constraint",
			setup:  `ALTER TABLE %[1]s.t ADD CONSTRAINT t_note_check CHECK (note <> '')`,
			column: "note",
			want:   []string{"constraint t_note_check: CHECK ((note <> ''::text))"},
		},
		{
			name: "foreign key of another table",
			setup: `CREATE UNIQUE INDEX t_code_key ON %[1]s.t (code);
			        CREATE TABLE %[1]s.child (ref text REFERENCES %[1]s.t (code))`,
			column: "code",
			want: []string{
				"constraint constraint child_ref_fkey on table child: FOREIGN KEY (ref) REFERENCES t(code)",
				"index t_code_key: CREATE UNIQUE INDEX t_code_key ON SCHEMA.t USING btree (code)",
			},
		},
		{
			name:   "owned sequence",
			setup:  `CREATE SEQUENCE %[1]s.t_note_seq OWNED BY %[1]s.t.note`,
			column: "note",
			want:   []string{"owned sequence SCHEMA.t_note_seq: bigint START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 9223372036854775807 CACHE 1 NO CYCLE"},
		},
		{
			name:   "identity sequence",
			setup:  `ALTER TABLE %[1]s.t ADD COLUMN seq integer GENERATED ALWAYS AS IDENTITY`,
			column: "seq",
			want:   []string{"identity sequence SCHEMA.t_seq_seq: integer START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 2147483647 CACHE 1 NO CYCLE"},
		},
		{
			name:   "extended statistics",
			setup:  `CREATE STATISTICS %[1]s.t_stats ON note, code FROM %[1]s.t`,
			column: "note",
			want:   []string{"other statistics object t_stats"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
			require.NoError(t, err)
			defer pool.Close()
			schema := testutil.NewSchema(t, pool)
			_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.t (id bigint PRIMARY KEY, note text, code text)`, schema))
			require.NoError(t, err)
			_, err = pool.Exec(t.Context(), fmt.Sprintf(tc.setup, schema))
			require.NoError(t, err)

			drop := modeltest.PlannedDrop(t, pool, schema, "t", schemadiff.DroppedColumn, tc.column)
			want := make([]string, len(tc.want))
			for i, line := range tc.want {
				want[i] = strings.ReplaceAll(line, "SCHEMA", schema)
			}
			assert.Equal(t, want, drop.Dependents)
		})
	}
}

// A publication whose column list names a column does not go with the
// column, since the server refuses the drop while the publication names it,
// so a dropped column does not list it. PostgreSQL 14 has no column lists,
// and a publication of the whole table records no column dependency there.
func TestDroppedColumnDoesNotListAPublication(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.t (id bigint PRIMARY KEY, note text, code text)`, schema))
	require.NoError(t, err)

	var version int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_catalog.current_setting('server_version_num')::int`).Scan(&version))
	pub := pgx.Identifier{schema + "_pub"}.Sanitize()
	table := pgx.Identifier{schema, "t"}.Sanitize()
	publish := fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s (id, note)`, pub, table)
	if version < 150000 {
		publish = fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s`, pub, table)
	}
	_, err = pool.Exec(t.Context(), publish)
	require.NoError(t, err)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.WithoutCancel(t.Context()), `DROP PUBLICATION IF EXISTS `+pub); err != nil {
			t.Logf("drop publication %s: %v", pub, err)
		}
	})

	var edges int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_catalog.pg_depend d
		WHERE d.classid = 'pg_catalog.pg_publication_rel'::pg_catalog.regclass
		  AND d.refobjid = $1::pg_catalog.regclass AND d.refobjsubid > 0`, table).Scan(&edges))
	if version >= 150000 {
		assert.Positive(t, edges, "the column list records a dependency on its columns")
	} else {
		assert.Zero(t, edges)
	}

	drop := modeltest.PlannedDrop(t, pool, schema, "t", schemadiff.DroppedColumn, "note")
	assert.Empty(t, drop.Dependents)
}

// A rewrite rule that reads a column does not go with the column, whether
// the rule is one a table carries or the one that defines a view: the
// server refuses the drop while it stands, so a dropped column does not
// list it. An index on the same column does go with it, so it stays listed
// beside the rule.
func TestDroppedColumnDoesNotListARule(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (id bigint PRIMARY KEY, note text, deleted_at timestamptz);
		CREATE RULE soft_delete AS ON DELETE TO %[1]s.t
		    DO INSTEAD UPDATE %[1]s.t SET deleted_at = pg_catalog.now() WHERE id = OLD.id;
		CREATE VIEW %[1]s.notes AS SELECT id, note FROM %[1]s.t;
		CREATE INDEX t_deleted_at_idx ON %[1]s.t (deleted_at);
		CREATE INDEX t_note_idx ON %[1]s.t (note)`, schema))
	require.NoError(t, err)

	for _, column := range []string{"deleted_at", "note"} {
		_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.t DROP COLUMN %s`, pgx.Identifier{schema}.Sanitize(), column))
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, "the server refuses dropping %s while a rule reads it", column)
		assert.Equal(t, "2BP01", pgErr.Code, column)

		drop := modeltest.PlannedDrop(t, pool, schema, "t", schemadiff.DroppedColumn, column)
		index := fmt.Sprintf("t_%s_idx", column)
		assert.Equal(t, []string{fmt.Sprintf("index %[1]s: CREATE INDEX %[1]s ON %[2]s.t USING btree (%[3]s)", index, schema, column)},
			drop.Dependents, column)
	}
}
