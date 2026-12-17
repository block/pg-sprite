package migrate

import (
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// rowSecurityForeignKeyDetail is the detail of the refusal
// RowSecurityForeignKeyVerdict returns.
const rowSecurityForeignKeyDetail = "the file declares a foreign key, and this run refuses foreign keys. " +
	"A file with row security is refused whole when it declares one, even one the live table already has. " +
	"Remove the foreign key from the file; nothing was planned or executed"

// RowSecurityForeignKeyVerdict is the refusal of a desired file with row
// security, in a run asked to refuse foreign keys, when the file's table
// declares one. A plain table file refuses only the statements that add a
// key (diffplan.Request.RefuseForeignKeys); a file with row security is
// refused whole, before anything is planned, so it fails closed for a key
// the live table already has too. ok is false when the file declares no
// foreign key.
func RowSecurityForeignKeyVerdict(desired statement.DesiredWithRowSecurity) (v verdict.Verdict, ok bool) {
	definition := desired.TableDefinition()
	if !definition.HasForeignKeys() {
		return verdict.Verdict{}, false
	}
	create := definition.Statements()[0].SQL()
	return verdict.Verdict{Statement: create, Detail: rowSecurityForeignKeyDetail}.WithRefusal(plan.ForeignKeyRefusal()), true
}
