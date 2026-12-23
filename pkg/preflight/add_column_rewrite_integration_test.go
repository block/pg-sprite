package preflight_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// probeDeadline bounds one proof, which never waits on a lock and so
// returns at once.
const probeDeadline = 10 * time.Second

// rewriteFixture is a schema holding table t, with 100 rows and the
// columns id and note, beside four domains: positive_int, a CHECK;
// required_text, a NOT NULL; plain_text, no constraint at all; and
// defaulted_text, a default of its own. It also holds the enum tier and
// the STABLE SQL functions row_count, which counts t's rows, and
// one, which reads no table.
type rewriteFixture struct {
	url    string
	pool   *pgxpool.Pool
	schema string
}

func newRewriteFixture(t *testing.T) rewriteFixture {
	t.Helper()
	// A database of its own: the probe gives up on any catalog lock it
	// cannot take at once, and other packages' tests churn the catalogs
	// of the shared one.
	dsn := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dsn})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := rewriteFixture{url: dsn, pool: pool, schema: testutil.NewSchema(t, pool)}
	f.exec(t, `CREATE DOMAIN %[1]s.positive_int AS int CHECK (VALUE > 0)`)
	f.exec(t, `CREATE DOMAIN %[1]s.required_text AS text NOT NULL`)
	f.exec(t, `CREATE DOMAIN %[1]s.plain_text AS text`)
	f.exec(t, `CREATE DOMAIN %[1]s.defaulted_text AS text DEFAULT 'd'`)
	f.exec(t, `CREATE TYPE %[1]s.tier AS ENUM ('free', 'paid')`)
	f.exec(t, `CREATE FUNCTION %[1]s.one() RETURNS int STABLE LANGUAGE sql AS 'SELECT 1'`)
	f.exec(t, `
		CREATE TABLE %[1]s.t (
			id   bigint PRIMARY KEY,
			note text
		)`)
	f.exec(t, `INSERT INTO %[1]s.t SELECT g, 'n' FROM generate_series(1, 100) g`)
	f.exec(t, `CREATE FUNCTION %[1]s.row_count() RETURNS bigint STABLE LANGUAGE sql AS 'SELECT count(*) FROM %[1]s.t'`)
	return f
}

// exec runs ddl with the fixture's schema substituted for %[1]s.
func (f rewriteFixture) exec(t *testing.T, ddl string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(ddl, f.schema))
	require.NoError(t, err, ddl)
}

// holdAccessExclusive locks t from another session until the test ends,
// so a proof that opened the live table would wait and fail the deadline.
func (f rewriteFixture) holdAccessExclusive(t *testing.T) {
	t.Helper()
	holder, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) })
	_, err = holder.Exec(t.Context(), fmt.Sprintf("LOCK TABLE %s.t IN ACCESS EXCLUSIVE MODE", f.schema))
	require.NoError(t, err)
}

// prove runs the proof for alter, with the fixture's schema substituted
// for %[1]s, and fails the test if it waited on a lock.
func (f rewriteFixture) prove(t *testing.T, alter string) map[string]statement.AddColumnProof {
	t.Helper()
	sql := fmt.Sprintf(alter, f.schema)
	// The proof parses the statement before it probes anything, and the
	// parser's first use in a process is slow, most of all under the race
	// detector. Parse once here so neither the deadline nor the stopwatch
	// pays for that one-time setup.
	_, err := statement.ParseOne(sql)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	start := time.Now()
	proofs, err := preflight.AddColumnRewrites(ctx, f.pool, f.schema, "t", sql)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), probeDeadline/2, "a probe waited on a lock")
	return proofs
}

// The server, not the statement's shape, decides whether adding a column
// rewrites the table, and a rewrite carries its cause: the column's type
// or its default. Every proof runs while another session holds ACCESS
// EXCLUSIVE on the live table, which the proof never opens.
func TestAddColumnRewritesAsTheServerDecides(t *testing.T) {
	f := newRewriteFixture(t)
	f.holdAccessExclusive(t)

	cases := []struct {
		name  string
		alter string
		want  statement.AddColumnProof
		why   string
	}{
		{
			name:  "plain column",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN plain int`,
			want:  statement.AddColumnInPlace,
			why:   "a nullable column with no default is a catalog entry",
		},
		{
			name:  "constant default with NOT NULL",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN constant int NOT NULL DEFAULT 0`,
			want:  statement.AddColumnInPlace,
			why:   "a constant default is stored in the catalog",
		},
		{
			name:  "stable default now()",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN stamped timestamptz NOT NULL DEFAULT now()`,
			want:  statement.AddColumnInPlace,
			why:   "a non-volatile default is evaluated once and stored like a constant",
		},
		{
			name:  "stable default current_user",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN who text DEFAULT current_user`,
			want:  statement.AddColumnInPlace,
			why:   "a non-volatile default is evaluated once and stored like a constant",
		},
		{
			name:  "array constant default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN tags text[] DEFAULT '{}'`,
			want:  statement.AddColumnInPlace,
			why:   "a constant default is stored in the catalog",
		},
		{
			name:  "NOT NULL without a default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN unfilled int NOT NULL`,
			want:  statement.AddColumnInPlaceScans,
			why:   "no default fills the existing rows, so the server reads every row to prove there are none",
		},
		{
			name:  "NOT NULL with DEFAULT NULL",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN null_default int NOT NULL DEFAULT NULL`,
			want:  statement.AddColumnInPlaceScans,
			why:   "a NULL default stores no value, so the NOT NULL is checked against every row",
		},
		{
			name:  "NOT NULL with a default that evaluates to NULL",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN folded int NOT NULL DEFAULT nullif(1, 1)`,
			want:  statement.AddColumnInPlaceScans,
			why:   "the default is evaluated once to NULL and stores no value",
		},
		{
			name:  "constant default with an inline check",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN checked int DEFAULT 1 CHECK (checked > 0)`,
			want:  statement.AddColumnInPlace,
			why:   "an inline CHECK scans the table but never rewrites it, so the probe leaves it out",
		},
		{
			name:  "stable date arithmetic default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN due timestamptz DEFAULT now() + interval '1 day'`,
			want:  statement.AddColumnInPlace,
			why:   "date and time arithmetic reads only the clock and the session's time zone, so it is evaluated once and stored",
		},
		{
			name:  "stable truncated clock default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN day timestamptz DEFAULT date_trunc('day', now())`,
			want:  statement.AddColumnInPlace,
			why:   "date_trunc on the clock is date and time arithmetic",
		},
		{
			name:  "stable default that reads a setting",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN path text DEFAULT current_setting('search_path')`,
			want:  statement.AddColumnDefaultNotProbed,
			why:   "a STABLE built-in other than date and time arithmetic can read data, so the default is never evaluated",
		},
		{
			name:  "domain without constraints",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN plain_domain %[1]s.plain_text DEFAULT 'x'`,
			want:  statement.AddColumnDefaultNotProbed,
			why:   "the default is coerced to a domain a user defined, whose checks would run on it, so it is never evaluated; the type alone adds in place",
		},
		{
			name:  "domain with a default of its own",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN inherits %[1]s.defaulted_text`,
			want:  statement.AddColumnInPlaceRunsUserCode,
			why:   "the column takes the domain's default, which the statement does not show",
		},
		{
			name:  "enum constant default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN level %[1]s.tier DEFAULT 'free'`,
			want:  statement.AddColumnInPlace,
			why:   "an enum's input reads only the catalog",
		},
		{
			name:  "enum array constant default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN levels %[1]s.tier[] DEFAULT '{}'`,
			want:  statement.AddColumnInPlace,
			why:   "an array of an enum is read like the enum",
		},
		{
			name:  "user function default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN once int DEFAULT %[1]s.one()`,
			want:  statement.AddColumnDefaultNotProbed,
			why:   "a user's function can read any table, so the default is never evaluated",
		},
		{
			name:  "check domain without a default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN bare_domain %[1]s.positive_int`,
			want:  statement.AddColumnTypeRewrites,
			why:   "the domain's check runs against every row, even for a NULL",
		},
		{
			name:  "check domain with a constant default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN domain_default %[1]s.positive_int DEFAULT 1`,
			want:  statement.AddColumnTypeRewrites,
			why:   "the domain's check runs against every row whatever the default",
		},
		{
			name:  "check domain with a stable default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN domain_stable %[1]s.positive_int DEFAULT length(current_user)`,
			want:  statement.AddColumnTypeRewrites,
			why:   "the default is never evaluated, since its domain is user code, but the domain alone rewrites",
		},
		{
			name:  "NOT NULL domain with a constant default",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN required %[1]s.required_text DEFAULT 'r'`,
			want:  statement.AddColumnTypeRewrites,
			why:   "a domain's NOT NULL is a constraint checked against every row",
		},
		{
			name:  "volatile default gen_random_uuid()",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN token uuid DEFAULT gen_random_uuid()`,
			want:  statement.AddColumnDefaultRewrites,
			why:   "a volatile default is computed for every row",
		},
		{
			name:  "volatile default clock_timestamp()",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN started timestamptz DEFAULT clock_timestamp()`,
			want:  statement.AddColumnDefaultRewrites,
			why:   "a volatile default is computed for every row",
		},
		{
			name:  "bigserial",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN seq bigserial`,
			want:  statement.AddColumnDefaultRewrites,
			why:   "serial is bigint with a nextval() default, which is volatile",
		},
		{
			name:  "identity",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN ident bigint GENERATED ALWAYS AS IDENTITY`,
			want:  statement.AddColumnDefaultRewrites,
			why:   "an identity draws every row's value from its sequence",
		},
		{
			name:  "unqualified type in the statement's schema",
			alter: `ALTER TABLE %[1]s.t ADD COLUMN bare positive_int DEFAULT 1`,
			want:  statement.AddColumnTypeRewrites,
			why:   "an unqualified type resolves in the statement's schema, as the native executor resolves it",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proofs := f.prove(t, tc.alter)
			require.Len(t, proofs, 1)
			for column, proof := range proofs {
				assert.Equal(t, tc.want, proof, "column %s: %s", column, tc.why)
			}
		})
	}
}

// A default that can read data is never evaluated by the proof, so it
// cannot read the target table under the statement's lock, nor any other
// table the engine's role can read, while the change is only planned. A
// user's function and a STABLE built-in such as table_to_xml are both such
// defaults, and the column is reported as not probed.
func TestAddColumnRewritesNeverEvaluatesADefaultThatCanReadData(t *testing.T) {
	f := newRewriteFixture(t)

	for column, alter := range map[string]string{
		"counted":  `ALTER TABLE %[1]s.t ADD COLUMN counted bigint DEFAULT %[1]s.row_count()`,
		"snapshot": `ALTER TABLE %[1]s.t ADD COLUMN snapshot xml DEFAULT table_to_xml('%[1]s.t'::regclass, true, false, '')`,
	} {
		assert.Equal(t, map[string]statement.AddColumnProof{
			column: statement.AddColumnDefaultNotProbed,
		}, f.prove(t, alter))
	}
}

// A default can be written to fail only when another table holds a value,
// which would turn the plan's answer, or its error, into a test of a guess
// against data the engine's role can read. The proof gives the same
// answer, and no error, whichever guess the default makes: a default that
// calls a STABLE reader is never evaluated, and one that calls a VOLATILE
// reader rewrites the table, which the server never evaluates on the
// empty probe table.
func TestAddColumnRewritesAnswerDoesNotDependOnDataADefaultReads(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `
		CREATE TABLE %[1]s.secrets (
			name  text PRIMARY KEY,
			value text NOT NULL
		)`)
	f.exec(t, `INSERT INTO %[1]s.secrets VALUES ('api_key', 'hunter2')`)

	readers := map[string]struct {
		read string
		want statement.AddColumnProof
	}{
		"stable reader": {
			read: `table_to_xml('%[1]s.secrets'::regclass, true, false, '')`,
			want: statement.AddColumnDefaultNotProbed,
		},
		"volatile reader": {
			read: `query_to_xml('SELECT value FROM %[1]s.secrets', true, false, '')`,
			want: statement.AddColumnDefaultRewrites,
		},
	}
	for name, reader := range readers {
		t.Run(name, func(t *testing.T) {
			for _, guess := range []string{"hunter2", "letmein"} {
				alter := `
					ALTER TABLE %[1]s.t
						ADD COLUMN guessed int
						DEFAULT (1 / (CASE WHEN position('` + guess + `' in ` + reader.read + `::text) > 0 THEN 0 ELSE 1 END))`
				assert.Equal(t, map[string]statement.AddColumnProof{"guessed": reader.want}, f.prove(t, alter), "guess %q", guess)
			}
		})
	}
}

// A VOLATILE default is never evaluated to prove the column rewrites the
// table: a sequence, which a rollback does not reset, is left as it was by
// a proof whose default draws from it.
func TestAddColumnRewritesNeverEvaluatesAVolatileDefault(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `CREATE SEQUENCE %[1]s.counter`)

	proofs := f.prove(t, `ALTER TABLE %[1]s.t ADD COLUMN drawn bigint DEFAULT nextval('%[1]s.counter')`)

	assert.Equal(t, map[string]statement.AddColumnProof{"drawn": statement.AddColumnDefaultRewrites}, proofs)
	var called bool
	require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf("SELECT is_called FROM %s.counter", f.schema)).Scan(&called))
	assert.False(t, called, "the proof drew a value from the sequence")
}

// A string literal of an array of a domain is converted while the
// statement is analyzed, which runs the domain's CHECK on what the literal
// spells, before the probe could read what the default calls. The probe
// stores the default with every string literal spelled as NULL, so the
// CHECK never runs, and a default that uses the domain is never evaluated.
// The same holds for a column whose own type is such an array. The CHECK
// draws from a sequence, which a rollback does not undo, to show it never
// ran.
func TestAddColumnRewritesNeverRunsADomainCheckOnADefaultsLiteral(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `CREATE SEQUENCE %[1]s.checked`)
	f.exec(t, `CREATE DOMAIN %[1]s.checked_text AS text CHECK (nextval('%[1]s.checked') > 0)`)

	proofs := f.prove(t, `
		ALTER TABLE %[1]s.t
			ADD COLUMN first text DEFAULT ('{x}'::%[1]s.checked_text[])[1]::text,
			ADD COLUMN cast_away text[] DEFAULT '{x}'::%[1]s.checked_text[],
			ADD COLUMN typed %[1]s.checked_text[] DEFAULT '{x}'`)

	assert.Equal(t, map[string]statement.AddColumnProof{
		"first":     statement.AddColumnDefaultNotProbed,
		"cast_away": statement.AddColumnDefaultNotProbed,
		"typed":     statement.AddColumnDefaultNotProbed,
	}, proofs)
	var called bool
	require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf("SELECT is_called FROM %s.checked", f.schema)).Scan(&called))
	assert.False(t, called, "the proof ran the domain's check")
}

// A column of a domain that declares a default, added with a default of
// its own, never takes the domain's: proving it never evaluates the
// domain's default, which here would fail on a setting the server does not
// have.
func TestAddColumnRewritesNeverEvaluatesADomainDefaultTheColumnReplaces(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `CREATE DOMAIN %[1]s.from_setting AS text DEFAULT current_setting('pgsprite.absent')`)

	proofs := f.prove(t, `ALTER TABLE %[1]s.t ADD COLUMN kind %[1]s.from_setting DEFAULT 'ok', ADD COLUMN stamp %[1]s.from_setting DEFAULT now()::text`)

	assert.Equal(t, map[string]statement.AddColumnProof{
		"kind":  statement.AddColumnDefaultNotProbed,
		"stamp": statement.AddColumnDefaultNotProbed,
	}, proofs)
}

// A default on a column of an extension's type, such as citext, converts the
// default to that type through the extension's input function, code the
// built-in catalog does not hold, so planning never evaluates it. A column of
// that type with no default of its own evaluates nothing and is still proven
// to run in place.
func TestAddColumnRewritesNeverEvaluatesADefaultOfAnExtensionType(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `CREATE EXTENSION citext SCHEMA %[1]s`)

	proofs := f.prove(t, `ALTER TABLE %[1]s.t ADD COLUMN email %[1]s.citext NOT NULL DEFAULT '', ADD COLUMN alias %[1]s.citext`)

	assert.Equal(t, map[string]statement.AddColumnProof{
		"email": statement.AddColumnDefaultNotProbed,
		"alias": statement.AddColumnInPlaceRunsUserCode,
	}, proofs)
}

// Array and row comparisons, and hashes, call the equality or hash
// function of the element type's default operator class, which the default
// itself never names. Once a user defines a default btree or hash operator
// class for an enum or a built-in type, the probe evaluates no default, even
// one it proves in place without it.
func TestAddColumnRewritesEvaluatesNoDefaultUnderAUserDefaultOperatorClass(t *testing.T) {
	f := newRewriteFixture(t)
	statementSQL := `ALTER TABLE %[1]s.t ADD COLUMN same boolean DEFAULT ARRAY['free'::%[1]s.tier] = ARRAY['paid'::%[1]s.tier]`
	require.Equal(t, map[string]statement.AddColumnProof{"same": statement.AddColumnInPlace}, f.prove(t, statementSQL))

	f.exec(t, `CREATE FUNCTION %[1]s.tier_hash(%[1]s.tier) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT 0'`)
	f.exec(t, `CREATE OPERATOR CLASS %[1]s.tier_hash_ops DEFAULT FOR TYPE %[1]s.tier USING hash AS OPERATOR 1 = (anyenum, anyenum), FUNCTION 1 %[1]s.tier_hash(%[1]s.tier)`)

	assert.Equal(t, map[string]statement.AddColumnProof{"same": statement.AddColumnDefaultNotProbed}, f.prove(t, statementSQL))
}

// A statement adding several columns is proved one column at a time, and
// a stored generated column gets no proof: the planner routes it by its
// generation alone. The live table is left exactly as it was.
func TestAddColumnRewritesProvesEachColumnOfOneStatement(t *testing.T) {
	f := newRewriteFixture(t)
	var filenodeBefore uint32
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT pg_relation_filenode($1::regclass)", f.schema+".t").Scan(&filenodeBefore))
	f.holdAccessExclusive(t)

	proofs := f.prove(t, `
		ALTER TABLE %[1]s.t
			ADD COLUMN plain int,
			ADD COLUMN domain_default %[1]s.positive_int DEFAULT 1,
			ADD COLUMN token uuid DEFAULT gen_random_uuid(),
			ADD COLUMN doubled bigint GENERATED ALWAYS AS (id * 2) STORED`)
	assert.Equal(t, map[string]statement.AddColumnProof{
		"plain":          statement.AddColumnInPlace,
		"domain_default": statement.AddColumnTypeRewrites,
		"token":          statement.AddColumnDefaultRewrites,
	}, proofs)

	var filenodeAfter uint32
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT pg_relation_filenode($1::regclass)", f.schema+".t").Scan(&filenodeAfter))
	assert.Equal(t, filenodeBefore, filenodeAfter)
	var columns int
	require.NoError(t, f.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM pg_attribute WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped",
		f.schema+".t").Scan(&columns))
	assert.Equal(t, 2, columns)
}

// A probe the server rejects is an error naming the column, never an answer
// either way.
func TestAddColumnRewritesSurfacesARejectedProbe(t *testing.T) {
	f := newRewriteFixture(t)

	_, err := preflight.AddColumnRewrites(t.Context(), f.pool, f.schema, "t",
		fmt.Sprintf(`ALTER TABLE %[1]s.t ADD COLUMN c %[1]s.no_such_type`, f.schema))
	require.Error(t, err)
	assert.NotErrorIs(t, err, preflight.ErrAddColumnProbeUnavailable)
	assert.Contains(t, err.Error(), `add column "c" of `)
	assert.Contains(t, err.Error(), `to the probe table`)
}

// A server that accepts no writes, as a hot standby does, cannot create
// the probe's temporary table, so whether the column rewrites the table
// is unknown. The proof fails with the typed error naming the fix rather
// than answering either way. A read-only session stands in for the
// standby: both refuse the CREATE with read_only_sql_transaction.
func TestAddColumnRewritesOnAServerThatAcceptsNoWrites(t *testing.T) {
	f := newRewriteFixture(t)
	dsn, err := url.Parse(f.url)
	require.NoError(t, err)
	query := dsn.Query()
	query.Set("default_transaction_read_only", "on")
	dsn.RawQuery = query.Encode()
	readOnly, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dsn.String()})
	require.NoError(t, err)
	t.Cleanup(readOnly.Close)

	_, err = preflight.AddColumnRewrites(t.Context(), readOnly, f.schema, "t",
		fmt.Sprintf(`ALTER TABLE %[1]s.t ADD COLUMN plain int`, f.schema))
	require.ErrorIs(t, err, preflight.ErrAddColumnProbeUnavailable)
	assert.Contains(t, err.Error(), "plan the change against the primary")
}

// A domain check that calls a function reading the live table is
// evaluated by the probe the way the real ALTER evaluates it, so it needs
// a lock another session may hold. The probe never waits for it: the
// column is unproven, which the planner keeps off the native path, and
// the proof returns at once. A default that calls such a function is never
// evaluated at all, so it needs no lock, and the column is reported as not
// probed.
func TestAddColumnRewritesNeverWaitsOnALock(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `
		CREATE FUNCTION %[1]s.max_id() RETURNS bigint
			STABLE LANGUAGE sql
			AS 'SELECT coalesce(max(id), 0) FROM %[1]s.t'`)
	f.exec(t, `
		CREATE FUNCTION %[1]s.below_max(v bigint) RETURNS boolean
			STABLE LANGUAGE sql
			AS 'SELECT v <= (SELECT coalesce(max(id), 0) + 10 FROM %[1]s.t)'`)
	f.exec(t, `CREATE DOMAIN %[1]s.bounded AS bigint CHECK (%[1]s.below_max(VALUE))`)
	f.holdAccessExclusive(t)

	t.Run("default reading the locked table", func(t *testing.T) {
		proofs := f.prove(t, `ALTER TABLE %[1]s.t ADD COLUMN high bigint DEFAULT %[1]s.max_id()`)
		assert.Equal(t, map[string]statement.AddColumnProof{"high": statement.AddColumnDefaultNotProbed}, proofs)
	})
	t.Run("domain check reading the locked table", func(t *testing.T) {
		proofs := f.prove(t, `ALTER TABLE %[1]s.t ADD COLUMN capped %[1]s.bounded DEFAULT 5`)
		assert.Equal(t, map[string]statement.AddColumnProof{"capped": statement.AddColumnUnproven}, proofs)
	})
}

// catalogLockedFixture is a database of the test's own holding schema.t
// (id bigint, with one row), while another session holds SHARE on
// pg_catalog.pg_depend, which creating any table writes to and no catalog
// read waits on. The database is the test's own because a catalog lock on
// a shared server would stall every other test on it. release ends the
// holding session.
func catalogLockedFixture(t *testing.T) (pool *pgxpool.Pool, schema string, release func()) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema = testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
			id bigint PRIMARY KEY
		);
		INSERT INTO %[1]s.t VALUES (1)`, schema))
	require.NoError(t, err)
	holder, err := pool.Begin(t.Context())
	require.NoError(t, err)
	release = func() {
		if err := holder.Rollback(context.WithoutCancel(t.Context())); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Logf("release the catalog lock: %v", err)
		}
	}
	t.Cleanup(release)
	_, err = holder.Exec(t.Context(), "LOCK TABLE pg_catalog.pg_depend IN SHARE MODE")
	require.NoError(t, err)
	return pool, schema, release
}

// Creating the probe table writes to the system catalogs, so a session
// holding a lock on one of them, as autovacuum does while it truncates a
// catalog, would make the probe wait. The probe never waits for it: each
// column is unproven, which the planner keeps off the native path, and the
// second column's probe still runs in the same transaction. Once the lock
// is gone the same statement is proved.
func TestAddColumnRewritesLeavesAColumnUnprovenWhileACatalogIsLocked(t *testing.T) {
	pool, schema, release := catalogLockedFixture(t)
	alter := fmt.Sprintf(`
		ALTER TABLE %[1]s.t
			ADD COLUMN note text DEFAULT 'x',
			ADD COLUMN seen bigint DEFAULT 0`, schema)
	_, err := statement.ParseOne(alter)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	proofs, err := preflight.AddColumnRewrites(ctx, pool, schema, "t", alter)
	require.NoError(t, err)
	assert.Equal(t, map[string]statement.AddColumnProof{
		"note": statement.AddColumnUnproven,
		"seen": statement.AddColumnUnproven,
	}, proofs)

	release()
	proofs, err = preflight.AddColumnRewrites(ctx, pool, schema, "t", alter)
	require.NoError(t, err)
	assert.Equal(t, map[string]statement.AddColumnProof{
		"note": statement.AddColumnInPlace,
		"seen": statement.AddColumnInPlace,
	}, proofs)
}

// An identity's SEQUENCE NAME in a permanent schema is left out of the
// probe, so the proof creates no sequence there.
func TestAddColumnRewritesCreatesNoSequenceInTheLiveSchema(t *testing.T) {
	f := newRewriteFixture(t)

	proofs := f.prove(t, `
		ALTER TABLE %[1]s.t
			ADD COLUMN ident bigint GENERATED ALWAYS AS IDENTITY (SEQUENCE NAME %[1]s.ident_seq)`)
	assert.Equal(t, map[string]statement.AddColumnProof{"ident": statement.AddColumnDefaultRewrites}, proofs)

	var sequences int
	require.NoError(t, f.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relkind = 'S'",
		f.schema).Scan(&sequences))
	assert.Zero(t, sequences, "the probe created a sequence in the live schema")
}

// An ADD COLUMN IF NOT EXISTS for a column the table already has is
// skipped by the server, so it gets no proof; one for a new column is
// proved like any other.
func TestAddColumnRewritesSkipsAColumnTheTableHas(t *testing.T) {
	f := newRewriteFixture(t)

	proofs := f.prove(t, `
		ALTER TABLE %[1]s.t
			ADD COLUMN IF NOT EXISTS note text DEFAULT 'x',
			ADD COLUMN IF NOT EXISTS fresh text DEFAULT 'x'`)
	assert.Equal(t, map[string]statement.AddColumnProof{"fresh": statement.AddColumnInPlace}, proofs)
}
