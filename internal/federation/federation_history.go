package federation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// Each pass does at most one page per active spoke, independently of live sync.
func (r *Runner) backfillHistory(ctx context.Context, credentials config.FederationCredentialStore, validate func(context.Context) error, retry map[int64]time.Time) error {
	if r.DrainAdmission != nil {
		lease, ok, _ := r.DrainAdmission()
		if !ok {
			return nil
		}
		if lease != nil {
			defer lease.Release()
		}
	}
	bindings, err := r.DB.ListFederationBindings(ctx)
	if err != nil {
		return err
	}
	var failures []error
	failed := func(id int64, err error) {
		retry[id] = r.refusalNow().Add(r.effectiveInterval())
		failures = append(failures, err)
	}
	for _, b := range bindings {
		if !b.Enabled || !b.IsDirectSpoke() || b.ReplayHorizonEventID <= 1 {
			continue
		}
		if r.refusalNow().Before(retry[b.ProjectID]) {
			continue
		}
		h, err := r.DB.FederationHistory(ctx, b.ProjectID)
		if err != nil {
			failed(b.ProjectID, err)
			continue
		}
		if h.State != "backfilling" {
			continue
		}
		if err := validateFederationRunnerLease(ctx, validate); err != nil {
			return err
		}
		p, err := r.DB.ProjectByID(ctx, b.ProjectID)
		if err != nil {
			failed(b.ProjectID, err)
			continue
		}
		if p.DeletedAt != nil {
			continue
		}
		page, next, err := r.historyPage(ctx, credentials, p, b, h.AfterID)
		if leaseErr := validateFederationRunnerLease(ctx, validate); leaseErr != nil {
			return leaseErr
		}
		if err == nil {
			err = r.DB.SaveFederationHistory(ctx, b, h.AfterID, next, page, "")
		}
		if err != nil {
			saveErr := r.DB.SaveFederationHistory(ctx, b, h.AfterID, h.AfterID, nil, err.Error())
			failed(b.ProjectID, errors.Join(err, saveErr))
		}
	}
	return errors.Join(failures...)
}

func (r *Runner) historyPage(ctx context.Context, credentials config.FederationCredentialStore, p db.Project, b db.FederationBinding, after int64) ([]db.HistoryEvent, int64, error) {
	creds, found, err := credentials.FederationCredential(ctx, p.UID)
	if err != nil {
		return nil, 0, err
	}
	if !found {
		return nil, 0, errors.New("missing federation credential")
	}
	creds = config.FederationTransportCredential(b.HubURL, b.HubProjectID, b.AllowInsecure, creds)
	client, err := NewClient(ctx, creds.HubURL, creds.Token, clientOptsForCredential(r.clientOpts(), creds))
	if err != nil {
		return nil, 0, err
	}
	if after == 0 {
		hub, err := client.ProjectFederation(ctx, creds.HubProjectID)
		if err != nil {
			return nil, 0, err
		}
		if hub.ProjectUID != b.HubProjectUID {
			return nil, 0, fmt.Errorf("hub project UID mismatch: binding has %s, hub reports %s; leave, then join under a new local project name without --hub-project-uid", b.HubProjectUID, hub.ProjectUID)
		}
	}
	limit := r.historyPageSize
	if limit == 0 {
		limit = federationPollLimit
	}
	body, _, err := client.pollProjectEvents(ctx, creds.HubProjectID, "", after, limit, 0, true)
	if err != nil {
		return nil, 0, err
	}
	if body.ResetRequired {
		return nil, 0, errors.New("upgrade the hub to backfill history across a purge")
	}
	next := min(body.NextAfterID, b.ReplayHorizonEventID-1)
	if next <= after {
		return nil, 0, errors.New("history cursor did not advance")
	}
	var page []db.HistoryEvent
	for _, ev := range body.Events {
		if ev.EventID >= b.ReplayHorizonEventID || ev.ProjectUID != b.HubProjectUID {
			continue
		}
		remote := remoteEventFromEnvelope(ev)
		if _, _, err := db.ValidateRemoteEventContentHash(remote); err != nil {
			return nil, 0, err
		}
		page = append(page, db.HistoryEvent{ID: ev.EventID, RemoteEvent: remote})
	}
	return page, next, nil
}
