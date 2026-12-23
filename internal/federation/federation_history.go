package federation

import (
	"context"
	"errors"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// Each pass does at most one page per active spoke, independently of live sync.
func (r *Runner) backfillHistory(ctx context.Context, credentials config.FederationCredentialStore, validate func(context.Context) error) error {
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
	for _, b := range bindings {
		if !b.Enabled || !b.IsDirectSpoke() || b.ReplayHorizonEventID <= 1 {
			continue
		}
		h, err := r.DB.FederationHistory(ctx, b.ProjectID)
		if err != nil {
			failures = append(failures, err)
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
			failures = append(failures, err)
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
			failures = append(failures, err, r.DB.SaveFederationHistory(ctx, b, h.AfterID, h.AfterID, nil, err.Error()))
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
	url := creds.HubURL
	if url == "" {
		url = b.HubURL
	}
	id := creds.HubProjectID
	if id == 0 {
		id = b.HubProjectID
	}
	client, err := NewClient(ctx, url, creds.Token, clientOptsForCredential(r.clientOpts(), creds))
	if err != nil {
		return nil, 0, err
	}
	body, _, err := client.pollProjectEvents(ctx, id, "", after, federationPollLimit, 0, true)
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
