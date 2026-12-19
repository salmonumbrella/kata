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

type GrantCronRuntimeRequest struct {
	CronRuntimeRequest
	Body RuntimeGrant
}

type RuntimeGrantInfo struct {
	Epoch          string `json:"epoch"`
	Generation     string `json:"generation"`
	RuntimeUID     string `json:"runtime_uid"`
	ProjectUID     string `json:"project_uid"`
	Adapter        string `json:"adapter"`
	ExecutionActor string `json:"execution_actor"`
	Sequence       int64  `json:"sequence"`
}

type RuntimeGrantResponse struct{ Body RuntimeGrantInfo }

type RuntimeReporterRequest struct {
	CronRuntimeRequest
	Authorization string `header:"Authorization"`
}

type ConfirmCronRuntimeRequest struct {
	RuntimeReporterRequest
	Body cron.RuntimeConfirmation
}

type RuntimeAcknowledgement struct {
	RuntimeGrantInfo
	ConfirmedAt time.Time `json:"confirmed_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Active      bool      `json:"active"`
}

type ConfirmCronRuntimeResponse struct{ Body RuntimeAcknowledgement }

type CronCandidatesRequest struct {
	CronDefinitionRequest
	Authorization string `header:"Authorization"`
}

type CronCandidates struct {
	ProjectUID string                   `json:"project_uid"`
	JobUID     string                   `json:"job_uid"`
	Coverage   string                   `json:"coverage" enum:"unknown"`
	Candidates []RuntimeAcknowledgement `json:"candidates"`
}

type CronCandidatesResponse struct{ Body CronCandidates }
