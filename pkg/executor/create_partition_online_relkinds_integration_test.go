package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// These tests run the online CREATE TABLE ... PARTITION OF with a relation
// other than a plain table already under the partition's name. The create
// makes a new, empty plain table, so it attaches none of them: each is
// refused with attach-partition-table and left as it was, and the parent
// gains no partition.

// relationKind returns the OID and relkind of the relation named name in
// the fixture's schema.
func (f attachProofFixture) relationKind(t *testing.T, name string) (uint32, string) {
	t.Helper()
	var oid uint32
	var relkind string
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT oid, relkind::text FROM pg_class WHERE oid = $1::regclass`,
		pgx.Identifier{f.schema, name}.Sanitize()).Scan(&oid, &relkind))
	return oid, relkind
}

// partitionsOf lists the partitions directly below the table, by name.
func (f attachProofFixture) partitionsOf(t *testing.T, table string) []string {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `
		SELECT c.relname
		  FROM pg_inherits h
		  JOIN pg_class c ON c.oid = h.inhrelid
		 WHERE h.inhparent = $1::regclass
		 ORDER BY c.relname`,
		pgx.Identifier{f.schema, table}.Sanitize())
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return names
}

// requirePostgresFDW installs postgres_fdw for the test, or skips the test
// when the server cannot: the extension ships with PostgreSQL's contrib
// modules, which a server image need not carry. An extension the test
// installs is dropped with everything that depends on it.
func (f attachProofFixture) requirePostgresFDW(t *testing.T) {
	t.Helper()
	var available, installed bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT EXISTS (SELECT FROM pg_available_extensions WHERE name = 'postgres_fdw'),
		       EXISTS (SELECT FROM pg_extension WHERE extname = 'postgres_fdw')`).Scan(&available, &installed))
	if !available {
		t.Skip("the server does not carry the postgres_fdw extension, so the test cannot create a foreign table")
	}
	if installed {
		return
	}
	_, err := f.pool.Exec(t.Context(), `CREATE EXTENSION postgres_fdw`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), `DROP EXTENSION IF EXISTS postgres_fdw CASCADE`)
		assert.NoError(t, err)
	})
}

// eventsIn2027 counts the rows the parent returns inside the 2027 bound.
func (f attachProofFixture) eventsIn2027(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf(`
		SELECT count(*)
		  FROM %s.events
		 WHERE day >= '2027-01-01'
		   AND day < '2028-01-01'`, pgx.Identifier{f.schema}.Sanitize())).Scan(&n))
	return n
}

// A relation that is not a plain table under the partition's name is
// refused, and nothing is done to it.
//
// Each kind is refused before the parent is read, so the report records
// no step. An index, a view, a materialized view, and a foreign table are
// not tables the create makes or the attach takes. A partitioned table is
// one the attach would take, as a table whose partitions become
// sub-partitions of the parent, but the create makes a new, empty plain
// table, and a partitioned table's partitions may hold rows, as the one
// here does.
//
// Each relation keeps its OID, kind, and what makes it what it is (an
// index's table, a view's definition, a partitioned table's partitions, a
// foreign table's server), the parent keeps its two partitions, and no row
// inside the bound becomes visible through the parent.
func TestCreatePartitionOnlineRefusesARelationThatIsNotAPlainTableUnderTheName(t *testing.T) {
	viewDefinition := func(t *testing.T, f attachProofFixture, oid uint32) string {
		t.Helper()
		var def string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT pg_get_viewdef($1::oid)`, oid).Scan(&def))
		return def
	}
	cases := []struct {
		name    string
		relkind string
		// fdw is set when the relation needs postgres_fdw.
		fdw bool
		// setup creates the relation under the partition's name, with
		// %[1]s standing for the fixture's schema.
		setup string
		// describe reads what makes the relation what it is, compared
		// before and after the run.
		describe func(t *testing.T, f attachProofFixture, oid uint32) string
		// want is describe's value, when it is the same on every server.
		want func(f attachProofFixture) string
	}{
		{
			name:    "index",
			relkind: "i",
			setup:   `CREATE INDEX events_2027 ON %[1]s.accounts (id)`,
			describe: func(t *testing.T, f attachProofFixture, oid uint32) string {
				t.Helper()
				var indexed uint32
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT indrelid FROM pg_index WHERE indexrelid = $1`, oid).Scan(&indexed))
				schema, name := f.relationName(t, indexed)
				return schema + "." + name
			},
			want: func(f attachProofFixture) string { return f.schema + ".accounts" },
		},
		{
			name:    "view",
			relkind: "v",
			setup: `CREATE VIEW %[1]s.events_2027 AS
				SELECT id, day
				  FROM %[1]s.events
				 WHERE day >= '2027-01-01'`,
			describe: viewDefinition,
		},
		{
			name:    "materialized view",
			relkind: "m",
			setup: `CREATE MATERIALIZED VIEW %[1]s.events_2027 AS
				SELECT id, day
				  FROM %[1]s.events
				 WHERE day >= '2027-01-01'`,
			describe: viewDefinition,
		},
		{
			// The table has the parent's columns, as the create would give
			// a plain one, so only its kind keeps it out.
			name:    "empty partitioned table",
			relkind: "p",
			setup: `CREATE TABLE %[1]s.events_2027 (
				LIKE %[1]s.events
				INCLUDING DEFAULTS
				INCLUDING GENERATED
				INCLUDING STORAGE
				INCLUDING COMPRESSION
				INCLUDING CONSTRAINTS
			) PARTITION BY RANGE (day)`,
			describe: func(t *testing.T, f attachProofFixture, _ uint32) string {
				t.Helper()
				return fmt.Sprint(f.partitionsOf(t, "events_2027"))
			},
			want: func(attachProofFixture) string { return "[]" },
		},
		{
			// The partitioned table itself holds no rows; its partition
			// does, which an emptiness check of the table alone does not
			// see.
			name:    "partitioned table whose partition holds a row",
			relkind: "p",
			setup: `CREATE TABLE %[1]s.events_2027 (
				LIKE %[1]s.events
				INCLUDING DEFAULTS
				INCLUDING GENERATED
				INCLUDING STORAGE
				INCLUDING COMPRESSION
				INCLUDING CONSTRAINTS
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2027_h1
				PARTITION OF %[1]s.events_2027
				FOR VALUES FROM ('2027-01-01') TO ('2027-07-01');
			INSERT INTO %[1]s.events_2027 (id, day, total, account_id)
				VALUES (900, '2027-02-01', 5, 10)`,
			describe: func(t *testing.T, f attachProofFixture, _ uint32) string {
				t.Helper()
				return fmt.Sprint(f.partitionsOf(t, "events_2027"))
			},
			want: func(attachProofFixture) string { return "[events_2027_h1]" },
		},
		{
			// The server is never connected to: the run reads only the
			// catalog.
			name:    "foreign table",
			relkind: "f",
			fdw:     true,
			setup: `CREATE SERVER %[1]s_remote
				FOREIGN DATA WRAPPER postgres_fdw
				OPTIONS (dbname 'unused');
			CREATE FOREIGN TABLE %[1]s.events_2027 (
				id bigint,
				day date
			) SERVER %[1]s_remote`,
			describe: func(t *testing.T, f attachProofFixture, oid uint32) string {
				t.Helper()
				var server string
				require.NoError(t, f.pool.QueryRow(t.Context(), `
					SELECT s.srvname
					  FROM pg_foreign_table ft
					  JOIN pg_foreign_server s ON s.oid = ft.ftserver
					 WHERE ft.ftrelid = $1`, oid).Scan(&server))
				return server
			},
			want: func(f attachProofFixture) string { return f.schema + "_remote" },
		},
	}
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.exec(t, eventsCreateParent)
				if tc.fdw {
					f.requirePostgresFDW(t)
					t.Cleanup(func() {
						_, err := f.pool.Exec(context.WithoutCancel(t.Context()),
							fmt.Sprintf(`DROP SERVER IF EXISTS %s CASCADE`, pgx.Identifier{f.schema + "_remote"}.Sanitize()))
						assert.NoError(t, err)
					})
				}
				f.exec(t, tc.setup)
				before, relkind := f.relationKind(t, "events_2027")
				require.Equal(t, tc.relkind, relkind)
				described := tc.describe(t, f, before)
				if tc.want != nil {
					require.Equal(t, tc.want(f), described)
				}

				rep, err := f.createOnline(t, createEvents2027Online)
				require.ErrorIs(t, err, ErrAttachPartitionTable)
				assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
				assert.Empty(t, rep.Steps, "refused before the create step")
				assert.Empty(t, rep.Schema)
				assert.Empty(t, rep.Table)
				assert.False(t, rep.Attached)

				after, relkind := f.relationKind(t, "events_2027")
				assert.Equal(t, before, after)
				assert.Equal(t, tc.relkind, relkind)
				assert.Equal(t, described, tc.describe(t, f, after))
				assert.Equal(t, []string{"events_2026", "events_default"}, f.partitionsOf(t, "events"))
				assert.Zero(t, f.eventsIn2027(t))
				assert.Empty(t, f.proofConstraints(t, "events_default"))
			})
		}
	})
}

// The parent has a DEFAULT partition and the caller has not accepted its
// write window, which alone refuses the create with
// attach-partition-default-window. A partitioned table already stands
// under the partition's name:
//
//	CREATE TABLE events_2027 (LIKE events ...) PARTITION BY RANGE (day)
//
// The create never takes it, whatever the window, so the dry run and the
// run both refuse it with attach-partition-table, rather than ask the
// operator to accept a window that would not let the create run either.
// The control: with an empty plain table under the name, the window is
// what both refuse on.
func TestCreatePartitionOnlineRefusesTheNamesKindBeforeTheDefaultWindow(t *testing.T) {
	const like = `
		LIKE %[1]s.events
		INCLUDING DEFAULTS
		INCLUDING GENERATED
		INCLUDING STORAGE
		INCLUDING COMPRESSION
		INCLUDING CONSTRAINTS`
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `CREATE TABLE %[1]s.events_2027 (`+like+`) PARTITION BY RANGE (day)`)
		create := fmt.Sprintf(createEvents2027Online, f.schema)
		noWindow := attachFlowOptions
		noWindow.AcceptDefaultWriteWindow = false

		_, err := AdmitCreatePartitionParent(t.Context(), f.pool, create, false)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.NotErrorIs(t, err, ErrAttachPartitionDefaultWindow)
		rep, err := f.createOnlineWith(t, createEvents2027Online, noWindow)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Empty(t, rep.Steps)
		_, relkind := f.relationKind(t, "events_2027")
		assert.Equal(t, "p", relkind)

		f.exec(t, `DROP TABLE %[1]s.events_2027;
			CREATE TABLE %[1]s.events_2027 (`+like+`)`)
		_, err = AdmitCreatePartitionParent(t.Context(), f.pool, create, false)
		require.ErrorIs(t, err, ErrAttachPartitionDefaultWindow)
		_, err = f.createOnlineWith(t, createEvents2027Online, noWindow)
		require.ErrorIs(t, err, ErrAttachPartitionDefaultWindow)
		assert.Equal(t, []string{"events_2026", "events_default"}, f.partitionsOf(t, "events"))
	})
}

// The name is free when the run reads it before the parent's checks, and a
// relation the create never takes appears under it before the create step,
// which reads the name again in the transaction that would create the
// table. The create step refuses it as the first read would have, with
// attach-partition-table, before it records a step or creates anything:
// the relation keeps its kind and the parent gains no partition.
func TestCreatePartitionOnlineRefusesARelationThatTakesTheNameAfterTheParentWasChecked(t *testing.T) {
	cases := []struct {
		name    string
		relkind string
		// takeName runs between the two reads, with %[1]s standing for the
		// fixture's schema.
		takeName string
	}{
		{
			name:    "partitioned table",
			relkind: "p",
			takeName: `CREATE TABLE %[1]s.events_2027 (
				id bigint,
				day date
			) PARTITION BY RANGE (day)`,
		},
		{
			name:    "view",
			relkind: "v",
			takeName: `CREATE VIEW %[1]s.events_2027 AS
				SELECT id, day
				  FROM %[1]s.events`,
		},
		{
			name:     "index",
			relkind:  "i",
			takeName: `CREATE INDEX events_2027 ON %[1]s.accounts (id)`,
		},
	}
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.exec(t, eventsCreateParent)
				o := attachFlowOptions
				o.AcceptDefaultWriteWindow = true
				o.afterParentChecked = func() { f.exec(t, tc.takeName) }

				rep, err := f.createOnlineWith(t, createEvents2027Online, o)
				require.ErrorIs(t, err, ErrAttachPartitionTable)
				assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
				assert.Empty(t, rep.Steps, "refused at the create step, before it records a step")
				assert.False(t, rep.Attached)

				_, relkind := f.relationKind(t, "events_2027")
				assert.Equal(t, tc.relkind, relkind)
				assert.Equal(t, []string{"events_2026", "events_default"}, f.partitionsOf(t, "events"))
			})
		}
	})
}

// A partitioned table that took the partition's name after the create step
// read it, here dropped and created again with PARTITION BY between the two
// reads, is refused when the attach resolves its tables, before any step
// adds a proof, key, index, or foreign key to it. The same table, resolved
// for a plain online attach, which takes a partitioned table, is not
// refused there.
func TestCreatePartitionOnlineRefusesAPartitionedTableWhenTheAttachResolvesIt(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2027 (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day)`)
		attach, ok, err := statement.AttachedPartition(fmt.Sprintf(`ALTER TABLE %[1]s.events
			ATTACH PARTITION %[1]s.events_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, pgx.Identifier{f.schema}.Sanitize()))
		require.NoError(t, err)
		require.True(t, ok)
		created := attachPartitionFlow{pool: f.pool, attach: attach, create: true, searchPath: AttemptSearchPath(f.schema, nil)}

		_, err = created.resolve(t.Context())
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Empty(t, f.proofConstraints(t, "events_2027"))
		assert.Empty(t, f.partitionsOf(t, "events"))

		plain := created
		plain.create = false
		_, err = plain.resolve(t.Context())
		require.NoError(t, err, "the plain online attach takes a partitioned table")
	})
}

// The attach step of the online create reads the table again under the
// ATTACH's lock and refuses it when it holds rows: a writer may insert into
// the table between the create step, which found it empty, and the ATTACH.
// The step runs here on the plain table the create made, already given its
// proof, with a row inserted after the proof was validated, so nothing but
// that read stands between the row and the ATTACH. The same step, run as
// the plain online attach, which takes a table holding rows, attaches it.
func TestCreatePartitionOnlineRefusesATableThatGainedRowsUnderTheAttachsLock(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2027 (
				id bigint NOT NULL,
				day date NOT NULL
			)`)
		// The ATTACH the online create runs in place of
		// CREATE TABLE events_2027 PARTITION OF events.
		attachSQL := fmt.Sprintf(`ALTER TABLE %[1]s.events
			ATTACH PARTITION %[1]s.events_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, pgx.Identifier{f.schema}.Sanitize())
		st, err := statement.ParseOne(attachSQL)
		require.NoError(t, err)
		attach, ok, err := statement.AttachedPartition(attachSQL)
		require.NoError(t, err)
		require.True(t, ok)
		parentOID := f.parentOIDOf(t, "events")
		check, _, err := deriveAttachBoundCheck(t.Context(), briefTx{pool: f.pool}, parentOID, attach.Bound)
		require.NoError(t, err)
		bound := f.proofOn(t, attachProofBound, "events_2027", check)
		_, err = ensureAttachProof(t.Context(), f.pool, bound, attachProofTestBudget, 0, nil, nil)
		require.NoError(t, err)
		f.exec(t, `INSERT INTO %[1]s.events_2027 VALUES (5, '2027-02-01')`)
		created := attachPartitionTarget{st: st, searchPath: AttemptSearchPath(f.schema, nil), parentOID: parentOID,
			bound: bound, empty: true}

		_, err = attachPartitionOnline(t.Context(), f.pool, created, attachPartitionBudget, 0, nil, nil)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Empty(t, f.partitionBound(t, "events_2027"))
		assert.Empty(t, f.partitionsOf(t, "events"))

		attached := created
		attached.empty = false
		res, err := attachPartitionOnline(t.Context(), f.pool, attached, attachPartitionBudget, 0, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, attachPartitionAttached, res.action)
		assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", f.partitionBound(t, "events_2027"))
		assert.Equal(t, []string{"events_2027"}, f.partitionsOf(t, "events"))
	})
}
