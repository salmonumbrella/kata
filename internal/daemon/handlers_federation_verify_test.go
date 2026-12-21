package daemon_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/projectscope"
)

func TestFederationVerificationRequiresUnrestrictedOwner(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, err := store.EnableProjectFederation(t.Context(), f.public.ID, "member")
		require.NoError(t, err)
		path := fmt.Sprintf("/api/v1/projects/%d/federation/verify", f.public.ID)
		for _, repair := range []bool{false, true} {
			request := map[string]bool{"repair": repair, "group": true}
			status, _, raw := f.request(t, http.MethodPost, path, "member", request, nil)
			require.Equal(t, http.StatusNotFound, status, string(raw))
			status, _, raw = f.request(t, http.MethodPost, path, "admin", request, map[string]string{projectscope.Header: fmt.Sprintf("[%q]", f.public.UID)})
			require.Equal(t, http.StatusNotFound, status, string(raw))
		}
		status, _, raw := f.request(t, http.MethodPost, path, "admin", map[string]bool{}, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var report db.FederationVerification
		require.NoError(t, json.Unmarshal(raw, &report))
		require.Equal(t, []string{f.public.Name}, report.Projects)
		require.False(t, report.Repaired)
	})
}

func TestFederationTitleRepairPublishesDurableResetOnce(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		ctx := t.Context()
		f := newProjectAccessFixture(t, store)
		_, err := store.EnableProjectFederation(ctx, f.public.ID, "member")
		require.NoError(t, err)
		writer, ok := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		require.True(t, ok)
		_, err = writer.ExecContext(ctx, `UPDATE issues SET title='drift' WHERE id=$1`, f.visible.ID)
		require.NoError(t, err)
		before, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		sub := f.broadcaster.Subscribe(daemon.SubFilter{ProjectID: f.public.ID})
		defer sub.Unsub()
		repair := func() bool {
			t.Helper()
			path := fmt.Sprintf("/api/v1/projects/%d/federation/verify", f.public.ID)
			status, _, raw := f.request(t, http.MethodPost, path, "admin", map[string]bool{"repair": true}, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var report db.FederationVerification
			require.NoError(t, json.Unmarshal(raw, &report))
			return report.Repaired
		}
		require.True(t, repair())
		issue, err := store.IssueByID(ctx, f.visible.ID)
		require.NoError(t, err)
		require.Equal(t, f.visible.Title, issue.Title)
		msg := receiveMsg(t, sub.Ch, time.Second, "title repair")
		require.Equal(t, daemon.StreamKindReset, msg.Kind)
		require.Greater(t, msg.ResetID, before)
		reset, err := store.PurgeResetCheck(ctx, before, f.public.ID)
		require.NoError(t, err)
		require.Equal(t, msg.ResetID, reset)

		require.False(t, repair())
		next, err := store.PurgeResetCheck(ctx, reset, f.public.ID)
		require.NoError(t, err)
		require.Zero(t, next)
		select {
		case extra := <-sub.Ch:
			t.Fatalf("unexpected second publication: %+v", extra)
		default:
		}
	})
}
