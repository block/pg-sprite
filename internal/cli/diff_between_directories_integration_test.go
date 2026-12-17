//go:build integration

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/verdict"
)

// betweenDirectoriesSource is the schema a --source-dir run loads: an enum
// type, a table whose foreign key names a table whose path sorts after its
// own, that table, and an audit table no target file declares.
var betweenDirectoriesSource = map[string]string{
	"types/status.sql": "CREATE TYPE status AS ENUM ('new', 'shipped');\n",
	"tables/accounts.sql": `CREATE TABLE accounts (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (id),
    status status NOT NULL
);
`,
	"tables/users.sql": `CREATE TABLE users (
    id bigint PRIMARY KEY,
    email text NOT NULL
);
`,
	"tables/audit.sql": `CREATE TABLE audit (
    id bigint PRIMARY KEY
);
`,
}

// betweenDirectoriesTarget is what the run plans toward: the type gains the
// label 'paid', accounts is unchanged, users gains a column, and audit has
// no file.
var betweenDirectoriesTarget = map[string]string{
	"types/status.sql": "CREATE TYPE status AS ENUM ('new', 'paid', 'shipped');\n",
	"tables/accounts.sql": `CREATE TABLE accounts (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (id),
    status status NOT NULL
);
`,
	"tables/users.sql": `CREATE TABLE users (
    id bigint PRIMARY KEY,
    email text NOT NULL,
    name text
);
`,
}

// scratchDatabases lists the databases on the server whose names a
// --source-dir run gives its scratch databases.
func scratchDatabases(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), "SELECT datname FROM pg_catalog.pg_database WHERE starts_with(datname, $1) ORDER BY datname", scratchDatabasePrefix)
	require.NoError(t, err)
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

// Two directories of schema files are diffed without a database that holds
// either: the source schema is loaded into a scratch database on the
// --scratch-url server, the foreign key to a table loaded later included, and
// each target file is planned against it as a --desired directory run plans
// against a live database. The table only the source declares is named,
// with no drop planned for it, and the scratch database is gone when the
// run ends, in both the JSON and the text format.
func TestDiffSourceDirPlansTheTargetAgainstTheSourceOnAScratchDatabase(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: scratchURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	before := scratchDatabases(t, admin)

	source := writeDesiredTree(t, betweenDirectoriesSource)
	target := writeDesiredTree(t, betweenDirectoriesTarget)
	diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchURL: scratchURL, Schema: "public", JSON: true}

	var out strings.Builder
	err = diff.run(t.Context(), &out)
	require.NoError(t, err, out.String())

	var report struct {
		directoryReportForTest
		SourceDirectory string   `json:"source_directory"`
		SourceOnly      []string `json:"source_only"`
	}
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, target, report.Directory)
	assert.Equal(t, source, report.SourceDirectory)
	assert.Equal(t, []string{"table audit"}, report.SourceOnly)
	assert.Equal(t, desiredTally{Files: 3, Changes: 2, NoChanges: 1}, report.Summary)
	require.Len(t, report.Files, 3)
	assert.Equal(t, filepath.Join(target, "types", "status.sql"), report.Files[0].Path)
	assert.Equal(t, filepath.Join(target, "tables", "accounts.sql"), report.Files[1].Path)
	assert.Equal(t, filepath.Join(target, "tables", "users.sql"), report.Files[2].Path)
	for _, f := range report.Files {
		assert.Empty(t, f.Error, f.Path)
	}

	var typePlan, accountsPlan, usersPlan plan.Report
	require.NoError(t, json.Unmarshal(report.Files[0].Result, &typePlan))
	require.Len(t, typePlan.Statements, 1)
	assert.Equal(t, "ALTER TYPE public.status ADD VALUE 'paid' BEFORE 'shipped'", typePlan.Statements[0].SQL)
	require.NoError(t, json.Unmarshal(report.Files[1].Result, &accountsPlan))
	assert.Empty(t, accountsPlan.Statements)
	require.NoError(t, json.Unmarshal(report.Files[2].Result, &usersPlan))
	require.Len(t, usersPlan.Statements, 1)
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN name text", usersPlan.Statements[0].SQL)

	assert.Equal(t, before, scratchDatabases(t, admin), "the run drops the scratch database it created")

	diff.JSON = false
	out.Reset()
	require.NoError(t, diff.run(t.Context(), &out))
	text := out.String()
	assert.True(t, strings.HasPrefix(text, "source directory: "+source+"\n  loaded into a scratch database, which each plan below reads as the live schema\n"), text)
	assert.Contains(t, text, "source only:\n  table audit: no target file declares it, and diff plans no drop.\n")
	assert.Contains(t, text, "3 files: 2 with changes, 1 with no changes, 0 refused, 0 errors")
	assert.Less(t, strings.Index(text, "source only:"), strings.Index(text, "summary:"))
	assert.Equal(t, before, scratchDatabases(t, admin))
}

// The first schema files of a project are planned against an empty source:
// a source directory with no .sql file, or none left after --exclude, loads
// nothing, and every target file is planned as new.
func TestDiffSourceDirPlansTheTargetAgainstAnEmptySource(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	target := writeDesiredTree(t, map[string]string{"tables/users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n"})
	excluded := writeDesiredTree(t, map[string]string{"legacy/users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n"})
	for _, tc := range []struct {
		name    string
		source  string
		exclude []string
	}{
		{"no sql file", t.TempDir(), nil},
		{"every file excluded", excluded, []string{"legacy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diff := &DiffCmd{SourceDir: tc.source, TargetDir: target, ScratchURL: scratchURL, Schema: "public", Exclude: tc.exclude, JSON: true}
			var out strings.Builder
			require.NoError(t, diff.run(t.Context(), &out), out.String())
			var report struct {
				directoryReportForTest
				SourceOnly []string `json:"source_only"`
			}
			require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
			assert.Empty(t, report.SourceOnly)
			assert.Equal(t, desiredTally{Files: 1, Changes: 1}, report.Summary)
			require.Len(t, report.Files, 1)
			var usersPlan plan.Report
			require.NoError(t, json.Unmarshal(report.Files[0].Result, &usersPlan))
			require.Len(t, usersPlan.Statements, 1)
			assert.Contains(t, usersPlan.Statements[0].SQL, "CREATE TABLE public.users")
		})
	}
}

// Source files load under the search_path an apply runs them under: --schema
// first, then public. So a source file for a non-public schema can name a
// type that only public holds, such as one an extension in template1
// installs, and loads as it would apply on a live database. The server is a
// dedicated one, since the type is created in its template1.
func TestDiffSourceDirLoadsASourceFileThatNamesATypeInPublic(t *testing.T) {
	scratchURL := testutil.StartPostgresWithSettings(t)
	template, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: scratchURL, Database: "template1"})
	require.NoError(t, err)
	_, err = template.Exec(t.Context(), "CREATE DOMAIN public.email_address AS text")
	template.Close()
	require.NoError(t, err)

	const users = "CREATE TABLE users (id bigint PRIMARY KEY, email email_address);\n"
	source := writeDesiredTree(t, map[string]string{"users.sql": users})
	target := writeDesiredTree(t, map[string]string{"users.sql": users})
	diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchURL: scratchURL, Schema: "app", JSON: true}
	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out), out.String())
	var report directoryReportForTest
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, desiredTally{Files: 1, NoChanges: 1}, report.Summary)
}

// A source file that fails to load fails the run, and the scratch database
// the run created is dropped all the same.
func TestDiffSourceDirDropsTheScratchDatabaseWhenTheSourceFailsToLoad(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: scratchURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	before := scratchDatabases(t, admin)

	source := writeDesiredTree(t, map[string]string{"orders.sql": "CREATE TABLE orders (id bigint PRIMARY KEY, customer_id bigint REFERENCES customers (id));\n"})
	target := writeDesiredTree(t, map[string]string{"orders.sql": "CREATE TABLE orders (id bigint PRIMARY KEY);\n"})
	diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchURL: scratchURL, Schema: "public"}
	var out strings.Builder
	err = diff.run(t.Context(), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "load source file "+filepath.Join(source, "orders.sql")+" into the scratch database")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, sqlstateUndefinedTable, pgErr.Code)
	assert.Equal(t, before, scratchDatabases(t, admin))
}

// An interrupted run still drops its scratch database: the drop runs on a
// context of its own, so the cancelled context of the run does not stop it.
func TestScratchDatabaseDropsAfterTheRunIsInterrupted(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: scratchURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	before := scratchDatabases(t, admin)

	ctx, cancel := context.WithCancel(t.Context())
	scratch, err := createScratchDatabase(ctx, dbconn.Config{URL: scratchURL}, "the --scratch-url server")
	require.NoError(t, err)
	assert.Contains(t, scratchDatabases(t, admin), scratch.name)
	cancel()
	require.NoError(t, scratch.drop(ctx))
	assert.Equal(t, before, scratchDatabases(t, admin))
}

// A partitions file loads into the scratch database after its parent's
// table file, and the target's partitions file is planned against the
// partitions the source declares, as against a live database: only the
// partition the source lacks is created.
func TestDiffSourceDirPlansAPartitionsFileAgainstTheSourcePartitions(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	const parent = "CREATE TABLE metrics (id bigint NOT NULL, at date NOT NULL, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);\n"
	const p2026 = "CREATE TABLE metrics_2026 PARTITION OF metrics FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');\n"
	const p2027 = "CREATE TABLE metrics_2027 PARTITION OF metrics FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');\n"
	source := writeDesiredTree(t, map[string]string{"tables/metrics.sql": parent, "partitions/metrics.sql": p2026})
	target := writeDesiredTree(t, map[string]string{"tables/metrics.sql": parent, "partitions/metrics.sql": p2026 + p2027})
	diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchURL: scratchURL, Schema: "public", JSON: true}

	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out), out.String())
	var report struct {
		directoryReportForTest
		SourceOnly []string `json:"source_only"`
	}
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Empty(t, report.SourceOnly)
	assert.Equal(t, desiredTally{Files: 2, Changes: 1, NoChanges: 1}, report.Summary)
	require.Len(t, report.Files, 2)
	assert.Equal(t, filepath.Join(target, "tables", "metrics.sql"), report.Files[0].Path)
	assert.Equal(t, filepath.Join(target, "partitions", "metrics.sql"), report.Files[1].Path)
	var partitionsPlan plan.Report
	require.NoError(t, json.Unmarshal(report.Files[1].Result, &partitionsPlan))
	var created []string
	for _, st := range partitionsPlan.Statements {
		created = append(created, st.SQL)
	}
	require.NotEmpty(t, created)
	assert.Contains(t, strings.Join(created, "\n"), "metrics_2027")
	assert.NotContains(t, strings.Join(created, "\n"), "metrics_2026")
}

// A target file the plan refuses is refused in its own section, as in a
// --desired directory run, and the run exits 2 and still drops its scratch
// database.
func TestDiffSourceDirRefusesATargetFileAndDropsTheScratchDatabase(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: scratchURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	before := scratchDatabases(t, admin)

	source := writeDesiredTree(t, map[string]string{"users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n"})
	target := writeDesiredTree(t, map[string]string{
		"users.sql":       "CREATE TABLE users (id bigint PRIMARY KEY);\n",
		"seeds/users.sql": "INSERT INTO users (id) VALUES (1);\n",
	})
	diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchURL: scratchURL, Schema: "public"}
	var out strings.Builder
	err = diff.run(t.Context(), &out)
	code, _ := exitStatus(err)
	assert.Equal(t, verdict.ExitCodeRefused, code, out.String())
	assert.Contains(t, out.String(), "2 files: 0 with changes, 1 with no changes, 1 refused, 0 errors")
	assert.Equal(t, before, scratchDatabases(t, admin))
}

// The scratch database's tables are empty, so a target file that adds a
// NOT NULL column with no default plans as metadata-only by default. A
// project whose tables hold rows passes --assume-tables-hold-rows, and the
// add is refused with not-null-without-default, as a plan against its
// populated database refuses it. A file that declares row security is
// planned the same way.
func TestDiffSourceDirAssumingRowsRefusesANotNullColumnWithoutDefault(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	for name, rowSecurity := range map[string]string{
		"plain file":        "",
		"row-security file": "ALTER TABLE users ENABLE ROW LEVEL SECURITY;\n",
	} {
		t.Run(name, func(t *testing.T) {
			source := writeDesiredTree(t, map[string]string{"users.sql": `CREATE TABLE users (
    id bigint PRIMARY KEY
);
` + rowSecurity})
			target := writeDesiredTree(t, map[string]string{"users.sql": `CREATE TABLE users (
    id bigint PRIMARY KEY,
    tier text NOT NULL
);
` + rowSecurity})
			diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchURL: scratchURL, Schema: "public", JSON: true}

			var out strings.Builder
			require.NoError(t, diff.run(t.Context(), &out), out.String())
			assert.Equal(t, planner.ReasonMetadataOnly, onlyDecision(t, out.String()).Reason, "the scratch table is empty")

			diff.AssumeTablesHoldRows = true
			out.Reset()
			err := diff.run(t.Context(), &out)
			code, _ := exitStatus(err)
			assert.Equal(t, verdict.ExitCodeRefused, code, out.String())
			assert.Equal(t, planner.ReasonNotNullWithoutDefault, onlyDecision(t, out.String()).Reason)
		})
	}
}

// onlyDecision is the one decision of the one statement in the one file of
// a --source-dir run's JSON report, which adds tier to public.users.
func onlyDecision(t *testing.T, out string) planner.Decision {
	t.Helper()
	var report directoryReportForTest
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	require.Len(t, report.Files, 1)
	var usersPlan plan.Report
	require.NoError(t, json.Unmarshal(report.Files[0].Result, &usersPlan))
	require.Len(t, usersPlan.Statements, 1)
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN tier text NOT NULL", usersPlan.Statements[0].SQL)
	require.Len(t, usersPlan.Statements[0].Decisions, 1)
	return usersPlan.Statements[0].Decisions[0]
}

// A --scratch-url role that cannot create a database is told what to grant,
// and the run creates nothing.
func TestDiffSourceDirExplainsAPlanRoleWithoutCreateDB(t *testing.T) {
	scratchURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: scratchURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	_, err = admin.Exec(t.Context(), "CREATE ROLE planner_without_createdb LOGIN PASSWORD 'planner' NOCREATEDB")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(context.WithoutCancel(t.Context()), "DROP ROLE IF EXISTS planner_without_createdb")
		assert.NoError(t, err)
	})
	u, err := url.Parse(scratchURL)
	require.NoError(t, err)
	u.User = url.UserPassword("planner_without_createdb", "planner")
	before := scratchDatabases(t, admin)

	files := map[string]string{"users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n"}
	diff := &DiffCmd{SourceDir: writeDesiredTree(t, files), TargetDir: writeDesiredTree(t, files), ScratchURL: u.String(), Schema: "public"}
	var out strings.Builder
	err = diff.run(t.Context(), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the role of the --scratch-url server cannot create the scratch database. Grant it CREATEDB")
	assert.Empty(t, out.String())
	assert.Equal(t, before, scratchDatabases(t, admin))
}

// testScratchVersion is the --scratch-version the embedded-server tests
// start: the major under test, so the CI matrix runs every pinned build of
// its platform.
func testScratchVersion(t *testing.T) int {
	t.Helper()
	major, err := strconv.Atoi(testutil.PGVersion())
	require.NoError(t, err, "PG_VERSION must be a PostgreSQL major number")
	return major
}

// With no --scratch-url, a --source-dir run starts an embedded PostgreSQL
// of the --scratch-version major for itself, plans on it as it plans on a
// server of the operator's own, and stops it when the run ends. Nothing the
// server wrote is left in the temporary directory.
func TestDiffSourceDirPlansOnAnEmbeddedServerWhenNoScratchURLIsGiven(t *testing.T) {
	source := writeDesiredTree(t, betweenDirectoriesSource)
	target := writeDesiredTree(t, betweenDirectoriesTarget)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchVersion: testScratchVersion(t), Schema: "public", JSON: true}

	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out), out.String())

	var report struct {
		directoryReportForTest
		SourceOnly []string `json:"source_only"`
	}
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), "the report is all the run writes: %s", out.String())
	assert.Equal(t, []string{"table audit"}, report.SourceOnly)
	assert.Equal(t, desiredTally{Files: 3, Changes: 2, NoChanges: 1}, report.Summary)
	require.Len(t, report.Files, 3)
	var usersPlan plan.Report
	require.NoError(t, json.Unmarshal(report.Files[2].Result, &usersPlan))
	require.Len(t, usersPlan.Statements, 1)
	assert.Equal(t, "ALTER TABLE public.users ADD COLUMN name text", usersPlan.Statements[0].SQL)

	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, left, "the run removes the embedded server's files and log")
}

// An embedded server that fails to start fails the run with the cause and
// the way around it, and leaves nothing it wrote in the temporary
// directory: neither its own directory nor the module's log file.
func TestStartScratchServerCleansUpAFailedStart(t *testing.T) {
	cacheDir, err := scratchBinaryCacheDir()
	require.NoError(t, err)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	var log strings.Builder
	server, err := startScratchServer(t.Context(), scratchServerOptions{
		major:      testScratchVersion(t),
		cacheDir:   cacheDir,
		repository: scratchBinaryRepository,
		client:     http.DefaultClient,
		log:        &log,
		notice:     io.Discard,
		settings:   map[string]string{"shared_buffers": "not-a-size"},
	})
	require.Error(t, err, log.String())
	assert.Nil(t, server)
	var startErr *scratchServerStartError
	require.ErrorAs(t, err, &startErr)
	assert.Equal(t, 1, startErr.attempts, "a failure on a free port is not retried")
	assert.Contains(t, err.Error(), "or pass --scratch-url to plan on a server of your own")
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, left, "a failed start removes the server's files and log")
}
