package issuesync

import (
	"context"
	"go.kenn.io/kata/internal/db"
	"testing"
	"time"
)

type linkRun struct{}

func (linkRun) ReadStatus(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
	return StatusObservation{Status: " CLOSED ", Version: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Locator: "remote"}, nil
}
func (linkRun) WriteStatus(context.Context, db.IssueStatusMapping, string, func() error) (StatusObservation, error) {
	return StatusObservation{}, nil
}
func TestResolveExistingStatusNormalizesProviderObservation(t *testing.T) {
	got, err := ResolveExistingStatus(t.Context(), linkRun{}, db.IssueStatusMapping{}, "source", "remote-id")
	if err != nil || got.Status != "closed" || got.Locator != "remote" {
		t.Fatalf("got %#v, %v", got, err)
	}
}
