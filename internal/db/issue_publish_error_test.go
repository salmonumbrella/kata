package db

import (
	"strings"
	"testing"
)

func TestIssuePublicationPendingError(t *testing.T) {
	const attemptUID = "attempt-example"
	err := &IssuePublicationPendingError{
		AttemptUID: attemptUID,
		Provider:   "notion",
		IssueUID:   "issue-example",
		IssueRef:   "spoke-project#abc4",
		Phase:      "dispatching",
	}

	message := err.Error()
	if !strings.HasPrefix(message, "unresolved publication (dispatching);") {
		t.Fatalf("recovery message should begin with its phase, got %q", message)
	}
	if got := strings.Count(message, attemptUID); got != 1 {
		t.Fatalf("recovery message should include attempt ID only in --attempt, got %d occurrences in %q", got, message)
	}
	if !strings.Contains(message, "--attempt "+attemptUID) {
		t.Fatalf("recovery message should retain the --attempt argument, got %q", message)
	}
	if !strings.Contains(message, "kata sync notion publish spoke-project#abc4 --adopt <remote-id> or --resolve-not-created") {
		t.Fatalf("missing recovery options in %q", message)
	}
	err.Phase = IssuePublicationCreated
	if got := err.Error(); got != "unresolved publication (created); run kata sync notion publish spoke-project#abc4 again" {
		t.Fatalf("expected only a plain publish retry, got %q", got)
	}
}
