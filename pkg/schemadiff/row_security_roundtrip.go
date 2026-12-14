package schemadiff

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// IntrospectDesiredWithRowSecurity materializes an explicitly RLS-scoped file in
// a rolled-back scratch transaction. Roles and qualified helpers must exist;
// this never provisions authentication or changes the live table. schema is
// the target schema the table lives in: the table's own definition resolves
// that schema's types and functions by the bare names live introspection
// prints, as IntrospectDesired does, and the extension schemas the
// declaration names as well. Policy expressions still resolve nothing but
// the scratch schema, so their helpers must be qualified.
func IntrospectDesiredWithRowSecurity(ctx context.Context, db *pgxpool.Pool, schema string, desired statement.DesiredWithRowSecurity) (Model, error) {
	if desired.Table() == "" {
		return Model{}, statement.ErrRowSecurityDeclaration
	}
	refs, err := rowSecurityReferences(schema, desired)
	if err != nil {
		return Model{}, err
	}
	return introspectDesiredStatements(ctx, db, desired.Table(), desired.Statements(), refs, desired.ExtensionSchemas())
}

// IntrospectDesiredWithRowSecurityTx materializes the declaration in a nested
// transaction (savepoint) and always rolls it back. The parent's locks survive.
// schema is resolved as in IntrospectDesiredWithRowSecurity.
func IntrospectDesiredWithRowSecurityTx(ctx context.Context, tx pgx.Tx, schema string, desired statement.DesiredWithRowSecurity) (Model, error) {
	if desired.Table() == "" {
		return Model{}, statement.ErrRowSecurityDeclaration
	}
	refs, err := rowSecurityReferences(schema, desired)
	if err != nil {
		return Model{}, err
	}
	scratch, err := tx.Begin(ctx)
	if err != nil {
		return Model{}, fmt.Errorf("begin desired row security savepoint: %w", err)
	}
	return introspectDesiredTransaction(ctx, scratch, desired.Table(), desired.Statements(), refs, desired.ExtensionSchemas())
}

// RenderWithRowSecurity exports the complete table-local RLS definition,
// including explicit DISABLE when RLS is off. The result is admitted only by
// ParseDesiredWithRowSecurity and cannot be passed to the live create executor.
// A partitioned parent is refused (ErrUnrenderablePartitionedRowSecurity).
func RenderWithRowSecurity(m Model) (string, error) {
	return renderWithRowSecurity(m, RenderOptions{RowSecurity: true})
}

func renderWithRowSecurity(m Model, opts RenderOptions) (string, error) {
	if m.PartitionKey != "" {
		return "", fmt.Errorf("render table %q: partitioned parent (PARTITION BY %s): %w", m.Table, m.PartitionKey, ErrUnrenderablePartitionedRowSecurity)
	}
	table := m
	table.RowSecurity = RowSecurity{}
	base, err := renderTable(table, opts)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(base)
	target := pgx.Identifier{m.Table}.Sanitize()
	if err := renderRowSecurity(&b, target, m.RowSecurity); err != nil {
		return "", err
	}
	out := b.String()
	if _, err := statement.ParseDesiredWithRowSecurity(out); err != nil {
		return "", fmt.Errorf("render row security for %q: %w", m.Table, err)
	}
	return out, nil
}

// RenderRowSecurity renders only settings, policies, and policy comments from
// a catalog model. It does not authorize execution; callers must admit the model
// and execute with pg_catalog as the search path, as used during introspection.
func RenderRowSecurity(schema string, m Model) ([]string, error) {
	if schema == "" || m.Table == "" {
		return nil, ErrUnrenderableRowSecurity
	}
	var b strings.Builder
	if err := renderRowSecurity(&b, pgx.Identifier{schema, m.Table}.Sanitize(), m.RowSecurity); err != nil {
		return nil, err
	}
	return splitRendered(b.String())
}

// splitRendered splits rendered row security into its statements' SQL.
func splitRendered(sql string) ([]string, error) {
	statements, err := statement.Split(sql)
	if err != nil {
		return nil, err
	}
	result := make([]string, len(statements))
	for i, st := range statements {
		result[i] = st.SQL
	}
	return result, nil
}

func renderRowSecurity(b *strings.Builder, target string, security RowSecurity) error {
	renderEnabled(b, target, security)
	renderForced(b, target, security)
	for _, policy := range security.Policies {
		if err := renderPolicy(b, target, policy); err != nil {
			return err
		}
	}
	return nil
}

// renderEnabled renders security's ENABLE or DISABLE ROW LEVEL SECURITY.
func renderEnabled(b *strings.Builder, target string, security RowSecurity) {
	state := "DISABLE"
	if security.Enabled {
		state = "ENABLE"
	}
	fmt.Fprintf(b, "\nALTER TABLE %s %s ROW LEVEL SECURITY;\n", target, state)
}

// renderForced renders security's FORCE or NO FORCE ROW LEVEL SECURITY.
func renderForced(b *strings.Builder, target string, security RowSecurity) {
	force := "NO FORCE"
	if security.Forced {
		force = "FORCE"
	}
	fmt.Fprintf(b, "ALTER TABLE %s %s ROW LEVEL SECURITY;\n", target, force)
}

func renderPolicy(b *strings.Builder, target string, p Policy) error {
	var command string
	switch p.Command {
	case PolicyAll:
		command = "ALL"
	case PolicySelect:
		command = "SELECT"
	case PolicyInsert:
		command = "INSERT"
	case PolicyUpdate:
		command = "UPDATE"
	case PolicyDelete:
		command = "DELETE"
	default:
		return fmt.Errorf("policy %q command %q: %w", p.Name, p.Command, ErrUnrenderableRowSecurity)
	}
	if len(p.Roles) == 0 {
		return fmt.Errorf("policy %q has no roles: %w", p.Name, ErrUnrenderableRowSecurity)
	}
	mode := "RESTRICTIVE"
	if p.Permissive {
		mode = "PERMISSIVE"
	}
	roles := make([]string, len(p.Roles))
	for i, role := range p.Roles {
		if role == "public" {
			roles[i] = "PUBLIC"
		} else {
			roles[i] = pgx.Identifier{role}.Sanitize()
		}
	}
	name := pgx.Identifier{p.Name}.Sanitize()
	fmt.Fprintf(b, "\nCREATE POLICY %s ON %s\n    AS %s FOR %s TO %s", name, target, mode, command, strings.Join(roles, ", "))
	if p.Using != nil {
		fmt.Fprintf(b, "\n    USING (%s)", *p.Using)
	}
	if p.WithCheck != nil {
		fmt.Fprintf(b, "\n    WITH CHECK (%s)", *p.WithCheck)
	}
	b.WriteString(";\n")
	if p.Comment != nil {
		renderPolicyComment(b, target, p)
	}
	return nil
}

// renderPolicyComment renders p's COMMENT ON POLICY, IS NULL when p has no
// comment, which removes one.
func renderPolicyComment(b *strings.Builder, target string, p Policy) {
	name := pgx.Identifier{p.Name}.Sanitize()
	if p.Comment == nil {
		fmt.Fprintf(b, "COMMENT ON POLICY %s ON %s IS NULL;\n", name, target)
		return
	}
	// E-string quoting preserves both quotes and backslashes regardless of
	// standard_conforming_strings. The name uses identifier quoting.
	comment := strings.ReplaceAll(*p.Comment, `\`, `\\`)
	comment = strings.ReplaceAll(comment, "'", "''")
	fmt.Fprintf(b, "COMMENT ON POLICY %s ON %s IS E'%s';\n", name, target, comment)
}

// ErrOnlyTableDiffers marks the error DiffWithRowSecurity returns when the
// row security matches and only the table definition differs, including
// when the table change is one the table's own plan refuses; the error then
// also wraps that refusal. The sentinel itself wraps nothing, but every
// error returned with it also wraps ErrUnsupportedChange, so a caller that
// treats every difference as a refusal still refuses.
// diffplan.PlanWithRowSecurity plans the table definition on its own
// instead, which leaves the row security unchanged and states the table
// refusal in its own terms.
var ErrOnlyTableDiffers = errors.New("the row security matches and only the table definition differs")

// DiffWithRowSecurity checks equality of a complete RLS-scoped declaration.
// Security deltas and mixed table/security changes return ErrUnsupportedChange,
// and table changes under matching row security return an error that wraps
// both it and ErrOnlyTableDiffers; this comparison never emits executable SQL. The dedicated
// atomic executor uses it to verify convergence. Table-only callers retain Diff.
func DiffWithRowSecurity(schema string, live, desired Model) ([]Change, error) {
	if live.Table != desired.Table {
		return nil, ErrDifferentTables
	}
	if !rowSecurityEqual(live.RowSecurity, desired.RowSecurity) {
		return nil, fmt.Errorf("row security differs; use the dedicated atomic RLS executor: %w", ErrUnsupportedChange)
	}
	live.RowSecurity = RowSecurity{}
	desired.RowSecurity = RowSecurity{}
	changes, err := Diff(schema, live, desired)
	if errors.Is(err, ErrUnsupportedChange) {
		return nil, fmt.Errorf("%w: %w", ErrOnlyTableDiffers, err)
	}
	if err != nil {
		return nil, err
	}
	if len(changes) != 0 {
		return nil, fmt.Errorf("%w: %w", ErrOnlyTableDiffers, ErrUnsupportedChange)
	}
	return changes, nil
}

func rowSecurityEqual(a, b RowSecurity) bool {
	if a.Enabled != b.Enabled || a.Forced != b.Forced {
		return false
	}
	return slices.EqualFunc(a.Policies, b.Policies, policyEqual)
}

// policyEqual reports whether a and b are the same policy with the same
// comment, the comparison the convergence check makes.
func policyEqual(a, b Policy) bool {
	return policyDefinitionEqual(a, b) && optionalTextEqual(a.Comment, b.Comment)
}

// policyDefinitionEqual reports whether a and b are the same policy, its
// comment aside: everything that decides who reads or writes which rows.
func policyDefinitionEqual(a, b Policy) bool {
	if a.Name != b.Name || a.Command != b.Command {
		return false
	}
	if a.Permissive != b.Permissive {
		return false
	}
	if !slices.Equal(a.Roles, b.Roles) {
		return false
	}
	if !optionalTextEqual(a.Using, b.Using) {
		return false
	}
	return optionalTextEqual(a.WithCheck, b.WithCheck)
}

func optionalTextEqual(a, b *string) bool {
	if a == nil {
		return b == nil
	}
	if b == nil {
		return false
	}
	return *a == *b
}

// rowSecurityReferences is what the scratch build of a row-security file
// copies before its statements run: an empty stand-in for each live table
// its foreign keys reference, in schema or in a schema
// desired.ForeignKeySchemas lists, so each key binds that copy and never
// takes a lock on the live table.
func rowSecurityReferences(schema string, desired statement.DesiredWithRowSecurity) (referencedFrom, error) {
	return desiredReferences(schema, desired.TableDefinition(), DesiredOptions{ForeignKeySchemas: desired.ForeignKeySchemas()})
}
