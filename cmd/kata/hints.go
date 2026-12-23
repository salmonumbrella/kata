package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json/v2"

	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kit/agenthook"
)

type cliHint struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Next    string `json:"next,omitempty"`
}

// reportHint adds hints to a JSON response body as one "hints" array, or prints
// each to stderr unless --quiet, and returns the body to render. Call it once
// per body: a second call would add a duplicate "hints" member.
func reportHint(cmd *cobra.Command, body []byte, hints ...cliHint) ([]byte, error) {
	if len(hints) == 0 {
		return body, nil
	}
	if currentOutputMode() != outputJSON {
		if flags.Quiet {
			return body, nil
		}
		for _, hint := range hints {
			if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Hint: "+hint.Message); err != nil {
				return body, err
			}
		}
		return body, nil
	}
	encoded, err := json.Marshal(hints)
	body = bytes.TrimSpace(body)
	return slices.Concat(body[:len(body)-1], []byte(`,"hints":`), encoded, []byte("}")), err
}

// retryCommand returns a shell command that runs kata command with set, then
// each daemon, scope, output, and keep flag the caller changed, then cmd's
// positional arguments.
// Actor flags such as --as and --teammate stay out of it.
func retryCommand(cmd *cobra.Command, command string, set, keep []string) (agenthook.Commands, error) {
	return retryCommandArgs(cmd, command, set, keep, cmd.Flags().Args())
}

// retryCommandArgs is retryCommand with the positional arguments given, for a
// command that names its target differently from the one that printed it.
func retryCommandArgs(cmd *cobra.Command, command string, set, keep, args []string) (agenthook.Commands, error) {
	parts := append([]string{command}, set...)
	for _, name := range slices.Concat([]string{"daemon", "project", "workspace", "format", "json", "agent", "quiet"}, keep) {
		f := cmd.Flags().Lookup(name)
		if f == nil || !f.Changed {
			continue
		}
		values := []string{f.Value.String()}
		if slice, ok := f.Value.(pflag.SliceValue); ok {
			values = slice.GetSlice()
		}
		for _, value := range values {
			if f.Value.Type() == "stringSlice" {
				if value == "" {
					parts = append(parts, "--"+name, `""`)
					continue
				}
				var field strings.Builder
				w := csv.NewWriter(&field)
				_ = w.Write([]string{value}) // strings.Builder writes cannot fail.
				w.Flush()
				value = strings.TrimSuffix(field.String(), "\n")
			}
			if f.Value.Type() != "bool" {
				parts = append(parts, "--"+name, value)
			} else if value == "true" {
				parts = append(parts, "--"+name)
			}
		}
	}
	if len(args) > 0 {
		parts = append(parts, "--")
		parts = append(parts, args...)
	}
	return agenthook.BuildCommand("kata", parts...)
}

const keyedRetryHint = "Once the daemon responds, rerun your full original command unchanged, in the same project with the same --idempotency-key. A rerun within seven days does not write twice."

func mutationRecoveryError(err error, prefix, hint string) error {
	cli, unknown := transportCLIError(err)
	if !unknown {
		return err
	}
	cli.Message = prefix + cli.Message
	cli.Hint = hint
	return cli
}

func recoveryFlags(project string) string {
	args := moveBatchRecoveryFlags()
	if project != "" {
		args += " --project " + shellQuote(project)
	}
	return args
}

func recoveryShowCommand(ref string) string {
	return "kata show " + shellQuote(ref) + " --json" + recoveryFlags(flags.Project)
}

func commentRecoveryHint(ref string, keyed, followup bool) string {
	hint := "The comment on " + ref + " may have been saved. "
	if keyed {
		return hint + keyedRetryHint
	}
	retry := "rerun the same comment command"
	if followup {
		retry = "post only the comment with `kata comment`"
	}
	return hint + "Run `" + recoveryShowCommand(ref) + "` and look for it in comments. Only if it is missing, " + retry + ". A new --idempotency-key can't match this attempt. If you can't check, report the comment as unconfirmed."
}

func closeRecoveryHint(ref string, keyed, withComment bool) string {
	hint := "The close of " + ref + " may have been applied. "
	if withComment {
		hint += "The --comment was not sent. "
	}
	if keyed {
		return hint + keyedRetryHint
	}
	project := flags.Project
	if qualified, _, ok := strings.Cut(ref, "#"); ok {
		project = qualified
	}
	hint += "Run `" + recoveryShowCommand(ref) + "`. If the issue is open, run `kata audit closes" + recoveryFlags(project) + "`. If your close is listed, the issue was reopened: report that and leave it open. Rerun the same close only if yours is not listed. If the issue is closed, compare issue.closed_reason and close_evidence with yours. "
	if withComment {
		hint += "If they match, post only the comment with `kata comment`. "
	}
	return hint + "If they differ or you can't check, report the close as unconfirmed."
}
