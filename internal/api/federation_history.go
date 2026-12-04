package api

// ProjectFederationHistoryRequest starts or resumes a local issue-history
// audit transfer. The transfer is deliberately scoped to one issue.
type ProjectFederationHistoryRequest struct {
	ProjectID       int64  `path:"project_id"`
	IssueUID        string `path:"issue_uid"`
	AfterHubEventID int64  `query:"after_hub_event_id,omitempty"`
	Limit           int    `query:"limit,omitempty"`
}

// FederationAuditHistoryResponse returns a retained history page.
type FederationAuditHistoryResponse struct {
	Body struct {
		Transfer FederationAuditHistoryTransfer `json:"transfer"`
		Events   []FederationAuditHistoryEvent  `json:"events"`
	}
}

// FederationAuditHistoryClearRequest confirms a local history deletion.
type FederationAuditHistoryClearRequest struct {
	ProjectFederationHistoryRequest
	Confirm string `header:"X-Kata-Confirm"`
}

// FederationAuditHistoryEvent is one retained hub event envelope.
type FederationAuditHistoryEvent struct {
	ProjectUID  string `json:"project_uid"`
	IssueUID    string `json:"issue_uid"`
	EventUID    string `json:"event_uid"`
	HubEventID  int64  `json:"hub_event_id"`
	ContentHash string `json:"content_hash"`
	Envelope    []byte `json:"envelope"`
}

// FederationAuditHistoryTransfer reports the local transfer checkpoint.
type FederationAuditHistoryTransfer struct {
	TransferID                 int64                         `json:"transfer_id"`
	ProjectUID                 string                        `json:"project_uid"`
	IssueUID                   string                        `json:"issue_uid"`
	HorizonEventID             int64                         `json:"horizon_event_id"`
	AcknowledgedThroughEventID int64                         `json:"acknowledged_through_event_id"`
	HubResetAfterEventID       int64                         `json:"hub_reset_after_event_id,omitempty"`
	Complete                   bool                          `json:"complete"`
	State                      string                        `json:"state"`
	Events                     []FederationAuditHistoryEvent `json:"events,omitempty"`
}

// FederationAuditHistoryClearResponse reports deleted event rows.
type FederationAuditHistoryClearResponse struct {
	Cleared int64 `json:"cleared"`
}
