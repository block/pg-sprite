package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// A partition key of a domain type compares by its base type's operators,
// and the server's partition constraint holds the bound's values as
// constants of the domain. A CHECK that casts a value to the domain holds a
// domain coercion instead, which the server's implication proof does not
// read as a constant, so the attach would scan. The proofs cast the values
// to the domain's base type, which the server folds to a constant the proof
// compares as it compares the domain's.

// keyDomainBaseSQL follows a domain down through any domains it is
// declared over, each row of chain a domain's base type and typmod, and
// returns the base type that is not a domain, as format_type prints it with
// the typmod of the domain directly over it (a domain's own column carries
// none), and whether that type is composite. The chain ends because the
// catalog cannot declare a domain over itself. Every relation and operator
// is pg_catalog-qualified (CO-9); it runs under catalogReadPath, so
// format_type names the schema of a type outside pg_catalog.
const keyDomainBaseSQL = `WITH RECURSIVE chain AS (
		  SELECT d.typbasetype AS base, d.typtypmod AS typmod
		    FROM pg_catalog.pg_type d
		   WHERE d.oid OPERATOR(pg_catalog.=) $1
		     AND d.typtype OPERATOR(pg_catalog.=) 'd'
		  UNION ALL
		  SELECT d.typbasetype, d.typtypmod
		    FROM chain
		    JOIN pg_catalog.pg_type d ON d.oid OPERATOR(pg_catalog.=) chain.base
		   WHERE d.typtype OPERATOR(pg_catalog.=) 'd')
		SELECT pg_catalog.format_type(b.oid, chain.typmod),
		       b.typtype OPERATOR(pg_catalog.=) 'c'
		  FROM chain
		  JOIN pg_catalog.pg_type b ON b.oid OPERATOR(pg_catalog.=) chain.base
		 WHERE b.typtype OPERATOR(pg_catalog.<>) 'd'`

// keyDomainBase is the type at the bottom of a key's domain chain.
type keyDomainBase struct {
	typeSQL   string
	composite bool
}

// readKeyDomainBase reads the base type of the domain with the given OID.
func readKeyDomainBase(ctx context.Context, q querier, domainOID uint32) (keyDomainBase, error) {
	var base keyDomainBase
	err := q.QueryRow(ctx, keyDomainBaseSQL, domainOID).Scan(&base.typeSQL, &base.composite)
	if errors.Is(err, pgx.ErrNoRows) {
		return keyDomainBase{}, fmt.Errorf("%w: domain %d has no base type in the catalog", ErrInvariantViolation, domainOID)
	}
	if err != nil {
		return keyDomainBase{}, fmt.Errorf("read the base type of domain %d: %w", domainOID, err)
	}
	return base, nil
}
