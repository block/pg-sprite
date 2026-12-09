package cli

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// writeDesiredTree writes files, keyed by slash-separated path relative to
// the returned directory.
func writeDesiredTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, sql := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(sql), 0o600))
	}
	return root
}

// relPaths returns each entry's path relative to root, slash-separated.
func relPaths(t *testing.T, root string, paths []string) []string {
	t.Helper()
	rels := make([]string, 0, len(paths))
	for _, p := range paths {
		rel, err := filepath.Rel(root, p)
		require.NoError(t, err)
		rels = append(rels, filepath.ToSlash(rel))
	}
	return rels
}

// The walk recurses, takes only *.sql files, and leaves out a matched file
// and everything under a matched directory.
func TestFindDesiredFilesRecursesAndExcludes(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"tables/public/users.sql": "CREATE TABLE users (id int PRIMARY KEY);",
		"types/status.sql":        "CREATE TYPE status AS ENUM ('new');",
		"seeds/users.sql":         "INSERT INTO users VALUES (1);",
		"schema.sql":              "CREATE TABLE users (id int PRIMARY KEY);",
		"README.md":               "not sql",
	})

	all, err := findDesiredFiles(root, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"schema.sql", "seeds/users.sql", "tables/public/users.sql", "types/status.sql"}, relPaths(t, root, all))

	kept, err := findDesiredFiles(root, []string{"seeds", "schema.sql"})
	require.NoError(t, err)
	assert.Equal(t, []string{"tables/public/users.sql", "types/status.sql"}, relPaths(t, root, kept))
}

// A directory with no .sql file left to check is an error, so a mistyped
// path or an over-broad exclude never passes as a clean run.
func TestFindDesiredFilesRefusesAnEmptyRun(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{"seeds/users.sql": "INSERT INTO users VALUES (1);"})
	_, err := findDesiredFiles(root, []string{"seeds"})
	require.ErrorContains(t, err, "holds no .sql file to check")
}

// A malformed glob is rejected when the flags are validated.
func TestValidateExcludesRejectsAMalformedGlob(t *testing.T) {
	require.NoError(t, validateExcludes([]string{"seeds", "tables/*/legacy_*.sql"}))
	require.ErrorContains(t, validateExcludes([]string{"seeds/["}), `--exclude "seeds/["`)
}

// --exclude only has meaning for a directory: given with a file, diff fails
// before it connects.
func TestDiffRejectsExcludeWithAFile(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{"users.sql": "CREATE TABLE users (id int PRIMARY KEY);"})
	c := &DiffCmd{Desired: filepath.Join(root, "users.sql"), Exclude: []string{"seeds"}}
	require.ErrorContains(t, c.run(t.Context(), io.Discard), "--exclude applies only when --desired names a directory")
}

// Files run in load order: enum types before tables, whatever their paths
// sort as, path order within a kind, and every file no kind admits last.
func TestClassifyDesiredFilesOrdersByKindThenPath(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"a_tables/users.sql":  "CREATE TABLE users (id int PRIMARY KEY);",
		"a_tables/orders.sql": "CREATE TABLE orders (id int PRIMARY KEY);",
		"b_seeds/users.sql":   "INSERT INTO users VALUES (1);",
		"z_types/status.sql":  "CREATE TYPE status AS ENUM ('new');",
	})
	paths, err := findDesiredFiles(root, nil)
	require.NoError(t, err)

	entries := classifyDesiredFiles(paths)
	var order []string
	var kinds []desiredKind
	for _, e := range entries {
		order = append(order, e.path)
		kinds = append(kinds, e.kind)
	}
	assert.Equal(t, []string{"z_types/status.sql", "a_tables/orders.sql", "a_tables/users.sql", "b_seeds/users.sql"}, relPaths(t, root, order))
	assert.Equal(t, []desiredKind{desiredKindEnumType, desiredKindTable, desiredKindTable, desiredKindUnsupported}, kinds)
	require.ErrorIs(t, entries[3].err, statement.ErrDisallowedStatement, "the INSERT file keeps its admission's typed refusal")
	for _, e := range entries[:3] {
		assert.NoError(t, e.err)
	}
}

// The run's exit code is the worst file outcome: any failed file exits 1,
// else any refused file exits 2, else 0, with or without changes.
func TestDesiredTallyExitIsTheWorstOutcome(t *testing.T) {
	tally := func(outcomes ...desiredOutcome) desiredTally {
		var tl desiredTally
		for _, o := range outcomes {
			tl.add(o)
		}
		return tl
	}
	code := func(tl desiredTally) int {
		c, _ := exitStatus(tl.exitErr())
		return c
	}
	assert.Equal(t, 0, code(tally(desiredOutcomeChanges, desiredOutcomeNoChanges)))
	assert.Equal(t, verdict.ExitCodeRefused, code(tally(desiredOutcomeChanges, desiredOutcomeRefused)))
	assert.Equal(t, exitFailed, code(tally(desiredOutcomeRefused, desiredOutcomeError, desiredOutcomeNoChanges)))
	assert.Equal(t, desiredTally{Files: 4, Changes: 1, NoChanges: 1, Refused: 1, Errors: 1},
		tally(desiredOutcomeChanges, desiredOutcomeNoChanges, desiredOutcomeRefused, desiredOutcomeError))
}
