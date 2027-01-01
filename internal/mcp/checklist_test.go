package mcpserver

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const checklistItemID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

func TestChecklistSkipRequiresDaemonAPI(t *testing.T) {
	var writes atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/health", r.URL.Path)
		writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.160.0"})
	})
	session := connectTestServerWithClient(t, client)
	values := map[string]any{"checklist": []any{map[string]any{"id": checklistItemID, "text": "Review", "done": false, "skipped": true}}}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"kata_checklist", map[string]any{"ref": "abc1", "action": "skip", "item_id": checklistItemID}},
		{"kata_create", map[string]any{"title": "Review", "idempotency_key": "skip-test", "metadata": values}},
		{"kata_edit", map[string]any{"ref": "abc1", "metadata": values}},
		{"kata_set_metadata", map[string]any{"ref": "abc1", "patch": values}},
		{"kata_recurrence_update", map[string]any{
			"action": "create", "initial_issue_ref": "abc1", "dtstart": "2026-09-01", "rrule": "FREQ=WEEKLY", "timezone": "UTC",
			"template": map[string]any{"title": "Weekly review", "metadata": values},
		}},
		{"kata_recurrence_update", map[string]any{
			"action": "patch", "uid": "01ARZ3NDEKTSV4RRFFQ69G5FAW", "revision": 1,
			"template_patch": map[string]any{"metadata": values},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tc.name, Arguments: tc.args})
			require.NoError(t, err)
			require.True(t, result.IsError)
			require.Contains(t, string(mustJSON(t, result.Content)), "requires daemon API 0.161.0 or newer")
			require.Zero(t, writes.Load())
		})
	}
}

func TestIssueWritesPreserveRawChecklistNumbers(t *testing.T) {
	const values = `{"checklist":[{"id":"` + checklistItemID + `","text":"Review","done":false,"skipped":true,"extra":{"n":9007199254740993,"decimal":1.0000000000000000001,"small":1e-400}}],"other":1.2500}`
	for _, tc := range []struct{ name, args, path, field string }{
		{"kata_create", `{"title":"Review","idempotency_key":"exact","metadata":` + values + `}`, "/api/v1/projects/42/issues", "metadata"},
		{"kata_edit", `{"ref":"abc1","metadata":` + values + `}`, "/api/v1/projects/42/issues/abc1/metadata", "patch"},
		{"kata_set_metadata", `{"ref":"abc1","patch":` + values + `}`, "/api/v1/projects/42/issues/abc1/metadata", "patch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					assert.Equal(t, "/api/v1/health", r.URL.Path)
					writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.161.0"})
					return
				}
				writes.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, tc.path, r.URL.Path)
				decoder := json.NewDecoder(r.Body)
				decoder.UseNumber()
				var body map[string]any
				if assert.NoError(t, decoder.Decode(&body)) {
					assert.Equal(t, map[string]any{
						"checklist": []any{map[string]any{
							"id": checklistItemID, "text": "Review", "done": false, "skipped": true,
							"extra": map[string]any{"n": json.Number("9007199254740993"), "decimal": json.Number("1.0000000000000000001"), "small": json.Number("1e-400")},
						}},
						"other": json.Number("1.2500"),
					}, body[tc.field])
				}
				_, _ = w.Write(daemonResponse(r))
			})
			session := connectTestServerWithClient(t, client)
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
				Name: tc.name, Arguments: json.RawMessage(tc.args),
			})
			require.NoError(t, err)
			require.False(t, result.IsError, "%s", mustJSON(t, result.Content))
			require.Equal(t, int32(1), writes.Load())
		})
	}
}

func TestRecurrenceUpdatePreservesRawChecklistNumbers(t *testing.T) {
	const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	const metadata = `{"checklist":[{"id":"` + checklistItemID + `","text":"Review","done":false,"extra":{"n":9007199254740993}}]}`
	for _, tc := range []struct {
		method string
		path   string
		args   string
		status int
	}{
		{http.MethodPost, "/api/v1/projects/42/recurrences",
			`{"action":"create","initial_issue_ref":"abc1","dtstart":"2026-09-01","rrule":"FREQ=WEEKLY","timezone":"UTC","template":{"title":"Review","metadata":` + metadata + `}}`, http.StatusCreated},
		{http.MethodPatch, "/api/v1/projects/42/recurrences/" + uid,
			`{"action":"patch","uid":"` + uid + `","revision":7,"template_patch":{"metadata":` + metadata + `}}`, http.StatusOK},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var writes atomic.Int32
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				writes.Add(1)
				assert.Equal(t, tc.method, r.Method)
				assert.Equal(t, tc.path, r.URL.Path)
				if tc.method == http.MethodPatch {
					assert.Equal(t, `"rev-7"`, r.Header.Get("If-Match"))
				}
				var body struct {
					Template struct {
						Metadata map[string]any `json:"metadata"`
					} `json:"template"`
				}
				decoder := json.NewDecoder(r.Body)
				decoder.UseNumber()
				if assert.NoError(t, decoder.Decode(&body)) {
					assert.Equal(t, map[string]any{"checklist": []any{map[string]any{
						"id": checklistItemID, "text": "Review", "done": false,
						"extra": map[string]any{"n": json.Number("9007199254740993")},
					}}}, body.Template.Metadata)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"recurrence":{"uid":"` + uid + `","template_labels":[],"template_metadata":{}},"changed":true}`))
			})
			session := connectTestServerWithClient(t, client)
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
				Name: "kata_recurrence_update", Arguments: json.RawMessage(tc.args),
			})
			require.NoError(t, err)
			require.False(t, result.IsError, "%s", mustJSON(t, result.Content))
			require.Equal(t, int32(1), writes.Load())
		})
	}
}

func TestChecklistRoundTrip(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Review export", "idempotency_key": "checklist"})
	ref := created["issue"].(map[string]any)["ref"]
	add := map[string]any{"ref": ref, "action": "add", "text": "Read report"}
	first := callAdministrationTool(t, session, "kata_checklist", add)
	second := callAdministrationTool(t, session, "kata_checklist", add)
	id := second["item_id"]
	require.NotEmpty(t, id)
	require.NotEqual(t, id, first["item_id"])
	stale, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_checklist", Arguments: map[string]any{
		"ref": ref, "action": "remove", "item_id": id, "revision": first["issue"].(map[string]any)["revision"],
	}})
	require.NoError(t, err)
	require.True(t, stale.IsError)
	assert.Contains(t, string(mustJSON(t, stale.Content)), "revision_conflict")
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "done", "item_id": id})
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "rename", "item_id": id, "text": "Review logs"})
	items := func() []any {
		shown := callAdministrationTool(t, session, "kata_show", map[string]any{"ref": ref})
		return shown["issue"].(map[string]any)["metadata"].(map[string]any)["checklist"].([]any)
	}
	require.Equal(t, []any{
		map[string]any{"id": first["item_id"], "text": "Read report", "done": false},
		map[string]any{"id": id, "text": "Review logs", "done": true},
	}, items())
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "skip", "item_id": id})
	require.Equal(t, map[string]any{"id": id, "text": "Review logs", "done": false, "skipped": true}, items()[1])
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "undone", "item_id": id})
	require.Equal(t, false, items()[1].(map[string]any)["done"])
	require.NotContains(t, items()[1].(map[string]any), "skipped")
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "remove", "item_id": id})
	callToolError(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "done", "item_id": id})
	require.Len(t, items(), 1)
}

func TestChecklistGuardsSnapshotAndPreservesFields(t *testing.T) {
	var writes atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/projects/42/issues/abc1/metadata", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"issue":{"short_id":"abc1","revision":7,"metadata":{"other":"keep","checklist":[{"id":"` + checklistItemID + `","text":"Read","done":false,"extra":{"n":9007199254740993}}]}}}`))
			return
		}
		writes.Add(1)
		assert.Equal(t, `"rev-7"`, r.Header.Get("If-Match"))
		assertChecklistDonePatch(t, r)
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = w.Write([]byte(`{"status":412,"error":{"code":"revision_conflict","message":"issue revision is 8"}}`))
	})
	session := connectTestServerWithClient(t, client)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_checklist", Arguments: map[string]any{"ref": "abc1", "action": "done", "item_id": checklistItemID}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, string(mustJSON(t, result.Content)), "revision_conflict")
	require.Equal(t, int32(1), writes.Load())
}

func assertChecklistDonePatch(t *testing.T, r *http.Request) {
	t.Helper()
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	var body map[string]any
	if assert.NoError(t, decoder.Decode(&body)) {
		item := map[string]any{
			"id": checklistItemID, "text": "Read", "done": true,
			"extra": map[string]any{"n": json.Number("9007199254740993")},
		}
		assert.Equal(t, map[string]any{"checklist": []any{item}}, body["patch"])
	}
}

func TestChecklistInvalidArgumentsNameFieldBeforeLookup(t *testing.T) {
	session := connectTestServerWithClient(t, inertTestClient(t))
	for _, tc := range []struct {
		action string
		fields map[string]any
		want   string
	}{
		{"add", map[string]any{"text": "Read", "item_id": checklistItemID}, "item_id"},
		{"done", map[string]any{"item_id": checklistItemID, "text": "Read"}, "text"},
		{"add", map[string]any{"text": ""}, "blank"},
		{"rename", map[string]any{"item_id": checklistItemID, "text": "   "}, "blank"},
		{"remove", map[string]any{"item_id": "01arz3ndektsv4rrffq69g5fav"}, "uppercase Crockford"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			tc.fields["ref"], tc.fields["action"] = "abc1", tc.action
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_checklist", Arguments: tc.fields})
			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, tc.want)
		})
	}
}
