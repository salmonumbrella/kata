package commentref

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func findingRecord(n int, issue, severity string) Record {
	r := graphRecord(n, issue, "", "")
	r.FindingSeverity = severity
	return r
}

func TestSelectFindingsOrdersAndResolves(t *testing.T) {
	nitOpen := findingRecord(1, "ab12", db.FindingSeverityNit)
	blockerConfirmed := findingRecord(2, "ab12", db.FindingSeverityBlocker)
	majorOpen := findingRecord(3, "ab12", db.FindingSeverityMajor)
	blockerOpen := findingRecord(4, "ab12", db.FindingSeverityBlocker)
	majorAccepted := findingRecord(5, "ab12", db.FindingSeverityMajor)
	majorRefuted := findingRecord(6, "ab12", db.FindingSeverityMajor)
	nitSuperseded := findingRecord(7, "ab12", db.FindingSeverityNit)
	otherIssue := findingRecord(8, "cd34", db.FindingSeverityBlocker)
	plain := graphRecord(9, "ab12", "", "")
	accepted := graphRecord(14, "ab12", majorAccepted.UID, "reply")
	accepted.FindingDisposition = db.FindingDispositionAcceptedRisk
	records := []Record{
		nitOpen, blockerConfirmed, majorOpen, blockerOpen, majorAccepted, majorRefuted, nitSuperseded, otherIssue, plain,
		graphRecord(10, "cd34", blockerConfirmed.UID, "confirm"), // resolution from another issue in the project
		graphRecord(11, "ab12", blockerOpen.UID, "reply"),        // a plain reply leaves the finding open
		graphRecord(12, "ab12", majorRefuted.UID, "refute"),
		graphRecord(13, "ab12", nitSuperseded.UID, "supersede"),
		accepted,
	}

	open, err := Select(records, "ab12", Options{Findings: FindingsOpen})
	require.NoError(t, err)
	require.Equal(t, []string{blockerOpen.UID, majorOpen.UID, nitOpen.UID}, uids(open.Comments))
	for _, r := range open.Comments {
		require.Equal(t, FindingStatusOpen, r.FindingStatus)
	}

	all, err := Select(records, "ab12", Options{Findings: FindingsAll})
	require.NoError(t, err)
	require.Equal(t, []string{blockerConfirmed.UID, blockerOpen.UID, majorOpen.UID, majorAccepted.UID, majorRefuted.UID, nitOpen.UID, nitSuperseded.UID}, uids(all.Comments))
	status := map[string]string{}
	for _, r := range all.Comments {
		status[r.UID] = r.FindingStatus
	}
	require.Equal(t, FindingStatusResolved, status[blockerConfirmed.UID])
	require.Equal(t, FindingStatusResolved, status[majorAccepted.UID])
	require.Equal(t, FindingStatusResolved, status[majorRefuted.UID])
	require.Equal(t, FindingStatusResolved, status[nitSuperseded.UID])
	require.Equal(t, FindingStatusOpen, status[blockerOpen.UID])

	require.Equal(t, []string{blockerOpen.UID}, OpenFindings(records, "ab12", db.FindingSeverityBlocker))

	plainView, err := Select(records, "ab12", Options{})
	require.NoError(t, err)
	for _, r := range plainView.Comments {
		if r.UID == blockerConfirmed.UID {
			require.Equal(t, FindingStatusResolved, r.FindingStatus, "the default view annotates findings too")
		}
		if r.UID == plain.UID {
			require.Empty(t, r.FindingStatus)
		}
	}

	for _, bad := range []Options{
		{Findings: "closed"},
		{Findings: FindingsOpen, Thread: "c:aaaaaa"},
		{Findings: FindingsOpen, Inbound: "worker"},
		{Findings: FindingsOpen, Since: "c:aaaaaa"},
	} {
		_, err := Select(records, "ab12", bad)
		require.Error(t, err, bad)
	}
}

func uids(records []Record) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.UID
	}
	return out
}
