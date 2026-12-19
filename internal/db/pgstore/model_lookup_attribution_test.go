package pgstore_test

import (
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestModelLookupExpiryAndGeneration(t *testing.T) {
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "synthetic-generation")
	require.NoError(t, err)
	var uid string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT uid FROM events WHERE project_id=$1 ORDER BY id LIMIT 1`, project.ID).Scan(&uid))
	seed := func(age string) {
		_, e := store.ExecContext(ctx, `UPDATE events SET model_lookup=jsonb_build_object('state','pending','archive_id','archive-a','principal','principal-a','session','synthetic-session','queued_at',to_char((clock_timestamp()-$1::interval) AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'))::text, model_lookup_due=to_char((clock_timestamp()-interval '1 second') AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'), model=NULL, harness=NULL, matched_by=NULL WHERE uid=$2`, age, uid)
		require.NoError(t, e)
	}
	generation := func() string {
		var value string
		e := store.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.LocalAttributionGenerationMetaKey).Scan(&value)
		if e == sql.ErrNoRows {
			return ""
		}
		require.NoError(t, e)
		return value
	}
	seed("1 hour")
	before := generation()
	claim, err := store.ClaimModelLookup(ctx, "archive-a", "principal-a", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	ok, err := store.FinishModelLookup(ctx, uid, "wrong", "recorded", "", "model", "codex", "window")
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, before, generation())
	ok, err = store.FinishModelLookup(ctx, uid, claim.Token, "unavailable", "not_found", "", "", "")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, before, generation())
	seed("1 hour")
	claim, err = store.ClaimModelLookup(ctx, "archive-a", "principal-a", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	ok, err = store.FinishModelLookup(ctx, uid, claim.Token, "recorded", "", "model", "codex", "window")
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEqual(t, before, generation())
	seed("25 hours")
	count, err := store.ExpireModelLookups(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	var state, reason string
	var session, due sql.NullString
	require.NoError(t, store.QueryRowContext(ctx, `SELECT model_lookup::jsonb->>'state', model_lookup::jsonb->>'reason', model_lookup::jsonb->>'session', model_lookup_due FROM events WHERE uid=$1`, uid).Scan(&state, &reason, &session, &due))
	require.Equal(t, "unavailable", state)
	require.Equal(t, "expired", reason)
	require.False(t, session.Valid)
	require.False(t, due.Valid)
}

// A single pending event must have only one live claimant, even across pools.
func TestModelLookupAttributionClaimFence(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	store, dsn := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	other, err := pgstore.OpenWithConfig(t.Context(), dsn, conformanceConfig())
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	project, err := store.CreateProject(t.Context(), "synthetic-lookup")
	require.NoError(t, err)
	var uid string
	err = store.QueryRowContext(t.Context(), `SELECT uid FROM events WHERE project_id=$1 ORDER BY id LIMIT 1`, project.ID).Scan(&uid)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `UPDATE events SET model_lookup=jsonb_build_object('state','pending','archive_id','archive-a','principal','principal-a','queued_at',to_char(clock_timestamp() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'))::text, model_lookup_due=to_char((clock_timestamp()-interval '1 second') AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') WHERE uid=$1`, uid)
	require.NoError(t, err)
	wrong, err := store.ClaimModelLookup(t.Context(), "archive-a", "principal-b", time.Minute)
	require.NoError(t, err)
	require.Nil(t, wrong)
	wrong, err = store.ClaimModelLookup(t.Context(), "archive-b", "principal-a", time.Minute)
	require.NoError(t, err)
	require.Nil(t, wrong)

	start := make(chan struct{})
	claims := make([]string, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, s := range []*pgstore.Store{store, other} {
		wg.Go(func() {
			<-start
			claim, e := s.ClaimModelLookup(t.Context(), "archive-a", "principal-a", time.Minute)
			errs[i] = e
			if claim != nil {
				claims[i] = claim.Token
			}
		})
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, claims[0] == "", claims[1] == "")
	token := claims[0] + claims[1]
	ok, err := store.GuardModelLookup(t.Context(), uid, "wrong-token")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = store.FinishModelLookup(t.Context(), uid, "wrong-token", "recorded", "", "model", "codex", "window")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = store.GuardModelLookup(t.Context(), uid, token)
	require.NoError(t, err)
	require.True(t, ok)

	// Force the lease into the past using the database clock, without sleeping.
	_, err = store.ExecContext(t.Context(), `UPDATE events SET model_lookup=jsonb_set(model_lookup::jsonb,'{claim,until}',to_jsonb(to_char((clock_timestamp()-interval '1 second') AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')))::text, model_lookup_due=to_char((clock_timestamp()-interval '1 second') AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') WHERE uid=$1`, uid)
	require.NoError(t, err)
	ok, err = store.GuardModelLookup(t.Context(), uid, token)
	require.NoError(t, err)
	require.False(t, ok)
	replacement, err := other.ClaimModelLookup(t.Context(), "archive-a", "principal-a", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, replacement)
	require.NotEqual(t, token, replacement.Token)
	ok, err = store.RetryModelLookup(t.Context(), uid, token, 0)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = other.FinishModelLookup(t.Context(), uid, replacement.Token, "recorded", "", "model", "codex", "window")
	require.NoError(t, err)
	require.True(t, ok)
}
