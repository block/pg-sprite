package preflight

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TablespaceUse is whether the connected role may name a tablespace in a
// SET TABLESPACE, judged as PostgreSQL judges it before the statement
// changes anything (ATPrepSetTableSpace in tablecmds.c): the tablespace must
// exist, and the role must hold CREATE on it unless it is the database's
// default tablespace, which every role may use without the grant.
type TablespaceUse uint8

const (
	// TablespaceUnread means the fact was not read, as in an offline lint;
	// the server's own check at execution remains the backstop.
	TablespaceUnread TablespaceUse = iota
	// TablespaceUsable is a tablespace the role may name: the database's
	// default, or one it holds CREATE on.
	TablespaceUsable
	// TablespaceMissing is a name no tablespace on the server has, which
	// PostgreSQL refuses with SQLSTATE 42704.
	TablespaceMissing
	// TablespaceCreateDenied is a tablespace other than the database's
	// default that the role holds no CREATE on, which PostgreSQL refuses
	// with SQLSTATE 42501.
	TablespaceCreateDenied
)

// tablespaceUseSQL reads whether the tablespace named $1 is the current
// database's default and whether the connected role holds CREATE on it. No
// row means no tablespace has the name. has_tablespace_privilege checks the
// current user with its inherited roles, and a superuser holds every
// privilege, as PostgreSQL's own check does.
const tablespaceUseSQL = `SELECT t.oid OPERATOR(pg_catalog.=) d.dattablespace,
	pg_catalog.has_tablespace_privilege(t.oid, 'CREATE'::pg_catalog.text)
	FROM pg_catalog.pg_tablespace t
	CROSS JOIN pg_catalog.pg_database d
	WHERE t.spcname OPERATOR(pg_catalog.=) $1::pg_catalog.name
	  AND d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()`

// ReadTablespaceUse reads whether the connected role may name the
// tablespace name in a SET TABLESPACE.
func ReadTablespaceUse(ctx context.Context, pool *pgxpool.Pool, name string) (TablespaceUse, error) {
	var databaseDefault, mayCreate bool
	// INV: CO-9 — every relation, function, operator, and type is
	// pg_catalog-qualified.
	err := pool.QueryRow(ctx, tablespaceUseSQL, name).Scan(&databaseDefault, &mayCreate)
	if errors.Is(err, pgx.ErrNoRows) {
		return TablespaceMissing, nil
	}
	if err != nil {
		return TablespaceUnread, fmt.Errorf("read tablespace %s: %w", pgx.Identifier{name}.Sanitize(), err)
	}
	return judgeTablespaceUse(databaseDefault, mayCreate), nil
}

// judgeTablespaceUse decides an existing tablespace's use: PostgreSQL skips
// the CREATE check for the database's default tablespace.
func judgeTablespaceUse(databaseDefault, mayCreate bool) TablespaceUse {
	if databaseDefault {
		return TablespaceUsable
	}
	if mayCreate {
		return TablespaceUsable
	}
	return TablespaceCreateDenied
}
