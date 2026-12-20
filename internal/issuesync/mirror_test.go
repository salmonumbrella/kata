package issuesync

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

func TestRunnerStatusMirrors(t *testing.T) {
	ctx := t.Context()
	s, source, _, at := statusFixture(t, 0)
	bind := func(id, mode string) db.IssueSyncBinding {
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: source.ProjectID,
			AddSource: true, Provider: "notion", SourceKey: "notion:" + id, RemoteID: id, DisplayName: id,
			Config: []byte(`{"status_sync":"` + mode + `"}`), IntervalSeconds: 300})
		require.NoError(t, err)
		return b
	}
	target := bind("target", "two-way")
	other := bind("other", "two-way")
	disabled := bind("disabled", "two-way")
	_, err := s.DisableIssueSyncBindingByID(ctx, disabled.ID)
	require.NoError(t, err)
	oneWay := bind("read-only", "one-way")
	remote := map[string]string{source.SourceKey: "open", target.SourceKey: "open"}
	pub := &publishFake{preflight: func(_ context.Context, issue db.Issue) {
		require.Equal(t, "Original", issue.Title)
		require.Empty(t, issue.Body)
	}, create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		return publishRemote(), nil
	}}
	mirrors := &StatusMirrors{Adapter: func(string) PublishAdapter { return pub }, Routes: []config.StatusMirror{
		{Project: "example-project", Source: source.SourceKey, Destinations: []string{target.SourceKey, oneWay.SourceKey, disabled.SourceKey, "notion:missing"}},
		{Project: "another-project", Source: source.SourceKey, Destinations: []string{other.SourceKey}},
		{Project: "example-project", Source: target.SourceKey, Destinations: []string{other.SourceKey}},
	}}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	sync := func(b db.IssueSyncBinding, id, title string, routes *StatusMirrors) {
		at = at.Add(time.Minute)
		a := statusAdapter(b, &statusTestRun{
			read: func(_ context.Context, m db.IssueStatusMapping) (StatusObservation, error) {
				if m.Mapping.ExternalID != "new" && m.Mapping.ExternalID != "page:remote" {
					return observed("open", at), nil
				}
				return observed(remote[b.SourceKey], at), nil
			},
			write: func(_ context.Context, _ db.IssueStatusMapping, desired string, admit func() error) (StatusObservation, error) {
				require.NoError(t, admit())
				remote[b.SourceKey] = desired
				return observed(desired, at), nil
			},
		})
		a.prepare = func(_ context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
			p := testPrepared(binding, at)
			item := &p.Batch.Items[0]
			item.ExternalID, item.Title, item.Body = id, title, "Private notes"
			return p, nil
		}
		r := NewRunner(RunnerConfig{Store: s, Adapter: a, Mirrors: routes, Logger: logger, Clock: func() time.Time { return at }})
		_, err := r.RunOnce(ctx, b.ID)
		require.NoError(t, err)
	}
	sync(source, "baseline", "Backlog", mirrors)
	sync(source, "existing", "Before opt-in", nil)
	sync(source, "existing", "Updated", mirrors)
	require.Zero(t, pub.creates)
	// A busy target delays creation across runners, even if the source is edited.
	lock := claimStatusImport(t, s, target)
	sync(source, "new", "Original", mirrors)
	require.Zero(t, pub.creates)
	for _, key := range []string{disabled.SourceKey, oneWay.SourceKey, "notion:missing"} {
		require.Contains(t, logs.String(), "destination="+key)
	}
	require.Contains(t, logs.String(), "enable two-way status sync")
	_, err = s.RecordIssueSyncSuccess(ctx, db.IssueSyncSuccessParams{BindingID: target.ID, StartedAt: lock.StartedAt, At: at, CursorAt: at})
	require.NoError(t, err)
	paused := *mirrors
	paused.Routes = paused.Routes[1:]
	sync(source, "new", "Later edit", &paused)
	require.Zero(t, pub.creates)
	sync(source, "new", "Later edit", mirrors)
	require.Equal(t, 1, pub.creates)
	require.Equal(t, target.ID, pub.openedBinding.ID)
	m, err := s.ImportMappingBySource(ctx, source.ProjectID, source.SourceKey, "issue", "new")
	require.NoError(t, err)
	require.NotNil(t, m.IssueID)
	check := func(expected string) {
		issue, err := s.IssueByID(ctx, *m.IssueID)
		require.NoError(t, err)
		require.Equal(t, "Later edit", issue.Title)
		require.Equal(t, expected, issue.Status)
		require.Equal(t, expected, remote[source.SourceKey])
		require.Equal(t, expected, remote[target.SourceKey])
	}
	roundTrip := func() {
		sync(target, "page:remote", "Destination title", mirrors)
		sync(source, "new", "Later edit", mirrors)
	}
	remote[target.SourceKey] = "closed"
	roundTrip()
	check("closed")
	_, _, _, err = s.ReopenIssue(ctx, *m.IssueID, "worker")
	require.NoError(t, err)
	roundTrip()
	check("open")
	remote[source.SourceKey] = "closed"
	roundTrip()
	roundTrip()
	check("closed")
	require.Equal(t, 1, pub.creates, "destination imports must not chain to another source")
}
