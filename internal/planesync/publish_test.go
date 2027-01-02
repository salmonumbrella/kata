package planesync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func openPublishPlane(t *testing.T, origin string) issuesync.PublishSession {
	t.Helper()
	cfg := testConfig()
	cfg.APIOrigin = origin
	raw, err := EncodeConfig(cfg)
	require.NoError(t, err)
	session, err := NewAdapter(nil, planeTestClient(origin)).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "plane", SourceKey: cfg.SourceKey(), RemoteID: cfg.RemoteID(), Config: raw})
	require.NoError(t, err)
	return session
}
func publishPlanePrefix() string {
	return "/api/v1/workspaces/example-workspace/projects/" + testProjectID + "/"
}
func TestPublishPlaneTableBudget(t *testing.T) {
	header := strings.Repeat("| h ", 400) + "|\n" + strings.Repeat("| --- ", 400) + "|\n"
	medium := header + strings.Repeat("x\n", 150)
	var html strings.Builder
	require.NoError(t, publishMarkdown.Convert([]byte(medium+"\n"+medium), &html))
	require.Equal(t, 1, strings.Count(html.String(), "<table>"))
	require.True(t, strings.HasSuffix(html.String(), "<p>"+strings.TrimSpace(medium)+"</p>\n"))

	html.Reset()
	huge := header + strings.Repeat("x\n", 300)
	require.NoError(t, publishMarkdown.Convert([]byte(huge), &html))
	require.True(t, strings.HasPrefix(html.String(), "<p>"+strings.TrimSpace(huge)+"</p>\n"))

	html.Reset()
	// Charging this paragraph as 408 columns by 257 lines would leave just one cell.
	prose := strings.Repeat("x|", 407) + "x" + strings.Repeat("\ntext", 256)
	small := "| Key | Qty |\n| --- | --- |\n| Pen | 2 |"
	require.NoError(t, publishMarkdown.Convert([]byte(prose+"\n\n"+small), &html))
	require.Equal(t, 1, strings.Count(html.String(), "<table>"))

	html.Reset()
	five := "|a|b|c|d|e|\n|---|---|---|---|---|\n" + strings.Repeat("|1|2|3|4|5|\n", 15000)
	require.NoError(t, publishMarkdown.Convert([]byte(five), &html))
	require.LessOrEqual(t, html.Len(), maxDescriptionBytes)
	require.Equal(t, 15000*5, strings.Count(html.String(), "<td>"))
}

func TestPublishPlaneEscapedBodyAndRecovery(t *testing.T) {
	for _, tc := range []struct{ body, html, imported string }{
		{"", "", ""},
		{"~~Old~~ Retries wait 5~10 s, then 20~30 s.",
			"<p><del>Old</del> Retries wait 5~10 s, then 20~30 s.</p>\n",
			`~~Old~~ Retries wait 5\~10 s, then 20\~30 s.`},
		{"| Key | Qty |\n| --- | --: |\n| Pen | 2 |",
			"<table>\n<thead>\n<tr>\n<th>Key</th>\n<th style=\"text-align:right\">Qty</th>\n</tr>\n</thead>\n<tbody>\n<tr>\n<td>Pen</td>\n<td style=\"text-align:right\">2</td>\n</tr>\n</tbody>\n</table>\n",
			"| Key | Qty |\n|-----|-----|\n| Pen | 2   |"},
		{"| Code | Qty |\n| --- | --- |\n| `a \\| b` | 2 |",
			"<table>\n<thead>\n<tr>\n<th>Code</th>\n<th>Qty</th>\n</tr>\n</thead>\n<tbody>\n<tr>\n<td><code>a | b</code></td>\n<td>2</td>\n</tr>\n</tbody>\n</table>\n",
			"| Code     | Qty |\n|----------|-----|\n| `a \\| b` | 2   |"},
		{"# Heading\n\n**bold** and [link](https://example.com)", `<h1>Heading</h1>` + "\n" + `<p><strong>bold</strong> and <a href="https://example.com">link</a></p>` + "\n", "# Heading\n\n**bold** and [link](https://example.com)"},
		{"Run `x <y>` or kata show <ref> with Vec<String>.\n\n<details>\n**note**\n</details>\n\n<script>alert(1)</script>",
			"<p>Run <code>x &lt;y&gt;</code> or kata show &lt;ref&gt; with Vec&lt;String&gt;.</p>\n<p>&lt;details&gt;\n<strong>note</strong>\n&lt;/details&gt;</p>\n<p>&lt;script&gt;alert(1)&lt;/script&gt;</p>\n",
			"Run `x <y>` or kata show &lt;ref&gt; with Vec&lt;String&gt;.\n\n&lt;details&gt; **note** &lt;/details&gt;\n\n&lt;script&gt;alert(1)&lt;/script&gt;"},
	} {
		body := tc.body
		t.Run(body, func(t *testing.T) {
			creates, admissions := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "example-api-key", r.Header.Get("X-API-Key"))
				switch r.URL.Path {
				case publishPlanePrefix():
					sendPlaneJSON(t, w, map[string]any{"id": testProjectID, "name": "Example project", "identifier": "EX"})
				case publishPlanePrefix() + "states/":
					sendPlaneJSON(t, w, wirePage(workflowRows(), false, ""))
				case publishPlanePrefix() + "work-items/":
					require.Equal(t, http.MethodPost, r.Method)
					creates++
					require.Equal(t, 1, admissions)
					var payload map[string]any
					require.NoError(t, json.UnmarshalRead(r.Body, &payload))
					require.Equal(t, map[string]any{"name": "Native 🐟", "description_html": tc.html, "state": unstartedStateID}, payload)
					markdown, err := descriptionMarkdown(payload["description_html"].(string), "https://example.com")
					require.NoError(t, err)
					require.Equal(t, tc.imported, markdown)
					w.WriteHeader(201)
					sendPlaneJSON(t, w, wireItem())
				case publishPlanePrefix() + "work-items/" + testItemID + "/":
					require.Equal(t, http.MethodGet, r.Method)
					item := wireItem()
					item["state"] = unstartedStateID
					sendPlaneJSON(t, w, item)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			s := openPublishPlane(t, server.URL)
			remote, err := s.Create(t.Context(), db.Issue{Title: "Native 🐟", Body: body, Status: "open"}, func(context.Context) error { admissions++; return nil })
			require.NoError(t, err)
			require.Equal(t, "work-item:"+testItemID, remote.ExternalID)
			require.Equal(t, "open", remote.Status)
			restored, err := s.ReadCreated(t.Context(), remote)
			require.NoError(t, err)
			require.Equal(t, remote.ExternalID, restored.ExternalID)
			adopted, err := s.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: testItemID})
			require.NoError(t, err)
			require.Equal(t, remote.ExternalID, adopted.ExternalID)
			require.Equal(t, 1, creates)
		})
	}
}
func TestPublishPlaneOneSendAndPreflight(t *testing.T) {
	for _, scenario := range []string{"drop", "400", "409", "503", "malformed", "redirect", "wrong_project", "read_failure", "no_open_state", "denied", "admission", "oversize"} {
		t.Run(scenario, func(t *testing.T) {
			creates := 0
			readbacks := 0
			foreign := 0
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { foreign++ }))
			defer target.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case publishPlanePrefix():
					if scenario == "denied" {
						w.WriteHeader(403)
						return
					}
					wire := map[string]any{"id": testProjectID, "identifier": "EX"}
					sendPlaneJSON(t, w, wire)
				case publishPlanePrefix() + "states/":
					rows := workflowRows()
					if scenario == "no_open_state" {
						rows = rows[:3]
					}
					sendPlaneJSON(t, w, wirePage(rows, false, ""))
				case publishPlanePrefix() + "work-items/":
					creates++
					switch scenario {
					case "drop":
						conn, _, err := w.(http.Hijacker).Hijack()
						require.NoError(t, err)
						require.NoError(t, conn.Close())
						return
					case "400", "409", "503":
						status, err := strconv.Atoi(scenario)
						require.NoError(t, err)
						w.WriteHeader(status)
						return
					case "malformed":
						w.WriteHeader(201)
						_, err := w.Write([]byte(`{"id":`))
						require.NoError(t, err)
						return
					case "redirect":
						http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
						return
					}
					wire := wireItem()
					if scenario == "wrong_project" {
						wire["project"] = testUserID
					}
					sendPlaneJSON(t, w, wire)
				case publishPlanePrefix() + "work-items/" + testItemID + "/":
					readbacks++
					if scenario == "read_failure" {
						w.WriteHeader(404)
						return
					}
					wire := wireItem()
					wire["project"] = testUserID
					sendPlaneJSON(t, w, wire)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			s := openPublishPlane(t, server.URL)
			issue := db.Issue{Title: "Native", Status: "open"}
			if scenario == "oversize" {
				issue.Body = strings.Repeat("&", (1<<20)/4)
			}
			remote, err := s.Create(t.Context(), issue, func(context.Context) error {
				if scenario == "admission" {
					return errors.New("denied")
				}
				return nil
			})
			if scenario == "oversize" {
				require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid), err)
				return
			}
			if scenario == "no_open_state" || scenario == "denied" {
				if scenario == "no_open_state" {
					require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationOpenTargetRequired), err)
				} else {
					var status *issuesync.StatusError
					require.ErrorAs(t, err, &status)
					require.Equal(t, http.StatusForbidden, status.HTTPStatus)
				}
				require.Zero(t, creates)
				return
			}
			require.Error(t, err)
			_, definitive := errors.AsType[*issuesync.DefinitiveCreateError](err)
			require.Equal(t, scenario == "400", definitive, "only a proven rejection may allow another create")
			if scenario == "admission" {
				require.Zero(t, creates)
			} else {
				require.Equal(t, 1, creates)
			}
			require.Zero(t, foreign)
			if scenario == "read_failure" {
				require.Equal(t, "work-item:"+testItemID, remote.ExternalID)
			}
			if scenario == "wrong_project" {
				require.Empty(t, remote.ExternalID, "a foreign creation response cannot supply a recoverable identity")
				require.Zero(t, readbacks, "reject a foreign creation response before readback")
				_, err = s.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: testItemID})
				require.Error(t, err)
			}
		})
	}
}
