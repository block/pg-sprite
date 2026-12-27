package plan_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A foreign-key drop keeps its route and runs, as an add or a validation
// does. Only the drop of a key a desired file cannot declare stays in the
// plan for review and is refused for execution.
func TestRefuseUndeclarableForeignKeyDropsRefusesOnlyUndeclarableKeys(t *testing.T) {
	executable := func(sql string, kind schemadiff.ChangeKind, drops string) plan.Statement {
		st := plan.Statement{
			SQL: sql, Kind: kind, Route: planner.RouteNative, Backend: router.BackendNative,
			Disposition: router.DispositionExecute, ExecSQL: []string{sql},
		}
		if drops != "" {
			st.Drops = &schemadiff.DroppedObject{Kind: schemadiff.DroppedConstraint, Name: drops}
		}
		return st
	}
	report := plan.NewReport(plan.SourceDiff)
	report.Disposition = router.DispositionExecute
	report.Statements = []plan.Statement{
		executable("ALTER TABLE orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)", schemadiff.ChangeAddForeignKey, ""),
		executable("ALTER TABLE orders VALIDATE CONSTRAINT orders_account_id_fkey", schemadiff.ChangeValidateForeignKey, ""),
		executable("ALTER TABLE orders DROP CONSTRAINT orders_coupon_id_fkey", schemadiff.ChangeDropForeignKey, "orders_coupon_id_fkey"),
		executable("ALTER TABLE orders DROP CONSTRAINT orders_region_id_fkey", schemadiff.ChangeDropForeignKey, "orders_region_id_fkey"),
	}

	plan.RefuseUndeclarableForeignKeyDrops(&report, map[string]bool{"orders_region_id_fkey": true})

	require.Len(t, report.Statements, 4)
	for _, st := range report.Statements[:3] {
		assert.Equal(t, router.DispositionExecute, st.Disposition, st.SQL)
		assert.Equal(t, []string{st.SQL}, st.ExecSQL, st.SQL)
	}

	drop := report.Statements[3]
	assert.Equal(t, "ALTER TABLE orders DROP CONSTRAINT orders_region_id_fkey", drop.SQL)
	assert.Equal(t, router.DispositionRefuse, drop.Disposition)
	assert.Equal(t, verdict.ReasonDeclarativeForeignKey, drop.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, drop.Class)
	assert.Equal(t, verdict.CauseUndeclarableForeignKey, drop.RefusalCause)
	assert.Empty(t, drop.Backend)
	assert.Empty(t, drop.ExecSQL)
	require.NotNil(t, drop.BlockingPassthroughEligible)
	assert.False(t, *drop.BlockingPassthroughEligible)

	assert.Equal(t, router.DispositionRefuse, report.Disposition)
	assert.Equal(t, verdict.ReasonDeclarativeForeignKey, report.Reason)
}

// A run that refuses foreign keys refuses the statements that add one: an
// ADD FOREIGN KEY, and the CREATE TABLE of a new table whose file declares
// one. Validating or dropping a key the live table already has still runs,
// and so does a CREATE TABLE whose file declares no foreign key.
func TestRefuseForeignKeyAddsRefusesOnlyStatementsThatAddAKey(t *testing.T) {
	executable := func(sql string, kind schemadiff.ChangeKind) plan.Statement {
		return plan.Statement{
			SQL: sql, Kind: kind, Route: planner.RouteNative, Backend: router.BackendNative,
			Disposition: router.DispositionExecute, ExecSQL: []string{sql},
		}
	}
	newReport := func(statements ...plan.Statement) plan.Report {
		report := plan.NewReport(plan.SourceDiff)
		report.Disposition = router.DispositionExecute
		report.Statements = statements
		return report
	}
	assertRefused := func(t *testing.T, st plan.Statement) {
		t.Helper()
		assert.Equal(t, router.DispositionRefuse, st.Disposition, st.SQL)
		assert.Equal(t, verdict.ReasonForeignKeyRefused, st.Reason, st.SQL)
		assert.Equal(t, verdict.ClassProjectRule, st.Class, st.SQL)
		assert.Empty(t, st.Owner, st.SQL)
		assert.Empty(t, st.ExecSQL, st.SQL)
	}

	t.Run("existing table", func(t *testing.T) {
		report := newReport(
			executable("ALTER TABLE orders ADD COLUMN note text", schemadiff.ChangeAddColumn),
			executable("ALTER TABLE orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) NOT VALID", schemadiff.ChangeAddForeignKey),
			executable("ALTER TABLE orders VALIDATE CONSTRAINT orders_account_id_fkey", schemadiff.ChangeValidateForeignKey),
			executable("ALTER TABLE orders DROP CONSTRAINT orders_coupon_id_fkey", schemadiff.ChangeDropForeignKey),
		)

		plan.RefuseForeignKeyAdds(&report, false)

		require.Len(t, report.Statements, 4)
		assertRefused(t, report.Statements[1])
		for _, i := range []int{0, 2, 3} {
			st := report.Statements[i]
			assert.Equal(t, router.DispositionExecute, st.Disposition, st.SQL)
			assert.Equal(t, []string{st.SQL}, st.ExecSQL, st.SQL)
		}
		assert.Equal(t, router.DispositionRefuse, report.Disposition)
		assert.Equal(t, verdict.ReasonForeignKeyRefused, report.Reason)
	})

	t.Run("new table that declares a key", func(t *testing.T) {
		report := newReport(executable("CREATE TABLE kids (id bigint PRIMARY KEY, parent_id bigint REFERENCES parents(id))", schemadiff.ChangeCreateTable))

		plan.RefuseForeignKeyAdds(&report, true)

		require.Len(t, report.Statements, 1)
		assertRefused(t, report.Statements[0])
		assert.Equal(t, router.DispositionRefuse, report.Disposition)
	})

	t.Run("new table without a key", func(t *testing.T) {
		report := newReport(executable("CREATE TABLE parents (id bigint PRIMARY KEY)", schemadiff.ChangeCreateTable))

		plan.RefuseForeignKeyAdds(&report, false)

		require.Len(t, report.Statements, 1)
		assert.Equal(t, router.DispositionExecute, report.Statements[0].Disposition)
		assert.Equal(t, router.DispositionExecute, report.Disposition)
		assert.Empty(t, report.Reason)
	})
}
