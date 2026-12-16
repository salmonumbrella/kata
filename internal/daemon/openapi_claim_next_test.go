package daemon

import (
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"
)

func TestOpenAPIClaimNextRequiredNullableIssue(t *testing.T) {
	doc := OpenAPIDocument()
	schema := doc.Components.Schemas.Map()["ClaimNextResponseBody"]
	require.NotNil(t, schema)
	require.Contains(t, schema.Required, "issue")
	require.Contains(t, schema.Required, "reused")
	result := &huma.ValidateResult{}
	huma.Validate(doc.Components.Schemas, schema, huma.NewPathBuffer(nil, 0), huma.ModeReadFromServer, map[string]any{"issue": nil, "reused": false}, result)
	require.Empty(t, result.Errors)
}
