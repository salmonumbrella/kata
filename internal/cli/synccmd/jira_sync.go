package synccmd

import (
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newJiraSyncCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "jira", Short: "mirror Jira issues into this project"}
	cmd.AddCommand(newJiraSyncEnableCmd(), newIssueSyncDisableCmd("jira"), newIssueSyncStatusCmd("jira"), newIssueSyncOnceCmd("jira"), newIssuePublishCmd("jira"))
	return cmd
}

func newJiraSyncEnableCmd() *cobra.Command {
	var prefix bool
	var project, closed, open, kind, resolution, since, interval, statusSync string
	cmd := &cobra.Command{Use: "enable", Short: "enable daemon-side Jira sync", Args: cobra.NoArgs}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		config := map[string]any{}
		if cmd.Flags().Changed("jira-project") {
			if strings.TrimSpace(project) == "" {
				return &cli.Error{Message: "Jira project must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			config["project"] = strings.TrimSpace(project)
		}
		for flag, value := range map[string]string{"resolution": resolution, "closed-status": closed, "open-status": open, "issue-type": kind, "since": since} {
			if cmd.Flags().Changed(flag) {
				config[strings.ReplaceAll(flag, "-", "_")] = value
			}
		}
		if cmd.Flags().Changed("title-prefix") {
			config["title_prefix"] = prefix
		}
		body := &generated.EnableIssueSyncBody{Config: config}
		if cmd.Flags().Changed("status-sync") {
			var err error
			body.StatusSync, err = issueStatusSyncMode(statusSync)
			if err != nil {
				return err
			}
		}
		if cmd.Flags().Changed("interval") {
			value, err := issueSyncIntervalFlag("jira", interval)
			if err != nil {
				return err
			}
			body.Interval = &value
		}
		a, projectID, err := githubSyncProjectAPI(cmd, true)
		if err != nil {
			return err
		}
		if body.StatusSync != nil || cmd.Flags().Changed("closed-status") || cmd.Flags().Changed("open-status") || cmd.Flags().Changed("resolution") {
			if err := requireIssueStatusSync(a); err != nil {
				return err
			}
		}
		a.Client, err = cli.LongRunningClientForResolved(cmd.Context(), a.Resolved)
		if err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		response, callErr := client.EnableIssueSyncWithResponse(a.Ctx, &generated.EnableIssueSyncRequestOptions{PathParams: &generated.EnableIssueSyncPath{ProjectID: projectID, Provider: "jira"}, Body: body})
		if err := cli.ExternalCLITransportError(response, callErr); err != nil {
			return err
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		return issueSyncPrintBinding(cmd.OutOrStdout(), response.Body, "jira", "enabled")
	}
	cmd.Flags().StringVar(&resolution, "resolution", "", "Jira resolution ID or exact name for all close reasons when offered (empty clears the override)")
	cmd.Flags().StringVar(&closed, "closed-status", "", "closed Jira status ID or exact name (empty clears the override)")
	cmd.Flags().StringVar(&open, "open-status", "", "open Jira status ID or exact name (empty clears the override)")
	cmd.Flags().StringVar(&kind, "issue-type", "", "Jira issue type ID or exact name for publishing (default Task)")
	cmd.Flags().StringVar(&since, "since", "", "updated since UTC date or whole-second RFC3339, empty clears")
	cmd.Flags().BoolVar(&prefix, "title-prefix", true, "prefix titles with [Jira KEY], false adds the jira label instead")
	cmd.Flags().StringVar(&project, "jira-project", "", "Jira project key or ID (required initially)")
	cmd.Flags().StringVar(&interval, "interval", "", "poll duration or seconds")
	cmd.Flags().StringVar(&statusSync, "status-sync", "", "status direction (one-way or two-way)")
	return cmd
}
