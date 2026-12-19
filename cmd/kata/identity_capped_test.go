package main

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/testenv"
)

// An activation manager can start a stopped service on the first socket probe.
func TestIdentityGuideWarnsBeforeSocketProbe(t *testing.T) {
	setupKataEnv(t)
	t.Chdir(t.TempDir())
	env := testenv.New(t, testenv.WithAuthToken("endpoint-fixture"))
	var probes atomic.Int32
	path, _ := unixConsumerEndpoint(t, env.URL, func(r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			probes.Add(1)
		}
	})
	t.Setenv("KATA_SERVER", "unix://"+path)
	for _, command := range []string{"locate", "diagnose"} {
		resetFlags(t)
		before := probes.Load()
		_, _, err := executeRootCapture(t, t.Context(), "daemon", command, "--json")
		require.NoError(t, err)
		require.Greater(t, probes.Load(), before, "%s must demonstrate the activation trigger", command)
	}
	guide := strings.Join(strings.Fields(agentguide.IdentityGuide), " ")
	preflight := strings.Index(guide, "Before any probe")
	require.GreaterOrEqual(t, preflight, 0)
	require.Less(t, preflight, strings.Index(guide, "kata daemon locate --json"))
	require.Contains(t, guide, "locate and diagnose can activate a managed socket")
	require.Contains(t, guide, "without an operator when these facts are already known")
}
