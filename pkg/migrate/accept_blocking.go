package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

var (
	// ErrAcceptBlockingMismatch means the acknowledgement named a table other
	// than the one the accepted statement locks. Nothing has executed. The
	// error is an [AcknowledgementMismatchError] carrying both tables.
	ErrAcceptBlockingMismatch = errors.New("the accept-blocking acknowledgement must name the table the statement locks")
	// ErrAcceptBlockingRelationNotFound means the index or table the
	// accepted statement names does not exist or is not visible on the
	// session search_path, so there is no table to acknowledge. Nothing has
	// executed.
	ErrAcceptBlockingRelationNotFound = errors.New("the accepted statement names a relation that does not exist")
	// ErrAcceptBlockingWrongRelationKind means the accepted statement names a
	// relation that exists but is not what the statement operates on — a
	// table where DROP INDEX / REINDEX INDEX needs an index, or an index
	// where REINDEX TABLE needs a table — so there is no lock to
	// acknowledge. Nothing has executed.
	ErrAcceptBlockingWrongRelationKind = errors.New("the accepted statement names a relation of the wrong kind")
	// ErrAcceptBlockingNotSupported is returned by [RunDesired] when
	// Options.AcceptBlocking is set: the operator accepts one blocking
	// statement they wrote, and desired-state execution runs statements the
	// plan derived.
	ErrAcceptBlockingNotSupported = errors.New(
		"the accept-blocking acknowledgement applies to the imperative front door only; desired-state execution runs no blocking statement it was not told to")
)

// AcceptedRefusal returns the refusal's in-process proof when the
// acknowledgement applies to it: the caller supplied one and the proof is
// in the eligible set. Ineligible refusals — and a verdict whose proof does
// not validate, which this build's gate cannot produce — stand exactly as
// they would without the acknowledgement. [Run] makes this decision itself;
// it is exported so a front door that refuses gated statements before
// dialing can tell a gate refusal that needs the database ([GateReadsCatalog]
// names the other). Run does not accept a concurrent form even when this
// reports true: the passthrough's transaction cannot run it.
func AcceptedRefusal(ack string, v verdict.Verdict) (verdict.Refusal, bool) {
	if ack == "" {
		return verdict.Refusal{}, false
	}
	proof, err := v.Refusal()
	if err != nil {
		return verdict.Refusal{}, false
	}
	return proof, verdict.AcceptedBlockingEligible(proof)
}

// acceptBlocking runs a gate-refused single-relation index statement as-is
// under engine-owned lock and statement budgets, because the operator
// acknowledged the lock it takes. The refusal has already been produced and
// its proof found eligible; this resolves the table the statement locks, checks the
// acknowledgement names it, records the audit event, executes, and maps the
// outcome: a commit is the without-online-safety outcome carrying the
// accepted refusal's identity, an exhausted lock budget is a refusal (the
// statement never ran), a cancelled or failed statement is a failure, and a
// statement the executor or server will not run on this path is refused as
// unsupported.
func acceptBlocking(ctx context.Context, pool *pgxpool.Pool, st statement.Statement,
	refused verdict.Verdict, proof verdict.Refusal, opts Options, step int) (verdict.Verdict, error) {
	locked, err := lockedTable(ctx, pool, st.IndexRelation())
	if err != nil {
		return verdict.Verdict{}, err
	}
	// The gate's read found no index and this one did: another session
	// created it in between. The cause described the gate's read, not the
	// index this run drops, so the verdict does not carry it.
	if proof.Cause() == verdict.CauseIndexNotFound {
		proof = proof.WithCause("")
	}
	table := locked.qualified()
	if table != opts.AcceptBlocking {
		return verdict.Verdict{}, acceptBlockingMismatch(table, opts.AcceptBlocking, st.Kind())
	}
	if opts.AllowDestructive != "" {
		if err := checkAllowDestructiveAck(table, opts.AllowDestructive); err != nil {
			return verdict.Verdict{}, err
		}
	}
	heldVerdict, held, err := refuseOverStoppedRun(ctx, pool, st, locked.schema, locked.name)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if held {
		return heldVerdict, nil
	}
	// INV: RF-10 — accepting the lock is not accepting the loss: a dropped
	// index runs only when the destructive acknowledgement also names its
	// table.
	dropsIndex := st.Kind() == statement.KindDropIndex
	if dropsIndex {
		if opts.AllowDestructive == "" {
			usage, err := preflight.ReadIndexUsage(ctx, pool, locked.relationOID)
			if err != nil {
				return verdict.Verdict{}, fmt.Errorf("read usage of the index to drop on %s: %w; nothing was executed", table, err)
			}
			return dropIndexDestructiveVerdict(st, table, usage), nil
		}
		auditAllowDestructive(opts.audit(), st, table)
	}
	budget := executor.BlockingBudget{
		LockTimeout:      opts.Budget.Brief.LockTimeout,
		StatementTimeout: opts.Budget.Brief.StatementTimeout,
	}
	auditAcceptBlocking(opts.audit(), st, table, proof, budget)

	opts.startStep(step, st.SQL())
	start := time.Now()
	_, err = executor.ExecuteAcceptedBlocking(ctx, pool, st.SQL(), locked.preLock(), budget)
	elapsed := time.Since(start)
	logger := opts.logger()
	if errors.Is(err, executor.ErrInvalidBlockingBudget) {
		return verdict.Verdict{}, err
	}
	if errors.Is(err, executor.ErrUnsupportedAcceptedBlocking) {
		// Decided before or instead of execution, and permanent: the same
		// statement reproduces it every time.
		v := admissionRefusalVerdict(st, err, verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), false)
		v.Table = table
		return v, nil
	}
	var budgetErr *executor.BudgetError
	if errors.As(err, &budgetErr) && budgetErr.Cause == executor.CauseLock {
		// INV: AB-2 — the lock was never granted, so the statement never
		// ran; the refusal contract applies.
		v := budgetVerdict(st, budgetErr, false, false)
		v.Table = table
		logger.Debug("accepted blocking execution refused",
			"table", table, "reason", string(v.Reason), "cause", string(v.Cause), "elapsed", elapsed)
		return v, nil
	}
	if err != nil {
		// A statement-budget cancellation is a failure on this path, not a
		// refusal: the executor holds the acknowledged table's lock before
		// it submits the statement, so the bound cut off work the operator
		// accepted, and an ungranted lock always arrives as CauseLock
		// above. A materialized view is the one target the executor cannot
		// lock first; there the statement's own wait is what the bound
		// counted.
		v := failureVerdict(st, err, executor.SequenceReport{}, false)
		v.Table = table
		if _, ok := errors.AsType[*executor.BlockingOutcomeUnknownError](err); ok {
			// The client lost the transaction at or after submission, so the
			// verdict cannot claim the rollback a failed attempt normally
			// gets: the statement may have committed.
			v.Detail = fmt.Sprintf("outcome unknown: the connection or the caller's context ended after %s was submitted, "+
				"so whether it committed cannot be established from the client — inspect the catalog for %s before retrying",
				st.Kind(), table)
		}
		logger.Debug("accepted blocking execution failed",
			"table", table, "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("run accepted blocking statement on %s: %w", table, err)
	}
	logger.Debug("accepted blocking statement committed", "table", table, "elapsed", elapsed)

	v, err := refused.WithAcceptedBlocking(proof, budget.LockTimeout, budget.StatementTimeout)
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("%w: %w", executor.ErrInvariantViolation, err)
	}
	v.Table = table
	v.AllowedDestructive = dropsIndex
	v.Detail = fmt.Sprintf("the operator accepted the blocking form: it ran as-is under budgets (lock %s, statement %s) "+
		"with no online-safety guarantee; %s locked for the statement's duration",
		budget.LockTimeout, budget.StatementTimeout, lockedScope(table, locked, dropsIndex))
	return v, nil
}

// lockedScope names what an accepted statement held its lock on. A drop of
// a partitioned parent's index takes ACCESS EXCLUSIVE on the parent, every
// partition, and every partition's index, so the verdict says so rather
// than naming the parent alone.
func lockedScope(table string, locked acceptedTable, dropsIndex bool) string {
	if dropsIndex && locked.relkind == relkindPartitionedTable {
		return table + ", every partition of it, and every partition's index were"
	}
	return table + " was"
}

// acceptedTable is the table an accepted statement locks, as the catalog
// resolved it, with the relkind of that table and the OID of the relation
// the statement names (the index, or the table itself).
type acceptedTable struct {
	schema, name string
	relkind      string
	relationOID  uint32
}

// qualified renders the table as the acknowledgement must spell it.
func (t acceptedTable) qualified() string { return t.schema + "." + t.name }

// preLock names the table for the executor to lock before the statement,
// or nil for a materialized view, which LOCK TABLE cannot name; the
// statement then acquires its own locks.
func (t acceptedTable) preLock() pgx.Identifier {
	if t.relkind == relkindMaterializedView {
		return nil
	}
	return pgx.Identifier{t.schema, t.name}
}

const (
	relkindMaterializedView = "m"
	relkindPartitionedTable = "p"
)

// lockedTable resolves the table an accepted single-relation index statement
// locks: the owning table of a named index (DROP INDEX, REINDEX INDEX),
// read from the catalog, or the named table itself (REINDEX TABLE). An
// unqualified name resolves against the session search_path, exactly as
// the statement will when it runs on the same pool. A name that resolves
// to the wrong kind of relation is its own error, so an operator who typed
// a table where the statement needs an index is pointed at the statement,
// not at search_path and grants.
func lockedTable(ctx context.Context, pool *pgxpool.Pool, rel statement.IndexRelation) (acceptedTable, error) {
	if rel.Kind != statement.IndexRelationIndex && rel.Kind != statement.IndexRelationTable {
		return acceptedTable{}, fmt.Errorf("%w: accepted statement names no single relation", executor.ErrInvariantViolation)
	}
	// One row per resolved relation: its kind, and — when it is an index —
	// the table that owns it and that table's kind; for a table the owner
	// columns repeat the relation itself, so the result is always the table
	// the statement locks.
	//
	// INV: CO-9 — every function, operator, relation, and type is
	// pg_catalog-qualified, so a planted overload on the session's
	// search_path cannot change which table the acknowledgement is checked
	// against. to_regclass itself still resolves the bare name on that path,
	// exactly as the statement will.
	const q = `
		SELECT c.oid, c.relkind::pg_catalog.text,
		       COALESCE(tn.nspname, n.nspname),
		       COALESCE(t.relname, c.relname),
		       COALESCE(t.relkind, c.relkind)::pg_catalog.text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		LEFT JOIN pg_catalog.pg_index i ON i.indexrelid OPERATOR(pg_catalog.=) c.oid
		LEFT JOIN pg_catalog.pg_class t ON t.oid OPERATOR(pg_catalog.=) i.indrelid
		LEFT JOIN pg_catalog.pg_namespace tn ON tn.oid OPERATOR(pg_catalog.=) t.relnamespace
		WHERE c.oid OPERATOR(pg_catalog.=) pg_catalog.to_regclass($1)`
	name := regclassName(rel)
	var relkind string
	var table acceptedTable
	err := pool.QueryRow(ctx, q, name).Scan(&table.relationOID, &relkind, &table.schema, &table.name, &table.relkind)
	if errors.Is(err, pgx.ErrNoRows) {
		return acceptedTable{}, fmt.Errorf("%w: %s is not visible on the session search_path; nothing was executed",
			ErrAcceptBlockingRelationNotFound, name)
	}
	if err != nil {
		return acceptedTable{}, fmt.Errorf("resolve the table %s locks: %w", name, err)
	}
	if !relationKindMatches(rel.Kind, relkind) {
		return acceptedTable{}, fmt.Errorf("%w: %s is %s, and the statement needs %s; nothing was executed",
			ErrAcceptBlockingWrongRelationKind, name, describeRelkind(relkind), describeIndexRelationKind(rel.Kind))
	}
	return table, nil
}

// relationKindMatches reports whether a resolved pg_class.relkind is what
// the accepted statement operates on: an index (plain or partitioned) for
// DROP INDEX / REINDEX INDEX; a table, partitioned table, or materialized
// view for REINDEX TABLE, which is the set PostgreSQL itself accepts there.
func relationKindMatches(kind statement.IndexRelationKind, relkind string) bool {
	switch kind {
	case statement.IndexRelationIndex:
		return relkind == "i" || relkind == "I"
	case statement.IndexRelationTable:
		return relkind == "r" || relkind == "p" || relkind == relkindMaterializedView
	default:
		return false
	}
}

// describeRelkind names a pg_class.relkind for an operator-facing message.
func describeRelkind(relkind string) string {
	switch relkind {
	case "r":
		return "a table"
	case "p":
		return "a partitioned table"
	case "i":
		return "an index"
	case "I":
		return "a partitioned index"
	case "m":
		return "a materialized view"
	case "v":
		return "a view"
	case "S":
		return "a sequence"
	case "f":
		return "a foreign table"
	case "c":
		return "a composite type"
	case "t":
		return "a TOAST table"
	default:
		return fmt.Sprintf("a relation of kind %q", relkind)
	}
}

// describeIndexRelationKind names what the accepted statement operates on,
// for the same message.
func describeIndexRelationKind(kind statement.IndexRelationKind) string {
	if kind == statement.IndexRelationIndex {
		return "an index"
	}
	return "a table"
}

// regclassName renders the relation as the quoted text to_regclass parses,
// so a mixed-case or reserved-word name resolves as spelled.
func regclassName(rel statement.IndexRelation) string {
	if rel.Schema == "" {
		return pgx.Identifier{rel.Name}.Sanitize()
	}
	return pgx.Identifier{rel.Schema, rel.Name}.Sanitize()
}

// auditAcceptBlocking records the acknowledgement before anything executes:
// the operator chose to run a refused blocking statement under budgets. Like
// the force audit it is warn-level and unconditional, and the verdict's
// BlockingPassthrough field is its machine-readable twin on a commit.
func auditAcceptBlocking(audit *slog.Logger, st statement.Statement, table string,
	proof verdict.Refusal, budget executor.BlockingBudget) {
	audit.Warn("accepted blocking execution of refused statement",
		"table", table,
		"kind", st.Kind().String(),
		"reason", string(proof.Reason()),
		"class", string(proof.Class()),
		"lock_timeout", budget.LockTimeout,
		"statement_timeout", budget.StatementTimeout)
}
