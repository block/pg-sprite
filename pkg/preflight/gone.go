package preflight

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// GoneTable proves that no relation bears schema.table, for a discard of
// what a stopped copy-and-swap run on a table since dropped left behind:
// with the table gone there is no shape to prove, and the discard works
// from the table's names and its checkpoint row instead. It records the
// database the names were checked in, from which the run's slot and
// publication name derives (CopySwapDecodingName), and whether the
// connected role's replication access was verified, so a discard that
// would drop a slot can refuse a proof without it before dropping
// anything. It is minted only by CheckTableGone.
//
// The proof is time-of-check: nothing stops a table of the name from
// being created after it is minted, so its consumer reads the name again
// under the table's lock before it drops anything.
type GoneTable struct {
	database, schema, table string
	logicalDecoding         bool
}

// Database returns the catalog-resolved database the absence was checked
// in.
func (g GoneTable) Database() string { return g.database }

// Schema returns the schema the table was in. It need not still exist.
func (g GoneTable) Schema() string { return g.schema }

// Table returns the name of the table that no longer exists.
func (g GoneTable) Table() string { return g.table }

// DecodingName returns the name of the replication slot and publication a
// live run on the table created, derived from the database, schema, and
// table names alone (see CopySwapDecodingName), so the table need not
// exist for it.
func (g GoneTable) DecodingName() string {
	return CopySwapDecodingName(g.database, g.schema, g.table)
}

// LogicalDecoding reports whether CheckTableGone verified the connected
// role's replication access, which dropping a slot needs.
func (g GoneTable) LogicalDecoding() bool { return g.logicalDecoding }

// CheckTableGone verifies that no relation of any kind bears schema.table
// in the connected database, and, when logicalDecoding is set, that the
// connected role has replication access; a role without it is the
// *PrivilegeError naming the grant that gives it. Both the schema and the
// table must be named: a dropped table has no search_path resolution. A
// relation under the name is ErrRelationExists, whatever its kind: a
// table that exists is discarded under the shape proof instead
// (CheckCopySwapShape). A missing schema is no refusal, since a table in
// it is gone too. pg_class is visible regardless of privileges, so a
// missing grant cannot masquerade as absence.
func CheckTableGone(ctx context.Context, pool *pgxpool.Pool, schema, table string, logicalDecoding bool) (GoneTable, error) {
	if schema == "" || table == "" {
		return GoneTable{}, fmt.Errorf("check that %s is gone: the schema and the table must both be named", qualifiedName(schema, table))
	}
	// INV: CO-9 — every function, operator, relation, and type is
	// pg_catalog-qualified, so a planted overload on the session's
	// search_path cannot report an occupied name as free.
	const q = `
		SELECT current_user::pg_catalog.text,
		       pg_catalog.current_database()::pg_catalog.text,
		       (SELECT c.relkind::pg_catalog.text
		        FROM pg_catalog.pg_class c
		        JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		        WHERE n.nspname OPERATOR(pg_catalog.=) $1
		          AND c.relname OPERATOR(pg_catalog.=) $2)`
	var role, database string
	var relkind *string
	if err := pool.QueryRow(ctx, q, schema, table).Scan(&role, &database, &relkind); err != nil {
		return GoneTable{}, fmt.Errorf("check that %s is gone: %w", qualifiedName(schema, table), err)
	}
	if relkind != nil {
		return GoneTable{}, fmt.Errorf("%w: %s has relkind %q", ErrRelationExists, qualifiedName(schema, table), *relkind)
	}
	if logicalDecoding {
		if err := checkReplicationAccess(ctx, pool, role); err != nil {
			return GoneTable{}, err
		}
	}
	return GoneTable{database: database, schema: schema, table: table, logicalDecoding: logicalDecoding}, nil
}
