package federationapi_test

import (
	"context"
	"encoding/json/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func TestClaim_Check(t *testing.T) {
	for _, tc := range []struct{ route, body string }{
		{"comments", `{"actor":"local-user","body":"progress","require_claim":true}`},
		{"metadata", `{"actor":"local-user","patch":{"checklist":[]},"require_claim":true}`},
		{"actions/close", `{"actor":"local-user","reason":"wontfix","message":"This example is complete and no additional work is planned for this sample.","require_claim":true}`},
	} {
		t.Run(tc.route, func(t *testing.T) {
			checkSpokeWrite(t, tc.route, tc.body)
		})
	}
}

func checkSpokeWrite(t *testing.T, route, body string) {
	var mode atomic.Value
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			r.Host = target.Host
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				switch mode.Load() {
				case "expired", "missing":
					rec := httptest.NewRecorder()
					proxy.ServeHTTP(rec, r)
					var reply api.ClaimResponseBody
					if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
						t.Error(err)
						return
					}
					reply.Issue.AssignmentExpiresOn = nil
					if mode.Load() == "expired" {
						reply.Issue.AssignmentExpiresOn = new(time.Now().Add(-time.Second))
					}
					w.Header().Set("Content-Type", "application/json")
					if err := json.MarshalWrite(w, reply); err != nil {
						t.Error(err)
					}
					return
				case "old":
					http.Error(w, `{"status":400,"error":{"code":"validation","message":"validation failed: check: unexpected property"}}`, http.StatusBadRequest)
					return
				case "lost":
					proxy.ServeHTTP(httptest.NewRecorder(), r)
					http.Error(w, "lost", http.StatusBadGateway)
					return
				case "offline":
					http.Error(w, `{"status":503,"error":{"code":"federation_offline","message":"relay unavailable `+r.Header.Get("Authorization")+`","hint":"check the relay connection"}}`, http.StatusServiceUnavailable)
					return
				}
			}
			proxy.ServeHTTP(w, r)
		}
	}, nil)
	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.project.ID, Title: "work", Author: "tester"})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, session := range []string{a, b} {
		code, raw := f.postClaimWithHeaders(ctx, issue.ShortID, `{"actor":"tester","force":true,"ttl_seconds":3600}`, map[string]string{api.ClaimSessionHeader: session})
		require.Equal(t, 200, code, string(raw))
	}
	post := func(session string, want int, body string) string {
		t.Helper()
		local := context.WithValue(ctx, http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
		req := httptest.NewRequestWithContext(local, "POST", daemontest.IssuePathRef(f.project.ID, issue.ShortID, route), strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(api.ClaimSessionHeader, session)
		req.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		f.spoke.Handler().ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, rec.Body.String()+f.logs.String())
		return rec.Body.String()
	}
	snapshot := func() []db.Issue {
		var result []db.Issue
		for _, store := range []db.Storage{f.hub.DB, f.spokeDB} {
			current, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			comments, err := store.CommentsByIssue(ctx, current.ID)
			require.NoError(t, err)
			require.Empty(t, comments)
			result = append(result, current)
		}
		return result
	}
	before := snapshot()
	require.Contains(t, post(a, 409, body), "claim_not_held")
	for _, failure := range []string{"offline", "lost", "old"} {
		mode.Store(failure)
		if failure == "old" {
			require.Contains(t, post(b, 400, body), "upgrade the hub")
		} else {
			raw := post(b, 503, body)
			require.Contains(t, raw, "federation_offline")
			require.Contains(t, raw, "nothing was written")
			if failure == "offline" {
				require.Contains(t, raw, "relay unavailable")
				require.Contains(t, raw, "check the relay connection")
				require.NotContains(t, raw, f.credential.Token)
			}
		}
		require.Equal(t, before, snapshot())
	}
	// The spoke still has a longer expiry than the hub confirmed.
	for _, failure := range []string{"expired", "missing"} {
		mode.Store(failure)
		if failure == "expired" && route == "actions/close" {
			preview := strings.Replace(body, "{", `{"dry_run":true,`, 1)
			require.Contains(t, post(b, 409, preview), "claim_not_held")
		}
		require.Contains(t, post(b, 409, body), "claim_not_held")
		require.Equal(t, before, snapshot())
	}
	mode.Store("")
	_, err = f.hub.DB.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: before[0].ID, Actor: "tester", TTL: time.Hour, Session: a, Force: true})
	require.NoError(t, err)
	before = snapshot()
	require.Contains(t, post(b, 409, body), "claim_not_held")
	require.Contains(t, post(a, 409, body), "claim_not_held")
	require.Equal(t, before, snapshot())
	code, raw := f.postClaimWithHeaders(ctx, issue.ShortID, `{"actor":"tester","ttl_seconds":7200}`, map[string]string{api.ClaimSessionHeader: a})
	require.Equal(t, 200, code, string(raw))
	post(a, 200, body)
}
