package schemadiff_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// A schema holding an unfinished unique build on a plain table, an unfinished
// build on a partition, and a partitioned parent's index that one partition
// has no index attached to lists all three, each with what an operator needs
// to fix it: whether a rebuild meets duplicates, whether the table is a
// partition, and which partitions a parent index is missing on. Valid
// indexes are not listed.
func TestListInvalidIndexes(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text NOT NULL);
INSERT INTO %[1]s.events VALUES (1, 'dup'), (2, 'dup');
CREATE TABLE %[1]s.metrics (id bigint NOT NULL, at date NOT NULL, host text) PARTITION BY RANGE (at);
CREATE TABLE %[1]s.metrics_2026 PARTITION OF %[1]s.metrics FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
CREATE TABLE %[1]s.metrics_2027 PARTITION OF %[1]s.metrics FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
INSERT INTO %[1]s.metrics_2026 VALUES (1, '2026-03-01', 'a'), (2, '2026-03-01', 'a');
CREATE INDEX metrics_host_idx ON ONLY %[1]s.metrics (host);
CREATE INDEX metrics_2026_host_idx ON %[1]s.metrics_2026 (host);
ALTER INDEX %[1]s.metrics_host_idx ATTACH PARTITION %[1]s.metrics_2026_host_idx;`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY events_name_key ON %s.events (name)", schema))
	require.Error(t, err, "a unique build over duplicates leaves an invalid entry")
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY metrics_2026_host_key ON %s.metrics_2026 (host)", schema))
	require.Error(t, err, "a unique build over duplicates leaves an invalid entry on the partition")

	got, err := schemadiff.ListInvalidIndexes(t.Context(), pool, schema)
	require.NoError(t, err)
	assert.Equal(t, []schemadiff.InvalidIndex{
		{Table: "events", Name: "events_name_key", Unique: true},
		{Table: "metrics", Name: "metrics_host_idx", Unattached: []string{"metrics_2027"}},
		{Table: "metrics_2026", Name: "metrics_2026_host_key", Unique: true, Partition: true},
	}, got)
	assert.True(t, got[1].Partitioned())
	assert.False(t, got[0].Partitioned())
}
