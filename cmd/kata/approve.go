package main

import (
	"fmt"

	"github.com/spf13/cobra"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newApproveCmd() *cobra.Command {
	var message string
	cmd := &cobra.Command{Use: "approve <issue-ref>", Short: "approve the current issue text", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx, baseURL, pid, issue, err := resolveIssueRefForCommand(cmd, args[0])
		if err != nil {
			return err
		}
		actor, _ := resolveActor(ctx, flags.As, nil)
		client, err := httpClientFor(ctx, baseURL)
		if err != nil {
			return err
		}
		apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
		if err != nil {
			return err
		}
		showResp, showErr := apiClient.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{
			PathParams: &generated.ShowIssuePath{ProjectID: pid, Ref: issue.RefForAPI},
		})
		if err := externalCLITransportError(showResp, showErr); err != nil {
			return err
		}
		if err := externalCLIResponseError(showResp.StatusCode, showResp.Body, showErr); err != nil {
			return err
		}
		body := &generated.ApproveIssueBody{Actor: &actor}
		if message != "" {
			body.Message = &message
		}
		ifMatch := fmt.Sprintf(`"rev-%d"`, showResp.JSON200.Issue.Revision)
		resp, callErr := apiClient.ApproveIssueWithResponse(ctx, &generated.ApproveIssueRequestOptions{
			PathParams: &generated.ApproveIssuePath{ProjectID: pid, Ref: issue.RefForAPI},
			Body:       body,
			Header:     &generated.ApproveIssueHeaders{IfMatch: &ifMatch},
		})
		if err := externalCLITransportError(resp, callErr); err != nil {
			return err
		}
		if err := externalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
			return err
		}
		if currentOutputMode() == outputJSON {
			return emitJSON(cmd.OutOrStdout(), resp.Body)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "approved %s at revision %d by %s\n", issue.ShortID, resp.JSON200.Issue.Revision, actor)
		return err
	}}
	cmd.Flags().StringVar(&message, "message", "", "optional approval note")
	return cmd
}
