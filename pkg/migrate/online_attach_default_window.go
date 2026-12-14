package migrate

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The accept-default-write-window acknowledgement. Before an online attach
// beside a DEFAULT partition, the attach adds a validated CHECK to the
// DEFAULT partition that excludes the new bound, so the ATTACH need not scan
// it. From when that CHECK is added until the ATTACH commits, a write the
// parent routes to the DEFAULT partition with a key inside the new bound
// fails with SQLSTATE 23514 (check_violation). The window is the last of the
// attach's steps, so it lasts as long as the CHECK's validation and the
// ATTACH, but pg-sprite never accepts it on the operator's behalf: without
// the acknowledgement such an attach is refused before it adds anything.

// ErrAcceptDefaultWriteWindowNotSupported is returned by [RunDesired] when
// Options.AcceptDefaultWriteWindow is set. Desired-state execution attaches
// a partition only for a partitions file, whose planning refuses a parent
// with a DEFAULT partition, and a value left on an embedder's configuration
// would accept the window for a later attach the operator never reviewed.
var ErrAcceptDefaultWriteWindowNotSupported = errors.New(
	"the accept-default-write-window acknowledgement applies to the imperative front door only; desired-state execution never attaches a partition beside a DEFAULT partition")

// ErrAcceptDefaultWriteWindowMismatch means the accept-default-write-window
// acknowledgement named a table other than the statement's resolved target,
// the partitioned table the partition is attached to. Nothing has executed.
// The error is an [AcknowledgementMismatchError] carrying both tables.
var ErrAcceptDefaultWriteWindowMismatch = errors.New("the accept-default-write-window acknowledgement must name the resolved target table")

// checkAcceptDefaultWriteWindowAck confirms that the acknowledgement names
// the resolved target table, exactly as the force acknowledgement must: a
// typed table name is what stops it being left on a script and refusing
// the next parent's writes by accident.
func checkAcceptDefaultWriteWindowAck(st statement.Statement, ack string) error {
	if ack == qualified(st) {
		return nil
	}
	return ackAcceptDefaultWriteWindow.mismatch(qualified(st), ack)
}

// AdmitAcceptDefaultWriteWindow is the dry run's check of a non-empty
// accept-default-write-window acknowledgement: it must name st's table,
// resolved to schema when st is unqualified, exactly as [Run] requires, or
// [ErrAcceptDefaultWriteWindowMismatch] is returned. An index rename, an
// enum value add, and an enum type create pass whatever ack names: [Run]
// sends them to their own executors before it reads the acknowledgement.
func AdmitAcceptDefaultWriteWindow(st statement.Statement, schema, ack string) error {
	if runsOwnExecutorBeforeAcks(st) {
		return nil
	}
	if st.Schema() != "" {
		return checkAcceptDefaultWriteWindowAck(st, ack)
	}
	if schema == "" {
		return fmt.Errorf("admit the accept-default-write-window acknowledgement for %s: %w", st.Table(), errAdmissionSchemaUnknown)
	}
	resolved, err := resolveForVerdict(st, schema)
	if err != nil {
		return err
	}
	return checkAcceptDefaultWriteWindowAck(resolved, ack)
}

// runsOwnExecutorBeforeAcks reports whether [Run] sends st to its own
// executor before it reads the table acknowledgements.
func runsOwnExecutorBeforeAcks(st statement.Statement) bool {
	switch st.Kind() {
	case statement.KindRenameIndex, statement.KindAddEnumValue, statement.KindCreateEnumType, statement.KindCreateSequence, statement.KindCreateExtension:
		return true
	}
	return false
}

// auditAcceptDefaultWriteWindow records, before the attach starts, that the
// operator accepted the DEFAULT partition's write window. The record is
// warn-level and unconditional, as the force and block-writes audits are:
// an audit trail must not depend on diagnostics being enabled. An attach on
// a parent with no DEFAULT partition opens no window, and the record says
// only that the operator accepted one.
func auditAcceptDefaultWriteWindow(audit *slog.Logger, st statement.Statement) {
	audit.Warn("default write window acknowledged; if the table has a DEFAULT partition, its writes inside the new bound will be refused from its proof until the attach commits",
		"table", qualified(st),
		"sqlstate", "23514")
}

// defaultWindowRefusalVerdict is the refusal for an online attach beside a
// DEFAULT partition without the acknowledgement. It is by design: the
// engine runs the attach once the operator accepts the window, and never
// accepts it for them. The run's refusal may first drop a proof an earlier
// accepted run left on the DEFAULT partition, so the detail says nothing
// was added rather than that nothing ran. It names the acknowledgement as
// the CLI flag and as the library option, since an embedder sets the option.
func defaultWindowRefusalVerdict(st statement.Statement, err error) verdict.Verdict {
	return verdict.Verdict{
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail: fmt.Sprintf("%v; nothing was added to either table. The online attach would add a CHECK to the DEFAULT partition that excludes the new bound, "+
			"and from then until the attach commits, for as long as that CHECK's validation scans the DEFAULT partition and then the attach, "+
			"a write the table routes there inside the bound fails with SQLSTATE 23514. "+
			"To accept that, rerun with --accept-default-write-window %[2]s (Options.AcceptDefaultWriteWindow = %[2]q); or detach the DEFAULT partition first", err, qualified(st)),
	}.WithRefusal(defaultWriteWindowRefusal())
}

// defaultWriteWindowRefusal: an online attach beside a DEFAULT partition
// whose write window the operator has not accepted. By design, with its own
// cause, so a host can offer accepting the window as an action of its own
// without reading the detail.
func defaultWriteWindowRefusal() verdict.Refusal {
	return verdict.ByDesign(verdict.ReasonUnsupportedStatement).WithCause(verdict.CauseDefaultWriteWindow)
}
