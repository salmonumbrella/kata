package daemon

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/notification"
)

type commentGraphWorkStore struct {
	db.Storage
	queries []db.CommentGraphQuery
	graphs  []db.CommentGraphData
	readErr error
}

func (s *commentGraphWorkStore) ReadCommentGraph(ctx context.Context, query db.CommentGraphQuery) (db.CommentGraphData, error) {
	s.queries = append(s.queries, query)
	if s.readErr != nil {
		return db.CommentGraphData{}, s.readErr
	}
	data, err := s.Storage.ReadCommentGraph(ctx, query)
	s.graphs = append(s.graphs, data)
	return data, err
}

func TestSelectedCommentGraphSkipsUnrelatedBodiesAndTargets(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	selected := createScopedAuthIssue(t, store, project.ID, "Selected", nil)
	other := createScopedAuthIssue(t, store, project.ID, "Other", nil)
	finding, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: other.ID, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: selected.ID, Author: "worker", Body: "Selected reply", ReplyToUID: finding.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	comment.UID = "01AAAAAAAAAAAAAAAAAAABCDEF"
	_, err = store.ExecContext(t.Context(), `UPDATE comments SET uid=? WHERE id=?`, comment.UID, comment.ID)
	require.NoError(t, err)
	backlink, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: other.ID, Author: "reviewer", Body: "Incoming evidence", ReplyToUID: comment.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	for index := range 32 {
		unrelated, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: other.ID, Author: "worker", Body: strings.Repeat("Unrelated", 1024), ReplyToUID: fmt.Sprintf("01M6%022d", index), ReplyKind: "reply"})
		require.NoError(t, err)
		if index == 0 {
			_, err = store.ExecContext(t.Context(), `UPDATE comments SET uid=? WHERE id=?`, "01BBBBBBBBBBBBBBBBBBABCDEF", unrelated.ID)
			require.NoError(t, err)
		}
	}
	counted := &commentGraphWorkStore{Storage: store}
	out, err := hydrateShowIssueResponse(t.Context(), ServerConfig{DB: counted, InsecureReadonly: true}, selected, false)
	require.NoError(t, err)
	require.Len(t, out.Body.Comments, 1)
	require.Equal(t, "c:aabcdef", out.Body.Comments[0].Handle, "an unrelated visible collision still extends the selected handle")
	require.Equal(t, finding.Body, out.Body.Comments[0].Reply.Body)
	require.Len(t, out.Body.Comments[0].Backlinks, 1)
	require.Equal(t, backlink.Body, out.Body.Comments[0].Backlinks[0].Body)
	require.Len(t, counted.graphs, 1)
	require.Len(t, counted.graphs[0].Comments, 3, "only the selected comment and its direct endpoints need bodies")
	require.Empty(t, counted.graphs[0].Targets, "unrelated pending endpoints need no evidence queries")

	snapshot, err := store.ReadUISnapshot(t.Context(), db.UISnapshotQuery{ProjectUID: project.UID, SelectedIssueUID: selected.UID})
	require.NoError(t, err)
	require.Len(t, snapshot.CommentGraph.Comments, 3)
	require.Empty(t, snapshot.CommentGraph.Targets)
	require.Len(t, snapshot.Comments, 1)
	require.Equal(t, comment.UID, snapshot.Comments[0].UID)
}

func TestCommentReferenceWritesReadOnlyMatchingIdentity(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := createScopedAuthIssue(t, store, project.ID, "Finding", nil)
	target, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	for index := range 16 {
		_, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Unrelated", ReplyToUID: fmt.Sprintf("01M6%022d", index), ReplyKind: "reply"})
		require.NoError(t, err)
	}
	counted := &commentGraphWorkStore{Storage: store}
	server := NewServer(ServerConfig{DB: counted, StartedAt: time.Now()})
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			counted.graphs = nil
			path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/comments", project.ID, issue.ShortID)
			body := map[string]any{"actor": "finder", "body": "Updated finding"}
			handle := "c:" + strings.ToLower(target.UID[20:])
			if method == http.MethodPost {
				body["reply_to"], body["kind"] = handle, "reply"
			} else {
				path += "/" + handle
			}
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(raw))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			server.baseHandler.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), target.UID)
			require.Len(t, counted.graphs, 1)
			require.Len(t, counted.graphs[0].Comments, 1)
			require.Equal(t, target.UID, counted.graphs[0].Comments[0].Comment.UID)
			require.Empty(t, counted.graphs[0].Comments[0].Comment.Body, "reference resolution only needs identity")
			require.Empty(t, counted.graphs[0].Targets)
			require.Empty(t, counted.graphs[0].CommentUIDsByProject)
		})
	}
}

func TestInboxNotificationReferenceWork(t *testing.T) {
	ctx := t.Context()
	store := openAuthTestDB(t)
	local, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	source := createScopedAuthIssue(t, store, local.ID, "Finding", nil)
	target, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: source.ID, Author: "finder", Body: "Finding"})
	require.NoError(t, err)

	key := notification.MetadataKey("reviewer")
	for _, projectID := range []int64{local.ID, local.ID, other.ID} {
		_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: "Review", Author: "finder",
			Metadata: map[string]jsontext.Value{
				key: jsontext.Value(fmt.Sprintf(`{"from":"finder","message":"Review this","re":%q}`, target.UID)),
			},
		})
		require.NoError(t, err)
	}

	counted := &commentGraphWorkStore{Storage: store}
	server := NewServer(ServerConfig{DB: counted, StartedAt: time.Now()})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	for _, query := range []string{"", "&check_re_for=reviewer"} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/issues?meta="+key+query, nil)
		resp := httptest.NewRecorder()
		server.baseHandler.ServeHTTP(resp, req)
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		var out struct {
			Issues []struct {
				ProjectID int64 `json:"project_id"`
				Available *bool `json:"notification_re_available"`
			} `json:"issues"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out))
		require.Len(t, out.Issues, 3)
		for _, row := range out.Issues {
			if query == "" {
				require.Nil(t, row.Available)
				continue
			}
			require.NotNil(t, row.Available, "missing availability for project %d", row.ProjectID)
			require.Equal(t, row.ProjectID == local.ID, *row.Available)
		}
		if query == "" {
			require.Empty(t, counted.queries)
		}
	}

	var projects []int64
	for _, read := range counted.queries {
		require.NotNil(t, read.Reference, "listing must not load a thread")
		require.Equal(t, target.UID, read.Reference.UID)
		projects = append(projects, read.ProjectID)
	}
	require.ElementsMatch(t, []int64{local.ID, other.ID}, projects, "one lookup per project for the shared UID")
}

func TestInboxNotificationReferenceExclusions(t *testing.T) {
	ctx := t.Context()
	store := openAuthTestDB(t)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root := createScopedAuthIssue(t, store, project.ID, "Finding", nil)
	target, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: root.ID, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	key := notification.MetadataKey("reviewer")
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Review", Author: "finder",
		Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}},
		Metadata: map[string]jsontext.Value{
			key:                               jsontext.Value(fmt.Sprintf(`{"from":"finder","message":"Review this","re":%q}`, target.UID)),
			notification.MetadataKey("reply"): jsontext.Value(fmt.Sprintf(`{"from":"finder","message":"Answered","kind":"reply","re":%q}`, target.UID)),
		},
	})
	require.NoError(t, err)
	scoped := withScopedAuthorizationTestPrincipal(t, store, project, root)
	counted := &commentGraphWorkStore{Storage: store}
	server := NewServer(ServerConfig{DB: counted, StartedAt: time.Now()})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	for _, path := range []string{fmt.Sprintf("/api/v1/projects/%d/issues", project.ID), "/api/v1/issues"} {
		read := func(ctx context.Context, query string, wantReads int) jsontext.Value {
			t.Helper()
			counted.queries = nil
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, path+"?meta="+key+"&check_re_for="+query, nil)
			resp := httptest.NewRecorder()
			server.baseHandler.ServeHTTP(resp, req)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			require.Len(t, counted.queries, wantReads)
			var page struct {
				Issues []struct {
					Metadata  map[string]notification.Value `json:"metadata"`
					Available jsontext.Value                `json:"notification_re_available"`
				} `json:"issues"`
			}
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page))
			require.Len(t, page.Issues, 1)
			row := page.Issues[0]
			require.Equal(t, target.UID, row.Metadata[key].Re)
			if query == "reply" {
				require.Equal(t, target.UID, row.Metadata[notification.MetadataKey("reply")].Re)
			}
			return row.Available
		}
		require.Equal(t, "true", string(read(ctx, "reviewer", 1)))
		require.Nil(t, read(ctx, "reviewer&compact=true", 0))
		require.Nil(t, read(ctx, "reply", 0))
		require.Nil(t, read(ctx, "absent", 0))
		require.Nil(t, read(scoped, "reviewer", 0))
		counted.readErr = db.ErrNotFound
		require.Nil(t, read(ctx, "reviewer", 1))
		counted.readErr = nil
	}
}

func TestImportedCommentReferenceCase(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			project, err := store.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			issue := createScopedAuthIssue(t, store, project.ID, "Imported finding", nil)
			target, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "finder", Body: "Original finding"})
			require.NoError(t, err)
			records, err := dbtest.CollectImportRecords(t.Context(), store, db.ExportFilter{ProjectID: &project.ID})
			require.NoError(t, err)
			persistedUID := strings.ToLower(target.UID)
			if mixed {
				persistedUID = strings.ToLower(target.UID[:13]) + target.UID[13:]
			}
			for _, record := range records {
				if comment, ok := record.(*db.CommentExport); ok && comment.UID == target.UID {
					comment.UID = persistedUID
				}
			}
			require.NoError(t, store.ImportReplay(t.Context(), records, db.ImportOptions{}))
			server := NewServer(ServerConfig{DB: store, StartedAt: time.Now()})
			for _, ref := range []string{target.UID, "c:" + strings.ToLower(target.UID[20:])} {
				for _, method := range []string{http.MethodPost, http.MethodPatch} {
					t.Run(method+"/"+ref, func(t *testing.T) {
						path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/comments", project.ID, issue.ShortID)
						body := map[string]any{"actor": "finder", "body": "Updated finding"}
						if method == http.MethodPost {
							body["reply_to"], body["kind"], body["force"] = ref, "reply", true
						} else {
							path += "/" + ref
						}
						raw, err := json.Marshal(body)
						require.NoError(t, err)
						request := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(raw))
						request.Header.Set("Content-Type", "application/json")
						response := httptest.NewRecorder()
						server.baseHandler.ServeHTTP(response, request)
						require.Equal(t, http.StatusOK, response.Code, response.Body.String())
						var out struct {
							Comment db.Comment `json:"comment"`
						}
						require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
						if method == http.MethodPost {
							require.Equal(t, persistedUID, out.Comment.ReplyToUID)
						} else {
							require.Equal(t, persistedUID, out.Comment.UID)
							require.Equal(t, "Updated finding", out.Comment.Body)
						}
					})
				}
			}
		})
	}
}
