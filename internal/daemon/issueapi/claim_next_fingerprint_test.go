package issueapi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func TestClaimNextReadyLegacyFingerprint(t *testing.T) {
	got, err := claimNextFingerprint("01ARZ3NDEKTSV4RRFFQ69G5FAV", "", db.ClaimNextReadyParams{
		Actor: "worker", Principal: db.ClaimPrincipal{Holder: "worker"}, TTL: 300 * time.Second,
	})
	require.NoError(t, err)
	require.Equal(t, "fa03cebc1ea188a5467b29c048c1e635239b210e18f74e4f4e49c3d948f2b83a", got)
}
