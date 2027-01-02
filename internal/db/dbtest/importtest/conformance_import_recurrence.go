package importtest

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/gitlabsync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
)

func checkImportRecurrence(t *testing.T, store db.Storage) error {
	const title, body = "Weekly report", "Details"
	const customTitle = "[GitHub #9] Reference"
	const customBody = "Details\n---\nImported from GitHub: https://example.org/issues/10"
	for _, name := range []string{
		"github", "gitlab", "linear", "plane", "notion", "todoist", "ticktick", "ticktick-no-prefix", "twenty",
		"custom", "no-snapshot", "duplicate", "join-leave", "github-no-prefix", "ticktick-add-label", "ticktick-remove-label", "crlf",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, "repeat-"+name)
			require.NoError(t, err)
			provider, wantTitle, wantBody := name, title, body
			switch name {
			case "custom", "no-snapshot", "join-leave", "crlf":
				provider = "github"
			case "github-no-prefix":
				wantTitle = customTitle
			case "duplicate":
				provider = "github"
				wantBody += "\n---\nImported from GitHub: https://example.org/issues/1"
			case "ticktick-add-label":
				provider = "ticktick"
			case "ticktick-no-prefix", "ticktick-remove-label":
				provider = "ticktick-no-prefix"
				wantTitle = "[TickTick] cleanup"
			case "todoist":
				wantTitle = "[Todoist] " + title
			}
			batch := repeatBatch(t, provider, wantTitle, wantBody)
			if name == "no-snapshot" {
				batch.SourceOwnsContent = false
			}
			batch.ProjectID = project.ID
			var binding db.IssueSyncBinding
			if name == "join-leave" {
				binding = bindRepeatSync(t, store, provider, batch)
			}
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			m, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", batch.Items[0].ExternalID)
			require.NoError(t, err)
			require.NotNil(t, m.IssueID)
			switch name {
			case "custom":
				checkTemplate(t, store, *m.IssueID, db.RecurrenceTemplate{Title: customTitle, Body: customBody}, customTitle, customBody)
				return
			case "no-snapshot":
				require.Nil(t, m.SourceSnapshot)
			case "join-leave":
				_, err = store.DisableIssueSyncBindingByID(ctx, binding.ID)
				require.NoError(t, err)
				_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
					ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 42,
					HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", HubEventFeatures: db.SupportedEventFeatures, Actor: "user-a",
				})
				require.NoError(t, err)
				_, err = store.LeaveFederationReplica(ctx, project.ID)
				require.NoError(t, err)
			case "github-no-prefix":
				wantTitle += " today"
				_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: *m.IssueID, Actor: "user-a", Title: &wantTitle})
				require.NoError(t, err)
				batch = repeatBatch(t, provider, wantTitle, wantBody)
				batch.ProjectID = project.ID
				batch.Items[0].UpdatedAt = batch.Items[0].UpdatedAt.Add(time.Hour)
				_, _, err = store.ImportBatch(ctx, batch)
				require.NoError(t, err)
			case "ticktick-add-label":
				_, _, err = store.AddLabelAndEvent(ctx, *m.IssueID, db.LabelEventParams{EventType: "issue.labeled", Label: "ticktick", Actor: "user-a"})
				require.NoError(t, err)
			case "ticktick-remove-label":
				_, err = store.RemoveLabelAndEvent(ctx, *m.IssueID, db.LabelEventParams{EventType: "issue.unlabeled", Label: "ticktick", Actor: "user-a"})
				require.NoError(t, err)
			case "crlf":
				edited := strings.ReplaceAll(batch.Items[0].Body, "\n", "\r\n")
				_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: *m.IssueID, Actor: "user-a", Body: &edited})
				require.NoError(t, err)
			}
			checkNextText(t, store, *m.IssueID, wantTitle, wantBody)
		})
	}
	for _, tc := range []struct {
		name, provider, title, body string
		sync                        bool
	}{
		{"native", "", "[GitHub #1] Weekly report", "Details\n---\nImported from GitHub: https://example.org/issues/1", false},
		{"published", "github", "[GitHub #1] Weekly report", "Details\n---\nImported from GitHub: https://example.org/issues/1", false},
		{"synced-github", "github", "[GitHub #1] Weekly report", "Details\n---\nImported from GitHub: https://example.org/issues/1", true},
		{"retitled", "linear", title, body, true},
		{"published-edit", "github", title, body, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, "repeat-"+tc.name)
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "user-a", Title: tc.title, Body: tc.body})
			require.NoError(t, err)
			if tc.provider != "" {
				batch := repeatBatch(t, tc.provider, tc.title, tc.body)
				batch.ProjectID = project.ID
				publishRepeatIssue(t, store, issue, tc.provider, batch)
				if tc.name == "retitled" {
					tc.title = "Monthly report"
					batch = repeatBatch(t, tc.provider, tc.title, tc.body)
					batch.ProjectID = project.ID
					batch.Items[0].UpdatedAt = batch.Items[0].UpdatedAt.Add(time.Hour)
				}
				if tc.sync {
					_, _, err = store.ImportBatch(ctx, batch)
					require.NoError(t, err)
					mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", batch.Items[0].ExternalID)
					require.NoError(t, err)
					require.NotNil(t, mapping.SourceSnapshot)
					require.Equal(t, &tc.title, mapping.SourceSnapshot.Title)
				}
			}
			if tc.name == "published-edit" {
				_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Actor: "user-a", Title: new(customTitle), Body: new(customBody)})
				require.NoError(t, err)
				checkNextText(t, store, issue.ID, customTitle, customBody)
				return
			}
			checkNextText(t, store, issue.ID, tc.title, tc.body)
		})
	}
	t.Run("legacy", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "repeat-legacy")
		require.NoError(t, err)
		const typedTitle = "[GitHub urgent] Weekly report"
		const typedBody = "Details\n---\nImported from GitHub: see below"
		batch := repeatBatch(t, "github", typedTitle, typedBody)
		batch.ProjectID, batch.SourceOwnsContent = project.ID, false
		_, _, err = store.ImportBatch(ctx, batch)
		require.NoError(t, err)
		mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", batch.Items[0].ExternalID)
		require.NoError(t, err)
		require.Nil(t, mapping.SourceSnapshot)
		require.NotNil(t, mapping.IssueID)
		_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: *mapping.IssueID, Actor: "user-a", Body: new(batch.Items[0].Body + "\nMore details")})
		require.NoError(t, err)
		checkNextText(t, store, *mapping.IssueID, typedTitle, typedBody+"\nMore details")
	})
	return nil
}

func bindRepeatSync(t *testing.T, store db.Storage, provider string, batch db.ImportBatchParams) db.IssueSyncBinding {
	t.Helper()
	binding, err := store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: batch.ProjectID, Provider: provider, SourceKey: batch.Source, RemoteID: "example",
		DisplayName: "Example", Config: []byte("{}"), IntervalSeconds: 60,
	})
	require.NoError(t, err)
	return binding
}

func publishRepeatIssue(t *testing.T, store db.Storage, issue db.Issue, provider string, batch db.ImportBatchParams) {
	t.Helper()
	ctx := t.Context()
	bindRepeatSync(t, store, provider, batch)
	p := store.(db.IssuePublicationStore)
	now := time.Now().UTC()
	claim, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{
		ProjectID: issue.ProjectID, IssueID: issue.ID, Provider: provider, Now: now, StaleBefore: now.Add(-time.Hour),
	})
	require.NoError(t, err)
	pending, err := p.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	require.NoError(t, err)
	item := batch.Items[0]
	remote := db.IssuePublicationRemote{ExternalID: item.ExternalID, URL: "https://example.org/issues/1", Status: "open", Version: item.UpdatedAt, SourceUpdatedAt: &item.UpdatedAt}
	if provider == "linear" {
		remote.URL = "https://linear.app/example/issue/EX-1/weekly-report"
	}
	require.NoError(t, p.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, remote))
	_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "user-a"})
	require.NoError(t, err)
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
}

func checkNextText(t *testing.T, store db.Storage, id int64, title, body string) {
	t.Helper()
	checkTemplate(t, store, id, db.RecurrenceTemplate{}, title, body)
}

func checkTemplate(t *testing.T, store db.Storage, id int64, template db.RecurrenceTemplate, title, body string) {
	t.Helper()
	ctx := t.Context()
	issue, err := store.IssueByID(ctx, id)
	require.NoError(t, err)
	if template.Title == "" {
		template = db.RecurrenceTemplate{Title: issue.Title, Body: issue.Body}
	}
	created, err := store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
		IssueID: id, IfMatchRev: &issue.Revision,
		Recurrence: db.CreateRecurrenceIn{
			ProjectID: issue.ProjectID, Actor: "user-a", Rule: "FREQ=WEEKLY", DTStart: "2026-10-12", Timezone: "UTC",
			Template: template,
		},
	})
	require.NoError(t, err)
	require.NotEmpty(t, created.Events)
	require.Equal(t, "recurrence.created", created.Events[0].Type)
	var payload struct {
		Title string `json:"template_title"`
		Body  string `json:"template_body"`
	}
	require.NoError(t, json.Unmarshal([]byte(created.Events[0].Payload), &payload))
	require.Equal(t, []string{title, body}, []string{payload.Title, payload.Body})
	_, _, _, err = store.CloseIssue(ctx, id, "done", "user-a", "Finished the report", nil)
	require.NoError(t, err)
	original, err := store.IssueByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, issue.Title, original.Title)
	require.Equal(t, issue.Body, original.Body)
	next, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: issue.ProjectID, Status: "open"})
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, []string{title, body}, []string{next[0].Title, next[0].Body})
}

func repeatBatch(t *testing.T, provider, title, body string) db.ImportBatchParams {
	t.Helper()
	const (
		scope = "11111111-1111-4111-8111-111111111111"
		team  = "22222222-2222-4222-8222-222222222222"
		id    = "33333333-3333-4333-8333-333333333333"
		state = "44444444-4444-4444-8444-444444444444"
		link  = "https://example.org/issues/1"
	)
	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	var batch db.ImportBatchParams
	var err error
	switch provider {
	case "github", "github-no-prefix":
		c := githubsync.Config{TitlePrefix: new(provider == "github")}
		batch = githubsync.BuildImportBatchWithConfig("github:example", c, []githubsync.Issue{{
			ID: 1, Number: 1, Title: title, Body: body, State: "open", HTMLURL: link, CreatedAt: &at, UpdatedAt: &at,
		}}, nil, githubsync.ParentData{}, at)
	case "gitlab":
		batch = gitlabsync.BuildImportBatch("gitlab:example", gitlabsync.Config{}, []gitlabsync.Issue{{
			ID: 1, IID: 1, Title: title, Description: &body, State: "opened", WebURL: link, CreatedAt: &at, UpdatedAt: &at,
		}}, nil, gitlabsync.ParentData{}, at)
	case "linear":
		c := linearsync.Config{WorkspaceID: scope, TeamID: team}
		batch, err = linearsync.BuildImportBatch(c.SourceKey(), c, linearsync.Scope{WorkspaceID: scope, TeamID: team},
			[]linearsync.State{{ID: state, Type: "started"}}, []linearsync.Issue{{
				ID: id, TeamID: team, StateID: state, Identifier: "EX-1", Title: title, Description: body,
				URL: "https://linear.app/example/issue/EX-1/monthly-report", CreatedAt: at, UpdatedAt: at,
			}})
	case "plane":
		c := planesync.Config{APIOrigin: "https://api.plane.so", WebOrigin: "https://app.plane.so", Workspace: "example", ProjectID: scope}
		batch, err = planesync.BuildImportBatch(c.SourceKey(), c, planesync.Project{ID: scope, Identifier: "ÉQUIPE"},
			[]planesync.State{{ID: state, Group: "started"}}, []planesync.WorkItem{{
				ID: id, ProjectID: scope, StateID: state, SequenceID: 1, Name: title, DescriptionHTML: body, CreatedAt: at, UpdatedAt: at,
			}})
	case "notion":
		c := notionsync.Config{DataSourceID: scope, DatabaseID: team, TitlePropertyID: "title", StatusPropertyID: "status", AssigneePropertyID: "people", DoneStatusIDs: []string{"done"}}
		batch, err = notionsync.BuildImportBatch("notion:"+scope, c, []notionsync.PageContent{{
			Page:  notionsync.Page{ID: id, DataSourceID: scope, URL: "https://www.notion.so/example-page", CreatedAt: at, UpdatedAt: at},
			Title: title, Markdown: body,
		}})
	case "todoist":
		c := todoistsync.Config{APIOrigin: "https://api.todoist.com", AccountID: "123", ProjectID: "456"}
		batch, err = todoistsync.BuildImportBatch(c, []todoistsync.Task{{
			ID: "789", Content: title, Description: body, Priority: 1, AddedAt: at, UpdatedAt: at,
		}})
	case "ticktick", "ticktick-no-prefix":
		c := tickticksync.Config{ProjectID: "project-1", TitlePrefix: new(provider == "ticktick")}
		batch, _, err = tickticksync.BuildImportBatch(c, tickticksync.ProjectData{
			Project: tickticksync.Project{ID: c.ProjectID, Kind: "TASK"},
			Tasks:   []tickticksync.Task{{ID: "task-1", ProjectID: c.ProjectID, Title: title, Content: body, Status: new(0)}},
		}, tickticksync.Checkpoint{}, at)
	case "twenty":
		c := twentysync.Config{APIOrigin: "https://twenty.example", WebOrigin: "https://ui.example", WorkspaceID: scope}
		batch, err = twentysync.BuildImportBatch(c.SourceKey(), c, twentysync.Schema{StatusOptions: []string{"TODO", "IN_PROGRESS", "DONE"}},
			[]twentysync.Task{{ID: id, Title: title, Markdown: body, Status: new("TODO"), CreatedAt: at, UpdatedAt: at}})
	}
	require.NoError(t, err)
	require.Len(t, batch.Items, 1)
	return batch
}
