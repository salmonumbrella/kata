package api

import (
	"time"

	"go.kenn.io/kata/internal/cron"
)

// BeatCronRuntimeBody is an attributed, non-durable adapter advertisement.
type BeatCronRuntimeBody struct {
	Actor string `json:"actor,omitempty"`
	cron.RuntimeBeat
}

// CronRuntimeRequest scopes a stable runtime installation UID to its project.
type CronRuntimeRequest struct {
	CronProjectRequest
	RuntimeUID string `path:"runtime_uid"`
}

// BeatCronRuntimeRequest replaces the current advertisement for one runtime.
type BeatCronRuntimeRequest struct {
	CronRuntimeRequest
	Body BeatCronRuntimeBody
}

// BeatCronRuntimeResponse reports the accepted local advertisement.
type BeatCronRuntimeResponse struct {
	Body struct {
		Runtime cron.Runtime `json:"runtime"`
	}
}

// CronRuntimesResponse contains local observations and advisory warnings.
type CronRuntimesResponse struct{ Body cron.RuntimeInventory }

// RuntimeGrant authorizes one reporting authority for a single installation.
type RuntimeGrant struct {
	Reporter       string `json:"reporter" enum:"owner,static_token,db_token,trusted_proxy,enrollment"`
	ReporterID     int64  `json:"reporter_id,omitempty" minimum:"1"`
	ReporterActor  string `json:"reporter_actor,omitempty"`
	ExecutionActor string `json:"execution_actor"`
	Adapter        string `json:"adapter"`
}

// GrantCronRuntimeRequest creates or replaces a runtime grant at the project root.
type GrantCronRuntimeRequest struct {
	CronRuntimeRequest
	Body RuntimeGrant
}

// RuntimeGrantInfo identifies a grant and its last accepted sequence.
type RuntimeGrantInfo struct {
	Epoch          string `json:"epoch"`
	Generation     string `json:"generation"`
	RuntimeUID     string `json:"runtime_uid"`
	ProjectUID     string `json:"project_uid"`
	Adapter        string `json:"adapter"`
	ExecutionActor string `json:"execution_actor"`
	Sequence       int64  `json:"sequence"`
}

// RuntimeGrantResponse returns the current grant to its administrator or reporter.
type RuntimeGrantResponse struct{ Body RuntimeGrantInfo }

// RuntimeReporterRequest carries the reporter credentials for a runtime.
type RuntimeReporterRequest struct {
	CronRuntimeRequest
	Authorization string `header:"Authorization"`
}

// ConfirmCronRuntimeRequest submits a runtime's complete selection to the root.
type ConfirmCronRuntimeRequest struct {
	RuntimeReporterRequest
	Body cron.RuntimeConfirmation
}

// RuntimeAcknowledgement records when the root accepted a confirmation and when it expires.
type RuntimeAcknowledgement struct {
	RuntimeGrantInfo
	ConfirmedAt time.Time `json:"confirmed_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Active      bool      `json:"active"`
}

// ConfirmCronRuntimeResponse returns the root's acknowledgement to the reporter.
type ConfirmCronRuntimeResponse struct{ Body RuntimeAcknowledgement }

// CronCandidatesRequest identifies the job whose eligible runtimes to list.
type CronCandidatesRequest struct {
	CronDefinitionRequest
	Authorization string `header:"Authorization"`
}

// CronCandidates lists confirmed runtimes for a job revision with unknown overall coverage.
type CronCandidates struct {
	ProjectUID string `json:"project_uid"`
	cron.RuntimeSelection
	Coverage   string                   `json:"coverage" enum:"unknown"`
	Candidates []RuntimeAcknowledgement `json:"candidates"`
}

// CronCandidatesResponse returns the root's candidate list to a project reader.
type CronCandidatesResponse struct{ Body CronCandidates }
