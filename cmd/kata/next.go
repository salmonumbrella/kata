package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kata/pkg/client/generated"
)

// StringSlice drops empty arguments. Remember them so --claim can reject
// a missing filter even when another occurrence supplied a label.
type nextLabelValue struct {
	pflag.Value
	sawEmpty bool
}

func (v *nextLabelValue) wrap(flag *pflag.Flag) {
	v.Value = flag.Value
	flag.Value = v
}

func (v *nextLabelValue) Set(s string) error {
	if s == "" {
		v.sawEmpty = true
	}
	return v.Value.Set(s)
}

func newNextCmd() *cobra.Command {
	var labelFlag, noLabelFlag nextLabelValue
	var (
		all      bool
		unowned  bool
		owner    string
		labels   []string
		noLabels []string
		full     bool
		claim    bool
		ttl      time.Duration
		key      string
	)
	cmd := &cobra.Command{
		Use:   "next",
		Short: "show or claim the highest-priority ready issue",
		Long: `Print the single highest-priority issue from kata ready, with the same
filters. An empty queue succeeds (exit 0): --agent prints "OK next found=false",
--json returns a null issue. Use --claim with --ttl to atomically take one
unowned issue in a non-federated project with unrestricted access.
A retry with the same key returns the current issue or original empty result.`,
		Example: `  kata next --unowned --agent
  kata next --label bug --full --json
  kata next --claim --ttl 2h --label queue --idempotency-key run-1 --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options := readyOptions{
				Limit: 1, PriorityFirst: true,
				All: all, Unowned: unowned, Owner: owner,
				Labels: labels, NoLabels: noLabels,
			}
			if claim {
				if all || full || cmd.Flags().Changed("owner") {
					return externalCLIValidation("--claim cannot be combined with --all, --owner or --full")
				}
				seconds, err := assignmentTTLSeconds(cmd, ttl)
				if err != nil {
					return externalCLIValidation(err.Error())
				}
				if seconds == nil {
					return externalCLIValidation("--claim requires --ttl")
				}
				if cmd.Flags().Changed("idempotency-key") && strings.TrimSpace(key) == "" {
					return externalCLIValidation("--idempotency-key must not be blank")
				}
				if strings.ContainsFunc(key, unicode.IsControl) {
					return externalCLIValidation("--idempotency-key must not contain control characters")
				}
				if labelFlag.sawEmpty {
					return externalCLIValidation("--label requires a non-empty value")
				}
				if noLabelFlag.sawEmpty {
					return externalCLIValidation("--no-label requires a non-empty value")
				}
				return runNextClaim(cmd, options, *seconds, strings.TrimSpace(key))
			}
			if cmd.Flags().Changed("ttl") || cmd.Flags().Changed("idempotency-key") {
				return externalCLIValidation("--ttl and --idempotency-key require --claim")
			}
			result, err := options.fetch(cmd)
			if err != nil {
				return err
			}

			selected, found := selectNextReadyIssue(result.Issues)
			mode := currentOutputMode()
			if !found {
				if mode == outputJSON {
					return emitJSON(cmd.OutOrStdout(), struct {
						Issue jsontext.Value `json:"issue"`
					}{Issue: jsontext.Value("null")})
				}
				return printNextEmpty(cmd, false)
			}

			issueRef := selected.ShortID
			if all {
				issueRef = selected.ProjectName + "#" + selected.ShortID
			}
			if full {
				return runShow(cmd, issueRef, "next", showRunOptions{})
			}
			if mode == outputJSON {
				return emitJSON(cmd.OutOrStdout(), struct {
					Issue jsontext.Value `json:"issue"`
				}{Issue: selected.Raw})
			}
			return printNextRow(cmd, issueRow{
				ID: issueRef, Title: selected.Title, Priority: selected.Priority, Status: "open",
			}, selected.Owner, nil, false)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "select a ready issue across all non-archived projects")
	cmd.Flags().BoolVar(&unowned, "unowned", false, "only issues with no owner")
	cmd.Flags().StringVar(&owner, "owner", "", "only issues owned by this actor")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "only issues with this label (repeatable, AND logic)")
	cmd.Flags().StringSliceVar(&noLabels, "no-label", nil, "exclude issues with this label (repeatable)")
	labelFlag.wrap(cmd.Flags().Lookup("label"))
	noLabelFlag.wrap(cmd.Flags().Lookup("no-label"))
	cmd.Flags().BoolVar(&full, "full", false, "show full issue details")
	cmd.Flags().BoolVar(&claim, "claim", false, "atomically claim one unowned ready issue in this project (requires --ttl)")
	cmd.Flags().Var(durationFlag{d: &ttl}, "ttl", "expire the assignment after 1m through 24h (only with --claim)")
	cmd.Flags().StringVar(&key, "idempotency-key", "", "reuse the result of a previous claim with this key (only with --claim)")
	return cmd
}

func runNextClaim(cmd *cobra.Command, options readyOptions, ttlSeconds int64, key string) error {
	a, err := dialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	if err := requireDaemonAPIVersion(a.ctx, a.client, a.baseURL, apiVersionNextClaim, "next --claim"); err != nil {
		return err
	}
	start, err := resolveStartPath(flags.Workspace)
	if err != nil {
		return err
	}
	project, err := prepareProjectMutation(cmd, a, start, true)
	if err != nil {
		return err
	}
	actor, _ := resolveActor(a.ctx, flags.As, nil)
	apiClient, err := project.generatedClient()
	if err != nil {
		return err
	}
	request := &generated.ClaimNextIssueRequestOptions{
		PathParams: &generated.ClaimNextIssuePath{ProjectID: project.id},
		Body:       &generated.ClaimNextIssueBody{Actor: &actor, TTLSeconds: ttlSeconds, Labels: options.Labels, ExcludeLabels: options.NoLabels},
	}
	if key != "" {
		request.Header = &generated.ClaimNextIssueHeaders{IdempotencyKey: &key}
	}
	response, callErr := apiClient.ClaimNextIssueWithResponse(a.ctx, request)
	if response == nil {
		return externalCLITransportError(response, callErr)
	}
	if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return err
	}
	// The generated client treats missing fields like an explicit empty result.
	var fields struct {
		Issue  jsontext.Value `json:"issue"`
		Reused *bool          `json:"reused"`
	}
	if err := json.Unmarshal(response.Body, &fields); err != nil {
		return fmt.Errorf("decode claim-next response: %w", err)
	}
	result := response.JSON200
	if result == nil || len(fields.Issue) == 0 || fields.Reused == nil {
		return fmt.Errorf("incomplete claim-next response")
	}
	if currentOutputMode() == outputJSON {
		return emitJSON(cmd.OutOrStdout(), jsontext.Value(response.Body))
	}
	issue := result.Issue
	if issue == nil {
		return printNextEmpty(cmd, result.Reused)
	}
	var expiry *string
	if issue.AssignmentExpiresOn != nil {
		expiry = new(issue.AssignmentExpiresOn.UTC().Format(time.RFC3339Nano))
	}
	return printNextRow(cmd, issueRow{ID: issue.ShortID, Title: issue.Title, Priority: issue.Priority, Status: issue.Status}, issue.Owner, expiry, result.Reused)
}

func printNextEmpty(cmd *cobra.Command, reused bool) error {
	message := "No ready issues."
	if currentOutputMode() == outputAgent {
		message = "OK next found=false"
		if reused {
			message += " reused=true"
		}
	}
	_, err := fmt.Fprintln(cmd.OutOrStdout(), message)
	return err
}

func printNextRow(cmd *cobra.Command, row issueRow, owner, expiry *string, reused bool) error {
	if owner != nil {
		row.Owner = *owner
	}
	w := cmd.OutOrStdout()
	if currentOutputMode() == outputAgent {
		return writeNextAgent(w, row, expiry, reused)
	}
	if row.Owner == "" {
		row.Owner = "-"
	} else {
		row.Owner += assignmentExpirySuffix(expiry)
	}
	return newRowRenderer(w).renderRows(w, []issueRow{row})
}

func writeNextAgent(w io.Writer, row issueRow, expiry *string, reused bool) error {
	var line strings.Builder
	fmt.Fprintf(&line, "OK next issue=%s", agentValue(row.ID))
	if row.Priority != nil {
		fmt.Fprintf(&line, " priority=%d", *row.Priority)
	}
	if row.Owner != "" {
		fmt.Fprintf(&line, " owner=%s", agentValue(row.Owner))
	}
	fmt.Fprintf(&line, " title=%s", agentValue(row.Title))
	if expiry != nil {
		fmt.Fprintf(&line, " until=%s", agentValue(*expiry))
	}
	if reused {
		line.WriteString(" reused=true")
	}
	if row.Status != "open" {
		fmt.Fprintf(&line, " status=%s", agentValue(row.Status))
	}
	_, err := fmt.Fprintln(w, line.String())
	return err
}
