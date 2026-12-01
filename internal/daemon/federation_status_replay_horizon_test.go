package daemon_test

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// federationStatusRawEntries reads a status route and returns each entry as
// raw JSON keyed by project name, so a test can tell an omitted key from zero.
func federationStatusRawEntries(t *testing.T, env *testenv.Env, path string) map[string]map[string]json.RawMessage {
	t.Helper()
	resp, raw := envDoRaw(t, env, http.MethodGet, path, nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		Statuses []map[string]json.RawMessage `json:"statuses"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	out := make(map[string]map[string]json.RawMessage, len(body.Statuses))
	for _, entry := range body.Statuses {
		var name string
		require.NoError(t, json.Unmarshal(entry["project_name"], &name))
		out[name] = entry
	}
	return out
}

func requireReplayHorizon(t *testing.T, entry map[string]json.RawMessage, want int64) {
	t.Helper()
	raw, ok := entry["replay_horizon_event_id"]
	require.True(t, ok, "replay_horizon_event_id missing from %v", entry)
	var got int64
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, want, got)
}

// Both status routes carry the stored replay horizon for hub and direct spoke
// bindings, keep it for a disabled spoke, and omit it for relay spokes and
// provider entries that have no binding.
func TestFederationStatusReportsStoredReplayHorizon(t *testing.T) {
	credentials := newReplicaCredentialStore()
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.FederationCredentials = credentials })
	ctx := t.Context()

	spoke, err := env.DB.CreateProject(ctx, "spoke-direct")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spoke.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373",
		HubProjectID: 42, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4H1",
		ReplayHorizonEventID: 9001, PullCursorEventID: 9005, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)

	disabled, err := env.DB.CreateProject(ctx, "spoke-disabled")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: disabled.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373",
		HubProjectID: 43, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4H2",
		ReplayHorizonEventID: 7001, Actor: "tester", Enabled: false,
	})
	require.NoError(t, err)

	hub, err := env.DB.CreateProject(ctx, "hub-local")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: hub.ID, Role: db.FederationRoleHub, HubProjectUID: hub.UID,
		ReplayHorizonEventID: 501, Enabled: true,
	})
	require.NoError(t, err)

	relay, err := env.DB.CreateProject(ctx, "spoke-relay")
	require.NoError(t, err)
	relayBinding, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: relay.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373",
		HubProjectID: 44, HubProjectUID: relay.UID,
		ReplayHorizonEventID: 3001, PushEnabled: true, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)
	rootUID := "00000000000000000000000002"
	publicKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, env.DB.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: relay.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(publicKey), PublicKey: publicKey,
	}))
	_, err = env.DB.SetRelayBindingConfig(ctx, relay.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000007",
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, env.DB.InstanceUID()}, LocalActor: relayBinding.Actor, ResetEpoch: 1,
	})
	require.NoError(t, err)

	pending, err := env.DB.CreateProject(ctx, "provider-pending")
	require.NoError(t, err)
	credentials.credentials[pending.UID] = config.FederationCredential{
		ManagedByConfig: true, SpokeProjectName: pending.Name,
		Provider: &config.FederationProviderCredential{LocalProjectUID: pending.UID, Status: "approval_required"},
	}

	global := federationStatusRawEntries(t, env, "/api/v1/federation/status")
	require.Len(t, global, 5)
	requireReplayHorizon(t, global[spoke.Name], 9001)
	requireReplayHorizon(t, global[disabled.Name], 7001)
	requireReplayHorizon(t, global[hub.Name], 501)
	assert.NotContains(t, global[relay.Name], "replay_horizon_event_id", "a relay spoke does not replay from the stored horizon")
	assert.NotContains(t, global[pending.Name], "replay_horizon_event_id", "a provider entry without a binding has no horizon")

	for _, query := range []string{"", "?compact=true&omit_errors=true"} {
		scoped := federationStatusRawEntries(t, env, projectPath(spoke.ID)+"/federation/status"+query)
		require.Len(t, scoped, 1)
		requireReplayHorizon(t, scoped[spoke.Name], 9001)
		scopedHub := federationStatusRawEntries(t, env, projectPath(hub.ID)+"/federation/status"+query)
		requireReplayHorizon(t, scopedHub[hub.Name], 501)
		scopedRelay := federationStatusRawEntries(t, env, projectPath(relay.ID)+"/federation/status"+query)
		assert.NotContains(t, scopedRelay[relay.Name], "replay_horizon_event_id")
	}
}
