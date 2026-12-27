package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The catalog reads of the partitioned index build. Every one runs on a session
// whose search_path is pg_catalog alone (catalogReadPath), so a definition the
// server prints names every schema its objects live in, and every relation and
// operator is pg_catalog-qualified (CO-9).

// partitionKeyColumn is one column of a partitioned table's partition key,
// with what the server matches a unique index's key element against: the
// key's collation and the equality operator of its operator class.
type partitionKeyColumn struct {
	// name is the column's name, empty for an expression.
	name string
	// collation is the key's collation, zero for a type without one.
	collation uint32
	// columnCollation is the column's own collation, which an index
	// element that names no collation takes.
	columnCollation uint32
	// equality is the equality operator of the key's operator class: its
	// btree equality for list and range partitioning, its hash equality
	// for hash partitioning.
	equality uint32
	// defaultEquality is the equality operator of the default btree
	// operator class defined for exactly the column's type (a domain's base
	// type), which an index element that names no operator class takes;
	// zero when no such class is defined, as for a type the server serves
	// through a binary-coercible or polymorphic class.
	defaultEquality uint32
	// collationName and opclassName name the key's collation and operator
	// class, schema-qualified, for the refusal.
	collationName, opclassName string
}

// partitionKeys returns each partitioned table's partition key, in key
// order, for the tables with the given OIDs.
func partitionKeys(ctx context.Context, q querier, oids []uint32) (map[uint32][]partitionKeyColumn, error) {
	rows, err := q.Query(ctx, partitionKeysSQL, oids)
	if err != nil {
		return nil, fmt.Errorf("read the partition keys of tables %v: %w", oids, err)
	}
	defer rows.Close()
	keys := map[uint32][]partitionKeyColumn{}
	for rows.Next() {
		var (
			oid                                   uint32
			name, collSchema, collName            *string
			opcSchema, opcName                    string
			columnCollation, equality, defaultEqu *uint32
			k                                     partitionKeyColumn
		)
		if err := rows.Scan(&oid, &name, &k.collation, &columnCollation, &collSchema, &collName,
			&opcSchema, &opcName, &equality, &defaultEqu); err != nil {
			return nil, fmt.Errorf("scan the partition keys of tables %v: %w", oids, err)
		}
		k.name, k.columnCollation = deref(name), deref(columnCollation)
		k.equality, k.defaultEquality = deref(equality), deref(defaultEqu)
		if collName != nil {
			k.collationName = qualifiedName(deref(collSchema), *collName)
		}
		k.opclassName = qualifiedName(opcSchema, opcName)
		keys[oid] = append(keys[oid], k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the partition keys of tables %v: %w", oids, err)
	}
	return keys, nil
}

// partitionKeysSQL reads every column of the partition keys of the tables in
// $1. The key's equality operator is the member of its operator class's
// family for the class's input type under the equality strategy of the
// partitioning: hash equality (1) for hash, btree equality (3) otherwise,
// the operator PostgreSQL's DefineIndex compares an index element's btree
// equality with. The column's default btree equality, the one an element
// that names no operator class compares with, is that of the default class
// GetDefaultOpClass picks for the column's base type: the one default class
// for exactly that type; else, among the default classes whose input type
// the base type reaches through an implicit binary-coercible cast, the one
// whose input type is the preferred type of the base type's category, as
// varchar reaches both bpchar's and text's and takes text's; else the only
// such class. It is NULL, and the element is left to the server, when none
// of those picks exactly one class, or when the base type is an array, an
// enum, a range, or a composite, which the server serves through a
// polymorphic default class.
const partitionKeysSQL = `SELECT pt.partrelid, a.attname::pg_catalog.text, k.collid, a.attcollation,
		        cn.nspname::pg_catalog.text, co.collname::pg_catalog.text,
		        ocn.nspname::pg_catalog.text, oc.opcname::pg_catalog.text,
		        eq.amopopr,
		        (SELECT CASE
		                  WHEN pg_catalog.count(*) FILTER (WHERE dc.opcintype OPERATOR(pg_catalog.=) bt.oid)
		                       OPERATOR(pg_catalog.=) 1
		                  THEN pg_catalog.min(d.amopopr) FILTER (WHERE dc.opcintype OPERATOR(pg_catalog.=) bt.oid)
		                  WHEN pg_catalog.count(*) FILTER (WHERE dc.opcintype OPERATOR(pg_catalog.=) bt.oid)
		                       OPERATOR(pg_catalog.<>) 0
		                    OR bt.typtype OPERATOR(pg_catalog.<>) 'b'
		                    OR bt.typcategory OPERATOR(pg_catalog.=) 'A'
		                  THEN NULL
		                  WHEN pg_catalog.count(*) FILTER (WHERE ct.typispreferred
		                         AND ct.typcategory OPERATOR(pg_catalog.=) bt.typcategory)
		                       OPERATOR(pg_catalog.=) 1
		                  THEN pg_catalog.min(d.amopopr) FILTER (WHERE ct.typispreferred
		                         AND ct.typcategory OPERATOR(pg_catalog.=) bt.typcategory)
		                  WHEN pg_catalog.count(*) FILTER (WHERE ct.typispreferred
		                         AND ct.typcategory OPERATOR(pg_catalog.=) bt.typcategory)
		                       OPERATOR(pg_catalog.=) 0
		                   AND pg_catalog.count(*) OPERATOR(pg_catalog.=) 1
		                  THEN pg_catalog.min(d.amopopr)
		                END
		           FROM pg_catalog.pg_opclass dc
		           JOIN pg_catalog.pg_type ct ON ct.oid OPERATOR(pg_catalog.=) dc.opcintype
		           JOIN pg_catalog.pg_am m ON m.oid OPERATOR(pg_catalog.=) dc.opcmethod
		           JOIN pg_catalog.pg_amop d
		             ON d.amopfamily OPERATOR(pg_catalog.=) dc.opcfamily
		            AND d.amoplefttype OPERATOR(pg_catalog.=) dc.opcintype
		            AND d.amoprighttype OPERATOR(pg_catalog.=) dc.opcintype
		            AND d.amopstrategy OPERATOR(pg_catalog.=) 3
		          WHERE m.amname OPERATOR(pg_catalog.=) 'btree'
		            AND dc.opcdefault
		            AND (dc.opcintype OPERATOR(pg_catalog.=) bt.oid
		                 OR EXISTS (SELECT
		                              FROM pg_catalog.pg_cast c
		                             WHERE c.castsource OPERATOR(pg_catalog.=) bt.oid
		                               AND c.casttarget OPERATOR(pg_catalog.=) dc.opcintype
		                               AND c.castmethod OPERATOR(pg_catalog.=) 'b'
		                               AND c.castcontext OPERATOR(pg_catalog.=) 'i')))
		   FROM pg_catalog.pg_partitioned_table pt
		  CROSS JOIN LATERAL ROWS FROM (
		          pg_catalog.unnest(pt.partattrs::pg_catalog.int2[]),
		          pg_catalog.unnest(pt.partcollation::pg_catalog.oid[]),
		          pg_catalog.unnest(pt.partclass::pg_catalog.oid[])
		        ) WITH ORDINALITY AS k(attnum, collid, classid, ord)
		   LEFT JOIN pg_catalog.pg_attribute a
		     ON a.attrelid OPERATOR(pg_catalog.=) pt.partrelid AND a.attnum OPERATOR(pg_catalog.=) k.attnum
		   LEFT JOIN pg_catalog.pg_type ty ON ty.oid OPERATOR(pg_catalog.=) a.atttypid
		   LEFT JOIN pg_catalog.pg_type bt
		     ON bt.oid OPERATOR(pg_catalog.=)
		        CASE WHEN ty.typtype OPERATOR(pg_catalog.=) 'd' THEN ty.typbasetype ELSE ty.oid END
		   LEFT JOIN pg_catalog.pg_collation co ON co.oid OPERATOR(pg_catalog.=) k.collid
		   LEFT JOIN pg_catalog.pg_namespace cn ON cn.oid OPERATOR(pg_catalog.=) co.collnamespace
		   JOIN pg_catalog.pg_opclass oc ON oc.oid OPERATOR(pg_catalog.=) k.classid
		   JOIN pg_catalog.pg_namespace ocn ON ocn.oid OPERATOR(pg_catalog.=) oc.opcnamespace
		   LEFT JOIN pg_catalog.pg_amop eq
		     ON eq.amopfamily OPERATOR(pg_catalog.=) oc.opcfamily
		    AND eq.amoplefttype OPERATOR(pg_catalog.=) oc.opcintype
		    AND eq.amoprighttype OPERATOR(pg_catalog.=) oc.opcintype
		    AND eq.amopstrategy OPERATOR(pg_catalog.=)
		        CASE WHEN pt.partstrat OPERATOR(pg_catalog.=) 'h' THEN 1 ELSE 3 END
		  WHERE pt.partrelid OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[])
		  ORDER BY pt.partrelid, k.ord`

// The collation and operator class an index element names resolve as the
// server resolves them when it creates the parent's index: a qualified name
// in its schema, an unqualified one in the first schema of the request's
// search_path that holds it, the catalog searched first. A name that resolves
// to nothing is zero, which the server refuses at the parent's own step.

// elementCollationSQL resolves collation $2 in the schemas $1, in order,
// preferring an entry for the database's encoding over one for any encoding
// within a schema, as the server's lookup does.
const elementCollationSQL = `SELECT c.oid
		   FROM pg_catalog.pg_collation c
		   JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.collnamespace
		  CROSS JOIN LATERAL pg_catalog.array_position($1::pg_catalog.text[], n.nspname::pg_catalog.text) AS p(pos)
		  WHERE c.collname OPERATOR(pg_catalog.=) $2::pg_catalog.name
		    AND p.pos IS NOT NULL
		    AND c.collencoding OPERATOR(pg_catalog.=) ANY (pg_catalog.array_append('{-1}'::pg_catalog.int4[],
		        pg_catalog.pg_char_to_encoding(pg_catalog.getdatabaseencoding())))
		  ORDER BY p.pos, c.collencoding DESC
		  LIMIT 1`

// elementOpclassEqualitySQL resolves btree operator class $2 in the schemas
// $1, in order, and returns the equality operator of its family for its
// input type.
const elementOpclassEqualitySQL = `SELECT eq.amopopr
		   FROM pg_catalog.pg_opclass oc
		   JOIN pg_catalog.pg_am m ON m.oid OPERATOR(pg_catalog.=) oc.opcmethod
		   JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) oc.opcnamespace
		  CROSS JOIN LATERAL pg_catalog.array_position($1::pg_catalog.text[], n.nspname::pg_catalog.text) AS p(pos)
		   LEFT JOIN pg_catalog.pg_amop eq
		     ON eq.amopfamily OPERATOR(pg_catalog.=) oc.opcfamily
		    AND eq.amoplefttype OPERATOR(pg_catalog.=) oc.opcintype
		    AND eq.amoprighttype OPERATOR(pg_catalog.=) oc.opcintype
		    AND eq.amopstrategy OPERATOR(pg_catalog.=) 3
		  WHERE m.amname OPERATOR(pg_catalog.=) 'btree'
		    AND oc.opcname OPERATOR(pg_catalog.=) $2::pg_catalog.name
		    AND p.pos IS NOT NULL
		  ORDER BY p.pos
		  LIMIT 1`

// resolveElementName runs one of the element resolution queries for name, as
// the index element spells it, and returns the OID it reads, or zero when the
// name resolves to nothing. requestSchema is the schema the request's
// search_path names first.
func resolveElementName(ctx context.Context, q querier, query, requestSchema string, name []string) (uint32, error) {
	var schemas []string
	switch len(name) {
	case 1:
		schemas = []string{"pg_catalog", requestSchema, "public"}
	case 2:
		schemas = []string{name[0]}
	default:
		return 0, nil
	}
	var oid *uint32
	err := q.QueryRow(ctx, query, schemas, name[len(name)-1]).Scan(&oid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("resolve %s: %w", strings.Join(name, "."), err)
	}
	return deref(oid), nil
}

// relationFacts is what one catalog read says about a relation found by name
// or by identity: its kind and, for an index, the facts every decision on it
// turns on. The index fields are zero for any other relation.
type relationFacts struct {
	oid     uint32
	schema  string
	name    string
	relkind string
	// isPartition is pg_class.relispartition: for an index, it is attached to
	// a partitioned index.
	isPartition  bool
	tableOID     uint32
	tableName    string
	tableRelkind string
	valid        bool
	unique       bool
	def          string
	quotedName   string
	quotedSchema string
	quotedTable  string
	// backsConstraint is whether a constraint names the relation as its
	// index (pg_constraint.conindid).
	backsConstraint bool
}

func (f relationFacts) isPartitionedIndex() bool { return f.relkind == "I" }

// relationFactColumns reads relationFacts from pg_class row c, its namespace n,
// and, for an index, its pg_index row i and table t (all left-joined, so a table
// or sequence comes back with NULL index facts). It must run on a session whose
// search_path is pg_catalog alone, which makes the definition fully qualified.
const relationFactColumns = `c.oid, n.nspname, c.relname, c.relkind::pg_catalog.text, c.relispartition,
		        i.indrelid, i.indisvalid, i.indisunique,
		        CASE WHEN c.relkind OPERATOR(pg_catalog.=) 'i' OR c.relkind OPERATOR(pg_catalog.=) 'I'
		             THEN pg_catalog.pg_get_indexdef(c.oid) END,
		        pg_catalog.quote_ident(c.relname), pg_catalog.quote_ident(n.nspname),
		        pg_catalog.quote_ident(t.relname), t.relkind::pg_catalog.text, t.relname,
		        EXISTS (SELECT 1 FROM pg_catalog.pg_constraint k WHERE k.conindid OPERATOR(pg_catalog.=) c.oid)`

const relationFactJoins = `FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		   LEFT JOIN pg_catalog.pg_index i ON i.indexrelid OPERATOR(pg_catalog.=) c.oid
		   LEFT JOIN pg_catalog.pg_class t ON t.oid OPERATOR(pg_catalog.=) i.indrelid`

func scanRelationFacts(row pgx.Row) (relationFacts, error) {
	var (
		f                              relationFacts
		tableOID                       *uint32
		valid, unique                  *bool
		def, quotedTable, tableRelkind *string
		tableName                      *string
	)
	err := row.Scan(&f.oid, &f.schema, &f.name, &f.relkind, &f.isPartition,
		&tableOID, &valid, &unique, &def,
		&f.quotedName, &f.quotedSchema, &quotedTable, &tableRelkind, &tableName, &f.backsConstraint)
	if err != nil {
		return relationFacts{}, err
	}
	f.tableOID, f.valid, f.unique = deref(tableOID), deref(valid), deref(unique)
	f.def, f.quotedTable = deref(def), deref(quotedTable)
	f.tableRelkind, f.tableName = deref(tableRelkind), deref(tableName)
	return f, nil
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

const relationByNameSQL = `SELECT ` + relationFactColumns + `
		   ` + relationFactJoins + `
		  WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2`

const relationByOIDSQL = `SELECT ` + relationFactColumns + `
		   ` + relationFactJoins + `
		  WHERE c.oid OPERATOR(pg_catalog.=) $1`

// relationByName reads the relation that owns a name in a schema; a name is
// unique among a schema's relations.
func relationByName(ctx context.Context, q querier, schema, name string) (relationFacts, bool, error) {
	f, err := scanRelationFacts(q.QueryRow(ctx, relationByNameSQL, schema, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return relationFacts{}, false, nil
	}
	if err != nil {
		return relationFacts{}, false, fmt.Errorf("read relation %s: %w", qualifiedName(schema, name), err)
	}
	return f, true, nil
}

// relationByOID reads a relation by identity.
func relationByOID(ctx context.Context, q querier, oid uint32) (relationFacts, bool, error) {
	f, err := scanRelationFacts(q.QueryRow(ctx, relationByOIDSQL, oid))
	if errors.Is(err, pgx.ErrNoRows) {
		return relationFacts{}, false, nil
	}
	if err != nil {
		return relationFacts{}, false, fmt.Errorf("read relation %d: %w", oid, err)
	}
	return f, true, nil
}

// reusableIndexesSQL selects, with the same columns as relationByNameSQL, the
// indexes on the table $1 that could stand in for the one the build would
// create: valid, ready, attached to no partitioned index, and backing no
// constraint. A constraint's index has duties beyond its key, and attaching it
// under a parent index that is not a constraint's would change what it is.
const reusableIndexesSQL = `SELECT ` + relationFactColumns + `
		   ` + relationFactJoins + `
		  WHERE i.indrelid OPERATOR(pg_catalog.=) $1
		    AND c.relkind OPERATOR(pg_catalog.=) 'i'
		    AND NOT c.relispartition
		    AND i.indisvalid AND i.indisready
		    AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint k
		                     WHERE k.conindid OPERATOR(pg_catalog.=) c.oid)
		  ORDER BY c.oid`

// reusableIndexes lists the indexes on a leaf partition that could stand in for
// the index the build would create. The caller compares each one's definition.
func reusableIndexes(ctx context.Context, q querier, tableOID uint32) ([]relationFacts, error) {
	rows, err := q.Query(ctx, reusableIndexesSQL, tableOID)
	if err != nil {
		return nil, fmt.Errorf("list indexes of table %d: %w", tableOID, err)
	}
	defer rows.Close()
	var found []relationFacts
	for rows.Next() {
		f, err := scanRelationFacts(rows)
		if err != nil {
			return nil, fmt.Errorf("scan indexes of table %d: %w", tableOID, err)
		}
		found = append(found, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list indexes of table %d: %w", tableOID, err)
	}
	return found, nil
}

const attachedIndexOfSQL = `SELECT i.indexrelid
		   FROM pg_catalog.pg_index i
		   JOIN pg_catalog.pg_inherits h ON h.inhrelid OPERATOR(pg_catalog.=) i.indexrelid
		  WHERE i.indrelid OPERATOR(pg_catalog.=) $1
		    AND h.inhparent OPERATOR(pg_catalog.=) $2`

// attachedIndexOf returns the index on the partition that is attached to the
// partitioned index parentIndexOID, if the partition has one.
func attachedIndexOf(ctx context.Context, q querier, partitionOID, parentIndexOID uint32) (uint32, bool, error) {
	var oid uint32
	err := q.QueryRow(ctx, attachedIndexOfSQL, partitionOID, parentIndexOID).Scan(&oid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read the index of partition %d attached to index %d: %w", partitionOID, parentIndexOID, err)
	}
	return oid, true, nil
}

// definitionKey is the part of an index's printed definition that two indexes
// must share for the server to accept one as a partition of the other:
// uniqueness and everything from the access method on. The name and the table
// are cut off by their exact printed form, not by searching for a keyword,
// which a quoted name could contain. A definition that does not begin with the
// form the server is known to print fails closed, so a server that changes the
// format stops the build instead of matching wrongly.
func (f relationFacts) definitionKey() (string, error) {
	prefix := "CREATE "
	if f.unique {
		prefix += "UNIQUE "
	}
	prefix += "INDEX " + f.quotedName + " ON "
	if f.tableRelkind == "p" {
		prefix += "ONLY "
	}
	prefix += f.quotedSchema + "." + f.quotedTable
	tail, ok := strings.CutPrefix(f.def, prefix)
	if !ok {
		return "", fmt.Errorf("%w: the definition of index %s.%s is not in the form the build reads: %q",
			ErrInvariantViolation, f.schema, f.name, f.def)
	}
	return fmt.Sprintf("unique=%t%s", f.unique, tail), nil
}

// describeRelation names what a relation is, for a refusal that says it is not
// the index the build needs.
func describeRelation(r relationFacts) string {
	switch r.relkind {
	case "r":
		return "a table"
	case "p":
		return "a partitioned table"
	case "i":
		return "an index on " + qualifiedName(r.schema, r.tableName)
	case "I":
		return "a partitioned index on " + qualifiedName(r.schema, r.tableName)
	case "S":
		return "a sequence"
	case "v":
		return "a view"
	case "m":
		return "a materialized view"
	case "f":
		return "a foreign table"
	default:
		return "a relation of kind " + r.relkind
	}
}
