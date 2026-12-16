package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestClaimNextFingerprint(t *testing.T) {
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalHost, Subject: "one", Actor: "worker"})
	got := claimNextFingerprint(ctx, db.ClaimNextReadyParams{Actor: "worker", TTL: time.Minute, Labels: []string{"queue"}})
	require.Equal(t, "361db0acf3a173ce93ff240cffa0c57355150bdaeace0759750f5c3127048666", got)
}
