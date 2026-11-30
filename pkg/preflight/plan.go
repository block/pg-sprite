package preflight

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// CheckPlanPrivileges proves the connected role can plan a desired-state file
// for a table in schema: USAGE on schema, and CREATE on the database for the
// scratch schema every declarative plan builds the desired table in.
// CREATE SCHEMA needs the database privilege, which a least-privilege
// application role often lacks, and without USAGE the schema's own types and
// sequences are invisible to the plan. Without this check either gap fails
// later with an error that names no grant, so each is returned as a typed
// *PrivilegeError carrying the exact statement: USAGE at TierConnect first,
// then CREATE at TierPlan. An empty schema means the session's
// current_schema(). A schema that does not exist is left to the plan, which
// reports it.
//
// db may be a pool, a connection or a transaction: the check reads only
// session facts, so it answers for the session that builds the scratch
// schema when given that session.
func CheckPlanPrivileges(ctx context.Context, db rowQuerier, schema string) error {
	// INV: CO-9 — every relation, function, and operator is
	// pg_catalog-qualified.
	const q = `
		SELECT current_user::pg_catalog.text,
		       pg_catalog.current_database()::pg_catalog.text,
		       pg_catalog.has_database_privilege(current_user, pg_catalog.current_database(), 'CREATE'),
		       s.nspname,
		       COALESCE(pg_catalog.has_schema_privilege(current_user, n.oid, 'USAGE'), true)
		FROM (SELECT CASE WHEN $1 OPERATOR(pg_catalog.=) '' THEN pg_catalog.current_schema() ELSE $1 END AS nspname) s
		LEFT JOIN pg_catalog.pg_namespace n ON n.nspname OPERATOR(pg_catalog.=) s.nspname`
	var role, database string
	var target *string
	var create, usage bool
	if err := db.QueryRow(ctx, q, schema).Scan(&role, &database, &create, &target, &usage); err != nil {
		return fmt.Errorf("check the access planning schema %q needs: %w", schema, err)
	}
	if !usage && target != nil {
		return schemaUsageRefusal(role, *target)
	}
	if !create {
		return planCreateRefusal(role, database)
	}
	return nil
}

// planCreateRefusal is the typed refusal for a role without CREATE on the
// database, carrying the exact provisioning statement.
func planCreateRefusal(role, database string) *PrivilegeError {
	return &PrivilegeError{
		Tier:  TierPlan,
		Check: fmt.Sprintf("has_database_privilege(%s, %s, 'CREATE')", role, database),
		Grant: fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s",
			pgx.Identifier{database}.Sanitize(), pgx.Identifier{role}.Sanitize()),
	}
}
