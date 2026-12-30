package executor

import (
	"context"
	"errors"
	"slices"

	"github.com/block/pg-sprite/pkg/statement"
)

// The DEFAULT partition's proof a release that rendered every key
// expression through the deparser left. Such a release wrote a plain key
// expression as the deparser renders it, `(a + b)`, where this one writes it
// as the server printed it, `((a + b))`, so the two derive different
// exclusions, and different names, for the same bound. A bound proof it
// left on the attached table wears the bound proof's prefix and is dropped
// as any earlier bound proof is (dropOtherBoundProofs). Its DEFAULT
// partition's proof is taken by name alone, and a stopped run's proof under
// the other name would go unlisted and keep refusing every write the parent
// routes to the DEFAULT partition for the bound. So when nothing holds this
// release's name and a CHECK holds the deparsed one, the attach and the
// leftovers list take that CHECK for the DEFAULT partition's proof: its
// expression excludes the same bound, and the server decides whether it
// does when the ATTACH skips the DEFAULT partition's scan.

// deparsedKeyExpr is a plain key expression, in parentheses, as the
// deparser renders it, when that differs from expr, the way the attach
// writes it; "" otherwise. An expression with a COLLATE or operator class is
// read through the deparser already, and one the deparser cannot render was
// refused by such a release before it added a proof.
func deparsedKeyExpr(elem statement.PartitionKeyElem, expr string) (string, error) {
	if elem.Collated || elem.OpClass {
		return "", nil
	}
	text, err := statement.DeparsedKeyExpression(elem.Expression)
	if errors.Is(err, statement.ErrKeyExpressionRendering) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if deparsed := "(" + text + ")"; deparsed != expr {
		return deparsed, nil
	}
	return "", nil
}

// deparsedKey is the key with each plain key expression as the deparser
// renders it, and whether any column differs from the key.
func (k attachKey) deparsedKey() (attachKey, bool) {
	columns := slices.Clone(k.columns)
	changed := false
	for i, c := range columns {
		if c.deparsedExpr == "" {
			continue
		}
		// A plain key expression names no COLLATE, so it compares as
		// itself (keyCompared).
		columns[i].expr = c.deparsedExpr
		columns[i].compared = c.deparsedExpr
		changed = true
	}
	k.columns = columns
	return k, changed
}

// adoptDeparsed returns the DEFAULT partition's proof the attach takes:
// p, or the same proof under the exclusion the deparsed key derives,
// when nothing holds p's name and a CHECK holds that one.
func (p attachProof) adoptDeparsed(ctx context.Context, tx briefTx, parentOID uint32, b statement.PartitionBound) (attachProof, error) {
	adopted := p
	err := tx.read(ctx, "look for the DEFAULT partition's proof under its deparsed name", func(ctx context.Context, q querier) error {
		adopted = p
		key, err := readAttachKey(ctx, q, parentOID)
		if err != nil {
			return err
		}
		exclusion, differs, err := deparsedDefaultExclusion(ctx, q, key, b)
		if err != nil {
			return err
		}
		if !differs {
			return nil
		}
		deparsed := p
		deparsed.expr = exclusion
		take, err := takesDeparsedProof(ctx, q, p, deparsed)
		if take {
			adopted = deparsed
		}
		return err
	})
	return adopted, err
}

// tookDeparsedDefaultProof reports whether the run's DEFAULT partition
// proof carries the exclusion the deparsed key derives for the statement's
// bound: the proof a release that deparsed every key expression left, which
// the run took (adoptDeparsed).
func (t attachPartitionTarget) tookDeparsedDefaultProof(ctx context.Context, q querier, key attachKey, b statement.PartitionBound) (bool, error) {
	if !t.hasDefault() {
		return false, nil
	}
	deparsed, differs, err := deparsedDefaultExclusion(ctx, q, key, b)
	if err != nil {
		return false, err
	}
	return differs && t.deflt.expr == deparsed, nil
}

// deparsedDefaultExclusion renders the DEFAULT partition's exclusion of the
// bound under the deparsed key, and reports whether the key has a column
// the deparser renders differently.
func deparsedDefaultExclusion(ctx context.Context, q querier, key attachKey, b statement.PartitionBound) (string, bool, error) {
	deparsed, differs := key.deparsedKey()
	if !differs {
		return "", false, nil
	}
	resolved, err := resolveAttachBound(ctx, q, deparsed, b)
	if err != nil {
		return "", false, err
	}
	_, exclusion, err := attachBoundCheck(deparsed, resolved)
	if err != nil {
		return "", false, err
	}
	return exclusion, exclusion != "", nil
}

// takesDeparsedProof reports whether the attach takes the deparsed proof:
// nothing holds the current proof's name, and a CHECK holds the deparsed
// one's. A constraint under the deparsed name that is no CHECK is not the
// proof, and is left to the table.
func takesDeparsedProof(ctx context.Context, q querier, current, deparsed attachProof) (bool, error) {
	state, _, err := readAttachProof(ctx, q, current)
	if err != nil {
		return false, err
	}
	if state != attachProofAddNeeded {
		return false, nil
	}
	state, _, err = readAttachProof(ctx, q, deparsed)
	if errors.Is(err, errAttachProofNameTaken) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state != attachProofAddNeeded, nil
}
