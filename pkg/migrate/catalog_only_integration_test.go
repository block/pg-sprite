package migrate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// On a table over the size limit, a change the server proves against the
// live table to touch only the catalog runs, since it costs the same at
// any size, and a change of the same kind that reads the table or runs a
// user's code under the lock is refused before any DDL. Each statement is
// proven on its own, against the table as it stands. A NOT VALID constraint
// is an online idiom here, never size-guarded, so its mark is covered where
// it is set, in the planner.
func TestRunProvesCatalogOnlyAgainstTheLiveTable(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	cases := []struct {
		name  string
		sql   string
		setup string
		runs  bool
	}{
		{name: "widening an unread varchar", sql: `ALTER TABLE %[1]s.t ALTER COLUMN v TYPE varchar(100)`, runs: true},
		{name: "raising numeric precision", sql: `ALTER TABLE %[1]s.t ALTER COLUMN num TYPE numeric(12,2)`, runs: true},
		{name: "a stored built-in default", sql: `ALTER TABLE %[1]s.t ADD COLUMN created timestamptz DEFAULT now()`, runs: true},
		{name: "a constant SET DEFAULT", sql: `ALTER TABLE %[1]s.t ALTER COLUMN txt SET DEFAULT ''`, runs: true},
		{
			name:  "widening a varchar a CHECK reads",
			setup: `ALTER TABLE %[1]s.t ADD CONSTRAINT v_set CHECK (v <> '')`,
			sql:   `ALTER TABLE %[1]s.t ALTER COLUMN v TYPE varchar(100)`,
		},
		{
			name:  "widening a varchar an expression index reads",
			setup: `CREATE INDEX t_v_lower ON %[1]s.t (lower(v))`,
			sql:   `ALTER TABLE %[1]s.t ALTER COLUMN v TYPE varchar(100)`,
		},
		{
			name:  "widening a varchar a partial index's predicate reads",
			setup: `CREATE INDEX t_id_v_set ON %[1]s.t (id) WHERE v <> ''`,
			sql:   `ALTER TABLE %[1]s.t ALTER COLUMN v TYPE varchar(100)`,
		},
		{name: "a stored default calling a user function", sql: `ALTER TABLE %[1]s.t ADD COLUMN once int DEFAULT %[1]s.one()`},
		{name: "a SET DEFAULT calling a user function", sql: `ALTER TABLE %[1]s.t ALTER COLUMN age SET DEFAULT %[1]s.one()`},
		{name: "a SET DEFAULT on a domain column", sql: `ALTER TABLE %[1]s.t ALTER COLUMN label SET DEFAULT 'x'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := testutil.NewSchema(t, pool)
			for _, ddl := range []string{
				`CREATE DOMAIN %[1]s.plain_text AS text`,
				`CREATE FUNCTION %[1]s.one() RETURNS int STABLE LANGUAGE sql AS 'SELECT 1'`,
				`CREATE TABLE %[1]s.t (id int PRIMARY KEY, v varchar(50), num numeric(10,2), txt text, age int, label %[1]s.plain_text)`,
				`INSERT INTO %[1]s.t SELECT g, 'v', 1, repeat('x', 500), 1, 'l' FROM generate_series(1, 5000) g`,
				tc.setup,
			} {
				if ddl == "" {
					continue
				}
				_, err := pool.Exec(t.Context(), fmt.Sprintf(ddl, schema))
				require.NoError(t, err, ddl)
			}

			opts := runOptions()
			opts.MaxTableSizeBytes = 1024
			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(tc.sql, schema)), opts)
			require.NoError(t, err)
			if tc.runs {
				assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "proven catalog-only, so exempt from the size limit: %+v", v)
				return
			}
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%+v", v)
			assert.Equal(t, verdict.ReasonTableTooLarge, v.Reason)
		})
	}
}
