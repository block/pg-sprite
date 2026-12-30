package checksum

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/copier"
)

// Outcome is one pass run under a divergence policy: what it compared and
// found, what it repaired, and — only when it found nothing and repaired
// nothing — the proofs the cutover and the checkpoint demand. The two are
// minted together by every pass but one: a live pass that left keys for
// the swap to compare mints the cutover's proof alone. A pass that
// repaired a chunk has read that chunk clean afterwards, but it mints no
// proof: the proof comes from the next pass, which reads every chunk
// fresh (CO-2). Check returns an Outcome with its error too, so what a
// failed pass compared and wrote to the shadow is never lost.
type Outcome struct {
	// Report is the comparison the pass acted on: the one before the
	// repair, or under DivergenceRecopy the last one made, which is the
	// comparison the committed recopy — or the recopy that stopped the
	// pass — was cut from. It is the zero Report when no comparison ran.
	Report Report
	// Repairs lists the chunks the pass recopied and committed under
	// DivergenceRepair or DivergenceRecopy, in ascending key order, whether
	// or not every one then read equal. It is empty under DivergenceAbort
	// and for a clean pass.
	Repairs []Repair
	// Collisions is the number of recopies under DivergenceRecopy the
	// server refused because a shadow row still held one of their values
	// under a unique index or an exclusion constraint, each followed by
	// another comparison and recopy or by the pass stopping. It is zero
	// under every other policy.
	Collisions int

	clean    CleanWatermark
	verified VerifiedShadow
}

// Clean reports whether the pass read every compared chunk equal and so
// minted the clean watermark. A pass that found a difference, repaired
// anything, or was refused is not clean, whatever its Report says.
func (o Outcome) Clean() bool { return o.clean.Watermark().Valid() }

// CleanWatermark returns the proof that every chunk through the pass's
// watermark was read clean, and whether the pass minted one.
func (o Outcome) CleanWatermark() (CleanWatermark, bool) {
	return o.clean, o.clean.Watermark().Valid()
}

// VerifiedShadow returns the proof that the shadow equals its source, every
// key but the ones it names in Carried, and whether the pass minted one: a
// clean pass through the complete watermark does; a clean pass through a
// partial watermark proves only its prefix and does not. A live pass
// allowed to leave keys for the swap mints one without being clean: the
// proof names the keys it could not judge (VerifiedShadow.Carried) and
// covers every other.
func (o Outcome) VerifiedShadow() (VerifiedShadow, bool) {
	return o.verified, o.verified.Table() != ""
}

// Check runs one verification pass through the copier's landed watermark
// and acts on what it finds as policy says. A clean pass mints a
// CleanWatermark, and a VerifiedShadow when the watermark is complete.
// Under DivergenceAbort a difference is returned as a *DivergenceError
// carrying the report, with the shadow untouched. Under DivergenceRepair
// every differing chunk is recopied from the source in one transaction and
// then read again in a fresh snapshot; a chunk still different after its
// repair is returned as a *RepairError, with the Outcome listing every
// repair that committed. A pass whose repairs all took returns a nil error
// and no proof. Under DivergenceRecopy every differing chunk is recopied
// the same way and none is read again: the pass returns the committed
// repairs, a nil error, and no proof. The policy is stated for every pass;
// there is no default (CO-3).
//
// A repair pass assumes nothing else writes the shadow and no source row in
// a differing chunk changes between the pass and its rereads; a write that
// lands inside it makes the repaired chunk read different again, and the
// pass refuses it as a RepairError rather than repair it twice. A recopy
// pass is the reconciliation after slot loss: the source is written while
// it runs, and every write committed after the new slot's consistent point
// replays when the stream reopens, so a recopied chunk a write lands in
// afterwards converges under the applier as any copied chunk does, and a
// fresh read now would refuse what the stream is about to settle. One
// write the recopy cannot absorb is a unique value the source moved from a
// row in a chunk the comparison read equal to a row in a differing chunk
// after the comparison read the equal one: the recopy's insert collides
// with the shadow row still holding the value. The pass then compares
// again — the equal chunk now differs too — and recopies what it finds,
// up to Options.RecopyAttempts times, counting each collision in the
// Outcome; a recopy that collides on the last attempt ends the pass with
// the server's error.
//
// While it runs, through the repair phase as well, the verifier is the
// tracker's work source (Options.Tracker). A Check that overlaps a pass
// still running on this verifier is refused with ErrPassRunning.
func (v *Verifier) Check(ctx context.Context, pool *pgxpool.Pool, through copier.Watermark, policy DivergencePolicy) (Outcome, error) {
	if err := policy.validate(); err != nil {
		return Outcome{}, v.verifyError(err)
	}
	stop, err := v.report()
	if err != nil {
		return Outcome{}, v.verifyError(err)
	}
	defer stop()
	report, err := v.verify(ctx, pool, through)
	if err != nil {
		return Outcome{}, err
	}
	if report.Clean() {
		return v.prove(report, false), nil
	}
	// INV: CO-3
	switch policy {
	case DivergenceAbort:
		return Outcome{Report: report}, v.verifyError(&DivergenceError{Report: report})
	case DivergenceRepair:
		repairs, err := v.repairAll(ctx, pool, report.Mismatches)
		if err != nil {
			return Outcome{Report: report, Repairs: repairs}, v.verifyError(err)
		}
		return Outcome{Report: report, Repairs: repairs}, nil
	case DivergenceRecopy:
		outcome, err := v.recopyUntilClear(ctx, pool, through, report)
		if err != nil {
			return outcome, v.verifyError(err)
		}
		return outcome, nil
	default:
		return Outcome{Report: report}, fmt.Errorf("%w (CO-3): divergence policy %q passed validation", ErrInvariantViolation, string(policy))
	}
}

// verifyError names the table a pass's refusal is about and, for a
// partition tree, the partition the pass read, since each pass reads one.
func (v *Verifier) verifyError(err error) error {
	if v.target.Tree() {
		return fmt.Errorf("verify %s.%s partition %s: %w", v.target.Schema(), v.target.Table(), v.shadow.SourceTable(), err)
	}
	return fmt.Errorf("verify %s.%s: %w", v.target.Schema(), v.target.Table(), err)
}

// prove mints the proofs a clean pass earns: the clean watermark always,
// and the verified shadow only when nothing lies beyond the watermark,
// marked as a live pass's when the stream was writing the shadow.
func (v *Verifier) prove(report Report, live bool) Outcome {
	// INV: CO-1, CO-2
	outcome := Outcome{Report: report, clean: newCleanWatermark(report.Through)}
	if report.Through.Complete() {
		outcome.verified = newVerifiedShadow(v.shadow, report.Through, v.opts.Clock.Now(), live)
	}
	return outcome
}
