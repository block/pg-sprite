package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/lint"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A developer checks a whole schema directory before pushing, with no
// database: each file gets the admission lint --desired gives it, in load
// order, under a header naming the file and its kind, and the summary
// counts the outcomes. The seed file is refused, so the run exits 2.
func TestLintSourceDirChecksEveryFileInLoadOrder(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"tables/orders.sql": "CREATE TABLE orders (id bigint PRIMARY KEY, status order_status NOT NULL);",
		"types/status.sql":  "CREATE TYPE order_status AS ENUM ('new', 'paid');",
		"seeds/orders.sql":  "INSERT INTO orders VALUES (1, 'new');",
	})
	var out strings.Builder
	err := (&LintCmd{SourceDir: root}).runLint(strings.NewReader(""), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	text := out.String()
	types := strings.Index(text, "desired file: "+filepath.Join(root, "types/status.sql")+" (enum_type)")
	tables := strings.Index(text, "desired file: "+filepath.Join(root, "tables/orders.sql")+" (table)")
	seeds := strings.Index(text, "desired file: "+filepath.Join(root, "seeds/orders.sql")+" (unsupported)")
	require.True(t, types >= 0 && tables > types && seeds > tables, "enum types, then tables, then the refused file:\n%s", text)
	assert.Contains(t, text, filepath.Join(root, "tables/orders.sql")+" — no findings")
	assert.True(t, strings.HasSuffix(text, "summary:\n  3 files: 2 clean, 1 refused, 0 errors\n"), text)
}

// Two files that declare one object fail the run before any file is
// checked, as they fail diff --desired DIR, and the error names every such
// file: no single-file check can see the clash.
func TestLintSourceDirFailsAnObjectDeclaredTwice(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"a/users.sql":    "CREATE TABLE users (id bigint PRIMARY KEY);",
		"b/users.sql":    "CREATE TABLE users (id bigint PRIMARY KEY, email text);",
		"a/status.sql":   "CREATE TYPE status AS ENUM ('new');",
		"b/status.sql":   "CREATE TYPE status AS ENUM ('new', 'old');",
		"c/accounts.sql": "CREATE TABLE accounts (id bigint PRIMARY KEY);",
	})
	var out strings.Builder
	err := (&LintCmd{SourceDir: root, JSON: true}).runLint(strings.NewReader(""), &out)
	require.Error(t, err)
	require.NotErrorIs(t, err, verdict.ErrRefused, "a duplicate is an input error, not a refusal")
	assert.EqualError(t, err, "a desired directory declares each object in one file, and status is declared by "+
		filepath.Join(root, "a/status.sql")+", "+filepath.Join(root, "b/status.sql")+"; users is declared by "+
		filepath.Join(root, "a/users.sql")+", "+filepath.Join(root, "b/users.sql")+
		"; keep one file per object, or --exclude the others")
	assert.Empty(t, out.String(), "the run fails before it checks any file")
}

// The --json document holds each file's own lint --desired document: the
// empty lint report for a clean file, the refusal verdict for a refused one.
func TestLintSourceDirJSONCarriesEachFilesDocument(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);",
		"seed.sql":  "INSERT INTO users VALUES (1);",
	})
	var out strings.Builder
	require.ErrorIs(t, (&LintCmd{SourceDir: root, JSON: true}).runLint(strings.NewReader(""), &out), verdict.ErrRefused)

	var report lintDirectoryReport
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, lintDirectoryFormatVersion, report.FormatVersion)
	assert.Equal(t, root, report.Directory)
	require.Len(t, report.Files, 2)
	assert.Equal(t, desiredKindTable, report.Files[0].Kind)
	assert.Equal(t, lintOutcomeClean, report.Files[0].Outcome)
	var clean lint.Report
	require.NoError(t, json.Unmarshal(report.Files[0].Result, &clean))
	assert.Equal(t, lint.EmptyReport(), clean)
	assert.Equal(t, desiredKindUnsupported, report.Files[1].Kind)
	assert.Equal(t, lintOutcomeRefused, report.Files[1].Outcome)
	var refusal verdict.Verdict
	require.NoError(t, json.Unmarshal(report.Files[1].Result, &refusal))
	assert.Equal(t, verdict.OutcomeRefused, refusal.Outcome)
}

// A file that is not valid SQL fails in its own section rather than being
// refused: the section prints the parse error, the summary counts it as an
// error, and the run exits 1 after the other files are checked. --json
// carries the error in the file's entry.
func TestLintSourceDirFailsAFileThatIsNotValidSQL(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);",
		"bad.sql":   "CREATE TABLE (",
	})
	bad := filepath.Join(root, "bad.sql")

	var out strings.Builder
	err := (&LintCmd{SourceDir: root}).runLint(strings.NewReader(""), &out)
	require.Error(t, err)
	require.NotErrorIs(t, err, verdict.ErrRefused, "a parse failure is an error, not a refusal")
	assert.EqualError(t, err, "1 of 2 desired files failed; each failure is reported with its file")
	code, _ := exitStatus(err)
	assert.Equal(t, exitFailed, code)
	text := out.String()
	const parseErr = `parse desired schema: line 1, column 14: syntax error at or near "("`
	assert.Contains(t, text, "desired file: "+bad+" (unsupported)\n\nerror:\n  "+parseErr+"\n")
	assert.Contains(t, text, filepath.Join(root, "users.sql")+" — no findings")
	assert.True(t, strings.HasSuffix(text, "summary:\n  2 files: 1 clean, 0 refused, 1 error\n"), text)

	out.Reset()
	err = (&LintCmd{SourceDir: root, JSON: true}).runLint(strings.NewReader(""), &out)
	require.Error(t, err)
	var report lintDirectoryReport
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, lintTally{Files: 2, Clean: 1, Errors: 1}, report.Summary)
	require.Len(t, report.Files, 2)
	assert.Equal(t, bad, report.Files[1].Path)
	assert.Equal(t, lintOutcomeError, report.Files[1].Outcome)
	assert.Equal(t, parseErr, report.Files[1].Error)
	assert.Empty(t, report.Files[1].Result)
}

// --source-dir names its own input and already checks desired files, so it
// refuses a file argument and --desired, and --exclude needs it.
func TestLintValidateRefusesIncoherentSourceDirFlags(t *testing.T) {
	assert.NoError(t, (&LintCmd{}).Validate())
	assert.NoError(t, (&LintCmd{SourceDir: "schema", Exclude: []string{"seeds"}}).Validate())
	assert.EqualError(t, (&LintCmd{SourceDir: "schema", Path: "orders.sql"}).Validate(),
		"--source-dir cannot be combined with a file argument: it checks every .sql file under the directory")
	assert.EqualError(t, (&LintCmd{SourceDir: "schema", Desired: true}).Validate(),
		"--source-dir cannot be combined with --desired: it already checks each file as a desired schema file")
	assert.EqualError(t, (&LintCmd{Exclude: []string{"seeds"}}).Validate(), "--exclude applies only with --source-dir")
	assert.ErrorContains(t, (&LintCmd{SourceDir: "schema", Exclude: []string{"seeds/["}}).Validate(), `--exclude "seeds/["`)
}
