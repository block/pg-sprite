package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/lint"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A clean script still closes with the lint summary, so a run that checked
// the file never looks like one that did nothing. This is the renderer's
// own unit test — everything else asserts typed fields.
func TestLintCleanScriptPrintsTheCleanSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ok.sql")
	require.NoError(t, os.WriteFile(path,
		[]byte("CREATE INDEX CONCURRENTLY orders_user_id_idx ON orders (user_id);\n"), 0o600))

	var out strings.Builder
	err := (&LintCmd{Path: path}).runLint(strings.NewReader(""), &out)
	require.NoError(t, err)
	assert.Equal(t, "lint:\n  "+path+" — no findings\n", out.String())

	out.Reset()
	err = (&LintCmd{}).runLint(strings.NewReader("CREATE TABLE t (id int)"), &out)
	require.NoError(t, err)
	assert.Equal(t, "lint:\n  <stdin> — no findings\n", out.String())

	// A script of comments alone checked nothing, and says so.
	out.Reset()
	err = (&LintCmd{}).runLint(strings.NewReader("-- nothing to change yet\n"), &out)
	require.NoError(t, err)
	assert.Equal(t, "lint:\n  <stdin> — no statements\n", out.String())
}

// Under --json a clean script prints the empty report, not nothing, so a
// consumer always has a document to parse.
func TestLintCleanScriptJSONIsTheEmptyReport(t *testing.T) {
	var out strings.Builder
	err := (&LintCmd{JSON: true}).runLint(strings.NewReader(
		"CREATE INDEX CONCURRENTLY orders_user_id_idx ON orders (user_id);"), &out)
	require.NoError(t, err)
	var report lint.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, lint.EmptyReport(), report)
}

// lint shares the closed exit mapping: a script with an error-severity
// finding is a refusal (exit 2, like every other command's refusal, with no
// error line — the report already says why), while a script that cannot be
// read or parsed is an input error (exit 1, as migrate's unparsable
// statement is), and a clean or warnings-only script exits 0.
func TestLintExitCodes(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.sql")
	cases := []struct {
		name       string
		cmd        LintCmd
		script     string
		wantCode   int
		wantReport bool
	}{
		{
			name:     "clean script",
			script:   "CREATE INDEX CONCURRENTLY orders_user_id_idx ON orders (user_id);",
			wantCode: 0,
		},
		{
			name:     "warnings only: a blocking index build",
			script:   "CREATE INDEX orders_user_id_idx ON orders (user_id);",
			wantCode: 0,
		},
		{
			name:     "refused: an exclusion constraint the engine does not recognize",
			script:   "ALTER TABLE rooms ADD CONSTRAINT no_overlap EXCLUDE USING gist (room WITH =);",
			wantCode: verdict.ExitCodeRefused,
		},
		{
			name:       "unparsable script",
			script:     "CREATE TABEL t (id int);",
			wantCode:   exitFailed,
			wantReport: true,
		},
		{
			name:       "missing file",
			cmd:        LintCmd{Path: missing},
			wantCode:   exitFailed,
			wantReport: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			err := tc.cmd.runLint(strings.NewReader(tc.script), &out)
			code, report := exitStatus(err)
			assert.Equal(t, tc.wantCode, code, "err: %v", err)
			assert.Equal(t, tc.wantReport, report)
		})
	}
}

// Warning findings are reported but do not fail the command; only
// error-severity findings flip the exit code.
func TestLintWarningsPassErrorsFail(t *testing.T) {
	var out strings.Builder
	cmd := LintCmd{JSON: true}
	err := cmd.runLint(strings.NewReader("CREATE INDEX t_c_idx ON t (c)"), &out)
	require.NoError(t, err)

	out.Reset()
	err = cmd.runLint(strings.NewReader(
		"ALTER TABLE t ADD CONSTRAINT no_overlap EXCLUDE USING gist (room WITH =)"), &out)
	require.ErrorIs(t, err, ErrLintFindings)
	require.ErrorIs(t, err, verdict.ErrRefused)

	var report lint.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, lint.FormatVersion, report.FormatVersion)
	assert.Equal(t, 1, report.Errors)
	require.Len(t, report.Findings, 1)
	assert.Equal(t, lint.CodeUnsupportedOperation, report.Findings[0].Code)
}

func TestLintReadsFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "change.sql")
	require.NoError(t, os.WriteFile(path,
		[]byte("ALTER TABLE t DROP COLUMN legacy"), 0o600))

	var out strings.Builder
	cmd := LintCmd{Path: path, JSON: true}
	require.NoError(t, cmd.runLint(strings.NewReader(""), &out))

	var report lint.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	require.Len(t, report.Findings, 1)
	assert.Equal(t, lint.CodeDestructive, report.Findings[0].Code)
	assert.Equal(t, 1, report.Warnings)
}

// The text renderer leads each flagged statement with the conventional
// name:line:column: label so a reader can jump to the finding, and renders
// the findings in the same diagnostic grammar as the dry-run report. This
// is the renderer's own unit test — everything else asserts typed fields.
func TestLintTextFindingsCarryPositions(t *testing.T) {
	var out strings.Builder
	cmd := LintCmd{}
	err := cmd.runLint(strings.NewReader(
		"CREATE TABLE ok (id int);\nALTER TABLE t DROP COLUMN legacy;\n"), &out)
	require.NoError(t, err)
	assert.Equal(t, `<stdin>:2:1:
  ALTER TABLE t DROP COLUMN legacy;

warning[destructive]:
  DROP COLUMN legacy — discards live data or structure

docs:
  `+onlineDDLReferenceURL+`#destructive

lint:
  <stdin> — 1 finding, 0 errors, 1 warning
`, out.String())
}

// Two findings on the same statement share one statement header — the
// flagged SQL prints once, each finding as its own labeled entry beneath
// it. This is the renderer's own unit test — everything else asserts
// typed fields.
func TestLintTextGroupsFindingsByStatement(t *testing.T) {
	var out strings.Builder
	cmd := LintCmd{}
	err := cmd.runLint(strings.NewReader(
		"ALTER TABLE t DROP COLUMN a, DROP COLUMN b;\n"), &out)
	require.NoError(t, err)
	assert.Equal(t, 1,
		strings.Count(out.String(), "ALTER TABLE t DROP COLUMN a, DROP COLUMN b;"),
		"the flagged statement prints once per group, not once per finding")
	assert.Equal(t, 2, strings.Count(out.String(), "warning[destructive]:"))
}

// The suggestion block must leave an operator who runs the safer form by
// hand with a reachable reference and the recovery check they take on.
// This is the renderer's own unit test — everything else asserts typed
// fields.
func TestLintTextSuggestionCarriesExecutionCaveat(t *testing.T) {
	var out strings.Builder
	cmd := LintCmd{}
	err := cmd.runLint(strings.NewReader("CREATE INDEX i ON t (c);\n"), &out)
	require.NoError(t, err)
	assert.Contains(t, out.String(), onlineDDLReferenceURL,
		"the reference must be reachable from an installed build, not a repo path")
	assert.Contains(t, out.String(), "pg_index.indisvalid",
		"the caveat names the recovery check a manual run takes on")
}

// A CONCURRENTLY statement inside a BEGIN … COMMIT block names why the
// script fails there and how to fix it, and links its own reference
// section. This is the renderer's own unit test — everything else asserts
// typed fields.
func TestLintTextConcurrentInTransactionSaysHowToFixIt(t *testing.T) {
	var out strings.Builder
	cmd := LintCmd{}
	err := cmd.runLint(strings.NewReader("BEGIN;\nCREATE INDEX CONCURRENTLY i ON t (c);\nCOMMIT;\n"), &out)
	require.ErrorIs(t, err, ErrLintFindings)
	assert.Contains(t, out.String(), `<stdin>:2:1:
  CREATE INDEX CONCURRENTLY i ON t (c);

error[concurrent-in-transaction]:
  CREATE INDEX i — PostgreSQL refuses CONCURRENTLY inside a transaction
  block, so the script fails here and the block rolls back

help:
  run this statement on its own, outside the BEGIN … COMMIT block

docs:
  `+onlineDDLReferenceURL+`#concurrent-in-transaction
`)
}

// A VALIDATE CONSTRAINT in the same BEGIN … COMMIT block as the NOT VALID
// constraint it validates names why it blocks and how to fix it, and links
// its own reference section.
func TestLintTextValidateInTransactionSaysHowToFixIt(t *testing.T) {
	var out strings.Builder
	cmd := LintCmd{}
	err := cmd.runLint(strings.NewReader("BEGIN;\nALTER TABLE t ADD CONSTRAINT c CHECK (n > 0) NOT VALID;\nALTER TABLE t VALIDATE CONSTRAINT c;\nCOMMIT;\n"), &out)
	require.ErrorIs(t, err, ErrLintFindings)
	assert.Contains(t, out.String(), `<stdin>:3:1:
  ALTER TABLE t VALIDATE CONSTRAINT c;

warning[validate-in-transaction]:
  VALIDATE CONSTRAINT c — an earlier statement in this transaction block
  locked the table, and the validation scans every row while that lock is
  held until COMMIT

help:
  commit before this statement, so the validation runs in a transaction of
  its own and blocks neither reads nor writes

docs:
  `+onlineDDLReferenceURL+`#validate-in-transaction
`)
}

func TestLintParseFailureIsErrorNotFinding(t *testing.T) {
	var out strings.Builder
	cmd := LintCmd{}
	err := cmd.runLint(strings.NewReader("CREATE TABEL t (id int)"), &out)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrLintFindings)
	assert.NotErrorIs(t, err, verdict.ErrRefused, "invalid SQL is an input error, not a refusal")
	assert.Empty(t, out.String())
}

// lint --desired checks a desired schema file with the admission diff and
// migrate --desired run before they connect, offline: an admitted file is
// clean even though, read as a script, its row security is unrecognized and
// its index would block writes, and an enum type file is clean, while a
// domain file, a table file with an enum type in it, or a partitions file is
// refused with its class and exit 2 instead of passing or failing untyped.
func TestLintDesiredReportsTheAdmissionVerdict(t *testing.T) {
	const admitted = `CREATE TABLE documents (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 owner_id bigint NOT NULL
);
CREATE INDEX documents_owner_idx ON documents (owner_id);
ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
CREATE POLICY owners ON documents FOR ALL USING (owner_id = current_setting('app.user')::bigint);
`
	t.Run("admitted", func(t *testing.T) {
		var out strings.Builder
		require.ErrorIs(t, (&LintCmd{}).runLint(strings.NewReader(admitted), &out), ErrLintFindings,
			"read as a script, the file has error findings")

		out.Reset()
		require.NoError(t, (&LintCmd{Desired: true}).runLint(strings.NewReader(admitted), &out))
		assert.Equal(t, "lint:\n  <stdin> — no findings\n", out.String(),
			"an admitted file closes with the clean summary")

		out.Reset()
		require.NoError(t, (&LintCmd{Desired: true, JSON: true}).runLint(strings.NewReader(admitted), &out))
		var report lint.Report
		require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
		assert.Equal(t, lint.EmptyReport(), report)
	})

	t.Run("enum type", func(t *testing.T) {
		var out strings.Builder
		require.NoError(t, (&LintCmd{Desired: true}).runLint(strings.NewReader(
			"CREATE TYPE status AS ENUM ('active', 'closed');\n"), &out))
		assert.Equal(t, "lint:\n  <stdin> — no findings\n", out.String())
	})

	cases := []struct {
		name      string
		file      string
		class     verdict.Class
		owner     verdict.Owner
		statement string
	}{
		{
			name:      "domain file",
			file:      "CREATE DOMAIN account_email AS text;",
			class:     verdict.ClassNoOnlineSafetyProblem,
			owner:     verdict.OwnerDirectOperator,
			statement: "CREATE DOMAIN account_email AS text",
		},
		{
			name:      "table file with an enum type",
			file:      "CREATE TYPE status AS ENUM ('active', 'closed');\nCREATE TABLE accounts (id bigint PRIMARY KEY, status status);",
			class:     verdict.ClassNoOnlineSafetyProblem,
			owner:     verdict.OwnerDirectOperator,
			statement: "CREATE TYPE status AS ENUM ('active', 'closed')",
		},
		{
			name: "partitions file",
			file: `CREATE TABLE events (id int NOT NULL, at date NOT NULL) PARTITION BY RANGE (at);
CREATE TABLE events_2026 PARTITION OF events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');`,
			class:     verdict.ClassCapabilityBoundary,
			statement: "CREATE TABLE events_2026 PARTITION OF events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			err := (&LintCmd{Desired: true, JSON: true}).runLint(strings.NewReader(tc.file), &out)
			require.ErrorIs(t, err, verdict.ErrRefused)
			var v verdict.Verdict
			require.NoError(t, json.Unmarshal([]byte(out.String()), &v), out.String())
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, tc.class, v.Class)
			assert.Equal(t, tc.owner, v.Owner)
			assert.Equal(t, tc.statement, v.Statement)

			out.Reset()
			err = (&LintCmd{Desired: true}).runLint(strings.NewReader(tc.file), &out)
			require.ErrorIs(t, err, verdict.ErrRefused)
			assert.Contains(t, out.String(), tc.statement, "text mode prints the refusal verdict")
			assert.NotContains(t, out.String(), "no findings", "a refused file never reads as clean")
		})
	}

	t.Run("syntax error", func(t *testing.T) {
		var out strings.Builder
		err := (&LintCmd{Desired: true}).runLint(strings.NewReader("CREATE TABLE ("), &out)
		require.Error(t, err)
		assert.NotErrorIs(t, err, verdict.ErrRefused, "invalid SQL is an input error, not a refusal")
		assert.Empty(t, out.String())
	})
}
