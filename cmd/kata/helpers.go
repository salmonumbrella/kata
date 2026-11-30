// Package main is the kata CLI entry point.
package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	gitcmd "go.kenn.io/kit/git/cmd"
)

// Exit codes per spec §4.7.
const (
	ExitOK            = 0
	ExitInternal      = 1
	ExitUsage         = 2
	ExitValidation    = 3
	ExitNotFound      = 4
	ExitConflict      = 5
	ExitConfirm       = 6
	ExitDaemonUnavail = 7
)

// BodySources is the parsed --body / --body-file / --body-stdin trio. The
// *Set fields capture explicit flag presence (via cmd.Flags().Changed) so
// `--body ""` is treated as a deliberate empty body rather than absent. Stdin
// is its own bool, so presence is implicit.
type BodySources struct {
	Body    string
	BodySet bool
	File    string
	FileSet bool
	Stdin   bool
}

// resolveDryRunFlags accepts the canonical --dry-run spelling and the legacy
// --dry alias. When both are explicit, only equal values are unambiguous.
func resolveDryRunFlags(cmd *cobra.Command, canonical, legacy bool) (bool, error) {
	canonicalValues := dryRunFlagValues(cmd, "dry-run", canonical)
	legacyValues := dryRunFlagValues(cmd, "dry", legacy)
	canonicalSet := len(canonicalValues) > 0
	legacySet := len(legacyValues) > 0
	if !canonicalSet && !legacySet {
		return false, nil
	}
	canonicalMixed := hasMixedDryRunValues(canonicalValues)
	legacyMixed := hasMixedDryRunValues(legacyValues)
	if canonicalMixed {
		return false, dryRunFlagConflict("--dry-run values must agree when repeated")
	}
	if legacyMixed {
		return false, dryRunFlagConflict("--dry values must agree when repeated")
	}
	if canonicalSet && legacySet && canonicalValues[0] != legacyValues[0] {
		return false, dryRunFlagConflict("--dry-run and --dry must have the same value when both are set")
	}
	if canonicalSet {
		return canonicalValues[0], nil
	}
	return legacyValues[0], nil
}

func dryRunFlagConflict(message string) error {
	return &cliError{Message: "flag conflict: " + message, Kind: kindUsage, ExitCode: ExitUsage}
}

type dryRunFlagValue struct {
	target *bool
	values []bool
}

func (v *dryRunFlagValue) Set(raw string) error {
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return err
	}
	v.values = append(v.values, value)
	*v.target = value
	return nil
}

func (v *dryRunFlagValue) String() string { return strconv.FormatBool(*v.target) }
func (v *dryRunFlagValue) Type() string   { return "bool" }

func dryRunFlagValues(cmd *cobra.Command, name string, fallback bool) []bool {
	flag := cmd.Flags().Lookup(name)
	if flag == nil {
		return nil
	}
	if value, ok := flag.Value.(*dryRunFlagValue); ok {
		return value.values
	}
	if flag.Changed {
		return []bool{fallback}
	}
	return nil
}

func hasMixedDryRunValues(values []bool) bool {
	if len(values) < 2 {
		return false
	}
	for _, value := range values[1:] {
		if value != values[0] {
			return true
		}
	}
	return false
}

func registerDryRunFlags(cmd *cobra.Command, canonical, legacy *bool, description string) {
	cmd.Flags().Var(&dryRunFlagValue{target: canonical}, "dry-run", description)
	cmd.Flags().Lookup("dry-run").NoOptDefVal = "true"
	cmd.Flags().Var(&dryRunFlagValue{target: legacy}, "dry", "compatibility alias for --dry-run")
	cmd.Flags().Lookup("dry").NoOptDefVal = "true"
	_ = cmd.Flags().MarkHidden("dry")
}

// gitUserFn is a function signature for resolveActor's git fallback so tests
// can inject a stub instead of touching the real `git config user.name`.
type gitUserFn func(context.Context) (string, error)

// resolveBody returns text from at most one source. It returns an empty string
// for an empty source or no source, and an error if reading a source fails.
func resolveBody(b BodySources, stdin io.Reader) (string, error) {
	count := 0
	if b.BodySet {
		count++
	}
	if b.FileSet {
		count++
	}
	if b.Stdin {
		count++
	}
	if count > 1 {
		return "", &cliError{Message: "must pass exactly one of --body, --body-file, --body-stdin", Kind: kindUsage, ExitCode: ExitUsage}
	}
	switch {
	case b.BodySet:
		return b.Body, nil
	case b.FileSet:
		//nolint:gosec // user-supplied path is the whole point of --body-file
		bs, err := os.ReadFile(b.File)
		if err != nil {
			return "", &cliError{Message: fmt.Sprintf("read %s: %v", b.File, err), Kind: kindValidation, ExitCode: ExitValidation}
		}
		return strings.TrimRight(string(bs), "\n"), nil
	case b.Stdin:
		if stdin == nil {
			stdin = os.Stdin
		}
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, stdin); err != nil {
			return "", &cliError{Message: fmt.Sprintf("read stdin: %v", err), Kind: kindValidation, ExitCode: ExitValidation}
		}
		return strings.TrimRight(buf.String(), "\n"), nil
	default:
		return "", nil
	}
}

// resolveActor implements precedence
// flag > KATA_AUTHOR > $USER > git user.name > "anonymous".
// Returns (actor, source) where source is one of
// "flag"|"env"|"user"|"git"|"fallback".
//
// $USER takes precedence over `git config user.name` because login names
// (e.g. "wesm") read more cleanly as event actors and owner tokens than
// display names with spaces (e.g. "Wes McKinney"). Git user.name remains
// in the chain as a final fallback for environments where $USER is unset
// (some sandboxes / cron jobs) but git is configured.
func resolveActor(ctx context.Context, flag string, gitUser gitUserFn) (string, string) {
	if flag != "" {
		return flag, "flag"
	}
	if v := os.Getenv("KATA_AUTHOR"); v != "" {
		return v, "env"
	}
	if v := os.Getenv("USER"); v != "" {
		return v, "user"
	}
	if gitUser == nil {
		gitUser = readGitUserName
	}
	if name, _ := gitUser(ctx); name != "" {
		return name, "git"
	}
	return "anonymous", "fallback"
}

func readGitUserName(ctx context.Context) (string, error) {
	runner := gitcmd.New()
	runner.NullGlobalConfig = false
	runner.NoSystemConfig = false
	out, err := runner.Output(ctx, "", "config", "user.name")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// emitJSON marshals v as a JSON object, splices in "kata_api_version":1 as
// the first key, and writes the result followed by a trailing newline.
//
// The top-level value MUST marshal to a JSON object; non-object payloads
// (scalars, arrays, nil) are rejected. The caller must also not include a
// "kata_api_version" key in v: this helper owns that slot, and silently
// merging a caller-supplied version would let a future struct field strip the
// version stamp on the wire (spec §5.1).
func emitJSON(w io.Writer, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	if len(payload) < 2 || payload[0] != '{' || payload[len(payload)-1] != '}' {
		return fmt.Errorf("emitJSON: top-level value must be a JSON object, got %T", v)
	}
	// Decode keys structurally — the JSON decoder unescapes \uXXXX sequences,
	// so "kata_api_version" is caught the same as a literal
	// "kata_api_version". A raw bytes.Contains check would miss the escaped
	// form and let the splice produce a duplicate key downstream.
	var keys map[string]jsontext.Value
	if err := json.Unmarshal(payload, &keys); err != nil {
		return fmt.Errorf("emitJSON: payload must be a JSON object: %w", err)
	}
	if _, taken := keys["kata_api_version"]; taken {
		return errors.New(`emitJSON: payload must not include "kata_api_version" key`)
	}

	var buf bytes.Buffer
	buf.WriteString(`{"kata_api_version":1`)
	if len(payload) > 2 { // anything other than "{}"
		buf.WriteByte(',')
		buf.Write(payload[1 : len(payload)-1])
	}
	buf.WriteString("}\n")
	_, err = w.Write(buf.Bytes())
	return err
}
