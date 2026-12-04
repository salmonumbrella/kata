package daemon

import (
	"context"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func registerFederationHistoryHandlers(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{OperationID: "fetchIssueFederationHistory", Method: http.MethodPost, Path: "/api/v1/projects/{project_id}/issues/{issue_uid}/federation/history"}, func(ctx context.Context, in *api.ProjectFederationHistoryRequest) (*api.FederationAuditHistoryResponse, error) {
		project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
		if err != nil {
			return nil, historyAPIError(err, "project not found")
		}
		issue, err := cfg.DB.IssueByUID(ctx, in.IssueUID, db.IncludeDeletedNo)
		if err != nil {
			return nil, historyAPIError(err, "issue not found")
		}
		if issue.ProjectID != project.ID {
			return nil, api.NewError(http.StatusNotFound, "not_found", "issue not found", "", nil)
		}
		binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
		if err != nil {
			return nil, historyAPIError(err, "federation binding not found")
		}
		if !binding.IsDirectSpoke() || !binding.Enabled {
			return nil, api.NewError(http.StatusConflict, "federation_history_unsupported", "issue history requires an enabled direct spoke binding", "", nil)
		}
		transfer, err := cfg.DB.FederationHistoryTransfer(ctx, project.UID, issue.UID)
		if errors.Is(err, db.ErrNotFound) {
			now := time.Now().UTC()
			transfer = db.FederationHistoryTransfer{ProjectUID: project.UID, IssueUID: issue.UID, HorizonEventID: binding.ReplayHorizonEventID, StartedAt: now, UpdatedAt: now, Complete: binding.ReplayHorizonEventID <= 1}
			if err := cfg.DB.PutFederationHistoryPage(ctx, db.FederationHistoryPage{Transfer: transfer}); err != nil {
				return nil, internalAPIError(err)
			}
		} else if err != nil {
			return nil, internalAPIError(err)
		}
		if !transfer.Complete {
			credential, found, err := cfg.federationCredentialStore().FederationCredential(ctx, project.UID)
			if err != nil {
				return nil, internalAPIError(err)
			}
			if !found || credential.Token == "" {
				return nil, api.NewError(http.StatusServiceUnavailable, "federation_offline", "federation credential is unavailable", "", nil)
			}
			if cfg.FederationHubClient == nil {
				return nil, api.NewError(http.StatusServiceUnavailable, "federation_offline", "federation hub client is unavailable", "", nil)
			}
			hub, err := cfg.FederationHubClient(ctx, credential)
			if err != nil {
				return nil, internalAPIError(err)
			}
			pageLimit := in.Limit
			if pageLimit <= 0 {
				pageLimit = 100
			}
			if pageLimit > 1000 {
				pageLimit = 1000
			}
			u, _ := url.Parse(strings.TrimRight(credential.HubURL, "/") + "/api/v1/projects/" + strconv.FormatInt(binding.HubProjectID, 10) + "/events")
			q := u.Query()
			q.Set("issue_uid", issue.UID)
			q.Set("after_id", strconv.FormatInt(transfer.AcknowledgedThroughEventID, 10))
			q.Set("limit", strconv.Itoa(pageLimit))
			u.RawQuery = q.Encode()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			req.Header.Set("Authorization", "Bearer "+credential.Token)
			resp, err := hub.Do(req)
			if err != nil {
				return nil, internalAPIError(err)
			}
			raw, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				return nil, internalAPIError(readErr)
			}
			if resp.StatusCode >= 300 {
				return nil, api.NewError(http.StatusBadGateway, "invalid_hub_response", "hub rejected issue history request", "", nil)
			}
			var poll api.PollEventsBody
			if err := json.Unmarshal(raw, &poll); err != nil {
				return nil, internalAPIError(err)
			}
			maxID := transfer.AcknowledgedThroughEventID
			page := db.FederationHistoryPage{Transfer: transfer}
			for _, event := range poll.Events {
				if event.EventID >= transfer.HorizonEventID {
					continue
				}
				if event.EventID > maxID {
					maxID = event.EventID
				}
				envelope, _ := jsonv1.Marshal(event)
				page.Events = append(page.Events, db.FederationHistoryEvent{ProjectUID: project.UID, IssueUID: issue.UID, EventUID: event.EventUID, HubEventID: event.EventID, ContentHash: event.ContentHash, Envelope: envelope})
			}
			page.Transfer.AcknowledgedThroughEventID = maxID
			page.Transfer.Complete = len(poll.Events) == 0 || maxID >= transfer.HorizonEventID-1
			page.Transfer.UpdatedAt = time.Now().UTC()
			if err := cfg.DB.PutFederationHistoryPage(ctx, page); err != nil {
				return nil, internalAPIError(err)
			}
			transfer = page.Transfer
		}
		return historyResponse(ctx, cfg.DB, transfer, in.AfterHubEventID, int64(in.Limit))
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "getIssueFederationHistory", Method: http.MethodGet, Path: "/api/v1/projects/{project_id}/issues/{issue_uid}/federation/history"}, func(ctx context.Context, in *api.ProjectFederationHistoryRequest) (*api.FederationAuditHistoryResponse, error) {
		project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
		if err != nil {
			return nil, historyAPIError(err, "project not found")
		}
		transfer, err := cfg.DB.FederationHistoryTransfer(ctx, project.UID, in.IssueUID)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(http.StatusNotFound, "federation_history_not_found", "issue history transfer not found", "", nil)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		return historyResponse(ctx, cfg.DB, transfer, in.AfterHubEventID, int64(in.Limit))
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "clearIssueFederationHistory", Method: http.MethodDelete, Path: "/api/v1/projects/{project_id}/issues/{issue_uid}/federation/history"}, func(ctx context.Context, in *api.FederationAuditHistoryClearRequest) (*api.FederationAuditHistoryClearResponse, error) {
		if err := validateExactConfirm(in.Confirm, "CLEAR FEDERATION AUDIT HISTORY"); err != nil {
			return nil, err
		}
		project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
		if err != nil {
			return nil, historyAPIError(err, "project not found")
		}
		n, err := cfg.DB.ClearFederationHistory(ctx, project.UID, in.IssueUID)
		if err != nil {
			return nil, internalAPIError(err)
		}
		return &api.FederationAuditHistoryClearResponse{Cleared: n}, nil
	})
}

func historyAPIError(err error, fallback string) error {
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(http.StatusNotFound, "not_found", fallback, "", nil)
	}
	return internalAPIError(err)
}

func historyResponse(ctx context.Context, store db.Storage, transfer db.FederationHistoryTransfer, after, limit int64) (*api.FederationAuditHistoryResponse, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	events, err := store.FederationHistoryEvents(ctx, transfer.ProjectUID, transfer.IssueUID, after, int(limit))
	if err != nil {
		return nil, internalAPIError(err)
	}
	out := &api.FederationAuditHistoryResponse{}
	out.Body.Transfer = api.FederationAuditHistoryTransfer{ProjectUID: transfer.ProjectUID, IssueUID: transfer.IssueUID, HorizonEventID: transfer.HorizonEventID, AcknowledgedThroughEventID: transfer.AcknowledgedThroughEventID, HubResetAfterEventID: transfer.HubResetAfterEventID, Complete: transfer.Complete, State: map[bool]string{true: "complete", false: "partial"}[transfer.Complete]}
	out.Body.Events = make([]api.FederationAuditHistoryEvent, 0, len(events))
	for _, event := range events {
		out.Body.Events = append(out.Body.Events, api.FederationAuditHistoryEvent{ProjectUID: event.ProjectUID, IssueUID: event.IssueUID, EventUID: event.EventUID, HubEventID: event.HubEventID, ContentHash: event.ContentHash, Envelope: event.Envelope})
	}
	return out, nil
}
