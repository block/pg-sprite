package migrate_test

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/migrate"
)

// A manifest names its files in load order with psql include lines,
// relative to its own directory, between comments and blank lines.
// ReadManifest returns the files in that order with their contents.
func TestReadManifestReturnsTheIncludedFilesInOrder(t *testing.T) {
	fsys := fstest.MapFS{
		"schema/schema.sql":          {Data: []byte("-- load order\n\n\\i types/mood.sql\n  \\ir tables/accounts.sql  \n\\include tables/events.sql\n")},
		"schema/types/mood.sql":      {Data: []byte("CREATE TYPE mood AS ENUM ('happy');")},
		"schema/tables/accounts.sql": {Data: []byte("CREATE TABLE accounts (id bigint PRIMARY KEY);")},
		"schema/tables/events.sql":   {Data: []byte("CREATE TABLE events (id bigint PRIMARY KEY);")},
	}
	m, err := migrate.ReadManifest(fsys, "schema/schema.sql")
	require.NoError(t, err)
	assert.Equal(t, []migrate.ManifestEntry{
		{Path: "schema/types/mood.sql", SQL: "CREATE TYPE mood AS ENUM ('happy');"},
		{Path: "schema/tables/accounts.sql", SQL: "CREATE TABLE accounts (id bigint PRIMARY KEY);"},
		{Path: "schema/tables/events.sql", SQL: "CREATE TABLE events (id bigint PRIMARY KEY);"},
	}, m.Entries)
}

// A line a manifest does not hold is refused with its line number and the
// reason, before any file is read: SQL, another psql command, a quoted,
// absolute, or climbing path, and a file included twice.
func TestReadManifestRefusesALineItDoesNotTake(t *testing.T) {
	cases := []struct {
		name, line, reason string
	}{
		{"sql", "CREATE EXTENSION IF NOT EXISTS pgcrypto;", "SQL belongs in an included file"},
		{"other command", `\set ON_ERROR_STOP on`, `the only psql command a manifest holds is \i`},
		{"two paths", `\i a.sql b.sql`, `the only psql command a manifest holds is \i`},
		{"quoted", `\i 'a.sql'`, "write the path without quotes"},
		{"absolute", `\i /etc/passwd`, "an absolute path is not allowed"},
		{"climbs", `\i ../other/a.sql`, "with no . or .. elements"},
		{"dot", `\i ./a.sql`, "with no . or .. elements"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"schema.sql": {Data: []byte("\\i a.sql\n" + tc.line + "\n")},
				"a.sql":      {Data: []byte("CREATE TABLE a (id bigint PRIMARY KEY);")},
			}
			_, err := migrate.ReadManifest(fsys, "schema.sql")
			require.ErrorIs(t, err, migrate.ErrManifestLine)
			lineErr, ok := errors.AsType[*migrate.ManifestLineError](err)
			require.True(t, ok)
			assert.Equal(t, 2, lineErr.Line)
			assert.Equal(t, tc.line, lineErr.Text)
			assert.Contains(t, lineErr.Reason, tc.reason)
		})
	}

	fsys := fstest.MapFS{
		"schema.sql": {Data: []byte("\\i a.sql\n\\ir a.sql\n")},
		"a.sql":      {Data: []byte("CREATE TABLE a (id bigint PRIMARY KEY);")},
	}
	_, err := migrate.ReadManifest(fsys, "schema.sql")
	require.ErrorIs(t, err, migrate.ErrManifestLine)
	assert.Contains(t, err.Error(), "line 1 already includes a.sql, and a file runs once")
}

// A manifest that includes nothing, or names a file that is not there, is
// an error: there is nothing it could converge.
func TestReadManifestNeedsEveryFileItNames(t *testing.T) {
	_, err := migrate.ReadManifest(fstest.MapFS{"schema.sql": {Data: []byte("-- nothing yet\n")}}, "schema.sql")
	require.ErrorIs(t, err, migrate.ErrManifestEmpty)

	_, err = migrate.ReadManifest(fstest.MapFS{"schema.sql": {Data: []byte("\\i missing.sql\n")}}, "schema.sql")
	require.ErrorIs(t, err, fs.ErrNotExist)
	assert.Contains(t, err.Error(), "read missing.sql, which manifest schema.sql includes on line 1")
}
