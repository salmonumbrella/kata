package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func TestUIETagRejectsPreviousRepresentation(t *testing.T) {
	intent := map[string]string{"view": "inbox"}
	policy := uiPolicy{}
	old, err := json.Marshal(struct {
		ContractVersion string   `json:"contract_version"`
		Intent          any      `json:"intent"`
		Cursor          int64    `json:"cursor"`
		Policy          uiPolicy `json:"policy"`
	}{api.UISnapshotContractVersion, intent, 42, policy})
	require.NoError(t, err)
	digest := sha256.Sum256(old)
	oldValidator := `"` + hex.EncodeToString(digest[:]) + `"`
	current, err := makeUIETag(intent, 42, policy)
	require.NoError(t, err)
	require.False(t, matchesStrongETag(oldValidator, current))
}
