package db

import "time"

// FederationHistoryTransfer is the durable checkpoint for an explicitly
// requested issue-history audit. Hub event IDs are kept separate from local
// event IDs because audit rows do not participate in the live event stream.
type FederationHistoryTransfer struct {
	ProjectUID                 string
	IssueUID                   string
	HorizonEventID             int64
	AcknowledgedThroughEventID int64
	HubResetAfterEventID       int64
	Complete                   bool
	StartedAt                  time.Time
	UpdatedAt                  time.Time
}

// FederationHistoryEvent is one retained hub envelope stored for inspection.
// Envelope contains the exact JSON received from the hub.
type FederationHistoryEvent struct {
	ProjectUID  string
	IssueUID    string
	EventUID    string
	HubEventID  int64
	ContentHash string
	Envelope    []byte
}

// FederationHistoryPage records a page and advances its checkpoint atomically.
type FederationHistoryPage struct {
	Transfer FederationHistoryTransfer
	Events   []FederationHistoryEvent
}
