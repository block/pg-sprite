package schemachange

import (
	"errors"
	"fmt"
	"strings"

	"github.com/block/pg-sprite/pkg/refusal"
)

// RefusalCause identifies why a shadow operation refused to proceed. Every
// cause is a fail-closed refusal under ErrInvariantViolation; the cause is
// what tells an importer which way to react — re-acquire the lock, clean up
// a relation the engine does not own, drop and rebuild, or report a bug —
// without matching on the message text, which carries schema, role,
// sequence, and backend names an importer must not render verbatim.
type RefusalCause string

const (
	// CauseLockUnproven means the operation was handed no table lock
	// session, or one whose proof is empty or names a different table
	// (LK-1). It is a caller error, refused before any connection opens.
	CauseLockUnproven RefusalCause = "shadow-lock-unproven"
	// CauseLockLost means the table lock session reported that it lost the
	// lock, either before the operation began or while it ran (LK-1). The
	// operation's transaction is aborted; the caller re-acquires the lock
	// and repeats the operation.
	CauseLockLost RefusalCause = "shadow-lock-lost"
	// CauseLockHeldElsewhere means pg_locks shows the table lock granted to
	// a backend other than the lock session's own (LK-1): another engine
	// instance holds the table, and the session this operation trusts does
	// not.
	CauseLockHeldElsewhere RefusalCause = "shadow-lock-held-elsewhere"
	// CauseLockUnconfirmed means pg_locks shows no session holding the
	// table lock, although the lock session has not reported loss (LK-1).
	CauseLockUnconfirmed RefusalCause = "shadow-lock-unconfirmed"
	// CauseProofEmpty means the copy-and-swap target proof is the zero value
	// (ST-6): only the shape check mints a populated one.
	CauseProofEmpty RefusalCause = "shadow-proof-empty"
	// CauseSourceShape means the source's catalog is outside the shape the
	// proof admits in a way the shape check does not decide: an identity
	// column without an internally owned sequence, or a replica identity
	// other than DEFAULT or FULL (ST-6).
	CauseSourceShape RefusalCause = "shadow-source-shape"
	// CauseStatementTarget means the gated statement is not an ALTER TABLE
	// on the proven table, or its retargeted form does not match it in
	// every operation and name the shadow (ST-7).
	CauseStatementTarget RefusalCause = "shadow-statement-target"
	// CauseStatementConversion means the gated statement retypes a column
	// with a USING expression the copy cannot carry as written (ST-7): the
	// deparser cannot prove it rendered the expression faithfully, the
	// expression reads a column other than the one it retypes, the
	// statement retypes the same column twice, the expression converts
	// the primary key, whose values the copy's chunk ranges, watermark, and
	// resume clear are expressed in, or the server does not classify the
	// expression as immutable, so its evaluations in the copy, the recopy,
	// and the catch-up need not agree. The statement's own sentinel, or
	// ErrConversionNotImmutable, is wrapped for errors.Is.
	CauseStatementConversion RefusalCause = "shadow-statement-conversion"
	// CauseShadowOwner means the shadow the build just created is not owned
	// by the source's owner (ST-5): the role the proof carries is no longer
	// the owner the catalog reports, so the proof is stale.
	CauseShadowOwner RefusalCause = "shadow-owner-mismatch"
	// CauseForeignRelation means the relation wearing the shadow's name is
	// not a plain table owned by the source's owner (ST-5): it is not a
	// shadow this engine built, and neither inspection nor drop may treat
	// it as one.
	CauseForeignRelation RefusalCause = "shadow-foreign-relation"
	// CauseGrantsDiffer means the shadow's grants still differ from the
	// source's after the build synchronised them (ST-5).
	CauseGrantsDiffer RefusalCause = "shadow-grants-differ"
	// CauseIdentityHandoff means a source identity column the change kept on
	// the shadow does not carry DEFAULT nextval(<source sequence>) there
	// (ST-5): at build, the gated statement altered the column; at
	// inspection, the shadow was altered since the build.
	CauseIdentityHandoff RefusalCause = "shadow-identity-handoff"
	// CauseStatementReadd means the gated statement drops a column and
	// adds one under the same name that the copy cannot fill (ST-11): the
	// re-added column is a new column the copy leaves out, and it is the
	// primary key every chunk is keyed on, a column that refuses NULL with
	// no default of its own or its domain's for the copied rows to take, or
	// the replacement of a source identity column whose sequence the
	// handoff cannot carry to it.
	CauseStatementReadd RefusalCause = "shadow-statement-readd"
	// CauseStatementNewColumn means the gated statement leaves the shadow
	// with a column the copy cannot fill, or without the column the copy
	// is keyed on (ST-11): a new column — added beside the other changes,
	// not re-added under a dropped column's name — that refuses NULL with
	// no default of its own or its domain's for the copied rows to take, or
	// a primary key dropped outright or replaced under a new name, so that
	// no chunk range or streamed change can name it on the shadow.
	CauseStatementNewColumn RefusalCause = "shadow-statement-new-column"
	// CauseStatementNewSequence means the gated statement gives the shadow
	// an identity or sequence-owned column the source does not have — an
	// added identity or serial column, or a kept column made an identity
	// (ST-6): the swap hands the live table exactly the source's sequences
	// and identity columns, so a sequence the statement minted would copy
	// every row and then stop at the swap; the build refuses it before any
	// shadow exists.
	CauseStatementNewSequence RefusalCause = "shadow-statement-new-sequence"
	// CauseShadowPartitionLocal means a partition of the tree the shadow
	// mirrors carries something of its own that creating the shadow partition
	// under the shadow parent would not reproduce (ST-5): an index or CHECK
	// constraint defined on the partition alone, a column default, NOT NULL,
	// column storage, or column compression its parent does not have,
	// storage parameters on it or its TOAST table, another tablespace than
	// its parent's, row-level security, an owner other than the root's, a
	// comment on a column, a replica identity other than DEFAULT or FULL, a
	// column statistics target, an extended statistics object, or grants
	// that differ from its shadow partition's after the build gave it the
	// partition's table grants. The swap would put a partition without it in
	// its place.
	CauseShadowPartitionLocal RefusalCause = "shadow-partition-local"
	// CausePartitionTreeDrift means the partition tree being copied is no
	// longer the tree its shadow tree was built to mirror (ST-6): a partition
	// was attached, created, detached, or dropped, or one the shadow tree
	// pairs now has another name, schema, parent, bound, or partition key.
	// Partition maintenance is DDL, which logical decoding does not carry,
	// so neither the stream nor the copy sees the rows it moved. A resume's
	// inspection and a tree's cutover gate also raise it when the shadow
	// tree no longer pairs with the source tree, whichever side changed.
	CausePartitionTreeDrift RefusalCause = "partition-tree-drift"
	// CauseCutoverUnverified means the cutover gate was handed no usable
	// data-equality proof (CO-1): the built-shadow proof or the verified
	// shadow proof is empty, the two name different relations, the
	// verified watermark does not cover the whole key space, or the proof
	// leaves more keys for the swap than a pass may leave.
	CauseCutoverUnverified RefusalCause = "cutover-unverified"
	// CauseCutoverCarryExceeded means a partition tree's verified leaf
	// proofs, each within the keys one pass may leave for the swap to
	// compare, leave more than that between them (CO-1): the swap compares
	// every leaf's under one lock. It is write load on the leaves, and a
	// later verification, once those keys settle, carries fewer.
	CauseCutoverCarryExceeded RefusalCause = "cutover-carry-exceeded"
	// CauseCutoverUndrained means the cutover was handed a verified shadow
	// proof a live pass minted — the shadow equal to the source as of a
	// position the stream had reached, with every change since still in
	// the stream — and no drain to apply those changes under the swap lock
	// (CO-1).
	CauseCutoverUndrained RefusalCause = "cutover-undrained"
	// CauseCutoverUnfenced means the swap of a quiesced proof found the
	// source without the engine's write fence enabled ALWAYS under the
	// swap lock (CO-1): the trigger was disabled, dropped, or replaced by
	// one of another shape since it was installed, so a write may have
	// reached the source after the pass that proved the shadow equal to
	// it.
	CauseCutoverUnfenced RefusalCause = "cutover-unfenced"
	// CauseDrainDeferred means the shadow refused a batch the swap's drain
	// had to apply under the swap lock (CO-6): a unique-key move the
	// changes since the live pass cannot be ordered into the shadow. No
	// copy is left to change the outcome, so the schema change cannot
	// converge and the swap is rolled back.
	CauseDrainDeferred RefusalCause = "cutover-drain-deferred"
	// CauseCarriedDiverged means a key the live pass left for the swap to
	// compare, because it changed at every reread, held a different row on
	// the source than on the shadow under the swap lock, after the drain
	// had applied every change the stream carried (CO-1). Nothing was left
	// to bring the shadow level, so the shadow does not hold what the
	// source holds and the swap is rolled back.
	CauseCarriedDiverged RefusalCause = "cutover-carried-diverged"
	// CauseRelationReplaced means the source or the shadow under its name
	// is no longer the relation the build proved (ST-6): the OID moved, so
	// the proof describes a table that no longer exists. Runner.Discard
	// refuses with it too when the table under the shape's name is gone or
	// is not the relation the shape was proven on.
	CauseRelationReplaced RefusalCause = "cutover-relation-replaced"
	// CauseSchemaDrift means the source's or the shadow's introspected model
	// no longer matches the fingerprint the build recorded (ST-5): a
	// column, constraint, index, storage parameter, or column-owned
	// sequence declaration was added, dropped, or changed since. From
	// Runner.Run the error also carries a *StandingRunError (errors.As)
	// naming what the stopped run leaves.
	CauseSchemaDrift RefusalCause = "cutover-schema-drift"
	// CauseFidelityDrift means the source's or the shadow's metadata — owner,
	// grants, policies, comment, replica identity, statistics targets,
	// unvalidated checks, or identity columns and their sequences —
	// no longer matches the snapshot the build recorded, or a tree's
	// partition no longer matches its shadow partition on its replica
	// identity, comment, or grants (ST-5). From Runner.Run the error also
	// carries a *StandingRunError (errors.As) naming what the stopped run
	// leaves.
	CauseFidelityDrift RefusalCause = "cutover-fidelity-drift"
	// CauseIndexInvalid means a shadow index has pg_index.indisvalid false
	// (ST-5): swapping it in would put an index the planner never uses
	// under the user's name.
	CauseIndexInvalid RefusalCause = "cutover-index-invalid"
	// CauseNameTaken means a name cutover must assign is already worn
	// (D8): a derived _old name by a relation in the table's schema or by
	// a statistics object in the schema the object it names lives in, the
	// shadow name of a statistics copy the swap moves into another schema
	// by an object already there, or a source dependent's name by a shadow
	// constraint that is not the one being renamed to it.
	CauseNameTaken RefusalCause = "cutover-name-taken"
	// CauseSwapMismatch means the catalog, re-read inside the swap
	// transaction after the renames and handoffs, does not show what the
	// swap set out to produce — the shadow under the source's name, the
	// source under its _old name, a paired dependent under its new name,
	// or the live table's sequences and identities as the source had them
	// (ST-6). The transaction is rolled back and nothing is swapped.
	CauseSwapMismatch RefusalCause = "cutover-swap-mismatch"
	// CauseOutcomeAmbiguous means that after a failed swap attempt the
	// source's name is borne by neither the source nor the shadow (LK-4):
	// the catalog cannot say whether the swap committed, so the engine
	// stops rather than retry or report either outcome.
	CauseOutcomeAmbiguous RefusalCause = "cutover-outcome-ambiguous"
	// CauseResumeTerminal means the checkpoint row handed to a resume is in
	// a terminal phase (ST-4): the run it records is done or failed, so
	// there is nothing to resume or reconcile.
	CauseResumeTerminal RefusalCause = "resume-row-terminal"
	// CauseResumeCutover means the checkpoint row handed to a resume is in
	// the cutover phase (LK-4): a swap was attempted, and whether it
	// committed is read from the catalog by InspectSwapped, never assumed.
	// Neither a clean resume nor a reconcile acts on the row until the
	// caller has that answer; a swap the catalog shows rolled back is a
	// run back before its cutover, and the caller writes the row there.
	CauseResumeCutover RefusalCause = "resume-row-cutover"
	// CauseRestartSwapCommitted means a Run asked to start over
	// (RunOptions.Restart), or a Discard, met a cutover row whose swap the
	// catalog shows committed (LK-4): the shadow already bears the source's
	// name, so there is nothing to discard and the change is past the
	// point of starting over. The row is left as found for a Run without
	// the restart to finish.
	CauseRestartSwapCommitted RefusalCause = "restart-swap-committed"
	// CauseFinishAdmissionStale means a Run was handed a target the disk
	// check admitted only to finish a committed swap
	// (preflight.CopySwapTarget.FinishesCommittedSwap), and the row it
	// found under its lock asks for more (ST-6): no row, a done row it
	// would replace, a row it would discard, or a row whose swap did not
	// commit. That run would build a shadow or resume a copy on a volume
	// never measured for one, so nothing is written and the caller checks
	// the environment again.
	CauseFinishAdmissionStale RefusalCause = "finish-admission-stale"
	// CauseResumeRowMismatch means the checkpoint row handed to a resume
	// does not describe the proven target and built shadow (ST-2): it is
	// keyed on another table, names another shadow or slot, or carries the
	// fingerprints of another statement than the shadow embodies. When the
	// shadow under the derived name is the one the row names and has
	// changed since the build — its fingerprint or its proof — the error
	// from Runner.Run or Reconciler.Reconcile also carries a
	// *StandingRunError (errors.As) naming what the stopped run leaves.
	CauseResumeRowMismatch RefusalCause = "resume-row-mismatch"
	// CauseResumeSourceChanged means the checkpoint row handed to a
	// resume (Runner.Run or Reconciler.Reconcile) still describes the
	// shadow under its name, but the source no longer matches what the row
	// recorded of it (ST-2): another relation bears its name with the same
	// model, as when the table is dropped and created again, or its
	// introspected model differs from the source fingerprint — a column, constraint,
	// index, storage parameter, or column-owned sequence declaration was
	// added, dropped, or changed — or its metadata differs from the
	// source's fidelity snapshot in the row's proof, since the build, by
	// something other than the engine. The
	// shadow no longer embodies the statement against this source, so the
	// run cannot resume; it is started over (RunOptions.Restart) or
	// discarded (Runner.Discard). Nothing is written, and the refusal
	// wraps a *StandingRunError naming what the stopped run leaves.
	// Runner.DiscardGone refuses with it too when no relation bears the
	// row's table name but the source, by the OID the row's proof records,
	// stands under another name: it was renamed or moved, not dropped, and
	// keeps whatever the run left on it. Nothing is dropped.
	CauseResumeSourceChanged RefusalCause = "resume-source-changed"
	// CauseResumeRowDecoding means the checkpoint row handed to a resume
	// is one neither kind of run writes (ST-3): it names a slot without a
	// publication or a publication without a slot, or it names neither
	// and stands in a phase only a run that decodes WAL enters. Nothing
	// says which kind of run made it, so neither continues it. A row the
	// other kind of run wrote is CauseResumeModeMismatch.
	CauseResumeRowDecoding RefusalCause = "resume-row-decoding"
	// CauseResumeModeMismatch means the checkpoint row handed to a resume
	// was written by the other kind of run (ST-3): the quiesced runner was
	// handed a row that names a slot and publication, a live run's; or the
	// live runner was handed a row that names neither, a quiesced run's,
	// whose source the stopped run left fenced. Continuing a decoding row
	// without its slot would leave the slot as nobody's and the changes it
	// carried unapplied, and a quiesced row names no position a stream
	// could start from, so the row is refused either way and nothing is
	// written. The stopped run is finished by a run of its own kind, or
	// discarded (Runner.Discard).
	CauseResumeModeMismatch RefusalCause = "resume-mode-mismatch"
	// CauseShadowUnrecorded means a relation already bears the target's
	// derived shadow name while no checkpoint row records a run for the
	// target (ST-2). The row is the only record of which statement a shadow
	// embodies; without one the shadow is dropped and the run started over.
	CauseShadowUnrecorded RefusalCause = "shadow-unrecorded"
	// CauseResumeShadowGone means the checkpoint row handed to a resume
	// records a shadow under which no relation stands (ST-2): the row's
	// swap has not committed — it is in copying, catching_up, reconciling,
	// verifying, or a cutover whose swap rolled back — so the shadow it
	// names should be there, and the run can neither continue on it nor
	// start over on its own while the row stands. Nothing is written: the
	// row, and the slot a live row names, are left for the operator to
	// drop and delete, or for a restart (RunOptions.Restart) to discard;
	// ErrShadowNotFound is wrapped for errors.Is.
	CauseResumeShadowGone RefusalCause = "resume-shadow-gone"
	// CauseResumeSlotForeign means the slot wearing the row's derived name
	// is not this route's (ST-3): it is a physical slot, or a logical slot
	// of another database. It is neither decoded from nor replaced; an
	// operator renames or drops it. A Discard that finds no row refuses
	// the same way a slot of the table's derived name that a non-terminal
	// row of another table names, since two tables can derive the same
	// name: the slot is that run's, and is left for it.
	CauseResumeSlotForeign RefusalCause = "resume-slot-foreign"
	// CauseResumePublicationForeign means the publication a live run's row
	// records is not one the slot's drop would take as the route's (ST-3),
	// such as one emptied by hand while the run's source stands; one the
	// source's own drop emptied is taken with the slot. Runner.Discard
	// refuses it before it drops
	// anything, since the slot's drop would refuse the publication only
	// once the slot is gone. The error wraps the *decode.ForeignStateError
	// naming the publication and what is foreign about it; an operator
	// drops or alters the publication, then discards again.
	CauseResumePublicationForeign RefusalCause = "resume-publication-foreign"
	// CauseResumeSlotHeld means the row's slot is intact but another
	// backend holds it (ST-4), so no stream can be opened on it now. The
	// holder is named; a walsender of this engine's earlier process lets go
	// within wal_sender_timeout of losing its client, or, on a server where
	// that is zero, only once the connection is found dead, which can take
	// hours. The resume is inspected again after it. From Runner.Run the
	// error also carries a *StandingRunError (errors.As) naming what the
	// stopped run leaves.
	CauseResumeSlotHeld RefusalCause = "resume-slot-held"
	// CauseResumeSlotBacklog means the row's slot is intact and free, but
	// it already holds more WAL its stream has not confirmed than the
	// run's slot lag ceiling (ST-3), as the resume reads it before its
	// stream opens: the catch-up's first reading is expected to stop the
	// resume stream-behind before the stream reads through that backlog.
	// No shadow row is cleared or copied and the slot confirms nothing; a
	// row stopped in cutover whose swap rolled back is first written back
	// to catching_up. The refusal wraps a *SlotBacklogError with the
	// slot's figures. The resume needs a higher ceiling, with room on the
	// volume for the backlog, or a restart. From Runner.Run the error also
	// carries a *StandingRunError (errors.As) naming what the stopped run
	// leaves.
	CauseResumeSlotBacklog RefusalCause = "resume-slot-backlog"
	// CauseCopyShadowMismatch means the shadow the Runner handed its copier
	// does not describe a copy into the proven target's shadow (ST-6): the
	// built-shadow proof is empty, names another table or the source
	// itself, lacks the relation OIDs, or its copy columns do not carry the
	// primary key. It re-mints the copier's copy-shadow-mismatch.
	CauseCopyShadowMismatch RefusalCause = "copy-shadow-mismatch"
	// CauseCopyConversionDrift means the catalog entries the conversion
	// expressions resolve among changed under the copy (CO-9): a function,
	// operator, type, or collation under a name an expression spells was
	// created, replaced, or dropped in a schema on the copy's search_path
	// after the shadow build. It re-mints the copier's
	// copy-conversion-drift and the drift the verifier's reads and the
	// flusher's writes refuse on during verification and catch-up, and a
	// resume mints it for a row whose proof differs from the one the
	// inspection re-derives in its conversion fingerprint alone. From
	// Runner.Run the error also carries a *StandingRunError (errors.As)
	// naming what the stopped run leaves.
	CauseCopyConversionDrift RefusalCause = "copy-conversion-drift"
	// CauseCopyFrontierBroken means the copier's own accounting of the key
	// space broke (CO-4): a chunk was cut or claimed out of order, or the
	// copy returned without error at a watermark short of the key space.
	// It re-mints the copier's copy-frontier-broken.
	CauseCopyFrontierBroken RefusalCause = "copy-frontier-broken"
	// CauseCopyChunksInFlight means the copier's ledger and its workers
	// disagreed about what landed (LK-3): a worker landed a chunk the
	// ledger had not in flight, or the copy stopped without error with
	// chunks still in flight. It re-mints the copier's
	// copy-chunks-in-flight.
	CauseCopyChunksInFlight RefusalCause = "copy-chunks-in-flight"
	// CauseCopyChunkUnknown means a chunk no chunker cut was fed back to
	// the copier's chunker as if it had been copied (ST-6). It re-mints the
	// copier's copy-chunk-unknown.
	CauseCopyChunkUnknown RefusalCause = "copy-chunk-unknown"
)

// RefusalCauses returns the closed set of shadow refusal causes, so
// documentation and importers can enumerate them instead of maintaining
// their own list.
func RefusalCauses() []RefusalCause {
	return []RefusalCause{
		CauseLockUnproven,
		CauseLockLost,
		CauseLockHeldElsewhere,
		CauseLockUnconfirmed,
		CauseProofEmpty,
		CauseSourceShape,
		CauseStatementTarget,
		CauseStatementConversion,
		CauseShadowOwner,
		CauseForeignRelation,
		CauseGrantsDiffer,
		CauseIdentityHandoff,
		CauseStatementReadd,
		CauseStatementNewColumn,
		CauseStatementNewSequence,
		CauseShadowPartitionLocal,
		CausePartitionTreeDrift,
		CauseCutoverUnverified,
		CauseCutoverCarryExceeded,
		CauseCutoverUndrained,
		CauseCutoverUnfenced,
		CauseDrainDeferred,
		CauseCarriedDiverged,
		CauseRelationReplaced,
		CauseSchemaDrift,
		CauseFidelityDrift,
		CauseIndexInvalid,
		CauseNameTaken,
		CauseSwapMismatch,
		CauseOutcomeAmbiguous,
		CauseResumeTerminal,
		CauseResumeCutover,
		CauseRestartSwapCommitted,
		CauseFinishAdmissionStale,
		CauseResumeRowMismatch,
		CauseResumeSourceChanged,
		CauseResumeRowDecoding,
		CauseResumeModeMismatch,
		CauseShadowUnrecorded,
		CauseResumeShadowGone,
		CauseResumeSlotForeign,
		CauseResumePublicationForeign,
		CauseResumeSlotHeld,
		CauseResumeSlotBacklog,
		CauseCopyShadowMismatch,
		CauseCopyConversionDrift,
		CauseCopyFrontierBroken,
		CauseCopyChunksInFlight,
		CauseCopyChunkUnknown,
	}
}

// Invariant is the identifier, from docs/invariants.md, of the invariant
// the cause upholds.
func (c RefusalCause) Invariant() string {
	switch c {
	case CauseLockUnproven, CauseLockLost, CauseLockHeldElsewhere, CauseLockUnconfirmed:
		return "LK-1"
	case CauseProofEmpty, CauseSourceShape, CauseStatementNewSequence, CauseRelationReplaced,
		CauseSwapMismatch, CauseCopyShadowMismatch, CauseCopyChunkUnknown, CauseFinishAdmissionStale,
		CausePartitionTreeDrift:
		return "ST-6"
	case CauseCopyFrontierBroken:
		return "CO-4"
	case CauseCopyConversionDrift:
		return "CO-9"
	case CauseCopyChunksInFlight:
		return "LK-3"
	case CauseStatementTarget, CauseStatementConversion:
		return "ST-7"
	case CauseStatementReadd, CauseStatementNewColumn:
		return "ST-11"
	case CauseShadowOwner, CauseForeignRelation, CauseGrantsDiffer, CauseIdentityHandoff,
		CauseSchemaDrift, CauseFidelityDrift, CauseIndexInvalid, CauseNameTaken, CauseShadowPartitionLocal:
		return "ST-5"
	case CauseCutoverUnverified, CauseCutoverCarryExceeded, CauseCutoverUndrained, CauseCutoverUnfenced, CauseCarriedDiverged:
		return "CO-1"
	case CauseDrainDeferred:
		return "CO-6"
	case CauseOutcomeAmbiguous, CauseResumeCutover, CauseRestartSwapCommitted:
		return "LK-4"
	case CauseResumeTerminal, CauseResumeSlotHeld:
		return "ST-4"
	case CauseResumeRowMismatch, CauseResumeSourceChanged, CauseShadowUnrecorded, CauseResumeShadowGone:
		return "ST-2"
	case CauseResumeSlotForeign, CauseResumePublicationForeign, CauseResumeRowDecoding, CauseResumeModeMismatch, CauseResumeSlotBacklog:
		return "ST-3"
	default:
		return ""
	}
}

// Class is the routing class of the cause, from docs/refusal-classes.md:
// what kind of boundary the importer is looking at. A cause that describes
// a lock, a proof, a relation, a slot, or a row whose state moved under the
// operation, or a stopped run of the other kind that holds the table, is
// environmental — state outside the engine stopped a supportable change.
// A statement the engine declines to carry as written
// — a conversion the copy cannot reproduce, a re-added or new column it
// cannot fill, a new identity or sequence the swap cannot carry — is a capability
// boundary. Every other cause is an invariant violation: an
// input the caller handed in that cannot have come from this engine, or a
// write of the engine's own that the catalog or the shadow does not show; nothing on the
// server changes that, so the importer reports it. The class is a triage
// decision; the cause's row in the document decides what the importer does
// next — re-acquire, re-run preflight, drop and rebuild, or hand the
// catalog to an operator — and no class licenses an automatic retry on its
// own: an ambiguous cutover outcome is environmental and is resolved by
// inspection, never by running the swap again. An unknown cause has no
// class.
func (c RefusalCause) Class() refusal.Class {
	switch c {
	case CauseLockLost, CauseLockHeldElsewhere, CauseLockUnconfirmed, CauseSourceShape,
		CauseShadowOwner, CauseForeignRelation, CauseIdentityHandoff, CauseDrainDeferred,
		CauseRelationReplaced, CauseSchemaDrift, CauseFidelityDrift, CauseIndexInvalid,
		CauseNameTaken, CauseOutcomeAmbiguous, CauseCutoverUnfenced, CauseShadowUnrecorded,
		CauseResumeShadowGone, CauseResumeSourceChanged, CauseResumeSlotForeign, CauseResumePublicationForeign, CauseResumeSlotHeld, CauseResumeSlotBacklog,
		CauseRestartSwapCommitted, CauseCopyConversionDrift, CauseFinishAdmissionStale,
		CauseResumeModeMismatch, CausePartitionTreeDrift, CauseCutoverCarryExceeded:
		return refusal.ClassEnvironmental
	case CauseStatementConversion, CauseStatementReadd, CauseStatementNewColumn, CauseStatementNewSequence, CauseShadowPartitionLocal:
		return refusal.ClassCapabilityBoundary
	case CauseLockUnproven, CauseProofEmpty, CauseStatementTarget, CauseGrantsDiffer,
		CauseCutoverUnverified, CauseCutoverUndrained, CauseCarriedDiverged, CauseSwapMismatch, CauseResumeTerminal,
		CauseResumeCutover, CauseResumeRowMismatch, CauseResumeRowDecoding,
		CauseCopyShadowMismatch, CauseCopyFrontierBroken, CauseCopyChunksInFlight,
		CauseCopyChunkUnknown:
		return refusal.ClassInvariantViolation
	default:
		return ""
	}
}

// RefusalError is a shadow operation's fail-closed refusal. It wraps
// ErrInvariantViolation, so errors.Is against that sentinel keeps working,
// and any error behind the refusal — the lock session's loss, the statement
// the cancelled context interrupted — so errors.Is against those works too.
// Detail names the catalog fact that decided the refusal; identifiers in it
// appear unquoted, so a renderer embedding it in structured output owns
// escaping it.
type RefusalError struct {
	// Cause is the refusal cause.
	Cause RefusalCause
	// Detail is the catalog or session fact behind the cause.
	Detail  string
	wrapped []error
}

// Error implements the error interface.
func (e *RefusalError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s (%s): %s", ErrInvariantViolation, e.Cause.Invariant(), e.Cause, e.Detail)
	for _, err := range e.wrapped {
		b.WriteString(": ")
		b.WriteString(err.Error())
	}
	return b.String()
}

// Unwrap exposes ErrInvariantViolation and every wrapped error to errors.Is
// and errors.As.
func (e *RefusalError) Unwrap() []error {
	return append([]error{ErrInvariantViolation}, e.wrapped...)
}

// refuse mints the refusal for cause, with detail as a format string and
// wrapped as the errors behind it.
func refuse(cause RefusalCause, wrapped []error, detail string, args ...any) error {
	return &RefusalError{Cause: cause, Detail: fmt.Sprintf(detail, args...), wrapped: wrapped}
}

// RefusalCauseOf returns the shadow refusal cause carried by err, or the
// empty cause when err is nil or carries no shadow refusal. Wrappers are
// read through, so a copier refusal the Runner re-minted answers its shadow
// cause here and its copier cause to copier.RefusalCauseOf.
// RefusalCauseOf(err).Class() is therefore the refusal's class, and the
// empty class for an error that is not a shadow refusal — a server error
// the importer routes by SQLSTATE, or the bare sentinel.
func RefusalCauseOf(err error) RefusalCause {
	if refusal, ok := errors.AsType[*RefusalError](err); ok {
		return refusal.Cause
	}
	return ""
}
