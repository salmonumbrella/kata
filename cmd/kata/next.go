package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

func newNextCmd() *cobra.Command {
	var (
		all      bool
		unowned  bool
		owner    string
		labels   []string
		noLabels []string
		full     bool
	)
	cmd := &cobra.Command{
		Use:   "next",
		Short: "show the highest-priority ready issue",
		Long: `Print the single highest-priority issue from kata ready, with the same
filters. An empty queue succeeds (exit 0): --agent prints "OK next found=false",
--json returns a null issue. Claim the selected issue next.`,
		Example: `  kata next --unowned --agent
  kata next --label bug --full --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options := readyOptions{
				Limit: 1, PriorityFirst: true, AllowUnboundedPriorityFallback: true,
				All: all, Unowned: unowned, Owner: owner,
				Labels: labels, NoLabels: noLabels,
			}
			err := runNext(cmd, options, full)
			if errors.Is(err, errNextIssueChanged) {
				// Reselect once with the same filters before reporting a conflict.
				err = runNext(cmd, options, full)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "select a ready issue across all non-archived projects")
	cmd.Flags().BoolVar(&unowned, "unowned", false, "only issues with no owner")
	cmd.Flags().StringVar(&owner, "owner", "", "only issues owned by this actor")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "only issues with this label (repeatable, AND logic)")
	cmd.Flags().StringSliceVar(&noLabels, "no-label", nil, "exclude issues with this label (repeatable)")
	cmd.Flags().BoolVar(&full, "full", false, "show full issue details")
	return cmd
}

var errNextIssueChanged = &cliError{
	Message:  "selected issue changed while loading details, retry kata next --full",
	Kind:     kindConflict,
	ExitCode: ExitConflict,
}

func runNext(cmd *cobra.Command, options readyOptions, full bool) error {
	result, err := options.fetch(cmd)
	if err != nil {
		return err
	}

	selected, found := selectNextReadyIssue(result.Issues)
	mode := currentOutputMode()
	if !found {
		switch mode {
		case outputJSON:
			return emitJSON(cmd.OutOrStdout(), struct {
				Issue jsontext.Value `json:"issue"`
			}{Issue: jsontext.Value("null")})
		case outputAgent:
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "OK next found=false")
			return err
		default:
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "No ready issues.")
			return err
		}
	}

	issueRef := selected.ShortID
	if options.All {
		issueRef = selected.ProjectName + "#" + selected.ShortID
	}
	if full {
		return runShow(cmd, issueRef, "next", showRunOptions{ReadyIssue: &selected})
	}
	switch mode {
	case outputJSON:
		return emitJSON(cmd.OutOrStdout(), struct {
			Issue jsontext.Value `json:"issue"`
		}{Issue: selected.Raw})
	case outputAgent:
		return writeNextAgent(cmd.OutOrStdout(), issueRef, selected)
	default:
		owner := "-"
		if selected.Owner != nil {
			owner = *selected.Owner
		}
		return newRowRenderer(cmd.OutOrStdout()).renderRows(cmd.OutOrStdout(), []issueRow{{
			ID: issueRef, Title: selected.Title, Owner: owner,
			Priority: selected.Priority, Status: "open",
		}})
	}
}

// Preserve all other show fields, including those unknown to this CLI.
func withoutStoredAssignment(body []byte) ([]byte, error) {
	detail := make(map[string]jsontext.Value)
	var issue map[string]jsontext.Value
	if err := json.Unmarshal(body, &detail); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(detail["issue"], &issue); err != nil {
		return nil, err
	}
	if issue["owner"] == nil && issue["assignment_expires_on"] == nil {
		return body, nil
	}
	delete(issue, "owner")
	delete(issue, "assignment_expires_on")
	updated, err := json.Marshal(issue, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	detail["issue"] = updated
	return json.Marshal(detail, json.Deterministic(true))
}

func writeNextAgent(w io.Writer, issueRef string, issue readyIssueForCLI) error {
	if _, err := fmt.Fprintf(w, "OK next issue=%s", agentValue(issueRef)); err != nil {
		return err
	}
	if issue.Priority != nil {
		if _, err := fmt.Fprintf(w, " priority=%d", *issue.Priority); err != nil {
			return err
		}
	}
	if issue.Owner != nil && *issue.Owner != "" {
		if _, err := fmt.Fprintf(w, " owner=%s", agentValue(*issue.Owner)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, " title=%s\n", agentValue(issue.Title))
	return err
}
