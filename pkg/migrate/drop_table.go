package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// DropTableFormatVersion identifies the JSON shape of [DropTablePreview].
// It is bumped whenever a field is added, removed, or changes meaning; a
// consumer must reject a version it does not know.
const DropTableFormatVersion = 1

// DropTableRequest is the reviewed drop of one whole table: the front door
// for a table whose desired file was deleted, which a desired-state plan
// never drops because it plans one file's table at a time. The table drop
// takes its two acknowledgements on the request, as a desired-state run
// takes its own: ExpectedFingerprint pins the definition a reviewer read in
// the preview, and AllowDestructive names the table whose loss they accept.
type DropTableRequest struct {
	// Schema and Table name the table to drop.
	Schema string
	Table  string
	// ExpectedFingerprint is the preview's Fingerprint the reviewer pinned.
	// A run whose table now has another definition refuses, dropping
	// nothing.
	ExpectedFingerprint string
	// AllowDestructive must name Schema.Table: the acknowledgement that the
	// table and every row in it are lost.
	AllowDestructive string
}

// DropTablePreview is what a reviewed table drop would do now: the table's
// definition as the drop would remove it, the fingerprint a run pins, and
// whether a run with the request's flags would drop it. It reads the table
// without locking it; the run reads it again under its lock.
type DropTablePreview struct {
	// FormatVersion is DropTableFormatVersion.
	FormatVersion int `json:"format_version"`
	// Schema and Table name the table.
	Schema string `json:"schema"`
	Table  string `json:"table"`
	// ServerVersion is the server's server_version.
	ServerVersion string `json:"server_version"`
	// TableExists is false when no table has the name; the preview then
	// carries no definition or fingerprint.
	TableExists bool `json:"table_exists"`
	// Statement is the DROP TABLE the run executes, never with CASCADE.
	Statement string `json:"statement"`
	// Definition is everything the drop removes and everything that ties
	// the table to others, one fact per line, as
	// schemadiff.DroppedTableDefinition renders it. Rows are not part of
	// it: their loss is what the reviewer accepts.
	Definition string `json:"definition,omitempty"`
	// OID is the table's pg_class oid. It identifies the table itself, so a
	// table dropped and created again under the name with the same
	// definition has another one.
	OID uint32 `json:"oid,omitempty"`
	// Fingerprint identifies the table's name, OID, and Definition. A run
	// pins it with ExpectedFingerprint.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Destructive is always true: the drop discards the table and its rows.
	Destructive bool `json:"destructive"`
	// Disposition is execute when a run with the request's flags would drop
	// the table now, and refuse otherwise.
	Disposition router.Disposition `json:"disposition"`
	// Reason, Class, and Owner are the refusal's, when a gate of the front
	// door refuses: unsupported-statement for a table in the engine's own
	// schema, destructive-change without both acknowledgements,
	// plan-fingerprint-mismatch for a pin of another definition, or
	// insufficient-privileges for a role that cannot drop the table. A run
	// prints the same refusal (exit 2).
	Reason verdict.Reason `json:"reason,omitempty"`
	Class  verdict.Class  `json:"class,omitempty"`
	Owner  verdict.Owner  `json:"owner,omitempty"`
	// Cause narrows Reason: copy-and-swap-run-stopped when a stopped
	// copy-and-swap run on the table, or on the table whose shadow or
	// retained source it is, has to be finished or discarded first.
	Cause verdict.Cause `json:"cause,omitempty"`
	// Code is the executor's outcome code a run ends with when the table
	// cannot be dropped whatever the flags: table-not-found,
	// dropped-object-has-descendants, dropped-table-has-parent, or
	// dropped-table-has-dependents. A run reports it as a failed verdict
	// (exit 1), as executor.ExecuteDropTable does.
	Code executor.Code `json:"code,omitempty"`
	// Dependents name the objects that make PostgreSQL refuse the drop,
	// with Code dropped-table-has-dependents.
	Dependents []string `json:"dependents,omitempty"`
	// Detail explains a refusal and names what to do next.
	Detail string `json:"detail,omitempty"`

	// refusal is the gate's refusal behind Reason, for the run's verdict.
	refusal verdict.Refusal
	// blocked is the executor sentinel behind Code, for the run's error.
	blocked error
	// stopped is the copy-and-swap run the drop would orphan, if any.
	stopped dropStoppedRun
}

// dropStoppedRun is the stopped copy-and-swap run a drop of a table would
// orphan, and the table the run is on: the table itself, or, for a
// relation the copy-and-swap route named, the table it was derived from.
type dropStoppedRun struct {
	stoppedRun
	on string
}

// Qualified is the table's schema-qualified name in the engine's flat
// SCHEMA.TABLE spelling, the one AllowDestructive names.
func (p DropTablePreview) Qualified() string {
	return p.Schema + "." + p.Table
}

// PreviewDropTable reads the table req names and reports what a run of req
// would do now, executing nothing. The checks run in the order the run
// makes them: a missing table is reported first, then a table in the
// engine's own schema, such as the checkpoint table, then a stopped
// copy-and-swap run on the table, or on the table whose shadow or retained
// source it is, whose shadow, checkpoint row, and slot or write fence the
// drop would orphan, then a table that cannot be dropped
// whatever the flags (in a partition or inheritance hierarchy, or depended
// on by a view, another table's foreign key, or another object), then a
// role that cannot drop it, then the acknowledgements. An AllowDestructive
// that names another table is a usage error ([ErrAllowDestructiveMismatch])
// before anything is read. The dependents read is a planning fact: the
// server's refusal at execution stays the backstop for one created later.
func PreviewDropTable(ctx context.Context, pool *pgxpool.Pool, req DropTableRequest) (DropTablePreview, error) {
	if err := checkDropTableRequest(req); err != nil {
		return DropTablePreview{}, err
	}
	stopped, err := findDropStoppedRun(ctx, pool, req.Schema, req.Table)
	if err != nil {
		return DropTablePreview{}, err
	}
	return previewDropTable(ctx, pool, req, stopped)
}

// findDropStoppedRun reads the stopped copy-and-swap run a drop of
// schema.table would orphan. For a name the copy-and-swap route derives, a
// shadow or a retained source, that is the run of the table in the schema
// the name was derived from: dropping the shadow of a stopped run strands
// its checkpoint row and write fence on that table. A retained source whose
// run finished, or a derived name no table in the schema derives, has no
// run to orphan.
func findDropStoppedRun(ctx context.Context, pool *pgxpool.Pool, schema, table string) (dropStoppedRun, error) {
	on := table
	if schemadiff.IsEngineRelationName(table) {
		source, _, err := schemachange.SourceOfDerivedName(ctx, pool, schema, table)
		if errors.Is(err, schemachange.ErrNotDerivedName) {
			return dropStoppedRun{on: table}, nil
		}
		if err != nil {
			return dropStoppedRun{}, fmt.Errorf("find the table %s.%s was derived from: %w", schema, table, err)
		}
		on = source
	}
	stopped, err := findStoppedRun(ctx, pool, schema, on)
	if err != nil {
		return dropStoppedRun{}, err
	}
	return dropStoppedRun{stoppedRun: stopped, on: on}, nil
}

// checkDropTableRequest refuses a request that names no table, and an
// AllowDestructive that names another table, before anything is read.
func checkDropTableRequest(req DropTableRequest) error {
	if req.Schema == "" || req.Table == "" {
		return fmt.Errorf("%w: a table drop needs a schema and a table, got %q.%q",
			executor.ErrInvariantViolation, req.Schema, req.Table)
	}
	if req.AllowDestructive == "" {
		return nil
	}
	return checkAllowDestructiveAck(req.Schema+"."+req.Table, req.AllowDestructive)
}

// previewDropTable is PreviewDropTable once the stopped copy-and-swap run
// on the table, if any, has been read.
func previewDropTable(ctx context.Context, pool *pgxpool.Pool, req DropTableRequest, stopped dropStoppedRun) (DropTablePreview, error) {
	p := DropTablePreview{
		FormatVersion: DropTableFormatVersion,
		Schema:        req.Schema,
		Table:         req.Table,
		Destructive:   true,
		Disposition:   router.DispositionRefuse,
		stopped:       stopped,
	}
	var err error
	if p.Statement, err = statement.Canonical("DROP TABLE " + pgx.Identifier{req.Schema, req.Table}.Sanitize()); err != nil {
		return DropTablePreview{}, fmt.Errorf("render the drop of %s: %w", p.Qualified(), err)
	}
	if p.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return DropTablePreview{}, err
	}
	m, err := schemadiff.Introspect(ctx, pool, req.Schema, req.Table)
	if errors.Is(err, schemadiff.ErrTableNotFound) {
		p.Code, p.blocked = executor.CodeTableNotFound, executor.ErrTableNotFound
		p.Detail = fmt.Sprintf("no table is named %s; nothing was dropped", p.Qualified())
		return p, nil
	}
	if err != nil {
		return DropTablePreview{}, fmt.Errorf("read %s before dropping it: %w", p.Qualified(), err)
	}
	p.TableExists = true
	if err := pool.QueryRow(ctx, dropTableOIDSQL, req.Schema, req.Table).Scan(&p.OID); err != nil {
		return DropTablePreview{}, fmt.Errorf("read the oid of %s: %w", p.Qualified(), err)
	}
	p.Definition = schemadiff.DroppedTableDefinition(m)
	p.Fingerprint = dropTableFingerprint(req.Schema, req.Table, p.OID, p.Definition)
	if req.Schema == preflight.EngineSchema {
		return p.refused(engineSchemaDropRefusal(), fmt.Sprintf(
			"%s is in %s, the schema pg-sprite keeps its own state in, such as every table's copy-and-swap checkpoint row; "+
				"pg-sprite never drops it; nothing was dropped", p.Qualified(), preflight.EngineSchema)), nil
	}
	// The stopped run comes before the blockers: its shadow's defaults can
	// depend on the table's sequences, and a dependents refusal naming the
	// shadow would hide the run whose discard removes it.
	if stopped.standing() {
		return p.refused(copySwapRunStoppedRefusal(), dropStoppedRunDetail(p, stopped)), nil
	}
	if blocked, err := dropTableBlocker(ctx, pool, &p, m); err != nil || blocked {
		return p, err
	}
	_, err = preflight.CheckPrivileges(ctx, pool, req.Schema, req.Table, preflight.Requirement{Tier: dropTableTier})
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return p.refused(insufficientPrivilegesRefusal(), privErr.Error()+"; nothing was dropped"), nil
	}
	if err != nil {
		return DropTablePreview{}, fmt.Errorf("check the privileges to drop %s: %w", p.Qualified(), err)
	}
	if req.AllowDestructive == "" || req.ExpectedFingerprint == "" {
		return p.refused(destructiveChangeRefusal(), fmt.Sprintf(
			"the drop discards %s and every row in it; pg-sprite drops a table only when the run pins the definition you reviewed "+
				"and names the table — review the definition, then rerun with --expect-fingerprint %s --allow-destructive %s",
			p.Qualified(), p.Fingerprint, p.Qualified())), nil
	}
	if req.ExpectedFingerprint != p.Fingerprint {
		return p.refused(fingerprintMismatchRefusal(), fmt.Sprintf(
			"the table's definition read now (fingerprint %s) is not the reviewed one (fingerprint %s); "+
				"the table changed since the review — review the definition again; nothing was dropped",
			p.Fingerprint, req.ExpectedFingerprint)), nil
	}
	p.Disposition = router.DispositionExecute
	return p, nil
}

// dropTableOIDSQL reads the pg_class oid of the table $2 in the schema $1.
// Every catalog name is qualified (CO-9).
const dropTableOIDSQL = `
SELECT c.oid
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
WHERE n.nspname OPERATOR(pg_catalog.=) $1
  AND c.relname OPERATOR(pg_catalog.=) $2`

// dropStoppedRunDetail explains the refusal of a drop that would orphan
// the stopped copy-and-swap run s, naming the table the run is on when the
// drop names that run's shadow or retained source instead.
func dropStoppedRunDetail(p DropTablePreview, s dropStoppedRun) string {
	detail := stoppedRunDetail(p.Schema+"."+s.on, s.stoppedRun, false) + "; nothing was dropped"
	if s.on == p.Table {
		return detail
	}
	return fmt.Sprintf("%s is a relation of the copy-and-swap run on %s.%s, and dropping it would strand that run: %s",
		p.Qualified(), p.Schema, s.on, detail)
}

// dropTableTier is the access a DROP TABLE needs: PostgreSQL lets only the
// table's owner drop a table.
const dropTableTier = preflight.TierAlterInPlace

// dropTableBlocker records on p why the table cannot be dropped whatever
// the flags, with the code and sentinel executor.ExecuteDropTable refuses
// with, and reports whether there is such a reason. The hierarchy checks
// mirror the executor's under the table's lock.
func dropTableBlocker(ctx context.Context, pool *pgxpool.Pool, p *DropTablePreview, m schemadiff.Model) (bool, error) {
	switch {
	case m.PartitionKey != "":
		p.block(executor.ErrDroppedObjectHasDescendants, fmt.Sprintf(
			"%s is partitioned, and dropping a partitioned table drops its partitions; nothing was dropped", p.Qualified()))
		return true, nil
	case len(m.InheritanceChildren) != 0:
		p.block(executor.ErrDroppedObjectHasDescendants, fmt.Sprintf(
			"%s has inheritance children (%s), and dropping it would drop them too; nothing was dropped",
			p.Qualified(), strings.Join(m.InheritanceChildren, ", ")))
		return true, nil
	case m.IsPartition || len(m.InheritsParents) != 0:
		p.block(executor.ErrDroppedTableHasParent, fmt.Sprintf(
			"%s is a partition or an inheritance child, and dropping it removes rows the table above it holds; nothing was dropped",
			p.Qualified()))
		return true, nil
	}
	var dependents []string
	for _, fk := range m.IncomingForeignKeys {
		dependents = append(dependents, fmt.Sprintf("constraint %s on table %s.%s", fk.Constraint, fk.Schema, fk.Table))
	}
	others, err := preflight.ReadTableDropDependents(ctx, pool, p.Schema, p.Table)
	if err != nil {
		return false, fmt.Errorf("read the objects that depend on %s: %w", p.Qualified(), err)
	}
	dependents = append(dependents, others...)
	if len(dependents) == 0 {
		return false, nil
	}
	p.Dependents = dependents
	verb := "depend"
	if len(dependents) == 1 {
		verb = "depends"
	}
	p.block(executor.ErrDroppedTableHasDependents, fmt.Sprintf(
		"%s %s on %s, and the drop never says CASCADE, so PostgreSQL refuses it; drop or change them first; nothing was dropped",
		strings.Join(dependents, ", "), verb, p.Qualified()))
	return true, nil
}

// block records a reason the table cannot be dropped whatever the flags.
func (p *DropTablePreview) block(sentinel error, detail string) {
	p.Code, p.blocked, p.Detail = executor.OutcomeCode(sentinel), sentinel, detail
}

// refused records a gate's refusal on the preview.
func (p DropTablePreview) refused(r verdict.Refusal, detail string) DropTablePreview {
	p.refusal = r
	p.Reason, p.Class, p.Owner, p.Cause = r.Reason(), r.Class(), r.Owner(), r.Cause()
	p.Detail = detail
	return p
}

// dropTableFingerprint identifies one reviewed table drop: the operation,
// the table's name and oid, and the definition the drop would remove. The
// oid binds the review to the table itself, so a table created again under
// the name with the same definition needs a review of its own. Each field
// ends with a unit separator, so adjacent fields can never collide by
// concatenation, and the operation leads, so another operation on the same
// table, such as moving it aside, can never share a drop's fingerprint.
func dropTableFingerprint(schema, table string, oid uint32, definition string) string {
	h := sha256.New()
	for _, field := range []string{"drop-table", schema, table, strconv.FormatUint(uint64(oid), 10), definition} {
		h.Write([]byte(field))
		h.Write([]byte{0x1f})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
