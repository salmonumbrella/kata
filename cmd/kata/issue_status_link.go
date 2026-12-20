package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newIssueSyncLinkCmd(provider string) *cobra.Command {
	return newIssueSyncStatusLinkCmd(provider, false)
}

func newIssueSyncUnlinkCmd(provider string) *cobra.Command {
	return newIssueSyncStatusLinkCmd(provider, true)
}

func newIssueSyncStatusLinkCmd(provider string, unlink bool) *cobra.Command {
	var source issueSyncSource
	action, use, short, argc := "link", "link <issue-ref> <remote-id>", "link an existing issue to a remote status object", 2
	if unlink {
		action, use, short, argc = "unlink", "unlink <issue-ref>", "remove an existing issue status link", 1
	}
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(argc), RunE: func(cmd *cobra.Command, args []string) error {
		ctx, baseURL, projectID, ref, err := resolveIssueRefForCommand(cmd, args[0])
		if err != nil {
			return err
		}
		hc, err := longRunningClientFor(ctx, baseURL)
		if err != nil {
			return err
		}
		actor, _ := resolveActor(ctx, flags.As, nil)
		if err := source.check(cmd, daemonAPI{ctx: ctx, baseURL: baseURL, client: hc}); err != nil {
			return err
		}
		if err := requireDaemonAPIVersion(ctx, hc, baseURL, apiVersionIssueStatusLinks, action); err != nil {
			return err
		}
		client, err := kataclient.NewWithHTTPClient(baseURL, hc)
		if err != nil {
			return err
		}
		var body []byte
		var status int
		if unlink {
			response, callErr := client.UnlinkIssueStatusWithResponse(ctx, &generated.UnlinkIssueStatusRequestOptions{PathParams: &generated.UnlinkIssueStatusPath{ProjectID: projectID, Provider: provider, Ref: ref.RefForAPI}, Query: unlinkQuery(&source), Body: &generated.UnlinkIssueStatusBody{Actor: &actor}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			body, status = response.Body, response.StatusCode
			err = callErr
		} else {
			response, callErr := client.LinkIssueStatusWithResponse(ctx, &generated.LinkIssueStatusRequestOptions{PathParams: &generated.LinkIssueStatusPath{ProjectID: projectID, Provider: provider, Ref: ref.RefForAPI}, Query: linkQuery(&source), Body: &generated.LinkIssueStatusBody{Actor: &actor, RemoteID: args[1]}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			body, status = response.Body, response.StatusCode
			err = callErr
		}
		if err := externalCLIResponseError(status, body, err); err != nil {
			return err
		}
		if currentOutputMode() == outputJSON {
			return emitJSON(cmd.OutOrStdout(), jsontext.Value(body))
		}
		if unlink {
			if currentOutputMode() == outputAgent {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK %s-sync action=unlink\n", provider)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s status link removed\n", issueSyncLabel(provider))
			return err
		}
		var result generated.LinkIssueStatusResponseBody
		if err := json.Unmarshal(body, &result); err != nil {
			return err
		}
		if currentOutputMode() == outputAgent {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK %s-sync action=link external_id=%s status=%s source=%s\n", provider, agentValue(result.Mapping.ExternalID), agentValue(result.Mapping.Status), agentValue(result.Mapping.Source))
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s status link: %s (%s)\n", issueSyncLabel(provider), textsafe.Line(result.Mapping.ExternalID), textsafe.Line(result.Mapping.Status))
		return err
	}}
	source.register(cmd, false)
	return cmd
}

func linkQuery(s *issueSyncSource) *generated.LinkIssueStatusQuery {
	if s.key == "" {
		return nil
	}
	return &generated.LinkIssueStatusQuery{SourceKey: s.selector()}
}
func unlinkQuery(s *issueSyncSource) *generated.UnlinkIssueStatusQuery {
	if s.key == "" {
		return nil
	}
	return &generated.UnlinkIssueStatusQuery{SourceKey: s.selector()}
}
