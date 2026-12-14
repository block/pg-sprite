package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// Files and directories whose names start with a dot are left out, so a
// .git directory or an editor's hidden copy is never diffed.
func TestFindDesiredFilesSkipsHiddenEntries(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		".git/hooks/schema.sql": "CREATE TABLE users (id int PRIMARY KEY);",
		".users.sql":            "CREATE TABLE users (id int PRIMARY KEY);",
		"tables/users.sql":      "CREATE TABLE users (id int PRIMARY KEY);",
	})
	paths, err := findDesiredFiles(root, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"tables/users.sql"}, relPaths(t, root, paths))
}

// An exclude pattern must match a file or directory: a pattern matches the
// whole relative path, so "seeds/" with its trailing slash, and "*.sql"
// for a file below the top level, match nothing and fail the run before it
// connects, instead of leaving the files in silently.
func TestFindDesiredFilesRefusesAnExcludeThatMatchesNothing(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"seeds/users.sql":  "INSERT INTO users VALUES (1);",
		"tables/users.sql": "CREATE TABLE users (id int PRIMARY KEY);",
	})
	_, err := findDesiredFiles(root, []string{"seeds", "seeds/"})
	require.ErrorContains(t, err, `--exclude "seeds/" matched no file or directory`)
	_, err = findDesiredFiles(root, []string{"seeds", "*.sql"})
	require.ErrorContains(t, err, `--exclude "*.sql" matched no file or directory`)
}

// Two files that declare one object fail the run before it connects,
// naming every file: each would be compared with the live schema on its
// own, and the run would report one answer per file. A table and a
// sequence share PostgreSQL's relation names, so a table file and a
// sequence file of one name clash too; an enum type has names of its own,
// so an enum type named like a table does not.
func TestDiffRefusesTwoFilesDeclaringOneObject(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"a/orders.sql":      "CREATE TABLE orders (id bigint PRIMARY KEY);",
		"b/orders.sql":      "CREATE TABLE orders (id bigint PRIMARY KEY, note text);",
		"types/orders.sql":  "CREATE TYPE orders AS ENUM ('new');",
		"sequences/ids.sql": "CREATE SEQUENCE ids;",
		"tables/ids.sql":    "CREATE TABLE ids (id bigint PRIMARY KEY);",
	})
	c := &DiffCmd{Desired: root}
	err := c.run(t.Context(), io.Discard)
	require.ErrorContains(t, err, "ids is declared by "+filepath.Join(root, "sequences", "ids.sql")+", "+filepath.Join(root, "tables", "ids.sql"))
	require.ErrorContains(t, err, "orders is declared by "+filepath.Join(root, "a", "orders.sql")+", "+filepath.Join(root, "b", "orders.sql"))
	assert.NotContains(t, err.Error(), filepath.Join(root, "types", "orders.sql"))
}

// Two partitions files for one parent fail the run before it connects:
// each reports every live partition it does not declare, so each would
// flag the other's partitions. A partition named like a table another file
// declares clashes too, as both are relations.
func TestDiffRefusesTwoPartitionsFilesForOneParent(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"partitions/events_2026.sql": `CREATE TABLE events_2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');`,
		"partitions/events_2027.sql": `CREATE TABLE events_2027_01 PARTITION OF events
    FOR VALUES FROM ('2027-01-01') TO ('2027-02-01');`,
		"tables/events_2027_01.sql": "CREATE TABLE events_2027_01 (id bigint PRIMARY KEY);",
	})
	c := &DiffCmd{Desired: root}
	err := c.run(t.Context(), io.Discard)
	require.ErrorContains(t, err, "the partition set of events is declared by "+
		filepath.Join(root, "partitions", "events_2026.sql")+", "+filepath.Join(root, "partitions", "events_2027.sql"))
	require.ErrorContains(t, err, "events_2027_01 is declared by "+
		filepath.Join(root, "tables", "events_2027_01.sql")+", "+filepath.Join(root, "partitions", "events_2027.sql"))
}

// An extension's name is unique in the database, so two files that install
// citext fail the run before it connects, even with different schemas.
func TestDiffRefusesTwoExtensionFilesForOneExtension(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"extensions/citext.sql":      "CREATE EXTENSION citext SCHEMA public;",
		"extensions/citext_copy.sql": "CREATE EXTENSION citext SCHEMA extensions;",
	})
	c := &DiffCmd{Desired: root}
	err := c.run(t.Context(), io.Discard)
	require.ErrorContains(t, err, "citext is declared by "+
		filepath.Join(root, "extensions", "citext.sql")+", "+filepath.Join(root, "extensions", "citext_copy.sql"))
}

// Files of one kind run in full-path order, not the walk's: the walk
// visits a/ before a.sql, while the path a.sql sorts before a/orders.sql.
func TestClassifyDesiredFilesOrdersByFullPath(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"a/orders.sql": "CREATE TABLE orders (id int PRIMARY KEY);",
		"a.sql":        "CREATE TABLE users (id int PRIMARY KEY);",
	})
	paths, err := findDesiredFiles(root, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"a/orders.sql", "a.sql"}, relPaths(t, root, paths), "the walk's own order")

	var order []string
	for _, e := range classifyDesiredFiles(paths) {
		order = append(order, e.path)
	}
	assert.Equal(t, []string{"a.sql", "a/orders.sql"}, relPaths(t, root, order))
}

// A file's error is printed on one line, however long the path in it, so
// the path is never split from the words around it.
func TestWriteFileErrorKeepsTheMessageOnOneLine(t *testing.T) {
	var out strings.Builder
	w := &stickyWriter{out: &out}
	msg := "read desired schema: open /a/very/long/path/to/a/desired/directory/tables/public/customers.sql: permission denied"
	writeDesiredFileError(w, false, errors.New(msg))
	require.NoError(t, w.err)
	assert.Equal(t, "error:\n  "+msg+"\n", out.String())
}

// A pool that cannot be opened stops the run at the first file that needs
// it, rather than failing every file the same way, and no summary is
// printed for a run that did not finish.
func TestDiffDesiredDirectoryStopsWhenThePoolCannotOpen(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"customers.sql": "CREATE TABLE customers (id bigint PRIMARY KEY);",
		"orders.sql":    "CREATE TABLE orders (id bigint PRIMARY KEY);",
	})
	c := &DiffCmd{
		URL:          "postgres://pgsprite@127.0.0.1:1/none?connect_timeout=1",
		SessionFlags: SessionFlags{LockTimeout: 3 * time.Second, StatementTimeout: 30 * time.Second},
		Desired:      root,
		JSON:         true,
	}
	var out strings.Builder
	err := c.run(t.Context(), &out)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "desired files failed", "the run stops before it tallies")
	assert.Empty(t, out.String())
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

// Files run in load order: extensions, then enum types, then tables,
// whatever their paths sort as, path order within a kind, and every file
// no kind admits last.
func TestClassifyDesiredFilesOrdersByKindThenPath(t *testing.T) {
	root := writeDesiredTree(t, map[string]string{
		"a_tables/users.sql":  "CREATE TABLE users (id int PRIMARY KEY);",
		"a_tables/orders.sql": "CREATE TABLE orders (id int PRIMARY KEY);",
		"b_seeds/users.sql":   "INSERT INTO users VALUES (1);",
		"z_types/status.sql":  "CREATE TYPE status AS ENUM ('new');",
		"zz_ext/citext.sql":   "CREATE EXTENSION citext;",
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
	assert.Equal(t, []string{"zz_ext/citext.sql", "z_types/status.sql", "a_tables/orders.sql", "a_tables/users.sql", "b_seeds/users.sql"}, relPaths(t, root, order))
	assert.Equal(t, []desiredKind{desiredKindExtension, desiredKindEnumType, desiredKindTable, desiredKindTable, desiredKindUnsupported}, kinds)
	require.ErrorIs(t, entries[4].err, statement.ErrDisallowedStatement, "the INSERT file keeps its admission's typed refusal")
	for _, e := range entries[:4] {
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
