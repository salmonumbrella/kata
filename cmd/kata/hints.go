package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json/v2"
	"errors"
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

const keyedRetryHint = "Once the daemon responds, rerun the same command unchanged, in the same project, with the same --idempotency-key; within seven days this does not write twice."

func mutationRecoveryError(err error, hint string) error {
	transport, ok := errors.AsType[*daemonTransportError](err)
	if !ok || !transport.mutationOutcomeUnknown() {
		return err
	}
	cli := cliErrorForErr(err, true)
	cli.Message = err.Error() + "; mutation result may be unknown"
	cli.Hint = hint
	return cli
}

func recoveryShowCommand(ref string) string {
	command := "kata show " + shellQuote(ref) + " --json" + moveBatchRecoveryFlags()
	if flags.Project != "" {
		command += " --project " + shellQuote(flags.Project)
	}
	return command
}

func commentRecoveryHint(ref string, keyed bool) string {
	hint := "kata comment on " + ref + " may have been saved. "
	if keyed {
		return hint + keyedRetryHint
	}
	return hint + "Run `" + recoveryShowCommand(ref) + "` and look for yours in comments. Post it again with `kata comment` only if missing. A new key can't match this attempt. If you can't check, report the comment as unconfirmed."
}

func closeRecoveryHint(ref string, keyed, withComment bool) string {
	hint := "kata close on " + ref + " may have been applied. "
	if withComment {
		hint += "The --comment was not sent. "
	}
	if keyed {
		return hint + keyedRetryHint
	}
	hint += "Run `" + recoveryShowCommand(ref) + "`. If the issue is open, run the same close again. If closed, compare issue.closed_reason and close_evidence with yours. "
	if withComment {
		hint += "If already closed as intended, post the comment with `kata comment`. "
	}
	return hint + "If you can't check, report the close as unconfirmed."
}
