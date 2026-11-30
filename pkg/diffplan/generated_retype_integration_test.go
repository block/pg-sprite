package diffplan_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// newContactsTable creates contacts in a fresh schema with email as a
// varchar and a stored generated column that reads it. PostgreSQL stores
// the generation expression as it resolved it against the varchar, and
// prints it as lower((email)::text).
func newContactsTable(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.contacts (
			id bigint PRIMARY KEY,
			email varchar(100) NOT NULL,
			email_lower text GENERATED ALWAYS AS (lower(email)) STORED
		)`, schema))
	require.NoError(t, err)
	return pool, schema
}

// requireRefusedEmailRetype checks that the statement is the retype of
// email to text, refused because the generated column email_lower reads it.
func requireRefusedEmailRetype(t *testing.T, st plan.Statement, schema string) {
	t.Helper()
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.contacts ALTER COLUMN email TYPE text", schema), st.SQL)
	assert.Equal(t, schemadiff.ChangeAlterType, st.Kind)
	assert.Equal(t, router.DispositionRefuse, st.Disposition)
	require.Len(t, st.Decisions, 1)
	assert.Equal(t, planner.ReasonDependentGeneratedColumn, st.Decisions[0].Reason)
	assert.Equal(t, []string{fmt.Sprintf(`"%s"."contacts"."email_lower"`, schema)}, st.Decisions[0].DependentGeneratedColumns)
}

// A file that retypes a column a stored generated column reads, and keeps
// the generation expression's text, does not change the expression, though
// PostgreSQL prints it on the new type without the cast the live one
// carries: lower(email) where the live column says lower((email)::text).
// The plan is the retype on its own, refused for the generated column that
// reads email, with no SET EXPRESSION the file never asked for.
func TestPlanKeepsAGenerationExpressionWhoseTextTheFileKeepsAcrossARetype(t *testing.T) {
	pool, schema := newContactsTable(t)
	ds := parseDesired(t, `
		CREATE TABLE contacts (
			id bigint PRIMARY KEY,
			email text NOT NULL,
			email_lower text GENERATED ALWAYS AS (lower(email)) STORED
		);`)

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: ds})
	require.NoError(t, err)

	require.Len(t, report.Statements, 1, "only the retype: %v", report.Statements)
	requireRefusedEmailRetype(t, report.Statements[0], schema)
}

// A file that retypes the column and also changes the generation
// expression that reads it does change the expression, so the plan carries
// the SET EXPRESSION, refused as a stored generated column's rewrite, after
// the refused retype.
func TestPlanSetsAGenerationExpressionTheFileChangesAcrossARetype(t *testing.T) {
	pool, schema := newContactsTable(t)
	ds := parseDesired(t, `
		CREATE TABLE contacts (
			id bigint PRIMARY KEY,
			email text NOT NULL,
			email_lower text GENERATED ALWAYS AS (upper(email)) STORED
		);`)

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: ds})
	require.NoError(t, err)

	require.Len(t, report.Statements, 2, "the retype and the expression change: %v", report.Statements)
	requireRefusedEmailRetype(t, report.Statements[0], schema)
	set := report.Statements[1]
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.contacts ALTER COLUMN email_lower SET EXPRESSION AS (upper(email))", schema), set.SQL)
	assert.Equal(t, schemadiff.ChangeSetGeneratedExpression, set.Kind)
	assert.Equal(t, router.DispositionRefuse, set.Disposition)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, set.Reason)
}

// A file that replaces email with contact and generates email_lower from
// contact changes the expression. The live lower((email)::text) reads a
// column the file's table does not have, so its replay there is refused
// (42703) and matches nothing, and the plan carries the SET EXPRESSION
// the file asks for.
func TestPlanSetsTheExpressionWhenTheLiveOneReadsAColumnTheFileDrops(t *testing.T) {
	pool, schema := newContactsTable(t)
	ds := parseDesired(t, `
		CREATE TABLE contacts (
			id bigint PRIMARY KEY,
			contact text NOT NULL,
			email_lower text GENERATED ALWAYS AS (lower(contact)) STORED
		);`)

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: ds})
	require.NoError(t, err)

	var sets []string
	for _, st := range report.Statements {
		if st.Kind == schemadiff.ChangeSetGeneratedExpression {
			sets = append(sets, st.SQL)
		}
	}
	assert.Equal(t, []string{fmt.Sprintf(
		"ALTER TABLE %s.contacts ALTER COLUMN email_lower SET EXPRESSION AS (lower(contact))", schema)}, sets)
}
