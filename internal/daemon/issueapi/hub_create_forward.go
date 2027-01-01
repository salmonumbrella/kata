package issueapi

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/tokenactor"
	"go.kenn.io/kata/internal/uid"
)

const hubRetryHint = "Check the root. Explicitly retry only the identical request with the same key within the original seven-day window."

func notSent() error {
	return keyedRefusal(errUnproven)
}

func keyedRefusal(cause error) error {
	reason := "ineligible"
	hint := "Check direct-spoke eligibility, project access and the root enrollment grant. Waiting alone may not make this project eligible."
	switch {
	case errors.Is(cause, errKeyedHistory):
		reason = "history"
		hint = "Local-origin events, resets, snapshots and move or purge history can permanently exclude this replica. A successful sync does not erase that history."
	case errors.Is(cause, errKeyedUnsettled):
		reason = "unsettled"
		hint = "Check independently authorized normal sync and its completion records before retrying."
	}
	return api.NewError(409, "hub_create_not_sent", "No root create was sent. Direct-spoke admission could not be proven.", hint, map[string]any{"sent": false, "pending": false, "reason": reason})
}

func unknownCreate() error {
	return api.NewError(502, "create_outcome_unknown", "The root create may have committed.", hubRetryHint, map[string]any{"sent": true, "pending": true})
}

func pinnedKeyedTarget(b db.FederationBinding, c config.FederationCredential) (string, bool) {
	if !b.IsDirectSpoke() || !b.Enabled || !b.PushEnabled || b.HubProjectID <= 0 || !uid.Valid(b.HubProjectUID) || tokenactor.Validate(b.Actor) != nil || c.Actor != b.Actor || c.HubProjectID != b.HubProjectID || c.AllowInsecure != b.AllowInsecure || strings.TrimSpace(c.Token) == "" || c.Provider != nil || c.LeavePending || c.NativeLeave != nil || c.RelayEnrollmentPending || c.PendingEnrollmentID != 0 {
		return "", false
	}
	caps, err := db.CanonicalFederationCapabilities(c.Capabilities)
	if err != nil || !slices.Contains(strings.Split(caps, ","), "push") || !slices.Contains(strings.Split(caps, ","), "pull") {
		return "", false
	}
	base, err := httpurl.CanonicalHTTPBaseURL(b.HubURL)
	original, otherErr := httpurl.CanonicalHTTPBaseURL(c.HubURL)
	if err != nil || otherErr != nil || base != original {
		return "", false
	}
	u, err := url.Parse(base)
	if err != nil || !signingpolicy.Unambiguous(u) {
		return "", false
	}
	if c.Signing != nil && c.Signing.HubURL != "" {
		pinned, err := httpurl.CanonicalHTTPBaseURL(c.Signing.HubURL)
		if err != nil || pinned != base {
			return "", false
		}
	}
	return base, true
}

func sameKeyedBinding(a, b db.FederationBinding) bool {
	return b.IsDirectSpoke() && b.Enabled && b.PushEnabled && a.ProjectID == b.ProjectID && a.HubURL == b.HubURL && a.HubProjectID == b.HubProjectID && a.HubProjectUID == b.HubProjectUID && a.Actor == b.Actor && a.AllowInsecure == b.AllowInsecure && a.ReplayHorizonEventID == b.ReplayHorizonEventID && a.CreatedAt.Equal(b.CreatedAt)
}

func forwardHubCreate(ctx context.Context, cfg httpd.Config, in *api.CreateIssueViaHubRequest) (*api.MutationResponse, error) {
	if err := validateKeyedIssue(in.Body.Issue); err != nil {
		return nil, err
	}
	actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
	if err != nil {
		return nil, err
	}
	handle, _ := selection.FromRequest(ctx)
	if handle != "" || httpd.IssueScopeFromContext(ctx) != nil || httpd.InsecureReadonlyRequest(ctx) || httpd.UnauthenticatedPrivateNetworkRequest(ctx) || (in.Body.Actor != "" && in.Body.Actor != actor) || tokenactor.Validate(actor) != nil {
		return nil, notSent()
	}
	if _, authenticated := httpd.PrincipalFromContext(ctx); !authenticated && !httpd.ProjectOwnerAuthority(ctx) {
		return nil, notSent()
	}
	project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if cfg.KeyedCreateClient == nil || cfg.FederationCredentials == nil || (cfg.HostAccess != nil && !httpd.HostAccessGoverns(ctx)) || httpd.RequireHostAccessLease(ctx) != nil {
		return nil, notSent()
	}
	requestCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	receipt, binding, err := dispatchKeyedCreate(requestCtx, cfg, project, actor, in.Body.Issue)
	if err != nil {
		return nil, err
	}
	return waitForKeyedReceipt(ctx, cfg, binding, in.Body.Issue, receipt)
}

func dispatchKeyedCreate(ctx context.Context, cfg httpd.Config, project db.Project, actor string, d api.KeyedIssue) (api.FederatedCreateReceipt, db.FederationBinding, error) {
	var empty api.FederatedCreateReceipt
	var b db.FederationBinding
	release, err := federationcoord.TryBeginSync(ctx, federationcoord.Key(cfg.DB.InstanceUID(), project.ID), cfg.DB, project.ID)
	if err != nil {
		return empty, b, notSent()
	}
	defer release()
	b, err = cfg.DB.FederationBindingByProject(ctx, project.ID)
	if err != nil || b.ProjectID != project.ID || b.HubProjectUID != project.UID || b.Actor != actor || !uid.Valid(cfg.DB.InstanceUID()) {
		return empty, b, notSent()
	}
	since := time.Now().Add(-idempotencyWindow)
	prior, err := spokeProof(ctx, cfg.DB, b, d.Key, "", since)
	if err != nil {
		return empty, b, keyedRefusal(err)
	}
	c, found, err := cfg.FederationCredentials.FederationCredential(ctx, project.UID)
	if err != nil || !found {
		return empty, b, notSent()
	}
	base, ok := pinnedKeyedTarget(b, c)
	if !ok {
		return empty, b, notSent()
	}
	hc, err := cfg.KeyedCreateClient(ctx, c)
	if err != nil || hc == nil {
		return empty, b, notSent()
	}
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	prefix := fmt.Sprintf("%s/api/v1/projects/%d/federation/", base, b.HubProjectID)
	probe := prefix + "keyed-create"
	if prior != "" {
		if !uid.Valid(prior) {
			return empty, b, notSent()
		}
		probe += "?receipt=" + url.QueryEscape(prior)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe, nil)
	if err != nil {
		return empty, b, notSent()
	}
	status, raw, err := keyedExchange(&client, req)
	var a api.KeyedCreateAuthority
	if err != nil || status != 200 || json.Unmarshal(raw, &a) != nil || a.Version != 1 || a.ProjectID != b.HubProjectID || a.ProjectUID != project.UID || a.SpokeUID != cfg.DB.InstanceUID() || a.RootUID == a.SpokeUID || !uid.Valid(a.RootUID) || a.Actor != actor || a.EnrollmentID <= 0 || a.Horizon != b.ReplayHorizonEventID || a.PriorEventUID != prior {
		return empty, b, notSent()
	}
	if prior != "" {
		m, err := cfg.DB.LookupIdempotency(ctx, project.ID, d.Key, since)
		if err != nil || m == nil || m.Event.UID != prior || m.Event.ContentHash != a.PriorHash || m.Event.ProjectID != project.ID || !validCreateEvent(m.Event, a.Identity(), m.IssueUID) {
			return empty, b, notSent()
		}
		issue, err := cfg.DB.IssueByUID(ctx, m.IssueUID, db.IncludeDeletedYes)
		if err != nil || issue.ID != m.IssueID || issue.ProjectID != project.ID {
			return empty, b, notSent()
		}
	} else if a.PriorHash != "" {
		return empty, b, notSent()
	}
	payload, err := json.Marshal(api.FederatedCreateBody{Expected: a, Issue: d})
	if err != nil || len(payload) > 64<<10 {
		return empty, b, notSent()
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, prefix+"issues:create-keyed", bytes.NewReader(payload))
	if err != nil {
		return empty, b, notSent()
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	current, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	if err != nil || !sameKeyedBinding(b, current) {
		return empty, b, notSent()
	}
	fresh, found, err := cfg.FederationCredentials.FederationCredential(ctx, project.UID)
	if err != nil || !found || !reflect.DeepEqual(c, fresh) {
		return empty, b, notSent()
	}
	confirmed, err := spokeProof(ctx, cfg.DB, current, d.Key, a.RootUID, since)
	if err != nil {
		return empty, b, keyedRefusal(err)
	}
	if confirmed != prior || !keyedProjectCurrent(ctx, cfg.DB, project.ID, project.UID) || httpd.RequireHostAccessLease(ctx) != nil || ctx.Err() != nil {
		return empty, b, notSent()
	}
	// The only outbound mutation. No replayable body or idempotency header.
	status, raw, err = keyedExchange(&client, req)
	if err != nil {
		return empty, b, unknownCreate()
	}
	if status != 200 {
		var e api.ErrorEnvelope
		if json.Unmarshal(raw, &e) == nil && e.Status == status {
			if status == 409 && (e.Error.Code == "idempotency_mismatch" || e.Error.Code == "idempotency_deleted" || e.Error.Code == "duplicate_candidates") {
				return empty, b, api.NewError(409, e.Error.Code, "Root refused the keyed create.", "", nil)
			}
			if status == 403 && e.Error.Code == "hub_create_denied" {
				return empty, b, rootDenied()
			}
			if status == 400 && e.Error.Code == "validation" {
				return empty, b, api.NewError(400, "validation", "Root refused the issue fields.", "", nil)
			}
		}
		return empty, b, unknownCreate()
	}
	var receipt api.FederatedCreateReceipt
	if json.Unmarshal(raw, &receipt) != nil || receipt.Authority != a.Identity() || receipt.Reused == nil || !uid.Valid(receipt.IssueUID) || !uid.Valid(receipt.EventUID) || !db.ValidReplayContentHash(receipt.ContentHash) || !compatibleKeyedFingerprint(d, receipt.Fingerprint) || (prior != "" && (!*receipt.Reused || receipt.EventUID != prior || receipt.ContentHash != a.PriorHash)) {
		return empty, b, unknownCreate()
	}
	return receipt, b, nil
}

func keyedExchange(client *http.Client, req *http.Request) (int, []byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if err != nil || len(data) > 64<<10 {
		return 0, nil, errUnproven
	}
	return resp.StatusCode, data, nil
}

func waitForKeyedReceipt(ctx context.Context, cfg httpd.Config, b db.FederationBinding, d api.KeyedIssue, r api.FederatedCreateReceipt) (*api.MutationResponse, error) {
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if out := localKeyedReceipt(wait, cfg.DB, b, d, r); out != nil {
			return releaseKeyedReceipt(ctx, cfg, b, r, out)
		}
		select {
		case <-wait.Done():
			// The observation deadline has expired. Recheck on the original
			// request context without detaching from caller cancellation.
			return releaseKeyedReceipt(ctx, cfg, b, r, nil)
		case <-tick.C:
		}
	}
}

func localKeyedReceipt(ctx context.Context, store db.Storage, b db.FederationBinding, d api.KeyedIssue, r api.FederatedCreateReceipt) *api.MutationResponse {
	stored, issue, err := observeKeyedReceipt(ctx, store, b, d, r)
	if err != nil {
		return nil
	}
	if err := httpd.AuthorizeIssueScopedIssue(ctx, store, issue); err != nil {
		return nil
	}
	event, err := httpd.ScopedMutationEvent(ctx, store, &stored)
	if err != nil || event == nil {
		return nil
	}
	out := &api.MutationResponse{}
	out.Body.Issue, out.Body.Reused, out.Body.Changed = issue, *r.Reused, !*r.Reused
	if *r.Reused {
		out.Body.OriginalEvent = event
	} else {
		out.Body.Event = event
	}
	return out
}
