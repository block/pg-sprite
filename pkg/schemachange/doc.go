// Package schemachange orchestrates copy-and-swap schema changes while enforcing LK-2, LK-4, and ST-5.
//
// Every shadow operation takes the *dbconn.TableLockSession for the table:
// a dedicated server session, separate from the working pool, that holds
// the per-table lock (LK-1) for as long as the change runs.
//
// A build that finds a relation under the shadow's name returns
// ErrShadowExists. The resume order is: InspectShadow first, compare the
// returned BuiltShadow with the checkpoint the earlier build produced, and
// continue from that shadow when they agree; DropShadow only when they do
// not, or when the change is being abandoned. Inspection costs one read
// transaction; a drop destroys a shadow that may have been resumable and
// buys a full rebuild and copy.
//
// Runner chains the operations from table lock to old table drop, writing
// the checkpoint row at every phase transition and dispatching on the row
// it finds, so a run that stops anywhere resumes from the row. The target's
// proof chooses the route. A quiesced table's quiescence is enforced, not
// assumed: the run fences the source with a statement trigger, enabled
// ALWAYS, that refuses every write until the swap, and the fence stays on a
// stopped run's source until it is resumed or abandoned with
// DropWriteFence. The quiesced swap refuses if the fence is no longer
// there as installed. A quiesced partition tree is built as a shadow
// tree, copied and then verified one leaf pair at a time with each leaf's
// frontier and verdict in the row's partition progress, gated as a tree,
// and swapped and dropped whole. A stopped tree run resumes each leaf from
// its frontier, once the source tree is the one the row's proof records
// partition for partition, and verifies every leaf again. A table under
// writes is captured instead: the run creates the slot with the row that owns it, applies the stream to the
// shadow beside the copy, catches up to a marker past every change
// committed so far, verifies live, and drains the stream under the swap's
// lock before it renames; a stopped run's slot stays until it is resumed
// or abandoned with decode.DropSlot. A partition tree under writes is
// captured the same way, from the root's publication: the catch-up judges
// each change against the copy of the leaf it was written to, the live
// passes over the leaves share one budget of keys left for the swap, and
// the drain runs once every leaf is copied. A tree run whose slot was lost
// is reconciled leaf by leaf, each from its own frontier.
// The one exception to "a shadow is only dropped on abandonment" is a
// first save whose row does not land: the run drops the shadow it just
// built, and the slot with it, since a shadow no row records would refuse
// the next run as ErrShadowExists.
package schemachange
