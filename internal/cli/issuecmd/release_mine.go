package issuecmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/teammate/selection"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type releaseResult struct {
	Ref     string `json:"ref"`
	UID     string `json:"uid"`
	Result  string `json:"result"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

func releaseMine(cmd *cobra.Command) error {
	session, err := claimSession(true)
	if err != nil {
		return err
	}
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return err
	}
	ctx, baseURL, err := cli.EnsureDaemonContext(cmd.Context())
	if err != nil {
		return err
	}
	client, err := claimClient(ctx, baseURL, true, cli.APIVersionListMine, "unassign --mine")
	if err != nil {
		return err
	}
	pid, project, err := cli.ResolveProjectIDAndName(ctx, baseURL, start)
	if err != nil {
		return err
	}
	ctx = selection.WithTranscriptProject(ctx, project)
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	response, callErr := apiClient.ListIssuesWithResponse(ctx, &generated.ListIssuesRequestOptions{
		Header:     &generated.ListIssuesHeaders{XKataClaimSession: session},
		PathParams: &generated.ListIssuesPath{ProjectID: pid},
		Query:      &generated.ListIssuesQuery{Owner: &actor, Compact: new(true)},
	})
	if response == nil {
		return cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return err
	}
	if response.JSON200 == nil {
		return fmt.Errorf("could not list all session claims; no claims released")
	}

	// The list is a snapshot (possibly a stale spoke copy). The guarded
	// release, not the list, decides whether we still hold each claim.
	results := make([]releaseResult, 0, len(response.JSON200.Issues))
	body := generated.ClaimIssueBody{Actor: &actor, Release: new(true)}
	var failure *cli.Error
	skipped := false
	for _, issue := range response.JSON200.Issues {
		row := releaseResult{Ref: issue.QualifiedID, UID: issue.UID, Result: "released"}
		if _, err := sendClaim(ctx, apiClient, pid, issue.UID, session, body); err != nil {
			problem := cli.ErrorFor(err, true)
			row.Code = problem.Code
			if row.Code == "claim_not_held" {
				row.Result, row.Message = "skipped", "this session no longer holds it"
				skipped = true
			} else {
				row.Result, row.Message = "unconfirmed", problem.Message
				if failure == nil {
					failure = problem
				}
			}
		}
		results = append(results, row)
	}
	if err := printReleases(cmd, project, results, failure == nil && !skipped); err != nil {
		return err
	}
	if failure != nil {
		return &cli.Error{
			Kind: failure.Kind, Code: failure.Code, ExitCode: failure.ExitCode,
			Message: "some releases could not be confirmed",
			Hint:    failure.Hint,
		}
	}
	if skipped {
		return &cli.Error{Kind: cli.KindConflict, ExitCode: cli.ExitConflict, Message: "some claims are no longer held by this session"}
	}
	return nil
}

func printReleases(cmd *cobra.Command, project string, results []releaseResult, ok bool) error {
	w := cmd.OutOrStdout()
	switch cli.CurrentOutputMode() {
	case cli.OutputJSON:
		return cli.EmitJSON(w, struct {
			Results []releaseResult `json:"results"`
		}{results})
	case cli.OutputAgent:
		if ok {
			if err := cli.WriteAgentOKLine(w, "unassign", cli.AgentRowField("released", fmt.Sprint(len(results)))); err != nil {
				return err
			}
		}
		for _, r := range results {
			if err := cli.WriteAgentKVRow(w,
				cli.AgentRowField("issue", r.Ref), cli.AgentRowField("result", r.Result),
				cli.AgentOptionalRowField("code", &r.Code), cli.AgentOptionalRowField("message", &r.Message)); err != nil {
				return err
			}
		}
		return nil
	}
	if len(results) == 0 && !cli.Flags.Quiet {
		_, err := fmt.Fprintf(w, "no session-bound claims found in %s\n", project)
		return err
	}
	for _, r := range results {
		message := r.Result + ": " + r.Message
		if r.Result == "released" {
			if cli.Flags.Quiet {
				continue
			}
			message = "unassigned"
		}
		if _, err := fmt.Fprintln(w, r.Ref, message); err != nil {
			return err
		}
	}
	return nil
}
