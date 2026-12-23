package main

import (
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/db"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func federationVerifyCmd() *cobra.Command {
	var repair bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "check a federated project's stored data against its event log",
		Long: "Check whether the issues, comments, labels, links, and project metadata this daemon stores for a " +
			"federated project still match its event log, the record of every change. Prints what differs and " +
			"changes no project data unless you pass --repair. The check can also find differences in other federated " +
			"projects on this daemon; those lines name the project. Requires daemon-owner authority.",
		Example: "  kata federation verify --project example-project\n" +
			"  kata federation verify --project example-project --repair",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := dialDaemon(ctx)
			if err != nil {
				return err
			}
			p, err := resolveFederationProject(cmd, a, args, false, "")
			if err != nil {
				return err
			}
			if err := requireDaemonAPIVersion(ctx, a.client, a.baseURL, apiVersionFederationVerify, "federation verify"); err != nil {
				return err
			}
			client, err := longRunningClientForResolved(ctx, a.resolved)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, client)
			if err != nil {
				return err
			}
			resp, callErr := apiClient.VerifyFederatedProjectWithResponse(ctx, &generated.VerifyFederatedProjectRequestOptions{
				PathParams: &generated.VerifyFederatedProjectPath{ProjectID: p.ID},
				Body:       &generated.VerifyFederatedProjectBody{Repair: &repair},
			})
			if err := externalCLITransportError(resp, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
				return err
			}
			bs, emitted, err := emitPassthrough(cmd, resp.Body)
			if err != nil || emitted {
				return err
			}
			var result db.FederationVerification
			if err := json.Unmarshal(bs, &result); err != nil {
				return err
			}
			return printFederationVerification(cmd, p.Name, result)
		},
	}
	cmd.Flags().BoolVar(&repair, "repair", false, "correct the stored data from the event log, in every project reported")
	return cmd
}

func printFederationVerification(cmd *cobra.Command, project string, result db.FederationVerification) error {
	w := cmd.OutOrStdout()
	if currentOutputMode() == outputAgent {
		if err := writeAgentOKLine(w, "federation-verify", agentRowField("drift", strconv.Itoa(len(result.Drift))), agentRowField("repaired", strconv.FormatBool(result.Repaired))); err != nil {
			return err
		}
		for _, d := range result.Drift {
			if err := writeAgentKVRow(w, agentRowField("project", d.Project), agentRowField("kind", d.Kind)); err != nil {
				return err
			}
		}
		return nil
	}
	if flags.Quiet {
		return nil
	}
	if len(result.Drift) == 0 {
		_, err := fmt.Fprintln(w, "No differences")
		return err
	}
	names := []string{project}
	kinds := map[string][]string{}
	for _, d := range result.Drift {
		if d.Project != project && len(kinds[d.Project]) == 0 {
			names = append(names, d.Project)
		}
		kinds[d.Project] = append(kinds[d.Project], d.Kind)
	}
	for _, name := range names {
		if len(kinds[name]) == 0 {
			continue
		}
		prefix := "Differs"
		if name != project {
			prefix += " in " + name
		}
		if _, err := fmt.Fprintf(w, "%s: %s\n", prefix, strings.Join(kinds[name], ", ")); err != nil {
			return err
		}
	}
	if result.Repaired {
		_, err := fmt.Fprintln(w, "Repaired")
		return err
	}
	return nil
}
