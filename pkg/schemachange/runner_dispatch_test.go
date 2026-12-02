package schemachange

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// resumableShadow is a built shadow of public.c200 with a recorded source
// comment, the stopped live run's row for it, and that row's proof: what a
// resume compares the shadow under the derived name against.
func resumableShadow() (BuiltShadow, checkpoint.Checkpoint, Proof) {
	built := BuiltShadow{
		schema: "public", source: "c200", shadow: "_pgsprite_c200_new",
		sourceOID: 100, shadowOID: 200,
		sourceFingerprint: "sha256:src", targetFingerprint: "sha256:tgt",
		fidelity:       FidelitySnapshot{Owner: "app", Comment: "orders"},
		shadowFidelity: FidelitySnapshot{Owner: "app"},
		copyColumns:    []string{"id"},
	}
	cp := checkpoint.Checkpoint{Schema: "public", Table: "c200", ShadowTable: built.ShadowTable(),
		SourceFingerprint: built.SourceFingerprint(), TargetFingerprint: built.TargetFingerprint(),
		SlotName: "pgsprite_c200", PublicationName: "pgsprite_c200", Phase: checkpoint.PhaseVerifying}
	return built, cp, built.Proof()
}

// A resume blames the source only when the shadow under the derived name
// is still the row's: a source altered, re-described, or dropped and
// created again with the same shape is resume-source-changed; a changed
// shadow, or both fingerprints moved, is the row's mismatch; either names
// what the run leaves, since the row names the shadow under the derived
// name; an unchanged shadow and source resume.
func TestCheckRowDescribesClassifiesWhoChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*BuiltShadow)
		want   RefusalCause
	}{
		"nothing changed":            {func(*BuiltShadow) {}, ""},
		"source fingerprint":         {func(b *BuiltShadow) { b.sourceFingerprint = "sha256:altered" }, CauseResumeSourceChanged},
		"source comment":             {func(b *BuiltShadow) { b.fidelity.Comment = "changed by hand" }, CauseResumeSourceChanged},
		"source dropped and created": {func(b *BuiltShadow) { b.sourceOID = 999 }, CauseResumeSourceChanged},
		"source recreated with another comment": {func(b *BuiltShadow) {
			b.sourceOID, b.fidelity.Comment = 999, "restored"
		}, CauseResumeSourceChanged},
		"shadow comment":  {func(b *BuiltShadow) { b.shadowFidelity.Comment = "changed by hand" }, CauseResumeRowMismatch},
		"shadow replaced": {func(b *BuiltShadow) { b.shadowOID = 777 }, CauseResumeRowMismatch},
		"source replaced and shadow replaced": {func(b *BuiltShadow) {
			b.sourceOID, b.shadowOID = 999, 777
		}, CauseResumeRowMismatch},
		"both fingerprints": {func(b *BuiltShadow) {
			b.sourceFingerprint, b.targetFingerprint = "sha256:altered", "sha256:other"
		}, CauseResumeRowMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			built, cp, row := resumableShadow()
			tc.change(&built)
			err := checkRowDescribes(cp, row, built)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, tc.want, RefusalCauseOf(err))
			standing, ok := errors.AsType[*StandingRunError](err)
			require.True(t, ok, "the refusal names what the run leaves")
			assert.Equal(t, HoldReplicationSlot, standing.Hold)
			assert.Equal(t, cp.ShadowTable, standing.Shadow)
		})
	}
}

// A row naming a shadow other than the one under the derived name is the
// row's mismatch and names nothing the run leaves: the shadow it records
// is not the one a restart or a discard of the table drops.
func TestCheckRowDescribesNamesNothingForAnotherShadow(t *testing.T) {
	built, cp, row := resumableShadow()
	cp.ShadowTable = "_pgsprite_c200_other"
	err := checkRowDescribes(cp, row, built)
	assert.Equal(t, CauseResumeRowMismatch, RefusalCauseOf(err))
	_, ok := errors.AsType[*StandingRunError](err)
	assert.False(t, ok)
}

// A row whose proof differs from the re-derived one in its conversion
// fingerprint alone is the copy's drift, which a resume goes on past once
// the change is undone, and names what the run leaves meanwhile.
func TestCheckRowDescribesNamesWhatAConversionDriftLeaves(t *testing.T) {
	built, cp, _ := resumableShadow()
	built.conversions = map[string]string{"amount": "amount * 100"}
	built.conversionFingerprint = "sha256:now"
	row := built.Proof()
	row.ConversionFingerprint = "sha256:build"
	err := checkRowDescribes(cp, row, built)
	assert.Equal(t, CauseCopyConversionDrift, RefusalCauseOf(err))
	standing, ok := errors.AsType[*StandingRunError](err)
	require.True(t, ok, "the refusal names what the run leaves")
	assert.Equal(t, HoldReplicationSlot, standing.Hold)
}

// convertingProof is the proof of a shadow that retypes qty through a USING
// expression, with the conversion fingerprint the build read.
func convertingProof(fingerprint string) Proof {
	return Proof{
		Schema:                "app",
		SourceTable:           "orders",
		ShadowTable:           "_orders_shadow",
		SourceOID:             16384,
		ShadowOID:             16400,
		SourceFingerprint:     "source",
		TargetFingerprint:     "target",
		CopyColumns:           []string{"id", "qty"},
		Conversions:           map[string]string{"qty": "(qty * 1)::bigint"},
		ConversionFingerprint: fingerprint,
	}
}

// A row whose proof differs from the re-derived one in its conversion
// fingerprint alone describes the shadow the build made over a catalog
// that changed under its conversions: the copy's own drift.
func TestOnlyConversionsDriftedWhenTheFingerprintAloneDiffers(t *testing.T) {
	drifted, err := onlyConversionsDrifted(convertingProof("sha256:build"), convertingProof("sha256:now"))
	require.NoError(t, err)
	assert.True(t, drifted)
}

// A row written without a fingerprint, by an engine that recorded none,
// differs from the re-derived proof because of the row, not the catalog,
// so it is not drift.
func TestOnlyConversionsDriftedIsFalseForARowWithoutAFingerprint(t *testing.T) {
	drifted, err := onlyConversionsDrifted(convertingProof(""), convertingProof("sha256:now"))
	require.NoError(t, err)
	assert.False(t, drifted)
}

// A row whose proof differs in any other field as well describes another
// shadow, whatever its fingerprint says.
func TestOnlyConversionsDriftedIsFalseWhenAnotherFieldDiffers(t *testing.T) {
	derived := convertingProof("sha256:now")
	derived.ShadowOID = 16500
	drifted, err := onlyConversionsDrifted(convertingProof("sha256:build"), derived)
	require.NoError(t, err)
	assert.False(t, drifted)
}
