package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/uid"
)

func TestHubCreateCLIClassifiesSingleUseFailures(t *testing.T) {
	issue, err := uid.New()
	require.NoError(t, err)
	event, err := uid.New()
	require.NoError(t, err)
	project, err := uid.New()
	require.NoError(t, err)
	pending := api.JSONMap{"sent": true, "pending": true, "issue_uid": issue, "event_uid": event, "project_uid": project, "reused": false}
	for _, tc := range []struct {
		name       string
		status     int
		wireStatus int
		code       string
		data       api.JSONMap
		want       string
	}{
		{"internal", 500, 500, "internal", nil, "create_outcome_unknown"},
		{"proxy", 502, 502, "upstream_error", nil, "create_outcome_unknown"},
		{"unavailable", 503, 503, "access_unavailable", nil, "create_outcome_unknown"},
		{"busy", 429, 429, "server_busy", nil, "create_outcome_unknown"},
		{"unsupported", 404, 404, "not_found", nil, "create_outcome_unknown"},
		{"wrong_status", 500, 409, "idempotency_mismatch", nil, "create_outcome_unknown"},
		{"false_pending", 503, 503, "hub_create_pending", nil, "create_outcome_unknown"},
		{"contradictory", 409, 409, "hub_create_not_sent", pending, "create_outcome_unknown"},
		{"known_pending", 503, 503, "hub_create_pending", pending, "hub_create_pending"},
		{"known_not_sent", 409, 409, "hub_create_not_sent", api.JSONMap{"sent": false, "pending": false}, "hub_create_not_sent"},
		{"mismatch", 409, 409, "idempotency_mismatch", nil, "idempotency_mismatch"},
		{"deleted", 409, 409, "idempotency_deleted", nil, "idempotency_deleted"},
		{"duplicates", 409, 409, "duplicate_candidates", nil, "duplicate_candidates"},
		{"denied", 403, 403, "hub_create_denied", nil, "hub_create_denied"},
		{"validation", 400, 400, "validation", nil, "validation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			path := fakeProjectPath + "/issues:via-hub"
			response := fakeError(tc.wireStatus, tc.code, "synthetic disposition")
			response.Error.Data = tc.data
			d.RespondStatus("POST "+path, tc.status, response)
			_, _, err := d.Run("--as", "tester", "create", "Prepare inventory", "--via-hub", "--idempotency-key", "inventory-r3")
			var got *cli.Error
			require.ErrorAs(t, err, &got)
			require.Equal(t, tc.want, got.Code)
			require.Len(t, d.Requests("POST", path), 1)
			require.Empty(t, d.Requests("POST", fakeProjectPath+"/issues"))
			if tc.want == "create_outcome_unknown" {
				require.NotContains(t, got.Message, "synthetic disposition")
				require.Empty(t, got.Data)
			}
		})
	}
}
