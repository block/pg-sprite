package migrate_test

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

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
//
// For each change that runs, the test also checks that the server really
// changed only the catalog: the table keeps its storage file, and the server
// reports neither rewriting nor verifying the table's rows.
func TestRunProvesCatalogOnlyAgainstTheLiveTable(t *testing.T) {
	url := testutil.StartPostgres(t)
	scans := &tableScans{}
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url, BeforeConnect: scans.watch})
	require.NoError(t, err)
	defer pool.Close()
	requireScansAreReported(t, pool, scans)

	cases := []struct {
		name  string
		sql   string
		setup string
		runs  bool
		// force runs the statement as written, which is the only way a
		// SET NOT NULL reaches the size guard: run plainly, it becomes the
		// online sequence, which no size limit applies to.
		force bool
		// refused is the reason a statement that does not run is refused
		// for, when it is not the size limit: an added column whose
		// default the proof would not evaluate is not proven in place, so
		// it routes to copy-and-swap rather than reaching the size guard.
		refused verdict.Reason
	}{
		{name: "widening an unread varchar", sql: `ALTER TABLE %[1]s.t ALTER COLUMN v TYPE varchar(100)`, runs: true},
		{name: "raising numeric precision", sql: `ALTER TABLE %[1]s.t ALTER COLUMN num TYPE numeric(12,2)`, runs: true},
		{name: "a stored built-in default", sql: `ALTER TABLE %[1]s.t ADD COLUMN created timestamptz DEFAULT now()`, runs: true},
		{name: "a constant SET DEFAULT", sql: `ALTER TABLE %[1]s.t ALTER COLUMN txt SET DEFAULT ''`, runs: true},
		{
			name:  "a forced SET NOT NULL over a validated check",
			setup: `ALTER TABLE %[1]s.t ADD CONSTRAINT age_set CHECK (age IS NOT NULL)`,
			sql:   `ALTER TABLE %[1]s.t ALTER COLUMN age SET NOT NULL`,
			force: true,
			runs:  true,
		},
		{
			name:  "a forced SET NOT NULL over a NOT VALID check",
			setup: `ALTER TABLE %[1]s.t ADD CONSTRAINT age_set CHECK (age IS NOT NULL) NOT VALID`,
			sql:   `ALTER TABLE %[1]s.t ALTER COLUMN age SET NOT NULL`,
			force: true,
		},
		{
			name:  "a forced SET NOT NULL that drops the check proving it",
			setup: `ALTER TABLE %[1]s.t ADD CONSTRAINT age_set CHECK (age IS NOT NULL)`,
			sql:   `ALTER TABLE %[1]s.t DROP CONSTRAINT age_set, ALTER COLUMN age SET NOT NULL`,
			force: true,
		},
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
		{name: "a stored default calling a user function", sql: `ALTER TABLE %[1]s.t ADD COLUMN once int DEFAULT %[1]s.one()`, refused: verdict.ReasonBackendUnavailable},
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

			before := relfilenode(t, pool, schema)
			scans.reset()
			opts := runOptions()
			opts.MaxTableSizeBytes = 1024
			if tc.force {
				// The acknowledgements name the table; dropping the check is
				// destructive, so it needs that acknowledgement too.
				opts.Force = schema + ".t"
				opts.AllowDestructive = schema + ".t"
			}
			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(tc.sql, schema)), opts)
			require.NoError(t, err)
			if tc.runs {
				assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "proven catalog-only, so exempt from the size limit: %+v", v)
				assert.Equal(t, before, relfilenode(t, pool, schema), "a catalog-only change keeps the table's storage")
				assert.Empty(t, scans.of("t"), "a catalog-only change reads no row of the table")
				return
			}
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%+v", v)
			want := verdict.ReasonTableTooLarge
			if tc.refused != "" {
				want = tc.refused
			}
			assert.Equal(t, want, v.Reason)
		})
	}
}

// tableScanMessage is the DEBUG1 message PostgreSQL logs when an ALTER TABLE
// rewrites a table or reads every row of it to check a constraint.
var tableScanMessage = regexp.MustCompile(`^(?:rewriting|verifying) table "([^"]+)"$`)

// tableScans records the tables that the server reports rewriting or
// verifying, on every connection of a pool it watches.
type tableScans struct {
	mu     sync.Mutex
	tables []string
}

func (s *tableScans) watch(_ context.Context, cfg *pgx.ConnConfig) error {
	cfg.RuntimeParams["client_min_messages"] = "debug1"
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if m := tableScanMessage.FindStringSubmatch(n.Message); m != nil {
			s.mu.Lock()
			s.tables = append(s.tables, m[1])
			s.mu.Unlock()
		}
	}
	return nil
}

func (s *tableScans) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tables = nil
}

func (s *tableScans) of(table string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var hits []string
	for _, name := range s.tables {
		if name == table {
			hits = append(hits, name)
		}
	}
	return hits
}

// requireScansAreReported proves that this server reports a scan the way
// tableScans expects, so an empty record means the server read no rows and
// not that it stopped reporting them.
func requireScansAreReported(t *testing.T, pool *pgxpool.Pool, scans *tableScans) {
	t.Helper()
	schema := testutil.NewSchema(t, pool)
	for _, ddl := range []string{
		`CREATE TABLE %[1]s.t (id int PRIMARY KEY, age int)`,
		`INSERT INTO %[1]s.t SELECT g, 1 FROM generate_series(1, 10) g`,
	} {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(ddl, schema))
		require.NoError(t, err, ddl)
	}
	scans.reset()
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.t ALTER COLUMN age SET NOT NULL`, schema))
	require.NoError(t, err)
	require.NotEmpty(t, scans.of("t"), "a SET NOT NULL with no check to prove it reads every row")
}

func relfilenode(t *testing.T, pool *pgxpool.Pool, schema string) uint32 {
	t.Helper()
	var node uint32
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT pg_catalog.pg_relation_filenode(c.oid) FROM pg_catalog.pg_class c
		 JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND c.relname = 't'`, schema).Scan(&node))
	return node
}
