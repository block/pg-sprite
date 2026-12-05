package diffplan_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// sqlstateInvalidTextRepresentation is the SQLSTATE PostgreSQL raises for a
// label its enum type does not carry.
const sqlstateInvalidTextRepresentation = "22P02"

// orderStatusWithPending is the desired file for order_status after the
// change adds 'pending' between the live labels 'new' and 'paid'.
const orderStatusWithPending = `CREATE TYPE order_status AS ENUM ('new', 'pending', 'paid');`

// liveOrders creates a schema holding the enum type order_status, with the
// labels 'new' and 'paid', and a table orders whose status column uses it.
func liveOrders(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TYPE %[1]s.order_status AS ENUM ('new', 'paid');
		CREATE TABLE %[1]s.orders (
			id bigint PRIMARY KEY,
			status %[1]s.order_status NOT NULL DEFAULT 'new'
		);
		INSERT INTO %[1]s.orders VALUES (1, 'new'), (2, 'paid')`, schema))
	require.NoError(t, err)
	return pool, schema
}

// planWithPending plans desired against the live schema twice: as if
// order_status already carried 'pending', which the scratch build cannot
// resolve, and with order_status listed in AlteredEnumTypes. It returns the
// second plan's statements.
func planWithPending(t *testing.T, pool *pgxpool.Pool, schema string, desired statement.DesiredSchema) []string {
	t.Helper()
	_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: desired})
	require.Error(t, err, "the live type lacks 'pending' until the change adds it")
	var serverErr *pgconn.PgError
	require.ErrorAs(t, err, &serverErr)
	assert.Equal(t, sqlstateInvalidTextRepresentation, serverErr.Code, err.Error())

	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema:           schema,
		Desired:          desired,
		AlteredEnumTypes: []statement.DesiredEnumType{newEnumType(t, orderStatusWithPending)},
	})
	require.NoError(t, err)
	statements := make([]string, len(report.Statements))
	for i, st := range report.Statements {
		statements[i] = st.SQL
	}
	labels := liveLabels(t, pool, schema)
	assert.Equal(t, []string{"new", "paid"}, labels, "planning never adds the label to the live type")
	return statements
}

// liveLabels reads order_status's labels in sort order.
func liveLabels(t *testing.T, pool *pgxpool.Pool, schema string) []string {
	t.Helper()
	live, err := schemadiff.IntrospectEnumType(t.Context(), pool, schema, "order_status")
	require.NoError(t, err)
	return live.Labels
}

// A column default that names a label the same change adds plans as a SET
// DEFAULT once the type is listed in AlteredEnumTypes: the scratch build
// creates order_status with the label added, as the change leaves it.
func TestPlanSetsADefaultToALabelTheSameChangeAdds(t *testing.T) {
	pool, schema := liveOrders(t)
	desired := parseDesired(t, `
		CREATE TABLE orders (
			id bigint PRIMARY KEY,
			status order_status NOT NULL DEFAULT 'pending'
		);`)

	statements := planWithPending(t, pool, schema, desired)

	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN status SET DEFAULT 'pending'::order_status`, schema),
	}, statements)
}

// A partial index whose predicate names a label the same change adds plans
// as the index's build against the type as the change leaves it.
func TestPlanBuildsAPartialIndexOnALabelTheSameChangeAdds(t *testing.T) {
	pool, schema := liveOrders(t)
	desired := parseDesired(t, `
		CREATE TABLE orders (
			id bigint PRIMARY KEY,
			status order_status NOT NULL DEFAULT 'new'
		);
		CREATE INDEX orders_pending_idx ON orders (id) WHERE status = 'pending';`)

	statements := planWithPending(t, pool, schema, desired)

	assert.Equal(t, []string{
		fmt.Sprintf(`CREATE INDEX orders_pending_idx ON %s.orders USING btree (id) WHERE status = 'pending'::order_status`, schema),
	}, statements)
}

// A CHECK that names a label the same change adds plans as the constraint's
// addition, against the type as the change leaves it.
func TestPlanAddsACheckOnALabelTheSameChangeAdds(t *testing.T) {
	pool, schema := liveOrders(t)
	desired := parseDesired(t, `
		CREATE TABLE orders (
			id bigint PRIMARY KEY,
			status order_status NOT NULL DEFAULT 'new',
			CONSTRAINT orders_not_pending CHECK (status <> 'pending')
		);`)

	statements := planWithPending(t, pool, schema, desired)

	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE %s.orders ADD CONSTRAINT orders_not_pending CHECK (status <> 'pending'::order_status)`, schema),
	}, statements)
}

// A column added with a default that names a label the same change adds
// plans as one ADD COLUMN: the probe that proves whether adding it rewrites
// the table creates the type as the change leaves it too.
func TestPlanAddsAColumnDefaultingToALabelTheSameChangeAdds(t *testing.T) {
	pool, schema := liveOrders(t)
	desired := parseDesired(t, `
		CREATE TABLE orders (
			id bigint PRIMARY KEY,
			status order_status NOT NULL DEFAULT 'new',
			refund_status order_status NOT NULL DEFAULT 'pending'
		);`)

	statements := planWithPending(t, pool, schema, desired)

	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE %s.orders ADD COLUMN refund_status order_status DEFAULT ('pending'::order_status) NOT NULL`, schema),
	}, statements)
}

// A new table whose column defaults to a label the same change adds plans
// as its create, built on the scratch schema against the type as the change
// leaves it.
func TestPlanCreatesATableDefaultingToALabelTheSameChangeAdds(t *testing.T) {
	pool, schema := liveOrders(t)
	desired := parseDesired(t, `
		CREATE TABLE refunds (
			id bigint PRIMARY KEY,
			status order_status NOT NULL DEFAULT 'pending'
		);`)

	statements := planWithPending(t, pool, schema, desired)

	assert.Equal(t, []string{
		fmt.Sprintf(`CREATE TABLE %s.refunds (id bigint PRIMARY KEY, status order_status NOT NULL DEFAULT 'pending')`, schema),
	}, statements)
}

// A listed type the schema does not hold is refused before anything is
// built: a type the change creates belongs in NewEnumTypes, whose labels
// are the file's own.
func TestPlanRefusesAnAlteredEnumTypeTheSchemaLacks(t *testing.T) {
	pool, schema := liveOrders(t)
	desired := parseDesired(t, `
		CREATE TABLE orders (
			id bigint PRIMARY KEY,
			status order_status NOT NULL DEFAULT 'new'
		);`)

	_, err := diffplan.Plan(t.Context(), pool, diffplan.Request{
		Schema:           schema,
		Desired:          desired,
		AlteredEnumTypes: []statement.DesiredEnumType{newEnumType(t, `CREATE TYPE refund_status AS ENUM ('pending');`)},
	})

	var unsupported *schemadiff.UnsupportedChangeError
	require.ErrorAs(t, err, &unsupported)
	assert.Equal(t, schemadiff.CauseEnumTypeMissing, unsupported.Cause)
}
