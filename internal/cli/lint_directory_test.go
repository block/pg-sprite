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

// Two files that declare the same table leave the desired state ambiguous,
// which no single-file check can see: the later file in load order fails
// and names the first, and the run exits 1.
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

	var report lintDirectoryReport
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, lintTally{Files: 5, Clean: 3, Refused: 0, Errors: 2}, report.Summary)
	byPath := map[string]lintFileReport{}
	for _, f := range report.Files {
		byPath[f.Path] = f
	}
	assert.Equal(t, lintOutcomeClean, byPath[filepath.Join(root, "a/users.sql")].Outcome)
	assert.Equal(t, filepath.Join(root, "b/users.sql")+" declares table users, which "+filepath.Join(root, "a/users.sql")+
		" already declares; keep each object in one file", byPath[filepath.Join(root, "b/users.sql")].Error)
	assert.Equal(t, filepath.Join(root, "b/status.sql")+" declares enum type status, which "+filepath.Join(root, "a/status.sql")+
		" already declares; keep each object in one file", byPath[filepath.Join(root, "b/status.sql")].Error)
	assert.Equal(t, lintOutcomeClean, byPath[filepath.Join(root, "c/accounts.sql")].Outcome)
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
