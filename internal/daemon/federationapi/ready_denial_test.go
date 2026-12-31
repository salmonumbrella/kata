package federationapi_test

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/testenv"
)

func TestNegotiatedTwoSpokeDenialAndAtomicClaim(t *testing.T) {
	ctx := t.Context()
	root := federationtest.NewRecoveryRoot(t, "sqlite")
	create := func(title string, priority int64) db.Issue {
		t.Helper()
		issue, _, err := root.Store.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
			ProjectID: root.Project.ID, Author: root.Account, Title: title, Priority: &priority,
		})
		require.NoError(t, err)
		return issue
	}
	urgent := create("urgent", 0)
	other := create("alternative", 4)
	first := federationtest.NewRelayMatrixNode(t, "sqlite", "first-member")
	second := federationtest.NewRelayMatrixNode(t, "sqlite", "second-member")
	for _, node := range []*federationtest.RelayMatrixNode{first, second} {
		federationtest.EnrollRelayMatrixReplica(t, root, node, "spoke-project", false)
		federationtest.SyncRelayMatrixNode(t, node)
	}
	binding, err := second.Store.FederationBindingByProject(ctx, second.Project.ID)
	require.NoError(t, err)
	require.NotNil(t, binding.RelayConfig)
	require.Equal(t, []string{root.Store.InstanceUID(), second.Store.InstanceUID()}, binding.RelayConfig.HubPath)
	target := &testenv.Env{URL: second.HTTP.URL, HTTP: second.HTTP.Client()}
	headers := map[string]string{"Authorization": "Bearer " + second.UserToken}
	project := daemontest.ProjectPath(second.Project.ID)
	type row struct {
		UID        string `json:"uid"`
		KnownLease bool   `json:"known_lease"`
		Order      int64  `json:"lease_refusal_order"`
	}
	ready := func(path string) []row {
		t.Helper()
		resp, raw := daemontest.EnvDoRaw(t, target, http.MethodGet, path, nil, headers)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var out struct {
			Issues []row `json:"issues"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		return out.Issues
	}
	status, acquired := federationtest.RelayClaimAction(t, first, urgent.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, acquired.Granted)
	const query = "?sort=priority&unowned=true"
	require.Equal(t, []row{{UID: urgent.UID}}, ready(project+"/ready"+query+"&limit=1"))
	resp, raw := daemontest.EnvDoRaw(t, target, http.MethodPost,
		daemontest.IssuePathRef(second.Project.ID, urgent.UID, "actions/claim"),
		map[string]any{"actor": second.Account, "if_unowned": true, "ttl_seconds": 300}, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	rows := ready(project + "/ready" + query)
	require.Len(t, rows, 2)
	require.Equal(t, row{UID: other.UID}, rows[0])
	require.Equal(t, urgent.UID, rows[1].UID)
	require.True(t, rows[1].KnownLease)
	require.Positive(t, rows[1].Order)
	require.Equal(t, rows, ready("/api/v1/ready"+query))
	require.Equal(t, rows[:1], ready(project+"/ready"+query+"&limit=1"))

	// A repeated definitive denial advances its advisory retry order.
	resp, raw = daemontest.EnvDoRaw(t, target, http.MethodPost,
		daemontest.IssuePathRef(second.Project.ID, urgent.UID, "actions/claim"),
		map[string]any{"actor": second.Account, "if_unowned": true, "ttl_seconds": 300}, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	repeated := ready(project + "/ready" + query)
	require.Len(t, repeated, 2)
	require.Equal(t, rows[0], repeated[0])
	require.Equal(t, urgent.UID, repeated[1].UID)
	require.Greater(t, repeated[1].Order, rows[1].Order)
	rows = repeated

	// Preserve the endpoint and project while changing the negotiated configuration.
	// The old observation must no longer match the current binding.
	original := *binding.RelayConfig
	changed := original
	changed.ServeDownstream = true
	_, err = second.Store.SetRelayBindingConfig(ctx, second.Project.ID, changed, original)
	require.NoError(t, err)
	require.Equal(t, []row{{UID: urgent.UID}}, ready(project+"/ready"+query+"&limit=1"))
	_, err = second.Store.SetRelayBindingConfig(ctx, second.Project.ID, original, changed)
	require.NoError(t, err)
	require.Equal(t, rows, ready(project+"/ready"+query))

	status, released := federationtest.RelayClaimAction(t, first, urgent.UID, "release", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, released.Granted)
	// The hint can survive a release, but cannot influence authoritative selection.
	require.Equal(t, rows, ready(project+"/ready"+query))
	resp, raw = daemontest.EnvDoRaw(t, target, http.MethodPost, project+"/ready/actions/claim",
		map[string]any{"actor": second.Account, "ttl_seconds": 300}, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var claim api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &claim))
	require.True(t, claim.Held)
	require.NotNil(t, claim.Issue)
	require.Equal(t, urgent.UID, claim.Issue.UID)
	require.NotNil(t, claim.Issue.Owner)
	require.Equal(t, []row{{UID: urgent.UID}}, ready(project+"/ready?owner="+*claim.Issue.Owner))
}
