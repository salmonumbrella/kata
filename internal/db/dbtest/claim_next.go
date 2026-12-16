package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkClaimNextReadyConcurrent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-queue")
	require.NoError(t, err)
	for i := range 3 {
		_, err := createFixtureIssue(ctx, store, project.ID, fmt.Sprintf("task %d", i), "author", nil)
		require.NoError(t, err)
	}
	keys := []string{"first", "second", "shared", "shared"}
	results := make([]db.ClaimNextResult, len(keys))
	errs := make([]error, len(keys))
	start := make(chan struct{})
	var group sync.WaitGroup
	for i, key := range keys {
		group.Go(func() {
			<-start
			results[i], errs[i] = store.ClaimNextReady(ctx, db.ClaimNextReadyParams{
				ProjectID: project.ID, Actor: "worker", TTL: time.Hour, IdempotencyKey: key, Fingerprint: strings.Repeat("a", 64),
			})
		})
	}
	close(start)
	group.Wait()
	claimed := map[string]bool{}
	for i, result := range results {
		require.NoError(t, errs[i])
		if result.Reused {
			require.Equal(t, "shared", keys[i])
			require.Empty(t, result.Events)
			continue
		}
		require.NotNil(t, result.Issue)
		require.Len(t, result.Events, 1)
		claimed[result.Issue.UID] = true
	}
	require.Len(t, claimed, 3)
	require.NotEqual(t, results[2].Reused, results[3].Reused)
	if results[2].Reused {
		results[2], results[3] = results[3], results[2]
	}
	require.Equal(t, results[2].Issue.UID, results[3].ReplayUID)
	return nil
}

func checkClaimNextReady(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	at := time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC)
	project, err := store.CreateProject(ctx, "queue")
	require.NoError(t, err)
	create := func(title string, priority int64, labels ...string) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "author", Priority: &priority, Labels: labels})
		require.NoError(t, err)
		return issue
	}
	expired := create("expired", 1, "queue")
	lower := create("lower", 2, "queue")
	create("excluded", 0, "queue", "hold")
	create("missing label", 0)
	active := create("active", 0, "queue")
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: active.ID, Actor: "other", TTL: time.Hour, Now: at})
	require.NoError(t, err)
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: expired.ID, Actor: "other", TTL: time.Hour, Now: at.Add(-time.Hour)})
	require.NoError(t, err)
	for key, value := range map[string]string{"someday": "true", "scheduled_on": `"2035-01-02"`} {
		issue := create(key, 0, "queue")
		_, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "author", Patch: map[string]jsontext.Value{key: jsontext.Value(value)}})
		require.NoError(t, err)
	}
	blocker, err := createIssueFixture(ctx, store, "other-project", "blocker", "author", nil)
	require.NoError(t, err)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: blocker.Issue.ID, ToIssueID: create("blocked", 0, "queue").ID, Type: "blocks", Author: "author"})
	require.NoError(t, err)
	p := db.ClaimNextReadyParams{ProjectID: project.ID, Actor: "worker", TTL: time.Hour, Now: at, Labels: []string{"queue"}, ExcludeLabels: []string{"hold"}}
	first, err := store.ClaimNextReady(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, first.Issue)
	require.Equal(t, expired.ID, first.Issue.ID)
	require.Equal(t, "worker", *first.Issue.Owner)
	require.Equal(t, at.Add(time.Hour), *first.Issue.AssignmentExpiresOn)
	require.Len(t, first.Events, 2)
	require.Equal(t, "issue.assignment_expired", first.Events[0].Type)
	require.Equal(t, "issue.assigned", first.Events[1].Type)
	next, err := store.ClaimNextReady(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, next.Issue)
	require.Equal(t, lower.ID, next.Issue.ID)
	return nil
}

func checkClaimNextReceiptValidation(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	const uid = "01H00000000000000000000000"
	key := db.ClaimNextReceiptKey(uid, "run")
	fingerprint := strings.Repeat("a", 64)
	value := `{"fingerprint":"` + fingerprint + `","issue_uid":""}`
	for _, tc := range []struct{ key, value, want string }{
		{key, `{"fingerprint":"` + fingerprint + `","issue_uid":"","issue_ref":"y"}`, "issue_ref"},
		{key, `{"fingerprint":"` + fingerprint + `"}`, "issue_uid"},
		{key, `{"fingerprint":"` + fingerprint + `","issue_uid":"invalid"}`, "issue_uid"},
		{key, `{"fingerprint":"a","issue_uid":""}`, "fingerprint"},
		{key, `{"issue_uid":""}`, "fingerprint"},
		{db.ClaimNextReceiptKey("invalid", "run"), value, "key"},
		{db.ClaimNextMetadataPrefix + uid + ".short", value, "key"},
		{db.ClaimNextMetadataPrefix + uid + "." + strings.Repeat("z", 64), value, "key"},
	} {
		err := store.ImportReplay(ctx, []db.ImportRecord{&db.MetaKV{Key: tc.key, Value: tc.value}}, db.ImportOptions{})
		require.ErrorContains(t, err, tc.want)
	}
	return nil
}

func checkClaimNextEmpty(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "empty-queue")
	require.NoError(t, err)
	query := store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	count := func(want int) {
		var n int
		require.NoError(t, query.QueryRowContext(ctx, "SELECT count(*) FROM meta WHERE key LIKE 'claim_next.%'").Scan(&n))
		require.Equal(t, want, n)
	}
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	p := db.ClaimNextReadyParams{ProjectID: project.ID, Actor: "worker", TTL: time.Hour}
	empty, err := store.ClaimNextReady(ctx, p)
	require.NoError(t, err)
	require.Nil(t, empty.Issue)
	count(0)
	p.IdempotencyKey, p.Fingerprint = "empty-run", strings.Repeat("a", 64)
	empty, err = store.ClaimNextReady(ctx, p)
	require.NoError(t, err)
	require.Nil(t, empty.Issue)
	require.False(t, empty.Reused)
	count(1)
	var value string
	require.NoError(t, query.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = $1", db.ClaimNextReceiptKey(project.UID, p.IdempotencyKey)).Scan(&value))
	require.JSONEq(t, `{"fingerprint":"`+p.Fingerprint+`","issue_uid":""}`, value)
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	issue, err := createFixtureIssue(ctx, store, project.ID, "new work", "author", nil)
	require.NoError(t, err)
	replay, err := store.ClaimNextReady(ctx, p)
	require.NoError(t, err)
	require.True(t, replay.Reused)
	require.Empty(t, replay.ReplayUID)
	require.Nil(t, replay.Issue)
	_, err = store.ClaimNextReady(db.WithAuthorizedProjects(ctx, []string{}), p)
	require.ErrorIs(t, err, db.ErrNotFound)
	p.IdempotencyKey = "next-run"
	result, err := store.ClaimNextReady(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, result.Issue)
	require.Equal(t, issue.UID, result.Issue.UID)
	count(2)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "author", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "author"})
	require.NoError(t, err)
	count(0)
	return nil
}
