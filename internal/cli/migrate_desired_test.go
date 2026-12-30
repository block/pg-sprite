package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func desiredCommand(t *testing.T, url, schema, sql string, args ...string) *MigrateCmd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "documents.sql")
	require.NoError(t, os.WriteFile(path, []byte(sql), 0600))
	root := New("test")
	parser, err := kong.New(root, kong.Vars{"version": "test"})
	require.NoError(t, err)
	argv := []string{"migrate", "--url", url, "--schema", schema, "--desired", path, "--json"}
	_, err = parser.Parse(append(argv, args...))
	require.NoError(t, err)
	return &root.Migrate
}

func TestMigrateDesiredRejectsConflictingInputs(t *testing.T) {
	for _, args := range [][]string{
		{"--alter", "ALTER TABLE documents ADD COLUMN body text"},
		{"--force", "public.documents"},
		{"--accept-blocking", "public.documents", "--statement-timeout", "1s"},
	} {
		t.Run(args[0], func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "documents.sql")
			require.NoError(t, os.WriteFile(file, []byte("CREATE TABLE documents (id int PRIMARY KEY);"), 0600))
			root := New("test")
			parser, err := kong.New(root, kong.Vars{"version": "test"})
			require.NoError(t, err)
			_, err = parser.Parse(append([]string{"migrate", "--url", "postgres://localhost/test", "--desired", file}, args...))
			require.Error(t, err)
		})
	}
}

func TestMigrateDesiredRejectsInvalidDeclarationBeforeConnecting(t *testing.T) {
	cmd := desiredCommand(t, "postgres://localhost:1/test", "public", `CREATE TABLE documents (
 id int PRIMARY KEY
 );
 CREATE POLICY readers ON documents FOR SELECT USING (true);`)
	var out strings.Builder
	require.Error(t, cmd.run(t.Context(), &out))
	assert.Empty(t, out.String())
}

func TestMigrateDesiredWriterFailure(t *testing.T) {
	cmd := MigrateCmd{JSON: true}
	want := errors.New("closed output")
	err := cmd.emit(failingDesiredWriter{want}, verdict.Verdict{Table: "public.documents", Outcome: verdict.OutcomeExecuted,
		ExecutedSQL: []string{}, Detail: "already converged: row security matches; nothing to run"})
	require.ErrorIs(t, err, want)
}

type failingDesiredWriter struct{ err error }

func (w failingDesiredWriter) Write([]byte) (int, error) { return 0, w.err }

func TestMigrateRequiresOneInput(t *testing.T) {
	root := New("test")
	parser, err := kong.New(root, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = parser.Parse([]string{"migrate", "--url", "postgres://localhost/test"})
	require.EqualError(t, err, "migrate: provide exactly one of --alter, --desired, or --drop-table")
}

func TestMigrateAlterRejectsSchemaFlag(t *testing.T) {
	root := New("test")
	parser, err := kong.New(root, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = parser.Parse([]string{"migrate", "--url", "postgres://localhost/test", "--alter", "ALTER TABLE documents ADD COLUMN body text", "--schema", "app"})
	require.EqualError(t, err, "migrate: --schema requires --desired; qualify the table in --alter instead")
}

func TestMigrateAlterRejectsExtensionSchemaFlag(t *testing.T) {
	root := New("test")
	parser, err := kong.New(root, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = parser.Parse([]string{"migrate", "--url", "postgres://localhost/test", "--alter", "ALTER TABLE documents ADD COLUMN email citext", "--extension-schema", "extensions"})
	require.EqualError(t, err, "migrate: --extension-schema requires --desired; qualify extension names in --alter instead")
}

// --extension-schema is refused before connecting when it names a schema
// that cannot hold an extension, whether or not the file declares row
// security; the port refuses every connection, so reaching it would fail
// differently.
func TestMigrateDesiredRefusesExtensionSchemaBeforeConnecting(t *testing.T) {
	for name, tc := range map[string]struct {
		sql, schema, want string
	}{
		"row security": {
			sql: `CREATE TABLE documents (id int PRIMARY KEY, email citext);
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;`,
			schema: "pg_toast",
			want:   `--extension-schema: invalid extension schema: "pg_toast" is a system schema`,
		},
		"system schema": {
			sql:    "CREATE TABLE documents (id int PRIMARY KEY, email citext);",
			schema: "pg_catalog",
			want:   `--extension-schema: invalid extension schema: "pg_catalog" is a system schema`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := desiredCommand(t, "postgres://localhost:1/test", "public", tc.sql, "--extension-schema", tc.schema)
			var out strings.Builder
			err := cmd.run(t.Context(), &out)
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, out.String())
		})
	}
}

// A desired file refused before anything was planned has no statement
// verdict, so the text summary itself names the reason, class, owner, and
// cause a consumer routes the refusal by.
func TestDesiredTextSummaryShowsAWholeRunRefusalsClass(t *testing.T) {
	result := migrate.DesiredResult{
		Outcome: verdict.OutcomeRefused,
		Reason:  verdict.ReasonUnsupportedStatement,
		Class:   verdict.ClassNoOnlineSafetyProblem,
		Owner:   verdict.OwnerDirectOperator,
		Detail:  "table storage parameters differ; nothing was planned or executed",
	}
	var out strings.Builder
	require.NoError(t, writeDesiredSummary(&out, palette{}, result))
	assert.Equal(t, "refused (unsupported-statement)\n"+
		"  class:  no-online-safety-problem\n"+
		"  owner:  direct-operator\n"+
		"  detail: table storage parameters differ; nothing was planned or executed\n", out.String())

	out.Reset()
	executed := migrate.DesiredResult{Outcome: verdict.OutcomeExecuted, Detail: "converged"}
	require.NoError(t, writeDesiredSummary(&out, palette{}, executed))
	assert.Equal(t, "executed-natively: converged\n", out.String())
}

func TestMigrateAlterRejectsForeignKeySchemaFlag(t *testing.T) {
	root := New("test")
	parser, err := kong.New(root, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = parser.Parse([]string{"migrate", "--url", "postgres://localhost/test", "--alter", "ALTER TABLE documents ADD COLUMN body text", "--foreign-key-schema", "auth"})
	require.EqualError(t, err, "migrate: --foreign-key-schema requires --desired; --alter runs a qualified reference as written")
}

// --foreign-key-schema is refused before connecting for a desired file that
// cannot declare a foreign key, rather than ignored; the port refuses every
// connection, so reaching it would fail differently.
func TestDesiredFileWithoutForeignKeysRefusesForeignKeySchema(t *testing.T) {
	for name, tc := range map[string]struct{ sql, want string }{
		"enum type": {
			sql:  "CREATE TYPE mood AS ENUM ('happy', 'sad');",
			want: "--foreign-key-schema does not apply to an enum type file, which declares no foreign key",
		},
		"partitions": {
			sql: `CREATE TABLE events_2026_01 PARTITION OF events
	FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');`,
			want: "--foreign-key-schema does not apply to a partitions file, which declares no foreign key",
		},
	} {
		t.Run("migrate "+name, func(t *testing.T) {
			var out strings.Builder
			err := desiredCommand(t, "postgres://localhost:1/test", "public", tc.sql, "--foreign-key-schema", "auth").run(t.Context(), &out)
			require.EqualError(t, err, tc.want)
			assert.Empty(t, out.String())
		})
		t.Run("diff "+name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "schema.sql")
			require.NoError(t, os.WriteFile(path, []byte(tc.sql), 0600))
			root := New("test")
			parser, err := kong.New(root, kong.Vars{"version": "test"})
			require.NoError(t, err)
			_, err = parser.Parse([]string{"diff", "--url", "postgres://localhost:1/test", "--desired", path, "--foreign-key-schema", "auth"})
			require.NoError(t, err)
			var out strings.Builder
			require.EqualError(t, root.Diff.run(t.Context(), &out), tc.want)
			assert.Empty(t, out.String())
		})
	}
}

// A partitions file only ever creates partitions, so --allow-destructive
// has nothing to acknowledge and is refused before connecting, in the dry
// run and the run alike; the port refuses every connection, so reaching it
// would fail differently.
func TestDesiredPartitionsFileRefusesAllowDestructive(t *testing.T) {
	const partitions = `CREATE TABLE events_2026_01 PARTITION OF events
	FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');`
	for name, dryRun := range map[string]bool{"dry run": true, "run": false} {
		t.Run(name, func(t *testing.T) {
			cmd := desiredCommand(t, "postgres://localhost:1/test", "public", partitions,
				"--allow-destructive", "public.events", "--expect-fingerprint", "sha256:reviewed")
			cmd.DryRun = dryRun
			var out strings.Builder
			err := cmd.run(t.Context(), &out)
			require.EqualError(t, err, "--allow-destructive does not apply to a partitions file: a run only creates partitions, and no plan drops one")
			assert.Empty(t, out.String())
		})
	}
}

// The resume a desired-state dry run marks keeps the derived plan's
// fingerprint, which the run pins, only when the router already routed the
// statement to copy-and-swap. A first statement planned to run natively
// would change what the fingerprint covers, so marking it is an invariant
// violation rather than a plan whose fingerprint disagrees with its own
// statements. Marking changes copies: the caller's plan, the advice in its
// decisions included, stays as it was.
func TestResumeDesiredPlanKeepsTheFingerprintTheRunPins(t *testing.T) {
	const retype = "ALTER TABLE app.orders ALTER COLUMN qty TYPE bigint"
	resume := plan.Resume{Phase: "catching_up", Mode: plan.ResumeLive}
	derived := func(st plan.Statement) plan.Report {
		r := plan.NewReport(plan.SourceDiff)
		r.Schema, r.Table = "app", "orders"
		r.Disposition = router.DispositionExecute
		r.Statements = []plan.Statement{st}
		r.Fingerprint = r.ComputeFingerprint()
		return r
	}

	copySwap := derived(plan.Statement{
		SQL:         retype,
		Route:       planner.RouteCopyAndSwap,
		Backend:     router.BackendCopyAndSwap,
		Disposition: router.DispositionExecute,
		Decisions:   []planner.Decision{{Operation: "alter-column-type", SaferSQL: []string{retype}}},
	})
	marked, err := resumeDesiredPlan(copySwap, resume)
	require.NoError(t, err)
	assert.Equal(t, &resume, marked.Statements[0].Resumes)
	assert.Equal(t, copySwap.Fingerprint, marked.Fingerprint)
	assert.Empty(t, marked.Statements[0].Decisions[0].SaferSQL, "the resume withdraws the safer advice")
	assert.Equal(t, []string{retype}, copySwap.Statements[0].Decisions[0].SaferSQL, "the caller's decisions are unchanged")
	assert.Nil(t, copySwap.Statements[0].Resumes, "the caller's statement is unchanged")

	native := derived(plan.Statement{
		SQL:         retype,
		Route:       planner.RouteNative,
		Backend:     router.BackendNative,
		Disposition: router.DispositionExecute,
		ExecSQL:     []string{retype},
		Execution:   planner.ExecutionAutocommit,
	})
	_, err = resumeDesiredPlan(native, resume)
	require.ErrorIs(t, err, executor.ErrInvariantViolation)
}
