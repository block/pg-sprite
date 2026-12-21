package schemadiff

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// sqlstateInvalidObjectDefinition is the server's answer to a partition
// bound that overlaps another partition's, or that is empty.
const sqlstateInvalidObjectDefinition = "42P17"

// sqlstateReadOnlySQLTransaction is the server's answer to a write, a
// temporary table included, on a hot standby or in a read-only session.
const sqlstateReadOnlySQLTransaction = "25006"

// ErrPartitionScratchUnavailable means the server refused the temporary
// copy of the parent that planning a desired partitions file builds its
// declared bounds on: the server accepts no writes (a hot standby, or
// default_transaction_read_only), or the role lacks TEMPORARY on the
// database or SELECT on the parent, which the copy's LIKE reads. Without
// the copy the plan cannot read the declared bounds as the server prints
// them or check them for overlap, so it fails before anything runs.
var ErrPartitionScratchUnavailable = errors.New("the partitions plan cannot create its temporary copy of the parent")

// partitionScratch is an empty copy of a live partitioned table in the
// session's temporary schema, under the parent's own name, inside a
// transaction its caller rolls back. Partitions created on it check bounds
// against each other exactly as the live parent would, and touch nothing
// any other session sees.
type partitionScratch struct {
	tx     pgx.Tx
	parent string
}

// newPartitionScratch creates the scratch copy of schema.parent, whose oid
// is parentOID: its columns (LIKE, which takes ACCESS SHARE on the live
// parent) and its partition key as the server prints it. The key is read
// with the catalog alone on the search_path, so a function or operator
// class outside it is printed schema-qualified and resolves to the same
// object on the copy.
func newPartitionScratch(ctx context.Context, tx pgx.Tx, schema, parent string, parentOID uint32) (partitionScratch, error) {
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath("pg_catalog")); err != nil {
		return partitionScratch{}, fmt.Errorf("set partitions scratch search_path: %w", err)
	}
	var key string
	if err := tx.QueryRow(ctx, `SELECT pg_catalog.pg_get_partkeydef($1)`, parentOID).Scan(&key); err != nil {
		return partitionScratch{}, fmt.Errorf("read the partition key of %s.%s: %w", schema, parent, err)
	}
	create := "CREATE TABLE " + pgx.Identifier{"pg_temp", parent}.Sanitize() +
		" (LIKE " + pgx.Identifier{schema, parent}.Sanitize() + ") PARTITION BY " + key
	if _, err := tx.Exec(ctx, create); err != nil {
		return partitionScratch{}, scratchCopyError(schema, parent, err)
	}
	return partitionScratch{tx: tx, parent: parent}, nil
}

// scratchCopyError separates the server refusing the scratch copy of
// schema.parent, which only the deployment can fix, from any other
// failure to create it.
func scratchCopyError(schema, parent string, err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case sqlstateReadOnlySQLTransaction:
			return fmt.Errorf("%w %s.%s: the server accepts no writes; plan the change against the primary: %w",
				ErrPartitionScratchUnavailable, schema, parent, err)
		case sqlstateInsufficientPrivilege:
			return fmt.Errorf("%w %s.%s: grant TEMPORARY on the database, and SELECT on %s.%s, to the role pg-sprite connects as: %w",
				ErrPartitionScratchUnavailable, schema, parent, schema, parent, err)
		}
	}
	return fmt.Errorf("create the scratch copy of %s.%s: %w", schema, parent, err)
}

// declaredBounds creates each declared partition alone on the empty scratch
// copy, reads back its bound as the server prints it, and removes it again,
// so declared bounds compare to live ones in the server's own form. A
// declared statement the server rejects is a *DesiredStatementError naming
// it.
func (s partitionScratch) declaredBounds(ctx context.Context, declared []statement.DesiredPartition) (map[string]string, error) {
	bounds := make(map[string]string, len(declared))
	for _, p := range declared {
		bound, err := s.declaredBound(ctx, p)
		if err != nil {
			return nil, err
		}
		bounds[p.Name] = bound
	}
	return bounds, nil
}

// declaredBound is one partition's turn of declaredBounds, in a savepoint
// that is always rolled back.
func (s partitionScratch) declaredBound(ctx context.Context, p statement.DesiredPartition) (string, error) {
	sp, err := s.tx.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin savepoint for partition %s: %w", p.Name, err)
	}
	if err := s.create(ctx, sp, p); err != nil {
		return "", err
	}
	const q = `
		SELECT pg_catalog.pg_get_expr(c.relpartbound, c.oid)
		FROM pg_catalog.pg_class c
		WHERE c.relnamespace OPERATOR(pg_catalog.=) pg_catalog.pg_my_temp_schema()
		  AND c.relname OPERATOR(pg_catalog.=) $1`
	var bound string
	if err := sp.QueryRow(ctx, q, p.Name).Scan(&bound); err != nil {
		return "", fmt.Errorf("read back the bound of partition %s: %w", p.Name, err)
	}
	if err := sp.Rollback(ctx); err != nil {
		return "", fmt.Errorf("roll back savepoint for partition %s: %w", p.Name, err)
	}
	return bound, nil
}

// create runs the declared CREATE TABLE ... PARTITION OF on the scratch
// copy, with its table and parent qualified by the temporary schema.
func (s partitionScratch) create(ctx context.Context, tx pgx.Tx, p statement.DesiredPartition) error {
	sql, err := statement.Qualify(p.Statement.SQL(), "pg_temp")
	if err != nil {
		return fmt.Errorf("qualify partition %s for the scratch copy: %w", p.Name, err)
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		if rejected := desiredStatementRejection(p.Statement.SQL(), err); rejected != nil {
			return rejected
		}
		return fmt.Errorf("create partition %s on the scratch copy: %w", p.Name, err)
	}
	return nil
}

// checkOverlap creates every live partition on the scratch copy with its
// live bound, then each partition the plan creates, in order, and refuses
// the first whose bound the server rejects with
// [CausePartitionBoundOverlap]. Each declared bound was accepted alone by
// declaredBounds, so a rejection here is an overlap with a live partition
// or an earlier one the plan creates. The caller has refused a DEFAULT
// partition, so none is copied.
//
// The scratch schema is flat, while live partitions may live in several
// schemas, so a live partition is copied under its own name only when no
// declared partition, the parent, or an earlier copy holds it, and under a
// free name otherwise (scratchNames); a refusal names each such stand-in.
func (s partitionScratch) checkOverlap(ctx context.Context, live []livePartition, missing []statement.DesiredPartition) error {
	names, standIns := scratchNames(s.parent, live, missing)
	for i, p := range live {
		create := "CREATE TABLE " + pgx.Identifier{"pg_temp", names[i]}.Sanitize() +
			" PARTITION OF " + pgx.Identifier{"pg_temp", s.parent}.Sanitize() + " " + p.bound
		if _, err := s.tx.Exec(ctx, create); err != nil {
			return fmt.Errorf("copy live partition %s.%s onto the scratch copy: %w", p.schema, p.name, err)
		}
	}
	for _, p := range missing {
		err := s.create(ctx, s.tx, p)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		if ok && pgErr.Code == sqlstateInvalidObjectDefinition {
			return unsupported(CausePartitionBoundOverlap,
				"%w: the bound of partition %s overlaps a partition the parent has or the plan creates first (%s%s); nothing was created",
				ErrUnsupportedChange, p.Name, pgErr.Message, standIns)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// scratchNames returns the name each live partition takes on the scratch
// copy, by index, and, when any takes a stand-in name, the text that says
// which live partition each stand-in is. A live partition keeps its own
// name when it is free; otherwise it takes its name with the first free
// numeric suffix, shortened to fit an identifier.
func scratchNames(parent string, live []livePartition, missing []statement.DesiredPartition) ([]string, string) {
	taken := map[string]bool{parent: true}
	for _, p := range missing {
		taken[p.Name] = true
	}
	names := make([]string, len(live))
	var standIns []string
	for i, p := range live {
		name := p.name
		for n := 1; taken[name]; n++ {
			suffix := fmt.Sprintf("_%d", n)
			name = truncateIdentifier(p.name, maxIdentifierBytes-len(suffix)) + suffix
		}
		taken[name] = true
		names[i] = name
		if name != p.name {
			standIns = append(standIns, fmt.Sprintf("%s is %s.%s", name, p.schema, p.name))
		}
	}
	if len(standIns) == 0 {
		return names, ""
	}
	return names, "; on the scratch copy " + strings.Join(standIns, ", ")
}

// truncateIdentifier shortens name to at most n bytes without splitting a
// UTF-8 character.
func truncateIdentifier(name string, n int) string {
	if len(name) <= n {
		return name
	}
	for n > 0 && !utf8.RuneStart(name[n]) {
		n--
	}
	return name[:n]
}
