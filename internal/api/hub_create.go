package api

// KeyedIssue deliberately has no owner, links, metadata or look-alike overrides.
type KeyedIssue struct {
	Key      string   `json:"key" required:"true" minLength:"1" maxLength:"256"`
	Title    string   `json:"title" required:"true"`
	Body     string   `json:"body,omitempty"`
	Labels   []string `json:"labels,omitempty"`
	Priority *int64   `json:"priority,omitempty"`
}

// ViaHubBody carries the caller and keyed issue submitted to a spoke.
type ViaHubBody struct {
	Actor string     `json:"actor,omitempty"`
	Issue KeyedIssue `json:"issue" required:"true"`
}

// CreateIssueViaHubRequest selects the local project for a coordinated create.
type CreateIssueViaHubRequest struct {
	ProjectID int64 `path:"project_id" minimum:"1"`
	Body      ViaHubBody
}

// KeyedCreateAuthority carries authenticated identity, never a bearer.
type KeyedCreateAuthority struct {
	Version       int    `json:"version"`
	ProjectID     int64  `json:"project_id"`
	ProjectUID    string `json:"project_uid"`
	RootUID       string `json:"root_uid"`
	SpokeUID      string `json:"spoke_uid"`
	EnrollmentID  int64  `json:"enrollment_id"`
	Actor         string `json:"actor"`
	Horizon       int64  `json:"horizon"`
	PriorEventUID string `json:"prior_event_uid,omitempty"`
	PriorHash     string `json:"prior_hash,omitempty"`
}

// KeyedCreateAuthorityRequest asks the root to verify an enrollment and optional receipt.
type KeyedCreateAuthorityRequest struct {
	ProjectID     int64  `path:"project_id" minimum:"1"`
	Authorization string `header:"Authorization"`
	Receipt       string `query:"receipt,omitempty"`
}

// KeyedCreateAuthorityResponse returns the root's current routing authority.
type KeyedCreateAuthorityResponse struct {
	Body KeyedCreateAuthority
}

// FederatedCreateBody binds a keyed issue to the expected root authority.
type FederatedCreateBody struct {
	Expected KeyedCreateAuthority `json:"expected" required:"true"`
	Issue    KeyedIssue           `json:"issue" required:"true"`
}

// CreateFederatedIssueRequest submits a coordinated create to the root.
type CreateFederatedIssueRequest struct {
	ProjectID     int64  `path:"project_id" minimum:"1"`
	Authorization string `header:"Authorization"`
	Body          FederatedCreateBody
}

// KeyedCreateIdentity identifies the participants in a portable receipt.
// Numeric routing, enrollment and replay coordinates stay in the request.
type KeyedCreateIdentity struct {
	Version    int    `json:"version"`
	ProjectUID string `json:"project_uid"`
	RootUID    string `json:"root_uid"`
	SpokeUID   string `json:"spoke_uid"`
	Actor      string `json:"actor"`
}

// Identity returns the portable part of the admitted routing authority.
func (a KeyedCreateAuthority) Identity() KeyedCreateIdentity {
	return KeyedCreateIdentity{
		Version: a.Version, ProjectUID: a.ProjectUID, RootUID: a.RootUID,
		SpokeUID: a.SpokeUID, Actor: a.Actor,
	}
}

// FederatedCreateReceipt excludes backend-local projection identifiers.
type FederatedCreateReceipt struct {
	Authority   KeyedCreateIdentity `json:"authority"`
	IssueUID    string              `json:"issue_uid"`
	EventUID    string              `json:"event_uid"`
	ContentHash string              `json:"content_hash"`
	Fingerprint string              `json:"fingerprint"`
	Reused      *bool               `json:"reused"`
}

// CreateFederatedIssueResponse returns the root's portable create receipt.
type CreateFederatedIssueResponse struct {
	Body FederatedCreateReceipt
}
