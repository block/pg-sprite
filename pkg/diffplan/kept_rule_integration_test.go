package diffplan_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
)

// A CHECK or foreign key the file declares again under another name, with the
// definition the server prints for the live one, plans as a rename: the drop
// of the old constraint names the new one in rule_kept_by, and the JSON
// report carries that name, so a consumer reading the report sees that every
// row stays checked. A constraint renamed with another definition names
// nothing.
func TestPlanNamesWhatKeepsADroppedRule(t *testing.T) {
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
	reportJSON := func(t *testing.T, report plan.Report) string {
		t.Helper()
		raw, err := json.Marshal(report)
		require.NoError(t, err)
		return string(raw)
	}

	t.Run("a check constraint renamed", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, qty integer, CONSTRAINT events_qty_check CHECK (qty > 0));`, `
			CREATE TABLE events (id bigint PRIMARY KEY, qty integer, CONSTRAINT events_qty_positive CHECK (qty > 0));`)
		assert.Equal(t, "events_qty_positive", dropOf(t, report, "events_qty_check").RuleKeptBy)
		assert.Contains(t, reportJSON(t, report), `"rule_kept_by":"events_qty_positive"`)
	})

	t.Run("a foreign key renamed", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.accounts (id bigint PRIMARY KEY);
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, account_id bigint,
				CONSTRAINT events_account_fk FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id));`, `
			CREATE TABLE events (id bigint PRIMARY KEY, account_id bigint,
				CONSTRAINT events_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id));`)
		assert.Equal(t, "events_account_id_fkey", dropOf(t, report, "events_account_fk").RuleKeptBy)
		assert.Contains(t, reportJSON(t, report), `"rule_kept_by":"events_account_id_fkey"`)
	})

	t.Run("a check constraint renamed and changed", func(t *testing.T) {
		report := planOf(t, `
			CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, qty integer, CONSTRAINT events_qty_check CHECK (qty > 0));`, `
			CREATE TABLE events (id bigint PRIMARY KEY, qty integer, CONSTRAINT events_qty_positive CHECK (qty > 1));`)
		assert.Empty(t, dropOf(t, report, "events_qty_check").RuleKeptBy)
		assert.NotContains(t, reportJSON(t, report), `"rule_kept_by"`)
	})
}
