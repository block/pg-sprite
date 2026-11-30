package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

func TestPullTablesContinuesAfterFailures(t *testing.T) {
	wantErr := errors.New("database read failed")
	called := make([]string, 0, 3)
	pull := func(_ context.Context, _ *pgxpool.Pool, _, table, _ string) ([]string, error) {
		called = append(called, table)
		switch table {
		case "bad_render":
			return nil, &renderRefusal{err: errors.New("unsupported table")}
		case "bad_read":
			return nil, wantErr
		default:
			return []string{"good_email_key"}, nil
		}
	}

	results := pullTables(t.Context(), nil, "public", t.TempDir(),
		[]string{"bad_render", "good", "bad_read"}, pull)

	assert.Equal(t, []string{"bad_render", "good", "bad_read"}, called)
	require.Len(t, results, 3)
	assert.Equal(t, pullStatusRefused, results[0].status)
	assert.Equal(t, pullStatusPulled, results[1].status)
	assert.Equal(t, []leftOutIndex{{name: "good_email_key"}}, results[1].leftOut)
	assert.Equal(t, pullStatusError, results[2].status)
	assert.ErrorIs(t, pullResultsError(results), ErrPullFailed)
}

func TestPullTablesReportsCaseFoldedPathCollision(t *testing.T) {
	var called []string
	pull := func(_ context.Context, _ *pgxpool.Pool, _, table, _ string) ([]string, error) {
		called = append(called, table)
		return nil, nil
	}

	results := pullTables(t.Context(), nil, "public", t.TempDir(), []string{"Accounts", "accounts"}, pull)

	assert.Equal(t, []string{"Accounts"}, called)
	require.Len(t, results, 2)
	assert.Equal(t, pullStatusPulled, results[0].status)
	assert.Equal(t, pullStatusError, results[1].status)
	assert.ErrorContains(t, results[1].err, `case collision with table "Accounts"`)
}

func TestPullTablesStopsAfterContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	pull := func(_ context.Context, _ *pgxpool.Pool, _, _, _ string) ([]string, error) {
		cancel()
		return nil, nil
	}

	results := pullTables(ctx, nil, "public", t.TempDir(), []string{"first", "second", "third"}, pull)

	require.Len(t, results, 2)
	assert.Equal(t, pullStatusPulled, results[0].status)
	assert.Equal(t, "second", results[1].table)
	assert.ErrorIs(t, results[1].err, context.Canceled)
}

func TestPullResultsErrorReturnsRefusalWhenNoOperationalErrors(t *testing.T) {
	results := []pullResult{{status: pullStatusPulled}, {status: pullStatusRefused}}
	assert.ErrorIs(t, pullResultsError(results), verdict.ErrRefused)
}

func TestTableOutputPathRejectsPathSeparators(t *testing.T) {
	_, err := tableOutputPath(t.TempDir(), "../outside")
	require.Error(t, err)
}

func TestWritePullTextSummarizesOutcomes(t *testing.T) {
	results := []pullResult{
		{table: "accounts", path: "schema/accounts.sql", status: pullStatusPulled, leftOut: []leftOutIndex{{
			name: "accounts_email_key",
			fix:  "invalid, a concurrent build that did not finish; drop it with DROP INDEX CONCURRENTLY, or rebuild it with REINDEX INDEX CONCURRENTLY",
		}}},
		{table: "metrics", status: pullStatusRefused, err: errors.New("partitioned")},
		{table: "events", status: pullStatusError, err: errors.New("exists")},
	}
	var out strings.Builder
	require.NoError(t, writePullText(&out, results))
	assert.Equal(t, "PULLED  accounts -> schema/accounts.sql\n"+
		"  left out index accounts_email_key: invalid, a concurrent build that did not finish; drop it with DROP INDEX CONCURRENTLY, or rebuild it with REINDEX INDEX CONCURRENTLY\n"+
		"REFUSED metrics: partitioned\n"+
		"ERROR   events: exists\n"+
		"Summary: 1 pulled, 1 refused, 1 errors\n", out.String())
}

func TestLeftOutFixFitsTheBuildState(t *testing.T) {
	const path = "schema/events.sql"
	for _, tc := range []struct {
		name         string
		ix           schemadiff.InvalidIndex
		stillInvalid bool
		want         string
	}{
		{
			name:         "abandoned",
			ix:           schemadiff.InvalidIndex{BuilderObservable: true},
			stillInvalid: true,
			want:         "invalid, a concurrent build that did not finish; drop it with DROP INDEX CONCURRENTLY, or rebuild it with REINDEX INDEX CONCURRENTLY",
		},
		{
			name:         "still building",
			ix:           schemadiff.InvalidIndex{BuilderPID: 4242, BuilderObservable: true},
			stillInvalid: true,
			want:         "still being built by backend 4242; once the build finishes, remove schema/events.sql and pull again, since this file would drop the index",
		},
		{
			name:         "builder unobservable",
			ix:           schemadiff.InvalidIndex{},
			stillInvalid: true,
			want:         "invalid, and this role cannot see whether a build is still running; check pg_stat_progress_create_index as a role with pg_read_all_stats: if a build is running, wait for it, then remove schema/events.sql and pull again; if none is, drop it with DROP INDEX CONCURRENTLY or rebuild it with REINDEX INDEX CONCURRENTLY",
		},
		{
			name: "no longer invalid",
			want: "no longer invalid since the pull read it; remove schema/events.sql and pull again",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, leftOutFix(tc.ix, tc.stillInvalid, path))
		})
	}
}

func TestDescribeLeftOutSkipsTheCatalogReadWhenNothingIsLeftOut(t *testing.T) {
	results := []pullResult{{table: "accounts", status: pullStatusPulled}}
	// A nil querier would panic if describeLeftOut read the catalog.
	require.NoError(t, describeLeftOut(t.Context(), nil, "public", results))
}

func TestWritePullTextRejectsUnknownStatus(t *testing.T) {
	var out strings.Builder
	err := writePullText(&out, []pullResult{{table: "events", status: pullStatus("future")}})
	require.ErrorContains(t, err, `unexpected pull status "future"`)
	assert.Empty(t, out.String())
}

func TestPullOneTableDoesNotOverwriteExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.sql")
	require.NoError(t, os.WriteFile(path, []byte("keep me"), 0o600))
	err := pullRenderedFile(path, "replacement")
	require.Error(t, err)
	got, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, "keep me", string(got))
}
