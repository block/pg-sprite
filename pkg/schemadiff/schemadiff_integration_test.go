package schemadiff_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/internal/testutil/modeltest"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// sqlstateDuplicateTable is the SQLSTATE the server raises when a CREATE
// INDEX names a relation that already exists.
const sqlstateDuplicateTable = "42P07"

const desiredSQL = `
CREATE TABLE events (
  id bigint PRIMARY KEY,
  name varchar(50) NOT NULL,
  payload jsonb DEFAULT '{}'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT name_not_empty CHECK (length(name) > 0)
);
CREATE INDEX events_created_at_idx ON events (created_at);
CREATE UNIQUE INDEX events_name_key ON events (name);
`

// The two-oracle test of execute-and-introspect: creating the table live and
// materializing the same file on the scratch schema must introspect to the
// identical canonical model.
func TestIntrospectDesiredMatchesLiveIntrospection(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	ds, err := statement.ParseDesired(desiredSQL)
	require.NoError(t, err)
	for _, st := range ds.Statements() {
		qualified, err := statement.Qualify(st.SQL(), schema)
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), qualified)
		require.NoError(t, err)
	}

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)

	assert.Equal(t, modeltest.Comparable(live), modeltest.Comparable(desired),
		"live introspection and scratch execute-and-introspect must agree on the canonical model")

	// The key's index definition is read on the scratch side only, where no
	// other session can hold the table.
	keyIndexDefs := func(m schemadiff.Model) map[string]string {
		defs := make(map[string]string)
		for _, con := range m.Constraints {
			defs[con.Name] = con.IndexDef
		}
		return defs
	}
	assert.Equal(t, "CREATE UNIQUE INDEX events_pkey ON events USING btree (id)", keyIndexDefs(desired)["events_pkey"])
	assert.Empty(t, keyIndexDefs(desired)["name_not_empty"])
	assert.Empty(t, keyIndexDefs(live)["events_pkey"])
}

// A key constraint declared over a live unique index of its name is
// introspected from the desired file with the index definition the live
// side prints, so the diff takes the index over in place. Declared
// DEFERRABLE, the constraint reads back as deferrable and takes the index
// over with the same deferrability.
func TestDiffAdoptsALiveIndexForAKeyOfEitherDeferrability(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	for _, ddl := range []string{
		"CREATE TABLE %[1]s.t (id bigint PRIMARY KEY, email text NOT NULL)",
		"CREATE UNIQUE INDEX t_email_key ON %[1]s.t (email)",
	} {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(ddl, schema))
		require.NoError(t, err, ddl)
	}
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "t")
	require.NoError(t, err)
	const indexDef = "CREATE UNIQUE INDEX t_email_key ON t USING btree (email)"
	require.Equal(t, []schemadiff.Index{{Name: "t_email_key", Def: indexDef}}, live.Indexes)

	diff := func(t *testing.T, desiredSQL string) (schemadiff.Constraint, []schemadiff.Change) {
		t.Helper()
		ds, err := statement.ParseDesired(desiredSQL)
		require.NoError(t, err)
		desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
		require.NoError(t, err)
		var key schemadiff.Constraint
		for _, con := range desired.Constraints {
			if con.Name == "t_email_key" {
				key = con
			}
		}
		require.Equal(t, "t_email_key", key.Name, "the desired file declares the key")
		changes, err := schemadiff.Diff(schema, live, desired)
		require.NoError(t, err)
		return key, changes
	}

	t.Run("immediate", func(t *testing.T) {
		key, changes := diff(t, "CREATE TABLE t (id bigint PRIMARY KEY, email text NOT NULL UNIQUE)")
		assert.False(t, key.Deferrable)
		assert.Equal(t, indexDef, key.IndexDef, "the desired side prints the index as the live side does")
		require.Len(t, changes, 1)
		assert.Equal(t, fmt.Sprintf(`ALTER TABLE %q.%q ADD CONSTRAINT "t_email_key" UNIQUE USING INDEX "t_email_key"`, schema, "t"), changes[0].SQL)
		assert.Equal(t, &schemadiff.IndexAdoption{Index: "t_email_key", Def: indexDef}, changes[0].Adopts)
	})

	t.Run("deferrable", func(t *testing.T) {
		key, changes := diff(t, "CREATE TABLE t (id bigint PRIMARY KEY, email text NOT NULL, CONSTRAINT t_email_key UNIQUE (email) DEFERRABLE)")
		assert.True(t, key.Deferrable)
		assert.False(t, key.InitiallyDeferred)
		assert.Equal(t, indexDef, key.IndexDef, "deferrability does not show in the index definition")
		require.Len(t, changes, 1)
		assert.Equal(t, fmt.Sprintf(`ALTER TABLE %q.%q ADD CONSTRAINT "t_email_key" UNIQUE USING INDEX "t_email_key" DEFERRABLE`, schema, "t"), changes[0].SQL)
		assert.Equal(t, &schemadiff.IndexAdoption{Index: "t_email_key", Def: indexDef}, changes[0].Adopts)
	})

	t.Run("initially deferred", func(t *testing.T) {
		key, changes := diff(t, "CREATE TABLE t (id bigint PRIMARY KEY, email text NOT NULL, CONSTRAINT t_email_key UNIQUE (email) DEFERRABLE INITIALLY DEFERRED)")
		assert.True(t, key.Deferrable)
		assert.True(t, key.InitiallyDeferred)
		require.Len(t, changes, 1)
		assert.Equal(t, fmt.Sprintf(`ALTER TABLE %q.%q ADD CONSTRAINT "t_email_key" UNIQUE USING INDEX "t_email_key" DEFERRABLE INITIALLY DEFERRED`, schema, "t"), changes[0].SQL)
	})
}

// Converging a plain integer column onto serial would emit a SET DEFAULT
// referencing a sequence that only ever existed inside the rolled-back
// scratch transaction — a plan that cannot execute. The diff refuses it as
// an unsupported change instead.
func TestDiffRefusesSerialAdoption(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
	require.NoError(t, err)

	ds, err := statement.ParseDesired("CREATE TABLE t (id serial PRIMARY KEY, v text)")
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "t")
	require.NoError(t, err)
	desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)

	_, err = schemadiff.Diff(schema, live, desired)
	require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange)
}

// A serial table that already matches its desired file must converge to no
// changes: both sides decompile the sequence default identically under
// their introspection search_path.
func TestDiffSerialTableConverges(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id serial PRIMARY KEY, v text)", schema))
	require.NoError(t, err)

	ds, err := statement.ParseDesired("CREATE TABLE t (id serial PRIMARY KEY, v text)")
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "t")
	require.NoError(t, err)
	assert.True(t, live.Columns[0].SequenceDefault, "serial column default must be marked sequence-backed")
	desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)

	changes, err := schemadiff.Diff(schema, live, desired)
	require.NoError(t, err)
	assert.Empty(t, changes)
}

// A plain unique index stays in the model when a foreign key references
// it, whether the key is on another table or on the table itself: the
// server records the referenced index as the foreign key's conindid, but
// the index belongs to no key constraint of the table, so it is introspected
// as an index. A desired file that declares the table as it stands plans no
// change. The self-referencing key needs the index before it, which a
// desired CREATE TABLE cannot declare, so that case checks the live model.
func TestDiffKeepsAUniqueIndexAForeignKeyReferences(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()

	const accounts = `CREATE TABLE accounts (id bigint PRIMARY KEY, code text NOT NULL, parent_code text);
CREATE UNIQUE INDEX accounts_code_key ON accounts (code);`
	for name, tc := range map[string]struct{ setup, desired string }{
		"referenced from another table": {
			setup: accounts + `
CREATE TABLE invoices (id bigint PRIMARY KEY, account_code text REFERENCES accounts (code));`,
			desired: accounts,
		},
		"referenced from the table itself": {
			setup: accounts + `
ALTER TABLE accounts ADD CONSTRAINT accounts_parent_fk FOREIGN KEY (parent_code) REFERENCES accounts (code);`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			schema := testutil.NewSchema(t, pool)
			_, err := pool.Exec(t.Context(), fmt.Sprintf("SET search_path = %s; %s", pgx.Identifier{schema}.Sanitize(), tc.setup))
			require.NoError(t, err)

			live, err := schemadiff.Introspect(t.Context(), pool, schema, "accounts")
			require.NoError(t, err)
			var indexes []string
			for _, ix := range live.Indexes {
				indexes = append(indexes, ix.Name)
			}
			assert.Equal(t, []string{"accounts_code_key"}, indexes)
			if tc.desired == "" {
				return
			}

			ds, err := statement.ParseDesired(tc.desired)
			require.NoError(t, err)
			desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
			require.NoError(t, err)
			changes, err := schemadiff.Diff(schema, live, desired)
			require.NoError(t, err)
			assert.Empty(t, changes)
		})
	}
}

// A serial's sequence declaration is not compared: the serial shorthand
// cannot state one, so a file that writes it plans no change against a live
// serial whose sequence was tuned, and the tuning is left as it is.
func TestDiffLeavesATunedSerialAsItIs(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.t (id bigserial PRIMARY KEY, v text);
 ALTER SEQUENCE %[1]s.t_id_seq MAXVALUE 5000`, schema))
	require.NoError(t, err)

	ds, err := statement.ParseDesired("CREATE TABLE t (id bigserial PRIMARY KEY, v text)")
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "t")
	require.NoError(t, err)
	require.NotNil(t, live.Columns[0].Sequence, "the tuned sequence must be modeled")
	assert.Equal(t, int64(5000), live.Columns[0].Sequence.Max)
	desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)

	changes, err := schemadiff.Diff(schema, live, desired)
	require.NoError(t, err)
	assert.Empty(t, changes)
}

// Cosmetically different spellings of the same schema must introspect to the
// same canonical model: the server's decompilers are the canonicalizer.
func TestIntrospectCanonicalizesTypeAliases(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %s.aliased (a int4, b varchar(50), c timestamptz, d bool DEFAULT TRUE)", schema))
	require.NoError(t, err)

	m, err := schemadiff.Introspect(t.Context(), pool, schema, "aliased")
	require.NoError(t, err)
	require.Len(t, m.Columns, 4)
	assert.Equal(t, "integer", m.Columns[0].Type)
	assert.Equal(t, "character varying(50)", m.Columns[1].Type)
	assert.Equal(t, "timestamp with time zone", m.Columns[2].Type)
	assert.Equal(t, "boolean", m.Columns[3].Type)
	assert.Equal(t, "true", m.Columns[3].Default)
}

func TestIntrospectDesiredLeavesNoFootprint(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()

	ds, err := statement.ParseDesired(desiredSQL)
	require.NoError(t, err)
	_, err = schemadiff.IntrospectDesired(t.Context(), pool, "public", ds)
	require.NoError(t, err)

	var leftover int
	err = pool.QueryRow(t.Context(),
		"SELECT count(*) FROM pg_namespace WHERE nspname LIKE 'pgsprite\\_scratch\\_%'").Scan(&leftover)
	require.NoError(t, err)
	assert.Zero(t, leftover, "the scratch schema must never survive its transaction")
}

func TestIntrospectTableNotFound(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = schemadiff.Introspect(t.Context(), pool, schema, "missing")
	require.ErrorIs(t, err, schemadiff.ErrTableNotFound)
}

func TestIntrospectRefusesViews(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE VIEW %s.v AS SELECT 1 AS one", schema))
	require.NoError(t, err)

	_, err = schemadiff.Introspect(t.Context(), pool, schema, "v")
	require.ErrorIs(t, err, schemadiff.ErrNotTable)
}

// A desired statement that is valid grammar but invalid semantics (a type
// that does not exist) must fail at scratch execution — semantic truth comes
// from the server, not the parser.
func TestIntrospectDesiredSurfacesSemanticErrors(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()

	ds, err := statement.ParseDesired("CREATE TABLE t (id no_such_type)")
	require.NoError(t, err, "the grammar accepts unknown type names; only the server can refuse them")
	_, err = schemadiff.IntrospectDesired(t.Context(), pool, "public", ds)
	require.Error(t, err)
}

// The convergence oracle: diff live against desired, execute the plan, and
// the re-diff must be empty. This closes the loop between the diff engine
// and the real server semantics.
func TestDiffConverges(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	// The live table starts from an older shape: a column to drop, a column
	// to retype, a default to add, an index to replace.
	for _, ddl := range []string{
		fmt.Sprintf(`CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			name varchar(20) NOT NULL,
			legacy int,
			created_at timestamptz NOT NULL
		)`, schema),
		fmt.Sprintf("CREATE INDEX events_created_at_idx ON %s.events (created_at DESC)", schema),
	} {
		_, err := pool.Exec(t.Context(), ddl)
		require.NoError(t, err)
	}

	ds, err := statement.ParseDesired(desiredSQL)
	require.NoError(t, err)

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	desired, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)
	changes, err := schemadiff.Diff(schema, live, desired)
	require.NoError(t, err)
	require.NotEmpty(t, changes)

	for _, ch := range changes {
		_, err := pool.Exec(t.Context(), ch.SQL)
		require.NoError(t, err, "derived statement must execute: %s", ch.SQL)
	}

	after, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	rediff, err := schemadiff.Diff(schema, after, desired)
	require.NoError(t, err)
	assert.Empty(t, rediff, "after executing the plan the live table must match the desired state")
}

// The real debris of a failed concurrent build — a unique build over
// duplicate rows fails after its catalog entry exists — introspects as an
// invalid index, and the diff plans the rebuild as a create alone: a live
// entry with the desired name and definition that never finished building
// does not deliver the desired state, and the diff never drops it. The
// planned create does not run as-is against the occupied name; the
// concurrent build path's recovery proves the occupant abandoned, removes
// it, and builds, after which the same desired state diffs to nothing.
func TestDiffRebuildsInvalidIndex(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	const desired = `
CREATE TABLE events (
  id bigint PRIMARY KEY,
  name text NOT NULL
);
CREATE UNIQUE INDEX events_name_key ON events (name);
`
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text NOT NULL); INSERT INTO %[1]s.events VALUES (1, 'dup'), (2, 'dup')",
		schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY events_name_key ON %s.events (name)", schema))
	require.Error(t, err, "a unique build over duplicates must fail after creating its catalog entry")

	ds, err := statement.ParseDesired(desired)
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	want, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)

	require.Len(t, live.Indexes, 1, "the failed build leaves its catalog entry")
	assert.True(t, live.Indexes[0].Invalid, "the leftover introspects as invalid")
	require.Len(t, want.Indexes, 1)
	assert.Equal(t, live.Indexes[0].Def, want.Indexes[0].Def, "only validity separates the two sides")

	changes, err := schemadiff.Diff(schema, live, want)
	require.NoError(t, err)
	require.Len(t, changes, 1, "the invalid leftover plans as a rebuild, not a drop-and-recreate")
	assert.Equal(t, schemadiff.ChangeCreateIndex, changes[0].Kind)
	assert.False(t, changes[0].Destructive)
	assert.Equal(t, fmt.Sprintf("CREATE UNIQUE INDEX events_name_key ON %s.events USING btree (name)", schema), changes[0].SQL)
	assert.Equal(t, []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexRebuild, Index: "events_name_key"},
	}, schemadiff.Advisories(live, want), "the non-destructive create is accompanied by the advisory that completing it removes the leftover")

	// A baseline pulled from the table leaves the leftover out, since the
	// table does not deliver it, and names it as an unfinished build. The
	// round trip diffs to nothing, and the advisory still names the entry.
	rendered, err := schemadiff.Render(live)
	require.NoError(t, err)
	assert.NotContains(t, rendered, "events_name_key")
	unfinished := schemadiff.UnfinishedBuilds(live)
	require.Len(t, unfinished, 1)
	assert.Equal(t, "events_name_key", unfinished[0].Name)
	assert.True(t, unfinished[0].Unique())
	baselineDS, err := statement.ParseDesired(rendered)
	require.NoError(t, err)
	baseline, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, baselineDS)
	require.NoError(t, err)
	roundTrip, err := schemadiff.Diff(schema, live, baseline)
	require.NoError(t, err)
	assert.Empty(t, roundTrip, "the pulled baseline declares what the table delivers")
	assert.Equal(t, []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "events_name_key"},
	}, schemadiff.Advisories(live, baseline), "the empty round trip still names the leftover it leaves in place")

	// The planned create cannot run against the occupied name: the server
	// rejects it as a duplicate relation. That is the executor's cue to
	// prove and remove the occupant, never the diff's cue to drop it.
	_, err = pool.Exec(t.Context(), changes[0].SQL)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, sqlstateDuplicateTable, pgErr.Code, "the occupied name refuses the plain create")

	// The duplicates are why the build failed and are the operator's to
	// resolve; the leftover itself is the recovery's. The recovery accepts
	// the plan's create in its concurrent form — the form the planner
	// substitutes on the way to the executor.
	_, err = pool.Exec(t.Context(), fmt.Sprintf("DELETE FROM %s.events WHERE id = 2", schema))
	require.NoError(t, err)
	concurrent, err := statement.Concurrently(changes[0].SQL)
	require.NoError(t, err)
	rep, err := executor.RebuildAbandonedIndex(t.Context(), pool, concurrent, executor.ConcurrentBudget{CallerOwned: true})
	require.NoError(t, err)
	require.Len(t, rep.Dropped, 1, "the recovery removes exactly the abandoned entry")
	assert.Equal(t, "events_name_key", rep.Build.Index)

	after, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	require.Len(t, after.Indexes, 1, "the rebuilt index is the table's only index; no quarantined debris survives")
	assert.False(t, after.Indexes[0].Invalid)
	rediff, err := schemadiff.Diff(schema, after, want)
	require.NoError(t, err)
	assert.Empty(t, rediff, "a valid index with the desired definition is delivered")
	assert.Empty(t, schemadiff.Advisories(after, want), "a delivered index leaves nothing to advise")
}

// Desired may name the leftover of a failed build with a different
// definition — here a plain index where the abandoned build was unique.
// The definition mismatch would plan a drop-and-recreate for a valid index;
// for an unfinished build the diff still plans the create alone, and the
// recovery proves the occupant abandoned by name and validity, not by
// definition, so the redefined index converges through the same path.
func TestDiffRebuildsRedefinedInvalidIndex(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	const desired = `
CREATE TABLE events (
  id bigint PRIMARY KEY,
  name text NOT NULL
);
CREATE INDEX events_name_key ON events (name);
`
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text NOT NULL); INSERT INTO %[1]s.events VALUES (1, 'dup'), (2, 'dup')",
		schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY events_name_key ON %s.events (name)", schema))
	require.Error(t, err, "a unique build over duplicates must fail after creating its catalog entry")

	ds, err := statement.ParseDesired(desired)
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	want, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, ds)
	require.NoError(t, err)

	require.Len(t, live.Indexes, 1, "the failed build leaves its catalog entry")
	assert.True(t, live.Indexes[0].Invalid, "the leftover introspects as invalid")
	require.Len(t, want.Indexes, 1)
	require.NotEqual(t, live.Indexes[0].Def, want.Indexes[0].Def, "desired redefines the index under the leftover's name")

	changes, err := schemadiff.Diff(schema, live, want)
	require.NoError(t, err)
	require.Len(t, changes, 1, "a redefined unfinished build plans as a create alone, never a drop")
	assert.Equal(t, schemadiff.ChangeCreateIndex, changes[0].Kind)
	assert.False(t, changes[0].Destructive)
	assert.Equal(t, fmt.Sprintf("CREATE INDEX events_name_key ON %s.events USING btree (name)", schema), changes[0].SQL)
	assert.Equal(t, []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexRebuild, Index: "events_name_key"},
	}, schemadiff.Advisories(live, want), "a redefined leftover is still the rebuild case: desired names it")

	// The duplicate rows stay: they only ever conflicted with the abandoned
	// unique build, not with the plain index desired now.
	concurrent, err := statement.Concurrently(changes[0].SQL)
	require.NoError(t, err)
	rep, err := executor.RebuildAbandonedIndex(t.Context(), pool, concurrent, executor.ConcurrentBudget{CallerOwned: true})
	require.NoError(t, err)
	require.Len(t, rep.Dropped, 1, "the recovery removes exactly the abandoned entry")
	assert.Equal(t, "events_name_key", rep.Build.Index)

	after, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	require.Len(t, after.Indexes, 1, "the rebuilt index is the table's only index; no quarantined debris survives")
	assert.False(t, after.Indexes[0].Invalid)
	assert.Equal(t, want.Indexes[0].Def, after.Indexes[0].Def, "the rebuilt index carries the redefined definition")
	rediff, err := schemadiff.Diff(schema, after, want)
	require.NoError(t, err)
	assert.Empty(t, rediff, "the redefined index is delivered")
}

// A healthy concurrent build still running introspects as invalid too —
// indisready turns true once the build has scanned the table, indisvalid
// only once every older snapshot is gone — and the diff must plan the same
// way as for debris: the create alone when desired names the index, and no
// drop of the in-flight entry when desired does not. Reading indisready in
// place of indisvalid would report the build as delivered.
func TestDiffInFlightConcurrentBuildIsNeitherDeliveredNorDropped(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	const withIndex = `
CREATE TABLE events (
  id bigint PRIMARY KEY,
  name text NOT NULL
);
CREATE INDEX events_name_idx ON events (name);
`
	const withoutIndex = `
CREATE TABLE events (
  id bigint PRIMARY KEY,
  name text NOT NULL
);
`
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text NOT NULL); INSERT INTO %[1]s.events VALUES (1, 'a')", schema))
	require.NoError(t, err)

	// A repeatable-read snapshot older than the build holds no lock on the
	// table, so the build scans it and marks the entry ready, then parks
	// in its final wait for older snapshots with the entry still invalid.
	blocker, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	var n int
	require.NoError(t, blocker.QueryRow(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s.events", schema)).Scan(&n))

	// The build runs caller-owned: the pool's bounded lock_timeout would
	// cancel its snapshot wait, so its only bound is the context.
	buildCtx, cancelBuild := context.WithCancel(t.Context())
	var buildErr error
	done := make(chan struct{})
	// Registered before the build starts, so a failing assertion below
	// still tears the build and its blocker down rather than leaking them
	// into the pool's close.
	t.Cleanup(func() {
		cancelBuild()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Error("the build did not return")
		}
		if err := blocker.Rollback(context.WithoutCancel(t.Context())); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("roll back the blocker: %v", err)
		}
	})
	go func() {
		defer close(done)
		_, buildErr = executor.BuildIndexConcurrently(buildCtx, pool,
			fmt.Sprintf("CREATE INDEX CONCURRENTLY events_name_idx ON %s.events (name)", schema),
			executor.ConcurrentBudget{CallerOwned: true})
	}()
	require.Eventually(t, func() bool {
		var ready, valid bool
		err := pool.QueryRow(t.Context(), `
			SELECT i.indisready, i.indisvalid
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = 'events_name_idx'`, schema).Scan(&ready, &valid)
		return err == nil && ready && !valid
	}, 30*time.Second, 50*time.Millisecond, "the build must park ready but not yet valid")

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	require.Len(t, live.Indexes, 1)
	assert.True(t, live.Indexes[0].Invalid, "a ready but unvalidated build introspects as invalid")

	wantDS, err := statement.ParseDesired(withIndex)
	require.NoError(t, err)
	want, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, wantDS)
	require.NoError(t, err)
	changes, err := schemadiff.Diff(schema, live, want)
	require.NoError(t, err)
	require.Len(t, changes, 1, "an in-flight build does not deliver the index")
	assert.Equal(t, schemadiff.ChangeCreateIndex, changes[0].Kind)
	assert.Equal(t, fmt.Sprintf("CREATE INDEX events_name_idx ON %s.events USING btree (name)", schema), changes[0].SQL)

	withoutDS, err := statement.ParseDesired(withoutIndex)
	require.NoError(t, err)
	without, err := schemadiff.IntrospectDesired(t.Context(), pool, schema, withoutDS)
	require.NoError(t, err)
	changes, err = schemadiff.Diff(schema, live, without)
	require.NoError(t, err)
	assert.Empty(t, changes, "an in-flight build desired does not name is not dropped from under its builder")
	assert.Equal(t, []schemadiff.Advisory{
		{Kind: schemadiff.AdvisoryInvalidIndexUndeclared, Index: "events_name_idx"},
	}, schemadiff.Advisories(live, without), "the empty plan carries the observation the change list discards")

	// Releasing the snapshot lets the build finish; the same desired state
	// then diffs to nothing.
	require.NoError(t, blocker.Rollback(t.Context()))
	select {
	case <-done:
		require.NoError(t, buildErr, "the build completes once the older snapshot is gone")
	case <-time.After(time.Minute):
		t.Fatal("the build did not complete after its blocker released")
	}
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "events")
	require.NoError(t, err)
	require.Len(t, after.Indexes, 1)
	assert.False(t, after.Indexes[0].Invalid)
	rediff, err := schemadiff.Diff(schema, after, want)
	require.NoError(t, err)
	assert.Empty(t, rediff)
}

// Identity and generated columns round-trip through both introspection paths.
func TestIntrospectIdentityAndGeneratedColumns(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.gen (
		id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		n int NOT NULL,
		doubled int GENERATED ALWAYS AS (n * 2) STORED
	)`, schema))
	require.NoError(t, err)

	m, err := schemadiff.Introspect(t.Context(), pool, schema, "gen")
	require.NoError(t, err)
	require.Len(t, m.Columns, 3)
	assert.Equal(t, schemadiff.IdentityAlways, m.Columns[0].Identity)
	assert.True(t, m.Columns[2].Generated)
	assert.Equal(t, "(n * 2)", m.Columns[2].Default)
}
