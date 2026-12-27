package claimnext

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

// WithChildren exercises live reservations without sweeping expired claims.
func WithChildren(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	add := issueFactory(t, store, project.ID)
	child := func(parent db.Issue, title string) db.Issue {
		t.Helper()
		i := add(title, 1)
		_, err := store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: i.ID, ToIssueID: parent.ID, Type: "parent", Author: "author"})
		require.NoError(t, err)
		return i
	}
	root := add("epic", 0)
	c := child(root, "child")
	g := child(c, "grandchild")
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	p := nextClaim(store, "bot")
	p.Session, p.TTL = b, time.Hour
	claim := func(i db.Issue, session string, reserve, force bool) {
		t.Helper()
		_, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: i.ID, Actor: p.Actor, Session: session, TTL: 2 * time.Hour, Now: p.Now, WithChildren: reserve, Force: force})
		require.NoError(t, err)
	}
	ready := func(session string, want ...int64) {
		t.Helper()
		rows, err := store.ReadyIssues(ctx, project.ID, 0, db.ReadyIssuesFilter{At: p.Now, Unowned: true, ClaimSession: session, UnderUID: root.UID})
		require.NoError(t, err)
		var got []int64
		for _, i := range rows {
			got = append(got, i.ID)
		}
		require.ElementsMatch(t, want, got)
	}
	take := func(want db.Issue) {
		t.Helper()
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.Equal(t, want.ID, result.Issue.ID)
	}
	visible := db.WithAuthorizedProjects(ctx, []string{project.UID})
	rows, err := store.ReadyIssuesGlobal(visible, 0, db.ReadyIssuesFilter{Unowned: true})
	require.NoError(t, err)
	require.Len(t, rows, 3)
	claim(root, a, true, false)
	rows, err = store.ReadyIssuesGlobal(visible, 0, db.ReadyIssuesFilter{Unowned: true, At: p.Now})
	require.NoError(t, err)
	require.Empty(t, rows)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	hidden := createIssue(t, store, other.ID, "hidden epic")
	child(hidden, "visible step")
	claim(hidden, a, true, false)
	later := child(root, "later")
	result, err := store.ClaimNextReady(visible, project.ID, p)
	require.NoError(t, err)
	require.Zero(t, result)

	take(add("outside", 4))
	// A strict renewal must preserve the original reservation, even when
	// the caller omits WithChildren. Another session cannot renew it.
	renew := db.ClaimOwnerParams{IssueID: root.ID, Actor: p.Actor, Session: b, TTL: time.Hour, Now: p.Now, RequireSession: true}
	_, err = store.ClaimOwner(ctx, renew)
	require.ErrorIs(t, err, db.ErrClaimNotHeld)
	renew.Session = a
	_, err = store.ClaimOwner(ctx, renew)
	require.NoError(t, err)
	ready(b)
	ready(a, c.ID, g.ID, later.ID)

	claim(root, a, false, false)
	ready(b)
	claim(root, "", false, false)
	ready("")
	ready(a, c.ID, g.ID, later.ID)
	// The closer reservation gives B access below C, but not to its sibling.
	claim(c, b, true, false)
	ready(b, g.ID)
	ready(a, later.ID)
	p.Session, p.Filter.UnderUID = a, root.UID
	take(later)
	// A takeover without the option drops the previous reservation.
	claim(c, a, false, true)
	ready(b)
	claim(root, b, false, true)
	ready(a, g.ID)
	claim(root, b, true, false)
	ready(a)
	_, _, _, err = store.UpdateOwnerGuarded(ctx, db.UpdateOwnerParams{IssueID: root.ID, Actor: p.Actor, ExpectedSession: b})
	require.NoError(t, err)
	ready(a, g.ID)
	claim(root, b, true, false)
	p.Now = p.Now.Add(2 * time.Hour)
	ready(a, c.ID, g.ID, later.ID)
	return nil
}
