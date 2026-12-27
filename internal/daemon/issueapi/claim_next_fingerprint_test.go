package issueapi

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func TestClaimNextReadyLegacyFingerprint(t *testing.T) {
	got, err := claimNextFingerprint("01ARZ3NDEKTSV4RRFFQ69G5FAV", "", db.ClaimNextReadyParams{Actor: "worker"})
	require.NoError(t, err)
	require.Equal(t, "648feab17c44ca54705356a8f9b6405755db6483fc072ddea3d3fb9d9b082896", got)
}
