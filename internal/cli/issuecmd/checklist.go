package issuecmd

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/metadata/metadataclient"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/textsafe"
)

// NewChecklistCmd builds the checklist command.
func NewChecklistCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "checklist",
		Short: "manage small steps inside one issue",
		Long: `Use kata show to find checklist item IDs. Each edit checks the issue
revision it read. Multiple items are saved together or none are saved.
IDs are returned in argument order. On conflict, review the issue before trying again.`,
		Example: `  kata checklist add abc4 "Review logs" "Send report"
  kata checklist done abc4 01ARZ3NDEKTSV4RRFFQ69G5FAV`,
	}
	for _, spec := range []struct{ use, short string }{
		{"add <ref> <text>...", "add one or more checklist items in order"},
		{"done <ref> <item-id>...", "mark one or more checklist items done"},
		{"undone <ref> <item-id>...", "mark one or more checklist items incomplete"},
		{"rename <ref> <item-id> <text>", "change checklist item text"},
		{"remove <ref> <item-id>", "remove a checklist item"},
	} {
		root.AddCommand(newChecklistAction(spec.use, spec.short))
	}
	return root
}

func newChecklistAction(use, short string) *cobra.Command {
	var ifMatch string
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(2)}
	switch cmd.Name() {
	case "add", "done", "undone":
		cmd.Args = cobra.MinimumNArgs(2)
	case "rename":
		cmd.Args = cobra.ExactArgs(3)
	}
	addMineFlag(cmd)
	cmd.Flags().StringVar(&ifMatch, "if-match", "", "also require this issue revision (N or rev-N)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("if-match") && strings.TrimSpace(ifMatch) == "" {
			return cli.RefError(errors.New("--if-match must not be blank; omit the flag to use the current revision"))
		}
		values, renameText := args[1:], ""
		if cmd.Name() == "rename" {
			values, renameText = values[:1], args[2]
		}
		edits := make([]metadata.ChecklistEdit, len(values))
		for i, value := range values {
			id, text := value, renameText
			if cmd.Name() == "add" {
				id, text = "", value
			}
			edit, err := metadata.NewChecklistEdit(cmd.Name(), id, text)
			if err != nil {
				if len(values) > 1 {
					err = fmt.Errorf("item %d: %w", i+1, err)
				}
				return cli.RefError(err)
			}
			edits[i] = edit
		}
		return runChecklist(cmd, args[0], edits, ifMatch)
	}
	return cmd
}

func runChecklist(cmd *cobra.Command, rawRef string, edits []metadata.ChecklistEdit, ifMatch string) error {
	session, err := writeSession(cmd)
	if err != nil {
		return err
	}
	ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForWrite(cmd, rawRef, false)
	if err != nil {
		return err
	}
	client, err := writeClient(ctx, baseURL, session)
	if err != nil {
		return err
	}
	issue, err := fetchIssueMetadata(ctx, client, baseURL, pid, ref.RefForAPI)
	if err != nil {
		return err
	}
	if err := checkIssueIfMatch(ifMatch, issue.Revision); err != nil {
		return err
	}
	value := issue.Metadata["checklist"]
	ids := make([]string, len(edits))
	for i, edit := range edits {
		value, ids[i], err = edit.Apply(value)
		if errors.Is(err, metadata.ErrChecklistItemNotFound) {
			return &cli.Error{Message: err.Error(), Kind: cli.KindNotFound, ExitCode: cli.ExitNotFound, Cause: err}
		}
		if err != nil {
			return cli.RefError(err)
		}
	}
	opts := metadataclient.PatchOptions(pid, ref.RefForAPI, map[string]any{"checklist": value}, recurrenceclient.ETag(issue.Revision), session)
	body, err := sendMetaPatch(ctx, client, baseURL, opts)
	if err != nil {
		return err
	}
	return printChecklist(cmd, body, ref.ProjectName, ids)
}

func printChecklist(cmd *cobra.Command, body []byte, project string, ids []string) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		var result struct {
			ItemID  string         `json:"item_id,omitempty"`
			ItemIDs []string       `json:"item_ids,omitempty"`
			Patch   jsontext.Value `json:",embed"`
		}
		result.Patch = body
		if len(ids) == 1 {
			result.ItemID = ids[0]
		} else {
			result.ItemIDs = ids
		}
		return cli.EmitJSON(cmd.OutOrStdout(), result)
	}
	if cli.Flags.Quiet {
		return nil
	}
	display, rev, changed, err := metaPatchForOutput(cmd, body, project)
	if err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		items := cli.AgentRowField("item_id", ids[0])
		if len(ids) > 1 {
			items = cli.AgentRowListField("item_ids", ids)
		}
		return cli.WriteAgentOKLine(cmd.OutOrStdout(), "checklist "+cmd.Name(),
			cli.AgentRowField("ref", display),
			items,
			cli.AgentRowField("revision", rev),
			cli.AgentRowField("changed", strconv.FormatBool(changed)),
		)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "checklist %s %s %s %s\n", cmd.Name(), textsafe.Line(display), strings.Join(ids, " "), rev)
	return err
}
