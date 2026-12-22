// Package diffplan is the declarative front door as a library: a parsed
// desired-state schema in, the routed convergence plan out. The CLI's diff
// command and orchestrators embedding pg-sprite share this one pipeline, so
// a stored report means the same thing no matter which caller produced it.
//
// Callers own the boundary concerns: parse the desired file through
// [statement.ParseDesired] (refusals surface at the caller) and build the
// connection through [dbconn.NewPool]. Plan never writes the live table,
// but it is not read-only either — desired state is realized by
// execute-and-introspect on a rolled-back scratch schema, so the
// connection requirements on [Plan] apply.
//
// Before a v1 module tag the Go API carries no compatibility promise: the
// JSON [plan.Report] is the stability boundary, the Go API follows at v1
// (see docs/architecture.md).
package diffplan

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// Request names the inputs to [Plan]. Zero-value fields are invalid: the
// schema must be set, and the desired state must come from
// [statement.ParseDesired] — the zero DesiredSchema is refused.
type Request struct {
	// Schema is the target schema the desired table lives in.
	Schema string
	// Desired is the parsed desired-state schema for the table.
	Desired statement.DesiredSchema
	// ForeignKeySchemas names the schemas, other than Schema, that a
	// desired foreign key may reference a table in (see
	// schemadiff.DesiredOptions). Empty refuses every such reference with
	// schemadiff.ErrForeignKeySchemaNotAllowed.
	ForeignKeySchemas []string
	// RefuseForeignKeys refuses every statement that adds a foreign key
	// (plan.RefuseForeignKeyAdds) with reason foreign-key-refused, for a
	// project that keeps foreign keys out of its schema. A key the live
	// table already has is left alone. Off, foreign keys plan as usual.
	RefuseForeignKeys bool
	// NewEnumTypes are the enum types the same change creates in Schema
	// before this table's statements run, so a column of a type the change
	// also creates plans against it; see schemadiff.DesiredOptions.NewEnumTypes.
	// Plan refuses a listed name that Schema already holds, as a type or a
	// table's row type, since planning against the listed type would hide
	// the live one. It is for a caller that plans several files of one
	// change together: pg-sprite's own diff and migrate take one file at a
	// time, and an enum type file runs before the table file that uses it.
	NewEnumTypes []statement.DesiredEnumType
	// AlteredEnumTypes are enum types Schema holds that the same change adds
	// labels to, each as its desired file declares it, so a default, index
	// predicate, or CHECK that names an added label plans against the type
	// as the change leaves it; see schemadiff.DesiredOptions.AlteredEnumTypes.
	// The change must commit each type's label additions, the statements
	// PlanEnumType plans for it, before Desired's own statements run:
	// PostgreSQL refuses a label in the transaction that adds it. Plan
	// refuses a listed type Schema itself does not hold as an enum type,
	// even one a desired file reaches in public through the search path,
	// a type listed twice across both lists, and a type whose file the live
	// type cannot converge onto. A listed type is a different
	// type from the live one while the table is planned, so a table bound to
	// the live type through a foreign key or a function fails against it:
	// plan a table against the live type first, and list the type only when
	// that plan fails. Plan refuses such a table with
	// AlteredEnumTypeUnboundError, so a caller can tell it from a file the
	// server rejects as written. Like NewEnumTypes, it is for a caller that
	// plans several files of one change together.
	AlteredEnumTypes []statement.DesiredEnumType
	// NewTables are the tables the same change creates in Schema, each
	// parsed from its own desired file, so a foreign key to a table the
	// change also creates plans against it; see
	// schemadiff.DesiredOptions.NewTables. The change must create the
	// tables Plan reaches from Desired before Desired's own statements run,
	// in the order statement.ReferencedNewTables gives. Plan refuses a
	// table it reaches that Schema already holds, since planning against
	// the listed file would hide the live table, and a foreign key cycle
	// among them. Like NewEnumTypes, it is for a caller that plans several
	// files of one change together.
	NewTables []statement.DesiredSchema
	// AssumeTablesHoldRows plans every live table as one that holds rows,
	// without reading it. It is for a schema loaded only to be planned
	// against, such as the scratch database of a diff between two schema
	// directories, whose tables are empty while the database the plan
	// describes holds rows. An added NOT NULL column that PostgreSQL would
	// leave NULL in an existing row is then refused with
	// not-null-without-default, as it is on a table with rows, instead of
	// planned because the stand-in table is empty.
	AssumeTablesHoldRows bool
}

// Plan derives the ordered, classified, and routed convergence plan for the
// desired schema against the live database: introspect the live table,
// derive the changes (the full qualified desired schema when the table does
// not exist yet), classify each change with live-column facts, route the
// set, attach the diff's advisories (the invalid indexes it observed and
// declined to drop), and stamp the report with the server version and
// fingerprint.
//
// Plan needs more than a read-only connection: desired state is realized by
// executing the desired DDL in a scratch schema inside a transaction that
// is always rolled back, so the pool must connect read-write (not a hot
// standby) as a role with CREATE privilege on the target database. The live
// table is introspected only — never written. Plan does not close the pool;
// one pool serves any number of calls.
func Plan(ctx context.Context, pool *pgxpool.Pool, req Request) (plan.Report, error) {
	if req.Schema == "" {
		return plan.Report{}, errors.New("plan desired schema: schema name is required")
	}
	ds := req.Desired
	if ds.Table() == "" {
		return plan.Report{}, errors.New("plan desired schema: desired state names no table")
	}
	for _, enumType := range req.NewEnumTypes {
		if _, err := preflight.CheckTypeAbsent(ctx, pool, req.Schema, enumType.Name()); err != nil {
			return plan.Report{}, fmt.Errorf("plan desired schema: new enum type %s cannot be created: %w", enumType.Name(), err)
		}
	}
	if err := refuseRepeatedEnumTypes(req.NewEnumTypes, req.AlteredEnumTypes); err != nil {
		return plan.Report{}, err
	}
	altered, err := enumTypesAfter(ctx, pool, req.Schema, req.AlteredEnumTypes)
	if err != nil {
		return plan.Report{}, err
	}
	// enumTypes are every enum type the change creates or adds labels to,
	// as the change leaves it, which the add-column probes create for
	// themselves as the scratch build does.
	enumTypes := slices.Concat(req.NewEnumTypes, altered)
	newTables, err := reachedNewTables(ctx, pool, req.Schema, ds, req.NewTables)
	if err != nil {
		return plan.Report{}, err
	}
	desiredOpts := schemadiff.DesiredOptions{ForeignKeySchemas: req.ForeignKeySchemas, NewEnumTypes: req.NewEnumTypes, AlteredEnumTypes: altered, NewTables: newTables}

	report := plan.NewReport(plan.SourceDiff)
	report.Schema = req.Schema
	report.Table = ds.Table()
	var serverMajor int
	if report.ServerVersion, serverMajor, err = dbconn.ServerVersionAndMajor(ctx, pool); err != nil {
		return plan.Report{}, err
	}

	tableExists := true
	var changes []schemadiff.Change
	var facts planner.Facts
	var changedForeignKeys, columnFirstForeignKeys map[string]bool
	live, err := schemadiff.Introspect(ctx, pool, req.Schema, ds.Table())
	switch {
	case errors.Is(err, schemadiff.ErrTableNotFound):
		// No live table: the plan is the desired schema itself, qualified
		// onto the target schema, classified with zero facts (there are no
		// live columns to sharpen type-change decisions).
		tableExists = false
		if changes, err = qualifiedDesired(ds, req.Schema); err != nil {
			return plan.Report{}, err
		}
		if ds.Permanent() {
			if facts.Publishing, err = preflight.ReadNewTablePublishing(ctx, pool, req.Schema); err != nil {
				return plan.Report{}, err
			}
		}
		// The desired table is built in the scratch schema before the plan
		// is reported, so the server refuses at plan time whatever it would
		// refuse at the create, and nothing runs: a type that does not
		// exist, such as an enum type the same change creates, a referenced
		// table that is missing or unreadable, a referenced column the role
		// cannot reference, or something used in an extension schema that is
		// not an extension's own object. A file whose create shape is
		// refused below is not built: the refusal names its cause, and
		// building a PARTITION OF would lock the live parent.
		shapeRefused, err := refusesACreateShape(req.Schema, ds)
		if err != nil {
			return plan.Report{}, err
		}
		if !shapeRefused {
			desired, err := introspectDesired(ctx, pool, req.Schema, ds, desiredOpts)
			if err != nil {
				return plan.Report{}, err
			}
			if err := requireReferencesForCreatedKeys(ctx, pool, req.Schema, desired, newTables); err != nil {
				return plan.Report{}, err
			}
		}
	case err != nil:
		return plan.Report{}, err
	default:
		facts = planner.FactsFrom(live)
		desired, err := introspectDesired(ctx, pool, req.Schema, ds, desiredOpts)
		if err != nil {
			return plan.Report{}, err
		}
		if changes, err = schemadiff.Diff(req.Schema, live, desired); err != nil {
			return plan.Report{}, err
		}
		if facts.Subscriptions, err = preflight.ReadSubscriptions(ctx, pool, req.Schema, ds.Table()); err != nil {
			return plan.Report{}, err
		}
		changedForeignKeys = schemadiff.ForeignKeysDroppedBeforeTheirReplacement(live, desired)
		columnFirstForeignKeys = schemadiff.ForeignKeysDroppedForColumnChange(live, desired)
		if changes, facts.NotNullHelpers, err = resumeNotNullHelpers(ctx, pool, ds.Table(), changes); err != nil {
			return plan.Report{}, err
		}
		if err := requireReferencesForAddedKeys(ctx, pool, req.Schema, changes, newTables); err != nil {
			return plan.Report{}, err
		}
		// The diff never drops an unfinished index build; the report
		// carries each one it saw so an empty or non-destructive plan does
		// not read as a clean table.
		report.Advisories = schemadiff.Advisories(live, desired)
		if facts.AddColumnProofs, err = addColumnProofs(ctx, pool, req.Schema, ds.Table(), changes, enumTypes); err != nil {
			return plan.Report{}, err
		}
		if addsAColumn(changes) {
			if facts.Publishing, err = preflight.ReadTablePublishing(ctx, pool, req.Schema, ds.Table()); err != nil {
				return plan.Report{}, err
			}
		}
		if facts.NullFilledColumns, err = nullFilledColumns(ctx, pool, req, ds.Table(), changes, facts.ColumnTypes, enumTypes); err != nil {
			return plan.Report{}, err
		}
		if facts.ColumnLimitReached, facts.ColumnNumbers, err = columnLimitReached(ctx, pool, req.Schema, ds.Table(), changes, facts.ColumnTypes); err != nil {
			return plan.Report{}, err
		}
		if retypesOrDropsColumn(changes) {
			deps, err := preflight.ReadColumnDependents(ctx, pool, req.Schema, ds.Table())
			if err != nil {
				return plan.Report{}, err
			}
			facts.DependentViews, facts.DropDependentViews, facts.OwnDependentViews = deps.Views.Tree, deps.Views.Drop, deps.Views.Own
			facts.MaterializedViews = deps.MaterializedViews
			facts.ViewReaders = deps.ViewReaders
			facts.DependentPolicies, facts.DropDependentPolicies, facts.OwnDependentPolicies = deps.Policies.Tree, deps.Policies.Drop, deps.Policies.Own
			facts.DependentTriggers = planner.ColumnDependents(deps.Triggers)
			facts.DependentRules = planner.ColumnDependents(deps.Rules)
			facts.TriggerReads = planner.ColumnDependents(deps.TriggerReads)
			facts.UncheckedTriggers = planner.ColumnDependents(deps.UncheckedTriggers)
			facts.DependentPublications = planner.ColumnDependents(deps.Publications)
			facts.DependentGeneratedColumns = planner.ColumnDependents(deps.GeneratedColumns)
			facts.GeneratedColumnCopies = planner.ColumnDependents(deps.GeneratedColumnCopies)
			facts.PartitionKeys = planner.ColumnDependents(deps.PartitionKeys)
			if facts.SessionTimeZone, err = preflight.SessionTimeZone(ctx, pool); err != nil {
				return plan.Report{}, err
			}
			if facts.KeyedColumns, err = preflight.KeyedColumns(ctx, pool, req.Schema, ds.Table()); err != nil {
				return plan.Report{}, err
			}
			if facts.PartitionedIndexes, err = preflight.PartitionedIndexes(ctx, pool, req.Schema, ds.Table()); err != nil {
				return plan.Report{}, err
			}
			// A CHECK, index, or key the same plan adds is not on the live
			// table yet, and one added before a type change is checked or
			// rebuilt by it, so the read proves nothing then.
			if !addsCheckIndexOrKey(changes) {
				if facts.CheckedColumns, err = preflight.CheckedColumns(ctx, pool, req.Schema, ds.Table()); err != nil {
					return plan.Report{}, err
				}
			}
		}
		if facts.DefaultsRunNoUserCode, facts.ChecksRunNoUserCode, err = expressionProofs(ctx, pool, req.Schema, ds.Table(), changes); err != nil {
			return plan.Report{}, err
		}
		if hasChange(changes, schemadiff.ChangeSetNotNull) {
			if facts.ValidatedNotNull, err = preflight.ValidatedNotNullColumns(ctx, pool, req.Schema, ds.Table()); err != nil {
				return plan.Report{}, err
			}
		}
	}
	report.TableExists = &tableExists
	if report.Statements, report.Disposition, err = classifyChanges(changes, facts); err != nil {
		return plan.Report{}, err
	}
	if err := showDropAndAddWithoutSetExpression(serverMajor, report.Statements, changes); err != nil {
		return plan.Report{}, err
	}
	if err := recordNotNullScaffolds(ctx, pool, report.Statements); err != nil {
		return plan.Report{}, err
	}
	plan.RefuseUndeclarableForeignKeyDrops(&report, undeclarableForeignKeys(live, req.ForeignKeySchemas))
	plan.RefuseColumnFirstForeignKeyDrops(&report, columnFirstForeignKeys)
	plan.RefuseChangedForeignKeyDrops(&report, changedForeignKeys)
	if !tableExists {
		// Shape refusals are stamped first so the disclosure below only
		// describes the statements that remain executable.
		refused, refusalErr := executor.CreateShapeRefusals(req.Schema, ds)
		if refusalErr != nil {
			return plan.Report{}, refusalErr
		}
		if err := refusePublishedWithoutKey(ctx, pool, req.Schema, ds, refused); err != nil {
			return plan.Report{}, err
		}
		if err := plan.RefuseUnsupportedCreateShape(&report, refused); err != nil {
			return plan.Report{}, err
		}
		// The project's rule against foreign keys is stamped after every
		// refusal pg-sprite makes on its own, so a statement refused for
		// both reports the boundary removing the key would not lift.
		if req.RefuseForeignKeys {
			plan.RefuseForeignKeyAdds(&report, ds.HasForeignKeys())
		}
		plan.DiscloseGreenfieldExecution(&report)
	} else {
		targetFacts, checkErr := preflight.LookupTargetFacts(ctx, pool, req.Schema, ds.Table())
		if checkErr != nil {
			return plan.Report{}, checkErr
		}
		if targetFacts.Partitioned() {
			if err := routePartitionedTarget(&report, targetFacts.ServerMajor()); err != nil {
				return plan.Report{}, err
			}
			if err := refuseDesiredPartitionedIndexTablespace(ds, report); err != nil {
				return plan.Report{}, err
			}
		}
		if req.RefuseForeignKeys {
			plan.RefuseForeignKeyAdds(&report, false)
		}
		// Once every refusal is stamped, the report names each column whose
		// change the plan runs, after the invalid indexes, since that change
		// breaks the application's prepared statements on the table.
		running, err := runningChanges(changes, report.Statements)
		if err != nil {
			return plan.Report{}, err
		}
		report.Advisories = append(report.Advisories, schemadiff.RowTypeAdvisories(running)...)
	}
	report.ExtensionSchemas = ds.ExtensionSchemas()
	report.Fingerprint = report.ComputeFingerprint()
	return report, nil
}

// refusesACreateShape reports whether the create path refuses any statement
// of a new table's desired file for its shape (executor.CreateShapeRefusals).
func refusesACreateShape(schema string, ds statement.DesiredSchema) (bool, error) {
	refused, err := executor.CreateShapeRefusals(schema, ds)
	if err != nil {
		return false, err
	}
	for _, r := range refused {
		if r != nil {
			return true, nil
		}
	}
	return false, nil
}

// refusePublishedWithoutKey refuses the CREATE TABLE of a new permanent
// table that declares no primary key while a publication publishes the
// updates or deletes of every new table in its schema. The table would be
// published under the default replica identity with no key to decode an
// UPDATE or DELETE by, so PostgreSQL would reject every one of them once it
// exists. The CREATE TABLE is the plan's first statement; a shape refusal
// already stamped on it stands.
func refusePublishedWithoutKey(ctx context.Context, pool *pgxpool.Pool, schema string, ds statement.DesiredSchema, refused []error) error {
	if !ds.PermanentWithoutPrimaryKey() || len(refused) == 0 || refused[0] != nil {
		return nil
	}
	publications, err := preflight.PublicationsPublishingNewTableChanges(ctx, pool, schema)
	if err != nil {
		return fmt.Errorf("check whether a publication publishes new table %s.%s: %w", schema, ds.Table(), err)
	}
	if len(publications) > 0 {
		refused[0] = &executor.CreateShapeError{Cause: executor.CreateShapePublishedWithoutKey, Publications: publications}
	}
	return nil
}

// undeclarableForeignKeys names the live table's foreign keys a desired file
// cannot declare, so the diff always plans their drop: a key into another
// schema the plan may not reach (foreign), and a key from the table to
// itself whose referenced columns are unique only through a standalone
// unique index, since the file's CREATE TABLE declares the key before the
// CREATE INDEX after it runs. Export refuses the same two shapes.
func undeclarableForeignKeys(live schemadiff.Model, foreign []string) map[string]bool {
	keys := map[string]bool{}
	for _, con := range live.Constraints {
		if !con.ForeignKey {
			continue
		}
		if con.SelfReferencesStandaloneIndex || referencesUnreachableSchema(con, foreign) {
			keys[con.Name] = true
		}
	}
	return keys
}

// referencesUnreachableSchema reports whether con references a table in
// another schema that the desired file may not name: one the request does not
// list in ForeignKeySchemas, or one on the read path. A key into the target
// schema is always declarable.
func referencesUnreachableSchema(con schemadiff.Constraint, foreign []string) bool {
	return con.ReferencesOtherSchema && !schemadiff.ForeignReferenceDeclarable(con, foreign)
}

// routePartitionedTarget applies the partitioned-parent routing to a plan
// whose target table is partitioned, on a server of major version
// serverMajor. The order is the contract: a primary key or unique constraint
// the file adds is routed to the partitioned key build, and a foreign key to
// the partitioned foreign key build, and the drop of an invalid index, an
// unfinished partitioned index build's leftover, to its proven drop, before
// RoutePartitionedParent runs. That refuses the planner's USING INDEX steps,
// and before PostgreSQL 18 its NOT VALID step, on a partitioned table, and
// the concurrent drop of a valid index, and leaves a routed statement alone.
// A retype of columns plain or unique partitioned indexes read is routed to
// the online partitioned retype on either side of it, since
// RoutePartitionedParent refuses no column retype.
func routePartitionedTarget(report *plan.Report, serverMajor int) error {
	if err := plan.RouteDesiredPartitionedKeyBuilds(report); err != nil {
		return err
	}
	if err := plan.RouteDesiredPartitionedForeignKeyBuilds(report, serverMajor); err != nil {
		return err
	}
	plan.RouteUnfinishedPartitionedIndexDrops(report)
	plan.RoutePartitionedRetype(report)
	return plan.RoutePartitionedParent(report, serverMajor)
}

// reachedNewTables returns the tables in newTables that desired's foreign
// keys reach, in the order the change creates them, after proving that
// schema holds none of them yet.
func reachedNewTables(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredSchema, newTables []statement.DesiredSchema) ([]statement.DesiredSchema, error) {
	reached, err := statement.ReferencedNewTables(desired, newTables)
	if err != nil {
		return nil, fmt.Errorf("plan desired schema: order the new tables %s references: %w", desired.Table(), err)
	}
	for _, nt := range reached {
		if _, err := preflight.CheckTableAbsent(ctx, pool, schema, nt.Table()); err != nil {
			return nil, fmt.Errorf("plan desired schema: new table %s that %s references cannot be created: %w", nt.Table(), desired.Table(), err)
		}
	}
	return reached, nil
}

// referencesNewTable reports whether ref names one of the tables the change
// creates. The role that creates a table owns it, so a key to it needs no
// REFERENCES grant, and the table is not there to check yet.
func referencesNewTable(ref schemadiff.ForeignKeyReference, newTables []statement.DesiredSchema) bool {
	if ref.Schema != "" {
		return false
	}
	return slices.ContainsFunc(newTables, func(nt statement.DesiredSchema) bool { return nt.Table() == ref.Table })
}

// referencesTableTheChangeCreates reports whether ref names the new table
// itself, or another table the change creates.
func referencesTableTheChangeCreates(ref schemadiff.ForeignKeyReference, table string, newTables []statement.DesiredSchema) bool {
	return (ref.Schema == "" && ref.Table == table) || referencesNewTable(ref, newTables)
}

// requireReferencesForAddedKeys checks the REFERENCES privilege for each
// foreign key the plan adds to the live table. A key the plan leaves alone,
// or only validates, needs no such check, nor does a key to a table the
// change creates.
func requireReferencesForAddedKeys(ctx context.Context, pool *pgxpool.Pool, schema string, changes []schemadiff.Change, newTables []statement.DesiredSchema) error {
	for _, change := range changes {
		if change.References == nil || referencesNewTable(*change.References, newTables) {
			continue
		}
		if err := schemadiff.RequireReferencesPrivilege(ctx, pool, schema, *change.References); err != nil {
			return err
		}
	}
	return nil
}

// requireReferencesForCreatedKeys checks the REFERENCES privilege for each
// foreign key a new table declares to another table. A key to the new table
// itself, or to another table the change creates, needs none, since the
// role creating the table owns it.
func requireReferencesForCreatedKeys(ctx context.Context, pool *pgxpool.Pool, schema string, desired schemadiff.Model, newTables []statement.DesiredSchema) error {
	for _, con := range desired.Constraints {
		if con.References == nil || referencesTableTheChangeCreates(*con.References, desired.Table, newTables) {
			continue
		}
		if err := schemadiff.RequireReferencesPrivilege(ctx, pool, schema, *con.References); err != nil {
			return err
		}
	}
	return nil
}

// refuseDesiredPartitionedIndexTablespace stops a plan that would build an
// index on a partitioned table when the desired statement for that index
// places it in a tablespace. The partitioned index build does not honor
// TABLESPACE, and the desired index's introspected definition no longer
// carries the clause, so the check reads the statements as written. A named
// index is matched by name. An unnamed one cannot be matched to the
// statement planned for it, so its TABLESPACE stops any plan that builds an
// index on the table.
func refuseDesiredPartitionedIndexTablespace(ds statement.DesiredSchema, report plan.Report) error {
	placed := map[string]string{}
	for _, st := range ds.Statements() {
		if st.Kind() != statement.KindCreateIndex {
			continue
		}
		ops, err := statement.ParseOps(st.SQL())
		if err != nil {
			return fmt.Errorf("read the TABLESPACE of desired index %q: %w", st.SQL(), err)
		}
		for _, op := range ops {
			if op.Kind == statement.OpCreateIndex && op.Tablespace != "" {
				placed[op.Name] = op.Tablespace
			}
		}
	}
	if len(placed) == 0 {
		return nil
	}
	for i, ps := range report.Statements {
		if ps.Execution != planner.ExecutionPartitionedIndexBuild {
			continue
		}
		ops, err := statement.ParseOps(ps.SQL)
		if err != nil {
			return fmt.Errorf("read planned statement %d %q: %w", i+1, ps.SQL, err)
		}
		for _, op := range ops {
			if op.Kind != statement.OpCreateIndex {
				continue
			}
			tablespace, named := placed[op.Name]
			if !named {
				tablespace, named = placed[""]
			}
			if named {
				return fmt.Errorf("planned statement %d builds index %s on a partitioned table, and its desired statement declares TABLESPACE %q: %w",
					i+1, op.Name, tablespace, executor.ErrPartitionedIndexTablespace)
			}
		}
	}
	return nil
}

// hasChange reports whether one of changes is of kind.
func hasChange(changes []schemadiff.Change, kind schemadiff.ChangeKind) bool {
	return slices.ContainsFunc(changes, func(ch schemadiff.Change) bool { return ch.Kind == kind })
}

// addsCheckIndexOrKey reports whether one of changes adds a CHECK, an index,
// or a foreign key, any of which a type change on a column it reads checks
// again or rebuilds.
func addsCheckIndexOrKey(changes []schemadiff.Change) bool {
	return slices.ContainsFunc(changes, func(ch schemadiff.Change) bool {
		switch ch.Kind {
		case schemadiff.ChangeAddConstraint, schemadiff.ChangeAddForeignKey, schemadiff.ChangeCreateIndex:
			return true
		}
		return false
	})
}

// expressionProofs has the server prove, for every SET DEFAULT and CHECK the
// changes set or add, whether its expression refers to anything a user
// defined (preflight.ProveExpressions).
func expressionProofs(ctx context.Context, pool *pgxpool.Pool, schema, table string, changes []schemadiff.Change) (map[string]bool, map[string]bool, error) {
	var proof preflight.ExpressionProof
	for _, ch := range changes {
		if ch.Kind != schemadiff.ChangeSetDefault && ch.Kind != schemadiff.ChangeAddConstraint {
			continue
		}
		proven, err := preflight.ProveExpressions(ctx, pool, schema, table, ch.SQL)
		if err != nil {
			return nil, nil, err
		}
		proof.Merge(proven)
	}
	return proof.DefaultsRunNoUserCode, proof.ChecksRunNoUserCode, nil
}

// addsAColumn reports whether one of changes adds a column, the only change
// whose decision reads the publications that send the table.
func addsAColumn(changes []schemadiff.Change) bool {
	return slices.ContainsFunc(changes, func(ch schemadiff.Change) bool { return ch.Kind == schemadiff.ChangeAddColumn })
}

// addColumnProofs has the server prove, for every column the changes add
// to the live table, whether adding it rewrites the table. enumTypes are the
// enum types the same change creates or adds labels to, as it leaves them,
// which a column may use.
func addColumnProofs(ctx context.Context, pool *pgxpool.Pool, schema, table string, changes []schemadiff.Change, enumTypes []statement.DesiredEnumType) (map[string]statement.AddColumnProof, error) {
	var proofs map[string]statement.AddColumnProof
	for _, ch := range changes {
		if ch.Kind != schemadiff.ChangeAddColumn {
			continue
		}
		proven, err := preflight.AddColumnRewrites(ctx, pool, schema, table, ch.SQL, enumTypes...)
		if err != nil {
			return nil, err
		}
		if proofs == nil {
			proofs = make(map[string]statement.AddColumnProof, len(proven))
		}
		maps.Copy(proofs, proven)
	}
	return proofs, nil
}

// nullFilledColumns reads the columns the changes add NOT NULL, as spelled
// or through a domain or an inline PRIMARY KEY, that the server would
// refuse because the table holds a row the column would be
// NULL in (preflight.AddColumnFillsNull, then tableHoldsRows once
// for all of them). columns are the table's live columns; a column an
// earlier change drops is a new column again when a later change adds it.
// enumTypes are the enum types the same change creates or adds labels to,
// as it leaves them.
func nullFilledColumns(ctx context.Context, pool *pgxpool.Pool, req Request, table string, changes []schemadiff.Change, columns map[string]string, enumTypes []statement.DesiredEnumType) (map[string]bool, error) {
	present := maps.Clone(columns)
	fills := map[string]bool{}
	for _, ch := range changes {
		ops, err := statement.ParseOps(ch.SQL)
		if err != nil {
			return nil, fmt.Errorf("read the operations of %q: %w", ch.SQL, err)
		}
		candidates := planner.NullFillCandidates(ops, present)
		for _, op := range ops {
			if op.Kind == statement.OpDropColumn {
				delete(present, op.Column)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		filled, err := preflight.AddColumnFillsNull(ctx, pool, req.Schema, table, ch.SQL, candidates, enumTypes...)
		if err != nil {
			return nil, err
		}
		maps.Copy(fills, filled)
	}
	if len(fills) == 0 {
		return nil, nil
	}
	rows, err := tableHoldsRows(ctx, pool, req, table)
	if err != nil {
		return nil, err
	}
	if !rows {
		return nil, nil
	}
	return fills, nil
}

// tableHoldsRows reports whether the plan treats table as one that holds
// rows: every table when the request assumes they do, and otherwise a
// table that holds at least one (preflight.TableHasRows).
func tableHoldsRows(ctx context.Context, pool *pgxpool.Pool, req Request, table string) (bool, error) {
	if req.AssumeTablesHoldRows {
		return true, nil
	}
	return preflight.TableHasRows(ctx, pool, req.Schema, table)
}

// columnLimitReached reads the columns the changes add once the table, or a
// table that inherits from it, has no column number left
// (planner.ColumnsPastLimit over preflight.ReadColumnNumbers), and the read
// itself, which names the tables at the limit. The desired
// schema is built from scratch, where no dropped column holds a number, so
// only the live table can be at the limit. columns are the table's live
// columns; the catalog is read only when a change adds a column.
func columnLimitReached(ctx context.Context, pool *pgxpool.Pool, schema, table string, changes []schemadiff.Change, columns map[string]string) (map[string]bool, preflight.ColumnNumbers, error) {
	opsByChange := make([][]statement.Op, len(changes))
	adds := false
	for i, ch := range changes {
		ops, err := statement.ParseOps(ch.SQL)
		if err != nil {
			return nil, preflight.ColumnNumbers{}, fmt.Errorf("read the operations of %q: %w", ch.SQL, err)
		}
		opsByChange[i] = ops
		adds = adds || slices.ContainsFunc(ops, func(op statement.Op) bool { return op.Kind == statement.OpAddColumn })
	}
	if !adds {
		return nil, preflight.ColumnNumbers{}, nil
	}
	numbers, err := preflight.ReadColumnNumbers(ctx, pool, schema, table)
	if err != nil {
		return nil, preflight.ColumnNumbers{}, err
	}
	left := numbers.Left
	present := maps.Clone(columns)
	var reached map[string]bool
	for _, ops := range opsByChange {
		var past map[string]bool
		past, left = planner.ColumnsPastLimit(ops, present, left)
		if len(past) > 0 {
			if reached == nil {
				reached = map[string]bool{}
			}
			maps.Copy(reached, past)
		}
		for _, op := range ops {
			switch op.Kind {
			case statement.OpDropColumn:
				delete(present, op.Column)
			case statement.OpAddColumn:
				if present == nil {
					present = map[string]string{}
				}
				present[op.Column] = ""
			}
		}
	}
	return reached, numbers, nil
}

// retypesOrDropsColumn reports whether any change retypes or drops a
// column, the two changes a view or policy reading the column blocks.
func retypesOrDropsColumn(changes []schemadiff.Change) bool {
	return slices.ContainsFunc(changes, func(ch schemadiff.Change) bool {
		return ch.Kind == schemadiff.ChangeAlterType || ch.Kind == schemadiff.ChangeDropColumn
	})
}

// classifyChanges routes every derived change through the shared
// classify-and-route pipeline. facts sharpen type-change classification;
// the zero value is valid and strictly more conservative.
func classifyChanges(changes []schemadiff.Change, facts planner.Facts) ([]plan.Statement, router.Disposition, error) {
	plans := make([]planner.Plan, 0, len(changes))
	for _, ch := range changes {
		// Canonicalize before classifying so the report carries the
		// engine's canonical rendering — the same string the alter front
		// door would report for the same change.
		canonical, err := statement.Canonical(ch.SQL)
		if err != nil {
			return nil, "", fmt.Errorf("canonicalize derived statement %q: %w", ch.SQL, err)
		}
		classified, err := planner.Classify(canonical, facts)
		if err != nil {
			return nil, "", fmt.Errorf("classify derived statement %q: %w", canonical, err)
		}
		plans = append(plans, classified)
		// A generated column an earlier statement drops no longer blocks
		// a later statement's change to the columns it reads.
		if facts, err = planner.FactsAfter(canonical, facts); err != nil {
			return nil, "", fmt.Errorf("apply derived statement %q to the planning facts: %w", canonical, err)
		}
	}
	routed := router.Route(plans)
	planned := make([]plan.Statement, 0, len(changes))
	for i, ch := range changes {
		ps, err := plan.FromRouted(routed.Statements[i])
		if err != nil {
			return nil, "", fmt.Errorf("plan derived statement %q: %w", routed.Statements[i].Statement, err)
		}
		ps.Kind = ch.Kind
		ps.Adopts = ch.Adopts
		ps.Validates = ch.Validates
		if ch.AddsNotValid != nil {
			validates, err := validatesInSequence(ps.ExecSQL, ch.AddsNotValid.Constraint)
			if err != nil {
				return nil, "", fmt.Errorf("plan derived statement %q: %w", routed.Statements[i].Statement, err)
			}
			if validates {
				ps.Validates = ch.AddsNotValid
			}
		}
		if ch.AddsKey != nil {
			adopts, err := adoptsInSequence(ps.ExecSQL, ch.AddsKey.Index)
			if err != nil {
				return nil, "", fmt.Errorf("plan derived statement %q: %w", routed.Statements[i].Statement, err)
			}
			if adopts {
				ps.Adopts = ch.AddsKey
			}
		}
		ps.Drops = ch.Drops
		ps.ReplacedBy = ch.ReplacedBy
		ps.Replacement = ch.Replacement
		ps.UniquenessKeptBy = ch.UniquenessKeptBy
		ps.LookupsKeptBy = ch.LookupsKeptBy
		ps.RuleKeptBy = ch.RuleKeptBy
		ps.Renames = ch.Renames
		planned = append(planned, ps)
	}
	return planned, routed.Disposition, nil
}

// showDropAndAddWithoutSetExpression gives each generated-expression change
// planned against a server older than PostgreSQL 17 the drop and re-add that
// replaces the expression there, since that server cannot run SET EXPRESSION.
// statements and changes are in the same order, one statement per change.
// serverMajor is the major version of the server the plan reads.
func showDropAndAddWithoutSetExpression(serverMajor int, statements []plan.Statement, changes []schemadiff.Change) error {
	if serverMajor >= 17 {
		return nil
	}
	for i, ch := range changes {
		if ch.DropAndAdd == "" {
			continue
		}
		// Rendered as the statement it stands for is, so the two read alike.
		canonical, err := statement.Canonical(ch.DropAndAdd)
		if err != nil {
			return fmt.Errorf("canonicalize the drop and re-add %q: %w", ch.DropAndAdd, err)
		}
		statements[i].DropAndAdd = canonical
	}
	return nil
}

// adoptsInSequence reports whether a step of execSQL takes over the named
// index: an add of a primary key or unique constraint the planner runs as a
// concurrent build and then ADD CONSTRAINT ... USING INDEX.
func adoptsInSequence(execSQL []string, index string) (bool, error) {
	for _, sql := range execSQL {
		ops, err := statement.ParseOps(sql)
		if err != nil {
			return false, fmt.Errorf("read the operations of %q: %w", sql, err)
		}
		if len(ops) == 1 && ops[0].Kind == statement.OpAddConstraint && ops[0].UsingIndex && slices.Equal(ops[0].Indexes, []string{index}) {
			return true, nil
		}
	}
	return false, nil
}

// validatesInSequence reports whether a step of execSQL validates the named
// constraint: an add of a CHECK or FOREIGN KEY the planner runs as ADD ...
// NOT VALID and then VALIDATE CONSTRAINT.
func validatesInSequence(execSQL []string, constraint string) (bool, error) {
	for _, sql := range execSQL {
		ops, err := statement.ParseOps(sql)
		if err != nil {
			return false, fmt.Errorf("read the operations of %q: %w", sql, err)
		}
		if len(ops) == 1 && ops[0].Kind == statement.OpValidateConstraint && ops[0].Name == constraint {
			return true, nil
		}
	}
	return false, nil
}

// qualifiedDesired renders the desired statements as the plan for a table
// that does not exist yet, qualified onto the target schema. The statements
// arrive in execution order — the CREATE TABLE first, the indexes in input
// order after it, ordered once by statement.ParseDesired — so the plan
// states the exact order the create path executes and a plan statement's
// verdict is the verdict of the step at the same position.
func qualifiedDesired(ds statement.DesiredSchema, schema string) ([]schemadiff.Change, error) {
	statements := ds.Statements()
	if len(statements) == 0 || statements[0].Kind() != statement.KindCreateTable {
		// INV: ST-8 — a DesiredSchema proof guarantees a CREATE TABLE
		// ordered first; a set that does not lead with one means the proof
		// was forged or mutated.
		return nil, errors.New("desired schema does not lead with a CREATE TABLE")
	}
	changes := make([]schemadiff.Change, 0, len(statements))
	for _, st := range statements {
		qualified, err := statement.Qualify(st.SQL(), schema)
		if err != nil {
			return nil, fmt.Errorf("qualify desired statement: %w", err)
		}
		kind := schemadiff.ChangeCreateIndex
		if st.Kind() == statement.KindCreateTable {
			kind = schemadiff.ChangeCreateTable
		}
		changes = append(changes, schemadiff.Change{SQL: qualified, Kind: kind})
	}
	return changes, nil
}
