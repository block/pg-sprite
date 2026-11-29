package preflight_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/preflight"
)

// The swap runs as the table's owner, which the engine role takes on with
// SET ROLE, and renames every extended-statistics object on the table; an
// object outside the table's schema also takes in the new table's copy,
// moved there with ALTER STATISTICS … SET SCHEMA. PostgreSQL lets only the
// object's owner do either, with USAGE and CREATE on the object's schema.
// The tests here give the copy-and-swap preflight a table whose objects
// lack one of those and check that it refuses before anything is written,
// naming the grant that admits the run.

// newStatisticsFixture is the privilege fixture with the engine role
// holding the whole copy-and-swap tier through its membership in the
// owner, which holds USAGE and CREATE on the table's schema, and the table
// orders, owned by the owner, carrying orders_qty_sku_stat in the table's
// schema, owned by the owner too. It returns the fixture.
func newStatisticsFixture(t *testing.T) privilegeFixture {
	t.Helper()
	f := newPrivilegeFixture(t)
	f.grant(t, fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		f.schema, pgx.Identifier{f.owner}.Sanitize()))
	f.grant(t, fmt.Sprintf("GRANT %s TO %s",
		pgx.Identifier{f.owner}.Sanitize(), pgx.Identifier{f.role}.Sanitize()))
	f.grant(t, fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint PRIMARY KEY,
		    qty integer NOT NULL,
		    sku text NOT NULL
		);
		ALTER TABLE %[1]s.orders OWNER TO %[2]s;
		CREATE STATISTICS %[1]s.orders_qty_sku_stat (ndistinct)
		ON qty, sku
		FROM %[1]s.orders;
		ALTER STATISTICS %[1]s.orders_qty_sku_stat OWNER TO %[2]s`,
		f.schema, pgx.Identifier{f.owner}.Sanitize()))
	return f
}

// checkStatisticsFixture runs the copy-and-swap preflight on the
// fixture's orders table for a run that blocks writes.
func checkStatisticsFixture(t *testing.T, f privilegeFixture) error {
	t.Helper()
	_, err := preflight.CheckCopySwap(t.Context(), f.engine, f.schema, "orders",
		preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk})
	return err
}

// An object in the table's schema owned by the table's owner needs no
// grant beyond the copy-and-swap tier: the preflight admits the table.
func TestCheckCopySwapAdmitsAStatisticsObjectTheOwnerOwnsInTheTablesSchema(t *testing.T) {
	f := newStatisticsFixture(t)
	require.NoError(t, checkStatisticsFixture(t, f))
}

// stats.orders_stats lives in a schema the table's owner can neither use
// nor create in. The preflight asks for USAGE first and, once granted, for
// CREATE, each granted to the owner because the swap runs as the owner: a
// grant to the engine role alone admits nothing. With both, the table is
// admitted, and the object in the table's schema needs nothing more.
func TestCheckCopySwapRefusesAStatisticsObjectInASchemaTheOwnerCannotCreateIn(t *testing.T) {
	f := newStatisticsFixture(t)
	stats := testutil.NewSchema(t, f.admin)
	f.grant(t, fmt.Sprintf(`
		CREATE STATISTICS %[1]s.orders_stats (dependencies)
		ON qty, sku
		FROM %[2]s.orders;
		ALTER STATISTICS %[1]s.orders_stats OWNER TO %[3]s`,
		stats, f.schema, pgx.Identifier{f.owner}.Sanitize()))

	err := checkStatisticsFixture(t, f)
	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, preflight.TierCopyAndSwap, privErr.Tier)
	assert.Equal(t, fmt.Sprintf("has_schema_privilege(%s, %s, 'USAGE')", f.owner, stats), privErr.Check)
	assert.Equal(t, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
		pgx.Identifier{stats}.Sanitize(), pgx.Identifier{f.owner}.Sanitize()), privErr.Grant)
	f.grant(t, privErr.Grant)

	// CREATE granted to the engine role is not the owner's, and the swap
	// runs as the owner.
	f.grant(t, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s", stats, pgx.Identifier{f.role}.Sanitize()))
	err = checkStatisticsFixture(t, f)
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, fmt.Sprintf("has_schema_privilege(%s, %s, 'CREATE')", f.owner, stats), privErr.Check)
	assert.Equal(t, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{stats}.Sanitize(), pgx.Identifier{f.owner}.Sanitize()), privErr.Grant)
	assert.Contains(t, privErr.Error(), stats+".orders_stats", "the refusal names the object")

	f.grant(t, privErr.Grant)
	require.NoError(t, checkStatisticsFixture(t, f))
}

// A statistics object can be owned by another role than its table's: the
// role that runs CREATE STATISTICS owns the object, and a member of the
// owning role may run it. Only an object's owner can rename it, so the
// preflight refuses such an object wherever it lives, here in the table's
// own schema, and asks for the object to be handed to the table's owner
// rather than for a membership that would hand the owner everything the
// other role holds.
func TestCheckCopySwapRefusesAStatisticsObjectTheOwnerDoesNotOwn(t *testing.T) {
	f := newStatisticsFixture(t)
	member := testutil.NewRole(t, f.admin, "NOLOGIN")
	f.grant(t, fmt.Sprintf(`
		CREATE STATISTICS %[1]s.orders_member_stat (mcv)
		ON qty, sku
		FROM %[1]s.orders;
		GRANT CREATE ON SCHEMA %[1]s TO %[2]s;
		ALTER STATISTICS %[1]s.orders_member_stat OWNER TO %[2]s`,
		f.schema, pgx.Identifier{member}.Sanitize()))

	err := checkStatisticsFixture(t, f)
	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, preflight.TierCopyAndSwap, privErr.Tier)
	assert.Equal(t, fmt.Sprintf("pg_has_role(%s, %s, 'USAGE')", f.owner, member), privErr.Check)
	assert.Equal(t, fmt.Sprintf("ALTER STATISTICS %s OWNER TO %s",
		pgx.Identifier{f.schema, "orders_member_stat"}.Sanitize(), pgx.Identifier{f.owner}.Sanitize()), privErr.Grant)
	assert.Contains(t, privErr.Error(), f.schema+".orders_member_stat", "the refusal names the object")

	f.grant(t, privErr.Grant)
	require.NoError(t, checkStatisticsFixture(t, f))
}

// The privilege ladder checks CREATE on the table's schema for the engine
// role, which a grant made to the engine role directly satisfies while the
// table's owner, the role the swap runs as, holds nothing there. The swap
// renames orders_qty_sku_stat in the table's schema as the owner, so the
// preflight asks the owner for USAGE and then CREATE on the table's own
// schema too, and admits the table once the owner holds both.
func TestCheckCopySwapRefusesAStatisticsObjectInTheTablesSchemaTheOwnerCannotCreateIn(t *testing.T) {
	f := newPrivilegeFixture(t)
	f.grant(t, fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		f.schema, pgx.Identifier{f.role}.Sanitize()))
	f.grant(t, fmt.Sprintf("GRANT %s TO %s",
		pgx.Identifier{f.owner}.Sanitize(), pgx.Identifier{f.role}.Sanitize()))
	f.grant(t, fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint PRIMARY KEY,
		    qty integer NOT NULL,
		    sku text NOT NULL
		);
		ALTER TABLE %[1]s.orders OWNER TO %[2]s;
		CREATE STATISTICS %[1]s.orders_qty_sku_stat (ndistinct)
		ON qty, sku
		FROM %[1]s.orders;
		ALTER STATISTICS %[1]s.orders_qty_sku_stat OWNER TO %[2]s`,
		f.schema, pgx.Identifier{f.owner}.Sanitize()))

	err := checkStatisticsFixture(t, f)
	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, preflight.TierCopyAndSwap, privErr.Tier)
	assert.Equal(t, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
		pgx.Identifier{f.schema}.Sanitize(), pgx.Identifier{f.owner}.Sanitize()), privErr.Grant)
	f.grant(t, privErr.Grant)

	err = checkStatisticsFixture(t, f)
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{f.schema}.Sanitize(), pgx.Identifier{f.owner}.Sanitize()), privErr.Grant)
	f.grant(t, privErr.Grant)

	require.NoError(t, checkStatisticsFixture(t, f))
}

// A proof below the copy-and-swap tier carries a real owner but does not
// cover the swap: the check refuses it with an error that is no privilege
// refusal, before reading any statistics object.
func TestCheckCopySwapStatisticsAccessRefusesAnAlterInPlaceProofWithAnOwner(t *testing.T) {
	f := newStatisticsFixture(t)
	proof, err := preflight.CheckPrivileges(t.Context(), f.engine, f.schema, "orders",
		preflight.Requirement{Tier: preflight.TierAlterInPlace})
	require.NoError(t, err)
	require.Equal(t, f.owner, proof.Owner())

	err = preflight.CheckCopySwapStatisticsAccess(t.Context(), f.engine, f.schema, "orders", proof)
	require.Error(t, err)
	var privErr *preflight.PrivilegeError
	assert.NotErrorAs(t, err, &privErr)
}
