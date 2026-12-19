package sqlitestore_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestModelLookupQueueStoreClockAndGeneration(t *testing.T) {
	d, ctx, p, _ := setupTestIssue(t)
	var uid string
	require.NoError(t, d.QueryRowContext(ctx, `SELECT uid FROM events WHERE project_id=? ORDER BY id LIMIT 1`, p.ID).Scan(&uid))
	seed := func(age string) {
		_, err := d.ExecContext(ctx, `UPDATE events SET model_lookup=json_object('state','pending','archive_id','archive-a','principal','principal-a','session','synthetic-session','queued_at',strftime('%Y-%m-%dT%H:%M:%fZ','now',?)), model_lookup_due=strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 second'), model=NULL, harness=NULL, matched_by=NULL WHERE uid=?`, age, uid)
		require.NoError(t, err)
	}
	generation := func() string {
		var value string
		err := d.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, db.LocalAttributionGenerationMetaKey).Scan(&value)
		if err == sql.ErrNoRows {
			return ""
		}
		require.NoError(t, err)
		return value
	}
	seed("-1 hour")
	before := generation()
	wrong, err := d.ClaimModelLookup(ctx, "archive-a", "other", time.Minute)
	require.NoError(t, err)
	require.Nil(t, wrong)
	claim, err := d.ClaimModelLookup(ctx, "archive-a", "principal-a", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	ok, err := d.FinishModelLookup(ctx, uid, "wrong", "recorded", "", "model", "codex", "window")
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, before, generation())
	ok, err = d.FinishModelLookup(ctx, uid, claim.Token, "unavailable", "not_found", "", "", "")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, before, generation())

	seed("-1 hour")
	claim, err = d.ClaimModelLookup(ctx, "archive-a", "principal-a", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	_, err = d.ExecContext(ctx, `UPDATE events SET model_lookup=json_set(model_lookup,'$.claim.until',strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 second')), model_lookup_due=strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 second') WHERE uid=?`, uid)
	require.NoError(t, err)
	ok, err = d.GuardModelLookup(ctx, uid, claim.Token)
	require.NoError(t, err)
	require.False(t, ok)
	replacement, err := d.ClaimModelLookup(ctx, "archive-a", "principal-a", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, replacement)
	require.NotEqual(t, claim.Token, replacement.Token)
	ok, err = d.FinishModelLookup(ctx, uid, replacement.Token, "recorded", "", "model", "codex", "window")
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEqual(t, before, generation())
	var model string
	require.NoError(t, d.QueryRowContext(ctx, `SELECT model FROM events WHERE uid=?`, uid).Scan(&model))
	require.Equal(t, "model", model)

	seed("-25 hours")
	count, err := d.ExpireModelLookups(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	var state, reason string
	var session, due sql.NullString
	require.NoError(t, d.QueryRowContext(ctx, `SELECT json_extract(model_lookup,'$.state'), json_extract(model_lookup,'$.reason'), json_extract(model_lookup,'$.session'), model_lookup_due FROM events WHERE uid=?`, uid).Scan(&state, &reason, &session, &due))
	require.Equal(t, "unavailable", state)
	require.Equal(t, "expired", reason)
	require.False(t, session.Valid)
	require.False(t, due.Valid)
}
