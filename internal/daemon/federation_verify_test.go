package daemon_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestFederationVerifyAccess(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		path := fmt.Sprintf("/api/v1/projects/%d/federation/verify", f.public.ID)
		code, _, body := f.request(t, http.MethodPost, path, "admin", map[string]any{}, nil)
		require.Equal(t, http.StatusNotFound, code, string(body))
		_, err := store.EnableProjectFederation(t.Context(), f.public.ID, "actor")
		require.NoError(t, err)
		code, _, body = f.request(t, http.MethodPost, path, "member", map[string]any{"repair": true}, nil)
		require.Equal(t, http.StatusNotFound, code, string(body))
	})
}

func TestFederationVerifyHostAndReset(t *testing.T) {
	dbh := openTestDB(t)
	ctx := t.Context()
	p, err := dbh.db.CreateProject(ctx, "shared")
	require.NoError(t, err)
	_, err = dbh.db.EnableProjectFederation(ctx, p.ID, "actor")
	require.NoError(t, err)
	i, _, err := dbh.db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "original", Author: "actor"})
	require.NoError(t, err)
	_, err = dbh.db.ExecContext(ctx, "UPDATE issues SET title='wrong' WHERE id=?", i.ID)
	require.NoError(t, err)
	b := daemon.NewEventBroadcaster()
	sub := b.Subscribe(daemon.SubFilter{ProjectID: p.ID})
	t.Cleanup(sub.Unsub)
	path := fmt.Sprintf("/api/v1/projects/%d/federation/verify", p.ID)
	for _, denied := range []int64{p.ID + 1, 0} {
		server := daemon.NewServer(daemon.ServerConfig{DB: dbh.db, StartedAt: dbh.now, Broadcaster: b, HostAccess: closeEvidenceHostAccess{deniedProjectID: denied}})
		t.Cleanup(func() { _ = server.Close() })
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal := daemon.Principal{Kind: daemon.PrincipalHost, Subject: "host-user", Actor: "actor"}
			server.Handler().ServeHTTP(w, r.WithContext(daemon.WithPrincipal(r.Context(), principal)))
		}))
		t.Cleanup(ts.Close)
		preview := postWithHeader(t, ts, path, nil, map[string]any{})
		if denied != 0 {
			require.Equal(t, http.StatusNotFound, preview.status, string(preview.body))
			continue
		}
		require.Equal(t, http.StatusOK, preview.status, string(preview.body))
		require.Contains(t, string(preview.body), "issues")
		current, err := dbh.db.IssueByID(ctx, i.ID)
		require.NoError(t, err)
		require.Equal(t, "wrong", current.Title)
		require.Empty(t, sub.Ch)
		repair := postWithHeader(t, ts, path, nil, map[string]any{"repair": true})
		require.Equal(t, http.StatusOK, repair.status, string(repair.body))
		require.Equal(t, daemon.StreamKindReset, receiveMsg(t, sub.Ch, time.Second, "repair").Kind)
		current, err = dbh.db.IssueByID(ctx, i.ID)
		require.NoError(t, err)
		require.Equal(t, "original", current.Title)
	}
}
