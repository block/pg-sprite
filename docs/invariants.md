# Engine invariants

The canonical registry of **runtime invariants** — testable MUST-statements the engine enforces
in code. This is the enforceable-rule companion to
[design-principles.md](design-principles.md): the principles say *what we value* (safety over
speed, decisions not options); this doc says *what must never be false at runtime*, where each
rule is enforced, and where it came from. Every invariant cites its source — this doc set,
[Spirit](https://github.com/block/spirit)'s codebase (which states several of these as explicit
`Safety invariant:` comments), or [SchemaBot](https://github.com/block/schemabot)'s AGENTS.md and
control-plane docs — so the lineage survives the port.

**How to use this doc during the build:** each invariant carries an ID (`CO-*` correctness,
`LK-*` locking/concurrency, `ST-*` state/resume, `RF-*` refusals, `OC-*` orchestration). The
build-plan phase that implements an invariant must land a test named for it;
the [phase mapping](#build-phase-mapping) is at the end. The code that enforces these invariants
is the engine's **trusted computing base** — the boundary, the domain types that make violating
several of these unrepresentable, and the in-TCB engineering rules live in
[tcb-model.md](tcb-model.md).

## Table of contents

- [Correctness (CO)](#correctness-co)
- [Locking and concurrency (LK)](#locking-and-concurrency-lk)
- [Accepted blocking execution (AB)](#accepted-blocking-execution-ab)
- [Atomic row security (RS)](#atomic-row-security-rs)
- [State, checkpoint, and resume (ST)](#state-checkpoint-and-resume-st)
- [Refusals and preflight (RF)](#refusals-and-preflight-rf)
- [Orchestration / control-plane (OC)](#orchestration--control-plane-oc)
- [Engineering invariants live in AGENTS.md](#engineering-invariants-live-in-agentsmd)
- [Build-phase mapping](#build-phase-mapping)

## Correctness (CO)

### CO-1 — The checksum gate is non-skippable

A schema change that cannot prove shadow == source **must refuse to cut over**. No flag, mode, or
capture mechanism removes the gate; it is also the repair primitive for
[slot-loss reconciliation](low-level-design.md#failover-during-migration-what-survives-and-what-doesnt).
*Enforced:* cutover entry condition. *Enforced today:* `pkg/checksum` `Verifier` — the
comparison the gate demands: every chunk up to the landed watermark digested on both sides
inside one read-only `REPEATABLE READ` transaction, with every column cast to the shadow's type,
and every differing chunk reported with its two row counts (clean-copy, changed-row,
missing-and-extra-row, converted-type, watermark-clamp, shadowing-`search_path`,
replaced-relation, and lost-lock tests); `Check` mints a `VerifiedShadow` only from a pass that
compared through the complete watermark, found no difference, and repaired nothing, and a
`CleanWatermark` from any clean pass — both constructors are private to the package, and a
partial clean pass mints only the watermark (clean-complete, partial-watermark, and
repairs-mint-nothing tests). `pkg/schemachange.GateCutover` accepts only a `VerifiedShadow`,
and only one minted for the relations it is gating: the proof carries the source and shadow
OIDs the pass compared, and a shadow dropped and rebuilt under the same derived name is a new
relation the pass never read, so the gate refuses it (`cutover-unverified`). A pass that runs
while the stream writes the shadow (`CheckLive`) counts a chunk clean only when, for every key
of it, the stream has provably delivered what the pass's read saw on the source; anything it
cannot prove is unsettled, never clean, and mints nothing. The one exception is stated by the
caller and by the proof: a pass told it may leave keys for the swap (`LiveOptions.CarryKeys`),
that ran through the complete watermark, confirmed no divergence, left no chunk lagging, and
left no more keys changing than it may, mints a `VerifiedShadow` that names those keys
(`VerifiedShadow.Carried`) and no `CleanWatermark`. That proof says nothing about a named key;
comparing each is the swap's, under its lock and after its drain, where no key can change.
`GateCutover` accepts a proof that names at most `MaxCarryKeys` of them and refuses one that
names more (`cutover-unverified`), before any catalog read
(`TestGateCutoverRefusesAProofNamingMoreKeysThanAPassMayLeave`); the compare refuses one that
names more as an invariant violation before it runs a statement
(`TestCompareCarriedRefusesAProofNamingMoreKeysThanAPassMayLeave`). `Cutover` then reads
every named key on both sides inside the swap transaction (`checksum.CompareCarried`), after
the drain and the re-run checklist and before any name moves, and refuses the swap, rolled
back with the source live, when one differs (`cutover-carried-diverged`): nothing is left to write the shadow by then, so a key
that differs is a row the live table would hold wrong. The compare refuses a transaction that
does not hold `ACCESS EXCLUSIVE` on both relations, since without it the two reads are two
snapshots a writer could commit between (`TestCheckLiveLeavesKeysThatKeepChangingForTheSwap`,
`TestCompareCarriedNamesTheKeysThatDifferUnderTheSwapLock`,
`TestCompareCarriedRefusesWithoutAccessExclusiveOnBothRelations`,
`TestCutoverSwapsWhenTheDrainLevelsTheKeysThePassLeft`,
`TestCutoverRefusesWhenAKeyThePassLeftStillDiffersAfterTheDrain`). `schemachange.Runner` lets
its pass leave up to `MaxCarryKeys` keys, so a row written faster than the pass can read it
twice no longer stops the run. The rows it judges the keys from are
read with the digest's companion statement in the digest's own snapshot, and the chunk digest
derived from them must equal the one the server aggregated, or the pass fails closed before it
judges anything from them. The proof such a pass mints says so
(`VerifiedShadow.Live`), and the swap refuses it without a drain to apply the stream's changes
since under the swap lock (`cutover-undrained`); the mechanism is in
[copy-and-swap-design.md](copy-and-swap-design.md#live-verification). The `Runner` on a
quiesced target makes the quiescence its pass relies on true rather than assumed: it fences
the source with a statement-level `BEFORE` trigger (`pgsprite_write_fence`, SQLSTATE `55006`)
enabled `ALWAYS`, so a session in `session_replication_role = replica` is refused too, before
its first save, and keeps it through every stop until the swap carries it to the retained
table, so the copy and one quiesced pass are the whole proof (fences-the-source,
refuses-a-replica-role-session, leaves-the-fence-on-a-stopped-run,
unfences-the-old-table-it-keeps, stops-on-a-shadow-that-differs tests). A resumed run installs
over the fence, which enables it `ALWAYS` again (resume-upgrades-an-origin-fence test).

The quiesced swap confirms the fence once more, under its `ACCESS EXCLUSIVE` lock: it refuses
the proof as `cutover-unfenced` unless the engine's trigger is still on the source, of the
shape the install gave it — no `WHEN` condition, no `UPDATE OF` column list, no arguments, not
deferrable — and enabled `ALWAYS` (refuses-when-the-fence-was-disabled,
refuses-when-the-fence-was-dropped, refuses-when-the-fence-is-origin-only, and
refuses-when-the-fence-was-replaced-by-a-conditional-one tests). The check has a stated
limit: a role that owns the table can disable the fence, write, and restore it between the
pass and the swap, and that write is not seen. A live run installs no fence, so its swap
checks none.

On a decoding target the `Runner` runs `CheckLive` under `DivergenceAbort` once the catch-up
has passed a marker written after the copy, with the capture's own `Catchup` as the pass's
confirmed source, and hands the swap a drain that reopens the stream from the position the
capture confirmed and applies it under the swap's lock (carries-a-live-table-from-no-row-to-done
test). The live path reaches the `Runner` through `pkg/router`, which marks a `type-rewrite`
plan executable only because the copy-and-swap engine carries that operation
(`copyAndSwapCarriesOperation`); every other copy-and-swap reason stays unavailable, so no
rewrite reaches an executor without the gate (`migrate --alter`
type-rewrite-runs-via-copy-and-swap and refuses-without-free-disk tests).
*Source:* [design-principles](design-principles.md#correctness-and-safety);
Spirit's "never skip it".

### CO-2 — A persisted checksum watermark describes only chunks verified clean on a fresh read

Spirit states this as an explicit safety invariant (`pkg/migration/runner.go`): a chunk that
needed a **repair** has not been *verified* — only the recopy succeeded — yet the chunker's
low-watermark advances past every chunk it sees feedback for, including repaired ones. So in any
checksum pass where **any** chunk was repaired, the watermark is not a valid resume point until a
later pass re-checks those chunks clean. The engine must persist an **empty** checksum watermark
whenever the current pass has had repairs, forcing a resumed run to re-verify from the start of
the checksum phase. The same rule applies to the continuous checker (the pre-cutover re-check
loop; a deferred-cutover mode, if ever built, would run the same checker longer): resuming
from a stale watermark after a continuous-checker repair would let a re-run "pass" by verifying
only trailing chunks — silently neutralizing a deliberate divergence abort.
*Enforced:* checkpoint writer (watermark dropped unless **all** active checkers are clean).
*Enforced today:* `pkg/checksum` `Check` — a pass that repaired any chunk returns its `Repair`s
and no `CleanWatermark`, even though every repaired chunk was read again and found equal; the
proof comes only from the next pass, which reads every chunk fresh (repairs-mint-nothing test).
A repaired chunk that still differs on the fresh read is a `RepairError`, not a second repair
(repair-did-not-take test). A pass under `recopy` reads nothing again and mints no proof
either, however many chunks it recopied. A repair under the stream (`CheckLive` under
`repair`) reads each repaired chunk again once the stream has delivered the recopy and mints
nothing even when every one settles clean; the next pass is the proof. The checkpoint writer
that persists the watermark is planned.
*Source:* Spirit `pkg/migration/runner.go` + `pkg/move/runner.go` ("Safety invariant").

### CO-3 — Divergence policy is an explicit setting, never inferred

Whether a confirmed, stable source/shadow divergence **aborts** or **self-heals by recopy** is an
explicit per-mode policy (Spirit's `ContinuousCheckerConfig.DivergenceIsFatal`), not something
inferred from whether a recopier happens to be wired up:

- **Steady-state schema change** (CDC keeping the shadow in sync): divergence is a real bug —
  `DivergenceIsFatal = true`, abort the cutover.
- **Reconciliation after slot loss** (the checksum-repair pass): divergence is *expected* —
  `DivergenceIsFatal = false`, and a recopier is **mandatory** (self-heal without one is treated
  as fatal).
- The two knobs stay decoupled: fatal-divergence aborts even if a recopier is supplied.

*Enforced:* checker configuration per lifecycle mode. *Enforced today:* `pkg/checksum`
`Check` takes a `DivergencePolicy` on every call and refuses the zero value and any string
that is not `abort`, `repair`, or `recopy` with `ErrNoDivergencePolicy` before reading anything;
under `abort` a difference is a `DivergenceError` carrying the report with the shadow untouched,
under `repair` every differing chunk is recopied with the copier's own statement inside one
guarded transaction (delete every chunk's shadow rows, then the copy statement for every chunk)
and read again, with the committed repairs reported alongside any refusal, and under `recopy`
the same recopy commits with no reread — the policy for a source that is written while the
pass runs, where a fresh read would refuse a chunk the recopy itself made right; the stream
carries that write, and the next pass, not this one, is the proof. The compare and the recopy
are separate statements against that live source, so a source that moves a unique value from
a row in a chunk the compare read equal to a row in a differing chunk, between the two, makes
the recopy's insert collide with the shadow row the compare left alone (SQLSTATE `23505` or
`23P01`); under `recopy` the one transaction rolls back and the pass compares again, so both
chunks now differ and the next recopy, cut from that comparison, lands — up to
`Options.RecopyAttempts` recopies, every collision counted in `Outcome.Collisions`, the last
collision's error ending the pass as the server raised it; under `repair` the collision is the
pass's error, since a repair assumes the source rows it recopies hold still (no-policy,
abort-leaves-shadow-alone, repairs-every-chunk, moved-unique-value,
later-repair-fails, recopy-tolerates-a-source-write-inside-the-pass,
recopy-retries-a-unique-value-moved-during-the-recopy,
recopy-stops-when-every-attempt-collides,
recopy-ends-clean-when-the-comparison-after-a-collision-finds-nothing, and
repair-does-not-retry-a-collision tests). Under the
stream (`CheckLive` under `repair`) the one recopy transaction is kept apart from the stream's
own writes: the pass holds the catch-up's flushes off the shadow in Go before the transaction
asks for `SHARE MODE` and gives them back only after it commits, on every path
(`checksum.LiveOptions.Flushes`, a `FlushGate`, required under `repair`; `applier.Catchup.Pause`
is the hold), so no flush interleaves with the delete and the copy
(`TestCheckLiveRepairHoldsTheCatchupsFlushesForTheRecopy`,
`TestCheckLiveRepairHoldBracketsTheRecopyTransaction`,
`TestCheckLiveRepairResumesTheFlushesWhenTheRecopyFails`). *Source:* Spirit AGENTS.md
(block/spirit#994 policy) — maps directly onto our failover-reconcile design.

### CO-4 — The copy/apply ordering invariants

The copier **never overwrites** (`ON CONFLICT (pk) DO NOTHING` on a chunk's strict insert, and
`ON CONFLICT DO NOTHING` with no target on the passes after a collision); the applier **always
overwrites** (`ON CONFLICT (pk) DO UPDATE` + explicit deletes); captured changes above the
copier's watermark are **discarded, judged per key**, which is sound only because v1 restricts
the chunk key to one integer-family PK with a monotonic watermark
([copy-and-swap D4](copy-and-swap-design.md#d4--restrict-the-chunk-key-to-one-integer-family-primary-key))
— the precondition is the `CopySwapTarget` proof, whose preflight refuses composite,
non-comparable, and DEFERRABLE PKs with `copy-and-swap-pk-unsupported` rather than queueing
them (a deferrable key is checked per statement, not per row, so one statement can put two
rows through one key and the decoded stream stops having one row per key). An UPDATE that
moved the primary key (`ChangeEvent.OldKey` set) is two changes — a deletion of the old key and
an image of the new — each judged against the watermark on its own, so the deletion below the
watermark is applied even when the new key above it is discarded. A buffered change for **any**
key inside an in-flight chunk — not only a delete — is never flushed while that chunk is in
flight: of the two admissible disciplines (chunk copy and backlog flush mutually excluded per
overlapping key range, or flush-now with a tombstone retained and re-applied after the chunk
lands), v1 takes **mutual exclusion**, because D13's unique-key fallback reads the shadow row to
complete unchanged-TOAST markers; the tombstone form is not available to the v1 applier
([copy-and-swap D13](copy-and-swap-design.md#d13--recover-unique-secondary-key-moves-batch-wide)).
Full statement and the races these resolve:
[low-level-design § copy and apply ordering](low-level-design.md#copy-and-apply-ordering-the-core-correctness-subtlety).
Under concurrent copy workers two positions matter and only one of them is the discard rule's:
the **cut frontier** (`Chunker.Cut`, the highest key of any chunk the copier has started reading)
and the **landed watermark** (`Watermark`, the contiguous prefix of landed chunks, which is what
is checkpointed and resumed from). Chunks land out of order, so a key can lie above the landed
watermark yet inside a chunk already read; discarding a change for it would lose it. The applier
therefore discards only for keys above the cut frontier, applies for keys in landed chunks, and
defers for keys in in-flight chunks. With one worker the two positions coincide.
Resume reopens the gap between them: a run that stopped after checkpointing watermark W may have
landed chunks above W, and the resumed chunker's cut frontier starts at W, so the applier
discards changes for those keys while the copy's `ON CONFLICT DO NOTHING` would keep the stale
shadow rows. A resumed copy therefore owes one of two things before its first chunk is cut:
remove every shadow row with a key above W, or checkpoint the cut frontier alongside W and treat
(W, cut] as apply-not-discard.
*Enforced today:* `pkg/copier` `Chunker` — chunks are consecutive closed ranges that tile the
whole int64 key space (first open below, last open above), so every key a row can carry belongs
to exactly one chunk, and `Cut` reports the frontier so that "not yet cut" always names a chunk
the copier will still read (coverage, resume-from-watermark, empty-table, frontier-after-each-cut,
and cross-type key tests); `pkg/copier` `Copier` — every chunk runs one frozen
`INSERT … SELECT … WHERE pk BETWEEN $1 AND $2 ON CONFLICT (pk) DO NOTHING` in its own bounded
transaction; chunks are cut and registered under one lock, and the ledger refuses a chunk that
does not start just above the frontier (`copy-frontier-broken`, a typed `copier.RefusalCause`),
so the frontier never runs ahead of an unregistered chunk; a chunk is registered in flight before its transaction begins and leaves the in-flight set
only when it commits — a chunk whose transaction did not commit stays in flight, so its keys
never read as landed; a resumed copy, and a reconcile before its recopy pass over a partial
watermark (`copier.ClearAbove`, ST-4), first deletes every shadow row above W in bounded batches,
each in its own guarded transaction, before its first chunk is cut — the whole shadow when
nothing landed, since a zero watermark says nothing about what an earlier run left above it — so
every key above W is genuinely uncut when the applier starts discarding for it; the first clear
batch's guard takes the shadow in `SHARE ROW EXCLUSIVE` as its one lock on it, so a chunk
transaction of the earlier run that is still committing into the shadow (holding `ROW EXCLUSIVE`
through a synchronous-commit wait) ends before the clear reads, a row it publishes cannot outlive
the clear (straggler test), and an earlier run stalled inside its own first batch holds the same
mode, so the two fences queue rather than deadlock (stalled-clear test); and `Position` snapshots
the cut frontier, the in-flight chunks, and the landed watermark under one lock so
`Position.Classify` gives the applier the three-way answer (uncut / in-flight / landed) for any
key (whole-table with a Position-consistency sampler, never-overwrites, resume-from-watermark
with stale rows above and below W, resume-from-zero-watermark with stale rows down to the
smallest key, out-of-order landing, pinned-chunk cancellation followed by a resume that re-copies
the cleared tail, a resume that waits behind a straggling chunk transaction, behind one parked
before its insert, and behind an earlier run's stalled clear, a shadow replaced between a chunk's
claim and its transaction, and frontier-ordered ledger tests including the frontier at the
largest key refusing every claim). Every chunk and clear transaction in `pkg/copier` locks the
shadow — `ROW EXCLUSIVE` for a write, the fence's mode for the first clear batch — before it
confirms the table lock, so one that confirmed the lock before it passed to the resumed run
already holds the lock the fence waits on, even if it is paused before its insert, and one that
takes it afterwards fails the confirmation (parked-before-insert and parked-before-shadow-lock
tests). The applier's flush holds only `ACCESS SHARE` on the shadow until its first write, so a
flush transaction of an earlier run parked between confirming the table lock and that write is
not one the copier's fence — or the verifier's repair fence — waits on; that gap is open.
`pkg/applier` `Buffer.Drain` judges
every buffered key against one `Position` snapshot: landed flushes, uncut is discarded, and
in-flight stays buffered until a later drain finds its chunk landed. A key-moving UPDATE's two
entries are judged per key, and once neither is uncut a pair rule applies. **The image waits
for an old key in flight or invisible**, so the flush never deletes or copies the old key's
row while the chunk that will copy it is still landing. **A landed old key's delete flushes
ahead of an image in flight for its chunk**, because a moved row carrying a unique value cannot
land while the old key's shadow row holds that value; once its chunk lands, the image completes
from the source row. An invisible image still holds its old key's entry back. (Drain unit
tests: three-way rule, discard-all before the first claim, deferred entry keeps merging,
straddling move, pair waits for the old key, landed old key flushes ahead of its in-flight
image, uncut half judged alone, deferral spreading through a shared old key and along a chain
of pairs.) `Drain`
judges against a `Position` read after the last `Add`, and returns a `Batch` whose `Deferred`
count is what a catch-up is waiting on the copier for and whose `CompleteFirst` names, as
copies of its `Entries`, the moved, marker-bearing images the flush must complete — from the old
key's shadow row, or from the source when `OldKeyReused` — before it writes anything; `Entries`
are in key order, which does not order a moved image before the delete marker at its old key;
`Flusher.Flush` consumes that batch, reading every `CompleteFirst` completion before its first
write and never writing a key the batch did not land; a completed image is not written but
returned held (`Result.Held`), and `Buffer.Hold` keeps it buffered with its old key's entry gone,
so a later drain judges the image alone under `Key` (CO-6, D13). `pkg/applier` `Catchup` orders the
race rather than locking it out: every drain judges the buffer against a copier `Position` read
after the buffer's last `Add`, so a key the copier cuts in between is in flight and waits for its
chunk, a deferred batch stays buffered until the next pass, and the confirmed position never
passes a change still buffered, held, or deferred (convergence tests under mixed load, key
moves, hot-row contention, unchanged-TOAST updates, and unique-key swaps; a refused batch
requeued while its chunk is in flight and flushed once the chunk lands). The server writes a
transaction's commit to the WAL — and waits out any synchronous standby — before it marks the
transaction visible to new snapshots, and the walsender decodes the commit as soon as it is
flushed, so the stream can deliver a change whose transaction no snapshot shows yet; a chunk
read or a completion read from the source taken in that window does not see it, and a drain
that discarded an uncut key's change, or flushed a moved image completed from a source row that
does not yet show the move, would lose it. The drain judges that window as it judges an
in-flight chunk: every `ChangeEvent` carries its transaction's xid, each buffered `Entry`
carries the xid of the latest event merged into it (a key move stamps both halves, a delete its
marker, the flush's replacement marker the image it replaced), and `Drain` takes the source's
`pg_current_snapshot()` — read on the pool before the `Position`, and only when the buffer holds
anything — beside the position: an entry whose xid the snapshot does not show as committed is
treated as in flight, kept buffered and counted in `Batch.Invisible` (its paired entries
deferred with it under the three-way rule), and judged again next cycle, when visibility, which
is monotone, has caught up; the zero `Snapshot` shows nothing visible, so a drain with no
snapshot keeps everything. The swap's drain (`flushAll`) drains against `AllVisible`, since a
writer holds its locks until its commit is visible and the swap's `ACCESS EXCLUSIVE` lock waited
them all out (sync-commit test: a writer under `synchronous_commit = on` against a standby that
never answers has its UPDATE delivered and left buffered with `Invisible` one and nothing
applied, the confirmed position below the delivered one, until the backend is cancelled, after
which the change lands and the catch-up converges). *Enforced* for the copier's side
of a unique value that moves between rows while its chunk is in flight: the chunk's insert
collides (SQLSTATE `23505`, or `23P01` for an exclusion constraint) with the shadow row that
still holds the value — a landed row the flush has yet to rewrite, or a row of the same chunk
the copier itself read before the swap. The copier then commits the chunk around the colliding
rows. A second pass inserts every row of the chunk whose values no shadow row holds and
settles the chunk with the held-off keys pending (`copier.Position.Pending`); from then on the
applier writes every other key of the chunk as landed and keeps only the pending keys in
flight. Each later pass waits one `copier.Options.CollisionBackoff` longer than the one before
and inserts only the keys still pending, never the range again, so a value that moves into the
range after the second pass is the applier's to write and cannot make the chunk collide anew.
The pending keys only shrink: the flush rewrites the row holding a pending row's value and the
next pass lands it, or the source deletes the pending row and the next pass no longer reads
it. The chunk lands when they are gone. A pass the server rolls back with `deadlock_detected`
(SQLSTATE `40P01`) is treated the same way: the shadow's writers insert under the same unique
indexes, so two of them can each wait on a value the other holds, and the server breaks the
cycle by rolling one back. The rolled-back pass committed nothing and leaves the pending keys
unchanged, so the chunk takes its next pass, on every path including the `DEFERRABLE` rerun
below. Both sides of the cycle are retried: when the server picks the flush as the victim, the
flush returns `applier.ErrBatchDeadlocked` with the shadow unchanged, the catch-up requeues the
batch whole and flushes it again once `applier.CatchupOptions.DeadlockBackoff` has passed on
the catch-up's clock, each deadlock in a row waiting one backoff longer than the one before, as
the copier's passes do, and `Status.BatchesDeadlocked` counts the requeue. The cycles inside the
backoff keep reading and confirming the stream but neither drain nor flush. A retry that waits
on the copier's pass past the flush session's `lock_timeout` ends the catch-up with the server's
lock-timeout error (SQLSTATE `55P03`). A flush rolled back as the victim
`applier.CatchupOptions.DeadlockAttempts` times in a row ends the catch-up with that error,
since the flush is losing every round and another cycle would hold the slot's WAL for nothing;
a flush that commits, or that a constraint refuses, starts the count again. The victim may be
the column-wise upsert or the whole-row fallback (CO-6) alike.
A chunk whose pending keys outlast
`copier.Options.CollisionAttempts` passes stops the copy with the latest pass's error and no cause
of its own. The chunk stays in flight with its keys pending, so a checkpoint records none of it
as copied and the resume clear removes the rows committed around them. A shadow with a
`DEFERRABLE` unique or exclusion constraint cannot be copied around, because the server
refuses `ON CONFLICT` with no target on such a table (SQLSTATE `55000`); its collided chunk
instead reruns the strict insert over the whole range after the same growing waits, with no
keys pending, until the flush has moved the value or the attempts run out. (Copier integration
tests: a colliding row committed around with that key alone pending, then removed; three
pending keys shrinking as their holders go; a row arriving in a settled chunk's range left to
the applier; a row the shadow already holds never held off; the waits growing by one backoff
per pass; a deferrable unique constraint rerunning the whole chunk and converging. Catch-up
convergence tests: unique-key swaps throughout the copy, and primary-key moves faster than one
per backoff from before the first chunk is read, so every move lands in the last chunk while
it is in flight.) *Enforced* for a primary-key move whose row carries a
unique secondary value, from a landed key to a key in flight: the drain flushes the landed old
key's delete ahead of the image (the pair rule above), the retried chunk's insert of the row
under the new key then lands, and the image, flushed once its chunk has landed, completes from
the source row because the old key's shadow row is gone (a drain unit test asserts the landed
old key flushes alone as a delete marker with the image deferred and flushed by the next drain;
a catch-up test holds the new key's chunk in flight by hand, asserts the old key's shadow row
is deleted while it is, and converges once the chunk lands). The passes a chunk makes stay
bounded whatever the rate of moves: a unique value that keeps arriving in a chunk's key range
from landed rows reaches it after the pass that committed around the first collision, and is
then the applier's to write, never the chunk's; only the keys held off at that pass are
retried, and the copy stops with the server's error only when one of those keys' values is
still held by another shadow row after the last pass. That bound does not hold for a shadow
with a `DEFERRABLE` unique or exclusion constraint: its chunk reruns whole, so values that
keep arriving in its range from landed rows faster than one move per catch-up cycle can make
every pass collide, and the copy stops with the server's error once the attempts run out.
*Test obligation:* a
marker-bearing UPDATE for a key inside an in-flight chunk asserts the flush waits for the chunk
and the row is then completed from the copied shadow row, never an absent-row abort; a
marker-bearing UPDATE for a key whose row the source then deleted before its chunk was read,
with the DELETE not yet delivered, is held until the stream passes the flush's check and the
catch-up converges, while the same image for a row the source still holds and the shadow lost
fails closed once the stream has passed it (CO-8); a
key-moving UPDATE that straddles the watermark (`UPDATE t SET id = 5000 WHERE id = 5`, watermark
1000) asserts key 5 is deleted from the shadow; an UPDATE committed under `synchronous_commit =
on` against a standby that never acknowledges asserts the delivered change stays buffered, with
nothing applied and the slot unconfirmed past it, until the commit is visible, and lands then.
*Source:* this doc set (Spirit's model translated).

### CO-5 — The change buffer is disjoint and current at flush time

At every flush, each PK appears **at most once** in the change buffer, holding the **latest** row
image (or a delete marker) — dedup is what makes catch-up convergent rather than linear. Dedup
**merges, never replaces**: a newer UPDATE image overlays only the columns it carries onto the
buffered image, so an unchanged-TOAST marker (CO-8) survives dedup only when no buffered image
for that key ever held the column's value; a delete marker replaces the image outright, and an
INSERT after a delete replaces the marker. An UPDATE that moved the primary key
(`ChangeEvent.OldKey` set) enters the buffer as two entries — a delete marker for the old key and
an image for the new key — and the image's marker, if any, stands for the value in the shadow
row of the key the row **started at** unless the source has since reused that key (D13 completes
it from there, or from the source row when the key was reused): when a row moves more than
once inside one flush window the image's `OldKey` is the origin of the chain, not the key it
passed through, whose shadow row is absent or another row's, and it equals the image's own key
when the row moved away and back; an INSERT, a different row's move, or an UPDATE of an unheld
key landing on a key some buffered image left marks that image `OldKeyReused`, inherited along
the chain, and a row returning to its own origin is not a reuse. The buffer is a single keyed map: v1 has one
integer-family PK
([copy-and-swap D4](copy-and-swap-design.md#d4--restrict-the-chunk-key-to-one-integer-family-primary-key)),
so Spirit's map ↔ FIFO-queue mode toggle for non-memory-comparable keys has no v1 counterpart
and returns only if queue mode is ever built. *Enforced:* `pkg/applier` `Buffer` — one `Entry`
per key; `Add` merges in stream order (UPDATE overlays present columns by name, DELETE replaces
with a marker, INSERT replaces a marker with a complete image, a key-moving UPDATE enters a
marker at the old key and an image at the new key that starts from the old key's buffered image
and records as `OldKey` the key the row started at, inherited through a chain of moves; an
event that lands a row on a key marks `OldKeyReused` on every buffered image that left it, found
through an index the buffer keeps exact) and
refuses with `ErrInvariantViolation` an event the source could not
have produced given the buffer — an INSERT over a live image or with an omitted column (CO-8),
an UPDATE over a marker, a move from a deleted key or onto a live one; `OldestPending` bounds
the position a stream may confirm without losing a buffered entry on replay — it is the
`Delivered` the earliest buffered event arrived with, never the event's own LSN, which can lie
below a position already confirmed (ST-4) — and a drained `Batch.OldestFirstLSN` bounds it for
the batch's own entries until their flush commits.
*Source:* Spirit `pkg/change/subscription_buffered.go` (stated invariant), narrowed to
the v1 key shape; the merge rule is this doc set's addition for pgoutput's partial images.

### CO-6 — Unique-secondary-key moves must converge (PostgreSQL-specific gap)

Spirit applies via `REPLACE INTO`, which **deletes** rows that collide on *any* unique key; a
transiently-deleted row converges because its own event re-inserts it (the buffer-disjointness
guarantee, CO-5). PostgreSQL has no REPLACE: `INSERT … ON CONFLICT (pk) DO UPDATE` targets
**one** conflict arbiter, so a batch that legally moves a unique value between rows (set
`slot_id` NULL on row 1, then `'S'` on row 2, in one source transaction) can **error** on the
secondary unique index instead of converging. The decided semantics
([copy-and-swap D13](copy-and-swap-design.md#d13--recover-unique-secondary-key-moves-batch-wide))
are key-targeted upserts, and on `23505` a savepoint rollback and batch-wide
delete-all-then-insert-all; per-key delete-then-insert retry is rejected because a cyclic
exchange collides in both orders. The fallback inserts whole rows, so it must not invent a value
for an unchanged-TOAST column (CO-8): before deleting, it completes any surviving image that
still carries a marker from the current shadow row — the row for the key, or for
`ChangeEvent.OldKey` when the UPDATE moved the primary key (`SELECT … FOR UPDATE`, same
transaction). An absent shadow row for an image whose row did **not** move is an invariant
violation (fail closed) once the stream has passed a read that found it absent — CO-5's merge
rule guarantees the marker only survives for values that live in a shadow row the batch did not
create, and the row is absent legitimately only while the DELETE that removed it from the source
before its chunk was read is still undelivered, so the first absence holds the image instead
(CO-8, D13); a **moved** image whose old key's shadow row is
absent, or whose old key the source has reused (`Entry.OldKeyReused`), is instead completed from
the source row under `Key`, because a move captured while the old key was uncut leaves no shadow
row under either key and the buffer cannot tell that history from one whose old row landed, and
a reused old key's shadow row is another row's (D13). A moved image's completion is read from a
row that can be newer than the stream, so it is never written in the flush that read it: the
image returns held with the read's WAL position and waits in the buffer until the stream has
delivered everything the read could have seen, and an event for the key meanwhile drops the
read in favour of the stream's own values (D13). Convergence must still be proved under test. *Test obligation:*
`seats(id int PRIMARY KEY, slot text UNIQUE)` holding `(1,'A'),(2,'B')`, flushed with the batch
`{1→'B', 2→'A'}`, converges in one flush; a second vector adds a column stored **out of line**
(`SET STORAGE EXTERNAL`, proven by the test harness's `ToastBytes()` — a large value under the
default `EXTENDED` storage may compress inline and never emit the marker) left untouched by both
updates, asserts it survives the fallback byte-for-byte, and moves one row's primary key so the
completion reads the old key's row rather than aborting. The checksum (CO-1)
backstops, but the applier must converge without it. *Enforced:* `pkg/applier` `Flusher` —
the column-wise pass runs inside a savepoint, every delete marker before any image; SQLSTATE
`23505` or `23P01` (a unique index or an exclusion constraint, matched by SQLSTATE) rolls back
to it and the flush reapplies the batch whole-row in the same transaction: every remaining
marker completed from the shadow row under its own key (`FOR UPDATE`), one
`DELETE … WHERE pk = ANY($1)` over every key in the batch, then a plain `INSERT` of every
surviving image, so a unique value two rows exchange lands without either insert seeing the
other's stale row; a second collision returns `ErrBatchDeferred` with the shadow untouched and
`Buffer.Requeue` holds the batch for a later drain. A moved image the flush completed is
returned in `Result.Held` with the read's `pg_current_wal_insert_lsn()`, and `Buffer.Hold` /
`Buffer.Release` gate it on the stream; a moved image neither row completes is written as a
delete at its key. Both test vectors run in the integration suite: the `seats` exchange
converges in one flush (and an `EXCLUDE` constraint's exchange with it), the out-of-line column
survives the fallback byte-for-byte, and a moved image is held with the old key's value, with
the source's when the old key never landed, and never with another row's when the source
reused the old key before the stream delivered the reuse. The load-generator form of the
obligation still waits on the convergence harness. *Source:* Spirit
`pkg/change/README.md` (the REPLACE rationale) — the PG translation in
[mysql-vs-postgresql](mysql-vs-postgresql.md#copy-and-swap-executor-spirit-mysql--postgresql-primitive-mapping)
is incomplete without this.

### CO-7 — Every statement parses, or it is an error

All SQL the engine processes must parse with the real PostgreSQL grammar — `wasilibs/go-pgquery`,
the Wasm build of `libpg_query` (the cgo `pg_query_go` is the API-compatible escape hatch). No
`strings.Split(";")` fallback, no silently skipping unparseable statements — a parse failure is
surfaced to the caller as an error. The invariant pins the *capability* (classified or refused);
the parser choice is an implementation decision of the understanding layer (see
[low-level-design](low-level-design.md#how-the-planner-understands-ddl-decided)).
*Enforced:* `pkg/statement` boundary. *Source:* SchemaBot AGENTS.md (TiDB-parser hard
requirement, rewritten for our parser); carried in the repo's [AGENTS.md](../AGENTS.md).

### CO-8 — A TOAST-omitted column is never overwritten

An UPDATE decoded from pgoutput must change only columns whose new-tuple field carries a value.
Under either replica identity v1 admits (`DEFAULT` or `FULL`, on a table with a usable primary
key), pgoutput sends an unchanged TOASTed
value in the new tuple as the unchanged-TOAST marker (type byte `u`) — the column is present, the
column count is the full count, and there is no value; the marker means "leave the stored value
unchanged", not NULL or an empty value. A full-row upsert that invents a value for that column
would overwrite live shadow data and silently break convergence. *Enforced:* `pkg/decode`
per-column presence on `ChangeEvent` — the `Stream` carries a text value or NULL as a present
`Column` and the marker as an absent one, and refuses a tuple whose column count does not match
the relation rather than line columns up by guess. A `Column`'s value is readable only through
`Get`, which returns it together with its presence, so a reader takes the presence with the
value: a NULL and a marker arrive alike and only the presence tells them apart. A test refuses
production code that discards that presence. `pkg/applier` `Buffer` keeps the marker through
every merge, and `Flusher` writes a marker-bearing image of a row that did not move as an
`UPDATE` of only its present columns — zero rows updated is an `ErrInvariantViolation`, never an insert
that invents the omitted value — binds no column that carries no value (an `ErrInvariantViolation`
before any statement runs), and completes a marker before the whole-row fallback inserts
the row, from the shadow row the marker refers to, refusing when that row is absent. The
shadow row of such an image is absent without error exactly when the source deleted the row
before the chunk covering its key was read and the DELETE has not reached the stream: before it
writes, the flush checks that the row is there, and for an image whose row is absent it writes
nothing, returns the image held with the read's WAL position and `Entry.AbsenceAwaited` set,
and the buffer lets it in only once the stream has passed that position — by then a DELETE or
INSERT has replaced the image, and one that returns still flagged for an absent row is the
`ErrInvariantViolation` above; a moved
image's marker, whose value lives under another key, is completed from the old key's shadow row
or the source row and held in the buffer until the stream has passed the read, so a value read
from a row newer than the stream is never written over the stream's own.
*Source:* [copy-and-swap D6](copy-and-swap-design.md#d6--preserve-omitted-toast-values).
*Test obligation:* a convergence test updates other columns while leaving a column stored out of
line untouched (`SET STORAGE EXTERNAL`, proven by the test harness's `ToastBytes()` — size alone
is not the criterion, since a large value under `EXTENDED` storage may compress inline and never
emit the marker), using the load generator's TOAST-unchanged update profile, run under both
`REPLICA IDENTITY DEFAULT` and `FULL`.

### CO-9 — Decision reads resolve to the real catalog

Every catalog read that feeds a decision — a preflight proof, a progress or cancel probe, the
managed-table listing, introspection — must resolve `pg_class`, `pg_index`, `pg_cancel_backend`,
`=`, and every other catalog name to `pg_catalog`, whatever `search_path` the role or database
is configured with. PostgreSQL searches `pg_catalog` implicitly first unless the path names it
explicitly, in which case a user schema listed ahead of it shadows the catalog: a decoy
`app.pg_index` turns a fail-closed proof into a false clean, and a decoy `pg_cancel_backend`
returns true and signals nothing. Two layers uphold the invariant. At the connection layer,
every pooled session drops a `pg_catalog` entry that another schema precedes (`pkg/dbconn`
`unshadowCatalog`), and every path pg-sprite sets is built in `pkg/dbconn`, which applies the
same rewrite: `LocalSearchPath` for a transaction, and `SessionSearchPath` with
`RestoreSessionSearchPath` for a session-level statement such as a concurrent build. At the query layer, reads that run under a path pg-sprite did not set
— the session's own — or under a path pg-sprite builds that lists a user schema — introspection's
target schema then `public`, the shadow build's source schema then `public` — qualify every
relation, function, operator, type, and collation with `pg_catalog`.
Only this layer closes overload ranking: even with `pg_catalog` searched first, function and
operator resolution ranks candidates across every schema on the path, so an exact-type overload
planted in a schema the path lists (`pg_total_relation_size(oid)` against the catalog's
`regclass` signature) beats the catalog's cast-requiring one.
The connection-layer guarantee is per session: it rewrites an explicit `pg_catalog` entry only,
not the implicit `pg_temp` search ahead of it (pg-sprite creates no temporary objects), and a
proxy that hands the server connection to another client keeps the rewritten, stricter path.
*Enforced:* `pkg/dbconn` (session hook, the path builders, and the test that keeps them the only
`search_path` writers under `pkg/`; `TerminateBlockers`, `ServerVersion`, and `ServerMajor`,
which run on whatever pool the caller passes, qualify every function they call — a lookalike
`pg_terminate_backend`, `pg_blocking_pids`, `unnest`, or `current_setting` planted on a
shadowing `<schema>, pg_catalog` path is never consulted, one test per lookalike in
`terminate_integration_test.go`; the table lock's `pg_locks` reads — the holder read
`Confirm` runs from a working transaction on the caller's pool, the lock session's own
hold check, and the key `LookupTableLockHolder` derives on the caller's connection first —
spell every comparison `OPERATOR(pg_catalog.=)`, every cast
`::pg_catalog.int8`, and every function through `pg_catalog`, so a lookalike `text = text`
that answers false cannot hide the holder and refuse a confirmation the session is owed,
the text held by `TestAdvisoryLockReadsQualifyEveryRelationFunctionCastAndOperator`),
`pg_catalog.` qualification in `pkg/executor` (the lock holder wait's `pg_locks` read held by
`TestConflictingLockHoldersSQLQualifiesEveryName`),
`pkg/progress`, `pkg/schemadiff` (introspection qualifies every relation, function, operator, and
type; lookalike functions and operators planted in the target schema, each proven to answer the
unqualified call on introspection's path, do not change the model), `pkg/preflight` (every proof read — the size guard, the
privilege probes, the absence, owned-name, and schema constraint-name reads, the add-column
rewrite probe, the copy-and-swap shape and environment facts, and the table usage read
(`TestReadTableUsageIgnoresTheSessionSearchPath`, its `pg_locks` read's text held by
`TestUsageLockHoldersSQLQualifiesEveryName`) — qualifies every function,
relation, type, and operator, `IN` and `IS DISTINCT FROM`
included since both resolve `=` through the path; planted `pg_total_relation_size(oid)`,
`has_schema_privilege(name, name, text)`, `+`, and `=` overloads on a path that lists the
catalog implicitly do not change an answer), `pkg/schemachange` (the dependent reads — the
shadow's and source's indexes and extended statistics the cutover gate pairs, and the taken
relation and constraint names — qualify every function, relation, type, and operator; planted
`generate_series`, `unnest`, `array_to_string`, `to_jsonb`, and `||` overloads on a path that
lists the source schema do not change the indexes or statistics read; the reads that run under
a path pg-sprite did not set — the cutover's backend reads on the caller's pool and the write
fence function's `format` in the writer's session — are qualified too, pinned by
`TestCutoverBackendReadsResolveToTheRealCatalog` and
`TestWriteFenceRefusalIgnoresAWritersShadowingSearchPath`; the resume's shadow size read in
`MeasureResumeHeld`, which runs on the caller's pool, qualifies every function, relation, and
operator, the `pg_total_relation_size(oid)` call included — a planted
`pg_total_relation_size(oid)` and a lookalike `name = name` on a shadowing
`<schema>, pg_catalog` path do not change the size it reads,
`TestMeasureResumeHeldReadsTheRealShadowSizeUnderAPlantedSizeFunction` and
`TestMeasureResumeHeldSizesTheShadowAloneUnderALookalikeNameEquals`, and every name in the
query is checked qualified by `TestShadowBytesSQLQualifiesEveryName`; `WriteFenceStands`,
which a stopped run's verdict and a status reader call on the caller's pool, reads the fence by
name through `pg_catalog.to_regclass` and qualifies every name, as does the swap's by-OID read
of the same trigger, both checked by `TestWriteFenceStateReadsQualifyEveryName`; and
`InspectSwapped`'s `pg_locks` read for a swap still committing, held by
`TestSwapInFlightSQLQualifiesEveryName`), `pkg/migrate`
(`resolveTarget`, the unqualified-target resolve, and `lockedTable`, the accept-blocking
acknowledgement's locked-table lookup, qualify every function, relation, type, and operator;
`to_regclass` still resolves the bare name on the session's path, which is the caller's intent;
a planted `oid = regclass` operator on a path that lists the catalog implicitly, and decoy
`pg_class`, `pg_namespace`, `pg_index`, `to_regclass`, `quote_ident`, `oid = oid`, and `text` on a
shadowing `<schema>, pg_catalog` path, do not change either answer — the replica identity read
the executor runs for an accepted `DROP INDEX` is `pkg/executor`'s), `pkg/checkpoint` (`Ensure`
runs on whatever pool the caller passes, so its lock key, owner read, and column read qualify
every function, relation, type, and operator; a lookalike `pg_get_userbyid` planted on a
shadowing `<schema>, pg_catalog` path would otherwise name an owner that is not this role and
refuse the engine's own table as foreign, and an empty `pg_namespace` or `pg_attribute` would
report the schema absent or every column missing — decoy relations, functions, and operators on
that path are never consulted, `TestEnsureReadsResolveToTheRealCatalog`, and the text is held
by `TestEnsureReadsQualifyEveryRelationFunctionCastAndOperator`; the row statements `Load`,
`Save`'s upsert and guard, and `Delete` run on the same pool and spell their casts and
comparisons through `pg_catalog` too, so a lookalike `text` cannot cut the saved position short
and a lookalike `=` cannot hide the row (`TestLoadReadsTheSavedPositionUnderALookalikeTextType`,
`TestLoadFindsTheRowUnderLookalikeTextComparisons`, the text held by
`TestRowStatementsQualifyEveryCastAndOperator`) — and the table lock confirmation `Save` and
`Delete` run first, `pkg/dbconn`'s, is qualified the same way, so on such a pool both confirm
the lock and write (`TestSaveAndDeleteConfirmTheLockUnderLookalikeTextComparisons`); the orphan-slot reaper's slot
listing and live-row read, the unfinished-row read `status` and `reap` list runs from (which
shares the live-row read's non-terminal phase predicate), and the slot lock's database identity read, which run on the same
caller's pool, qualify every function, relation, cast, and operator too — `=`, `LIKE` as `~~`,
`= ANY`, and `NOT IN` as `<> ALL` — and so do the reads `pkg/decode`'s drop decides on: the
ownership check (`InspectSlot`'s `Own`, the one statement that spells a logical slot of the
pool's own database), the server proof before every slot command (`proveSameServer`),
and the publication reads that judge whether the publication of the name is the route's, the
create-side database guard included, and the same slot inspection (`InspectSlot`) that
`InspectResume` adopts or refuses a slot on (ST-3) and treats a missing slot as lost on (ST-4),
and that the catch-up's slot check reads: a lookalike `name = name` and `name ~~ text` that answer
true, on a shadowing `<schema>, pg_catalog` path, would otherwise list another database's slot
as this database's orphan and let the drop take it, match every publication and let the drop
take someone else's `FOR ALL TABLES` one, or read another database's slot as `Own` and a
missing slot as found, and a lookalike `text = text` and `text <> text` that
answer false would read a live row as terminal and let the reaper drop its slot,
`TestReaperLeavesAnotherDatabasesSlotUnderALookalikeEquals`,
`TestReaperKeepsALiveRowsSlotUnderLookalikeTextComparisons`,
`TestDropIdleSlotRefusesAnotherDatabasesSlotUnderALookalikeEquals`,
`TestDropIdleSlotLeavesAForeignPublicationUnderALookalikeEquals`,
`TestInspectSlotReadsAnotherDatabasesSlotAsForeignUnderALookalikeEquals`, and
`TestInspectSlotDoesNotFindAMissingSlotUnderALookalikeEquals` (the two inspection tests
prove its `name` comparisons; its `text` and `jsonb` operators rest on the catalog-qualification check alone);
the WAL marker (`MarkWAL`), written in a transaction on the caller's pool, and the stream's read
of `wal_sender_timeout`, on the replication session, whose `search_path` comes from the caller's
connection settings and the role's and database's and is never repaired, spell their cast and
comparison through `pg_catalog` too: on a shadowing `<schema>, pg_catalog` path a lookalike
`text` type would cut the marker's position to `0/1`, short of every change the caller's
snapshot saw, and a lookalike `text = text` that answers false would match no setting and refuse
the stream, `TestMarkWALReturnsTheServersPositionUnderALookalikeTextType` and
`TestHeartbeatReadsTheSenderTimeoutUnderALookalikeEquals`; and the text is held by
`TestSlotReadsQualifyEveryRelationFunctionCastAndOperator`,
`TestSlotDropReadsQualifyEveryRelationFunctionCastAndOperator`, and
`TestSlotStatusReadsQualifyEveryRelationFunctionCastAndOperator`, which walk each read's parse
tree and reject every operator, the keyword comparisons included, not spelled
`OPERATOR(pg_catalog.…)`), `pkg/applier` (the catch-up's snapshot and
write-position reads, on the caller's pool every cycle, cast through `pg_catalog.text`: a
lookalike `text` type on a shadowing path would cut the snapshot into one the drain refuses and
the write position to `0/1`, below anything the stream has confirmed,
`TestCatchupMeasuresTheServersPositionUnderALookalikeTextType`, the text held by
`TestCatchupPoolReadsQualifyEveryFunctionAndCast`), and `pkg/checksum` (the column-type read, the relation check,
and every function in the digest statement, under a `LocalSearchPath("pg_catalog")` transaction;
decoy `sha256`, `convert_to`, `getdatabaseencoding`, `encode`, `format_type`, and bigint `<=` operator test — the operator is what the local
`search_path` alone can pin; the carried-key compare's `pg_locks` read of its own
`ACCESS EXCLUSIVE` locks qualifies every name, held by `TestStilledSQLQualifiesEveryName`); `pkg/copier` runs every statement it issues — the chunk copy,
the chunk cut, and the progress measurements — under a `LocalSearchPath("pg_catalog")`
transaction, and the verifier's cut runs inside its guarded transaction under the same pin
(decoy bigint `>=` operator test in both packages: under the session path every cut returns the
same key and the second cut fails CO-4). The one widening is the copy statement of a shadow
whose proof carries conversions — the `USING` expressions of an `ALTER COLUMN TYPE` — which
the copier's chunk transaction, every guarded transaction of the verifier's pass, every
flush transaction of the applier's catch-up, and the drain the cutover flushes inside its swap
transaction (`Flusher.FlushIn`) run under the shadow build's own path
(`pg_catalog`, then the source schema, then `public`, built by `LocalSearchPath` so the
catalog stays first): the expression ran under that path when the
statement built the shadow, and an unqualified name in it must resolve in the copy, the
recopy, the digest's source side, and the flush's converted write as it did then, while the
digest's and the flush's `pg_catalog.` qualification keeps their own functions pinned whatever
follows the catalog. That path is resolved afresh in every chunk and every flush, so a
function, operator, type, or collation created, replaced, or dropped in the source schema or
`public` during the run under a name an expression spells could change what a later chunk
runs without any chunk failing. The shadow build therefore records, in the same transaction
the statement ran in, a *conversion fingerprint* (`pkg/internal/chunksql`
`ResolutionFingerprint`, carried as `BuiltShadow.ConversionFingerprint` and
`Proof.ConversionFingerprint`): a digest of every catalog entry under a name the expressions
spell, in every schema the path would look in — a function's signature, kind, volatility,
language, strictness, own `SET` settings, argument defaults, and body in either form (`prosrc`
or a SQL-standard `prosqlbody`); an operator's operand and result types and its function, with
that function's strictness, settings, and body; a type's category, input and output functions,
base type, element, and collation; a collation's whole catalog row but its oid and owner,
locale and ICU rules included in whichever columns the server version keeps them —
rendered from the catalog alone, never through a deparser. Every guarded transaction of the
copier, the verifier, and the applier, and the cutover's drain, recomputes it before it reads
or writes and refuses when it differs: each wraps the one `chunksql.ErrConversionDrift`
sentinel — the copier as its `copy-conversion-drift`, the verifier and the applier as
`ErrInvariantViolation` — and `Runner.Run` re-mints all three as the shadow cause
`copy-conversion-drift`, so a run stopped by a changed catalog reads the same cause whether
a chunk, a verifying read, or a catch-up flush noticed it. The check and the statements that evaluate the
expressions are separate statements, so the copier's chunk, the applier's flush, the verifier's
repair, and the drain recompute it once more after their writes and before they commit. The
swap's carried-key compare (`checksum.CompareCarried`) checks it before it reads any key and
again after both reads, so a drift in place at the start is refused before a key is judged
through it (`TestCompareCarriedRefusesAConversionDriftBeforeItReadsAnyKey`) and one committed
between the first check and the reads is refused after them
(`TestCompareCarriedRefusesAConversionDriftCommittedBeforeTheReads`). Each
of those write transactions is `READ COMMITTED` whatever the server or role configures as
`default_transaction_isolation` — the copier, the flush, and the repair begin theirs so, and
the cutover begins its swap transaction so — so that read takes a snapshot after the writes,
sees every change a write could have resolved, and the write rolls back. A change made and
undone again between the two reads is seen by neither; the verifier's recomputation of the
source side is what catches rows such a change reached, except in the drain, which no pass
follows. A resume re-derives the fingerprint through
`InspectShadow` and compares it as part of the proof, and a proof that differs from the row's
in its conversion fingerprint alone is refused as `copy-conversion-drift`, which undoing the
change cures. The digest is wider than resolution — an overload added
under a spelled name that the server would never pick, or a replaced body the server would
still pick, refuses too, since either is a catalog the build did not see — and narrower than
everything a resolution touches: an implicit cast from `pg_cast`, the function behind a cast
the expression performs, the functions a called function calls in turn, an enum type's labels,
and a domain's constraints are under no name the expression spells and are not digested. A proof
that converts columns always carries a fingerprint and a proof that converts none never does;
a `Shadow` that breaks either pairing is refused before a connection opens (ST-6). The
copier's cuts and measurements, and every conversion-free copy, pass, and flush, keep the
catalog alone. In
`pkg/schemachange`, the identity and owned-sequence handoff reads (`readIdentityColumns`,
`readOwnedSequences`, `verifyIdentityDefaults`, `readIdentityTypes`), the new-sequence read
(`readSequenceOwnedColumns`, which runs on the catalog-only path the shadow introspection
leaves, so qualification is its second line), the identity `setval`, and
the `format` call that renders the shadow's identity default qualify every function, relation,
type, and operator: a planted `oid = regclass` operator on the build's path that hides
`pg_class` and sequences does not change their answers, one that matches everything does not
make a re-pointed default read as the source sequence, and a planted `format(text, text[])` does
not change the default the build sets. The fidelity snapshot the shadow build and the cutover
gate share (`pkg/schemachange` `readFidelity` and the comment, grant, default-privilege, and
policy reads under it) qualifies the same way, so a lookalike in the source schema does not
drop a role's grant, hand a column grant to `PUBLIC`, change a comment, or change a policy's
roles (`TestBuildShadowFidelityReadsIgnoreImpostorCatalogNames`). The scratch build's own
reads beside introspection — the stand-in index read and the foreign-key binding proof in
`pkg/schemadiff` — qualify every relation and operator too; both compare oid with oid and
oid with a bound parameter, so no planted overload can change their answers and no
shadowing-path probe can tell them from unqualified reads. Their qualification is held by
its text instead (`TestDesiredForeignKeyReadsQualifyEveryRelationAndOperator`), and their
answers under the build's own path by `TestDesiredForeignKeyScratchReads`.
*Test obligation:* a shadowing `search_path` (`<schema>, pg_catalog` with decoy catalog
relations and functions in the schema) yields the same answer as the default path, per read
site and per pooled session; on a path pg-sprite builds that lists a user schema, a
lookalike planted there that answers the unqualified call does not change the read; and a
read whose comparisons admit no overload is held to its qualification by a source guard.

## Locking and concurrency (LK)

### LK-1 — At most one schema change runs per table

Schema changes serialize per table via a **session-scoped advisory lock** — the analog of Spirit's
`GET_LOCK` `MetadataLock` — with Spirit's hard-won connection rules carried over:

- The key is the two-argument form `pg_try_advisory_lock(classid, objid)`: `classid` is the
  pg-sprite constant `TableLockClassID` (`0x70677370`, "pgsp") and `objid` is
  `hashtext(quote_ident(schema) || '.' || quote_ident(table))`, both visible as-is in
  `pg_locks.classid` / `pg_locks.objid`. Advisory locks are already scoped to the database;
  the classid gives pg-sprite a keyspace of its own inside it, so an unrelated application's
  single-argument key can never collide with a table lock. `hashtext` is a server function on
  the quoted names, so `"a.b"."c"` and `"a"."b.c"` hash differently and no client-side hash
  precedes the attempt: the server derives the key and attempts the lock in one statement.
- The lock is held on a **dedicated single connection outside the pool**, exempt from client-side
  connection recycling (a recycled connection silently releases a session lock — a window in
  which a second instance could start a concurrent schema change on the same table). The session
  is prepared like a pooled one — bounded `lock_timeout`/`statement_timeout` (LK-2) and a
  catalog-first `search_path` (CO-9) — so nothing on it is unbounded and `hashtext` cannot be
  shadowed by a decoy.
- The endpoint must give the client a **stable server session**: before the lock attempt the
  same session-affinity proof the pool runs (`ProveSessionAffinity`) runs on the lock's
  connection, and a transaction-mode or statement-mode pooler is refused with
  `ErrNoSessionAffinity`. Behind such a pooler two clients can share one backend and both
  "hold" the lock, so nothing is taken there. A statement-mode pooler refuses the proof's
  own transaction (PgBouncer closes the connection with SQLSTATE `08P01`); the proof reads
  that refusal on its `BEGIN` as no affinity, keeping the pooler's error as the cause. The
  second connection runs a statement before the `BEGIN`, so a session-mode pooler with no
  backend to spare, which ends its wait with the same `08P01`, fails on that statement
  instead and stays an untyped error rather than a false refusal. Only a
  direct connection or a session-mode endpoint is supported.
- A held lock is **never waited for**: contention is reported immediately as a typed
  `TableLockHeldError` naming the holder (backend PID, `application_name`, connect time) and the
  caller refuses. Because contention refuses rather than queues, a caller that needs locks on
  several tables applies its own ordering policy; the lock does not impose one. A working
  transaction's confirmation (`TableLockSession.Confirm`) that finds the lock granted to another
  backend is a different type, `TableLockHeldElsewhereError`, which matches
  `ErrInvariantViolation`: the session lost the table it took, a breach, not contention to retry.
  A confirmation that finds no session holding the lock is `ErrTableLockNotHeld`, which matches
  `ErrInvariantViolation` for the same reason.
- A **keepalive** confirms the session still holds the lock on an interval strictly shorter than
  any server/idle timeout that could kill the session (`idle_session_timeout` on the target, the
  pooler's idle limit in front of it); the default is a pg-sprite constant, not derived from any
  server setting, so an operator sets it per target. Each confirmation is bounded to one
  keepalive interval, so a lost lock is reported within two intervals of the loss.
- **Losing the lock is fail-closed:** a lost session closes the lock's `Done` channel with the
  reason and cancels every context derived through `Bind`, so the schema change aborts rather
  than continuing unprotected. The session is never re-established behind the caller's back,
  because a re-acquired lock would hide the window in which another instance could have started.
  A release that finds the lock already gone reports `ErrInvariantViolation`.

*Enforced today:* `pkg/dbconn` `AcquireTableLock` (`TableLock` proof carried by
`TableLockSession`; affinity refusal behind transaction-mode and statement-mode PgBouncer,
two-instance refusal, keepalive-loss, and `Bind`
cancellation tests), and `TableLockSession.Confirm` and `LookupTableLockHolder` read
`pg_locks` scoped to the connection's own database, so a lock the session holds in another
database of the same server — where it excludes nothing on this database's table — confirms
as `ErrTableLockNotHeld` and is not reported as the table's holder (same-key-in-another-database
test), and read only granted rows, so a session queued for the key is never named its holder
(`TestTableLockConfirmIgnoresASessionWaitingForTheKey`); `pkg/schemachange` shadow build, drop,
and inspect each require the session for the proven table, run under its `Bind` context, and
confirm from their own transaction that the session's backend holds the lock before the first write (nil-session,
wrong-table, reported-loss, gone-session, rival-backend, mid-build-loss, and mid-drop-loss
tests); `pkg/copier` `Copier` requires the same session, runs every chunk transaction under
its `Bind` context, and calls `TableLockSession.Confirm` from each chunk's own connection before
the insert (wrong-table, gone-session, rival-backend, and mid-copy-loss tests); `pkg/checksum`
`Verifier` requires the same session, runs every read transaction under its `Bind` context, and
confirms the lock from each transaction's own connection before the first read (wrong-table,
gone-session, reported-loss, and mid-pass-loss tests); `pkg/applier` `Flusher` requires the
same session, runs every flush under its `Bind` context, and confirms the lock from the flush's
own transaction before the first write, and `Catchup.Run` binds the whole consumer loop to the
session, so a loss on a quiet table ends the run before another confirmation moves the slot;
the loss is reported, as the copier reports its own, as `ErrInvariantViolation` wrapping
`dbconn.ErrTableLockLost`, the typed form a caller resumes from rather than fails closed on
(nil-session, wrong-table, gone-session, and quiet-table-loss tests); `pkg/schemachange` `GateCutover`,
`Cutover`, `InspectSwapped`, and `DropOldTable` require the same session, run under its `Bind`
context, and confirm from the swap's, the inspection's, and the drop's own transactions that the
session's backend holds the lock before the first rename, the catalog read, or the drop
(nil-session, rival-backend, and lost-mid-attempt tests for the swap; nil-session and
rival-backend tests for the inspection and for the drop), so loss of the lock aborts the change
at every stage; `pkg/checkpoint` `Store.Save` and `Store.Delete` require the
same session for the checkpoint's target, run under its `Bind` context, and confirm the lock
from the write's own transaction before the upsert or the delete (nil-session, wrong-table,
and rival-backend tests), so a run whose lock went to another engine cannot stamp its stale
checkpoint over the newer engine's row; `pkg/schemachange` `Runner.Discard` takes the table's
lock itself before it reads the row or drops anything, and a held lock refuses it at once with
`TableLockHeldError`, touching nothing, so a discard cannot overlap a run on the table
(`TestRunnerDiscardRefusesWhileARunHoldsTheTableLock`), and `Runner.DiscardGone`, the discard
of a table dropped after its run stopped, takes the same lock by the table's names through the
same `underDiscardLock`, as `Runner.DiscardByName` does through whichever of the two it calls; `pkg/migrate` `RunRowSecurity`,
`RunReviewedRowSecurity`, and `RunReviewedCreateWithRowSecurity` take the table's lock the same
way, from `Options.Connection` proven to reach the pool's database, before they read the
checkpoint row, and run the row security change under the session's `Bind` context, so a run in
progress stops the change at once with `TableLockHeldError`, nothing executed; the lock is keyed
on the name, so a create takes it before its table exists
(`TestRunRowSecurityStopsAtOnceWhileTheTableLockIsHeld`,
`TestRunReviewedCreateWithRowSecurityStopsAtOnceWhileTheTableLockIsHeld`); a lock session that cannot read its
own start (`dbconn.ErrSessionStartHidden`) is refused before the lock is taken at every door,
each in a failed `table-lock-unconfirmed` verdict that says nothing was created
(`TestCopyAndSwapRefusesALockSessionThatCannotReadItsOwnStart`,
`TestDiscardRefusesALockSessionThatCannotReadItsOwnStart`,
`TestRunRowSecurityRefusesALockSessionThatCannotReadItsOwnStart`, and
`TestPartitionedFailureVerdictsNameAHiddenLockSession` for the partitioned builds' verdicts);
`pkg/migrate` `Run` and `RunDesired` prove, before the
preflight and before the lock session opens, that `CopySwapOptions.Connection` reaches the
pool's database (the cluster's system identifier and `current_database()` on both sides), and
stop with `CopySwapConnectionMismatchError` otherwise, since an advisory lock taken in another
database does not exclude a run in this one (another-database, another-cluster, unreachable,
and unidentifiable tests); `pkg/executor` `BuildPartitionedIndex` holds the parent's lock for the
whole build, confirms from the pool that the backend holding it is in the pool's database
(`ErrInvariantViolation` otherwise), runs every step under the session's `Bind` context, and
reports a lost lock as `ErrInvariantViolation` wrapping `dbconn.ErrTableLockLost` whatever the
cancelled step reported, so a build the loss cancelled never carries a retryable invalid-index
code (`TestBuildPartitionedIndexReportsALostTableLockAsAnInvariantViolation`), drops nothing,
and names what it left as `PartitionedIndexLockLostError.Leftovers`, each with its
`DROP` statement, while the step's error stays out of the chain
(`TestBuildPartitionedIndexNamesWhatItLeftWhenItsLockSessionIsTerminated`,
`TestALostLockAfterADataFaultNamesWhatTheBuildLeftAndDropsNothing`); `pkg/executor`
`AttachPartitionOnline` (`pkg/executor/attach_partition_flow.go`) holds the parent's lock the
same way, through the same `runUnderParentLockThen`, for every step from the proofs to the `ATTACH`,
so a second run on the parent is refused with `TableLockHeldError` before it reads anything
(`TestAttachPartitionOnlineRefusesASecondRunOnTheSameParent`), and a lost lock while its index
step builds a partitioned table's index drops nothing and names that build's leftovers the same
way (`TestAttachPartitionOnlineNamesWhatItsIndexStepLeftWhenItsLockSessionIsTerminated`); `CreatePartitionOnline`
(`pkg/executor/create_partition_online.go`) runs through the same flow, so the lock also covers
its create of the table before the attach; `pkg/executor` `DropAttachLeftovers`
(`pkg/executor/attach_leftovers.go`) holds it through the same `runUnderParentLock` while it
lists a stopped attach's leftovers again and drops them, so it is refused with
`TableLockHeldError` while a run holds the parent and drops nothing
(`TestDropAttachLeftoversRefusesAParentWhoseLockAnotherSessionHolds`).
*Source:* Spirit `pkg/dbconn/metadatalock.go` (stated pool invariants). This resolves the
mutual-exclusion gap called out in the validation review.

### LK-2 — Exactly one `ACCESS EXCLUSIVE` window, and every strong lock is bounded

The cutover swap is the only `ACCESS EXCLUSIVE` acquisition on a table in the happy path, and **every**
strong-lock acquisition (swap, catalog flips, trigger install if trigger capture is ever built) runs under
`lock_timeout` + bounded retry/backoff so the engine never sits at the head of the lock queue
([mysql-vs-postgresql § the lock queue](mysql-vs-postgresql.md#why-ddl-is-dangerous-the-lock-queue)).
**Exception policy required:** `CREATE INDEX CONCURRENTLY` and `REINDEX CONCURRENTLY` wait on
other transactions via lock waits that a naive `lock_timeout` cancels — leaving an `INVALID`
index — so they get their own wait policy rather than the blanket timeout: no per-lock timeout,
with either one overall server statement deadline or a caller-owned cancellable context as the
statement's only bound. In caller-owned mode the executor refuses a non-cancellable context, so
the client call is bounded by construction; the server statement is not — it runs with
`statement_timeout` off and stops only on a cancel request, so a client that dies without
cancelling leaves it running until `Tracker.CancelBuild` or an operator's `pg_cancel_backend`
stops it. `VALIDATE CONSTRAINT` is different in kind: its cancellation is
transactionally clean (the constraint simply stays `NOT VALID`; no debris), so the sequence
executor's validate class deliberately keeps a bounded per-lock timeout — queueing behind a
conflicting lock holder must not stall a sequence for the whole scan budget — while the scan
itself runs under its own generous overall budget. `DETACH PARTITION ... CONCURRENTLY` follows
the bounded rule, not the concurrent-build exception: `lock_timeout` bounds each lock wait, its wait
for older transactions included, and `statement_timeout` the whole statement. The debris a
cancelled wait leaves is a detach-pending partition, which the server keeps consistent (reads
through the table leave it out, rows in its range are refused) and the executor detects from
`pg_inherits.inhdetachpending` and finishes with `DETACH PARTITION ... FINALIZE` when the same
statement runs again, so the bound costs a rerun rather than an unrecoverable state; a detach the
server finished after its client went away leaves the partition a table of its own with the
table's columns, which the rerun reports as `already_detached` without running anything, from catalog reads in one read-only snapshot that take no lock (`pkg/executor/detach_partition_done.go`; `TestRunSequenceReportsATableWithTheParentsColumnsAsAlreadyDetached`, `TestRunReportsAPartitionItDetachedAsAlreadyDetachedOnARerun`). *Enforced:* every DDL execution path in the
native and copy-and-swap executors; before a native step, a create step that adds a foreign key, a table drop,
an attach proof's `ADD` or `DROP` of its CHECK, or the online `ATTACH PARTITION` itself
(`pkg/executor/attach_proof.go`, `pkg/executor/attach_partition.go`, and the flow that composes
them, `pkg/executor/attach_partition_flow.go`, whose index step's `USING INDEX` and foreign key
step's `ADD ... NOT VALID` request their locks under `lock_timeout` without this wait), or the online
partitioned retype's swap (`pkg/executor/partitioned_retype_swap.go`: its one `ACCESS EXCLUSIVE`
window on the tree is a bounded native attempt whose transaction drops the partitioned indexes,
runs the `ALTER`, and attaches the copies, and rolls back when the statement rebuilt or dropped an
index it must keep, so the window builds no index; it refuses a partition's own index the `ALTER` would
rebuild before the first copy and again under the lock (`pkg/executor/partitioned_retype_partition_indexes.go`;
`TestRetypeSwapRefusesAPartitionIndexAddedAfterTheCopies`), and the one scan it can hold is the `ALTER`'s
check of a validated `CHECK` on the column against every row, which a relabel on a plain table runs
too, under the attempt's `statement_timeout`;
`TestRetypePartitionedColumnRollsBackARetypeThatRebuildsTheCopies`) first requests its lock, it waits outside the lock queue while a reader or writer that has held a conflicting
lock on a table the step locks, across two reads of `pg_locks`, keeps holding it, for at most
`RetryPolicy.HolderWait` (30 s in `DefaultRetryPolicy`), one deadline bounding the wait and its reads, then
requests its lock under its lock budget once the holder is gone, and ends without requesting it, with
`executor.LingeringHolderError`, when the holder is still there, so the wait adds at most `HolderWait` to the bound
and never queues a step behind a holder it outlasted (`pkg/executor/lock_holder_wait.go`;
`TestExecuteNativeWaitsOutsideTheLockQueueWhileAReaderHoldsTheTable`,
`TestExecuteNativeEndsWithoutQueueingWhenAReaderOutlastsTheWait`); `pkg/schemachange.Cutover` waits
the same way, through `executor.AwaitAccessExclusive`, before each attempt, for at most the attempt's
`lock_timeout`, while a reader or writer holds the source or the shadow, and an attempt whose holder
outlasts the wait requests no lock, then takes `ACCESS EXCLUSIVE` on the
source and the shadow in one `LOCK TABLE` under the transaction's `lock_timeout`, and on a
lingering holder, `lock_not_available`, or `deadlock_detected` rolls back and retries after a linearly growing
backoff for a bounded number of attempts (`CutoverOptions.LockAttempts`, `LockBackoff`), then
returns `ErrLockRetriesExhausted` with the source still live, naming the last holder
(`TestCutoverWaitsOutsideTheLockQueueUntilAReaderLetsGo`,
`TestCutoverStopsWithoutRequestingItsLockWhenAReaderOutlastsEveryAttempt`, and the maintenance-lock
held-then-released and never-released tests). The bound itself is checked before any attempt:
`CutoverOptions.validate` refuses more than `MaxLockAttempts` attempts and a `lock_timeout` whose
two waits, on the source and on the shadow in the one `LOCK TABLE`, would not fit inside the
swap's `statement_timeout`, which would end the attempts unretried, and
`migrate.CopySwapOptions.validateCutover` and the CLI's `validateCutoverBudget` refuse the same
budget before any connection (`TestCutoverOptionsValidateRefusesUnboundedBudgets`,
`TestCopySwapCutoverBudgetsAreBounded`, `TestCutoverBudgetFlagsRefuseAnUnboundedBudget`). A live
`Runner` first waits for no reader or writer
to hold either table while its capture still applies the stream, for at most the attempts' lock
timeouts and backoffs together, and stops before its row says `cutover` with
`executor.LingeringHolderError` when a holder outlasts that
(`pkg/schemachange/cutover_holder_wait.go`; `TestHolderWaitWindowIsTheCutoversWholeRetryWindow`,
`TestRunnerStopsALiveCutoverWithoutQueueingWritesBehindAReader`,
`TestRunnerCutsOverOnceAReaderEndsMidWait`); `pkg/migrate` hands a copy-and-swap run's one
`CopySwapOptions.LockTimeout` (the CLI's `--lock-timeout`) to every step that locks the source,
the shadow, or the retained source — the shadow build, the write fence, each copy, verification,
and flush transaction, the gate, the inspections, the shadow's `ANALYZE`, each cutover attempt, and
the old-table drop — and refuses one not shorter than half those steps' `statement_timeout` before
anything is read, so a lowered budget bounds the old-table drop as it bounds the swap
(`TestCopySwapLockTimeoutReachesEveryStep`,
`TestCopyAndSwapOldTableDropGivesWayWithinTheRunsLockTimeout`), and each `Runner` step sets that
budget for its own transactions rather than a default or the pool's
(`TestRunnerQuiescedStepsTakeTheRunsLockTimeout`, `TestRunnerCommittedSwapStepsTakeTheRunsLockTimeout`,
`TestRunnerDiscardStepsTakeTheRunsLockTimeout`, `TestRunnerDiscardGoneStepsTakeTheRunsLockTimeout`,
`TestRunnerLiveStepsTakeTheRunsLockTimeout`); `pg-sprite discard` hands its
`--lock-timeout` to the `Runner` as `RunOptions.Shadow.LockTimeout`, the bound of each of
`Discard`'s and `DiscardGone`'s `ACCESS EXCLUSIVE` drops — the shadow drop and the write fence
removal, recorded or left without a row — and refuses one not shorter than their
`statement_timeout` before anything dials (`TestDiscardLockTimeoutReachesTheDrops`,
`TestDiscardRefusesALockTimeoutNoShorterThanTheStatementTimeout`,
`TestDiscardShadowDropGivesWayWithinItsLockTimeout`); `Discard`'s write fence removal requests
its `ACCESS EXCLUSIVE` on the source only after waiting outside the lock queue, as each cutover
attempt does, for a reader or writer of the source to leave, and a holder that outlasts the wait
stops the discard before the lock is requested; a holder of a stronger mode, or a reader arriving
after the wait's last look, meets the request under the lock timeout alone
(`pkg/schemachange/runner_discard_holder_wait.go`;
`TestRunnerDiscardStopsWithoutQueueingWhenAReaderOutlastsTheWait`,
`TestRunnerDiscardTakesTheFenceOffOnceAReaderLeavesWithinTheWait`,
`TestRunnerDiscardGivesWayToAHolderTheWaitDoesNotCover`,
`TestDiscardFenceRemovalWaitsOutsideTheQueueForItsLockTimeout`,
`TestDiscardOfAnUnrecordedFenceWaitsOutsideTheQueueForItsLockTimeout`); a `--restart`'s fence
removal and the unwind after a failed first save request that lock at once, bounded by the lock
timeout alone; the shadow drop does not wait, since it locks nothing of the source's; in `pkg/copier` and `pkg/checksum`, every statement on the caller's
pool — chunk copy, resume clear, progress measurement, chunk cut, digest, repair — runs inside a
transaction that sets its own `lock_timeout` and `statement_timeout` before reading, so a pool
built without `pkg/dbconn`'s session defaults still bounds every lock wait (a cut queued behind
`ACCESS EXCLUSIVE` on a raw pool ends at the copier's lock timeout). `pkg/dbconn` refuses a
`LockTimeout` or `StatementTimeout` that is neither zero (the default) nor between one
millisecond and 2147483647ms with `ErrInvalidTimeout` before any connection is made, because
PostgreSQL counts these settings in whole milliseconds, reads 0 as no timeout, and holds at most a
32-bit count; its session read-back also refuses
a server value of 0 for any requested bound.
The concurrent build's failure verdict runs on a reserved session that observers must not
disturb: `Tracker.Progress` reads the build's progress on that session detached from the
observer's context and under its own deadline, set above `pkg/dbconn`'s default
`statement_timeout` so a slow read ends server-side with the session intact, because a context
that ends mid-query closes the connection; `Tracker.CancelBuild` signals the same way.
The online attach's index step hands the run's tracker to each concurrent build it starts, the
plain index builds of `pkg/executor/attach_index.go`, the key builds of the leaf key step it
reuses (`ensureLeafKeyExcept`), and, on a partitioned table to attach, the partitioned index build,
which reports every partition's statements as the run's step and adds no steps to its total, so a
host driving `AttachPartitionOnlineAsStep` reads the build's
progress and stops it with `Tracker.CancelBuild`; the stopped run fails with the build's invalid
index, which a rerun removes under proof and builds again
(`TestAttachPartitionOnlineReportsAndCancelsAPlainIndexBuildOnTheTracker`,
`TestAttachPartitionOnlineReportsAndCancelsAKeyIndexBuildOnTheTracker`,
`TestEnsureAttachIndexesReportsAPartitionedBuildAsTheRunsStep`). `AddPartitionedKeyAsStep`
hands its tracker to each leaf's key build through the same `ensureLeafKeyExcept`, with the same
outcome (`TestAddPartitionedKeyAsStepReportsAndCancelsALeafBuildOnTheTracker`,
`TestAddPartitionedKeyAsStepReportsOnlyTheLeafBuildThatRuns`).
*Enforced:* `pkg/progress` (`Tracker.Progress`, `progressReadTimeout`;
`TestProgressRunsTheBuildReadDetachedFromTheObserver`,
`TestProgressBuildReadDeadlineOutlastsTheServerStatementTimeout`, and
`TestProgressReadCancelledMidQueryLeavesTheVerdictSessionUsable` in `pkg/executor`);
`pkg/executor/attach_index.go` (`ensureAttachPlainIndex`), `pkg/executor/attach_index_partitioned.go`
(`ensureAttachPartitionedIndex`), and `pkg/executor/partitioned_key_leaf.go`
(`buildLeafKeyIndex`) hand the online attach's tracker to its concurrent builds, and
`pkg/executor/partitioned_key_flow.go` (`ensureLeaves`) hands `AddPartitionedKeyAsStep`'s;
`pkg/executor` `BuildPartitionedIndex` runs every step except a partition's concurrent build in
its own transaction and refuses the step when the session's `lock_timeout` or `statement_timeout`
is 0. Its `ALTER INDEX ... ATTACH PARTITION` holds `ACCESS EXCLUSIVE` on the partition's index
until it commits: `lock_timeout` bounds how long it waits to acquire that lock behind running
statements on the partition, and `statement_timeout` bounds each statement of the brief
transaction, so new statements on that partition are held back for at most the transaction's
statements, from the attach through its read-back and commit
(`TestAttachPartitionLocksThePartitionsIndex` pins the modes it holds on each supported major).
The step first locks the partition `SHARE UPDATE EXCLUSIVE`, which `lock_timeout` bounds the
same way and which also waits behind `VACUUM`, `ANALYZE`, and index builds on that partition.
The leaf step of an online partitioned `PRIMARY KEY` or `UNIQUE` (`ensureLeafKey`, unexported,
also reached through the attach index step in `pkg/executor/attach_index.go` for a plain table to
attach, and through the whole partitioned key build for a partitioned one, whose own
`ADD CONSTRAINT` then holds `ACCESS EXCLUSIVE` on the table and every leaf for one brief transaction
that builds nothing: `TestEnsureAttachIndexesGivesAPartitionedTableThePrimaryKey`)
takes `ACCESS EXCLUSIVE` on one leaf only for `ADD CONSTRAINT ... USING INDEX` on an index already
built concurrently, in a brief transaction under both bounds. A primary key over a column the leaf
allows to be NULL, or whose not-null constraint is `NOT VALID` on PostgreSQL 18, would make that
statement set `NOT NULL` and scan the leaf under the lock, so the step refuses it before it builds
anything (`TestEnsureLeafKeyRefusals/primary_key_over_a_nullable_column`,
`TestEnsureLeafKeyRefusals/primary_key_over_a_NOT_VALID_not-null_column`) and checks the columns
again under the leaf's lock before the statement
(`TestEnsureLeafKeyRefusals/not_null_dropped_before_the_constraint`), both as
`partitioned-key-nullable-column`; a writer to the leaf keeps committing through the whole step
(`TestEnsureLeafKeyWritersKeepCommitting`). `AddPartitionedKey` then runs the parent's plain
`ADD CONSTRAINT`, which takes `ACCESS EXCLUSIVE` on the parent and every leaf, in one brief
transaction: the step's own `LOCK TABLE` on the tree takes those locks first under
`lock_timeout`, the step defers to another pass a leaf no leaf step covered (the statement would
build its index under the lock), and after the statement it reads back that every leaf's adopted
constraint is the one its leaf step recorded on the same index OID, rolling back with an invariant
violation otherwise, so the window only changes the catalog, and the proof and the read-back read
every leaf in a fixed number of statements, so the number of statements, and of round trips,
under the lock does not grow with the number of partitions (the lock itself and each read still
cover every partition); a primary key over a column the parent allows to be NULL is refused before any leaf is
touched and again under the tree's lock, a NOT VALID not-null constraint (PostgreSQL 18) counting
as allowing NULL (`TestAddPartitionedKeyParentStepFailsClosed`, `TestAddPartitionedKeyParentStepJudgesEveryLeaf`,
`TestAddPartitionedKeyParentStepRefusesChangesSinceTheLeafSteps`,
`TestAddPartitionedKeyParentStepRoundTrips`, `TestAddPartitionedKeyParentStepLocks`,
`TestAddPartitionedKeyPrimaryKeyOnline`,
`TestAddPartitionedKeyRefusals/a_primary_key_over_a_column_the_parent_allows_to_be_NULL`).
Each sub-partitioned partition, deepest first, takes the same step before the parent's: its own
plain `ADD CONSTRAINT` adopts the constraints of the partitions directly under it in one brief
transaction that first takes `ACCESS EXCLUSIVE` on it and every partition under it, under
`lock_timeout`, and builds nothing, so a run takes one such window for each sub-partitioned
partition and one for the parent (`TestAddPartitionedKeyThroughSubPartitionedPartitions`,
`TestAddPartitionedKeyResumesFromAKeyedSubPartition`).
The leaf step of an online partitioned `FOREIGN KEY` (`ensureLeafForeignKey`, unexported) runs
the leaf's `ADD FOREIGN KEY ... NOT VALID` in a brief transaction under both bounds: it holds
`SHARE ROW EXCLUSIVE` on the leaf and then on the referenced table, the order the server's own
statement takes them, and scans nothing; its `VALIDATE CONSTRAINT` holds `SHARE UPDATE EXCLUSIVE`
on the leaf and `ROW SHARE` on the referenced table under the caller's `ValidateBudget`
(`TestLeafForeignKeyStatementsLockModes`,
`TestEnsureLeafForeignKeyTakesTheLeafBeforeTheReferencedTable`,
`TestEnsureLeafForeignKeyAddGivesUpAtTheLockBudgetBehindAWriter`,
`TestEnsureLeafForeignKeyValidateGivesUpAtItsLockTimeout`); a leaf step of the online partitioned
`FOREIGN KEY` the server cancels to break a deadlock rolls back as
`partitioned-foreign-key-deadlocked`, and a rerun resumes at that leaf
(`TestAddPartitionedForeignKeyLeafStepDeadlock`).
The online attach's foreign key step runs the same leaf step on a table to attach; on a partitioned
one from PostgreSQL 18 its `ADD` recurses and holds `SHARE ROW EXCLUSIVE` on every partition of the
table for the brief transaction, and its one `VALIDATE` scans every partition under one
`ValidateBudget.Overall`. Before 18 it runs the partitioned foreign key build below on the table
instead, which reports every statement to the run's tracker as the run's step
(`TestEnsureAttachForeignKeysReportsAPartitionedBuildAsTheRunsStep`).
The online partitioned `FOREIGN KEY` (`AddPartitionedForeignKey`) takes `SHARE ROW EXCLUSIVE` on
one leaf and then on the referenced table only for the leaf's `ADD FOREIGN KEY ... NOT VALID`, in a
brief transaction under both bounds; the leaf's `VALIDATE CONSTRAINT` scans under `SHARE UPDATE
EXCLUSIVE`, bounded by the caller's `ValidateBudget`, while writers keep committing
(`TestEnsureLeafForeignKeyValidatesUnderAnOpenWriter`, `TestAddPartitionedForeignKeyOnline`). The
parent's plain `ADD FOREIGN KEY` takes `SHARE ROW EXCLUSIVE` on the parent and every leaf, and
`ACCESS EXCLUSIVE` on the referenced table, in one brief transaction: the step's own `LOCK TABLE`
takes the tree's locks first under `lock_timeout`, a leaf no leaf step covered defers the statement
to another pass (it would validate that leaf under the locks), for a bounded number of passes
(`TestAddPartitionedForeignKeySettlesAPartitionCreatedMidRun`,
`TestAddPartitionedForeignKeyRunsOutOfPasses`), and after the statement the step
reads back that every leaf's adopted foreign key is the one its leaf step validated, under the
same OID, rolling back with an invariant violation otherwise
(`TestAddPartitionedForeignKeyParentStepLocks`, `TestAddPartitionedForeignKeyParentStepFailsClosed`);
the proof and the read-back read every leaf in a fixed number of statements, so the window under
those locks does not grow in statements with the number of partitions
(`TestAddPartitionedForeignKeyParentStepRoundTrips`), and a step the server cancels to break a
deadlock rolls back as `partitioned-foreign-key-deadlocked`, which a rerun gets past
(`TestAddPartitionedForeignKeyParentStepDeadlock`). A sub-partitioned partition's step is the same
step applied to that partition, its `LOCK TABLE` taking the partition and every partition under it
first, and its proof and read-back covering the partitions directly under it
(`TestAddPartitionedForeignKeyThroughSubPartitionedPartitions`,
`TestAddPartitionedForeignKeySettlesAPartitionCreatedUnderASubPartition`,
`TestAddPartitionedForeignKeySubPartitionChangedAfterItsStep`,
`TestAddPartitionedForeignKeySubPartitionLockDeadlock`).
The online attach's proof and constraint steps hold `ACCESS EXCLUSIVE` on the table, and, for a
partitioned table, on every partition below it, which the wait outside the lock queue watches too,
only for three catalog-only statements, each in a brief transaction under the pool's `lock_timeout` and
`statement_timeout` and each requested only after the wait outside the lock queue above: a proof's
or the `NOT NULL` helper's `ADD CONSTRAINT ... CHECK ... NOT VALID`, which scans nothing
(`pkg/executor/attach_proof.go`), each column's `SET NOT NULL`, which runs only once the validated
helper proves the column holds no `NULL`, so it skips its scan
(`pkg/executor/attach_constraints.go`), and the `DROP CONSTRAINT` of a proof or the helper
(`pkg/executor/attach_proof_drop.go`, which `DropAttachLeftovers` in
`pkg/executor/attach_leftovers.go` drops through too); the scan is the `VALIDATE CONSTRAINT`'s, under
`SHARE UPDATE EXCLUSIVE` and the caller's `ValidateBudget`
(`TestEnsureAttachProofAddStopsOnItsLockBudget`, `TestEnsureAttachProofWaitsOutALongReaderBeforeItsAdd`,
`TestEnsureAttachProofValidateStoppedOnItsLockBudgetResumes`, `TestDropAttachProofWaitsOutALongReader`,
`TestEnsureAttachConstraintsWaitsOutALongReaderBeforeSetNotNull`,
`TestEnsureAttachConstraintsValidatesOneHelperForThreeNotNullColumns`,
`TestEnsureAttachProofWaitsOutALongReaderOfANestedLeaf`). On a partitioned table each of those
statements locks every partition, so its hold grows with the number of partitions.
A commit on a server that waits for synchronous standbys holds the step's locks until a standby
confirms it. PostgreSQL turns `statement_timeout` off before it finishes the transaction, so no
server timeout ends the wait; a cancel ends it, but only after the commit is durable on the primary,
so the change stands and may not have replicated. Therefore a native step, an accepted blocking step, a
blocking index drop, a table drop, a row security change, and each cutover swap attempt read `synchronous_standby_names`,
`synchronous_commit`, and `pg_stat_replication` in their own transaction before their first lock, and are
refused with `executor.SynchronousStandbyMissingError` (`synchronous-standby-missing`) when fewer
synchronous standbys are connected than each commit waits for, or when the role cannot see whether
they are synchronous. The check is one sample taken before the first lock, so a standby that
disconnects after it still leaves the commit waiting (`pkg/executor/sync_standby.go`;
`TestExecuteNativeRefusesWhileSynchronousStandbyMissing`,
`TestExecuteNativeRefusesWhenTheRoleCannotSeeTheStandby`,
`TestExecuteNativeRunsWithSynchronousStandbyConnected`,
`TestCutoverRefusesWhileSynchronousStandbyMissing`).
A transaction the executor opens and then abandons, on a stop or a refusal, or ends as a preview,
rolls back through `dbconn.RollbackBounded`, the one bound on a transaction's rollback after a stop, and so does every
copy-and-swap and checkpoint transaction that holds more than `ACCESS SHARE`: each cutover swap
attempt, the old-table drop, the shadow drop and `DiscardGone`'s drop of the recorded shadow, the
write fence's install and drop, the shadow build and the shadow's `ANALYZE`, each copy chunk and
resume clear, each verification repair, each flush, the abort of a flush or verification
transaction whose guard fails, the cutover drain's WAL marker, which runs while the swap holds its
lock, and the checkpoint table's `Ensure`, `Save`, and `Delete`. The rollback runs on a context detached from the stop, so it still reaches the server, and
capped at `dbconn.RollbackTimeout` (5 s, which the executor's `sessionCleanupTimeout` is defined
as), so a network that stops delivering cannot hold the caller, or the step's lock on a live
session, past the stop. A rollback the cap ends closes its connection, and the pool destroys it
rather than reuse it. The cap bounds the client's wait, not the server's hold: a server that never
hears the session close keeps its locks until it does. A drop whose `DROP TABLE` or `DROP TRIGGER`
is its last statement takes its `ACCESS EXCLUSIVE` there, and a stop after it fails the `COMMIT`, on
which pgx closes the connection rather than roll back, so the bound matters for a stop before it
(`pkg/dbconn/rollback.go`;
`TestSwapStoppedUnderItsLockRollsBackWithinTheCap`,
`TestDrainWALMarkerStoppedBeforeItsMarkerRollsBackWithinTheCap`,
`TestDropOldTableStoppedUnderItsLockRollsBackWithinTheCap`,
`TestDropWriteFenceStoppedUnderItsLockRollsBackWithinTheCap`,
`TestDropShadowStoppedBeforeItsDropRollsBackWithinTheCap`,
`TestDropRecordedShadowStoppedBeforeItsDropRollsBackWithinTheCap`,
`TestAcceptedBlockingStoppedUnderItsLockRollsBackWithinTheCap`,
`TestBlockingPartitionedIndexDropStoppedUnderItsLockRollsBackWithinTheCap`,
`TestUnfinishedPartitionedIndexDropStoppedUnderItsLockRollsBackWithinTheCap`,
`TestDropTableStoppedUnderItsLockRollsBackWithinTheCap`,
`TestRefreshTableStatisticsStoppedRollsBackWithinTheCap`,
`TestOptimisticAttemptStoppedRollsBackWithinTheCap`,
`TestRollbackBoundedGivesWayWhenTheRoundTripStalls`,
`TestExecutorRollsBackOnlyThroughRollbackBounded`).
*Source:* [design-principles](design-principles.md#correctness-and-safety), [mysql-vs-postgresql](mysql-vs-postgresql.md#why-ddl-is-dangerous-the-lock-queue);
CIC exception from the validation review.

### LK-3 — Pending work is claimed exactly once, and Wait means finished

For the parallel copier/applier: a pending-work entry is **claimed** by removing it from the
pending set **and** incrementing an in-flight counter **in the same critical section** — exactly
one path (success, error, or cancellation cleanup) can claim an entry, so its completion callback
runs exactly once. The claimer invokes the callback **without** holding the lock (callbacks may
be slow or re-enter the applier). `Wait()` returns only when the pending set is empty **and** the
in-flight counter is zero — it can never return while a callback is still running. *Enforced
today (client side):* `pkg/copier` `Copier.Run` returns only after every worker has exited, so the
copier holds no chunk transaction and a caller that then checkpoints `Position().Watermark`
records only committed work; a chunk whose transaction did not commit stays in `InFlight`, so its
keys never read as landed (cancellation and lock-loss tests pin one chunk mid-insert and assert
the pinned chunk, and only it, remains in flight), and a `Run` that ends without error with chunks
still in flight, or a worker landing a chunk the ledger had not in flight, refuses as
`copy-chunks-in-flight`, a typed `copier.RefusalCause`. The server side is bounded separately: a
cancelled chunk's statement keeps running on the server until it finishes or hits the
transaction's `statement_timeout` (LK-2), and only then is its transaction rolled back, so Run's
return does not mean the server has finished with the chunk. *Planned enforcement:* applier
concurrency structure. *Source:* Spirit `pkg/applier/single_target.go` +
`sharded.go` ("Completion invariant", block/spirit#765).

### LK-4 — An ambiguous cutover outcome is resolved by inspection, never assumed

If the connection drops mid-swap (around `COMMIT`), the engine must determine from the catalog
**which table now bears the source name** before retrying or reporting — never assume the rename
did or didn't commit. PostgreSQL's transactional DDL makes the swap itself atomic, but the
*client's knowledge* of the outcome is not. Retries of the cutover must be written against this
ambiguity. *Enforced:* `pkg/schemachange.Cutover` — a swap attempt that ends in a lost connection
(the server's `admin_shutdown`/`crash_shutdown`, a connection-exception SQLSTATE, a network
error, an EOF, or a connection pgx reports as closed), in a `COMMIT` the server did not answer
with a rollback (anything but `pgx.ErrTxCommitRollback` or a server error of severity `ERROR`
outside those connection codes and `statement_completion_unknown`, so a session-ending `FATAL`
and an error shape the list above does not know are unknown at `COMMIT`), or in
the caller's context ending is never
retried or reported until the outcome is known: the attempt's backend, which may still be
deciding inside `COMMIT`, is first followed to its exit under a context the caller's
cancellation no longer governs, bounded by the
attempt's own `lock_timeout` plus `statement_timeout`, and a backend still present at that bound
is refused as `cutover-outcome-ambiguous` rather than read around; then a fresh connection reads
the catalog the way `pkg/schemachange.InspectSwapped` does — the two share one read, and that
read owns its own preconditions: it refuses as `cutover-outcome-ambiguous` while any other
backend holds `ACCESS EXCLUSIVE` on either relation the proof names, since a swap whose `COMMIT`
is still deciding holds both until its outcome is visible, so neither path can answer from a
catalog the commit has not reached; the lost-attempt path additionally follows its own backend
first, the resume path has no backend to follow and relies on the guard alone — which OID bears
the source name: the shadow's OID is reported as the committed swap it was, its `SwappedTable`
re-derived from what
the swap left behind, the source's OID as a rollback carrying the connection error, and any
other state — no relation, or one the build never proved — is refused as
`cutover-outcome-ambiguous`. The lost-attempt path's read is bounded by the same
`lock_timeout` plus `statement_timeout`, and a read that fails or reaches that bound is refused
as `cutover-outcome-ambiguous` too, never as a rollback
(`TestResolveUnknownOutcomeRefusesACatalogReadThatFailed`,
`TestReadOutcomeEndsWhenTheServerStopsAnswering`). The resume path honours the same rule from the other side: a
checkpoint row in `cutover` is refused by `InspectResume` and `Reconciler.Reconcile` as
`resume-row-cutover` before any slot is touched, since only `InspectSwapped` can say which
table bears the source name, and a reconcile that dropped the slot or recopied the shadow
behind a committed swap would be acting on a live table; the `Runner` writes the row
to `cutover` before it calls `Cutover`, and on resume hands a `cutover` row to `InspectSwapped`
first, continuing at `DropOldTable` on a committed swap (a live run's, with its slot gone, its
publication left, or its slot standing: `TestRunFinishesALiveRunsCommittedSwapWithoutDecoding`,
`TestRunFinishesALiveRunsCommittedSwapWhosePublicationOutlivedIt`,
`TestRunFinishesALiveRunsCommittedSwapWhoseSlotOutlivedIt`) and back through verify and gate on
`ErrNotSwapped` — a live run writes such a row back to `catching_up` before it reads its slot,
so the resume inspection never meets a `cutover` row whose swap is known to have rolled back.
A restart (`RunOptions.Restart`) or a discard (`Runner.Discard`) answers a `cutover` row the
same way before it discards anything: `Runner.refuseSwappedRestart` hands the row to
`InspectSwapped`, refuses a committed swap — or one whose retained source is already gone — as
`restart-swap-committed`, refuses any other answer with that answer's own cause, and discards
the row only on `ErrNotSwapped` (refuses-a-committed-swap,
refuses-a-cutover-row-the-catalog-does-not-answer-cleanly, discard-refuses-a-row-whose-swap-committed
tests).
Every attempt the
catalog shows rolled back — a lock timeout, a drain error, a refusal inside the transaction, or
a lost connection the inspection resolved — is reported wrapping `ErrCutoverRolledBack`, so a
caller distinguishes "the source is still live, retry is safe" from an unresolved outcome
without reading the catalog itself (terminated-backend test; commit-the-client-never-heard-of
test; context-ends-during-commit test; backend-still-running test; three-catalog-state
inspection test). The native bounded attempt — the optimistic run, every brief and
`VALIDATE CONSTRAINT` sequence step, and each greenfield create step — does not inspect, but it
honours the same rule from the reporting side: a `COMMIT` that did not return success (a lost
connection, a failover, the caller's context ending mid-commit) is returned as
`executor.CommitOutcomeUnknownError`, code `commit-outcome-unknown`, never as a rolled-back
failure, and the validate step's cancellation corroboration leaves it untouched. The failed
verdict then lists only the steps before it as committed, says the outcome is unknown, and names
the table to inspect (`TestExecuteNativeTypesALostCommitAsOutcomeUnknown`,
`TestRunSequenceTypesALostCommitMidSequenceAsOutcomeUnknown`,
`TestRunReportsALostCommitAsAnUnknownOutcome`, `TestFailureVerdict`,
`TestCorroborateValidateCancel`). *Source:* Spirit's cutover
(`information_schema` inspection on dropped connection,
[Spirit README](https://github.com/block/spirit#cut-over-and-cleanup)).

### LK-5 — An index is dropped only by proven identity, under the lock that excludes its builder

pg-sprite removes an invalid index only when it has **proved** the entry is abandoned debris,
and a proof is a statement about an identity (`pg_class.oid`), never about a name: the same
name can be occupied by a different entry between any two observations. The proof rests on
`SHARE UPDATE EXCLUSIVE` on the index's table — the lock every concurrent index command
(`CREATE`, `DROP`, `REINDEX … CONCURRENTLY`) holds for its whole life, so holding it proves no
build of *any* index on the table is in flight, including one this role cannot observe.
Under that lock, in the same transaction, the executor re-verifies the candidate by OID
(still under the observed name, still invalid, still on the target table by OID, schema and
the table name the statement gave — a rename keeps the OID but the statement no longer names
the table — still an index the server will drop concurrently, no visible builder) and renames it to a
**quarantine name derived from its OID** — the only mutation the lock licenses. Any
disagreement between the unlocked observation and the locked re-check fails closed
(`ErrTargetIdentityChanged` when the table's identity moved, `ErrAbandonmentUnproven`
otherwise) and mutates nothing. The subsequent `DROP INDEX CONCURRENTLY` — which cannot run
inside the locking transaction — targets only quarantine names, re-verifies the same facts
by OID immediately before it, and trusts the server's success only once the OID is gone.
A valid index is never a candidate; an invalid index on a partitioned table, an index
partition, or a constraint's index is never a candidate (the server will not drop it
concurrently, so the rename would strand it). Every lock the recovery takes is bounded, and
the proof's lock, every drop, and the requested build share **one** overall budget, so a
recovery over k quarantined entries costs at most the budget, not (k+1) budgets.
The declarative diff leans on this proof without performing it: when desired names an index
whose live entry is an unfinished build, `diff` plans the `create-index` alone and never a
drop, knowing the create cannot run as-is against the occupied name, and says so with an
`invalid-index-rebuild` advisory on the plan report. The plan completes only
through this invariant's proven removal — `RebuildAbandonedIndex`, or `DropAbandonedIndex`
when the name must be cleared without completing the plan — or through an operator
following the runbook; a plain `CREATE INDEX` on the occupied name fails as a duplicate
relation, and the concurrent build path refuses it by proof rather than drop by name.
One removal of a partitioned table's invalid index is not debris recovery and so is not
excluded above: a partitioned **unique** index build stopped by a partition's rows drops
the parent's `ON ONLY` index it created or resumed in that run, with each sub-partitioned
partition's unattached `ON ONLY` index, because PostgreSQL copies a partitioned table's
index onto every partition created later as a valid unique index. The same proof standard
holds: in one transaction, under `ACCESS EXCLUSIVE` on the whole tree bounded by
`lock_timeout` (LK-2) — the lock the plain drop takes anyway, held before any index so the
drop cannot hold an index while waiting for its table — each index is re-read by OID and
must still be the relation the run checked (same name, table, printed definition, a
partitioned index, invalid, attached to nothing, backing no constraint), and every index
attached under it must carry the name the build derives for its partition, so an index the
build adopted from a partition, which the drop would take with it, refuses the unwind; the
plain `DROP INDEX` names each one, and the transaction commits only once every proven OID is
gone. The failed partition's own invalid index goes through the recovery above. Whatever it
cannot prove or lock stays, and is named in `PartitionedIndexUnwindError.Remaining`.
A stopped unique build removes, with the same proof and drop, only its own `ON ONLY`
indexes that no index is attached under, bounded as LK-2 requires
([a stopped unique build](partitioned-index-build-design.md#a-stopped-unique-build)).
Every drop after a stop of `BuildPartitionedIndex` first proves, in its own transaction, that
the table's advisory lock is held by the run's lock session (LK-1), and so does the online
attach's, after its index step's partitioned build stops, for the attach's lock on the parent
(`TestAttachPartitionOnlineDropsTheTablesUniqueIndexWhenItsBuildIsStopped`); a lock it cannot prove,
or one already reported lost, drops nothing, and a lost lock's error names what the run left
as `PartitionedIndexLockLostError.Leftovers`.
The one invalid index the diff does drop is a partitioned table's unfinished build's
leftover the desired file no longer declares (`unfinished-partitioned-index-drop`), proven
not building under the table's advisory lock and `ACCESS EXCLUSIVE` and re-read by OID
immediately before the plain `DROP INDEX`
([rule](partitioned-index-build-design.md#rolling-back-an-unfinished-build)). `migrate
--alter` takes the same drop for the plain `DROP INDEX` of such an index, with the
definition read from the live catalog just before in place of the planned one. A plain
table's invalid index is still never dropped by the diff.
*Enforced:* `pkg/executor` recovery (`recoverAbandonedIndex`, shared by both entry points
`RebuildAbandonedIndex` and `DropAbandonedIndex`): locked re-verification and rename,
pre-/post-drop OID checks, droppability predicate, shared-budget accounting, with
stale-observation tests that alter the catalog between observation and lock on a real
database; the unwind in `pkg/executor/partitioned_index_unwind.go` (`proveUnwindRoot`,
`removeUnwindRoots`), with
`TestBuildPartitionedIndexRemovesAUniqueBuildStoppedByDuplicateRows`,
`TestBuildPartitionedIndexRemovesTheUnattachedIndexOfASubPartitionedPartition`,
`TestBuildPartitionedIndexNamesWhatRemainsWhenItsUnwindIsLockedOut`, and
`TestBuildPartitionedIndexKeepsTheParentOverAnAdoptedIndex`; the cancel cleanup in
`pkg/executor/partitioned_index_cancel.go` (`cancelCleanup`, on `cleanupContext` in
`pkg/executor/partitioned_lock.go`), with
`TestBuildPartitionedIndexDropsTheParentItCreatedWhenCancelled`,
`TestBuildPartitionedIndexCancelCleanupGivesWayToAHeldLock`,
`TestBuildPartitionedIndexBuildsValidOnARerunAfterACancel`, and
`TestBuildPartitionedIndexFinishesItsDataFaultUnwindWhenCancelled`; the same cleanup after an
outside cancel, with
`TestBuildPartitionedIndexDropsTheParentItCreatedWhenItsBackendIsCancelled`,
`TestBuildPartitionedIndexExternalCancelCleanupGivesWayToAHeldLock`, and
`TestBuildPartitionedIndexBuildsValidOnARerunAfterAnExternalCancel`; its in-transaction lock
proof, with `TestCancelCleanupDropsUnderTheProvenTableLock`,
`TestCancelCleanupDropsNothingWhenItCannotProveTheTableLock`, and
`TestCancelCleanupDropsNothingOnceTheTableLockIsLost`; and
`DropUnfinishedPartitionedIndex` for a partitioned table's leftover, with held-lock,
visible-builder, turned-valid, and replica identity refusal tests that drop nothing, and the
same stops through `migrate.RunDesired` (`dropPlannedUnfinishedPartitionedIndex`,
`plannedUnfinishedPartitionedIndexDrop`), with
`TestRunDesiredStopsTheUnfinishedPartitionedIndexDropOfAnIndexThatTurnedValid`,
`TestRunDesiredRefusesTheUnfinishedPartitionedIndexDropOfAReplicaIdentityIndex`,
`TestRunDesiredRefusesTheUnfinishedPartitionedIndexDropWhenTheTableLockIsNotGranted`, and
`TestRunDesiredLeavesAnUnattachedPartitionIndexWhenItDropsTheLeftover`; its imperative front
door, `pkg/migrate` (`GateWithCatalog`, `admitUnfinishedPartitionedIndexDrop`), with
`TestRunDropsAnUnfinishedPartitionedIndexBuildsLeftover`,
`TestRunStopsTheUnfinishedIndexDropWhileTheTableLockIsHeld`,
`TestRunStopsTheUnfinishedIndexDropWhileAPartitionIndexIsBuilding`,
`TestRunStopsTheUnfinishedPartitionedIndexDropOfAnIndexThatTurnedValid`,
`TestRunRefusesTheUnfinishedPartitionedIndexDropOfAReplicaIdentityIndex`,
`TestRunRefusesTheUnfinishedPartitionedIndexDropWhenTheTableLockIsNotGranted`, and
`TestRunKeepsTheBlockingDropRefusalForAValidPartitionedIndex`, and in `internal/cli`
`TestMigrateDropsAnUnfinishedPartitionedIndexBuildsLeftover` and
`TestMigrateStopsTheUnfinishedIndexDropWhileTheTableLockIsHeld`. *Source:*
PostgreSQL's session-level `ShareUpdateExclusiveLock` on the heap for every `CONCURRENTLY`
index command; [invalid-index-recovery](invalid-index-recovery.md).

### LK-6 — A caller-named run lock is held for the whole run, or the run stops

A caller may hand a run an advisory lock key of its own (`migrate.Options.RunLock`,
`migrate --run-lock`), the key an application holds exclusively to change its schema and
shared for work a schema change must not meet. pg-sprite then holds it exclusively for the
whole run itself, with LK-1's connection rules, so the exclusion never rests on a
connection the caller keeps open:

- The key is **one bigint**, taken with the single-argument form
  `pg_try_advisory_lock(bigint)`, the key space the application's
  `pg_advisory_lock(bigint)` and `pg_advisory_lock_shared(bigint)` share; pg_locks shows it
  with `objsubid` 1 and the key's high and low halves in `classid` and `objid`. The
  two-argument form LK-1 uses is a separate key space and would exclude nothing.
- It is held on a **dedicated session** prepared like the table lock's, which passes the
  same session-affinity proof before the key is tried and identifies itself by PID and
  backend start (`dbconn.AcquireRunLock`). The pool's own read of `pg_locks`, scoped to its
  database, must then show the key granted to that session before anything is planned,
  which proves the session reached the database the run works in.
- A held key is **retried, never queued for**: acquisition repeats
  `pg_try_advisory_lock(bigint)` with backoff for the caller's wait, each attempt a short
  statement, because a backend blocked in `pg_advisory_lock` holds a snapshot that a
  `CREATE INDEX CONCURRENTLY` in the same database waits out. A key still held, exclusively
  or shared, when the wait ends is the typed `dbconn.RunLockHeldError` naming every holder
  (PID, `application_name`, mode), which the front doors refuse as `run-lock-held` with
  nothing planned or executed.
- The key is taken **before anything is planned** and released as the run returns.
  The session's keepalive, `Done`, and `Bind` are the table lock's: a lost key cancels the
  statement in flight, and `RunLockSession.Confirm`, read from the pool before each
  planned statement and before a create, stops the run at the next step. A key lost while
  the run held it, or not shown held at release, is an error matching
  `dbconn.ErrRunLockLost` and `ErrInvariantViolation`; an executed outcome becomes failed.
  As under LK-1, the session is never re-established behind the run.

*Enforced today:* `pkg/dbconn` `AcquireRunLock` and `RunLockSession.Confirm`
(`TestRunLockConflictsOnlyWithTheSingleBigintKey`, `TestRunLockWaitsForAHolderThatLetsGo`,
`TestRunLockLossIsReported`), and `pkg/migrate` `holdRunLock`, which `Run`, `RunDesired`,
`RunDesiredEnumType`, `RunDesiredSequence`, `RunDesiredExtension`, `RunDesiredPartitions`, `RunDesiredWithRowSecurity`,
`RunDropTable`, and the atomic row security entry points
(`RunRowSecurity`, `RunReviewedRowSecurity`, `RunReviewedCreateWithRowSecurity`) run under
(`TestRunDesiredRefusedWhileTheRunLockIsHeldExclusively`,
`TestRunRefusedWhileTheRunLockIsHeldShared`, `TestRunDesiredHoldsTheRunLockAndReleasesIt`,
`TestRunDesiredStopsWhenTheRunLockIsLost`, `TestRunDesiredEnumTypeRefusedWhileTheRunLockIsHeld`,
`TestRunDesiredEnumTypeHoldsTheRunLockAndReleasesIt`, `TestRunDesiredSequenceRefusedWhileTheRunLockIsHeld`,
`TestRunDesiredExtensionRefusedWhileTheRunLockIsHeld`, `TestRunDesiredPartitionsRefusedWhileTheRunLockIsHeld`,
`TestRunDropTableRefusedWhileTheRunLockIsHeld`);
`TestEveryDoorHoldsTheRunLockBeforeItExecutes` fails when an exported entry point reaches a
statement without passing through `holdRunLock`. The atomic row security change
confirms the key once more under the table's lock, before its one transaction.
*Source:* LK-1's session rules, applied to a key the caller names.

## Accepted blocking execution (AB)

### AB-1 — Every accepted blocking statement runs under both engine-owned bounds

Every accepted blocking statement runs in one engine-owned session and transaction with an
explicit, non-zero `lock_timeout` and a `statement_timeout` longer than it. Transaction-local
settings override ambient defaults, and an absent, sub-millisecond, or server-unrepresentable
bound — or a statement bound that is not longer than the lock bound, under which the lock
budget could never be the operative bound — is refused before a session is acquired.
*Enforced:* `pkg/executor` (`ExecuteAcceptedBlocking`, and `ExecuteBlockingPartitionedIndexDrop`
for the desired-state drop of a partitioned table's index). *Source:*
[lock-budgeted passthrough](lock-budgeted-passthrough.md#engine-owned-session-and-budgets).

### AB-2 — Lock-budget exhaustion executes nothing

The executor requests the acknowledged table's `ACCESS EXCLUSIVE` lock as a statement of its
own before it submits the DDL, so every way that wait can end — `lock_timeout`, a statement
cancellation of the request, or the caller's context — arrives while nothing has been
submitted and is reported as a lock refusal or the caller's cancellation, never as statement
work. The DDL's own lock requests are then granted at once. An ungranted lock is not retried:
PostgreSQL aborts that transaction, and the executor returns the typed lock-budget outcome.
A materialized view, which `LOCK TABLE` cannot name, is the one target whose statement
acquires its own locks. *Enforced:* `pkg/executor` (`ExecuteAcceptedBlocking` and
`ExecuteBlockingPartitionedIndexDrop`, which requests the parent's lock before it reads the
index again, SQLSTATE `55P03` and `57014` on the lock request). *Source:*
[lock-budgeted passthrough](lock-budgeted-passthrough.md#failure-and-interruption-semantics).

### AB-3 — The acknowledgement names the table the statement locks, resolved from the catalog

An accepted blocking statement executes only when the operator's acknowledgement names,
exactly, the schema-qualified table the statement will lock — the owning table of a named
index (`DROP INDEX`, `REINDEX INDEX`) or the named table itself (`REINDEX TABLE`) — as
resolved from `pg_index` / `pg_class` on the same pool the statement runs on. A mismatched
acknowledgement, an unresolvable relation, or a name that resolves to the wrong kind of
relation (a table where the statement needs an index, or the reverse) is a usage error with
no verdict — each its own typed error — and nothing executes. The acknowledgement is never
inferred from the statement text. The resolution and the execution are separate statements
on the pool, so a concurrent re-pointing of the index name between them is outside what this
invariant guarantees; the design records the window. The statement's scope must also be
exactly that table: a `DROP INDEX ... CASCADE` also drops the objects that depend on the index,
such as a foreign key on another table, so it is not a single-relation statement and the
executor refuses it (`ErrUnsupportedAcceptedBlocking`) before opening a transaction.
*Enforced:* `pkg/migrate`
(`acceptBlocking`, `lockedTable`; `ErrAcceptBlockingMismatch`, built as an
`AcknowledgementMismatchError` by `acceptBlockingMismatch` in `ack_mismatch.go`,
`ErrAcceptBlockingRelationNotFound`, `ErrAcceptBlockingWrongRelationKind`),
`pkg/executor` (`acceptedBlockingIneligibility`), `pkg/statement` (`ParseOne` classifies a
cascading drop as `IndexTargetOther`),
`TestRunAcceptBlockingRejectsFalseAcknowledgements`, `TestAcceptBlockingMismatchNamesTheLockingStatement`, `TestRelationKindMatches`,
`TestAcceptedBlockingAdmission`, `TestExecuteAcceptedBlockingRefusesCascadeDrop`,
`TestExecuteAcceptedBlockingPlainDropOfReferencedIndexIsRefusedByServer`,
`TestExecuteAcceptedBlockingRestrictDropOfReferencedIndexIsRefusedByServer`.
*Source:* [lock-budgeted passthrough](lock-budgeted-passthrough.md#flag-and-front-door).

### AB-4 — Acceptance applies only to an eligible in-process refusal, and to nothing else

The acknowledgement changes the outcome of exactly one thing: a gate refusal whose in-process
proof the eligibility registry marks eligible (RF-8). Every other refusal — an ineligible
gate refusal, a planner refusal, a size-guard or preflight refusal — stands exactly as it
would without the flag — including a `DROP INDEX ... CASCADE`, whose refusal site is the
ineligible one because its scope exceeds the acknowledged table — and a statement the gate
admits runs its normal path. The
acknowledgement is not `--force`: the two cannot be combined, and a dry run reports the
refusal as it stands rather than the accepted execution. It accepts the lock only: an
accepted `DROP INDEX` also needs the destructive acknowledgement (RF-10). The front door requires the
statement budget to be stated on the same command line, because the accepted outage bound is
a decision, not a default. *Enforced:* `migrate.AcceptedRefusal`, `MigrateCmd.Validate`,
`migrate.gateRefusal` (the refusal site), `TestAcceptedRefusal`, `TestAcceptBlockingFlagGrammar`,
`TestMigrateAcceptBlockingLeavesIneligibleRefusalsAlone`,
`TestMigrateAcceptBlockingRefusesCascadeAndKeepsDependentForeignKey`. *Source:*
[lock-budgeted passthrough](lock-budgeted-passthrough.md#flag-and-front-door).

### AB-5 — The accepted outcome is distinguishable from online-safe execution at every surface

A commit through the accepted path is the `executed-without-online-safety` outcome with
`blocking_passthrough: true`, the accepted refusal's reason, class, and safer idiom, the
budgets it ran under, and its own exit code (3). Exit 0 and `executed-natively` remain
exclusive to online-safe execution. Two engine steps that take `ACCESS EXCLUSIVE` are not
accepted statements and end `executed` with exit 0: the partitioned key build's parent step
and the proven drop of an unfinished partitioned index build's leftover ([LK-5](#lk-5--an-index-is-dropped-only-by-proven-identity-under-the-lock-that-excludes-its-builder)).
Each is a catalog change in one transaction bounded by `lock_timeout` and
`statement_timeout`, proven before it runs; the drop's commit then unlinks the dropped
partition indexes' files, which on a tree of very many partitions takes time after the
statement ends. A lock-budget exhaustion on this path is a refusal (AB-2)
and a statement-budget cancellation is a failure with its outcome code; neither carries the
passthrough marker. A transaction the client lost at or after submission is a failure whose
code is `blocking-outcome-unknown` and whose detail says the outcome is unknown and names the
table to inspect — never the "nothing committed" wording of an ordinary rolled-back attempt.
Every acceptance is audited at warn level before execution, regardless of `--debug`.
*Enforced:* `Verdict.WithAcceptedBlocking`, `pkg/migrate` (`acceptBlocking`,
`auditAcceptBlocking`), `internal/cli` exit mapping,
`TestRunAcceptBlockingExecutesEligibleRefusals`, `TestRunAcceptBlockingBoundsTheStatement`,
`TestRunAcceptBlockingReportsAnUnknownOutcomeHonestly`,
`TestMigrateAcceptBlockingRunsDropIndex`, `demo/tour.sh` (`execute_accepted`). *Source:*
[lock-budgeted passthrough](lock-budgeted-passthrough.md#exit-codes).

## Atomic row security (RS)

The [atomic RLS contract](atomic-row-security.md) defines these executor obligations:

| ID | Must hold | Enforcement and test obligation |
| --- | --- | --- |
| RS-1 | Lock the live target before deriving the change; refuse mixed table changes | `ExecuteRowSecurity`; contention and mixed-change tests |
| RS-2 | Policy changes and convergence verification commit together or roll back | `ExecuteRowSecurity`; real DDL fault injection restores original policies |
| RS-3 | Bound lock waits, statements, and the whole attempt | `ExecuteRowSecurity`; lock contention and deadline cancellation |
| RS-4 | Run only admitted, qualified RLS DDL; keep scratch disposable | `RenderRowSecurityChanges` (an existing table) and `RenderRowSecurity` (a created one) from the scratch catalog, and executor readback; qualified-helper, quoted-name, and scratch-cleanup tests |
| RS-5 | Reviewed RLS execution compares the full ordered generated SQL before target DDL, under the target lock for an existing table; a mismatch refuses without target changes | `ExecuteReviewedRowSecurity`, `ExecuteReviewedCreateWithRowSecurity`; `TestReviewedRowSecurityRechecksAfterLockWait`, `TestReviewedRowSecurityRefusesDifferentSequences`, `TestReviewedRowSecurityRefusesAnEditToAPolicyThePlanKept`, `TestReviewedRowSecurityRefusesAfterAConcurrentCommentEdit`, `TestExecuteReviewedCreateWithRowSecurityRefusesADifferentSequence`, `TestExecuteReviewedCreateWithRowSecurityRefusesATableThatNowExists` |
| RS-6 | A table created with row security commits together with its RLS or not at all | `ExecuteCreateWithRowSecurity`; `TestExecuteCreateWithRowSecurityNeverExposesTheTableWithoutItsPolicies`, `TestExecuteCreateWithRowSecurityRollsBackTheTableWhenAPolicyFails`, `TestExecuteCreateWithRowSecurityRollsBackANameTakenAfterTheProbe` |

## State, checkpoint, and resume (ST)

### ST-1 — The checkpoint is one row per target, written atomically

The checkpoint table keeps **one row per `(schema, table)`** (upsert on that key) so a crash can
never leave a partial pair for one target — its record is either the old or the new one.
Unbounded append-style checkpoint history is not used. *Enforced:* `pkg/checkpoint`
`Store.Save` — one `INSERT … ON CONFLICT (schema_name, table_name) DO UPDATE` (the REPLACE
analog) per save, under the target's table lock (LK-1), so a reader sees the previous record or
the new one and never a mix; `TestSaveUpsertsTheOneRowPerTarget`, `TestSaveKeepsOneRowPerTarget`,
`TestSaveRefusesWhenAnotherBackendHoldsTheTable`. *Source:* Spirit `pkg/checkpoint` (single-row REPLACE on `id=1`), scoped per target by
[copy-and-swap D3](copy-and-swap-design.md#d3--store-checkpoints-in-the-target-database).

### ST-2 — An incompatible checkpoint is distinguishable from a transient read error

Resume must tell apart: (a) a readable, matching checkpoint → resume; (b) a checkpoint written by
an incompatible engine version or for a **different statement** → refuse to resume, start fresh
(never mix state across versions/statements); (c) a *transient* read failure → retry, and never
trigger fresh-start recovery on a blip. *Enforced:* `pkg/checkpoint` `Store.Load` returns the
`Checkpoint` for (a), a typed `IncompatibleError` for (b) — the row format version and both
model fingerprints are stored with the watermark, and the fingerprints are
`pkg/schemachange`'s digests of the execute-and-introspect source and after-schema models, not
SQL text, so textually-different-but-identical statements match and cosmetic edits don't force
a fresh start — and for (c) retries through transient errors (what `dbconn.Retryable` names, plus a session the
server ended from outside it, `57P01`/`57P02`/`57P03`, which only a read may safely repeat) under bounded attempts
before returning an error that is neither `ErrNotFound` nor incompatible; `ErrNotFound` is
returned only for a completed read that found no row, and a database where the checkpoint table
was never created is the typed `ErrTableMissing`, never `ErrNotFound`. The phase set grows within
a row format without a `FormatVersion` bump, so a row a newer engine of the same format left in a
phase this one does not know is the same typed `IncompatibleError`, on `MismatchPhase`, judged after
the identity and carrying it for `Delete` — never `ErrInvariantViolation`, which is kept for a row
no `Save` could have written. `Store.Inspect` is the
same read guarded on the row format and the phase alone, for the resume that must read the row's proof and
phase before it knows which statement it is resuming; it widens only the read. `Store.Save` applies the
same identity guard on the write path, so a run can never write its state over another
statement's row or over a row in a phase it does not know, and it treats the row's shadow proof as write-once: a save without a proof
keeps the one the row holds, a save with the same proof is accepted, and a save with a
different proof is `ErrInvariantViolation` and leaves the row unchanged, because a different
shadow is a fresh start and a fresh start goes through `Delete`; `Delete` is the explicit fresh start, and it removes only the row whose
`Identity` the caller was shown (`IncompatibleError.Stored`), so a row another engine wrote in
between survives and surfaces as a new `IncompatibleError`. `pkg/migrate` applies (b) at the
front door, where a native route reads no row: before routing any statement on a table,
`findStoppedRun` reads the table's row, and a statement other than the stopped run's own,
compared as parsed, is refused (`copy-and-swap-run-stopped`); a row it cannot judge — another
format or phase, a store an older engine created, a store the role may not read — holds the
table while the catalog shows the run's shadow or retained source. Every other door that acts
on the table reads the row the same way before it does: `refuseOverStoppedRun` for an index
rename, the accepted blocking passthrough, and a reviewed plan's index drop;
`refuseEmptyPlanOverStoppedRun` for an empty plan in `RunDesired` and
`RunDesiredWithRowSecurity`; `refuseCreateOverStoppedRun` for a desired plan that creates its
table, whose name a run stopped on a table since dropped still holds with its row and shadow
(`TestRunDesiredRefusesToCreateATableOverAStoppedCopySwapRun`);
`RunRowSecurity`, `RunReviewedRowSecurity`, and
`RunReviewedCreateWithRowSecurity` before a row security file's atomic change, which read the
row under the table's lock (LK-1), taken first and never waited for, so no run starts on the
table between the read and the change's commit
(`TestRunRowSecurityStopsAtOnceWhileTheTableLockIsHeld`), and a row a stopped run left for a
table since dropped refuses a create at the name
(`TestRunReviewedCreateWithRowSecurityRefusesOverAStoppedRunOnADroppedTable`);
`admitCreatePartition` for a `CREATE TABLE ... PARTITION OF`, in the run and, as
`AdmitCreatePartition`, in its dry run, over a run stopped on a table of the new partition's
name (`TestRunRefusesToCreateAPartitionOverAStoppedCopySwapRun`); and `AdmitStoppedRun`,
`AdmitPlanStoppedRun`, and `AdmitRowSecurityStoppedRun` in the dry runs, which end in the
refusal the apply gives, beside `ResumesStoppedRun`, which answers from the same read of the row
(`ReadStoppedRun`) to plan the resume
of the stopped statement and runs nothing, in the imperative dry run and for the first
statement of the desired-state dry run's plan. The row security executors read no row themselves: a host reaches them
through the migrate doors. `ALTER TYPE ... ADD VALUE` is exempt: it locks no table and changes
nothing in a table's model; and so is a reviewed plan's blocking drop of a partitioned table's
index, since no copy-and-swap run can stop on a partitioned table.
`TestEveryDoorChecksForAStoppedRunBeforeItExecutes` walks the package's source from every exported
function and fails on a path to an executor call, a copy-and-swap `Runner`, or a desired plan
reported converged that passes none of these checks and is not one of these exemptions. The walk
proves a check is reached, not that its answer is obeyed: a door that reads the row and ignores a
held table is caught only by that door's integration test, and an executor function passed as a
value rather than called is not followed. It covers `pkg/migrate`'s doors alone; a host that calls
`pkg/executor` itself owns the check, as [schemabot-integration.md](schemabot-integration.md)
says. `pkg/schemachange` applies the
same guard on the resume path: `InspectResume` and `Reconciler.Reconcile` read the row through
`checkResumeRow` — the row must name this table and the derived slot (`resume-row-mismatch`),
be non-terminal (`resume-row-terminal`), and not be a row whose cutover already began
(`resume-row-cutover`, whose answer is `InspectSwapped`) — and `Reconcile` goes on through
`checkShadowRow`, which holds the row's shadow name and fingerprints against the `BuiltShadow`
it was handed, so a row of another source shape is `resume-row-mismatch` before the marker is
written (refuses-a-row-of-another-source-shape test). The `Runner` reads the row
through `Store.Inspect` before it knows the statement, and holds a `copying`, `catching_up`,
`reconciling`, or `verifying` row against the shadow `InspectShadow` re-derives — shadow name, both fingerprints, and the
JSON-encoded proof the row carries (`resume-row-mismatch` otherwise, wrapping a `StandingRunError` once the row's shadow name
is the derived one, as `copy-conversion-drift` for a proof that differs in its conversion fingerprint alone does, except that a row whose shadow fingerprint matches and
whose source fingerprint, or source relation or source fidelity snapshot alone, differs is `resume-source-changed`: the source was changed under
the stopped run, the environment's doing rather than the row's, and the refusal wraps a `StandingRunError` naming the shadow,
the fence or slot and publication, and the row the run leaves for a restart or `Runner.Discard`,
which `migrate` also carries on the verdict as `standing_run`
(`TestMigrateJSONNamesTheSlotAStoppedLiveRunLeaves`,
`TestMigrateJSONNamesTheWriteFenceAStoppedBlockedWritesRunLeaves`);
`checkRowDescribes`, refuses-to-resume-a-stopped-run-whose-source-changed-by-hand test) — and refuses a relation
under the shadow's name that no row records (`shadow-unrecorded`), since the row is the only
record of which statement a shadow embodies, and a row whose swap has not committed and whose
shadow no relation bears (`resume-shadow-gone`, in any phase from `copying` to a `cutover` whose swap
rolled back), since the run can neither continue on it nor start over on its own while the row
stands; the refusal writes nothing, so a live row's slot stays with it for the operator to drop.
`RunOptions.Restart` is the operator's way to start over without those hand steps:
`Runner.discardRow` discards the shadow, then the fence or the slot the row records, then the
row — deleting only the row the run was shown — so a restart that stops partway leaves a row that
still records what stands, and `Runner.discardUnrecorded` drops a shadow and any fence no row
records; a done row is never discarded (stops-at-the-fence-leaves-the-row,
does-not-discard-a-done-row tests). `Runner.DiscardGone` keeps the same order for a table no
name binds, and deletes no row while what it records may stand: a source that the row's proof
records by OID and that now bears another name was renamed, not dropped, and keeps an offline
run's fence, so it is refused as `resume-source-changed` before anything is dropped
(refuses-a-source-renamed-away-with-the-run's-fence test).
`TestLoadRetriesAcrossATerminatedBackend`,
`TestLoadReportsAnotherStatementsRowAsIncompatible`,
`TestLoadReportsAnotherFormatVersionAsIncompatible`,
`TestLoadReportsAnUnknownPhaseAsIncompatible`,
`TestInspectReturnsTheRowWhateverStatementWroteIt`,
`TestInspectReportsNotFoundMissingTableAndAnotherFormat`,
`TestSaveRefusesToOverwriteAnotherStatementsRow`, `TestSaveRefusesToOverwriteARowInAnUnknownPhase`,
`TestSaveThenLoadRoundTripsTheShadowProof`,
`TestSaveWithoutAProofDoesNotEraseTheRowsProof`, `TestProofSurvivesTheCheckpointStore`,
`TestDeleteRefusesARowTheCallerWasNotShown`,
`TestWritesAndReadsWithoutEnsureReportTheMissingTable`,
`TestResumeFromCheckpointConvergesAfterAMidCopyKill`,
`TestRunnerRefusesARowWhoseShadowIsGone`,
`TestRunnerLiveRowWhoseShadowIsGoneIsRestartedByDroppingItsSlotAndRow`. *Source:* Spirit `checkpoint.IsIncompatible` +
"resume requires the identical ALTER".

### ST-3 — Slot cleanup is guaranteed on success, failure, and crash

Replication slots are created with a recognizable name prefix; a reaper drops orphaned
engine-prefixed slots (including one stranded on a demoted writer after failover); a slot-lag
ceiling aborts the schema change before an abandoned slot can fill the volume. The ceiling is
hard for the WAL the stream has yet to confirm, judged on one reading; the WAL the slot retains
may stand over it for a bounded grace (the server's release interval plus one cycle, the cycle
itself capped at the release interval) while the server releases what the stream confirmed,
and a reading past three times the ceiling ends the run at once, grace or not. The volume
needs headroom above the ceiling of about the cluster's WAL rate, the copy's own writes
included, times that grace, and at most about two ceilings plus one cycle of that rate, since
the hard limit is judged on each cycle's reading; the slot keeps retaining WAL after a stop
until the run resumes or is abandoned. The ceiling must hold that much
of the cluster's WAL as well, with margin: with a transaction in progress at a
running-transactions record the server releases the slot only to the record before, so a busy
source's slot keeps between one and two release intervals of writes while the stream keeps up,
and peaks at about twice a ceiling sized that way. No exit path
leaves a slot behind silently. *Enforced:* `pkg/decode` slot lifecycle (`CreateSlot` makes the
publication before the slot so a refusal leaves no slot — the publication stays for the next
attempt to reuse — and drops a slot the server created but did not describe usably;
`CreateSlot`, `DropSlot`, and `OpenStream` prove the replication connection and the pool are
sessions of one database on one cluster, by `IDENTIFY_SYSTEM` against `pg_control_system()`,
before any slot command or `START_REPLICATION`; `DropSlot` waits for a holder under the
caller's context alone, reports a cut-off wait as an error and never as a drop, reports a drop only once the catalog no longer shows the slot,
reading the catalog on the pool once more when that read fails and judging a drop the server ran whose replication connection then fails to close by the same read, so a slot the catalog no longer shows has its publication dropped as after a clean drop and the close's error returned as `ErrSlotDroppedConnectionNotClosed` (`TestDropSlotWhoseConnectionFailsToCloseDropsThePublicationToo`, `TestDropSlotConfirmsOnAFreshReadWhenTheFirstConfirmingReadFails`, `TestDropSlotWhoseConnectionFailsToCloseConfirmsOnAFreshRead`), while a refused drop or one whose wait the caller's context ended never carries it (`TestDropIdleSlotOfAHeldSlotWhoseConnectionFailsToCloseLeavesBoth`, `TestDropSlotEndedByItsContextWhoseConnectionFailsToCloseIsNotADrop`),
drops only a slot `InspectSlot` reads as `Own` (the one ownership rule the drop and resume share; any read error refuses the drop, so the drop needs every function the inspection runs — `TestDropSlotRefusedWhenTheOwnershipReadFails`),
drops only a publication of the shape `CreateSlot` makes, reports a publication it refuses or
fails to drop once the slot is gone as `ErrSlotDroppedPublicationLeft` joined with the
publication's error, so a caller counts the slot as dropped
(`TestDropIdleSlotLeavesAForeignPublicationUnderALookalikeEquals`) and a slot drop that fails
or is refused never carries it (`TestDropSlotRefusesAForeignSlotOfTheName`), and
is idempotent; `ReplaceSlot`
drops the slot as `DropSlot` does and creates a fresh one, leaving the publication in place; `InspectSlot`
reads two measures of WAL on a primary — retained, what the slot keeps on the volume, and
unconfirmed, what its consumer has yet to confirm — and reports both unknown on a server in
recovery rather than fail the read; `SlotLagWatch` judges successive readings of one slot
against a ceiling in bytes — lost before any measure, unknown never read as nothing retained,
unconfirmed WAL over the ceiling a typed `SlotLagExceededError` on one reading (cause
`stream-behind`), retained WAL over it the same error (cause `wal-retained`) only once the
readings have stayed over for a grace of `RestartReleaseInterval` plus the consumer's own
cycle, since the server moves a slot's restart position only at the running-transactions
records it logs on that interval and so releases confirmed WAL in steps; retained WAL past
`RetainedWALHardMultiple` (three times) the ceiling is the same error on one reading, grace or
not (cause `wal-retained-hard-limit`), since a healthy slot sized with margin peaks at about
twice the ceiling and more is a write rate the ceiling refuses anyway — and refuses a ceiling below one byte or a
negative grace) + `pkg/checkpoint`
`Store.ReapOrphanSlots` (one pass over the logical, engine-prefixed slots of the store's own
database: the slots are listed first and the checkpoint rows that own them read in a later
statement, which sorts the slots a live row plainly names out of the pass, and each slot's row
is read again right before its drop — the read that decides — under the engine's advisory lock
on the slot's name (`Store.WithSlotLock`, transaction-scoped on a connection dialled outside
the store's pool and proven to be on its cluster and database, so the holder's own work on the pool never waits on the seat the lock sits
in) that a run claiming the slot holds while it makes the slot and commits the row that names
it, so a run that claimed it since the pass began keeps it and one claiming it now waits for
the drop and creates afresh; a slot no row in a non-terminal phase
names — terminal means `done` or `failed` by name, so a row a newer engine left in a phase this
one does not know keeps its slot (`TestReapOrphanSlotsKeepsASlotARowInAnUnknownPhaseNames`) —
is dropped through `DropIdleSlot`, publication and all, which refuses a held slot instead of waiting for its holder — whether a
slot is held is judged at the drop, since `pg_replication_slots` reads shared memory, not a
snapshot; a slot a live row names, a slot a process holds, and a name wearing the prefix
without the engine's name shape or `pgoutput` plugin are reported and left
(`TestReapOrphanSlotsReportsAnEngineShapedSlotOfAnotherPluginAsForeign`); the pass stops at
the first failure and names the slot in `Failed`, a slot the drop took before its publication
was refused listed in `Dropped` too
(`TestReapOrphanSlotsReportsASlotDroppedBeforeItsPublicationWasRefused`) and a slot whose drop
failed before it was gone never listed there
(`TestReapOrphanSlotsWhoseDropFailsBeforeTheSlotIsGoneListsNothingDropped`); a drop whose
replication connection fails to close is listed in `Dropped`, publication dropped, with the
close's error on `Unclosed`, and the pass goes on
(`TestReapOrphanSlotsCarriesADropWhoseConnectionFailsToCloseOnToThePublication`), unless the
catalog still shows a slot of the name, which stops the pass at it in `Failed` alone
(`TestReapOrphanSlotsStopsAtASlotTheCatalogStillShowsAfterAFailedClose`); a database whose checkpoint table does not
exist is refused with `ErrTableMissing` rather than read as all orphans; two reapers over one
database take turns at each slot, the one that waited finding the slot gone;
`Store.PreviewOrphanSlots` sorts the same reads by the same rule under no lock and drops
nothing, and the `reap` command reports its `ErrTableMissing` refusal as an absent table with no
slot examined, only when the first read refused) + `pkg/applier`
`Catchup` (every cycle ends by inspecting the stream's slot on the pool and judging it,
through one `decode.SlotLagWatch` for the run whose grace is `RestartReleaseInterval` plus
the cycle's `Interval`, which cannot be set above `MaxCatchupInterval` (the release
interval), against `CatchupOptions.SlotLagCeiling`, default
`decode.DefaultSlotLagCeiling`, which cannot be set below one byte; a slot that vanished is
`SlotLostError`; the stream's unconfirmed WAL over the ceiling ends `Run` at once, the slot's
retained WAL over it ends `Run` once it has outlasted the grace or at once past three times
the ceiling, either with the table lock
intact and the slot in place for the operator to read which measure crossed) +
`pkg/schemachange.Runner` (on a decoding target it creates the slot under the store's lock on
the slot's name, in the same step as the row that names it, so the reaper never meets the slot
before its row; a first save whose row does not land drops the slot and the shadow again, while
a slot of the derived name the run did not make is reported as the `*decode.SlotExistsError`
it is and left as found; a
stopped run leaves the slot under its row, and the next `Run` reopens the stream from the
row's position — a retained-WAL ceiling abort included, whose backlog a resume drains, while
after a `stream-behind` abort a resume under the same ceiling is refused as
`resume-slot-backlog` before it opens the stream, judged on the slot as it stands at the
resume, so it needs a ceiling above the slot's unconfirmed WAL — or the
operator abandons the run with `DropShadow`, `decode.DropSlot`, and `Store.Delete`, or has a
restart (`RunOptions.Restart`) do the same sequence under the run's own lock, or a discard
(`Runner.Discard`) do it under a lock of its own without running the change — a data fault
is the one stop the Runner abandons itself, through the same discard, since a resume would
meet the same rows (abandons-on-a-data-fault and holds-a-run-whose-abandon-fails tests); a
discard that finds no row drops a slot of the derived name only as the reaper drops an
orphan, under `Store.WithSlotLock`, every table's rows read again by slot name through
`Store.LiveRowNamesSlot`, through `DropIdleSlot` (discard-drops-an-unrecorded-shadow-and-slot
test), and refuses as `resume-slot-foreign` a slot another table's live row names, since the
derived name is a hash two tables can share
(`TestRunnerDiscardKeepsTheSlotAnotherTablesRowNames`), and a slot a process holds with
`decode.ErrSlotActive`; both refusals are judged first, before the shadow or the fence is
dropped, and again at the slot for a row or holder that arrived in between
(`TestRunnerDiscardRefusesAHeldUnrecordedSlotBeforeDroppingAnything`) — where
`Runner.checkDiscardable` drops a slot only when it is the target's derived name and refuses any other
as `resume-row-mismatch` before discarding anything (refuses-a-row-naming-another-engine-slot
test), and `Runner.DiscardGone`, for a table dropped after its run stopped, holds a row's slot
to the same rule (`goneRowProof`) and drops it, or one no row names, only through
`decode.DropSlotOfGoneTable` or `decode.DropIdleSlotOfGoneTable`, which with
`decode.DropSlotOfDroppedSource` below are the drops that take the publication `DROP TABLE`
left publishing no table as the engine's, each under a proof (`preflight.GoneTable`,
`preflight.DroppedSource`) that the run's table is gone (`TestRunnerDiscardGone*`,
`TestReapOrphanSlotsRefusesAPublicationThatPublishesNoTable`); the slot
is dropped once the swap has committed, before the old table is settled, and a run resumed on
a swapped row drops the slot it left too, `TestRunFinishesALiveRunsCommittedSwapWhoseSlotOutlivedIt`).
A discard or restart of a standing table that would drop a slot first reads the publication of
the slot's name through `decode.CheckPublicationDroppable`, the judgement the slot's drop makes,
and refuses one the drop would leave standing as `resume-publication-foreign` before dropping
anything: a live row's in `Runner.checkDiscardable`
(`TestRunnerDiscardRefusesAPublicationEmptiedByHandBeforeDroppingAnything`,
`TestRunnerRestartRefusesAPublicationEmptiedByHandBeforeDroppingAnything`,
`TestRunnerDiscardJudgesThePublicationOfTheSlotsName`). A live row's publication of the route's
settings that publishes no table is taken with the slot, through
`decode.DropSlotOfDroppedSource`, only under a `preflight.DroppedSource` that
`preflight.CheckSourceDropped` mints under the table's lock when no relation bears the source
OID the row's shadow proof records, so the run's own source was dropped, which is what emptied
it (`TestRunnerDiscardTakesThePublicationALiveRunsDroppedSourceEmptied`,
`TestRunnerRestartTakesThePublicationALiveRunsDroppedSourceEmptied`); a publication of other
settings is refused even then
(`TestRunnerDiscardRefusesAForeignPublicationOfADroppedSourceBeforeDroppingAnything`), and
while the source stands, renamed or not, a publication emptied by hand is refused as above
(`TestRunnerDiscardRefusesAnEmptiedPublicationOfARenamedSource`). An orphan's is refused in the discard that
finds no row (`TestRunnerDiscardRefusesAnOrphanPublicationThatPublishesNoTableBeforeDroppingAnything`).
The reading is not under the slot's lock, so a publication altered between it and the drop is
met at the drop, after the shadow and the slot are gone, and the next discard refuses it up
front. Each runner refuses the other kind's row as
`resume-mode-mismatch`, an `environmental` refusal that writes nothing: a quiesced target's
run never creates a slot and refuses a row naming a slot and publication, since a run without
the slot would leave it behind as nobody's; a decoding target's run refuses a row that names
neither, since the source behind it was fenced, not captured, and no stream could replay what
it missed. A row neither kind writes — a slot or a publication named alone, or neither named in
`catching_up` or `reconciling` — is refused by both as `resume-row-decoding`
(refuses-a-row-that-names-a-slot, refuses-a-row-that-names-a-slot-without-a-publication,
refuses-a-row-in-a-decoding-phase, refuses-the-other-kind-of-runs-row tests, and the front
door's stopped-mid-copy tests, which hold that a run of the other mode is told the flag and
`pg-sprite discard` rather than an engine fault). The dry runs forecast the refusal: the
imperative one in `AdmitCopySwapPreflight`, and the desired-state one in
`AdmitPlanStoppedRun`, for a plan whose first statement would resume a run that blocked the
table's writes, which desired-state execution, taking no `--block-writes`, cannot resume
(`TestMigrateDesiredDryRunRefusesTheResumeOfARunThatBlockedWrites`).
*Source:* [low-level-design § Postgres-specific risks](low-level-design.md#postgres-specific-risks-to-design-around).

### ST-4 — Slot loss is a modeled state transition, not a crash

Losing the slot (Aurora failover) enters **reconcile mode** — keep the shadow and copy watermark,
new slot, checksum recopy pass under the CO-3 self-heal policy — and is handled distinctly from a
process crash (slot survives, clean resume). The engine detects slot disappearance and a slot
the server reports lost rather than blindly continuing; it does not yet detect a writer-identity
change behind an intact slot (a tracked follow-up), so a failover that keeps the slot resumes
clean on the slot's own word. The slot's confirmed position is the resume point
a clean resume replays from, so it moves only on the consumer's word: never from a keepalive
reply, never past a transaction the consumer has not been handed in full. Positions order
transactions by their commit: pgoutput sends a transaction whole when it commits, so a change's
own LSN can lie below a position already delivered or confirmed, and the server replays by
commit position — a resume must never skip a replayed change for lying below its checkpoint.
*Enforced:* `pkg/decode` `Stream` — `Delivered` moves on a transaction's commit or on a keepalive
between transactions and never names a position a transaction not yet yielded in full committed
at or below; every `ChangeEvent` carries the `Delivered` it arrived with, the position a caller
may confirm while that change is unapplied; `Confirm` is the only standby-status report carrying
a position, sets write, flush, and apply to it explicitly, refuses a regression or a position
beyond `Delivered`, and records nothing the server was not told; a keepalive reply carries the
confirmed position alone, and a wait that runs out in `Next` sends the same report, so the stream
is never silent for longer than the caller's wait and the slot does not move; while the caller
is away from `Next` — in a flush, waiting on a pool — the stream's own heartbeat sends that same
report whenever none has left for a quarter of the server's `wal_sender_timeout`, read once when
the stream opens, so the server does not end the stream for silence — except on a server whose
timeout is shorter than one and a half times the heartbeat's interval floor
(`minHeartbeatInterval`), which it cannot beat — and it reports the confirmed position alone, never
`Delivered` or anything the caller did not confirm; it takes the same lock as `Next`,
`Confirm`, and `Close`, so one report or receive is on the connection at a time, and it stops
with `Close` or once the stream has failed, a report the connection cannot carry failing the
stream with the error the owner's next call returns; a report held in its write by a server that
has stopped reading holds `Close` only until `Close`'s context ends, when `Close` closes the
socket under the write; since the heartbeat answers whatever the owner is doing, a stream its
owner neither reads nor closes keeps its walsender and its hold on the slot until `Close`, so
every caller closes the stream on every path; a warning the server sends in copy-both mode — the
walsender saying it will withhold changes, as from a publication it skipped loading — stops the
stream fail-closed before a keepalive can deliver a position past them, and the replication
connection asks for warnings itself — `SET client_min_messages = warning` on the open session,
after every startup parameter and login event trigger, through any pooler — so no role,
database, or server setting, login event trigger, URL parameter, or connection pooler can keep
them from it; the server ending
replication with the slot intact is `ErrStreamEnded`, distinct from a fail-closed violation, so
a resume tells a clean restart from slot loss; a reopened stream replays every transaction that
committed above the confirmed position (confirm-moves-the-slot, keepalive-replies-leave-it,
next-reports-when-the-wait-runs-out, next-report-keeps-the-confirmed-position,
heartbeat-keeps-a-stream-the-caller-is-away-from-without-moving-the-slot,
heartbeat-report-failure-fails-the-stream, close-stops-the-heartbeat,
close-ends-a-heartbeat-report-the-server-does-not-read,
runs-copy-swap-keeps-its-stream-while-the-catchup-waits-on-the-pool,
next-stops-when-the-report-cannot-be-sent, refuse-beyond-delivered,
reopen-replays-from-confirmed, interleaved-transaction-below-the-confirmed-position,
confirm-refuses-after-stop, confirm-leaves-the-record-when-the-send-fails,
stops-on-a-warning-from-the-server, stops-on-a-localized-warning,
stops-on-the-warning-when-the-database-sends-only-errors,
stops-on-the-warning-when-a-login-trigger-sends-only-errors,
asks-for-warnings-over-the-database-setting, asks-for-warnings-over-the-url-in-any-case,
asks-for-warnings-through-pgbouncer tests); `pkg/applier` `Catchup.confirm` is the consumer's
half: it names the lesser of the stream's delivered position and the buffer's oldest pending
position, read after a refused batch is requeued and completed images are held, so the slot
never passes a change still buffered (confirm-bound unit test; the requeued-batch convergence
test holds the confirmation below a deferred change until its chunk lands); the lost state
is typed — `decode.SlotLostError`, unwrapping to `ErrSlotLost`, telling a slot the server
reports `wal_status = 'lost'` from one that no longer exists — and `Catchup` enters it from
the catalog at the end of every cycle, so a slot the server gave up on or dropped ends `Run`
with that error rather than with a stream failure to be told apart later; `InspectSlot` reads
the server's own account of why a slot was lost alongside — `invalidation_reason`,
`conflicting`, and `inactive_since` where the server version carries them — so `SlotLostError`
names the cause (`wal_removed`, `rows_removed`, `wal_level_insufficient`, `idle_timeout`) or
says the server did not report one, and `SlotStatus.LostState` is the one reading of a status
as lost. The transition itself is `pkg/schemachange`: `InspectResume` reads a non-terminal
checkpoint row against the catalog and answers `ResumeClean` (the slot is present, the
server still serves it, and nothing holds it) or `ResumeReconcile` (the row names no slot, the
slot is gone, the server reports it lost, or the row is already in `reconciling`), refusing
before any slot is touched a row it cannot act on — a terminal phase is `resume-row-terminal`,
a row in `cutover` is `resume-row-cutover` (only `InspectSwapped` can say whether that swap
committed), a row for another table or another slot name `resume-row-mismatch` — and a slot it
may not read from — a slot of the derived name that is physical or another database's is
`resume-slot-foreign` in every phase, and the engine's own slot while another backend holds
it is `resume-slot-held` rather than clean; `Reconciler.Reconcile` is the reconcile
mode, run whole under the lock session's `Bind` context so a lost lock cancels the slot
command in flight, a drop still waiting out a holder included, and never drops or makes a slot
a run holding the lock since may own: it applies the same row checks, confirms from a
transaction of its own that the source and the shadow are still the relations the build
recorded (`cutover-relation-replaced` otherwise, before anything is written), writes the row to
`checkpoint.PhaseReconciling` naming the derived slot and publication — so a reconcile that
dies restarts as a reconcile, and the slot it is about to make is owned by the row from the
moment it exists (ST-3) — replaces whatever slot bears the derived name with a fresh one through
`decode.ReplaceSlot`, keeping the publication in place, since the source's writers look it up as
they run and one dropped under them fails the write, and
— when the watermark says anything landed — clears the shadow above the watermark through
`copier.ClearAbove`, as the copier that resumes from it would first (CO-4), so no shadow row
lies outside the pass that follows, then runs one `checksum` pass at or below the watermark
under the `recopy` policy (D14), recopying only the chunks the gap touched without a reread,
since the source is live and the new slot carries every write that lands after the recopy,
then writes the row back to `copying` or `catching_up` by the watermark with the new slot's
consistent point as the applied position, from which the stream reopens; the shadow is never
rebuilt and the watermark never moves (recovers-from-a-dropped-slot,
restarts-from-an-interrupted-reconcile, with-nothing-landed-skips-the-pass,
reads-an-intact-slot-as-clean, refuses-a-row-it-cannot-act-on,
quiesced-target-has-no-reconcile-mode, under-a-steady-insert-stream,
keeps-the-publication, refuses-a-row-whose-swap-committed,
refuses-replaced-relations-before-its-marker,
leaves-the-slot-it-created-owned-by-the-row, resumes-in-copying-below-a-partial-watermark,
refuses-a-row-of-another-source-shape, stops-when-the-lock-is-lost-while-the-drop-waits,
refuses-a-foreign-slot-of-the-name, refuses-the-slot-while-another-backend-holds-it,
reads-a-slot-the-server-reports-lost-as-reconcile,
survives-a-unique-value-moved-during-its-recopy, and
clears-the-shadow-above-a-partial-watermark-before-its-recopy tests). The recopy pass compares a chunk and
recopies it in separate statements against a live source, so a source that moves a unique
value from a row in a chunk the compare read equal to a row in a differing chunk, between the
two, makes the recopy collide with a shadow row the compare left alone; the one recopy
transaction rolls back, the pass compares again, and the recopy cut from that comparison
covers both chunks and lands (CO-3). A source that moves a value into the differing chunks
before every recopy exhausts the pass's bounded attempts; the pass then ends in the last
collision's error with the row still in `reconciling`, no recopy committed, and the watermark
unmoved, and the next attempt restarts the reconcile — closed, never a shadow with a row the
source lacks. The pass compares only through the watermark, which is why the reconcile clears
the shadow above a partial watermark before it, and before any slot command so a new slot
retains WAL only while the pass runs: a unique value the source moved out of a shadow row
above the watermark into a differing chunk below it would otherwise collide with a row no
comparison can reach, on every attempt of every reconcile, until the source moved it back. A
clear that fails, a lock timeout behind a writer still holding the shadow included, ends the
attempt before the marker with the row and its watermark as they were
(retries-after-the-clear-fence-times-out test); with nothing landed there is no pass and no
clear (with-nothing-landed-leaves-the-shadow-alone test). *Source:*
[low-level-design § failover](low-level-design.md#failover-during-migration-what-survives-and-what-doesnt).

### ST-5 — The swap is gated on a fidelity checklist, not just the checksum

Before cutover the engine verifies that each table — source and shadow — still carries the
**owner, grants/ACLs, RLS policies, comments, storage parameters, replica identity
(`pg_class.relreplident`), per-column and extended statistics targets, and each constraint's
validation state (`pg_constraint.convalidated`)** the build recorded for it — none of which
`LIKE … INCLUDING ALL` preserves ([copy-and-swap D2](copy-and-swap-design.md#d2--build-indexes-and-constraints-up-front)) —
and that the two tables' table-level grants agree, since the gated statement cannot change
those; that **sequences are re-owned and advanced past the
source's current values** (`setval`), and that indexes are valid (`pg_index.indisvalid`). Data
equality (CO-1) plus metadata fidelity, or no swap. *Enforced:* `pkg/schemachange.GateCutover`
mints the `CutoverReady` proof the swap requires, and refuses (`cutover-*` causes in
[refusal-classes.md](refusal-classes.md#shadow-operation-refusals-keyed-on-refusalcause)) when
either proof it is handed is empty or partial, when either relation's OID moved, when either
table's fingerprint or fidelity snapshot — owner, grants, policies, comment, storage
parameters, replica identity, per-column and extended statistics targets, unvalidated checks,
identity sequence options — no longer matches what the build recorded, when the source's
grants no longer match the shadow's, when a shadow index is
invalid, or when a name the swap must assign is already taken; it also pairs every source
index and extended statistics object with its shadow counterpart by catalog definition (setting
aside only the default operator class and the column's own collation of a key column the
statement retyped, which the server re-derives for the new type; an operator class or collation
written in the index still has to agree) and lists the sequences the swap must re-own. A
`Runner` the gate stops on `cutover-schema-drift` or `cutover-fidelity-drift` cannot go on, so it returns the refusal with a
`StandingRunError` beside it (`withStandingRun`) naming the shadow, the fence or slot and publication, and the checkpoint row it
leaves for a restart or `Runner.Discard`, which `migrate` also carries on the verdict as `standing_run`
(cutover-drift-names-what-the-live-run-leaves test, `TestRunCopySwapCutoverDriftNamesWhatTheLiveRunLeaves`). Before that,
`pkg/schemachange` refuses to build a shadow the source's owner does not own, and refuses to inspect or drop anything under the
shadow's name that is not a plain table the source's owner owns (an inspected shadow must also
still draw each identity default from the source's sequence). *Source:*
[low-level-design § operational caveats](low-level-design.md#operational-caveats).

### ST-6 — Preflight before the first write

Every knowable prerequisite is validated before the engine writes anything: logical-replication
enablement and role, PK usability, `REPLICA IDENTITY`, slot/WAL-sender headroom, disk headroom
(~2× the table, plus the slot lag ceiling for a run that decodes WAL, less what a resumed run
already holds of each, measured from the server, or nothing for a run that only finishes a
swap that committed, which may do nothing else), execute-and-introspect
workspace, lock LK-1 acquired, and the RF-* refusals
below. Failing hours into a copy on something knowable up front is a bug. Copy-and-swap needs no
durable scratch database or `CREATEDB`: its gated DDL executes against the empty shadow and its
checkpoint fingerprint uses the rolled-back, transaction-scoped `pkg/schemadiff` scratch schema.
The server is the semantic authority and client-side parsing is advisory. *Enforced today:*
declarative diff; for the copy-and-swap route, `pkg/preflight` `CheckPrivileges` (tiered
grants, including the logical-decoding role), `CheckCopySwapStatisticsAccess` (the table
owner's ownership of each extended-statistics object the swap renames, and `USAGE` and
`CREATE` on each one's schema, the table's own included, pinned by
`TestCheckCopySwapRefusesAStatisticsObjectInASchemaTheOwnerCannotCreateIn`,
`TestCheckCopySwapRefusesAStatisticsObjectInTheTablesSchemaTheOwnerCannotCreateIn`,
`TestCheckCopySwapRefusesAStatisticsObjectTheOwnerDoesNotOwn`, and
`TestCopyAndSwapRefusesAStatisticsObjectInASchemaWithoutCreateAtPreflight`), `CheckCopySwapShape` (PK usability, `REPLICA
IDENTITY`, and the dependents RF-2 names), `CheckCopySwapTree` (the same checks for the root
of a declarative partition tree, its shape judged across its partitions and its disk headroom
sized over every partition, minting a target whose `Tree` reports true; no route calls it
yet), and `CheckCopySwapEnvironment`
(first the table owner's own `USAGE` and `CREATE` on the table's schema, which the shadow
build runs as and an engine role's own grant does not cover, refused as a `PrivilegeError`
naming the owner and the `GRANT` and pinned by
`TestCheckCopySwapRefusesAnOwnerWithoutSchemaAccess` and
`TestCopyAndSwapRefusesAnOwnerThatCannotCreateInTheSchema` — `USAGE` alone for a run that
only finishes a committed swap (`CopySwapHeld.SwapCommitted`), which creates nothing and
drops the retained source as the owner, pinned by
`TestCheckCopySwapAsksFinishingACommittedSwapForTheOwnersUsageAlone`, asked of every
finish, one under `KeepOld` and one whose retained source is already gone included, and
not met by a membership the owner does not inherit, pinned by
`TestCheckCopySwapAsksAKeepOldFinishOfACommittedSwapForTheOwnersUsage`,
`TestCheckCopySwapAsksAFinishWhoseRetainedSourceWasDroppedByHandForTheOwnersUsage`, and
`TestCheckCopySwapRefusesAFinishWhoseOwnerHoldsUsageOnlyThroughARoleItDoesNotInherit`, and the same
`USAGE` alone checked by `Runner.Discard` before it drops a shadow
(`CheckCopySwapOwnerUsage`), pinned by
`TestRunnerDiscardRefusesAnOwnerWithoutSchemaUsageBeforeDroppingAnything`, and by
`Runner.DiscardGone` for the shadow's recorded owner (`CheckShadowOwnerUsage`), pinned by
`TestRunnerDiscardGoneRefusesAShadowOwnerWithoutSchemaUsageBeforeDroppingAnything`;
a discard's shape proof is checked against the relation under the table's name, by OID, under
the table lock before anything is dropped (`requireProvenSource`), and `Runner.DiscardByName`
proves the name once more when it no longer matches
(`TestRunnerDiscardRefusesAShapeWhoseTableWasDroppedAfterTheProof`,
`TestRunnerDiscardRefusesAShapeWhoseTableWasReplacedAfterTheProof`); then `wal_level`, the derived
slot name's availability, slot and WAL-sender headroom — no free slot asked of a resume
whose own slot `MeasureResumeHeld` finds standing (`CopySwapHeld.Slot`), since a clean
resume reopens its stream on that slot and a reconcile drops it before creating the
replacement, pinned by `TestRefuseCopySwapEnvironmentAsksNoFreeSlotOfAResumeHoldingItsOwn`
and `TestRunCopySwapResumeWithEverySlotInUseReusesItsOwnSlot`; and, for a resume that only
finishes a committed swap (`CopySwapHeld.SwapCommitted`), no free slot and one free WAL sender
while its slot stands, none once it is gone, since the finish's only slot work is the drop,
on one replication connection, pinned by `TestRefuseCopySwapEnvironmentSizesAFinishOnlyResume`,
`TestRefuseCopySwapEnvironmentStillRefusesAForeignSlotForAFinishOnlyResume`,
`TestRunFinishesALiveRunsCommittedSwapWithEverySlotInUse` (which counts that one connection),
and `TestRunFinishesALiveRunsCommittedSwapWhoseSlotIsGoneWithEverySlotInUse` —
caller-measured disk headroom against the shadow copy's requirement plus, for a run that
decodes WAL, the slot lag ceiling, each less what `pkg/schemachange` `MeasureResumeHeld`
reads from the server that a resumed run already holds of it, and nothing for a run that
starts over; a resume of a `cutover` row whose swap the catalog shows committed — read as
`InspectSwapped` reads it — is asked for neither, since it builds no shadow and decodes no
WAL, and `MeasureResumeHeld` reports it as `SwapCommitted`, while a `cutover` row whose swap
did not commit is measured as any resume, pinned by
`TestCheckCopySwapAdmitsFinishingACommittedSwapOnATightVolume` and
`TestCheckCopySwapStillAsksACutoverRowWhoseSwapDidNotCommitForTheCopy`, a swap outcome read that
fails returned rather than read as not committed by
`TestCheckCopySwapReturnsASwapOutcomeReadThatFails`, and a row whose proof does not decode asked
for the copy by `TestCheckCopySwapDoesNotAdmitARowWhoseProofDoesNotDecodeAsFinishingASwap`; the target that
admission mints reports `FinishesCommittedSwap`, and a `Runner` that finds a row asking for
more under its lock refuses it as `finish-admission-stale` before it writes, pinned by
`TestRunRefusesAFinishOnlyTargetOnceTheRowIsDone` and
`TestRunRefusesAFinishOnlyTargetOnARowWhoseSwapDidNotCommit`; the figure for each
row state — no row, a `done` or incompatible row, a missing shadow, a materialized view under
the shadow's name, a quiesced run or a row naming no slot beside the route's slot, and a
committed swap, with or without the row naming the route's slot — is pinned by
`TestMeasureResumeHeldOverTheRowStates`, a zero shape refused before any read by
`TestMeasureResumeHeldRefusesAZeroShapeWithoutReadingAnything`, another database's
relation by `TestMeasureResumeHeldCountsNoTableOfAnotherDatabase`, a failed shadow read
returned rather than counted as nothing by `TestMeasureResumeHeldReturnsAShadowReadThatFails`,
and desired-state admission's discount by
`TestRunDesiredCopySwapResumeIsAskedOnlyForTheDiskLeftToGrow`), chained by type —
each check accepts only the previous one's proof and the `CopySwapTarget` the writing steps
require is minted by the last; `pkg/schemachange` `CheckCopySwap` runs the chain with the
resume measure as one call, which `pkg/migrate` calls; and before them `pkg/schemachange` `CheckPool`, which
`migrate.Run`, desired-state admission, and `Runner.Run` itself call to refuse a pool below
`MinPoolConns`; inside the
shadow build's transaction, `pkg/schemachange`
`readSequenceOwnedColumns` and `refuseNewSequenceColumns` refuse a gated statement that
gives the shadow an identity or sequence-owned column the source does not have
(`shadow-statement-new-sequence`), since the swap carries only the source's sequences and
would otherwise stop on the new one after the whole copy — a prerequisite knowable before
the first row moves, caught before the build commits (tests
`TestBuildShadowRefusesANewIdentityColumnBesideARetype`,
`TestBuildShadowRefusesANewSerialColumn`,
`TestBuildShadowRefusesMakingAKeptColumnAnIdentity`,
`TestBuildShadowAdmitsARetypeBesideTheSourcesSerialKey`,
`TestRunnerRefusesANewIdentityColumnBeforeAnyRowOrFence`, with the order against the re-add and
handoff checks pinned by `TestBuildShadowRefusesReplacingAnIdentityColumnWithAnIdentityAsAReadd`
and `TestBuildShadowRefusesAKeptIdentityColumnDeclaredAgainAsANewSequence`), and `InspectShadow`
runs the same check so a resume of such a shadow stops before the copy
(`TestInspectShadowRefusesAShadowThatOwnsASequenceTheSourceLacks`); for the native route's sequences,
`pkg/executor` `admitSequence`, which `RunSequence` calls to admit every step's shape and
target before the first step runs. `migrate --dry-run` reports the same shape refusals through
`migrate.AdmitRoutedSteps`, a read-only surface of that admission rather than a second
enforcement; the size guard and privilege preflight need live facts and stay the apply's.
`migrate --alter --dry-run` runs the route's
whole preflight, `schemachange.CheckCopySwap`, under the run's copy-and-swap options through
`migrate.AdmitCopySwapPreflight`, and `migrate --desired --dry-run` runs it once against the
live table, as `RunDesired`'s admission does, through `migrate.AdmitPlanCopySwapPreflight`;
that preflight writes nothing (ST-6), and the proof it mints is discarded, so the run mints its
own. Beside a copy-and-swap shape refusal of a
live run, `migrate.Run` and the imperative dry run (`migrate.AdmitCopySwapPreflight`),
and desired-state admission and its dry run (`previewCopySwapRunPlan`, which `RunDesired`'s
admission and `migrate.AdmitPlanCopySwapPreflight` reach through the one `preflightCopySwapPlan`),
list the logical-decoding facts `preflight.PreviewCopySwapEnvironment` reads from settings and
the replication views, without the shape proof and without a lock on any relation, each marked
`advisory`: it mints nothing and decides nothing, and `CheckCopySwapEnvironment` still decides
the environment once the shape passes.
Ahead of that, they read whether the run's options open the copy-and-swap route at all through
`migrate.AdmitCopySwapRoute` and `migrate.AdmitPlanCopySwapRoute`, built from the same flags the
run's options are: the first asks the gate `Run` asks (`refusesClosedCopySwap`), and the second is
the gate `RunDesired`'s admission asks, so a dry run without `--copy-and-swap` ends in the run's
`copy-and-swap-not-enabled` refusal rather than an executable plan. The gate is not a
preflight check (it refuses before the route's preflight runs); *Enforced:* `pkg/migrate`
`refusesClosedCopySwap`, which `Run` asks, and `admitCopySwap`, which `RunDesired` asks through
`AdmitPlanCopySwapRoute` (tests `TestRefusesClosedCopySwapTruthTable`, `TestAdmitCopySwap`).
The partitioned foreign key build's catalog refusals are read before the first write through
`executor.AdmitPartitionedForeignKey` (for a desired plan, `migrate.AdmitPlanPartitionedForeignKeys`);
the build repeats them under its lock, and that reading decides. A desired plan's online
partitioned retype has its index-shape refusal read the same way, through
`executor.AdmitPartitionedRetype` (`migrate.AdmitPlanPartitionedRetypes`, pinned by
`TestRunDesiredRefusesAnIndexShapeBeforeAnyStatementRuns`), and the retype repeats it under its lock.
Both front doors run the copy-and-swap checks through `schemachange.CheckCopySwap`, which runs
`preflight.CheckCopySwap`'s checks with the resume measure, before the route writes anything.
*Planned enforcement:* all other execution paths in preflight. *Source:*
[design-principles](design-principles.md#correctness-and-safety).

### ST-7 — The executor runs exactly the statement that was gated

The executor accepts only a parsed `statement.Statement` — constructible solely by `ParseOne`,
which enforces exactly one statement through the real grammar, or by
`ParseOneRemovingComments`, which blanks a statement's comments and hands the blanked text to
`ParseOne`, so the same check makes every `Statement` — and refuses, before anything
executes, any statement whose target table does not match the preflight proof it was handed.
A proof for one table can never smuggle SQL against another, and a multi-statement string can
never reach the database through the executor (pgx's simple protocol would happily run all of
it). *Enforced:* `pkg/executor` (`ExecuteNative` and its `ExecuteNativeWithProgress`,
`ExecuteNativeAdoptingWithProgress`, and `ExecuteNativeValidatingWithProgress` variants;
`RunSequence` admission re-proves every step's
target against the preflight proof before the first step executes; `ExecuteCreate` re-proves
every desired statement's target against the absence proof the same way; `ExecuteCreateSet`
re-proves each change it makes to a live table against that table's preflight proof; `ExecuteIndexRename`
(and `ExecuteIndexRenameWithProgress`)
and `ExecuteEnumValueAdd`, whose statements name an index or a type rather than a table,
confirm in the catalog before the commit that the statement reached the object the engine
checked), `pkg/statement`
(proof construction), `pkg/schemachange` (`BuildShadow` accepts only an `ALTER TABLE`
`statement.Statement` naming the proven table, retargets it onto the shadow through the
deparser, and refuses before executing unless the retargeted form re-parses to the same
operations with the shadow as its sole target —
[copy-and-swap D1](copy-and-swap-design.md#d1--no-durable-scratch-database); it also refuses,
inside the build's transaction and before the statement runs, a `USING` expression the server
does not classify as immutable, tried as a stored generated column's expression on the empty
shadow and rolled back, since the copy, the recopy, and the catch-up evaluate the expression
again and must get the same answer); `pkg/executor` `BuildPartitionedIndex` admits only a
named `CREATE INDEX` on the preflighted partitioned table, and proves by identity, inside the
transaction that runs each statement, the table, partition, and index it names: a partition
replaced under its name or detached from the tree after it was listed, an index swapped under its
name, or an index created on another table refuses the run, and a concurrent build that landed on
a replacement table is refused with its index left in place and named for an operator, because
the build cannot prove the index is its own
(`TestBuildPartitionedIndexRefusesATableSwappedAfterItWasProved` and
`TestBuildPartitionedIndexTreeChangesDuringARun`, which detaches a partition between its build
and its attach); the leaf step of an online partitioned `PRIMARY KEY` or `UNIQUE`
(`pkg/executor/partitioned_key_leaf.go`, unexported) proves the leaf in the tree, with no
detach pending, before it builds, and in the constraint's transaction locks the leaf
`SHARE UPDATE EXCLUSIVE`, which excludes a detach, before it proves the leaf and the index by
identity and names them (`TestEnsureLeafKeyRefusals`'s detach, drop, and detach-pending cases,
`TestEnsureLeafKeyConstraintStepHoldsTheLeafInTheTree`); the attach index step
(`pkg/executor/attach_index.go`, unexported) proves, before its builds and again after, that the
parent is still a partitioned table and the table to attach still that table, of the kind it was
resolved as (plain or partitioned), a partition or inheritance child of nothing
(`standaloneNodeSQL` through `proveNodeIn`;
`TestEnsureAttachIndexesRefusesATableOrParentItDoesNotTake`); the partitioned index build and the partitioned key build it runs
on a partitioned table to attach each refuse, as an invariant violation, a name that resolves to any
table but the one the step proved (`TestRunPartitionedIndexRefusesATableRenamedIntoTheResolvedOnesName`,
`TestRunPartitionedKeyRefusesATableRenamedIntoTheResolvedOnesName`);
the attach foreign key step
(`pkg/executor/attach_foreign_key.go` and `attach_foreign_key_partitioned.go`, unexported) proves
the same before and after each foreign key, and the partitioned foreign key build it runs on a
partitioned table to attach before PostgreSQL 18 refuses, as an invariant violation, a table or a
referenced table whose name resolves to any relation but the one the step proved
(`TestRunPartitionedFKRefusesATableOrReferencedTableRenamedIntoPlace`). `AddPartitionedKey` admits only a named
`ADD PRIMARY KEY` or `ADD UNIQUE` on the preflighted partitioned table and renders the parent's
statement from the admitted kind, name, and columns alone; it refuses a tree holding a partition
with its detach pending before any leaf step, since a key given to a partition leaving the tree
would not stay the parent's (`TestAddPartitionedKeyRefusals/a_partition_with_its_detach_pending`),
and refuses one again under the tree's lock;
under the tree's lock, before that statement, it proves the parent's name still resolves to the
table it resolved and that every leaf has exactly one constraint of the requested key, not
deferrable and attached to nothing, which is the constraint and index its leaf step recorded
(`TestAddPartitionedKeyParentStepFailsClosed`,
`TestAddPartitionedKeyParentStepRefusesChangesSinceTheLeafSteps`). A sub-partitioned partition's
step proves the same of the partitions directly under it, and proves under its lock that the
partition is still the one listed, under its name and its parent. Every step below the parent
first locks and proves each partitioned partition above its own, from the top down, with the
lock that excludes a detach, so a partition detached from the target since the listing refuses
the step before it changes anything (`lockSubPartition`, `lockAndProveNode`;
`TestAddPartitionedKeyRefusesAStepWhoseAncestorWasDetached`). The leaf step of an online partitioned
`FOREIGN KEY` (`ensureLeafForeignKey`, unexported) locks the leaf `SHARE UPDATE EXCLUSIVE` in the
transaction of its `ADD` and of its `VALIDATE`, proves the leaf in the tree, and decides again from
the leaf's foreign keys before each statement and after it: the leaf has exactly one foreign key
of the requested definition, on the referenced table's OID the build resolved, adopted by nothing,
which is the one the step decided on (`TestEnsureLeafForeignKeyFindsOneThatLandsAfterTheRead`,
`TestEnsureLeafForeignKeyRefusesASecondThatLandsBeforeTheValidate`). `AddPartitionedForeignKey`
admits only a named `ADD FOREIGN KEY` on the preflighted partitioned table and renders every
statement from the admitted columns, referenced table and columns, and rules alone (the
referenced columns read from the referenced table's primary key under its lock when the statement
names none, and then left out of every statement as the operator left them out); each leaf
statement runs under a lock that holds the leaf in the tree, and the `ADD`'s read-back proves the
referenced table by OID; it refuses a referenced table that is a partition of the target
(`TestAddPartitionedForeignKeyRefusals/a_referenced_table_that_is_a_partition_of_the_target`);
under the tree's lock, before the parent's statement, it proves the parent's
and the referenced table's names still resolve to the tables it resolved and that every leaf has
exactly one foreign key the parent's statement could adopt — validated, attached to nothing, and
of the requested definition apart from any `ON DELETE` column list, the rule PostgreSQL 14 to 17
adopt by — which is the one its leaf step recorded, refusing a leaf changed since its leaf step as
`partitioned-foreign-key-leaf-changed`, which a rerun gets past; when the change is a foreign key the
parent could adopt whose `ON DELETE` column list is not the requested one, the rerun refuses it as
`partitioned-foreign-key-conflict` before any leaf step
(`TestAddPartitionedForeignKeyParentStepFailsClosed`); a sub-partitioned partition's step proves the
same of the partitions directly under it, and proves under its lock that the partition is still the
one listed, under its name and its parent (`lockFKSubPartition`;
`TestAddPartitionedForeignKeySubPartitionChangedAfterItsStep`); the proof and the read-back read every leaf
in a fixed number of statements, so the statements under the tree's lock do not grow with the
number of partitions (`TestAddPartitionedForeignKeyParentStepRoundTrips`); a rerun reports the parent's foreign key
done only when every partition carries one it adopted
(`TestRequireAdoptedFKEverywhereRefusesAPartitionTheParentsDidNotAdopt`).
The online attach's proof and constraint steps (`pkg/executor/attach_proof.go`,
`pkg/executor/attach_proof_drop.go`, and `pkg/executor/attach_constraints.go`, unexported) name a
table and a constraint in every `ADD`, `VALIDATE`, `SET NOT NULL`, and `DROP`, and in the
transaction that runs each one they lock the table `SHARE UPDATE EXCLUSIVE`, ahead of the
statement's own lock, and prove under it that its name still resolves to the plain or partitioned table the run resolved,
refusing any other kind as `attach-partition-index-unsupported`
(`lockAndProveAttachProofTable`) and decide again from the constraint under the name
(`readAttachProof`, `decideAttachProof`): a `CHECK` the step decided on must keep its OID and state,
the `NOT NULL` helper must still be validated before a `SET NOT NULL`, the readback after it
refuses a `NOT VALID` not-null on the table or any partition below it, added since the step read the
column, as `attach-partition-not-null-not-valid`, and a name held by a
constraint that is not that `CHECK` — for a parent's `CHECK` or the helper, one of another
expression — is refused as `attach-partition-proof-name-taken` and left as it is; the constraint
step also proves the parent is still a partitioned table before and after it runs
(`TestEnsureAttachProofRefusesATableRenamedSinceItWasResolved`,
`TestEnsureAttachProofRefusesACheckChangedBeforeItsValidate`,
`TestEnsureAttachProofTakesACheckThatLandedBeforeItsAdd`, `TestSetAttachNotNullRefusesAMissingHelper`,
`TestEnsureAttachProofRefusesAView`, `TestEnsureAttachProofRefusesAForeignTable`,
`TestSetAttachNotNullRefusesANotValidNotNullAddedOnALeafBeforeTheStatement`,
`TestEnsureAttachConstraintsRefusesAnotherCheckUnderTheHelpersName`,
`TestEnsureAttachConstraintsRefusesAParentThatIsGone`,
`TestDropAttachProofRefusesANameHeldByAnotherConstraint`). `DropAttachLeftovers`
(`pkg/executor/attach_leftovers.go`) drops only a `CHECK` the host was shown by `AttachLeftovers`
for the same statement that a list read under the parent's advisory lock still takes for the
attach's, through the same drop, and refuses one whose name a constraint now holds that the list
does not take: one that is not a `CHECK`, or, for the helper, a `CHECK` of another expression
(`TestDropAttachLeftoversRefusesACheckUnderTheHelpersNameItDidNotAdd`). A bound or `DEFAULT`
partition proof is taken by its reserved name alone, as the flow takes it
(`TestDropAttachLeftoversTakesACheckUnderTheBoundProofsNameAsTheProof`).
*Source:* adversarial review of the optimistic front door.

### ST-8 — A desired schema's statements carry execution order in the proof

A `statement.DesiredSchema` orders its statements for execution at construction — the
`CREATE TABLE` first, the indexes keeping their input order after it — so every replay of
the file states the same order and the position mapping between a greenfield plan's
statements and the create path's step verdicts holds by construction, not by each replay
site re-deriving the rule. A set that does not lead with a `CREATE TABLE` means the proof
was forged or mutated, and every consumer refuses it fail-closed rather than reordering.
*Enforced:* `pkg/statement` (`ParseDesired` establishes the order), `pkg/diffplan`
(`qualifiedDesired` asserts it when rendering the greenfield plan), `pkg/executor`
(`checkCreateSteps` asserts it before anything is planned or run); `pkg/schemadiff`'s scratch
materialization relies on it to run the `CREATE TABLE` before its indexes.
*Source:* adversarial review of the declarative front door.

### ST-9 — A named create owner is proven by the catalog, never repaired

When the creation proof names an owner other than the connected role, every create step
runs under `SET LOCAL ROLE <owner>` inside its own bounded transaction, and after the
`CREATE TABLE` commits the executor reads the table's owner back from `pg_class` and fails
the step closed if it is not the named owner (`create-owner-mismatch`) or cannot be read
(`create-owner-unverified`). The executor never issues `ALTER ... OWNER TO`: a silent repair
would make the proof unfalsifiable, and the committed state is what the error names. The
owner-less default — the connected role creates and owns — is unchanged and proven by the
same tests. *Enforced:* `pkg/preflight` (`CheckCreatePrivilegesAs` proves membership that
lets the session `SET ROLE` to the owner, plus the owner's schema access), `pkg/executor`
(`ExecuteCreate` applies the role per step and verifies after commit). *Source:* adversarial
review of the create-owner option.

### ST-10 — The checkpoint table evolves additively; an older engine never alters a newer one's table

The checkpoint table's shape is the set of columns the engine knows, and every column added
after the first shape is nullable, so a row an older engine wrote survives the evolution. On
first use the engine brings a table an older engine created up to its own shape by adding
the columns it lacks, and it refuses — running no DDL — a table carrying a column it does not
know, because that table belongs to a newer engine and only that engine may reshape it. A
read or write that reaches an older table without `Ensure` having run does not fail as a
missing row or a missing table: the server's undefined-column error is reported as the typed
`ErrTableBehind`, whose remedy is to run `Ensure` and read again. The one `ALTER TABLE` the
evolution issues takes `ACCESS EXCLUSIVE` on the engine's own table for the duration of the
`ADD COLUMN`, bounded by the session's `lock_timeout`; a timed-out evolution has committed
nothing and is safe to retry. *Enforced:* `pkg/checkpoint` (`Store.Ensure` → `evolveTable`
adds the missing known columns and refuses an unknown one with `*TableNewerError`, which names
the unknown columns and is `ErrTableNewer` to `errors.Is`; `tableUnusable` maps the server's
`42703` to `ErrTableBehind` on every read and write). Tests:
`TestEnsureAddsTheColumnsAnOlderTableLacks`, `TestEnsureRefusesATableANewerEngineShaped`,
`TestEnsureRefusesACurrentTableWithAnUnknownColumn`, `TestEnsureIgnoresADroppedColumn`,
`TestEnsureReadsOnlyTheEnginesOwnTable`,
`TestReadsAndWritesAgainstAnOlderTableReportItBehind`. *Source:* adversarial review of the
checkpoint table format.

### ST-11 — The shadow takes a column's values only from the same source column

The copy list names a source column only when the shadow's column of that name is the same
column after the gated statement, not merely the same name: the shadow is cloned with its
columns numbered 1..n in the source's live order, a retype keeps a column's number, and an added
column is numbered past n, so a source column at live position `i` is the same column exactly
when the shadow's column of that name has attribute number `i`. A column the statement dropped
and added again under one name therefore takes its own default (or NULL), never the dropped
column's values. No later gate can catch a wrong list: CO-1's digest compares the same list on
both sides, so a name-matched list verifies clean, and the list itself is the guard. The copier,
the checksum digest and its repair, and the live flusher all take their columns from
`BuiltShadow.CopyColumns()`, and a resume re-derives the list from the catalog and compares it
field for field against the checkpointed proof. A re-added column the copy cannot leave to
its default — the primary key, the replacement of a source identity column, or a column that
refuses NULL, by its own `NOT NULL` or a domain's, with no default of its own or on its type —
is refused inside the build's transaction with `shadow-statement-readd`, so no shadow is
committed for a statement whose copy could not run. The same holds for every column the copy
list leaves out, not only a re-add: a new column that refuses NULL with nothing the server
fills it from, and the source's primary key absent from the kept columns — dropped outright or
replaced by a key under a new name, which no chunk range, watermark, or streamed change could
be expressed in on the shadow — are refused in the same transaction with
`shadow-statement-new-column`. A column re-added or added as an identity or `serial` is
fillable by the server, so it passes both checks and is refused by ST-6's
`shadow-statement-new-sequence` instead.
*Enforced:* `pkg/schemachange` (`readColumnPositions` reads both relations' live attribute
numbers inside the build's and the inspection's transaction; `sameColumns` keeps a column only
when its live position equals its shadow attribute number; `copyColumns` takes only those;
`readDomainFills` reads what each shadow column's domain contributes; `refuseUnfillableReadds`
refuses the three re-adds before the build commits; `refuseUnfillableNewColumns` then refuses a
shadow without the primary key among its kept columns, and any other left-out column that
refuses NULL with nothing to fill it). Tests:
`TestSameColumnsComparesLivePositionToShadowNumber`,
`TestRefuseUnfillableReaddsAdmitsAColumnTheServerFills`,
`TestRefuseUnfillableReaddsRefusesThePrimaryKey`,
`TestRefuseUnfillableReaddsRefusesNotNullWithoutADefault`,
`TestRefuseUnfillableReaddsRefusesAReplacedIdentityColumn`,
`TestRefuseUnfillableReaddsIgnoresColumnsTheStatementKeptOrDropped`,
`TestRefuseUnfillableReaddsAdmitsANotNullColumnWhoseDomainDefaultsIt`,
`TestRefuseUnfillableReaddsRefusesAColumnWhoseDomainRefusesNull`,
`TestRefuseUnfillableNewColumnsAdmitsAColumnTheServerFills`,
`TestRefuseUnfillableNewColumnsRefusesNotNullWithoutADefault`,
`TestRefuseUnfillableNewColumnsRefusesAShadowWithoutThePrimaryKey`,
`TestRefuseUnfillableNewColumnsIgnoresColumnsTheStatementKeptOrDropped`,
`TestRefuseUnfillableNewColumnsAdmitsANotNullColumnWhoseDomainDefaultsIt`,
`TestRefuseUnfillableNewColumnsRefusesAColumnWhoseDomainRefusesNull`,
`TestBuildShadowRefusesANewNotNullColumnWithNoDefault`,
`TestBuildShadowRefusesANewColumnWhoseDomainRefusesNull`,
`TestBuildShadowRefusesAStatementThatReplacesThePrimaryKey`,
`TestBuildShadowRefusesADroppedPrimaryKeyWithNoReplacement`,
`TestBuildShadowRefusesAReplacementKeyWithADefault`,
`TestBuildShadowRefusesAnUnfillableColumnAfterAFillableOne`,
`TestBuildShadowAdmitsANewColumnTheServerFills`,
`TestRunnerRefusesAnUnfillableNewColumnBeforeAnyRowOrFence`,
`TestBuildShadowLeavesAReaddedColumnOutOfTheCopyWhenTheSourceHasADroppedColumn`,
`TestBuildShadowCopiesEveryColumnTheChangeKeeps`,
`TestBuildShadowRefusesAReaddedNotNullColumnWithNoDefault`,
`TestBuildShadowRefusesAReaddedPrimaryKey`,
`TestBuildShadowRefusesAStatementThatReplacesAnIdentityColumn`,
`TestBuildShadowRefusesAPlainColumnReaddedAsAnIdentity`,
`TestBuildShadowRefusesAReaddedColumnWhoseDomainRefusesNull`,
`TestBuildShadowRefusesAReaddedColumnWhoseBaseDomainRefusesNull`,
`TestBuildShadowRefusesAReaddedColumnWhoseDefaultIsOnlyOnTheBaseDomain`,
`TestBuildShadowAdmitsDroppingAnIdentityColumnOutright`,
`TestRunnerRefusesAnUnfillableReaddBeforeAnyRowOrFence`,
`TestRunnerRunsAReaddedNotNullColumnWhoseDomainDefaultsIt`,
`TestRunnerGivesAReaddedColumnItsDefaultNotTheDroppedValues`,
`TestRunnerLiveRunGivesAReaddedColumnItsDefault`. *Source:* adversarial review of the
re-added-column copy fix.

### ST-12 — A desired-state run reports executed only when a fresh plan is empty

Every planned statement committing is not proof the table reached the desired schema: a
concurrent session, an event trigger, or a planner gap can leave it still differing. On an
existing table the run derives the plan again after its last commit and reports executed only
when that plan is empty; otherwise the result is failed with `ErrNotConverged`, every
statement it ran keeps its executed verdict, and the result's typed convergence status carries
the plan a rerun would execute. A greenfield create proves its outcome through the names it claimed instead (ST-9 and
the create-name checks), because deriving a plan needs `CREATE` on the database.
*Enforced:* `pkg/migrate` (`RunDesired` → `verifyConverged`; for a file that declares row
security, `RunDesiredWithRowSecurity` → `verifyRowSecurityConverged`, whose fresh plan
includes the row security; for an enum type file, `RunDesiredEnumType` → `executePlan` →
`verifyConverged`, whose fresh plan reads the type again and must keep no label the reviewed plan did not). Tests: `TestRunDesired`,
`TestRunDesiredFailsWhenTheTableStillDiffersAfterTheLastCommit`,
`TestRunDesiredFailsWhenTheConvergenceReplanCannotBeBuilt`,
`TestRunDesiredWithRowSecurityFailsWhenThePoliciesChangeDuringTheRun`,
`TestRunDesiredEnumTypeFailsWhenTheTypeChangesAfterTheLastCommit`.
*Source:* review of desired-state outcome reporting.

## Refusals and preflight (RF)

Each refusal is a preflight **error with a stated reason** — never a warning, never attempted.

- **RF-1** — The table must have a usable PK — one non-deferrable `smallint`, `integer`, or
  `bigint` column, refused otherwise as `copy-and-swap-pk-unsupported`
  ([D4](copy-and-swap-design.md#d4--restrict-the-chunk-key-to-one-integer-family-primary-key))
  — and the schema change must not drop it or convert it through a `USING` expression. The PK
  is simultaneously chunk key, conflict target, and resume watermark. The shadow build and
  the swap recheck the key against the proof's column and type (`RecheckCopySwapShape`,
  `RecheckCopySwapTreeShape`), so a key renamed away after the proof, with another column
  taking its name, is a proof mismatch. *Source:* [low-level-design](low-level-design.md#table-shape-requirements-preconditions-to-even-start), Spirit.
- **RF-2** — No object the swap does not carry may depend on the table: no FKs referencing
  it, no triggers on it, no dependent **views**, no **publication** other than the engine's own
  publishing it (explicit, `FOR ALL TABLES`, or `FOR TABLES IN SCHEMA`), no **subscription**
  applying into it, and no other `pg_depend` dependent of its OID or row type (v1) — a
  rename-swap strands every one of them on the retained table, and a scope publication would
  publish the shadow's copy writes. *Enforced:* `pkg/preflight.CheckCopySwapShape` proves the
  shape before the build, and `pkg/schemachange.Cutover` re-runs the same checklist
  (`RecheckCopySwapShape`) inside the swap transaction under `ACCESS EXCLUSIVE` — the only lock
  that keeps a new view, foreign key, or trigger from attaching to the source between the proof
  and the rename — refusing with the shape's own cause and rolling the attempt back
  (view-after-shape-proven test).
  *Source:* [low-level-design coverage](low-level-design.md#schema-shapes).
- **RF-3** — Lossy **or failable** conversions are refused up front (shortening below max data
  length, `NOT NULL` without default on null data, `text→jsonb` with unvalidatable rows) rather
  than discovered mid-copy. *Source:* Spirit blocklist + validation review.
- **RF-4** — Renames are never guessed: a missing-plus-new column pair is drop+add unless rename
  intent is explicit. The rename-overlap pattern Spirit refuses (one `ALTER` that renames a
  column and reuses or retypes it) is unrepresentable: PostgreSQL parses a rename as its own
  statement and the front door admits one statement (`TestClassifyRejectsARename*`). *Source:*
  [low-level-design § declarative safety rules](low-level-design.md#safety-rules-inherited-philosophy-surprise-free-decisions-not-options),
  [make mistakes hard to commit](design-principles.md#make-mistakes-hard-to-commit), Spirit.
- **RF-5** — The dangerous literal never runs silently: risky statements with a safer native
  idiom get the idiom (reported) or a recommendation; running as-submitted requires a loud,
  typed, audited acknowledgement: `--force` on the routes it governs, or `--accept-blocking`
  for an eligible policy refusal (AB-3..AB-5). *Source:* [high-level-design § advisory mode](high-level-design.md#advisory-mode-suggest-the-safe-rewrite-dont-silently-run-the-risky-one),
  [lock-budgeted passthrough](lock-budgeted-passthrough.md).
- **RF-6** — A partitioned-parent sequence is refused before its first step when it would build
  an index any way but the partition-aware index build, drop an index concurrently (PostgreSQL
  has no concurrent drop for a partitioned index), or on PostgreSQL before 18 when it would add a
  foreign key `NOT VALID`. pg-sprite does not run a blocking parent build, and `--force` does not
  bypass that. A `CREATE INDEX` on a partitioned parent is not refused: it runs as that build
  (`CREATE INDEX ON ONLY`, then a concurrent build and attach per partition), each step committing
  on its own. An unforced lone named `ADD PRIMARY KEY` or `ADD UNIQUE` on a partitioned parent
  through `migrate --alter` is not refused either: it runs as the partitioned key build (each
  partition's key built concurrently and constrained, then the parent's `ADD CONSTRAINT` adopts
  them); a key a desired file adds runs as the same build when the build admits its shape
  (`plan.RouteDesiredPartitionedKeyBuilds`, gated by `executor.AdmitPartitionedKeyShape`), one it
  does not keeps the planner's steps and is refused, and a key the build's catalog admission
  refuses (a partition key column left out or named under another collation or equality
  operator than the key's) refuses the whole
  desired plan before its first statement. On PostgreSQL before 18, an unforced lone named
  `ADD FOREIGN KEY` on a partitioned parent through `migrate --alter` is not refused either: it runs as the partitioned foreign key
  build (each partition's foreign key added `NOT VALID` and validated, then the parent's
  `ADD CONSTRAINT` adopts them); a foreign key a desired file adds runs as the same build when
  the build admits its shape (`plan.RouteDesiredPartitionedForeignKeyBuilds`) and is refused whole
  at desired-state admission when the build's catalog checks refuse it
  (`migrate.AdmitPlanPartitionedForeignKeys`, see [ST-6](#st-6--preflight-before-the-first-write)), and one whose shape it does
  not admit keeps the `NOT VALID` plan and is refused. `migrate --alter` reads the kind of the index a single-index `DROP INDEX` names and
  refuses a partitioned index's drop, plain or concurrent, with the same cause, never naming the
  concurrent idiom PostgreSQL rejects for it, except the plain drop of an invalid one, an
  unfinished build's leftover, which it runs as the proven drop of
  [LK-5](#lk-5--an-index-is-dropped-only-by-proven-identity-under-the-lock-that-excludes-its-builder)
  under `--allow-destructive` alone. The plan keeps a desired-state drop of a
  partitioned index refused, except the drop of an invalid one the desired file no longer
  declares, an unfinished build's leftover, which runs as the proven drop of
  [LK-5](#lk-5--an-index-is-dropped-only-by-proven-identity-under-the-lock-that-excludes-its-builder); a desired-state run lifts only that refusal, running the plain
  `DROP INDEX` under the acknowledgements and pin [RF-12](#rf-12) records. *Enforced:* preflight (`RefusesPartitionedParent`,
  with `RoutesToPartitionedIndexBuild`, `RoutesToPartitionedKeyBuild`, and
  `RoutesToPartitionedForeignKeyBuild` naming the three shapes that are routed instead) and
  sequence-executor admission, which refuses every index-building step on a parent because each
  build is its own executor entry point (`BuildPartitionedIndexAsStep` for the index,
  `AddPartitionedKeyAsStep` for the key, `AddPartitionedForeignKeyAsStep` for the foreign key);
  for a desired key, the routing in `diffplan.Plan` and the whole-plan admission
  `migrate.AdmitPlanPartitionedKeys`, which `RunDesired` and the desired dry run call;
  the concurrent drop by preflight and plan reporting,
  since sequence-executor admission refuses every `DROP INDEX` step on any table before it reads
  the relation kind, and `GateWithCatalog` in `pkg/migrate` for the imperative `DROP INDEX`.
  *Source:* PostgreSQL relation-kind and version capabilities.
- **RF-7** — Every refusal carries exactly one non-zero class from the closed refusal-class
  vocabulary, and carries an owner exactly when its class is `no-online-safety-problem`.
  *Enforced:* `verdict.NewRefusal` and the per-class constructors are the only way to build a
  `verdict.Refusal`; `Verdict.WithRefusal` is the only way a verdict acquires its refusal
  fields; the classification registry (`pkg/plan/refusal.go`, `pkg/migrate/refusal_registry.go`,
  `pkg/migrate/copy_swap_refusal.go`) is checked for completeness against the production closed
  sets by `TestRefusalRegistryIsComplete`. Inside the core, `copier.RefusalCause.Class()`,
  `schemachange.RefusalCause.Class()`, `preflight.PartitionRefusalCause.Class()`,
  `preflight.CopySwapRefusalCause.Class()`, and `executor.CreateShapeCause.Class()` answer one
  class from `refusal.Classes()`, each held to its cause's row by a
  `Test*ClassMatchesDocClassColumn` guard in its own package, every cause table's `class`
  cell held to the closed set by `TestEveryCauseTableClassIsACoreClass`, the core's tokens
  held to the verdict's by `TestCoreRefusalClassesAreVerdictClasses`, and the plan-side
  registry's class for every create-shape and partition cause held to that cause's `Class()`
  by `TestCreateShapeRefusalClassMatchesCauseClass` and
  `TestPartitionRefusalClassMatchesCauseClass`.
  *Source:* [refusal classes](refusal-classes.md).
- **RF-8** — An in-process refused verdict retains its full typed refusal proof, and
  `Verdict.Refusal` hands that proof out only when it validates under RF-7 and still matches
  the verdict's exported refusal fields. A verdict decoded from JSON reconstructs class,
  reason, owner, and cause, but cannot recover the unexported refusal site: the site-keyed
  eligibility row fails closed for a decoded verdict, while the cause-keyed row is decidable
  from the wire fields. Accepted-blocking eligibility is therefore consumed only from the
  proof of the verdict the same front-door invocation produced, never from a decoded verdict.
  *Enforced:* `Verdict.WithRefusal`, `Verdict.Refusal`,
  `TestRefusalRejectsUnvalidatedProof`, `TestRefusalRejectsFieldsDivergingFromProof`, and
  `TestGateVerdictAcceptedBlockingEligibility`, which pins that the site-keyed row is eligible
  in process and ineligible after a JSON round trip. *Source:* [lock-budgeted passthrough](lock-budgeted-passthrough.md).
- **RF-9** — Refusal analysis and identity survive accepted execution. An accepted blocking
  statement is refused first, exactly as it would be without the acknowledgement, and the
  resulting verdict carries that refusal's reason, class, owner, cause, and safer idiom
  unchanged; acceptance changes the outcome and adds the passthrough marker and budgets, never
  the analysis. A verdict cannot acquire the accepted outcome without a validating refusal
  proof, so an accepted execution is never reported without the refusal it accepted.
  *Enforced:* `Verdict.WithAcceptedBlocking` (fails closed on a non-validating proof),
  `pkg/migrate` (`acceptBlocking` builds the outcome from the gate's own verdict),
  `TestRunAcceptBlockingExecutesEligibleRefusals`. *Source:*
  [lock-budgeted passthrough](lock-budgeted-passthrough.md#verdict-reports-and-exit-code).
- **RF-10** — No statement that discards data, and no statement that would leave the table
  unreadable or unwritable beyond the engine's lock budget, runs without a loud, typed
  acknowledgement naming the table. A destructive statement — one whose plan drops a column,
  a constraint, or a `NOT NULL`, or detaches a partition, whose rows then leave the table — is refused with `destructive-change` (class `by-design`)
  before any route runs it (native, safer sequence, forced, or copy-and-swap) and in a dry
  run, unless `--allow-destructive` (`Options.AllowDestructive`) names the resolved
  schema-qualified table; a mismatched acknowledgement is a typed usage error and nothing
  executes. The acknowledgement covers only the data loss: the statement still meets every
  other gate, and an acknowledged run is audited at warn level and carries
  `allowed_destructive: true` on its verdict. The declarative path takes the acknowledgement
  on its request only, bound to the reviewed plan's pinned fingerprint ([RF-12](#rf-12)), and
  without both refuses a destructive plan whole. Each destructive statement of an admitted
  plan is audited and carries the verdict, and the plan's fingerprint covers the definition
  of the object it removes and, for a column, what the drop removes with it, which the run
  reads again under the statement's own lock and refuses to drop if it differs or if
  something the plan did not list would go with it. A column, constraint, or `NOT NULL` drop then runs through
  this same gate. An index drop runs as `DROP INDEX CONCURRENTLY`, never holding the table's
  blocking lock, and so does not pass through `run`: it meets the pin, the acknowledgement,
  the audit, the verdict, and its own re-read of the index, and no other `run` gate. A planner refusal runs
  nothing and keeps its own reason. A `DROP INDEX` — unique or not — is gate-refused first; when `--accept-blocking`
  accepts that refusal, the drop still runs only if `--allow-destructive` names the same
  owning table, and otherwise it is refused with `destructive-change` before anything
  executes, the detail listing the checks that catch an index the application still uses and
  the verdict's `index_usage` carrying the connected server's live evidence for the index.
  Accepting the lock is not accepting the loss. Outage-risk statements are covered by
  RF-5 and AB-1..AB-5 (`--force`, `--accept-blocking`) and by the LK-2 budgets.
  *Enforced:* `pkg/migrate` (`run`'s destructive gate through `destructiveOperations` and
  `destructiveChangeVerdict`, `checkAllowDestructiveAck`, `AdmitDestructive` for the dry
  run, `auditAllowDestructive`; `ErrAllowDestructiveMismatch`, returned as an
  `AcknowledgementMismatchError` from `ack_mismatch.go`; `TestEachMismatchIsAnAcknowledgementMismatchError`), `RunDesired`'s admission
  and the acknowledgement registry with its tests ([RF-12](#rf-12)), `pkg/executor`
  (`ExecuteDropIndexConcurrently`, which re-reads the index on the session that drops it;
  `TestExecuteDropIndexConcurrentlyNeverBlocksTheTable`; `refuseDroppedObjectDrift`, which
  re-reads a dropped column, constraint, or `NOT NULL`, and a column's dependents, under the
  statement's lock; `refusePartitionedColumnDrop`, which locks a partitioned table's whole tree
  and refuses a reviewed column drop that would remove a partition key column
  (`ErrDroppedColumnPartitionKey`) or an object a partition carries of its own on the column
  (`ErrDroppedColumnPartitionDependent`), and `refuseDropBelow`, which refuses a reviewed
  column, constraint, or `NOT NULL` drop that reaches an inheritance child (`ErrDroppedObjectHasDescendants`);
  `TestRunSequenceDroppingRefusesAColumnAPartitionUsesOnItsOwn`; `ErrDroppedIndexDrift` for a refused index drop and
  `ErrDroppedIndexReplaced` for one that dropped an unreviewed index; `ExecuteDropTable`,
  the Go API for a table drop no front door runs, which takes the reviewed definition and
  re-reads the table under its lock, `TestExecuteDropTableRefusesATableThatChanged`, and
  `ExecuteQuarantineTable`, which makes the same checks and moves the table into a schema of its
  own only once the same drop, tried and rolled back, would succeed,
  `TestExecuteQuarantineTableRefusesATableAViewReads`, and `ExecutePurgeQuarantine`, which
  drops the quarantined table and its schema without `CASCADE` only once the schema holds
  nothing else (`ErrQuarantineNotEmpty`) and the table is no partition or inheritance child
  of another table (`ErrDroppedTableHasParent`),
  `TestExecutePurgeQuarantineRefusesASchemaHoldingAnotherObject`,
  `TestExecutePurgeQuarantineRefusesATablePartitionedIntoALiveTable`,
  `TestExecutePurgeQuarantineRefusesAnInheritanceChildOfALiveTable`,
  `TestExecutePurgeQuarantineRefusesATableAViewReads`),
  `pkg/migrate` (`executePlan`, which runs no destructive statement that carries no dropped
  definition), `pkg/schemadiff` (`ReadDroppedObject`, `UnlistedDependents`; `Diff` plans every `NOT NULL`
  drop ahead of any statement that can rebuild the table), `pkg/plan` (`Fingerprint`, which
  hashes `Drops` and its dependents), `pkg/planner`
  (`destructiveOp`, which decides every shape in `statement.OpKinds()` explicitly and
  treats an unclassified one as destructive;
  `TestEveryOpKindIsClassifiedForDestructiveness`,
  `TestAnUnclassifiedOpKindIsTreatedAsDestructive`),
  `TestRunRefusesAnUnacknowledgedDropColumn`, `TestRunRefusesAnUnacknowledgedDropConstraint`,
  `TestRunRefusesAnUnacknowledgedDropNotNull`, `TestRunExecutesAnAcknowledgedDropColumn`,
  `TestRunRejectsAMismatchedDestructiveAcknowledgement`,
  `TestRunRefusesAnUnacknowledgedDropColumnRoutedToCopyAndSwap`,
  `TestRunNeedsBothForceAndTheDestructiveAcknowledgement`,
  `TestRunAllowDestructiveDoesNotLiftADropIndexRefusal`,
  `TestRunAcceptBlockingNeedsTheDestructiveAcknowledgementToDropAnIndex`,
  `TestReadIndexUsageCountsEachIndexsOwnScans`,
  `TestReadIndexUsageSumsAPartitionedIndexsLeafIndexes`,
  `TestCheckLeafStatisticsListedRefusesAnUnlistedLeaf`, `TestAdmitDestructive`,
  `TestMigrateDryRunReportsTheDestructiveRefusal`, `TestAllowDestructiveFlagGrammar`,
  `TestRunDesiredAppliesAReviewedDrop`, `TestRunDesiredRefusesAnUnreviewedOrMismatchedDrop`,
  `TestRunDesiredReviewedIndexDropLeavesWritesUnblocked`,
  `demo/tour.sh` (`refused_destructive`). *Source:*
  [design principles](design-principles.md#declarative-review-first-workflow)
  ([make mistakes hard to commit](design-principles.md#make-mistakes-hard-to-commit)),
  SchemaBot's `--allow-unsafe` acknowledgement for destructive plans.
- **RF-11** — A table is judged idle only when the connected server's statistics prove no use
  inside the window: no other session holds a lock on it, both last-scan times are recorded
  as before the window or absent, the server is not in recovery and tracks counts — for the
  reading session and under every saved per-role and per-database setting — the
  database's statistics were not reset inside the window, and counting provably began before
  it. Every statistic is read from one snapshot, so a reset during the read cannot pair an
  old reset time with cleared scan times. A partitioned table is judged across every leaf
  partition at every level: a lock on the table or any partition, or a scan of any leaf
  inside the window, is use (the leaf with the most recent scan of either kind named); it is
  idle only when it has a leaf and every leaf would be idle on its own, so a partitioned
  table with no leaf, a foreign-table leaf, or a leaf with no scan and no reset time is
  `unknown` unless another relation shows use. Every other case is `recent` or `unknown`,
  never idle; write counters, which carry no time, never decide. The evidence
  describes that one server alone — reads served by replicas are not in it — so idle is
  evidence for a drop safeguard, never permission on its own. *Enforced:* `pkg/preflight`
  (`TableUsage.Judge`, over the evidence `ReadTableUsage` reads in one bounded read-only
  transaction that locks no table or partition, `pg_catalog`-qualified per CO-9). No caller
  consumes the verdict yet. *Test obligation:* each branch decided at its window edge in
  `table_usage_verdict_test.go` and the partition aggregation in
  `table_usage_partitions_test.go`; a just-scanned table recent, a lock holder recent and
  named, PostgreSQL 14/15 unknown, and a database or single-table reset not idle against
  real PostgreSQL in `table_usage_integration_test.go`; a scanned partition or grandchild
  recent and named, a lock on one partition recent, a partitioned table with no partition or
  with a foreign partition unknown, and inheritance children not followed in
  `table_usage_partitions_integration_test.go`; a partitioned table idle since a reset in
  `table_usage_idle_integration_test.go`; a reset between the read's statistics reads not
  seen, and a role's saved `track_counts = off` unknown, in
  `table_usage_coverage_integration_test.go`. *Source:* [table usage](table-usage.md).
- <a id="rf-12"></a>**RF-12** — Every operation whose refusal an operator lifts with a typed
  acknowledgement is listed in one registry with that acknowledgement, and the list is
  complete: every shape the planner marks destructive, a blocking `DROP INDEX` or `REINDEX`,
  the submitted form that blocks the table where the planner has no safer sequence, a
  copy-and-swap restart, and a copy-and-swap that blocks the table's writes. The entries lose
  structure or data, availability for a bounded window, or a stopped run's progress. On
  `migrate --alter`, an entry whose acknowledgement is missing is refused with its declared
  reason, except the restart: without `--restart` a stopped run resumes and nothing is
  discarded, any other statement on its table is refused (`copy-and-swap-run-stopped`), and a
  leftover no checkpoint records is refused and left standing. An
  acknowledgement that names any table but the resolved target is a usage error that executes
  nothing, typed by its own sentinel so an embedder tells it from any other error.
  Desired-state execution takes two acknowledgements of its own, each bound to a pinned plan
  fingerprint. The destructive one: `RunDesired` admits a plan holding a destructive
  statement only when the request pins the reviewed plan's fingerprint and names the desired
  table in its own destructive acknowledgement (`DesiredRequest.AllowDestructive`), and each
  destructive statement then runs under that acknowledgement, audited and carrying the
  verdict as on `migrate --alter` (RF-10). The pin binds what each drop removes, not only
  its name, since the fingerprint covers the removed object's definition. A pinned plan that
  also routes a statement to copy-and-swap is refused whole with `destructive-change`, since its
  drops would commit before copy-and-swap is checked. Without the acknowledgement the plan is refused whole with `destructive-change`; an
  acknowledgement without the fingerprint, or naming another table, is a usage error before
  any statement runs, in a dry run and for a table that is already converged as well; a stale fingerprint is refused as a changed plan. The accept-blocking one
  (`DesiredRequest.AcceptBlocking`, `--accept-blocking` with `--desired`) lifts exactly one
  refusal, a pinned plan's drop of a partitioned table's index carrying the
  `blocking-index-drop` execution, and only beside the pin and the destructive acknowledgement
  naming the same table; without it that plan is refused whole with `destructive-change`, and
  without the other two it is a usage error before any database work. The reviewed drop of a
  whole table (`RunDropTable`, `migrate --drop-table`) takes the destructive acknowledgement the
  same way, on its request (`DropTableRequest.AllowDestructive`) and only beside a pin of the
  table's previewed oid and definition; without both it is refused with `destructive-change`, and
  `RunDropTable` rejects an acknowledgement in `Options` with its sentinel. The other acknowledgements
  in `Options`, the destructive and accept-blocking ones included, are rejected: `RunDesired` returns each one's
  own sentinel before any database work, and `migrate --desired` rejects each other flag, taking
  `--allow-destructive` only with `--expect-fingerprint` and `--accept-blocking` only beside both. A new
  string or bool field reachable from `Options`, nested structs and pointers included, not
  declared as no acknowledgement, a
  new destructive shape, or a new `migrate` flag not declared as no acknowledgement fails CI
  until it has a registry entry and a desired-state decision, and a registry acknowledgement
  with no `migrate` flag fails too. `Acknowledgements` exports the set by name and
  `Options.Acknowledgements` names the ones a policy carries, so an adapter can tell
  `WithoutAcknowledgements` set one aside. RF-10, RF-5, and AB-1..AB-5 state what each gate does;
  this invariant states that the set of acknowledgement gates is complete. Irreversible steps
  the engine takes on its own, with no operator decision to acknowledge, are outside the
  registry and held by their own invariants: dropping the retained source after a committed
  swap (unless `KeepOld`; ST-6 holds it to the relation the swap retained), dropping its own
  shadow under the table lock and the shadow's proof (LK-1), reaping an orphaned slot (ST-3),
  dropping an index `DropAbandonedIndex` has proven abandoned (`ErrAbandonmentUnproven`
  otherwise), and replacing a table's row-security policies with the declared set (RS-1..RS-5).
  Adding an acknowledgement means: a registry entry in `irreversibleOps` with its loss,
  refusal, and desired-state decision (admitted under a pinned plan, or rejected); a case in
  `ackKinds` and `rejectDesiredAcks` with its own `Err…NotSupported` sentinel; an `Err…Mismatch` sentinel, a case for it in
  `mismatchErr`, and a wrong-target check returning `AcknowledgementMismatchError`;
  a scenario in `irreversibleScenarios`; and a CLI flag with
  the `SCHEMA.TABLE` placeholder plus its sentinel and field in
  `TestEveryAcknowledgementFlagMapsToARegistryEntry`. *Enforced:* `pkg/migrate`
  (`irreversibleOps`, `ackKinds`, `rejectDesiredAcks`, `AdmitPlan` and
  `checkDesiredAllowDestructive` for the one admitted acknowledgement,
  `CheckDesiredAllowDestructiveTable`, which `RunDesired`, `RunDesiredWithRowSecurity` (before
  its converged-table return), and the CLI's dry run all apply to the resolved table,
  `ErrAllowDestructiveNeedsFingerprint`; `ErrForceNotSupported`,
  `ErrAcceptBlockingNotSupported`, `ErrAllowDestructiveNotSupported`, `ErrRestartNotSupported`,
  `ErrBlockWritesNotSupported`, `ErrAcceptDefaultWriteWindowNotSupported`; `ErrForceMismatch`, `ErrAcceptBlockingMismatch`,
  `ErrAllowDestructiveMismatch`, `ErrRestartMismatch`, `ErrBlockWritesMismatch`, `ErrAcceptDefaultWriteWindowMismatch`, each the
  `Unwrap` of an `AcknowledgementMismatchError` through `mismatchErr`;
  `TestEveryAcknowledgementKindUnwrapsToItsOwnMismatchSentinel`), `pkg/planner` (`DestructiveOpKinds`), `internal/cli`
  (`validateInput`). *Test obligation:* `TestIrreversibleOperationRegistryIsComplete` for the
  registry's shape, the desired-state rejections, and the one admitted acknowledgement;
  `TestAdmitPlanDestructiveAcknowledgement` and `TestRunDesiredRefusesAnUnreviewedOrMismatchedDrop`
  for admission needing the pin, the table, and the acknowledgement together;
  `TestEveryOpKindIsClassifiedForDestructiveness` and
  `TestAnUnclassifiedOpKindIsTreatedAsDestructive` for the destructive shapes the registry
  derives; `TestIrreversibleOperationsAreGated` for each entry's refusal and wrong-target usage
  error against real PostgreSQL with the table, checkpoint, and write path unchanged, and a
  restart's unrecorded leftover left standing;
  `TestEveryAcknowledgementFlagMapsToARegistryEntry` for every `migrate` flag being an
  acknowledgement or declared not one, each acknowledgement flag reaching exactly its own
  field and sentinel, `--allow-destructive` with `--desired` needing `--expect-fingerprint`,
  and every registry acknowledgement having a flag; and
  `TestAcknowledgementsNamesTheRegistry` and
  `TestOptionsAcknowledgementsNamesWhatThePolicyCarries` for the exported view.
  *Source:* [design principles](design-principles.md#make-mistakes-hard-to-commit).

## Orchestration / control-plane (OC)

From the orchestrator's operational discipline — the integration itself lives in
[schemabot-integration.md](schemabot-integration.md). These bind fully at the integration
phase, but they shape the engine's state and API surface from day one.

### OC-1 — Fail closed on uncertainty

Storage uncertainty, engine-state uncertainty, ownership ambiguity, or in-flight ambiguity must
**never** be converted into a passing/ready/succeeded status. Concretely: if the engine cannot
confirm the checksum state or the slot position, `status` reports the uncertainty and `cutover`
refuses — it never rounds up to "ready". *Source:* SchemaBot AGENTS.md ("safety gates first").

### OC-2 — Started schema changes remain authoritative

Once a schema change has **started** (shadow/slot/triggers exist), a later change of intent — the PR
updated, the desired-state file reverted, a new plan — must not silently mark it succeeded or
clean it up. The started operation blocks until an operator verb (`cancel`, `cutover`) resolves
it and the target is reconciled. Cleanup alone never declares success. *Source:* SchemaBot
AGENTS.md ("started applies remain authoritative").

The declarative diff makes one deliberate trade against this invariant. An invalid index on
a plain table is an unfinished concurrent build — abandoned, or still running — and the diff
never emits a `DROP INDEX` for it, whatever the desired file says about its name: a drop by
name cannot tell the two apart, and dropping under a running build is the cleanup this
invariant forbids. That keeps the cleanup half. It gives up the other half when the desired
file no longer names the index at all: no statement is planned, so a desired state that
removes an index the build never delivered converges to zero statements. The observation is
not discarded, though — the plan report carries it as an `invalid-index-undeclared`
advisory (see [plan-report.md](plan-report.md#advisory-kinds-advisorieskind)), outside the statements and
the fingerprint, so the empty plan says "no changes to run; the table carries an unfinished
build" rather than "converged". The trade is preferred to the alternatives — a name-based
drop, or a fabricated change — because the plan stays executable and never destroys a build
it cannot see; the leftover also surfaces at the next `pull` (see [pull.md](pull.md)) and
clears per the [invalid-index runbook](invalid-index-recovery.md). OC-1 reaches the same
conclusion from the other side: the diff cannot confirm the entry is abandoned, so it must
not round the uncertainty into a destructive change. *Enforced:* `pkg/schemadiff`
never-drops-invalid tests against real debris on a real database; `pkg/diffplan` proves the
empty plan carries the advisory and the unchanged fingerprint.

### OC-3 — Control requests are durable operator intent

`stop` / `start` / `cutover` / `cancel` are stored durably and reconciled to completion or
explicit failure; they are never dropped on a crash, and never retried unboundedly without fresh
operator intent. *Source:* SchemaBot `docs/design/grpc-control-edge-cases.md`.

### OC-4 — TOCTOU discipline on all async state

Wherever two actors can race (scheduler vs engine, two engine instances, operator vs
reconciler), state updates are conditional (compare-and-set / ownership token) and decisions are
made on a **final state reload**, so a stale actor cannot overwrite newer state. LK-1 is the
engine-side anchor; the orchestration layer needs the same at its own store. *Source:* SchemaBot
AGENTS.md ("TOCTOU review").

### OC-5 — ID namespaces are never conflated

The engine's schema-change identifier is an **opaque external ID** to any orchestrator; the
orchestrator's user-facing identifier is never routed to the engine. Every engine API takes
exactly one of them, by name. *Source:* SchemaBot `docs/design/grpc-control-edge-cases.md`
("Remote apply ID invariant").

### OC-6 — Shared interfaces stay engine-agnostic

No PostgreSQL-specific fields (slot names, LSNs, `REPLICA IDENTITY` details) in shared
engine/API types — engine-specific data rides in generic `Metadata map[string]string`, and
PG-only machinery stays behind `Apply`/`Stop`/`Cancel`. *Source:* SchemaBot AGENTS.md;
[schemabot-integration.md](schemabot-integration.md).

## Engineering invariants live in AGENTS.md

The process-level rules mined from both repos — never silently fail; error early, never swallow;
no silent branch cases; wrap errors with context and identifiers; logs answer the triage
question; one owner closes a handle; tests prove documented behavior; integration tests against
a real database, no mocked-DB core tests; no `nolint`; no `--no-verify` — belong in the repo's [`AGENTS.md`](../AGENTS.md), not in this runtime registry.
This doc holds only invariants about the **database state machine**; that one holds invariants
about **how we write and review the code**.

## Build-phase mapping

| Invariant | Landed by phase | Test obligation |
| --- | --- | --- |
| CO-7, RF-1..RF-6 | 1–3 (gate/linter/executor) | golden refusal/parse and executor-admission tests |
| LK-1 | 0–1 (before any executing mode ships) | two-instance mutual-exclusion + keepalive-loss test |
| LK-2 | 3 (native), 7 (cutover) | lock-bounding + CIC-exception tests |
| CO-1, CO-2, CO-3 | 5 (gate), 8 (watermark/divergence policy) | inject-divergence, repair-invalidates-watermark |
| CO-4, CO-5, CO-6, CO-8 | 6 | one convergence test per race, incl. unique-value move and TOAST-unchanged update (`pkg/applier` catch-up convergence tests) |
| CO-9 | 3 onward | shadowing-search_path tests per read site and per pooled session |
| LK-3 | 4–6 | cancellation/claim race test |
| LK-5 | 3 (native recovery) | stale-observation fail-closed tests, never-drops-valid, not-droppable skip, shared-budget test |
| LK-6 | caller-named run lock | exclusive and shared holders refuse with holders named, two-argument key space ignored, wait retries, mid-run loss stops the run, release on return |
| AB-1, AB-2 | accepted-blocking rollout step 2 | exact session bounds + lock exhaustion leaves catalog unchanged |
| RF-10 | imperative destructive gate | unacknowledged drop column / constraint / NOT NULL and detach partition refused with durable state intact, acknowledged runs carry the verdict field, mismatch executes nothing, copy-and-swap and forced routes gated, DROP INDEX untouched, dry run ends in the same refusal, desired-state execution rejects every `Options` acknowledgement and takes the destructive one only with a pinned fingerprint, demo refusal smoke |
| AB-3, AB-4, AB-5, RF-9 | accepted-blocking rollout step 4 | catalog-resolved acknowledgement, mismatch executes nothing, ineligible refusals untouched, grammar rejects `--force`/`--dry-run`/missing budget, accepted verdict identity and exit 3, demo exit-code smoke |
| LK-4, ST-5 | 7 | dropped-connection cutover, fidelity checklist |
| ST-1, ST-2, ST-3, ST-4 | 8 | kill/resume, cross-version refuse, orphan-slot reap, failover reconcile |
| ST-6 | 1 onward, complete by 8 | preflight matrix |
| ST-7 | 1 | target-mismatch refusal + single-statement-by-construction tests |
| ST-8 | 2 (declarative model) | parse-time ordering + forged-proof refusal tests at every replay site |
| ST-9 | 2 (declarative model) | every-relation-owned-by-owner, owner-mismatch fail-closed, unreadable-owner unverified, non-inheriting member admitted |
| ST-10 | 8 | older-table evolve, newer-table refuse with no DDL, dropped-column and foreign-table shape reads, behind-table typed reads and writes |
| ST-11 | 5 onward | re-added column takes its default on the quiesced and live paths, gap-numbered source, build and resume derive the same list |
| ST-12 | 2 (declarative model) | a table altered behind the run after its last commit fails as not converged with every verdict executed |
| RF-11 | table usage primitive (ahead of any drop path) | per-branch window-edge and partition-aggregation unit tests; recent, lock-holder, version, reset, and partitioned-table integration tests on 14 → 18 |
| RF-12 | irreversible-operations registry | registry completeness and desired-state rejection unit tests; per-entry refusal and wrong-target integration test; reviewed desired drop of each destructive kind, its fingerprint and table checks, the definition-binding and drift tests for every dropped object, and the concurrent index drop integration tests; CLI flag-to-entry walk |
| OC-1..OC-6 | shape APIs from 2; bind at 11 | engine-contract tests |
