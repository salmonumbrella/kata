package issuecmd

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/uid"
)

// Only documented, internally consistent dispositions establish an outcome.
// In particular, a parseable 5xx can follow a committed write.
func knownHubCreateFailure(status int, e api.ErrorEnvelope) bool {
	if e.Status != status || e.Error.Message == "" {
		return false
	}
	data := e.Error.Data
	switch e.Error.Code {
	case "hub_create_not_sent":
		return status == http.StatusConflict && data["sent"] == false && data["pending"] == false
	case "hub_create_pending":
		issue, _ := data["issue_uid"].(string)
		event, _ := data["event_uid"].(string)
		project, _ := data["project_uid"].(string)
		_, hasReused := data["reused"].(bool)
		return status == http.StatusServiceUnavailable && data["sent"] == true && data["pending"] == true && hasReused && uid.Valid(issue) && uid.Valid(event) && uid.Valid(project)
	case "idempotency_mismatch", "idempotency_deleted", "duplicate_candidates":
		return status == http.StatusConflict
	case "hub_create_denied":
		return status == http.StatusForbidden
	case "validation":
		return status == http.StatusBadRequest
	default:
		return false
	}
}

// Keep this request single-use. ProjectMutation.Send can offer initialization
// and repeat a mutation, and BusyTransport can replay a rewindable body.
func sendHubCreate(cmd *cobra.Command, a cli.DaemonAPI, start string, body api.ViaHubBody) error {
	projectID, name, err := cli.ResolveProjectIDAndNameWithClient(a, start)
	if err != nil {
		return err
	}
	if projectID <= 0 || name == "" {
		return cli.ExternalCLIValidation("--via-hub requires an existing project")
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("%s/api/v1/projects/%d/issues:via-hub", a.BaseURL, projectID)
	req, err := http.NewRequestWithContext(a.Ctx, http.MethodPost, path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	client := *a.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	unknown := func() error {
		return &cli.Error{Code: "create_outcome_unknown", Kind: cli.KindInternal, ExitCode: cli.ExitInternal, Message: "Create outcome unknown. Check the root and explicitly retry only the identical --via-hub request with the same key within the original seven-day window."}
	}
	resp, err := client.Do(req)
	if err != nil {
		return unknown()
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return unknown()
	}
	if resp.StatusCode != http.StatusOK {
		var e api.ErrorEnvelope
		if json.Unmarshal(raw, &e) == nil && knownHubCreateFailure(resp.StatusCode, e) {
			return cli.ExternalCLIResponseError(resp.StatusCode, raw, nil)
		}
		return unknown()
	}
	var out api.MutationResponse
	if json.Unmarshal(raw, &out.Body) != nil || !uid.Valid(out.Body.Issue.UID) || out.Body.Issue.ProjectID != projectID || out.Body.Changed == out.Body.Reused {
		return unknown()
	}
	e := out.Body.Event
	if out.Body.Reused {
		e = out.Body.OriginalEvent
	}
	if e == nil || e.Type != "issue.created" || e.IssueUID == nil || *e.IssueUID != out.Body.Issue.UID || e.ProjectID != projectID {
		return unknown()
	}
	return cli.PrintHubCreate(cmd, raw, name)
}
