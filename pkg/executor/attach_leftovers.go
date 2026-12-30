package executor

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// The proof CHECKs an online attach that stopped leaves for a host that
// abandons it rather than reruns it. A stop keeps every CHECK the run added
// NOT VALID or validated, and each is enforced for new rows: the bound proof
// refuses rows outside the bound, and the NOT NULL helper refuses a NULL in
// every column it covers. A rerun uses them; a host that will not rerun the
// statement lists them here and drops them. The rest of what the run gave
// the table (the parent's indexes and keys, its foreign keys, its NOT NULL
// columns, an invalid index of a cancelled build, and the copies of the
// parent's CHECKs) is not listed: those carry no name the attach derives,
// so they cannot be told from the table's own.
//
// A CHECK is taken for the attach's only by the identity the flow derives
// its names from. The bound proof and the DEFAULT partition's proof are
// taken by their reserved name alone, derived from the expression this
// release renders for the statement's bound: the server prints that
// expression differently, so it is not compared, and a CHECK of another
// expression created under the reserved name is listed and dropped as the
// proof, as the flow itself would take it. When nothing holds the DEFAULT
// partition's reserved name, a CHECK under the name a release that deparsed
// every key expression derives is taken for it (attach_proof_deparsed.go).
// Any other CHECK on the table
// under the bound proof's reserved prefix is taken as a bound proof an
// earlier attach of the table left, as the flow drops it before it adds its
// own. A NOT NULL helper is taken by a
// name derived from the expression the server prints for it, so a CHECK of
// another expression under its name is not.

// AttachLeftoverKind is which CHECK an online attach left.
type AttachLeftoverKind string

const (
	// AttachLeftoverBoundProof is the attached table's CHECK that implies
	// the bound.
	AttachLeftoverBoundProof AttachLeftoverKind = "bound-proof"
	// AttachLeftoverDefaultProof is the DEFAULT partition's CHECK that
	// excludes the bound.
	AttachLeftoverDefaultProof AttachLeftoverKind = "default-proof"
	// AttachLeftoverNotNullHelper is the attached table's CHECK that its
	// NOT NULL columns hold no NULL.
	AttachLeftoverNotNullHelper AttachLeftoverKind = "not-null-helper"
)

// AttachLeftover is one CHECK an online attach added and left on a table.
type AttachLeftover struct {
	Kind AttachLeftoverKind `json:"kind"`
	// Schema and Table identify the table the CHECK is on: the table the
	// statement attaches, or the parent's DEFAULT partition.
	Schema string `json:"schema"`
	Table  string `json:"table"`
	// Constraint is the CHECK's name.
	Constraint string `json:"constraint"`
	// Validated is false for a CHECK still NOT VALID.
	Validated bool `json:"validated"`
}

// attachLeftover is a leftover with the proof that identifies it. stale,
// when set, is the name of a bound proof an earlier attach of the table
// left under another bound or another set of partitions, and proof is the
// bound proof the statement derives on the same table.
type attachLeftover struct {
	proof     attachProof
	stale     string
	validated bool
}

func (l attachLeftover) report() AttachLeftover {
	name := l.proof.name()
	if l.stale != "" {
		name = l.stale
	}
	return AttachLeftover{
		Kind:       attachLeftoverKind(l.proof.kind),
		Schema:     l.proof.schema,
		Table:      l.proof.table,
		Constraint: name,
		Validated:  l.validated,
	}
}

// drop drops the leftover: a proof the statement derives by the flow's own
// drop, a stale bound proof by the flow's drop of other bound proofs, taking
// only its name.
func (l attachLeftover) drop(ctx context.Context, pool *pgxpool.Pool, holderWait time.Duration) error {
	if l.stale == "" {
		return dropAttachProof(ctx, pool, l.proof, holderWait, nil)
	}
	_, err := dropOtherBoundProofs(ctx, pool, l.proof, holderWait, nil, func(name string) bool { return name == l.stale })
	return err
}

// attachLeftoverKind is the report's kind for a proof the flow derives a
// name for.
func attachLeftoverKind(k attachProofKind) AttachLeftoverKind {
	switch k {
	case attachProofDefault:
		return AttachLeftoverDefaultProof
	case attachProofNotNull:
		return AttachLeftoverNotNullHelper
	default:
		return AttachLeftoverBoundProof
	}
}

// AttachLeftovers lists the CHECKs an online attach of the statement added
// and left: the bound proof on the table it attaches, the proof on the
// parent's DEFAULT partition, and every NOT NULL helper on the table. The
// statement and pt are what AttachPartitionOnline takes; the bound proofs'
// names are derived from the statement's bound and, for a DEFAULT bound,
// from the parent's partitions as they are now. Every other bound proof on
// the table is listed too, by the reserved prefix: an earlier attach of the
// table under another bound, or before the partitions changed, left it, and
// the attach would drop it.
//
// It reads the catalog in brief read-only transactions, takes no lock, and
// changes nothing, so a run in progress on the parent may add or drop what
// it lists. A table to attach that is missing or neither a plain nor a
// partitioned table is
// refused with ErrAttachPartitionTable, and a constraint that holds the name
// of a bound proof and is not a CHECK with errAttachProofNameTaken
// (OutcomeCode attach-partition-proof-name-taken).
func AttachLeftovers(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string) ([]AttachLeftover, error) {
	_, attach, err := admitAttachPartition(sql, pt)
	if err != nil {
		return nil, err
	}
	left, err := readAttachLeftovers(ctx, pool, attach, AttemptSearchPath(pt.Schema(), nil))
	if err != nil {
		return nil, err
	}
	reports := make([]AttachLeftover, len(left))
	for i, l := range left {
		reports[i] = l.report()
	}
	return reports, nil
}

// DropAttachLeftovers drops the leftovers a host was shown by
// AttachLeftovers for the same statement, and returns those it dropped, in
// order, each once and as the fresh list reads it; on an error the result
// is still those dropped before it. It holds the parent's advisory table
// lock (LK-1), so a run on the parent is refused with a
// *dbconn.TableLockHeldError, and none starts while it drops; cfg is the
// connection target that lock's session dials.
// Under the lock it lists the leftovers again and drops each one asked for
// only when the fresh list still has it. One that is gone is skipped. One
// whose name a constraint now holds that the fresh list does not take for
// the attach's is refused with errAttachProofNameTaken
// (attach-partition-proof-name-taken) and left as it is, and nothing after
// it is dropped.
//
// Each drop is the flow's own (dropAttachProof): it waits outside the lock
// queue up to holderWait while a reader or writer holds the table, then, in
// one brief transaction under the pool's lock_timeout and
// statement_timeout, locks the table, proves it, decides again from the
// constraint under the name, and drops the CHECK.
func DropAttachLeftovers(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string,
	leftovers []AttachLeftover, holderWait time.Duration) ([]AttachLeftover, error) {
	if holderWait < 0 || holderWait > maxOverallBudget {
		return nil, fmt.Errorf("lock holder wait must be between 0 and %s, got %s", maxOverallBudget, holderWait)
	}
	_, attach, err := admitAttachPartition(sql, pt)
	if err != nil {
		return nil, err
	}
	var dropped []AttachLeftover
	err = runUnderParentLock(ctx, cfg, pool, pt.Schema(), pt.Table(), "dropping the online attach's leftovers", func(ctx context.Context) error {
		// INV: ST-7 — only a CHECK that a list read under the lock still
		// takes for the attach's is dropped, and the drop proves the table
		// and decides again under the table's lock.
		fresh, err := readAttachLeftovers(ctx, pool, attach, AttemptSearchPath(pt.Schema(), nil))
		if err != nil {
			return err
		}
		for _, want := range leftovers {
			l, found := findAttachLeftover(fresh, want)
			if !found {
				if err := requireAttachLeftoverGone(ctx, pool, want); err != nil {
					return err
				}
				continue
			}
			if slices.Contains(dropped, l.report()) {
				continue
			}
			if err := l.drop(ctx, pool, holderWait); err != nil {
				return err
			}
			dropped = append(dropped, l.report())
		}
		return nil
	})
	return dropped, err
}

// findAttachLeftover finds the leftover the host was shown in a fresh list,
// by its kind, table, and name; whether it is validated is read from the
// fresh list, not taken from the host's copy.
func findAttachLeftover(fresh []attachLeftover, want AttachLeftover) (attachLeftover, bool) {
	for _, l := range fresh {
		r := l.report()
		if r.Kind == want.Kind && r.Schema == want.Schema && r.Table == want.Table && r.Constraint == want.Constraint {
			return l, true
		}
	}
	return attachLeftover{}, false
}

// requireAttachLeftoverGone refuses a leftover the fresh list does not have
// when a constraint still holds its name: that constraint is not one the
// attach added, or not the one the host was shown.
func requireAttachLeftoverGone(ctx context.Context, pool *pgxpool.Pool, want AttachLeftover) error {
	var held bool
	err := briefTx{pool: pool}.read(ctx, "inspect constraint "+want.Constraint+" on "+qualifiedName(want.Schema, want.Table), func(ctx context.Context, q querier) error {
		return q.QueryRow(ctx, attachConstraintNamedSQL, want.Schema, want.Table, want.Constraint).Scan(&held)
	})
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("%w: %s on %s is not the %s the online attach of the statement added; it is left as it is",
			errAttachProofNameTaken, want.Constraint, qualifiedName(want.Schema, want.Table), want.Kind)
	}
	return nil
}

// attachConstraintNamedSQL reads whether a constraint holds a name on a
// table, by the table's name. Every relation and operator is
// pg_catalog-qualified (CO-9).
const attachConstraintNamedSQL = `SELECT EXISTS (
	  SELECT 1
	    FROM pg_catalog.pg_constraint k
	    JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) k.conrelid
	    JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	   WHERE n.nspname OPERATOR(pg_catalog.=) $1
	     AND c.relname OPERATOR(pg_catalog.=) $2
	     AND k.conname OPERATOR(pg_catalog.=) $3)`

// readAttachLeftovers resolves the statement's parent, table, and DEFAULT
// partition, derives the bound proofs as the flow does, and reads which of
// them, and which NOT NULL helpers, are on their tables.
func readAttachLeftovers(ctx context.Context, pool *pgxpool.Pool, attach statement.AttachPartition, searchPath []string) ([]attachLeftover, error) {
	tx := briefTx{pool: pool}
	r, err := resolveAttachLeftoverTables(ctx, tx, attach, searchPath)
	if err != nil {
		return nil, err
	}
	table, bound, deflt, err := deriveAttachBoundProofs(ctx, tx, r, attach.Bound)
	if err != nil {
		return nil, err
	}
	proofs := []attachProof{bound}
	if deflt.tableOID != 0 {
		proofs = append(proofs, deflt)
	}
	var left []attachLeftover
	err = tx.read(ctx, "list the attach's leftovers on "+table.qualified(), func(ctx context.Context, q querier) error {
		left = nil
		helpers, err := readAttachNotNullHelpers(ctx, q, table)
		if err != nil {
			return err
		}
		for _, p := range append(proofs, helpers...) {
			state, _, err := readAttachProof(ctx, q, p)
			if err != nil {
				return err
			}
			if state != attachProofAddNeeded {
				left = append(left, attachLeftover{proof: p, validated: state == attachProofDone})
			}
		}
		stale, err := readOtherBoundProofs(ctx, q, bound)
		if err != nil {
			return err
		}
		for _, s := range stale {
			left = append(left, attachLeftover{proof: bound, stale: s.name, validated: s.validated})
		}
		return nil
	})
	return left, err
}

// readAttachNotNullHelpers lists the table's CHECKs that wear the NOT NULL
// helper's prefix and whose name is the one the step derives from the
// expression the server prints for them.
func readAttachNotNullHelpers(ctx context.Context, q querier, table attachTable) ([]attachProof, error) {
	rows, err := q.Query(ctx, attachNotNullHelpersSQL, table.oid, attachProofNamePrefix+string(attachProofNotNull)+"_")
	if err != nil {
		return nil, fmt.Errorf("list the NOT NULL helpers on %s: %w", table.qualified(), err)
	}
	defer rows.Close()
	var helpers []attachProof
	for rows.Next() {
		var name, expr string
		if err := rows.Scan(&name, &expr); err != nil {
			return nil, fmt.Errorf("list the NOT NULL helpers on %s: %w", table.qualified(), err)
		}
		if helper := table.proof(attachProofNotNull, expr, ""); helper.name() == name {
			helpers = append(helpers, helper)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the NOT NULL helpers on %s: %w", table.qualified(), err)
	}
	return helpers, nil
}

// resolveAttachLeftoverTables resolves the parent, the table as the
// statement spells it under searchPath, and the parent's DEFAULT partition
// when it is a plain or partitioned table, the kinds the flow adds a proof
// to. Unlike the flow's resolve, it does not compare the table's columns with
// the parent's: a table changed since its run stopped still carries what
// the run left.
func resolveAttachLeftoverTables(ctx context.Context, tx briefTx, attach statement.AttachPartition, searchPath []string) (attachResolved, error) {
	var r attachResolved
	err := tx.run(ctx, "resolve the tables of the attach's leftovers", searchPath, false, func(ctx context.Context, tx pgx.Tx) error {
		parentOID, err := resolveAttachName(ctx, tx, attach.ParentSchema, attach.Parent)
		if err != nil {
			return err
		}
		parent, found, err := relationByOID(ctx, tx, parentOID)
		if err != nil {
			return err
		}
		if !found || parent.relkind != "p" {
			return fmt.Errorf("%w: %s", ErrNotPartitionedTable, qualifiedName(attach.ParentSchema, attach.Parent))
		}
		r.parentOID = parentOID
		spelled := qualifiedName(attach.Schema, attach.Name)
		tableOID, err := resolveAttachName(ctx, tx, attach.Schema, attach.Name)
		if err != nil {
			return err
		}
		if r.table, found, err = relationByOID(ctx, tx, tableOID); err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s does not exist", ErrAttachPartitionTable, spelled)
		}
		if r.table.relkind != "r" && r.table.relkind != "p" {
			return fmt.Errorf("%w: %s is of kind %q, and the online attach adds CHECKs only to a plain or partitioned table", ErrAttachPartitionTable, spelled, r.table.relkind)
		}
		var defaultOID uint32
		if err := tx.QueryRow(ctx, attachDefaultPartitionSQL, parentOID).Scan(&defaultOID); err != nil {
			return fmt.Errorf("read the DEFAULT partition of %s: %w", qualifiedName(parent.schema, parent.name), err)
		}
		if defaultOID == 0 {
			return nil
		}
		deflt, found, err := relationByOID(ctx, tx, defaultOID)
		if err != nil {
			return err
		}
		if found && (deflt.relkind == "r" || deflt.relkind == "p") {
			r.deflt = deflt
		}
		return nil
	})
	return r, err
}
