package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
)

func newAuditClosesCmd() *cobra.Command {
	var (
		since      string
		until      string
		actor      string
		parent     string
		reason     string
		noEvidence bool
		verifyGit  bool
		gitBase    string
	)
	cmd := &cobra.Command{
		Use:   "closes",
		Short: "list close events, with filters",
		Long: `kata audit closes prints one row per issue.closed event in the
current project. Filter by actor, reason, time window, parent, or
"no-evidence" to spot agents closing en masse, closing without
evidence, or reusing the same prose across siblings.

The default JSON shape is stable; pipe it through jq for ad-hoc
analysis. The text output is a wide table; pass --json for tooling.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			start, err := resolveStartPath(flags.Workspace)
			if err != nil {
				return err
			}
			ctx, baseURL, err := ensureDaemonContext(ctx)
			if err != nil {
				return err
			}
			pid, err := resolveProjectID(ctx, baseURL, start)
			if err != nil {
				return err
			}
			client, err := httpClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.AuditClosesWithResponse(ctx, &generated.AuditClosesRequestOptions{Query: &generated.AuditClosesQuery{ProjectID: pid, Since: &since, Until: &until, Actor: &actor, Parent: &parent, Reason: &reason, NoEvidence: &noEvidence}})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			if verifyGit {
				drift, err := verifyAuditGit(ctx, apiClient, pid, start, gitBase, bs)
				if err != nil {
					return err
				}
				if len(drift) > 0 {
					if err := printAuditDrift(cmd, currentOutputMode(), drift); err != nil {
						return err
					}
					return &cliError{Kind: kindChecksFailed, ExitCode: 1, Message: "audit drift detected"}
				}
				return printAuditDrift(cmd, currentOutputMode(), nil)
			}
			mode := currentOutputMode()
			if mode == outputJSON {
				var buf bytes.Buffer
				if err := emitJSON(&buf, jsontext.Value(bs)); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}
			if mode == outputAgent {
				return printAuditClosesAgent(cmd, bs)
			}
			return printAuditClosesTable(cmd, bs)
		},
	}
	cmd.Flags().StringVar(&since, "since", "",
		"RFC3339 timestamp; default = beginning of time")
	cmd.Flags().StringVar(&until, "until", "",
		"RFC3339 timestamp; default = now")
	cmd.Flags().StringVar(&actor, "actor", "", "filter by actor")
	cmd.Flags().StringVar(&parent, "parent", "",
		"filter to closes of children of this parent ref")
	cmd.Flags().StringVar(&reason, "reason", "",
		"filter by close reason (done|wontfix|duplicate|superseded|audit-no-change)")
	cmd.Flags().BoolVar(&noEvidence, "no-evidence", false,
		"only closes flagged no-evidence (zero evidence items, non-wontfix)")
	cmd.Flags().BoolVar(&verifyGit, "verify-git", false,
		"verify commit evidence against the repository")
	cmd.Flags().StringVar(&gitBase, "base", "",
		"Git base ref for --verify-git (default: origin/HEAD or HEAD)")
	return cmd
}

type auditGitDrift struct {
	Issue    string `json:"issue"`
	Evidence string `json:"evidence"`
	Status   string `json:"status"`
}

type auditCloseEvidencePayload struct {
	Evidence []struct {
		Type  string   `json:"type"`
		SHA   string   `json:"sha"`
		Paths []string `json:"paths"`
	} `json:"evidence"`
}

type gitEvidenceResult struct{ Status string }

func verifyGitCommitEvidence(ctx context.Context, workspace, base, sha string) gitEvidenceResult {
	if err := exec.CommandContext(ctx, "git", "-C", workspace, "cat-file", "-e", sha+"^{commit}").Run(); err != nil {
		return gitEvidenceResult{Status: "unknown commit"}
	}
	if err := exec.CommandContext(ctx, "git", "-C", workspace, "merge-base", "--is-ancestor", sha, base).Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			return gitEvidenceResult{Status: "unreachable"}
		}
		return gitEvidenceResult{Status: "unknown base"}
	}
	return gitEvidenceResult{Status: "reachable"}
}

func verifyGitPathEvidence(ctx context.Context, workspace, base, path string) gitEvidenceResult {
	if err := exec.CommandContext(ctx, "git", "-C", workspace, "cat-file", "-e", base+":"+path).Run(); err != nil {
		return gitEvidenceResult{Status: "missing path"}
	}
	return gitEvidenceResult{Status: "reachable"}
}

func resolveAuditGitBase(ctx context.Context, workspace, requested string) (string, error) {
	if requested != "" {
		return requested, nil
	}
	out, err := exec.CommandContext(ctx, "git", "-C", workspace, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD").Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	return "HEAD", nil
}

func verifyAuditGit(ctx context.Context, client *kataclient.Client, projectID int64, workspace, requestedBase string, bs []byte) ([]auditGitDrift, error) {
	base, err := resolveAuditGitBase(ctx, workspace, requestedBase)
	if err != nil {
		return nil, err
	}
	var response struct {
		Rows []api.AuditCloseRow `json:"rows"`
	}
	if err := json.Unmarshal(bs, &response); err != nil {
		return nil, err
	}
	var drift []auditGitDrift
	for _, row := range response.Rows {
		if !slices.Contains(row.EvidenceTypes, "commit") && !slices.Contains(row.EvidenceTypes, "reviewed-paths") {
			continue
		}
		after := row.EventID - 1
		if after < 0 {
			after = 0
		}
		limit := int64(100)
		events, err := client.PollProjectEvents(ctx, &generated.PollProjectEventsRequestOptions{
			PathParams: &generated.PollProjectEventsPath{ProjectID: projectID},
			Query:      &generated.PollProjectEventsQuery{AfterID: &after, Limit: &limit},
		})
		if err != nil {
			return nil, err
		}
		matched := false
		for _, event := range events.Events {
			if event.EventID != row.EventID {
				continue
			}
			matched = true
			var payload auditCloseEvidencePayload
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				return nil, err
			}
			for _, evidence := range payload.Evidence {
				switch evidence.Type {
				case "commit":
					if evidence.SHA == "" {
						continue
					}
					result := verifyGitCommitEvidence(ctx, workspace, base, evidence.SHA)
					if result.Status != "reachable" {
						drift = append(drift, auditGitDrift{Issue: row.Issue, Evidence: evidence.SHA, Status: result.Status})
					}
				case "reviewed-paths":
					for _, path := range evidence.Paths {
						result := verifyGitPathEvidence(ctx, workspace, base, path)
						if result.Status != "reachable" {
							drift = append(drift, auditGitDrift{Issue: row.Issue, Evidence: path, Status: result.Status})
						}
					}
				}
			}
		}
		if !matched || events.ResetRequired {
			drift = append(drift, auditGitDrift{Issue: row.Issue, Evidence: "close event", Status: "history unavailable"})
		}
	}
	return drift, nil
}

func printAuditDrift(cmd *cobra.Command, mode outputMode, drift []auditGitDrift) error {
	grouped := groupAuditDrift(drift)
	if mode == outputJSON {
		return emitJSON(cmd.OutOrStdout(), driftJSON{Drift: grouped})
	}
	if mode == outputAgent {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK audit_drift count=%d\n", len(drift)); err != nil {
			return err
		}
		for _, issue := range grouped {
			for _, item := range issue.Items {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "issue=%s evidence=%s status=%s\n", issue.Issue, item.Evidence, item.Status); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if len(drift) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "No drift detected")
		return err
	}
	for _, issue := range grouped {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", issue.Issue); err != nil {
			return err
		}
		for _, item := range issue.Items {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  evidence %s: %s\n", item.Evidence, item.Status); err != nil {
				return err
			}
		}
	}
	return nil
}

type auditGitDriftGroup struct {
	Issue string          `json:"issue"`
	Items []auditGitDrift `json:"items"`
}

func groupAuditDrift(drift []auditGitDrift) []auditGitDriftGroup {
	groups := make([]auditGitDriftGroup, 0, len(drift))
	indexes := make(map[string]int, len(drift))
	for _, item := range drift {
		index, ok := indexes[item.Issue]
		if !ok {
			index = len(groups)
			indexes[item.Issue] = index
			groups = append(groups, auditGitDriftGroup{Issue: item.Issue})
		}
		groups[index].Items = append(groups[index].Items, item)
	}
	return groups
}

type driftJSON struct {
	Drift []auditGitDriftGroup `json:"drift"`
}

func printAuditClosesTable(cmd *cobra.Command, bs []byte) error {
	// huma serializes the operation's `Body` content directly onto the
	// wire, so the response shape is {"rows":[...]} — not the doubly
	// wrapped {"body":{"rows":[...]}} that unmarshalling into the full
	// api.AuditClosesResponse struct would expect.
	var resp struct {
		Rows []api.AuditCloseRow `json:"rows"`
	}
	if err := json.Unmarshal(bs, &resp); err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(w, "%-20s  %-12s  %-6s  %-7s  %-15s  %-15s  %s\n",
		"TIME", "ACTOR", "ISSUE", "PARENT", "REASON", "EVIDENCE", "FLAGS"); err != nil {
		return err
	}
	for _, r := range resp.Rows {
		parent := "-"
		if r.Parent != "" {
			parent = r.Parent
		}
		flagsCol := strings.Join(r.Flags, ",")
		for _, f := range r.Flags {
			if f == "throttled" || f == "rapid-burst" {
				flagsCol = "!! " + flagsCol
				break
			}
		}
		if _, err := fmt.Fprintf(w, "%-20s  %-12s  %-6s  %-7s  %-15s  %-15s  %s\n",
			r.Time, authorname.Display(r.Actor), r.Issue, parent, r.Reason,
			strings.Join(r.EvidenceTypes, ","),
			flagsCol); err != nil {
			return err
		}
	}
	return nil
}

func printAuditClosesAgent(cmd *cobra.Command, bs []byte) error {
	var resp struct {
		Rows []api.AuditCloseRow `json:"rows"`
	}
	if err := json.Unmarshal(bs, &resp); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "OK audit count=%d\n", len(resp.Rows)); err != nil {
		return err
	}
	for _, r := range resp.Rows {
		fields := []agentField{
			agentRowField("time", r.Time),
			agentRowField("actor", authorname.Display(r.Actor)),
			agentRowField("issue", r.Issue),
		}
		if r.Parent != "" {
			fields = append(fields, agentRowField("parent", r.Parent))
		}
		fields = append(fields,
			agentRowField("reason", r.Reason),
			agentRowListField("evidence", r.EvidenceTypes),
			agentRowListField("flags", r.Flags),
			agentRowField("actor_filter", r.Actor),
		)
		if err := writeAgentKVRow(out, fields...); err != nil {
			return err
		}
	}
	return nil
}
