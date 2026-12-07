package preflight

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The owner's schema refusal grants exactly the privileges the owner
// lacks, names the owner rather than the engine role, and is nil when the
// owner holds both.
func TestOwnerSchemaRefusalGrantsExactlyWhatTheOwnerLacks(t *testing.T) {
	assert.Nil(t, ownerSchemaRefusal("app_owner", "app", true, true, ownerBuildHint))

	both := ownerSchemaRefusal("app_owner", "app", false, false, ownerBuildHint)
	require.NotNil(t, both)
	assert.Equal(t, TierCopyAndSwap, both.Tier)
	assert.Equal(t, "app_owner", both.Owner)
	assert.Equal(t, `GRANT USAGE, CREATE ON SCHEMA "app" TO "app_owner"`, both.Grant)
	assert.Equal(t, "has_schema_privilege(app_owner, app, 'USAGE') AND has_schema_privilege(app_owner, app, 'CREATE')", both.Check)
	assert.Contains(t, both.Error(), "table owner app_owner lacks access for")

	createOnly := ownerSchemaRefusal("app_owner", "app", true, false, ownerBuildHint)
	require.NotNil(t, createOnly)
	assert.Equal(t, `GRANT CREATE ON SCHEMA "app" TO "app_owner"`, createOnly.Grant)

	usageOnly := ownerSchemaRefusal("app_owner", "app", false, true, ownerDiscardHint)
	require.NotNil(t, usageOnly)
	assert.Equal(t, `GRANT USAGE ON SCHEMA "app" TO "app_owner"`, usageOnly.Grant)
	assert.Equal(t, ownerDiscardHint, usageOnly.Hint)
}

// A missing owner or schema is named, since a dropped role and a dropped
// schema have different remedies.
func TestOwnerOrSchemaGoneNamesWhichIsGone(t *testing.T) {
	const prefix = "check owner app_owner's access to schema app: "
	assert.EqualError(t, ownerOrSchemaGoneError("app_owner", "app", "orders", false, true),
		prefix+"the owner role of app.orders no longer exists")
	assert.EqualError(t, ownerOrSchemaGoneError("app_owner", "app", "orders", true, false),
		prefix+"the schema of app.orders no longer exists")
	assert.EqualError(t, ownerOrSchemaGoneError("app_owner", "app", "orders", false, false),
		prefix+"neither the owner role nor the schema of app.orders exists any longer")
	assert.EqualError(t, ownerOrSchemaGoneError("app_owner", "app", "orders", true, true),
		prefix+"the owner or the schema of app.orders changed while it was checked")
}
