package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/verdict"
)

// parseDiff parses a diff command line the way the binary does, with no
// connection URL taken from the environment.
func parseDiff(t *testing.T, args ...string) (*CLI, error) {
	t.Helper()
	c := New("test")
	k, err := kong.New(c, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = k.Parse(append([]string{"diff"}, args...))
	return c, err
}

// A diff run either plans --desired against the database --url names, or
// plans --target-dir against --source-dir on a scratch database on the
// --scratch-url server. Each mode's flags are refused in the other, so a run
// never connects to a server the operator did not mean for it: a --url
// given to a run between directories, or left in PGSPRITE_URL, is refused
// rather than silently ignored.
func TestDiffValidateHoldsEachModeToItsOwnFlags(t *testing.T) {
	t.Setenv("PGSPRITE_URL", "")
	t.Setenv("PGSPRITE_SCRATCH_URL", "")
	source, target := t.TempDir(), t.TempDir()
	desired := writeDesiredTree(t, map[string]string{"t.sql": "CREATE TABLE t (id bigint PRIMARY KEY);\n"})
	const live = "postgres://app@db.internal:5432/app"
	const scratch = "postgres://postgres@localhost:5432/postgres"
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"target without source", []string{"--target-dir", target, "--scratch-url", scratch}, "--target-dir needs --source-dir"},
		{"source without target", []string{"--source-dir", source, "--scratch-url", scratch}, "--source-dir needs --target-dir"},
		{"source with desired", []string{"--source-dir", source, "--target-dir", target, "--scratch-url", scratch, "--desired", desired}, "--desired cannot be combined with --source-dir"},
		{"source with url", []string{"--source-dir", source, "--target-dir", target, "--scratch-url", scratch, "--url", live}, "--url cannot be combined with --source-dir"},
		{"scratch version with scratch url", []string{"--source-dir", source, "--target-dir", target, "--scratch-url", scratch, "--scratch-version", "16"}, "--scratch-version cannot be combined with --scratch-url"},
		{"unsupported scratch version", []string{"--source-dir", source, "--target-dir", target, "--scratch-version", "13"}, "--scratch-version 13 is not a PostgreSQL major pg-sprite supports"},
		{"desired with scratch version", []string{"--desired", desired, "--url", live, "--scratch-version", "16"}, "--scratch-version applies only with --source-dir and --target-dir"},
		{"source with extension schema", []string{"--source-dir", source, "--target-dir", target, "--scratch-url", scratch, "--extension-schema", "extensions"}, "--extension-schema cannot be combined with --source-dir"},
		{"source with foreign key schema", []string{"--source-dir", source, "--target-dir", target, "--scratch-url", scratch, "--foreign-key-schema", "auth"}, "--foreign-key-schema cannot be combined with --source-dir"},
		{"desired with plan url", []string{"--desired", desired, "--url", live, "--scratch-url", scratch}, "--scratch-url applies only with --source-dir and --target-dir"},
		{"desired without url", []string{"--desired", desired}, "missing flags: --url=STRING"},
		{"no input", []string{"--url", live}, "missing flags: --desired=PATH, or --source-dir and --target-dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseDiff(t, tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("url from the environment", func(t *testing.T) {
		t.Setenv("PGSPRITE_URL", live)
		_, err := parseDiff(t, "--source-dir", source, "--target-dir", target, "--scratch-url", scratch)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unset PGSPRITE_URL")
	})

	t.Run("each mode parses with its own flags", func(t *testing.T) {
		c, err := parseDiff(t, "--source-dir", source, "--target-dir", target, "--scratch-url", scratch)
		require.NoError(t, err)
		assert.Equal(t, scratch, c.Diff.ScratchURL)
		assert.Empty(t, c.Diff.URL)
		c, err = parseDiff(t, "--source-dir", source, "--target-dir", target, "--scratch-version", "16")
		require.NoError(t, err, "without --scratch-url the run starts an embedded server")
		assert.Equal(t, 16, c.Diff.ScratchVersion)
		c, err = parseDiff(t, "--desired", desired, "--url", live)
		require.NoError(t, err)
		assert.Equal(t, live, c.Diff.URL)
	})
}

// The source schema has to load whole for the plan to mean anything, so a
// source file no desired-file kind admits fails the run before any
// connection is opened. The --scratch-url here names a port nothing listens
// on, so the run would fail differently had it connected.
func TestDiffSourceDirRefusesAFileNoKindAdmitsBeforeConnecting(t *testing.T) {
	source := writeDesiredTree(t, map[string]string{
		"tables/users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n",
		"seeds/users.sql":  "INSERT INTO users (id) VALUES (1);\n",
	})
	target := writeDesiredTree(t, map[string]string{"tables/users.sql": "CREATE TABLE users (id bigint PRIMARY KEY);\n"})
	diff := &DiffCmd{SourceDir: source, TargetDir: target, ScratchURL: "postgres://postgres@127.0.0.1:1/postgres", Schema: "public"}
	var out strings.Builder
	err := diff.run(t.Context(), &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "seeds/users.sql is not a desired schema file")
	assert.Contains(t, err.Error(), "Leave it out with --exclude")
	assert.Empty(t, out.String())
}

// A scratch database the run could not drop fails the run with exit 1 and
// is printed, even when a plan was refused or accepted as blocking, whose
// own exit codes print nothing. A failed run keeps its own error beside the
// drop's.
func TestWithCleanupErrorReportsWhatTheRunLeftBehind(t *testing.T) {
	dropErr := errors.New("drop scratch database pg_sprite_scratch_0123, which is left behind: connection refused")
	runErr := errors.New("connect to scratch database: timeout")
	for _, tc := range []struct {
		name   string
		runErr error
		want   []error
	}{
		{"run succeeded", nil, []error{dropErr}},
		{"plan refused", verdict.ErrRefused, []error{dropErr}},
		{"plan accepted as blocking", verdict.ErrAcceptedBlocking, []error{dropErr}},
		{"run failed", runErr, []error{runErr, dropErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := withCleanupError(tc.runErr, dropErr)
			code, report := exitStatus(err)
			assert.Equal(t, exitFailed, code)
			assert.True(t, report, "the entry point prints the error")
			for _, want := range tc.want {
				assert.ErrorIs(t, err, want)
			}
		})
	}
	assert.Equal(t, verdict.ErrRefused, withCleanupError(verdict.ErrRefused, nil), "a clean drop keeps the run's own result")
}

// What a source file declares and no target file does is named after the
// file sections, in load order, so a target with no file for a table does
// not read as converged.
func TestSourceOnlyObjectsListsWhatNoTargetFileDeclares(t *testing.T) {
	source := writeDesiredTree(t, map[string]string{
		"types/status.sql":  "CREATE TYPE status AS ENUM ('new');\n",
		"tables/users.sql":  "CREATE TABLE users (id bigint PRIMARY KEY);\n",
		"tables/audit.sql":  "CREATE TABLE audit (id bigint PRIMARY KEY);\n",
		"tables/events.sql": "CREATE TABLE events (id bigint PRIMARY KEY);\n",
	})
	target := writeDesiredTree(t, map[string]string{
		"users.sql": "CREATE TABLE users (id bigint PRIMARY KEY, email text);\n",
	})
	sourcePaths, err := findDesiredFiles(source, nil)
	require.NoError(t, err)
	targetPaths, err := findDesiredFiles(target, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"enum type status", "table audit", "table events"},
		sourceOnlyObjects(classifyDesiredFiles(sourcePaths), classifyDesiredFiles(targetPaths)))
}
