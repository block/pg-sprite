package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// discardLeftoverSQL reports, for the schema and table names given and
// the slot and publication name they derive, whether a relation bears the
// table's shadow name and whether a slot of this database or a
// publication bears the derived name: what a stopped run on a table since
// dropped can leave besides its checkpoint row. Every catalog name is
// qualified (CO-9).
const discardLeftoverSQL = `
SELECT EXISTS (
	       SELECT 1
	       FROM pg_catalog.pg_class c
	       JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	       WHERE n.nspname OPERATOR(pg_catalog.=) $1
	         AND c.relname OPERATOR(pg_catalog.=) $2),
       EXISTS (
	       SELECT 1
	       FROM pg_catalog.pg_replication_slots s
	       WHERE s.slot_name OPERATOR(pg_catalog.=) $3
	         AND s.database OPERATOR(pg_catalog.=) pg_catalog.current_database()),
       EXISTS (
	       SELECT 1
	       FROM pg_catalog.pg_publication p
	       WHERE p.pubname OPERATOR(pg_catalog.=) $3)`

// resolveDiscardTarget finds the table the discard names, as
// resolveDiscardTable does, and reports whether it exists. When no split
// of the name bears a table, the split under which a stopped run left
// something — a checkpoint row, a relation under the shadow's name, or a
// slot or publication of the derived name — is the table the discard
// names, gone since. With nothing left under any split the name is
// refused as no table, as resolveDiscardTable refuses it: nothing says a
// run was ever there, so a mistyped name is not read as nothing to
// discard. These reads only choose the proof; the discard reads again
// under the table's lock.
func resolveDiscardTarget(ctx context.Context, pool *pgxpool.Pool, store *checkpoint.Store, flat string) (schema, table string, exists bool, err error) {
	schema, table, err = resolveDiscardTable(ctx, pool, flat)
	if !errors.Is(err, preflight.ErrTableNotFound) {
		return schema, table, err == nil, err
	}
	noTable := err
	var database string
	if err := pool.QueryRow(ctx, `SELECT pg_catalog.current_database()::pg_catalog.text`).Scan(&database); err != nil {
		return "", "", false, fmt.Errorf("read the database of %s: %w", flat, err)
	}
	var found [][2]string
	for i := range len(flat) {
		if flat[i] != '.' {
			continue
		}
		s, t := flat[:i], flat[i+1:]
		left, err := leftoversUnder(ctx, pool, store, database, s, t)
		if err != nil {
			return "", "", false, err
		}
		if left {
			found = append(found, [2]string{s, t})
		}
	}
	switch len(found) {
	case 0:
		return "", "", false, noTable
	case 1:
		return found[0][0], found[0][1], false, nil
	default:
		return "", "", false, fmt.Errorf("%s: %w; nothing was discarded", flat, errDiscardTableAmbiguous)
	}
}

// leftoversUnder reports whether a run on schema.table left anything a
// discard of the table, gone, would find.
func leftoversUnder(ctx context.Context, pool *pgxpool.Pool, store *checkpoint.Store, database, schema, table string) (bool, error) {
	_, err := store.Inspect(ctx, schema, table)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, checkpoint.ErrNotFound), errors.Is(err, checkpoint.ErrTableMissing):
	default:
		return false, fmt.Errorf("read checkpoint row for %s.%s: %w", schema, table, err)
	}
	name := preflight.CopySwapDecodingName(database, schema, table)
	var shadow, slot, publication bool
	if err := pool.QueryRow(ctx, discardLeftoverSQL, schema, schemachange.ShadowName(schema, table), name).Scan(&shadow, &slot, &publication); err != nil {
		return false, fmt.Errorf("look for leftovers of %s.%s: %w", schema, table, err)
	}
	return shadow || slot || publication, nil
}

// proveGoneTable proves the table gone for the discard, with the role's
// replication access when it has it, as proveDiscardShape does: a role
// without it can still discard an offline run, and the discard refuses a
// slot drop under a proof without it before dropping anything.
func proveGoneTable(ctx context.Context, pool *pgxpool.Pool, schema, table string) (discardProof, error) {
	gone, err := preflight.CheckTableGone(ctx, pool, schema, table, true)
	var replicationErr error
	if _, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		replicationErr = err
		gone, err = preflight.CheckTableGone(ctx, pool, schema, table, false)
	}
	if err != nil {
		return discardProof{}, err
	}
	return discardProof{
		decodingName:   gone.DecodingName(),
		replicationErr: replicationErr,
		discard: func(ctx context.Context, runner *schemachange.Runner, pool *pgxpool.Pool) (schemachange.Discarded, error) {
			return runner.DiscardGone(ctx, pool, gone)
		},
	}, nil
}
