package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func federationVerifyCmd() *cobra.Command {
	var group, repair bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "compare federation rows with a replay of retained events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			a, err := dialDaemon(ctx)
			if err != nil {
				return err
			}
			project, err := verificationProject(a)
			if err != nil {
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
			resp, callErr := apiClient.VerifyProjectFederationWithResponse(a.ctx, &generated.VerifyProjectFederationRequestOptions{
				PathParams: &generated.VerifyProjectFederationPath{ProjectID: project.ID},
				Body:       &generated.VerifyProjectFederationBody{Group: &group, Repair: &repair},
			})
			if resp == nil {
				return externalCLITransportError(resp, callErr)
			}
			if err := externalCLIResponseError(resp.StatusCode, resp.Body, callErr); err != nil {
				return err
			}
			raw, emitted, err := emitPassthrough(cmd, resp.Body)
			if err != nil || emitted {
				return err
			}
			var report db.FederationVerification
			if err := json.Unmarshal(raw, &report); err != nil {
				return err
			}
			projects := textsafe.Line(strings.Join(report.Projects, ", "))
			drift := textsafe.Line(strings.Join(report.Drift, ", "))
			if currentOutputMode() == outputAgent {
				return writeAgentKVRow(cmd.OutOrStdout(),
					agentRowField("projects", projects), agentRowField("drift", drift),
					agentRowField("repaired", strconv.FormatBool(report.Repaired)))
			}
			if len(report.Drift) == 0 {
				drift = "none"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Projects: %s\nDrift: %s\nRepaired: %t\n", projects, drift, report.Repaired)
			return err
		},
	}
	cmd.Flags().BoolVar(&group, "group", false, "include the project's federation group")
	cmd.Flags().BoolVar(&repair, "repair", false, "rebuild divergent rows from retained events")
	return cmd
}

// verificationProject preserves alias precedence without attaching a new
// alias on first use or rewriting a renamed workspace's .kata.toml.
func verificationProject(a daemonAPI) (projectRef, error) {
	if name := strings.TrimSpace(flags.Project); name != "" {
		return readFederationProjectByName(a, name)
	}
	start, err := resolveStartPath(flags.Workspace)
	if err != nil {
		return projectRef{}, err
	}
	body, _, err := buildResolveRequest(a.ctx, start)
	if err != nil {
		return projectRef{}, err
	}
	alias, _ := body["alias"].(map[string]any)
	identity, _ := alias["identity"].(string)
	if identity != "" {
		projects, err := loadProjectRefs(a)
		if err != nil {
			return projectRef{}, err
		}
		project, found, err := uniqueProjectMatch(identity, projects, projectAliasExact)
		if err != nil {
			if cliErr, ok := errors.AsType[*cliError](err); ok {
				cliErr.Hint = "pass --project <name>"
			}
			return projectRef{}, err
		}
		if found {
			return project, nil
		}
	}
	// The active catalog omits archived aliases. A different project may
	// already have reused the name recorded in this workspace.
	return projectRef{}, &cliError{
		Message: "workspace alias does not identify an active project", Hint: "pass --project <name>",
		Kind: kindNotFound, Code: "project_not_initialized", ExitCode: ExitNotFound,
	}
}
