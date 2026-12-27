package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// onlineAttach runs an ALTER TABLE ... ATTACH PARTITION, FOR VALUES or
// DEFAULT, as the online attach and ends in one verdict. The router marks the statement
// rewrite-required, because the submitted form scans the new table and the
// DEFAULT partition and builds the parent's indexes under ACCESS EXCLUSIVE,
// and the planner cannot construct the proofs that avoid that from the
// statement alone; the online attach builds them from the live catalog
// while writes go on, then runs the statement as a catalog-only change. It
// runs only when the caller did not force the submitted form, which keeps
// its one meaning: the blocking ATTACH as written.
//
// Long work on a large table is the attach's purpose, so it is not size
// guarded. The connected role needs the index-build tier on the parent and
// on the table it attaches, since the attach builds the parent's indexes on
// the new table, which only a member of its owner may change.
//
// The attach's upfront refusals (onlineAttachRunRefusal) are refusals with
// nothing added: each is decided before the attach gives the table
// anything. Every other stop is a failed verdict: what the earlier steps
// gave the table stays, and running the same statement again resumes.
func onlineAttach(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	pt, err := preflight.CheckTable(ctx, pool, st.Schema(), st.Table(), preflight.NoSizeLimit)
	if err != nil {
		return verdict.Verdict{}, err
	}
	priv, err := preflight.CheckPrivileges(ctx, pool, st.Schema(), st.Table(),
		preflight.Requirement{Tier: preflight.TierIndexBuild})
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return privilegeVerdict(st, privErr, false), nil
	}
	if err != nil {
		return verdict.Verdict{}, err
	}
	logger.Debug("privilege preflight passed", "role", priv.Role(), "owner", priv.Owner(), "tier", preflight.TierIndexBuild.String())
	v, refused, err := attachedTablePrivilegeRefusal(ctx, pool, st, logger)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if refused {
		return v, nil
	}
	if err := checkPartitionedIndexConnection(ctx, pool, opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	logger.Debug("routing an ATTACH PARTITION to the online attach", "table", qualified(st))
	acceptWindow := opts.AcceptDefaultWriteWindow != ""
	if acceptWindow {
		auditAcceptDefaultWriteWindow(opts.audit(), st)
	}
	start := time.Now()
	rep, err := executor.AttachPartitionOnlineAsStep(ctx, opts.Connection, pool, pt, st.SQL(), executor.AttachPartitionOptions{
		Attach:                   opts.Budget.Brief,
		Validate:                 opts.Budget.Validate,
		Index:                    opts.Budget.Concurrent,
		HolderWait:               opts.retry().HolderWait,
		AcceptDefaultWriteWindow: acceptWindow,
	}, opts.runStep(step))
	elapsed := time.Since(start)
	if err != nil {
		if errors.Is(err, executor.ErrAttachPartitionDefaultWindow) {
			v := defaultWindowRefusalVerdict(st, err)
			logger.Debug("online attach refused", "reason", string(v.Reason), "class", string(v.Class), "elapsed", elapsed)
			return v, nil
		}
		if r, refused := onlineAttachRunRefusal(err, rep.Steps); refused {
			v := admissionRefusalVerdict(st, err, r, false)
			logger.Debug("online attach refused", "reason", string(v.Reason), "class", string(v.Class), "elapsed", elapsed)
			return v, nil
		}
		v := onlineAttachFailureVerdict(st, rep, err)
		logger.Debug("online attach failed", "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("run schema change on %s: %w", qualified(st), err)
	}
	logger.Debug("online attach committed", "table", qualified(st), "partition", rep.Table,
		"attached", rep.Attached, "steps", len(rep.Steps), "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:     verdict.OutcomeExecuted,
		Statement:   st.SQL(),
		Table:       qualified(st),
		Detail:      onlineAttachDetail(rep),
		AttachScans: attachScans(rep),
	}, nil
}

// attachScans is the verdict's account of the scans of the ATTACH the run
// ran, nil when it found the table attached and ran none.
func attachScans(rep executor.AttachPartitionReport) *verdict.AttachScans {
	if !rep.Attached {
		return nil
	}
	return &verdict.AttachScans{Table: string(rep.TableScan), DefaultPartition: string(rep.DefaultScan)}
}

// attachTransactionDetail says what the ATTACH's brief transaction read:
// nothing, or the tables it may have scanned because PostgreSQL did not
// confirm it took their proof CHECK as implying the bound. A scan reported
// not skipped is unconfirmed, not proven (executor.AttachScanNotSkipped).
func attachTransactionDetail(rep executor.AttachPartitionReport) string {
	var scanned []string
	if rep.TableScan == executor.AttachScanNotSkipped {
		scanned = append(scanned, fmt.Sprintf("%s.%s", rep.Schema, rep.Table))
	}
	if rep.DefaultScan == executor.AttachScanNotSkipped {
		scanned = append(scanned, "the DEFAULT partition")
	}
	if len(scanned) == 0 {
		return "in one brief transaction that scanned and built nothing"
	}
	return fmt.Sprintf("in one brief transaction that built nothing but may have scanned %s under ACCESS EXCLUSIVE, "+
		"because PostgreSQL did not confirm it took the proof CHECK as implying the bound", strings.Join(scanned, " and "))
}

// attachedTablePrivilegeRefusal refuses the online attach when the connected
// role lacks the index-build tier on the table the ATTACH names: PostgreSQL
// lets only a member of that table's owner add the attach's proof CHECK,
// build the parent's indexes on it, and attach it, and an index build needs
// CREATE on the table's schema too. Without this check the run would stop
// at its first step on the server's permission error. An unqualified table
// name is resolved as the attach resolves it, on the parent's schema and
// then public, so the check reads the table the attach will change. A table
// that does not resolve, or is not a table, is left to the attach, which
// refuses it as the table it cannot take. The check reads the catalog
// before the attach takes its locks: an owner or grant that changes in
// between ends the run on the server's permission error, a failed verdict.
func attachedTablePrivilegeRefusal(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, logger *slog.Logger) (verdict.Verdict, bool, error) {
	attach, ok, err := statement.AttachedPartition(st.SQL())
	if err != nil {
		return verdict.Verdict{}, false, fmt.Errorf("parse the attach on %s: %w", qualified(st), err)
	}
	if !ok {
		return verdict.Verdict{}, false, fmt.Errorf("%w: the online attach was handed %q, which is not an ATTACH PARTITION",
			executor.ErrInvariantViolation, st.SQL())
	}
	schema, found, err := attachedTableSchema(ctx, pool, st.Schema(), attach)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	if !found {
		logger.Debug("table to attach does not resolve; the attach refuses it", "table", attachedTableName(attach))
		return verdict.Verdict{}, false, nil
	}
	_, err = preflight.CheckPrivileges(ctx, pool, schema, attach.Name,
		preflight.Requirement{Tier: preflight.TierIndexBuild})
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		v := privilegeVerdict(st, privErr, false)
		v.Detail = fmt.Sprintf("on the table to attach, %s: %s", attachedTableName(attach), v.Detail)
		return v, true, nil
	}
	if errors.Is(err, preflight.ErrTableNotFound) {
		logger.Debug("table to attach does not resolve; the attach refuses it", "schema", schema, "table", attach.Name)
		return verdict.Verdict{}, false, nil
	}
	if errors.Is(err, preflight.ErrNotTable) {
		logger.Debug("table to attach is not a table; the attach refuses it", "schema", schema, "table", attach.Name)
		return verdict.Verdict{}, false, nil
	}
	if err != nil {
		return verdict.Verdict{}, false, fmt.Errorf("verify access to the table %s attaches: %w", qualified(st), err)
	}
	logger.Debug("privilege preflight passed on the table to attach", "schema", schema, "table", attach.Name,
		"tier", preflight.TierIndexBuild.String())
	return verdict.Verdict{}, false, nil
}

// attachedTableSchema returns the schema of the table the ATTACH names: the
// schema it spells, or, for an unqualified name, the schema the name
// resolves to under the search_path the attach resolves it under, the
// parent's schema then public. found is false when an unqualified name
// resolves to nothing there.
func attachedTableSchema(ctx context.Context, pool *pgxpool.Pool, parentSchema string, attach statement.AttachPartition) (string, bool, error) {
	if attach.Schema != "" {
		return attach.Schema, true, nil
	}
	name := pgx.Identifier{attach.Name}.Sanitize()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", false, fmt.Errorf("begin the read of the table to attach %s: %w", name, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(executor.AttemptSearchPath(parentSchema, nil)...)); err != nil {
		return "", false, fmt.Errorf("set the search_path to resolve the table to attach %s: %w", name, err)
	}
	// INV: CO-9 — pg_catalog-qualified, so only to_regclass reads the
	// scoped search_path, exactly as the attach's own resolution does.
	const q = `
		SELECT n.nspname
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE c.oid OPERATOR(pg_catalog.=) pg_catalog.to_regclass($1)`
	var schema string
	err = tx.QueryRow(ctx, q, name).Scan(&schema)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve the table to attach %s: %w", name, err)
	}
	return schema, true, nil
}

// attachedTableName is the table an ATTACH names, as the statement spells it.
func attachedTableName(attach statement.AttachPartition) string {
	if attach.Schema == "" {
		return attach.Name
	}
	return attach.Schema + "." + attach.Name
}

// onlineAttachRefusal classifies the online attach's upfront refusals, each
// decided under its lock before it gives the table anything (a proof an
// earlier run left on the DEFAULT partition may be dropped): the shape, the
// table to attach, a bound the attach cannot prove, and a parent unique
// index or key a partitioned table to attach cannot be given, which
// admissionRefusal classifies as by design. A DEFAULT
// partition's window the operator did not accept is refused apart
// (defaultWindowRefusalVerdict). A table that is missing, not a plain
// table, or does not match the parent's columns is environmental, since the
// statement runs once the table changes. An unprovable bound is a shape the
// route does not take yet: a capability boundary. ok is false for every
// other stop.
func onlineAttachRefusal(err error) (verdict.Refusal, bool) {
	if r, ok := admissionRefusal(err); ok {
		return r, true
	}
	switch executor.OutcomeCode(err) {
	case executor.CodeAttachPartitionTable:
		return verdict.Environmental(verdict.ReasonUnsupportedStatement), true
	case executor.CodeAttachPartitionBoundUnprovable:
		return verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), true
	default:
		return verdict.Refusal{}, false
	}
}

// onlineAttachRunRefusal is onlineAttachRefusal for the online attach's run,
// given the steps it recorded, and for its dry run, which records none. It
// also refuses a parent index or key the attach cannot give the table, such
// as an EXCLUDE constraint or a DEFERRABLE key, when the attach refused it
// before any step gave the table anything: a capability boundary, since the
// route does not build these yet. So is a column the parent declares NOT
// NULL that the route cannot set NOT NULL without a scan, a nullable column
// of a composite type, refused the same way. A column whose not-null
// constraint is NOT VALID (PostgreSQL 18) is environmental: the statement
// runs once an operator validates it. The index and constraint steps refuse
// the same again for a parent index or NOT NULL added since, after earlier
// steps gave the table their work, and that stop stays a failed verdict.
func onlineAttachRunRefusal(err error, steps []executor.AttachPartitionStep) (verdict.Refusal, bool) {
	if r, ok := onlineAttachRefusal(err); ok {
		return r, true
	}
	if len(steps) > 0 {
		return verdict.Refusal{}, false
	}
	switch executor.OutcomeCode(err) {
	case executor.CodeAttachPartitionIndexUnsupported, executor.CodeAttachPartitionColumnRowType:
		return verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), true
	case executor.CodeAttachPartitionNotNullNotValid:
		return verdict.Environmental(verdict.ReasonUnsupportedStatement), true
	default:
		return verdict.Refusal{}, false
	}
}

// onlineAttachDetail says what a finished attach did, in one sentence.
func onlineAttachDetail(rep executor.AttachPartitionReport) string {
	partition := fmt.Sprintf("%s.%s", rep.Schema, rep.Table)
	if !rep.Attached {
		return fmt.Sprintf("%s was already a partition %s; pg-sprite dropped any proof CHECK an earlier run left and changed nothing else", partition, rep.Bound)
	}
	return fmt.Sprintf("pg-sprite gave %s what the partitioned parent requires while writes continued (a validated CHECK proving the bound, "+
		"the parent's CHECKs and NOT NULLs, indexes built concurrently, and validated foreign keys: %d steps), then attached it %s %s",
		partition, len(rep.Steps), rep.Bound, attachTransactionDetail(rep))
}

// onlineAttachFailureVerdict is the failed verdict for an online attach
// that stopped. The attach never rolls back what its earlier steps gave the
// table, and takes the DEFAULT partition's proof off again unless the table
// is attached, so the detail claims neither that nothing changed nor what
// remains: it says how to find out, and that running the same statement
// again resumes. A table lock the session cannot confirm is the exception:
// the lock was never taken and nothing was given to the table.
//
// A table to attach that is itself partitioned gets a parent's index from the
// partitioned index build, and a stop of that build carries its typed account
// of the ON ONLY indexes it removed and left: the verdict then carries the
// same fields as the build's own verdict, partitioned_index_cancel after a
// stop by the caller or from outside and partitioned_index_lock_lost after a
// lost lock, and the detail names the same indexes from the same error. rep
// names the table to attach, once the attach resolved it.
func onlineAttachFailureVerdict(st statement.Statement, rep executor.AttachPartitionReport, err error) verdict.Verdict {
	v := verdict.Verdict{
		Outcome:   verdict.OutcomeFailed,
		Code:      string(executor.OutcomeCode(err)),
		Statement: st.SQL(),
		Table:     qualified(st),
	}
	table := pgx.Identifier{rep.Schema, rep.Table}.Sanitize()
	if lost, ok := errors.AsType[*executor.PartitionedIndexLockLostError](err); ok {
		v.PartitionedIndexLockLost = partitionedIndexLockLostField(lost)
		v.Detail = onlineAttachLockLostDetail(v.Table, table, lost)
		return v
	}
	if cancelled, ok := partitionedIndexCancel(err); ok {
		v.PartitionedIndexCancel = partitionedIndexCancelField(cancelled)
		v.Detail = onlineAttachCancelDetail(table, cancelled)
		return v
	}
	if _, commitUnknown := errors.AsType[*executor.CommitOutcomeUnknownError](err); commitUnknown {
		v.Detail = fmt.Sprintf("outcome unknown: a COMMIT did not return success, so whether the attach committed cannot be established from the client; "+
			"inspect the partitions of %s, then run the same statement again, which finds the table attached or attaches it", v.Table)
		return v
	}
	if errors.Is(err, dbconn.ErrSessionStartHidden) {
		v.Detail = sessionStartHiddenDetail("online attach")
		return v
	}
	if executor.Code(v.Code).Permanent() {
		v.Detail = fmt.Sprintf("the online attach stopped on a cause that a rerun does not clear (%s); what earlier steps gave the table stays, "+
			"so fix the cause the error names, then run the same statement again to resume", v.Code)
		return v
	}
	v.Detail = "the online attach stopped before it attached the table; what earlier steps gave the table stays, " +
		"so run the same statement again to resume from it"
	return v
}

// onlineAttachCancelDetail says what an online attach stopped in the
// partitioned index build on table, the table to attach, removed and left:
// the same clauses as the build's own detail, from the same error.
func onlineAttachCancelDetail(table string, cancelled *executor.PartitionedIndexCancelError) string {
	parts := []string{fmt.Sprintf("the caller stopped the online attach while it built the parent's index on %s, which is partitioned, before it attached the table", table)}
	if cancelled.Cause == nil {
		parts = []string{fmt.Sprintf("a partition's build was cancelled from outside pg-sprite, which stopped the online attach while it built the parent's index on %s, "+
			"which is partitioned, before it attached the table", table)}
	}
	parts = append(parts, partitionedIndexCancelParts(table, cancelled)...)
	parts = append(parts, fmt.Sprintf("what earlier steps gave %s, and the partition indexes built before the stop, stay; run the same statement again to resume from them", table))
	return strings.Join(parts, "; ")
}

// onlineAttachLockLostDetail says what an online attach whose table lock on
// parent was lost, while it built the parent's index on table, left: it
// dropped nothing, and each index is named with the statement that removes
// it, from the same error as the verdict's field.
func onlineAttachLockLostDetail(parent, table string, lost *executor.PartitionedIndexLockLostError) string {
	parts := []string{fmt.Sprintf("the table lock of %s was lost while the online attach built the parent's index on %s, so the attach stopped and dropped nothing", parent, table)}
	parts = append(parts, partitionedIndexLockLostParts(lost)...)
	parts = append(parts, fmt.Sprintf("inspect the indexes of %s and its partitions and find what took the lock session, then run the same statement again to resume, or remove the indexes named", table))
	return strings.Join(parts, "; ")
}
