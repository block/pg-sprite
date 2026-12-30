package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ErrCreatePartitionAcknowledgement means an acknowledgement was given for
// a CREATE TABLE ... PARTITION OF, which runs only as the online create of
// a partition: it never runs through copy-and-swap, discards nothing, and
// has no blocking form to force. Accepting a DEFAULT partition's write
// window is the one acknowledgement it takes. Nothing has executed.
var ErrCreatePartitionAcknowledgement = errors.New("the acknowledgement does not apply to the online create of a partition")

// gateCreatePartition is the statement-type gate for a CREATE TABLE. A bare
// CREATE TABLE schema.name PARTITION OF parent FOR VALUES ... or DEFAULT
// proceeds, to run as the online create of a partition. A PARTITION OF in
// another form is a capability boundary that names the clause the online
// create does not take, and so is an unqualified partition name: PostgreSQL
// creates it in the session's first schema on the search_path, which the
// operator's session and pg-sprite's need not share. Any other CREATE TABLE
// is not a partition, and handled is false.
func gateCreatePartition(st statement.Statement) (v verdict.Verdict, refused, handled bool) {
	created, ok, err := statement.CreatedPartition(st.SQL())
	if errors.Is(err, statement.ErrCreatePartitionShape) {
		return verdict.Verdict{
			Statement: st.SQL(),
			Detail: fmt.Sprintf("%v; pg-sprite creates a partition online only from that form, so create the table with LIKE the parent "+
				"and run ALTER TABLE ... ATTACH PARTITION, or run this statement directly against the database", err),
		}.WithRefusal(verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)), true, true
	}
	if err != nil {
		// The statement parsed once already; a CREATE the reader cannot
		// take keeps the gate's refusal of a CREATE TABLE.
		return verdict.Verdict{}, false, false
	}
	if ok && created.Attach.Schema == "" {
		return verdict.Verdict{
			Statement: st.SQL(),
			Detail: fmt.Sprintf("the partition %s is not schema-qualified, and PostgreSQL would create it in the first schema of the session's "+
				"search_path, which need not be the one pg-sprite creates it in; qualify the name with the schema it belongs in", created.Attach.Name),
		}.WithRefusal(verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)), true, true
	}
	return verdict.Verdict{}, false, ok
}

// createPartitionRequest is a CREATE TABLE ... PARTITION OF the gate
// admitted: the partition it creates and the ATTACH that attaches it,
// which names the partitioned parent every verdict and plan reports on.
type createPartitionRequest struct {
	created statement.CreatePartition
	attach  statement.Statement
}

// AdmitCreatePartition is the dry run's forecast of the checks [Run] makes
// of a CREATE TABLE ... PARTITION OF before it reads the parent: every
// acknowledgement but accept-default-write-window is a usage error
// (ErrCreatePartitionAcknowledgement), that one must name the parent
// ([ErrAcceptDefaultWriteWindowMismatch]), a
// parent the online attach does not take, such as an unqualified one, is
// refused, and so is a copy-and-swap run stopped on a table of the new
// partition's name, each with the verdict Run gives. On admission it
// returns the ATTACH the statement describes, whose table is the
// partitioned parent the plan reports on. The parent's preflight, the
// privilege checks, and every check the online attach makes under its lock
// stay the run's.
func AdmitCreatePartition(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options) (statement.Statement, verdict.Verdict, bool, error) {
	req, v, refused, err := admitCreatePartition(ctx, pool, st, opts)
	return req.attach, v, refused, err
}

// admitCreatePartition makes the checks AdmitCreatePartition names. A
// refusal's verdict reports the submitted statement on the parent.
func admitCreatePartition(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options) (createPartitionRequest, verdict.Verdict, bool, error) {
	if err := rejectCreatePartitionAcks(opts); err != nil {
		return createPartitionRequest{}, verdict.Verdict{}, false, err
	}
	created, _, err := statement.CreatedPartition(st.SQL())
	if err != nil {
		return createPartitionRequest{}, verdict.Verdict{}, false, err
	}
	attach, err := statement.ParseOne(created.AttachSQL)
	if err != nil {
		return createPartitionRequest{}, verdict.Verdict{}, false, err
	}
	// The DEFAULT partition's write window is the parent's, so the
	// acknowledgement names the parent, as it does for the online attach.
	if opts.AcceptDefaultWriteWindow != "" {
		if err := checkAcceptDefaultWriteWindowAck(attach, opts.AcceptDefaultWriteWindow); err != nil {
			return createPartitionRequest{}, verdict.Verdict{}, false, err
		}
	}
	req := createPartitionRequest{created: created, attach: attach}
	if err := executor.AdmitAttachPartitionShape(created.AttachSQL); err != nil {
		r, refused := onlineAttachRefusal(err)
		if !refused {
			return req, verdict.Verdict{}, false, err
		}
		v := admissionRefusalVerdict(attach, err, r, false)
		v.Statement = st.SQL()
		return req, v, true, nil
	}
	// A copy-and-swap run stopped on a table of the new partition's name
	// would meet the table the create makes, or attaches, so the create is
	// refused over it. The refusal is reported on the parent, as every other
	// verdict of the route is; its detail names the table the run stopped on.
	v, refused, err := refuseOverStoppedRun(ctx, pool, attach, created.Attach.Schema, created.Attach.Name)
	if err != nil {
		return req, verdict.Verdict{}, false, err
	}
	if !refused {
		return req, verdict.Verdict{}, false, nil
	}
	v.Statement = st.SQL()
	v.Table = qualified(attach)
	return req, v, true, nil
}

// onlineCreatePartition runs a bare CREATE TABLE name PARTITION OF parent
// FOR VALUES ... or DEFAULT as the online create of a partition and ends in
// one verdict, whose table is the partitioned parent. As written the
// statement takes ACCESS EXCLUSIVE on the parent and queues behind every
// reader of the tree; the online create makes the table standalone and runs
// the online attach of it with the statement's own bound
// (executor.CreatePartitionOnline), so the parent is never locked against
// reads or writes.
//
// The parent must be schema-qualified, as the online attach's is, and so
// must the new table (gateCreatePartition). The connected role needs the
// index-build tier on the parent, since the attach builds the parent's
// indexes on the new table, and the right to create in the new table's
// schema. A
// copy-and-swap run stopped on a table of the new partition's name refuses
// it; none can stand on the parent, since copy-and-swap refuses a
// partitioned table.
//
// The refusals are the online attach's (onlineAttachRefusal), each decided
// before anything is created or given to the table. A parent with a
// DEFAULT partition opens the attach's write window on it, so the create
// of a bounded partition is refused as the attach is
// (defaultWindowRefusalVerdict) unless the accept-default-write-window
// acknowledgement names the parent; a second DEFAULT partition is refused
// outright. Every other stop is a failed verdict: what the earlier steps
// made stays, and running the same statement again resumes.
func onlineCreatePartition(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	req, v, refused, err := admitCreatePartition(ctx, pool, st, opts)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if refused {
		return v, nil
	}
	v, err = runOnlineCreatePartition(ctx, pool, st, req, opts, step, logger)
	v.Statement = st.SQL()
	return v, err
}

// runOnlineCreatePartition preflights the parent and the role and runs the
// online create of an admitted request.
func runOnlineCreatePartition(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, req createPartitionRequest,
	opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	attach := req.attach
	pt, err := preflight.CheckTable(ctx, pool, attach.Schema(), attach.Table(), preflight.NoSizeLimit)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if v, refused := RefuseCreatePartitionParent(st, attach, pt.Partitioned()); refused {
		return v, nil
	}
	priv, err := preflight.CheckPrivileges(ctx, pool, attach.Schema(), attach.Table(),
		preflight.Requirement{Tier: preflight.TierIndexBuild})
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return privilegeVerdict(attach, privErr, false), nil
	}
	if err != nil {
		return verdict.Verdict{}, err
	}
	schema := req.created.Attach.Schema
	if _, err := preflight.CheckCreatePrivileges(ctx, pool, schema); err != nil {
		if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
			return privilegeVerdict(attach, privErr, false), nil
		}
		return verdict.Verdict{}, fmt.Errorf("verify creation access for %s.%s: %w", schema, req.created.Attach.Name, err)
	}
	logger.Debug("privilege preflight passed", "role", priv.Role(), "owner", priv.Owner(), "tier", preflight.TierIndexBuild.String())
	if err := checkPartitionedIndexConnection(ctx, pool, opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	logger.Debug("routing a CREATE TABLE ... PARTITION OF to the online create", "table", qualified(attach), "partition", req.created.Attach.Name)
	acceptWindow := opts.AcceptDefaultWriteWindow != ""
	if acceptWindow {
		auditAcceptDefaultWriteWindow(opts.audit(), attach)
	}
	start := time.Now()
	rep, err := executor.CreatePartitionOnlineAsStep(ctx, opts.Connection, pool, pt, st.SQL(), executor.AttachPartitionOptions{
		Attach:                   opts.Budget.Brief,
		Validate:                 opts.Budget.Validate,
		Index:                    opts.Budget.Concurrent,
		HolderWait:               opts.retry().HolderWait,
		AcceptDefaultWriteWindow: acceptWindow,
	}, opts.runStep(step))
	elapsed := time.Since(start)
	if err != nil {
		if errors.Is(err, executor.ErrAttachPartitionDefaultWindow) {
			v := defaultWindowRefusalVerdict(attach, err)
			logger.Debug("online create of a partition refused", "reason", string(v.Reason), "class", string(v.Class), "elapsed", elapsed)
			return v, nil
		}
		if r, refused := onlineAttachRunRefusal(err, rep.Steps); refused {
			v := admissionRefusalVerdict(attach, err, r, false)
			logger.Debug("online create of a partition refused", "reason", string(v.Reason), "class", string(v.Class), "elapsed", elapsed)
			return v, nil
		}
		v := onlineAttachFailureVerdict(attach, rep, err)
		logger.Debug("online create of a partition failed", "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("run schema change on %s: %w", qualified(attach), err)
	}
	logger.Debug("online create of a partition committed", "table", qualified(attach), "partition", rep.Table,
		"attached", rep.Attached, "steps", len(rep.Steps), "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:     verdict.OutcomeExecuted,
		Table:       qualified(attach),
		Detail:      onlineCreatePartitionDetail(rep),
		AttachScans: attachScans(rep),
	}, nil
}

// AdmitCreatePartitionCatalog is the dry run's reading of the online
// create's refusals before it creates the table, for the request
// [AdmitCreatePartition] admitted, whose ATTACH is attach, read from the
// live catalog without the run's lock (executor.AdmitCreatePartitionParent):
// a DEFAULT partition whose write window opts do not accept ends in the
// run's default-write-window refusal, and a DEFAULT partition it cannot
// prove, a bound it cannot prove, or a parent index or key the attach cannot
// give the table in the online attach's refusal, each on
// the parent and reporting st. The window is [DefaultWriteWindowAccepted]
// when the create opens the DEFAULT partition's write window, which only an
// accepted window admits. Call it once the parent is known to be
// partitioned ([RefuseCreatePartitionParent]).
func AdmitCreatePartitionCatalog(ctx context.Context, pool *pgxpool.Pool, st, attach statement.Statement, opts Options) (verdict.Verdict, bool, DefaultWriteWindow, error) {
	opensWindow, err := executor.AdmitCreatePartitionParent(ctx, pool, st.SQL(), opts.AcceptDefaultWriteWindow != "")
	if errors.Is(err, executor.ErrAttachPartitionDefaultWindow) {
		v := defaultWindowRefusalVerdict(attach, err)
		v.Statement = st.SQL()
		return v, true, NoDefaultWriteWindow, nil
	}
	if r, refused := onlineAttachRunRefusal(err, nil); refused {
		v := admissionRefusalVerdict(attach, err, r, false)
		v.Statement = st.SQL()
		return v, true, NoDefaultWriteWindow, nil
	}
	if err != nil {
		return verdict.Verdict{}, false, NoDefaultWriteWindow, err
	}
	if opensWindow {
		return verdict.Verdict{}, false, DefaultWriteWindowAccepted, nil
	}
	return verdict.Verdict{}, false, NoDefaultWriteWindow, nil
}

// RefuseCreatePartitionParent refuses the CREATE TABLE ... PARTITION OF st
// when the parent its ATTACH names is not a partitioned table, which no
// partition can be created on, as unsupported-statement, environmental. The
// run and the dry run both refuse it with this verdict, on the parent,
// before anything is created.
func RefuseCreatePartitionParent(st, attach statement.Statement, partitioned bool) (verdict.Verdict, bool) {
	if partitioned {
		return verdict.Verdict{}, false
	}
	v := refusedVerdict(attach, verdict.Environmental(verdict.ReasonUnsupportedStatement),
		fmt.Sprintf("%s is not a partitioned table, so no partition of it can be created; nothing was executed", qualified(attach)))
	v.Statement = st.SQL()
	return v, true
}

// onlineCreatePartitionDetail says what a finished online create did, in
// one sentence.
func onlineCreatePartitionDetail(rep executor.AttachPartitionReport) string {
	partition := fmt.Sprintf("%s.%s", rep.Schema, rep.Table)
	if !rep.Attached {
		return fmt.Sprintf("%s was already a partition %s; pg-sprite dropped any proof CHECK an earlier run left and changed nothing else", partition, rep.Bound)
	}
	return fmt.Sprintf("pg-sprite created %s with the parent's columns without locking the parent against reads or writes, gave it what the "+
		"partitioned parent requires while writes continued (indexes built concurrently and validated foreign keys: %d steps), then attached it %s %s",
		partition, len(rep.Steps), rep.Bound, attachTransactionDetail(rep))
}

// rejectCreatePartitionAcks refuses every acknowledgement given for the
// online create of a partition but accept-default-write-window, which
// accepts the write window the create opens on a DEFAULT partition, as the
// online attach does.
func rejectCreatePartitionAcks(opts Options) error {
	switch {
	case opts.Force != "":
		return fmt.Errorf("%w: a CREATE TABLE ... PARTITION OF runs only online, so there is no blocking form to force; nothing was executed",
			ErrCreatePartitionAcknowledgement)
	case opts.CopySwap.Restart != "":
		return fmt.Errorf("%w: creating a partition never runs through copy-and-swap; nothing was executed",
			ErrCreatePartitionAcknowledgement)
	case opts.CopySwap.BlockWrites != "":
		return fmt.Errorf("%w: block-writes names a table to fence, and creating a partition never runs through copy-and-swap; nothing was executed",
			ErrCreatePartitionAcknowledgement)
	case opts.AllowDestructive != "":
		return fmt.Errorf("%w: creating a partition discards nothing; nothing was executed",
			ErrCreatePartitionAcknowledgement)
	case opts.AcceptBlocking != "":
		return fmt.Errorf("%w: the online create of a partition has no blocking form to accept; nothing was executed",
			ErrCreatePartitionAcknowledgement)
	}
	return nil
}
