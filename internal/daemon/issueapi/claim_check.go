package issueapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// requireHeldClaim preflights dry runs too. The store repeats the local check
// with the issue locked, since a claim may expire or change hands meanwhile.
func requireHeldClaim(ctx context.Context, cfg httpd.Config, issue db.Issue, actor, session string, required bool) (db.HeldClaim, error) {
	if !required {
		return db.HeldClaim{}, nil
	}
	if session == "" {
		return db.HeldClaim{}, api.NewError(400, "validation", "require_claim needs the "+api.ClaimSessionHeader+" header", "", nil)
	}
	claim := db.HeldClaim{Session: strings.ToLower(session), Owner: strings.TrimSpace(actor)}
	in := &api.ClaimRequest{Session: claim.Session, Body: api.ClaimRequestBody{Check: true}}
	reply, _, err := forwardTimedAssignmentClaim(ctx, cfg, in, issue, claim.Owner, httpd.ClaimPrincipal{})
	if err != nil {
		return db.HeldClaim{}, claimCheckError(err)
	}
	if reply != nil {
		// The hub chose and verified the owner.
		claim.Owner = ""
		claim.HubExpiresOn = reply.Body.Issue.AssignmentExpiresOn
		if claim.HubExpiresOn == nil || !claim.HubExpiresOn.After(db.ClaimNow(time.Time{})) {
			return db.HeldClaim{}, claimNotHeldError()
		}
	}
	_, err = readHeldClaim(ctx, cfg.DB, issue, claim)
	return claim, err
}

func readHeldClaim(ctx context.Context, store db.Storage, issue db.Issue, claim db.HeldClaim) (db.Issue, error) {
	rows, err := store.ListIssues(ctx, db.ListIssuesParams{
		ProjectID: issue.ProjectID, AllowedIssueIDs: []int64{issue.ID}, Status: "open",
		Owner: claim.Owner, ClaimSession: claim.Session, Limit: 1,
	})
	if err != nil {
		return db.Issue{}, httpd.InternalAPIError(err)
	}
	if len(rows) == 0 {
		return db.Issue{}, claimNotHeldError()
	}
	return rows[0], nil
}

func claimCheckError(err error) error {
	message, hint := err.Error(), "retry when the hub is available"
	if e, ok := errors.AsType[*api.APIError](err); ok {
		if e.Status > 0 && e.Status < 500 {
			return err
		}
		message = strings.TrimSuffix(e.Message, "; result is pending")
		if e.Hint != "" {
			hint = e.Hint
		}
	}
	return api.NewError(503, "federation_offline", "could not confirm the claim with the hub; nothing was written: "+message, hint, nil)
}
