package preflight

import (
	"context"
	"errors"
	"fmt"
)

// ErrSourceStands is returned when a relation still bears the OID a stopped
// run's checkpoint row records as its source: the source was renamed or
// moved, not dropped, whatever now stands under its name.
var ErrSourceStands = errors.New("the run's recorded source relation still exists")

// DroppedSource proves that no relation bears the OID a stopped live
// copy-and-swap run's checkpoint row records as its source: the table the
// run was started on was dropped, and a table under its name since is
// another. DROP TABLE takes the table out of every publication, so the
// run's publication publishes no table; the proof is what lets the drop of
// the run's slot take that publication as the route's. It records the
// database the absence was checked in and the schema and table names the
// run was started under, from which the run's slot and publication name
// derives (CopySwapDecodingName), and the source OID found absent. It is
// minted only by CheckSourceDropped.
//
// The proof is time-of-check: its consumer mints it under the table's lock,
// and the slot's drop judges the publication again when it drops it.
type DroppedSource struct {
	database, schema, table string
	sourceOID               uint32
}

// Database returns the catalog-resolved database the absence was checked
// in.
func (d DroppedSource) Database() string { return d.database }

// Schema returns the schema the run's source was in.
func (d DroppedSource) Schema() string { return d.schema }

// Table returns the name the run's source bore.
func (d DroppedSource) Table() string { return d.table }

// SourceOID returns the OID no relation bears any more.
func (d DroppedSource) SourceOID() uint32 { return d.sourceOID }

// DecodingName returns the name of the replication slot and publication
// the run created, derived from the database, schema, and table names
// alone (see CopySwapDecodingName).
func (d DroppedSource) DecodingName() string {
	return CopySwapDecodingName(d.database, d.schema, d.table)
}

// CheckSourceDropped verifies that no relation of any kind bears
// sourceOID, the source a stopped run on schema.table recorded, in the
// connected database. A relation that bears it is ErrSourceStands. The
// schema, the table, and a nonzero OID must all be named: an OID of zero
// names no relation, so its absence proves nothing. pg_class is visible
// regardless of privileges, so a missing grant cannot masquerade as
// absence. db is a pool or the transaction that acts on the proof.
func CheckSourceDropped(ctx context.Context, db rowQuerier, schema, table string, sourceOID uint32) (DroppedSource, error) {
	if schema == "" || table == "" {
		return DroppedSource{}, fmt.Errorf("check that the source of %s is dropped: the schema and the table must both be named", qualifiedName(schema, table))
	}
	if sourceOID == 0 {
		return DroppedSource{}, fmt.Errorf("check that the source of %s is dropped: an OID of zero names no relation", qualifiedName(schema, table))
	}
	// INV: CO-9 — every function, operator, and relation is
	// pg_catalog-qualified, so a planted overload on the session's
	// search_path cannot report a standing relation as dropped.
	const q = `
		SELECT pg_catalog.current_database()::pg_catalog.text,
		       EXISTS (
		           SELECT 1
		           FROM pg_catalog.pg_class c
		           WHERE c.oid OPERATOR(pg_catalog.=) $1
		       )`
	var database string
	var stands bool
	if err := db.QueryRow(ctx, q, sourceOID).Scan(&database, &stands); err != nil {
		return DroppedSource{}, fmt.Errorf("check that the source of %s is dropped: %w", qualifiedName(schema, table), err)
	}
	if stands {
		return DroppedSource{}, fmt.Errorf("%w: relation %d, the recorded source of %s", ErrSourceStands, sourceOID, qualifiedName(schema, table))
	}
	return DroppedSource{database: database, schema: schema, table: table, sourceOID: sourceOID}, nil
}
