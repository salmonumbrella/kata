package issuesync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// StatusLinkResolution is the provider-neutral result of verifying an existing
// remote object before a status-only mapping is written.
type StatusLinkResolution struct {
	ExternalID string
	SourceKey  string
	Locator    string
	Status     string
	ObservedAt time.Time
}

// ResolveExistingStatus reads and normalizes one existing mapping through the
// provider's read-only status session. Providers remain responsible for
// canonical external identity and source membership before this helper runs.
func ResolveExistingStatus(ctx context.Context, run StatusRun, mapping db.IssueStatusMapping, sourceKey, externalID string) (StatusLinkResolution, error) {
	if run == nil || strings.TrimSpace(sourceKey) == "" || strings.TrimSpace(externalID) == "" {
		return StatusLinkResolution{}, fmt.Errorf("status link requires a provider session, source key, and external ID")
	}
	obs, err := run.ReadStatus(ctx, mapping)
	if err != nil {
		return StatusLinkResolution{}, err
	}
	status := strings.ToLower(strings.TrimSpace(obs.Status))
	if status != "open" && status != "closed" {
		return StatusLinkResolution{}, fmt.Errorf("provider returned unsupported status %q", obs.Status)
	}
	at := obs.Version
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return StatusLinkResolution{ExternalID: externalID, SourceKey: sourceKey, Locator: obs.Locator, Status: status, ObservedAt: at.UTC()}, nil
}
