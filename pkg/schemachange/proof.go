package schemachange

import "encoding/json"

// Proof is the plain view of a BuiltShadow: the same facts as its accessors,
// as exported fields a checkpoint can encode and decode. A resume decodes
// the checkpoint it kept into a Proof and compares it with the Proof of what
// InspectShadow returned; the two are equal exactly when the shadow the
// inspection found is the one the build produced, since every field is
// derived from the catalog the same way on both paths. Proof is a view only:
// nothing turns it back into a BuiltShadow, so the copier and cutover still
// accept only a value the builder or the inspection returned.
type Proof struct {
	// Schema is the schema holding both the source and the shadow.
	Schema string `json:"schema"`
	// SourceTable is the source table name.
	SourceTable string `json:"source_table"`
	// ShadowTable is the shadow table name.
	ShadowTable string `json:"shadow_table"`
	// SourceOID is the source relation's OID as resolved inside the build.
	SourceOID uint32 `json:"source_oid"`
	// ShadowOID is the shadow relation's OID as created by the build.
	ShadowOID uint32 `json:"shadow_oid"`
	// SourceFingerprint is the digest of the source's introspected model.
	SourceFingerprint string `json:"source_fingerprint"`
	// TargetFingerprint is the digest of the shadow's introspected model.
	TargetFingerprint string `json:"target_fingerprint"`
	// IdentityColumns are the source identity columns cutover hands over.
	IdentityColumns []IdentityColumn `json:"identity_columns"`
	// Fidelity is the source's metadata snapshot at build time.
	Fidelity FidelitySnapshot `json:"fidelity"`
	// ShadowFidelity is the shadow's metadata snapshot as the gated
	// statement left it.
	ShadowFidelity FidelitySnapshot `json:"shadow_fidelity"`
	// CopyColumns are the columns the copier moves.
	CopyColumns []string `json:"copy_columns"`
	// Conversions are the USING expressions the copier converts retyped
	// copy columns with, by column; absent when the change retypes none.
	Conversions map[string]string `json:"conversions,omitempty"`
	// ConversionFingerprint is the digest of the catalog entries the
	// conversion expressions resolve among, as the build read them; absent
	// exactly when Conversions is.
	ConversionFingerprint string `json:"conversion_fingerprint,omitempty"`
	// Partitions are, for the root of a partition tree, every source
	// partition at every depth paired with its shadow partition, parents
	// before their partitions, as the build paired them; absent for a
	// plain table. A resume compares them with the catalog, so a partition
	// replaced while the run was stopped is seen, and after the swap they
	// are the only record of which partitions the old root kept.
	Partitions []PartitionProof `json:"partitions,omitempty"`
}

// PartitionProof is one source partition of a tree and its shadow
// partition, as the build paired them.
type PartitionProof struct {
	// Source, Shadow, and Parent are names in the tree's schema: the source
	// partition, its shadow partition, and the source partition's parent.
	Source string `json:"source"`
	Shadow string `json:"shadow"`
	Parent string `json:"parent"`
	// Bound is the partition's bound as the server prints it.
	Bound string `json:"bound"`
	// PartitionKey is the partition's own key when it is sub-partitioned,
	// as pg_get_partkeydef prints it; absent for a leaf.
	PartitionKey string `json:"partition_key,omitempty"`
	// SourceOID and ShadowOID are the two partitions' pg_class.oid.
	SourceOID uint32 `json:"source_oid"`
	ShadowOID uint32 `json:"shadow_oid"`
}

// Proof returns the plain view of the built shadow: each field is what the
// accessor of the same name returns.
func (b BuiltShadow) Proof() Proof {
	return Proof{
		Schema:                b.schema,
		SourceTable:           b.source,
		ShadowTable:           b.shadow,
		SourceOID:             b.sourceOID,
		ShadowOID:             b.shadowOID,
		SourceFingerprint:     b.sourceFingerprint,
		TargetFingerprint:     b.targetFingerprint,
		IdentityColumns:       b.IdentityColumns(),
		Fidelity:              b.fidelity,
		ShadowFidelity:        b.shadowFidelity,
		CopyColumns:           b.CopyColumns(),
		Conversions:           b.Conversions(),
		ConversionFingerprint: b.conversionFingerprint,
		Partitions:            b.tree.proof(),
	}
}

// MarshalJSON encodes the built shadow as its Proof, so a checkpoint can
// store a BuiltShadow directly. BuiltShadow has no UnmarshalJSON on purpose:
// decode into a Proof instead.
func (b BuiltShadow) MarshalJSON() ([]byte, error) {
	return json.Marshal(b.Proof())
}
