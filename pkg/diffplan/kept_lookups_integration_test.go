package diffplan_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
)

// An index the file drops in favour of another that answers its lookups,
// a wider, renamed, or key-backed index, is dropped only once that index is
// built, so queries planned on it always have an index to use. The drop
// names the index that serves them, read from the definitions the server
// prints, and the JSON report carries that name. An index nothing else
// serves, such as an expression index, drops first and names nothing.
func TestPlanNamesWhatKeepsADroppedIndexsLookups(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	planOf := func(t *testing.T, live, desired string) plan.Report {
		t.Helper()
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(live, schema))
		require.NoError(t, err)
		report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, desired)})
		require.NoError(t, err)
		return report
	}
	// position returns the index of the first statement whose SQL contains
	// fragment.
	position := func(t *testing.T, report plan.Report, fragment string) int {
		t.Helper()
		for i, st := range report.Statements {
			if strings.Contains(st.SQL, fragment) {
				return i
			}
		}
		require.Failf(t, "no statement", "no statement contains %q", fragment)
		return -1
	}
	dropOf := func(t *testing.T, report plan.Report, name string) plan.Statement {
		t.Helper()
		for _, st := range report.Statements {
			if st.Drops != nil && st.Drops.Name == name {
				return st
			}
		}
		require.Failf(t, "no drop", "no statement drops %s", name)
		return plan.Statement{}
	}

	t.Run("a plain index the file widens", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text, region text);
			CREATE INDEX events_name_idx ON %[1]s.events (name ASC);`, `
			CREATE TABLE events (id bigint PRIMARY KEY, name text, region text);
			CREATE INDEX events_name_region_idx ON events (name, region);`)
		drop := dropOf(t, report, "events_name_idx")
		assert.Equal(t, "events_name_region_idx", drop.LookupsKeptBy,
			"the server prints no ASC and no default collation, and the keys still compare equal")
		assert.Less(t, position(t, report, "CREATE INDEX"), position(t, report, "DROP INDEX"), "the wider index is built first")

		raw, err := json.Marshal(report)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"lookups_kept_by":"events_name_region_idx"`)
	})

	t.Run("an index with an explicit operator class", func(t *testing.T) {
		live := `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text);
			CREATE INDEX events_name_pattern ON %[1]s.events (name text_pattern_ops);`
		kept := planOf(t, live, `
			CREATE TABLE events (id bigint PRIMARY KEY, name text);
			CREATE INDEX events_name_pattern_id ON events (name text_pattern_ops, id);`)
		assert.Equal(t, "events_name_pattern_id", dropOf(t, kept, "events_name_pattern").LookupsKeptBy)

		other := planOf(t, live, `
			CREATE TABLE events (id bigint PRIMARY KEY, name text);
			CREATE INDEX events_name_id ON events (name, id);`)
		drop := dropOf(t, other, "events_name_pattern")
		assert.Empty(t, drop.LookupsKeptBy, "the default operator class does not answer a pattern lookup")
		assert.Less(t, position(t, other, "DROP INDEX"), position(t, other, "CREATE INDEX"), "nothing to wait for, so the drop goes first")
	})

	t.Run("an expression index", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text);
			CREATE INDEX events_lower_name ON %[1]s.events (lower(name));`, `
			CREATE TABLE events (id bigint PRIMARY KEY, name text);
			CREATE INDEX events_lower_name_id ON events (lower(name), id);`)
		assert.Empty(t, dropOf(t, report, "events_lower_name").LookupsKeptBy, "an expression key is never credited")
	})

	t.Run("a unique index the file relaxes to a plain index", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, email text);
			CREATE UNIQUE INDEX events_email_uq ON %[1]s.events (email);`, `
			CREATE TABLE events (id bigint PRIMARY KEY, email text);
			CREATE INDEX events_email_idx ON events (email);`)
		drop := dropOf(t, report, "events_email_uq")
		assert.Equal(t, "events_email_idx", drop.LookupsKeptBy)
		assert.Empty(t, drop.UniquenessKeptBy, "a plain index keeps no rule")
		assert.Less(t, position(t, report, "CREATE INDEX"), position(t, report, "DROP INDEX"), "email lookups keep an index while the new one builds")
	})

	t.Run("a unique constraint the file relaxes to a plain index", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, email text, CONSTRAINT events_email_key UNIQUE (email));`, `
			CREATE TABLE events (id bigint PRIMARY KEY, email text);
			CREATE INDEX events_email_idx ON events (email);`)
		assert.Equal(t, "events_email_idx", dropOf(t, report, "events_email_key").LookupsKeptBy)
		assert.Less(t, position(t, report, "CREATE INDEX"), position(t, report, "DROP CONSTRAINT"))
	})

	t.Run("a plan that changes its columns first", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text, region text, note varchar(10));
			CREATE INDEX events_name_idx ON %[1]s.events (name);
			CREATE INDEX events_name_region_idx ON %[1]s.events (name, region);`, `
			CREATE TABLE events (id bigint PRIMARY KEY, name text, region text, note varchar(20));
			CREATE INDEX events_name_region_idx ON events (name, region);
			CREATE INDEX events_name_id_idx ON events (name, id);`)
		drop := dropOf(t, report, "events_name_idx")
		assert.Equal(t, "events_name_region_idx", drop.LookupsKeptBy,
			"the drop stays first, so it names only the keeper the live table already has")
		assert.Less(t, position(t, report, "DROP INDEX"), position(t, report, "CREATE INDEX"))
	})
}
