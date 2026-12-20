package tui

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCommentDisplaysVerifiedModelAttribution(t *testing.T) {
	defer snapshotInit(t)()
	when := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	comments := []CommentEntry{{Author: "coordinator", AttributedTeammate: new("writer"), Body: "Evidence", CreatedAt: when, LocalAttribution: &db.CommentLocalAttribution{Model: "example-model", Harness: "pi", MatchedBy: "window"}}}
	issue := Issue{UID: "01EXAMPLE", Title: "Example issue", Status: "open"}
	dm := detailModel{issue: &issue, comments: comments, activeTab: tabComments}
	plain := ansi.Strip(dm.View(120, 32, viewChrome{}))
	require.Contains(t, plain, "coordinator / writer · example-model (pi)")
	require.NotContains(t, plain, "local: model=")
	comments[0].AttributedTeammate = new("pi")
	dm.comments = comments
	plain = ansi.Strip(dm.View(120, 32, viewChrome{}))
	require.Contains(t, plain, "coordinator / example-model (pi)")
	comments[0].LocalAttribution = nil
	dm.comments = comments
	require.Contains(t, ansi.Strip(dm.View(120, 32, viewChrome{})), "coordinator / pi")
}

func TestCommentDisplayContribution(t *testing.T) {
	var comment CommentEntry
	require.NoError(t, json.Unmarshal([]byte(`{"author":"actor","teammate":"route","attributed_teammate":"writer","body":"Hello"}`), &comment))
	require.Equal(t, "actor / writer", commentAttribution(comment))
}

func TestHistoryDisplaysVerifiedModelAttribution(t *testing.T) {
	defer snapshotInit(t)()
	var event EventLogEntry
	require.NoError(t, json.Unmarshal([]byte(`{"id":1,"type":"issue.updated","actor":"coordinator","attributed_teammate":"writer","model":"example-model","harness":"pi","matched_by":"window","created_at":"2026-08-01T12:00:00Z"}`), &event))
	issue := Issue{UID: "01EXAMPLE", ShortID: "abcd", Title: "Example issue", Status: "open"}
	dm := detailModel{issue: &issue, events: []EventLogEntry{event}, activeTab: tabEvents}
	plain := ansi.Strip(dm.View(120, 32, viewChrome{}))
	require.Contains(t, plain, "coordinator / writer · example-model (pi)")
}

func TestDisplayContributionRendering(t *testing.T) {
	defer snapshotInit(t)()
	when := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	renderNow = func() time.Time { return when.Add(time.Hour) }
	issue := Issue{UID: "01EXAMPLE", ShortID: "abcd", Title: "Review display contribution", Status: "open", Author: "coordinator", Body: "Read the original contributor after edits and refreshes."}
	comments := []CommentEntry{
		{ID: 1, UID: "comment-1", Handle: "c:000001", Author: "coordinator", Teammate: "route", AttributedTeammate: new("writer"), Body: "Revised evidence from the original contributor.", CreatedAt: when, EditedAt: new(when.Add(time.Minute))},
		{ID: 2, UID: "comment-2", Handle: "c:000002", Author: "reviewer", Teammate: "legacy", Body: "Legacy explicit teammate remains readable.", CreatedAt: when},
		{ID: 3, UID: "comment-3", Handle: "c:000003", Author: "coordinator", Teammate: "route", AttributedTeammate: new(""), Body: "Empty display has no contributor suffix.", CreatedAt: when},
	}
	events := []EventLogEntry{
		{ID: 1, Type: "issue.created", Actor: "coordinator", AttributedTeammate: "planner", CreatedAt: when},
		{ID: 2, Type: "issue.commented", Actor: "coordinator", AttributedTeammate: "writer", CreatedAt: when},
		{ID: 3, Type: "issue.comment_edited", Actor: "editor", AttributedTeammate: "editor", CreatedAt: when},
		{ID: 4, Type: "issue.closed", Actor: "reviewer", AttributedTeammate: "checker", CreatedAt: when},
	}
	dm := detailModel{issue: &issue, comments: comments, events: events}
	for _, tab := range []struct {
		name  string
		value detailTab
	}{{"comments", tabComments}, {"history", tabEvents}} {
		t.Run(tab.name, func(t *testing.T) {
			dm.activeTab = tab.value
			requireDisplayContributions(t, tab.name, ansi.Strip(dm.View(120, 32, viewChrome{})))
		})
	}
}

// requireDisplayContributions checks one rendered tab: writers show beside
// their author, an explicitly empty contributor adds no suffix, and routing
// teammates never appear as contributors.
func requireDisplayContributions(t *testing.T, tab, plain string) {
	t.Helper()
	require.NotContains(t, plain, "/ route", "%s: routing teammates are not contributors", tab)
	switch tab {
	case "comments":
		require.Contains(t, plain, "reviewer / legacy")
		require.Contains(t, plain, "coordinator / writer", "comments: the writer shows beside its author")
		var header string
		for line := range strings.Lines(plain) {
			if strings.Contains(line, "c:000003") {
				header = line
			}
		}
		require.Contains(t, header, "coordinator", "comments: the comment with an empty contributor is shown")
		require.NotContains(t, header, "coordinator /", "comments: an empty contributor adds no suffix")
	case "history":
		require.Contains(t, plain, "coordinator / writer")
		require.Contains(t, plain, "editor / editor")
		require.Contains(t, plain, "reviewer / checker")
		require.Contains(t, plain, "coordinator / planner", "history: the creator's contributor shows")
	default:
		t.Fatalf("unknown tab %q", tab)
	}
}
