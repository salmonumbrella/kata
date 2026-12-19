package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestShowLocalAttributionClientSynthetic(t *testing.T) {
	const portable = `{"uid":"comment","issue_uid":"issue","project_id":7,"author":"writer","body":"moved evidence","created_at":"2026-01-01T00:00:00Z","reply":{"uid":"target","issue_uid":"other","project_id":7,"kind":"reply","author":"reviewer","body":"target","created_at":"2026-01-01T00:00:00Z"}}`
	const snapshot = `{"selected":{"issue":{"uid":"issue"},"comments":[{"uid":"comment","issue_uid":"issue","project_id":7,"author":"writer","body":"moved evidence","created_at":"2026-01-01T00:00:00Z","reply":{"uid":"target","issue_uid":"other","project_id":7,"kind":"reply","author":"reviewer","body":"target","created_at":"2026-01-01T00:00:00Z"},"local_attribution":{"model":"synthetic-model","harness":"pi","matched_by":"window"},"reply_local_attribution":{"model":"synthetic-model","harness":"pi","matched_by":"window"}}]}}`
	for _, tc := range []struct {
		name   string
		status int
		want   bool
	}{{"authorized", 200, true}, {"unavailable", 503, false}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v1/ui/snapshot", r.URL.Path)
				if tc.status != 200 {
					w.WriteHeader(tc.status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(snapshot))
			}))
			defer srv.Close()
			client, err := kataclient.NewWithHTTPClient(srv.URL, srv.Client())
			require.NoError(t, err)
			var comment cliShowComment
			require.NoError(t, json.Unmarshal([]byte(portable), &comment))
			var show showResponseForCLI
			show.Issue.UID = "issue"
			show.Comments = []cliShowComment{comment}
			mergeShowLocalAttribution(t.Context(), client, &show)
			var output bytes.Buffer
			require.NoError(t, printCommentAnnotations(&output, show.Comments[0]))
			if tc.want {
				require.NotNil(t, show.Comments[0].LocalAttribution)
				require.Contains(t, output.String(), "pi/synthetic-model")
			} else {
				require.Nil(t, show.Comments[0].LocalAttribution)
				require.NotContains(t, output.String(), "synthetic-model")
			}
		})
	}
}
