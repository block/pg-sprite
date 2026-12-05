package schemadiff

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrDesiredPartitionOf is returned for a desired file whose CREATE TABLE
// is PARTITION OF a parent. The scratch build would attach the scratch
// table to the live partitioned parent, which takes ACCESS EXCLUSIVE on the
// parent and blocks its reads and writes until the scratch transaction
// rolls back, so the file is refused before anything runs.
var ErrDesiredPartitionOf = errors.New("a desired CREATE TABLE ... PARTITION OF cannot be planned: building it would lock the live partitioned parent")

// ErrDesiredInherits is returned for a desired file whose CREATE TABLE
// INHERITS from a parent. Classic inheritance is not planned, and the
// scratch build would bind the parent to the live table of that name, lock
// it, and add an inheritance edge to it until the scratch transaction rolls
// back, so the file is refused before anything runs.
var ErrDesiredInherits = errors.New("a desired CREATE TABLE ... INHERITS cannot be planned: building it would lock the live parent and add an inheritance edge to it")

// ErrDesiredConstraintMerged is returned when the desired CREATE TABLE
// names a PRIMARY KEY, UNIQUE, or EXCLUDE constraint that repeats an
// earlier one exactly, so the server kept only one of them (see
// confirmIndexConstraintsBuilt). Two such constraints enforce the same
// rule; the remedy is to declare it once.
var ErrDesiredConstraintMerged = errors.New("a desired constraint repeats another one on the same columns, and one CREATE TABLE keeps only one of them; declare it once")

// IntrospectDesired materializes a desired-state schema on a scratch schema
// and introspects it into the canonical model: execute-and-introspect, the
// decided way the engine understands DDL semantics. The scratch schema is
// created inside a single transaction that is always rolled back — nothing
// the desired file defines ever persists, no CREATEDB privilege is needed,
// and server-version and extension parity with the live table hold by
// construction because it runs on the same database.
//
// schema is the target schema the desired table lives in. A table the
// desired foreign keys reference is read from it: the scratch schema holds an
// empty copy of each one, so no foreign key ever binds to a live table, and
// planning takes only the ACCESS SHARE lock a plain SELECT takes on it (see
// createReferencedStandIns).
//
// The file's unqualified names also resolve against the desired schema's
// extension schemas, which the model still prints qualified.
//
// A foreign key into another schema is refused with
// ErrForeignKeySchemaNotAllowed; IntrospectDesiredWith admits one into a
// schema the caller names.
func IntrospectDesired(ctx context.Context, db *pgxpool.Pool, schema string, desired statement.DesiredSchema) (Model, error) {
	return IntrospectDesiredWith(ctx, db, schema, desired, DesiredOptions{})
}

// DesiredOptions widens what IntrospectDesiredWith admits beyond
// IntrospectDesired's default.
type DesiredOptions struct {
	// ForeignKeySchemas names the schemas, other than the target, that a
	// desired foreign key may reference a table in. A caller lists the
	// schemas no one manages declaratively, such as one an extension or a
	// hosting platform owns, and leaves out every schema it manages: a
	// foreign key into a managed schema would tie this table's plan to a
	// table another plan may change. Empty admits none.
	ForeignKeySchemas []string
	// NewEnumTypes are the enum types the same change creates in the target
	// schema before this table's statements run. The scratch build creates
	// each one first, with its declared labels, so a column of a type the
	// change also creates binds to it, as it will when the change runs. A
	// caller lists only types the live schema does not hold: one listed
	// here shadows a live type of the same name. diffplan.Plan refuses such
	// a listing before it builds anything.
	NewEnumTypes []statement.DesiredEnumType
	// AlteredEnumTypes are enum types the target schema holds that the same
	// change adds labels to, each listing every label the type carries once
	// they are added (see EnumTypeAfter). PostgreSQL refuses a label in the
	// transaction that adds it, so the change commits the additions before
	// this table's statements run, and while it is planned the live type
	// still lacks them. The scratch build creates each listed type first,
	// with those labels, so a default, index predicate, or CHECK that names
	// an added label binds as it will when the change runs. A listed type
	// shadows the live one of the same name, as a NewEnumTypes entry would,
	// and is a different type from it: a foreign key to a live table's
	// column of the type, or a function, operator, or cast declared on the
	// live type, does not bind to it. A caller lists a type for a table that
	// names one of its new labels, and plans any other table without it.
	AlteredEnumTypes []statement.DesiredEnumType
	// NewTables are the tables the same change creates in the target
	// schema, each parsed from its own desired file. A table the desired
	// foreign keys reference, directly or through another listed table, is
	// built on the scratch schema from its file before this table's
	// statements run, in foreign key order, so a key to a table the change
	// also creates binds to it, as it will when the change runs. An entry
	// for the desired table itself is skipped, so a caller can pass the
	// same list for every file it plans. A cycle among the tables reached
	// fails with a *statement.ForeignKeyCycleError. A caller lists only
	// tables the live schema does not hold; diffplan.Plan refuses a listed
	// table that it reaches and that already exists.
	NewTables []statement.DesiredSchema
}

// ErrForeignKeySchemaNotAllowed is returned when a desired foreign key
// references a table in another schema than the target that the caller did
// not name in DesiredOptions.ForeignKeySchemas, or names the target schema
// itself, which a desired file leaves unqualified.
var ErrForeignKeySchemaNotAllowed = errors.New("a foreign key references a table in a schema this plan may not reach")

// IntrospectDesiredWith is IntrospectDesired with the options opts. A table
// a foreign key references in another schema is copied into a stand-in
// schema of its own, so the key binds that copy and never the live table,
// and the model prints the reference under the referenced schema's name, as
// the live table's definition does.
func IntrospectDesiredWith(ctx context.Context, db *pgxpool.Pool, schema string, desired statement.DesiredSchema, opts DesiredOptions) (Model, error) {
	refs, err := desiredReferences(schema, desired, opts)
	if err != nil {
		return Model{}, err
	}
	return introspectDesiredStatements(ctx, db, desired.Table(), desired.Statements(), refs, desired.ExtensionSchemas())
}

// desiredReferences gathers what the scratch build of desired needs before
// its statements run: the live tables its foreign keys, and those of the new
// tables it reaches, reference in schema and in the other schemas opts lets
// them reach, and the new tables and enum types the change creates.
func desiredReferences(schema string, desired statement.DesiredSchema, opts DesiredOptions) (referencedFrom, error) {
	newTables, err := statement.ReferencedNewTables(desired, opts.NewTables)
	if err != nil {
		return referencedFrom{}, fmt.Errorf("order the new tables %q references: %w", desired.Table(), err)
	}
	refs := referencedFrom{schema: schema, enumTypes: slices.Concat(opts.NewEnumTypes, opts.AlteredEnumTypes), newTables: newTables}
	built := map[string]bool{}
	for _, nt := range newTables {
		built[nt.Table()] = true
	}
	// The stand-ins serve every table the scratch build creates: a new
	// table that references a live table binds to its copy, as the desired
	// table does.
	liveSeen := map[string]bool{}
	foreignSeen := map[statement.TableName]bool{}
	for _, ds := range append(slices.Clone(newTables), desired) {
		foreign := ds.ForeignReferencedTables()
		if err := refuseUnreachableForeignSchemas(ds.Table(), schema, foreign, opts.ForeignKeySchemas); err != nil {
			return referencedFrom{}, err
		}
		for _, ref := range foreign {
			if !foreignSeen[ref] {
				foreignSeen[ref] = true
				refs.foreign = append(refs.foreign, ref)
			}
		}
		for _, table := range ds.ReferencedTables() {
			if built[table] || liveSeen[table] {
				continue
			}
			liveSeen[table] = true
			refs.tables = append(refs.tables, table)
		}
	}
	return refs, nil
}

// refuseUnreachableForeignSchemas fails with ErrForeignKeySchemaNotAllowed
// unless every table in foreign is in a schema allowed lists. The target
// schema is refused even when listed: a desired file names its own schema's
// tables unqualified. So is a schema on the search_path the target is
// introspected under, such as public behind another target: the live
// definition prints a reference there unqualified, as if it were in the
// target, so the two sides could not be told apart.
func refuseUnreachableForeignSchemas(table, target string, foreign []statement.TableName, allowed []string) error {
	for _, ref := range foreign {
		switch {
		case ref.Schema == target:
			return fmt.Errorf("%w: foreign key on %q qualifies %s.%s with the table's own schema; leave it unqualified",
				ErrForeignKeySchemaNotAllowed, table, ref.Schema, ref.Name)
		case slices.Contains(searchPathFor(target), ref.Schema):
			return fmt.Errorf("%w: foreign key on %q references %s.%s, and schema %q is on the path the table is read under",
				ErrForeignKeySchemaNotAllowed, table, ref.Schema, ref.Name, ref.Schema)
		case !slices.Contains(allowed, ref.Schema):
			return fmt.Errorf("%w: foreign key on %q references %s.%s, and schema %q is not one this plan may reach (list it in ForeignKeySchemas, or pass --foreign-key-schema)",
				ErrForeignKeySchemaNotAllowed, table, ref.Schema, ref.Name, ref.Schema)
		}
	}
	return nil
}

// referencedFrom names the live tables the scratch schema copies before the
// desired statements run, the schema they are read from, and the enum types
// the change creates or adds labels to. The zero value copies and creates
// nothing.
type referencedFrom struct {
	schema string
	tables []string
	// foreign are the tables in other schemas, each copied into a stand-in
	// schema created for its schema.
	foreign []statement.TableName
	// enumTypes are the enum types the change creates or adds labels to,
	// each created on the scratch schema, with the labels it carries once
	// the change has run, before the desired statements run.
	enumTypes []statement.DesiredEnumType
	// newTables are the tables the change creates that the desired table
	// references, in foreign key order, each built on the scratch schema
	// from its own statements after the enum types and before the desired
	// statements run.
	newTables []statement.DesiredSchema
}

func introspectDesiredStatements(ctx context.Context, db *pgxpool.Pool, table string, statements []statement.Statement, refs referencedFrom, extensions []string) (Model, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return Model{}, fmt.Errorf("begin scratch transaction: %w", err)
	}
	return introspectDesiredTransaction(ctx, tx, table, statements, refs, extensions)
}

// introspectDesiredTransaction owns tx, which may be a savepoint. Every exit
// rolls it back, leaving its parent's live target and settings untouched.
func introspectDesiredTransaction(ctx context.Context, tx pgx.Tx, table string, statements []statement.Statement, refs referencedFrom, extensions []string) (Model, error) {
	// The scratch transaction is never committed: rollback is the cleanup
	// path for success and failure alike, so the redundant-closer exception
	// does not apply — this rollback is load-bearing and its error is
	// surfaced on the success path below.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()

	if err := refuseLiveParent(statements); err != nil {
		return Model{}, err
	}
	for _, nt := range refs.newTables {
		if err := refuseLiveParent(nt.Statements()); err != nil {
			return Model{}, fmt.Errorf("new table %s that %s references: %w", nt.Table(), table, err)
		}
	}

	scratch, err := scratchSchemaName()
	if err != nil {
		return Model{}, err
	}

	// CREATE SCHEMA needs CREATE on the database, and the desired
	// statements need USAGE on the target schema to reach its types and
	// sequences. A role without either gets a *preflight.PrivilegeError
	// naming the grant, not an error that names none.
	if err := preflight.CheckPlanPrivileges(ctx, tx, refs.schema); err != nil {
		return Model{}, err
	}
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{scratch}.Sanitize()); err != nil {
		return Model{}, fmt.Errorf("create scratch schema: %w", err)
	}
	// Unqualified desired statements must land on the scratch schema, while
	// the target schema's own types and functions, and extension types
	// installed in public, stay resolvable by the names the live table's
	// definitions print with. The path is built by dbconn so it upholds
	// CO-9 like the session's.
	//
	// The statements run with the extension schemas appended, so the file's
	// unqualified names can resolve there. The model is introspected under
	// path alone, so an object found in an extension schema prints
	// qualified, exactly as the live table's definition does, and the two
	// compare equal. A plan for a table that does not exist yet runs the
	// file's own unqualified statements instead, so the create path runs
	// them under the same extension schemas and the plan's fingerprint
	// covers them.
	path := scratchSearchPath(scratch, refs.schema)
	runPath := dbconn.WithExtensionSchemas(path, extensions)
	if err := setScratchSearchPath(ctx, tx, runPath); err != nil {
		return Model{}, err
	}
	if err := createReferencedStandIns(ctx, tx, scratch, refs.schema, refs.tables); err != nil {
		return Model{}, err
	}
	standIns, err := createForeignStandIns(ctx, tx, refs.foreign)
	if err != nil {
		return Model{}, err
	}
	if err := createNewEnumTypes(ctx, tx, scratch, refs.enumTypes); err != nil {
		return Model{}, err
	}
	// Each new table the desired table references is built from its own
	// statements, under the path its file runs under, in the order the
	// change creates them, so a foreign key binds to the table it will
	// reference when the change runs.
	for _, nt := range refs.newTables {
		ntPath := dbconn.WithExtensionSchemas(path, nt.ExtensionSchemas())
		if err := setScratchSearchPath(ctx, tx, ntPath); err != nil {
			return Model{}, err
		}
		if err := replayDesiredStatements(ctx, tx, scratch, nt.Statements(), standIns); err != nil {
			return Model{}, fmt.Errorf("build new table %s that %s references: %w", nt.Table(), table, err)
		}
	}
	// The desired file runs under its own path, never under the path the
	// last new table's file was built under.
	if err := setScratchSearchPath(ctx, tx, runPath); err != nil {
		return Model{}, err
	}
	if err := replayDesiredStatements(ctx, tx, scratch, statements, standIns); err != nil {
		return Model{}, err
	}
	if err := confirmForeignKeysBindScratch(ctx, tx, append([]string{scratch}, standIns.schemas()...), table); err != nil {
		return Model{}, err
	}
	if err := ConfirmExtensionMembers(ctx, tx, scratch, table, extensions); err != nil {
		return Model{}, err
	}
	m, err := introspectOnPath(ctx, tx, scratch, table, path, true)
	if err != nil {
		return Model{}, fmt.Errorf("introspect desired state: %w", err)
	}
	declareNotValid(&m)
	if err := confirmIndexConstraintsBuilt(ctx, tx, runPath, statements, m); err != nil {
		return Model{}, err
	}
	if err := markGeneratedCheckNames(statements, &m); err != nil {
		return Model{}, err
	}
	if m, err = settleDesired(ctx, tx, scratch, refs.schema, table, path, m); err != nil {
		return Model{}, err
	}
	if err := standIns.restoreReferences(ctx, tx, &m); err != nil {
		return Model{}, err
	}
	if err := tx.Rollback(ctx); err != nil {
		return Model{}, fmt.Errorf("roll back scratch schema: %w", err)
	}
	return m, nil
}

// setScratchSearchPath sets the scratch build's search_path for the rest of
// the transaction.
func setScratchSearchPath(ctx context.Context, tx pgx.Tx, path []string) error {
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(path...)); err != nil {
		return fmt.Errorf("set scratch search_path: %w", err)
	}
	return nil
}

// replayDesiredStatements runs one desired file's statements on the scratch
// schema. Statements arrive in execution order — the CREATE TABLE first —
// so an index never replays before the table it targets exists. From the
// first policy statement on, the path is the scratch schema alone, so the
// caller sets the path again before it replays another file.
func replayDesiredStatements(ctx context.Context, tx pgx.Tx, scratch string, statements []statement.Statement, standIns foreignStandIns) error {
	policyPath := false
	for _, st := range statements {
		if st.Kind() == statement.KindProvisioning && !policyPath {
			// Helpers and types in policy expressions must be qualified. Do not
			// accidentally bind an unqualified helper in public instead of the
			// target schema. The target itself remains scratch-relative.
			if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(scratch)); err != nil {
				return fmt.Errorf("set policy scratch search_path: %w", err)
			}
			policyPath = true
		}
		sql, err := standIns.retarget(st)
		if err != nil {
			return err
		}
		// A constraint the file declares NOT VALID is added apart, so the
		// scratch table carries it unvalidated as the file declares it.
		built, err := statement.DeferNotValidConstraints(sql)
		if err != nil {
			return fmt.Errorf("defer NOT VALID constraints of desired statement: %w", err)
		}
		for _, sql := range built {
			if _, err := tx.Exec(ctx, sql); err != nil {
				if rejected := desiredStatementRejection(st.SQL(), err); rejected != nil {
					return rejected
				}
				return fmt.Errorf("execute desired statement on scratch schema: %w", err)
			}
		}
	}
	return nil
}

// confirmIndexConstraintsBuilt proves the scratch table holds every PRIMARY
// KEY, UNIQUE, and EXCLUDE constraint the desired CREATE TABLE declares. The
// server builds one CREATE TABLE's index constraints by dropping any that
// repeats an earlier one exactly (same columns, INCLUDE list, predicate,
// operators, and deferrability), keeping the primary key over the others,
// and raises no error. When the earlier constraint is unnamed it takes the
// dropped one's name, so a missing name does not catch every merge, and the
// count of constraints built is compared as well. Diffing the model anyway
// would plan the dropped constraint's live copy away, and a table created
// from the file would lack it, so the build fails instead.
//
// A LIKE clause that includes indexes adds the constraints its source table
// holds to the count, and they are never merged with the declared ones.
// path is the search_path the CREATE TABLE ran under, so each source
// resolves to the table it copied from.
func confirmIndexConstraintsBuilt(ctx context.Context, tx pgx.Tx, path []string, statements []statement.Statement, m Model) error {
	built := constraintsByName(m.Constraints)
	for _, st := range statements {
		if st.Kind() != statement.KindCreateTable {
			continue
		}
		declared, err := statement.IndexConstraints(st.SQL())
		if err != nil {
			return fmt.Errorf("read the index constraints of desired table %q: %w", m.Table, err)
		}
		for _, name := range declared.Names {
			if _, ok := built[name]; name != "" && !ok {
				return fmt.Errorf("%w: table %q, constraint %q", ErrDesiredConstraintMerged, m.Table, name)
			}
		}
		copied, err := countCopiedIndexConstraints(ctx, tx, path, declared.IndexesCopiedFrom)
		if err != nil {
			return fmt.Errorf("count the constraints desired table %q copies through LIKE: %w", m.Table, err)
		}
		n := countIndexConstraints(m.Constraints)
		if n == len(declared.Names)+copied {
			continue
		}
		if copied == 0 {
			return fmt.Errorf("%w: table %q declares %d primary key, unique, and exclusion constraints, and building it kept %d",
				ErrDesiredConstraintMerged, m.Table, len(declared.Names), n)
		}
		return fmt.Errorf("%w: table %q declares %d primary key, unique, and exclusion constraints and copies %d through LIKE, and building it kept %d",
			ErrDesiredConstraintMerged, m.Table, len(declared.Names), copied, n)
	}
	return nil
}

// countCopiedIndexConstraints counts the PRIMARY KEY, UNIQUE, and EXCLUDE
// constraints the tables in sources hold, resolving each name on path.
func countCopiedIndexConstraints(ctx context.Context, tx pgx.Tx, path []string, sources []statement.QualifiedName) (int, error) {
	if len(sources) == 0 {
		return 0, nil
	}
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(path...)); err != nil {
		return 0, fmt.Errorf("set the search_path the desired table was built under: %w", err)
	}
	total := 0
	for _, src := range sources {
		name := pgx.Identifier{src.Name}
		if src.Schema != "" {
			name = pgx.Identifier{src.Schema, src.Name}
		}
		var n int
		// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
		err := tx.QueryRow(ctx, `
			SELECT pg_catalog.count(*)::pg_catalog.int4
			FROM pg_catalog.pg_constraint
			WHERE conrelid OPERATOR(pg_catalog.=) $1::pg_catalog.text::pg_catalog.regclass
			  AND contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u', 'x']::pg_catalog."char"[])`, name.Sanitize()).Scan(&n)
		if err != nil {
			return 0, fmt.Errorf("count the constraints of %s: %w", src, err)
		}
		total += n
	}
	return total, nil
}

// countIndexConstraints counts the PRIMARY KEY, UNIQUE, and EXCLUDE
// constraints among cons.
func countIndexConstraints(cons []Constraint) int {
	n := 0
	for _, con := range cons {
		if con.Primary || strings.HasPrefix(con.Def, "UNIQUE ") || strings.HasPrefix(con.Def, "EXCLUDE ") {
			n++
		}
	}
	return n
}

// refuseLiveParent refuses a desired CREATE TABLE that names a parent,
// PARTITION OF or INHERITS, before the scratch build runs it: the parent
// would resolve to a live table (see ErrDesiredPartitionOf and
// ErrDesiredInherits).
func refuseLiveParent(statements []statement.Statement) error {
	for _, st := range statements {
		if st.Kind() != statement.KindCreateTable {
			continue
		}
		ops, err := statement.ParseOps(st.SQL())
		if err != nil {
			return fmt.Errorf("parse desired CREATE TABLE: %w", err)
		}
		for _, op := range ops {
			if op.PartitionOf {
				return fmt.Errorf("desired table %q: %w", st.Table(), ErrDesiredPartitionOf)
			}
			if op.Inherits {
				return fmt.Errorf("desired table %q: %w", st.Table(), ErrDesiredInherits)
			}
		}
	}
	return nil
}

// scratchSearchPath is the search_path a scratch build runs and is
// introspected under: the scratch schema first, so every unqualified object
// the desired file creates lands there, then the path the live table is
// introspected under. A type or function the target schema defines then
// resolves from the file by its bare name, as it does for the live table,
// and both sides print it unqualified, so the two models compare equal. An
// empty target leaves only public behind the scratch schema.
func scratchSearchPath(scratch, target string) []string {
	if target == "" {
		return []string{scratch, "public"}
	}
	return append([]string{scratch}, searchPathFor(target)...)
}

// ScratchSchemaPrefix starts the name of every schema the scratch build
// creates while it plans a desired file; a random suffix follows it. Code on
// the target that guards DDL, such as an event trigger, sees the scratch
// build's CREATE SCHEMA and the DDL inside it, and can exempt both by this
// prefix. The prefix names the scratch build's objects but does not
// authenticate them: any role that can create a schema can pick a name with
// it. A guard that exempts by prefix also scopes the exemption, for example
// to the role pg-sprite connects as. The prefix avoids "pg_", which
// PostgreSQL reserves for system schemas.
const ScratchSchemaPrefix = "pgsprite_scratch_"

// scratchSchemaName returns a collision-resistant scratch schema name. The
// name only has to be unique among concurrent scratch transactions on the
// same database; the schema itself never outlives its transaction.
func scratchSchemaName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate scratch schema name: %w", err)
	}
	return ScratchSchemaPrefix + hex.EncodeToString(b[:]), nil
}

// createNewEnumTypes creates on the scratch schema each enum type the change
// creates or adds labels to, with the labels it carries once the change has
// run, so the desired statements bind a column of that type, and any label
// they name, exactly as they will once the change has run. The
// scratch schema is first on the path, so an unqualified name resolves there,
// and the model prints it unqualified, as a live type in the target does.
func createNewEnumTypes(ctx context.Context, tx pgx.Tx, scratch string, types []statement.DesiredEnumType) error {
	for _, desired := range types {
		changes, err := CreateEnumType(scratch, desired)
		if err != nil {
			return err
		}
		for _, c := range changes {
			if _, err := tx.Exec(ctx, c.SQL); err != nil {
				return fmt.Errorf("create enum type %q on the scratch schema: %w", desired.Name(), err)
			}
		}
	}
	return nil
}

// declareNotValid records each constraint the scratch table left NOT VALID
// as one the file declares NOT VALID, with its validated definition. The
// diff compares definitions without the suffix, so a live copy matches it
// validated or not.
func declareNotValid(m *Model) {
	for i, con := range m.Constraints {
		if !con.NotValid {
			continue
		}
		m.Constraints[i].Def = strings.TrimSuffix(con.Def, notValidSuffix)
		m.Constraints[i].NotValid = false
		m.Constraints[i].DeclaredNotValid = true
	}
}
