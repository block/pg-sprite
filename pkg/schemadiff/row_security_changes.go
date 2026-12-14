package schemadiff

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// RenderRowSecurityChanges renders the statements that take live's row
// security to desired's, and nothing for what already matches: a DROP POLICY
// for each live policy desired lacks or defines differently, then each
// ENABLE/DISABLE or FORCE/NO FORCE setting that differs, then a CREATE POLICY,
// with its comment, for each desired policy live lacks or defines
// differently. A changed or renamed policy is a drop and a create, and every
// drop comes first because a policy name is unique per table. Policies match
// as the convergence check compares them, so a policy left alone is one that
// check already accepts. Like RenderRowSecurity, it does not authorize
// execution, and the statements run with pg_catalog as the search path.
func RenderRowSecurityChanges(schema string, live, desired Model) ([]string, error) {
	if schema == "" || desired.Table == "" {
		return nil, ErrUnrenderableRowSecurity
	}
	if live.Table != desired.Table {
		return nil, ErrDifferentTables
	}
	target := pgx.Identifier{schema, desired.Table}.Sanitize()
	before, after := live.RowSecurity, desired.RowSecurity
	var b strings.Builder
	for _, policy := range policiesNotIn(before.Policies, after.Policies) {
		fmt.Fprintf(&b, "DROP POLICY %s ON %s;\n", pgx.Identifier{policy.Name}.Sanitize(), target)
	}
	renderSettingChanges(&b, target, before, after)
	for _, policy := range policiesNotIn(after.Policies, before.Policies) {
		if err := renderPolicy(&b, target, policy); err != nil {
			return nil, err
		}
	}
	return splitRendered(b.String())
}

// renderSettingChanges renders each of after's ENABLE/DISABLE and FORCE/NO
// FORCE settings that differs from before's.
func renderSettingChanges(b *strings.Builder, target string, before, after RowSecurity) {
	if before.Enabled != after.Enabled {
		renderEnabled(b, target, after)
	}
	if before.Forced != after.Forced {
		renderForced(b, target, after)
	}
}

// policiesNotIn returns the policies of from that others holds no equal
// of, their names included, in from's order.
func policiesNotIn(from, others []Policy) []Policy {
	var missing []Policy
	for _, p := range from {
		if !slices.ContainsFunc(others, func(q Policy) bool { return policyEqual(p, q) }) {
			missing = append(missing, p)
		}
	}
	return missing
}
