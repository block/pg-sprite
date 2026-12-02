package executor

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// These tests run the NOT NULL part of the constraint step against the
// server: one helper CHECK covers every column the parent declares NOT
// NULL, so the table is scanned once, and a rerun from wherever a stop left
// the helper converges.

// shipmentsParent declares three NOT NULL columns, one whose name needs
// quoting. shipments_2027 allows NULL in all three and holds none, so the
// step gives it one helper and sets each column NOT NULL.
const shipmentsParent = `
	CREATE TABLE %[1]s.shipments (
		id bigint NOT NULL,
		shipped date NOT NULL,
		"Carrier Code" text NOT NULL,
		note text
	) PARTITION BY RANGE (shipped);
	CREATE TABLE %[1]s.shipments_2027 (
		id bigint,
		shipped date,
		"Carrier Code" text,
		note text
	);
	INSERT INTO %[1]s.shipments_2027 VALUES
		(1, '2027-01-02', 'DHL', NULL),
		(2, '2027-06-30', 'UPS', 'fragile')`

// shipmentsHelperExpr is the helper's expression as the server prints it:
// each column's IS NOT NULL, in the parent's column order, ANDed.
const shipmentsHelperExpr = `((id IS NOT NULL) AND (shipped IS NOT NULL) AND ("Carrier Code" IS NOT NULL))`

const attachShipments2027 = `ALTER TABLE %[1]s.shipments
	ATTACH PARTITION %[1]s.shipments_2027
	FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`

type ranStatement struct {
	op  progress.Operation
	sql string
}

func recordStatements(ran *[]ranStatement) attachProofStatementStarted {
	return func(op progress.Operation, sql string) { *ran = append(*ran, ranStatement{op: op, sql: sql}) }
}

func setNotNullSQL(f attachProofFixture, table, column string) string {
	return "ALTER TABLE " + pgx.Identifier{f.schema, table}.Sanitize() + " ALTER COLUMN " + pgx.Identifier{column}.Sanitize() + " SET NOT NULL"
}

// provedNotNull counts the server's notices that SET NOT NULL proved a
// column from the table's validated CHECKs instead of scanning it.
func provedNotNull(notices []string) int {
	proved := 0
	for _, n := range notices {
		if strings.Contains(n, "are sufficient to prove that it does not contain nulls") {
			proved++
		}
	}
	return proved
}

// With three NOT NULL columns, the step adds one helper CHECK and validates
// it once, the only scan of the table. Each column's SET NOT NULL then
// proves the column from that one CHECK and scans nothing: PostgreSQL
// splits a validated CHECK's top-level AND into its terms before it tries
// the proof (ConstraintImpliedByRelConstraint). The helper is dropped once
// all three are set, and the attach goes through.
func TestEnsureAttachConstraintsValidatesOneHelperForThreeNotNullColumns(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, shipmentsParent)
		pool, notices := noticePool(t, f.url)
		parent, table := f.tableOID(t, "shipments"), f.attachTable(t, "shipments_2027")
		helper := table.proof(attachProofNotNull, shipmentsHelperExpr, "")
		require.LessOrEqual(t, len(helper.name()), 63, "the helper's name fits the server's identifier limit")

		var ran []ranStatement
		results, err := ensureAttachConstraints(t.Context(), pool, parent, table, attachProofTestBudget, 0, nil, recordStatements(&ran))
		require.NoError(t, err)
		assert.Equal(t, []ranStatement{
			{op: progress.OperationBrief, sql: helper.addSQL()},
			{op: progress.OperationValidate, sql: helper.validateSQL()},
			{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "id")},
			{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "shipped")},
			{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "Carrier Code")},
			{op: progress.OperationBrief, sql: helper.dropSQL()},
		}, ran, "one VALIDATE, the only scan, then three SET NOT NULLs and the helper's drop")
		assert.Equal(t, []attachConstraintResult{
			{column: "id", action: attachConstraintSetNotNull},
			{column: "shipped", action: attachConstraintSetNotNull},
			{column: "Carrier Code", action: attachConstraintSetNotNull},
		}, results)
		assert.Equal(t, 3, provedNotNull(notices()), "each SET NOT NULL proved its column from the one helper instead of scanning")
		assert.Empty(t, f.checks(t, "shipments_2027"), "the helper is dropped")

		f.attach(t, attachShipments2027)
	})
}

// A stop can leave the helper at any point of its life. The rerun derives
// the same helper, since it covers the columns already NOT NULL too, and
// runs only what is left: a NOT VALID helper is validated, a validated one
// is used as it stands for the columns still nullable, and one left after
// the last SET NOT NULL is dropped.
func TestEnsureAttachConstraintsResumesFromWhereAStopLeftTheHelper(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		start := func(t *testing.T) (attachProofFixture, uint32, attachTable, attachProof) {
			f := newFixture(t)
			f.exec(t, shipmentsParent)
			table := f.attachTable(t, "shipments_2027")
			return f, f.tableOID(t, "shipments"), table, table.proof(attachProofNotNull, shipmentsHelperExpr, "")
		}

		t.Run("a stop after the helper's ADD", func(t *testing.T) {
			f, parent, table, helper := start(t)
			f.exec(t, `ALTER TABLE %[1]s.shipments_2027
				ADD CONSTRAINT `+pgx.Identifier{helper.name()}.Sanitize()+`
				CHECK ((id IS NOT NULL) AND (shipped IS NOT NULL) AND ("Carrier Code" IS NOT NULL)) NOT VALID`)

			var ran []ranStatement
			_, err := ensureAttachConstraints(t.Context(), f.pool, parent, table, attachProofTestBudget, 0, nil, recordStatements(&ran))
			require.NoError(t, err)
			assert.Equal(t, []ranStatement{
				{op: progress.OperationValidate, sql: helper.validateSQL()},
				{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "id")},
				{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "shipped")},
				{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "Carrier Code")},
				{op: progress.OperationBrief, sql: helper.dropSQL()},
			}, ran)
			assert.Empty(t, f.checks(t, "shipments_2027"))
		})

		t.Run("a stop after the first SET NOT NULL", func(t *testing.T) {
			f, parent, table, helper := start(t)
			f.prove(t, "shipments_2027", helper.name(), helper.expr)
			f.exec(t, `ALTER TABLE %[1]s.shipments_2027 ALTER COLUMN id SET NOT NULL`)
			pool, notices := noticePool(t, f.url)

			var ran []ranStatement
			results, err := ensureAttachConstraints(t.Context(), pool, parent, table, attachProofTestBudget, 0, nil, recordStatements(&ran))
			require.NoError(t, err)
			assert.Equal(t, []ranStatement{
				{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "shipped")},
				{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "Carrier Code")},
				{op: progress.OperationBrief, sql: helper.dropSQL()},
			}, ran, "no second VALIDATE: the helper the stopped run validated is used as it stands")
			assert.Equal(t, []attachConstraintResult{
				{column: "id", action: attachConstraintFound},
				{column: "shipped", action: attachConstraintSetNotNull},
				{column: "Carrier Code", action: attachConstraintSetNotNull},
			}, results)
			assert.Equal(t, 2, provedNotNull(notices()), "both remaining SET NOT NULLs proved their column from the helper")
			assert.Empty(t, f.checks(t, "shipments_2027"))
		})

		t.Run("a stop after the last SET NOT NULL", func(t *testing.T) {
			f, parent, table, helper := start(t)
			f.prove(t, "shipments_2027", helper.name(), helper.expr)
			f.exec(t, `ALTER TABLE %[1]s.shipments_2027
				ALTER COLUMN id SET NOT NULL,
				ALTER COLUMN shipped SET NOT NULL,
				ALTER COLUMN "Carrier Code" SET NOT NULL`)

			var ran []ranStatement
			results, err := ensureAttachConstraints(t.Context(), f.pool, parent, table, attachProofTestBudget, 0, nil, recordStatements(&ran))
			require.NoError(t, err)
			assert.Equal(t, []ranStatement{{op: progress.OperationBrief, sql: helper.dropSQL()}}, ran)
			assert.Equal(t, []attachConstraintResult{
				{column: "id", action: attachConstraintFound},
				{column: "shipped", action: attachConstraintFound},
				{column: "Carrier Code", action: attachConstraintFound},
			}, results)
			assert.Empty(t, f.checks(t, "shipments_2027"))
		})
	})
}

// A run stopped on a release that gave each column a helper of its own can
// leave those helpers behind: here id's, validated, after its SET NOT NULL,
// and shipped's, NOT VALID. Each is named from its one column's expression,
// which the step derives again and compares, so it is recognized as the
// step's own: the run adds the shared helper for the columns, and once every
// column is NOT NULL it drops the shared helper and then the two per-column
// ones, in name order.
func TestEnsureAttachConstraintsDropsPerColumnHelpersAnOlderReleaseLeft(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, shipmentsParent)
		parent, table := f.tableOID(t, "shipments"), f.attachTable(t, "shipments_2027")
		idHelper := table.proof(attachProofNotNull, "(id IS NOT NULL)", "")
		shippedHelper := table.proof(attachProofNotNull, "(shipped IS NOT NULL)", "")
		f.prove(t, "shipments_2027", idHelper.name(), idHelper.expr)
		f.exec(t, `ALTER TABLE %[1]s.shipments_2027 ALTER COLUMN id SET NOT NULL`)
		f.exec(t, `ALTER TABLE %[1]s.shipments_2027
			ADD CONSTRAINT `+pgx.Identifier{shippedHelper.name()}.Sanitize()+` CHECK (shipped IS NOT NULL) NOT VALID`)
		helper := table.proof(attachProofNotNull, shipmentsHelperExpr, "")
		older := []attachProof{idHelper, shippedHelper}
		slices.SortFunc(older, func(a, b attachProof) int { return strings.Compare(a.name(), b.name()) })

		var ran []ranStatement
		_, err := ensureAttachConstraints(t.Context(), f.pool, parent, table, attachProofTestBudget, 0, nil, recordStatements(&ran))
		require.NoError(t, err)
		assert.Equal(t, []ranStatement{
			{op: progress.OperationBrief, sql: helper.addSQL()},
			{op: progress.OperationValidate, sql: helper.validateSQL()},
			{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "shipped")},
			{op: progress.OperationBrief, sql: setNotNullSQL(f, "shipments_2027", "Carrier Code")},
			{op: progress.OperationBrief, sql: helper.dropSQL()},
			{op: progress.OperationBrief, sql: older[0].dropSQL()},
			{op: progress.OperationBrief, sql: older[1].dropSQL()},
		}, ran)
		assert.Empty(t, f.checks(t, "shipments_2027"), "no helper of either release is left")

		f.attach(t, attachShipments2027)
	})
}

// A composite column the table already declares NOT NULL needs nothing, and
// its IS NOT NULL is the row test, which the row (1, NULL) fails. The helper
// leaves it out, so its validation passes and the other column is set.
func TestEnsureAttachConstraintsLeavesACompositeNotNullColumnOutOfTheHelper(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TYPE %[1]s.pair AS (
				a int,
				b int
			);
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				p %[1]s.pair NOT NULL,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2027 (
				id bigint,
				p %[1]s.pair NOT NULL,
				day date
			);
			INSERT INTO %[1]s.events_2027 VALUES (1, ROW(1, NULL)::%[1]s.pair, '2027-01-02')`)
		table := f.attachTable(t, "events_2027")
		helper := table.proof(attachProofNotNull, "(id IS NOT NULL)", "")

		var ran []ranStatement
		results, err := ensureAttachConstraints(t.Context(), f.pool, f.tableOID(t, "events"), table, attachProofTestBudget, 0, nil, recordStatements(&ran))
		require.NoError(t, err)
		assert.Equal(t, []ranStatement{
			{op: progress.OperationBrief, sql: helper.addSQL()},
			{op: progress.OperationValidate, sql: helper.validateSQL()},
			{op: progress.OperationBrief, sql: setNotNullSQL(f, "events_2027", "id")},
			{op: progress.OperationBrief, sql: helper.dropSQL()},
		}, ran)
		assert.Equal(t, []attachConstraintResult{
			{column: "id", action: attachConstraintSetNotNull},
			{column: "p", action: attachConstraintFound},
		}, results)
		assert.Empty(t, f.checks(t, "events_2027"))
	})
}

// A NULL in region stops the first run at the helper's validation, which
// leaves the helper over id and region NOT VALID, refusing new NULLs in
// both. The operator then loosens the parent with
//
//	ALTER TABLE orders ALTER COLUMN region DROP NOT NULL
//
// and the rerun derives a helper over id alone, under another name. Once id
// is NOT NULL, the rerun drops both helpers: the one left for id and region
// would otherwise go on refusing a NULL region, which the parent allows.
func TestEnsureAttachConstraintsDropsAHelperLeftForAColumnTheParentNoLongerRequires(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				region text NOT NULL,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_2027 (
				id bigint,
				region text,
				day date
			);
			INSERT INTO %[1]s.orders_2027 VALUES (1, NULL, '2027-01-02')`)
		parent, table := f.tableOID(t, "orders"), f.attachTable(t, "orders_2027")
		stale := table.proof(attachProofNotNull, "((id IS NOT NULL) AND (region IS NOT NULL))", "")
		helper := table.proof(attachProofNotNull, "(id IS NOT NULL)", "")

		_, err := ensureAttachConstraints(t.Context(), f.pool, parent, table, attachProofTestBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachProofViolation)
		require.Equal(t, map[string]bool{stale.name(): false}, f.checks(t, "orders_2027"), "the stop left the helper over id and region")

		f.exec(t, `ALTER TABLE %[1]s.orders ALTER COLUMN region DROP NOT NULL`)
		var ran []ranStatement
		_, err = ensureAttachConstraints(t.Context(), f.pool, parent, table, attachProofTestBudget, 0, nil, recordStatements(&ran))
		require.NoError(t, err)
		assert.Equal(t, []ranStatement{
			{op: progress.OperationBrief, sql: helper.addSQL()},
			{op: progress.OperationValidate, sql: helper.validateSQL()},
			{op: progress.OperationBrief, sql: setNotNullSQL(f, "orders_2027", "id")},
			{op: progress.OperationBrief, sql: helper.dropSQL()},
			{op: progress.OperationBrief, sql: stale.dropSQL()},
		}, ran)
		assert.Empty(t, f.checks(t, "orders_2027"), "no helper is left to refuse a NULL region")
	})
}

// When the operator loosens the parent's only NOT NULL column, region, after
// a NULL stopped the first run, the rerun has no column to set and adds no
// helper, and still drops the one the stop left over region.
func TestEnsureAttachConstraintsDropsAHelperLeftWhenTheParentNoLongerRequiresAnyColumn(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint,
				region text NOT NULL,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_2027 (
				id bigint,
				region text,
				day date
			);
			INSERT INTO %[1]s.orders_2027 VALUES (1, NULL, '2027-01-02')`)
		parent, table := f.tableOID(t, "orders"), f.attachTable(t, "orders_2027")
		stale := table.proof(attachProofNotNull, "(region IS NOT NULL)", "")

		_, err := ensureAttachConstraints(t.Context(), f.pool, parent, table, attachProofTestBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachProofViolation)
		require.Equal(t, map[string]bool{stale.name(): false}, f.checks(t, "orders_2027"), "the stop left the helper over region")

		f.exec(t, `ALTER TABLE %[1]s.orders ALTER COLUMN region DROP NOT NULL`)
		var ran []ranStatement
		results, err := ensureAttachConstraints(t.Context(), f.pool, parent, table, attachProofTestBudget, 0, nil, recordStatements(&ran))
		require.NoError(t, err)
		assert.Empty(t, results, "the parent declares no NOT NULL column")
		assert.Equal(t, []ranStatement{{op: progress.OperationBrief, sql: stale.dropSQL()}}, ran)
		assert.Empty(t, f.checks(t, "orders_2027"), "no helper is left to refuse a NULL region")
	})
}

// A CHECK under the helper's prefix whose name is not the digest of its own
// expression is not one the step added, so the rerun leaves it.
func TestEnsureAttachConstraintsKeepsACheckUnderTheHelperPrefixItDidNotAdd(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, shipmentsParent)
		f.exec(t, `ALTER TABLE %[1]s.shipments_2027
			ADD CONSTRAINT pgsprite_attach_notnull_operator_own CHECK (note IS NOT NULL) NOT VALID`)

		_, err := ensureAttachConstraints(t.Context(), f.pool, f.tableOID(t, "shipments"), f.attachTable(t, "shipments_2027"),
			attachProofTestBudget, 0, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{"pgsprite_attach_notnull_operator_own": false}, f.checks(t, "shipments_2027"))
	})
}

// A nullable composite column is refused before anything is added, even
// with a nullable plain column ahead of it: no helper is validated and id
// is not set NOT NULL.
func TestEnsureAttachConstraintsRefusesACompositeColumnBeforeSettingAnEarlierOne(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TYPE %[1]s.pair AS (
				a int,
				b int
			);
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				p %[1]s.pair NOT NULL,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2027 (
				id bigint,
				p %[1]s.pair,
				day date
			);
			INSERT INTO %[1]s.events_2027 VALUES (1, ROW(1, NULL)::%[1]s.pair, '2027-01-02')`)

		var ran []ranStatement
		_, err := ensureAttachConstraints(t.Context(), f.pool, f.tableOID(t, "events"), f.attachTable(t, "events_2027"),
			attachProofTestBudget, 0, nil, recordStatements(&ran))
		require.ErrorIs(t, err, errAttachColumnRowType)
		assert.Empty(t, ran, "nothing was added or set")
		assert.False(t, f.notNull(t, "events_2027", "id"))
		assert.Empty(t, f.checks(t, "events_2027"))
	})
}

// A table whose columns are already NOT NULL needs no proof: the step adds,
// validates, and drops nothing, so a rerun after the last SET NOT NULL does
// not scan the table again.
func TestEnsureAttachConstraintsAddsNoHelperWhenEveryColumnIsAlreadyNotNull(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, shipmentsParent)
		f.exec(t, `ALTER TABLE %[1]s.shipments_2027
			ALTER COLUMN id SET NOT NULL,
			ALTER COLUMN shipped SET NOT NULL,
			ALTER COLUMN "Carrier Code" SET NOT NULL`)

		var ran []ranStatement
		results, err := ensureAttachConstraints(t.Context(), f.pool, f.tableOID(t, "shipments"), f.attachTable(t, "shipments_2027"),
			attachProofTestBudget, 0, nil, recordStatements(&ran))
		require.NoError(t, err)
		assert.Empty(t, ran, "no helper is added, validated or dropped")
		assert.Equal(t, []attachConstraintResult{
			{column: "id", action: attachConstraintFound},
			{column: "shipped", action: attachConstraintFound},
			{column: "Carrier Code", action: attachConstraintFound},
		}, results)
	})
}
