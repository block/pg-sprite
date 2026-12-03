package migrate

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// This file is the imperative front door's destructive-change gate: a
// statement whose plan discards live data or structure runs only when the
// operator's acknowledgement names its table. The core never checks
// destructiveness (SAFETY.md), so this gate and the planner's Destructive
// derivation are the whole guard on this path.

var (
	// ErrAllowDestructiveMismatch means the destructive acknowledgement
	// named a table other than the statement's resolved target. Nothing has
	// executed. The error is an [AcknowledgementMismatchError] carrying both
	// tables.
	ErrAllowDestructiveMismatch = errors.New("the destructive acknowledgement must name the resolved target table")
	// ErrAllowDestructiveNotSupported is returned by [RunDesired] when
	// Options.AllowDestructive is set: that acknowledgement accepts the
	// loss of a statement the operator wrote, and desired-state execution
	// runs statements its plan derived. A destructive plan runs only through
	// [DesiredRequest.AllowDestructive], bound to a pinned fingerprint.
	ErrAllowDestructiveNotSupported = errors.New(
		"the destructive acknowledgement in the options applies to the imperative front door only; a destructive desired-state " +
			"plan runs only when the request's own acknowledgement names its table and the request pins the reviewed plan's fingerprint")
	// ErrAllowDestructiveNeedsFingerprint is returned by [RunDesired] and
	// [RunDesiredWithRowSecurity] when the request names a table in its
	// destructive acknowledgement without pinning a plan fingerprint:
	// without one nothing says which plan the reviewer read. No database was
	// used and nothing has executed.
	ErrAllowDestructiveNeedsFingerprint = errors.New(
		"the destructive acknowledgement on a desired-state run is valid only with the fingerprint of the plan that was reviewed; nothing was executed")
)

// checkDesiredAllowDestructive is the usage check a desired-state request's
// destructive acknowledgement passes before any database work: it must come
// with the fingerprint of the plan whose drops it acknowledges.
func checkDesiredAllowDestructive(allow, fingerprint string) error {
	if allow != "" && fingerprint == "" {
		return fmt.Errorf("%w: it names %q", ErrAllowDestructiveNeedsFingerprint, allow)
	}
	return nil
}

// CheckDesiredAllowDestructiveTable is the check a desired-state run makes
// on its destructive acknowledgement once the plan is derived and before
// anything runs: it must name the table report converges, whether or not
// the plan drops anything, so an acknowledgement left on a script cannot
// reach another table. A caller that previews a run calls it first so the
// preview fails the way the run would. The error is an
// [AcknowledgementMismatchError] matching [ErrAllowDestructiveMismatch].
func CheckDesiredAllowDestructiveTable(allow string, report plan.Report) error {
	if allow == "" {
		return nil
	}
	return checkAllowDestructiveAck(desiredTable(report), allow)
}

// checkAllowDestructiveAck validates the destructive acknowledgement
// against the resolved schema-qualified target table, the same typed
// acknowledgement the force override takes. A mismatch is a usage error:
// nothing has executed.
func checkAllowDestructiveAck(table, ack string) error {
	if ack == table {
		return nil
	}
	return ackAllowDestructive.mismatch(table, ack)
}

// destructiveOperations returns the labels of the routed statement's
// operations that would discard live data or structure, in statement order,
// for every disposition a route could run: executed as routed, or forced
// past a rewrite-required or backend-unavailable refusal. It is empty when
// the statement discards nothing, and for a planner refusal, which runs
// nothing and which no acknowledgement lifts, so that refusal keeps its own
// reason.
func destructiveOperations(rs router.Statement) []string {
	if rs.Disposition == router.DispositionRefuse {
		return nil
	}
	var ops []string
	for _, d := range rs.Decisions {
		if d.Destructive {
			ops = append(ops, d.Operation)
		}
	}
	return ops
}

// destructiveChangeVerdict is the refusal for a statement that discards
// live data or structure without the destructive acknowledgement. It shares
// its reason and class with the desired-state admission refusal, so both
// front doors report one contract. A statement that drops a column and adds
// it back under the same name carries the guidance to change the column in
// place, which keeps its values.
func destructiveChangeVerdict(st statement.Statement, ops []string) (verdict.Verdict, error) {
	detail := fmt.Sprintf("the statement discards live data or structure (%s); pg-sprite runs no destructive "+
		"statement unless the destructive acknowledgement names its table — review what is lost, then rerun "+
		"with --allow-destructive %s",
		strings.Join(ops, ", "), qualified(st))
	v := verdict.Verdict{Statement: st.SQL(), Table: qualified(st)}
	parsed, err := statement.ParseOps(st.SQL())
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("parse destructive statement on %s: %w", qualified(st), err)
	}
	if column, ok := suggest.ReAddedColumn(parsed); ok {
		v.Guidance = suggest.GuidanceAlterColumnTypeInPlace
		detail += fmt.Sprintf("; the statement drops %s and adds it back empty — to keep its values, %s",
			column, manualPath(v.Guidance))
	}
	v.Detail = detail
	return v.WithRefusal(destructiveChangeRefusal()), nil
}

// AdmitAllowDestructiveAck is the dry run's check of a non-empty destructive
// acknowledgement on its own: it must name st's table, resolved to schema
// when st is unqualified, exactly as [Run] requires, or
// [ErrAllowDestructiveMismatch] is returned. [Run] checks it before the
// accept-default-write-window acknowledgement and before it reads the table
// or a stopped run, so a dry run that should fail where the run fails calls
// it right after [CheckCopySwapAcknowledgements]. [AdmitDestructive] makes
// the same check when its ack is set.
func AdmitAllowDestructiveAck(st statement.Statement, schema, ack string) error {
	table := qualified(st)
	if st.Schema() == "" && st.Table() != "" {
		if schema == "" {
			return fmt.Errorf("admit destructive change for %s: %w", st.Table(), errAdmissionSchemaUnknown)
		}
		table = schema + "." + st.Table()
	}
	return checkAllowDestructiveAck(table, ack)
}

// AdmitDestructive is the destructive-change gate a dry run applies to the
// statement it routed, with the result [Run] reaches for the same statement
// and acknowledgement: the refusal verdict when the routed statement rs
// discards live data or structure and ack is empty, or the mismatch error
// when ack does not name the resolved target table. The boolean is false
// when the statement discards nothing or ack names its table.
//
// schema is the schema st's table resolved to on the session's search_path,
// as the dry run's live facts read it; a qualified st ignores it. An
// unqualified st's verdict names the table and statement the way [Run]'s
// does, qualified.
func AdmitDestructive(st statement.Statement, schema string, rs router.Statement, ack string) (verdict.Verdict, bool, error) {
	if ack != "" {
		return verdict.Verdict{}, false, AdmitAllowDestructiveAck(st, schema, ack)
	}
	unqualified := st.Schema() == "" && st.Table() != ""
	if unqualified && schema == "" {
		return verdict.Verdict{}, false, fmt.Errorf("admit destructive change for %s: %w", st.Table(), errAdmissionSchemaUnknown)
	}
	ops := destructiveOperations(rs)
	if len(ops) == 0 {
		return verdict.Verdict{}, false, nil
	}
	target := st
	if unqualified {
		resolved, err := resolveForVerdict(st, schema)
		if err != nil {
			return verdict.Verdict{}, false, err
		}
		target = resolved
	}
	v, err := destructiveChangeVerdict(target, ops)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	return v, true, nil
}

// dropIndexDestructiveVerdict is the refusal for an accepted blocking DROP
// INDEX without the destructive acknowledgement. Every index drop counts,
// not only a unique one: the common mistake is dropping an index the
// application still reads through, so the detail lists the checks that
// catch it before naming the acknowledgement, and carries this server's
// live usage of the index as the first piece of that evidence. table is the
// index's owning table, resolved from the catalog.
func dropIndexDestructiveVerdict(st statement.Statement, table string, usage preflight.IndexUsage) verdict.Verdict {
	detail := "DROP INDEX discards an index that queries, foreign-key checks, or a uniqueness guarantee may " +
		"still rely on, and undoing it is a full index build; " + describeIndexUsage(usage) +
		"; before dropping, confirm that pg_stat_user_indexes.idx_scan for the index is 0 on every replica " +
		"too (each instance keeps its own counters) over a window since stats_reset that covers the " +
		"application's full cycle, that no foreign key's referencing columns rely on it, and, for a unique " +
		"index, that nothing still needs the uniqueness it enforces — then rerun with --allow-destructive " + table
	v := verdict.Verdict{
		Statement:  st.SQL(),
		Table:      table,
		Detail:     detail,
		IndexUsage: indexUsageEvidence(usage),
	}
	return v.WithRefusal(destructiveChangeRefusal())
}

// indexUsageEvidence copies the read into the verdict with every instant in
// UTC, so the JSON is the same whichever host's time zone ran pg-sprite.
func indexUsageEvidence(u preflight.IndexUsage) *verdict.IndexUsage {
	e := &verdict.IndexUsage{
		IdxScans:                u.IdxScans,
		LastIdxScan:             utcTime(u.LastIdxScan),
		StatsReset:              utcTime(u.StatsReset),
		ReadAt:                  u.ReadAt.UTC(),
		Unique:                  u.Unique,
		TrackCounts:             u.TrackCounts,
		TrackCountsOffBySetting: u.TrackCountsOffBySetting,
	}
	if u.Partitioned {
		partitions := u.Partitions
		e.Partitions = &partitions
	}
	return e
}

func utcTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

// describeIndexUsage renders the connected server's evidence for the
// refusal detail: the scan count, since when it counts, the last scan when
// the server records one, and the caveats that make a zero meaningless.
// The server does not record when an index was created, and an index
// counts only from then, so the window is stated as the later of the two.
func describeIndexUsage(u preflight.IndexUsage) string {
	since := "since its statistics began (no reset recorded)"
	if u.StatsReset != nil {
		since = "since stats_reset at " + u.StatsReset.UTC().Format(time.RFC3339)
	}
	since += " or since the index was created, if later (the server does not record when)"
	object := "the index"
	if u.Partitioned {
		object = fmt.Sprintf("the index through its partition indexes (%d)", u.Partitions)
	}
	s := fmt.Sprintf("this server has scanned %s %d times %s", object, u.IdxScans, since)
	if u.LastIdxScan != nil {
		s += ", last at " + u.LastIdxScan.UTC().Format(time.RFC3339)
	}
	if u.Unique {
		s += "; it is a unique index"
	}
	if !u.TrackCounts {
		s += "; track_counts is off, so this server counted no scans and the count proves nothing"
	}
	if u.TrackCountsOffBySetting {
		s += "; an ALTER ROLE or ALTER DATABASE setting turns track_counts off, so scans by those sessions are not counted"
	}
	return s
}

// auditAllowDestructive records the acknowledged data loss on table before
// anything executes. The record is warn-level and unconditional, as the
// force audit is, and the verdict's AllowedDestructive field is its
// machine-readable twin.
func auditAllowDestructive(audit *slog.Logger, st statement.Statement, table string) {
	audit.Warn("destructive change acknowledged; the statement will discard live data or structure",
		"table", table,
		"kind", st.Kind().String())
}
