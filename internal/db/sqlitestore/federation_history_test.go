package sqlitestore_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestFederationHistoryPageRoundTripAndClear(t *testing.T) {
	store := openTestDB(t)
	project := createProject(t.Context(), t, store, "spoke-project")
	at := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	page := db.FederationHistoryPage{
		Transfer: db.FederationHistoryTransfer{ProjectUID: project.UID, IssueUID: "01HISTORYISSUE00000000000000", HorizonEventID: 20, AcknowledgedThroughEventID: 3, Complete: true, StartedAt: at, UpdatedAt: at},
		Events:   []db.FederationHistoryEvent{{ProjectUID: project.UID, IssueUID: "01HISTORYISSUE00000000000000", EventUID: "01HISTORYEVENT0000000000000", HubEventID: 3, ContentHash: "hash", Envelope: []byte(`{"type":"issue.edited"}`)}},
	}
	require.NoError(t, store.PutFederationHistoryPage(t.Context(), page))
	got, err := store.FederationHistoryTransfer(t.Context(), page.Transfer.ProjectUID, page.Transfer.IssueUID)
	require.NoError(t, err)
	require.Equal(t, int64(3), got.AcknowledgedThroughEventID)
	rows, err := store.FederationHistoryEvents(t.Context(), page.Transfer.ProjectUID, page.Transfer.IssueUID, 0, 100)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, page.Events[0].Envelope, rows[0].Envelope)
	_, err = store.ClearFederationHistory(t.Context(), page.Transfer.ProjectUID, page.Transfer.IssueUID)
	require.NoError(t, err)
	_, err = store.FederationHistoryTransfer(t.Context(), page.Transfer.ProjectUID, page.Transfer.IssueUID)
	require.ErrorIs(t, err, db.ErrNotFound)
}
