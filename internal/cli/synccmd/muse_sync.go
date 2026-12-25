package synccmd

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"

	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// Muse here is Meta's personal assistant. It has no API the daemon could
// poll, so a Muse scheduled task writes its list to a snapshot file and runs
// the reconcile command.
const (
	museIDKey       = "sync.muse.id"   // the Muse item an issue is linked to
	museSeenKey     = "sync.muse.seen" // the status both sides last agreed on, or museChanging
	museChanging    = "changing"       // a close or reopen is not yet recorded
	museLabel       = "muse"           // marks the issues sync created
	museActive      = "active"
	museCompleted   = "completed"
	museChangeLimit = 10
	museTakenAtFile = "muse-sync-taken-at"
)

type museSnapshot struct {
	TakenAt time.Time  `json:"taken_at"`
	Items   []museItem `json:"items"`
}

type museItem struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Title  string `json:"title"`
	Body   string `json:"body"`
}

// museStatus is the issue's status in Muse's words.
func museStatus(issue *generated.ListGlobalIssueOut) string {
	if issue.Status == "closed" {
		return museCompleted
	}
	return museActive
}

func museMeta(issue *generated.ListGlobalIssueOut, key string) string {
	value, _ := issue.Metadata[key].(string)
	return value
}

// museSeen is the last agreed status. A link made by hand has none and counts
// as active.
func museSeen(issue *generated.ListGlobalIssueOut) string {
	return cmp.Or(museMeta(issue, museSeenKey), museActive)
}

// museStep is the writes for one item: a new issue when issue is nil, and
// otherwise a close or reopen when the two differ, then the record.
type museStep struct {
	item  museItem
	issue *generated.ListGlobalIssueOut
}

func (s museStep) change() string {
	switch {
	case s.issue == nil:
		return "created"
	case s.item.Status == museStatus(s.issue):
		return ""
	case s.item.Status == museCompleted:
		return "closed"
	default:
		return "reopened"
	}
}

// ifUnchanged makes a write conditional on the issue being as last read or
// written, so that one relinked mid-run is not changed for its old item.
func (s museStep) ifUnchanged(_ context.Context, req *http.Request) error {
	req.Header.Set("If-Match", recurrenceclient.ETag(s.issue.Revision))
	return nil
}

type museResult struct {
	Applied   []museRow `json:"applied"`
	Ask       []museRow `json:"ask"`
	Check     []string  `json:"check"`
	Review    []museRow `json:"review"`
	Unchanged int       `json:"unchanged"`
}

// museRow is one entry of the applied, ask or review list.
type museRow struct {
	ID         string   `json:"id"`
	Issue      string   `json:"issue,omitempty"`
	Change     string   `json:"change,omitempty"`
	Status     string   `json:"status,omitempty"`
	Code       string   `json:"code,omitempty"`
	Candidates []string `json:"candidates,omitempty"`
}

func newMuseSyncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "muse",
		Short: "sync issues with the Muse assistant's tasks",
	}
	cmd.AddCommand(newMuseReconcileCmd())
	return cmd
}

func newMuseReconcileCmd() *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "reconcile a snapshot of Muse's tasks with Kata issues",
		Long: `Muse here is Meta's personal assistant, not the Muse Code terminal agent.
A Muse scheduled task writes its tracked items to a file and runs this
command, which creates issues for new items, closes or reopens linked issues,
and lists what Muse has to change.

The file is {"taken_at": <RFC3339>, "items": [{"id", "status", "title",
"body"}]}, where status is active or completed and body is optional. Any other
field is refused.`,
		Example: `  kata sync muse reconcile --snapshot snapshot.json --json`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMuseReconcile(cmd, path)
		},
	}
	cmd.Flags().StringVar(&path, "snapshot", "", "file listing Muse's tracked items (required)")
	_ = cmd.MarkFlagRequired("snapshot")
	return cmd
}

func runMuseReconcile(cmd *cobra.Command, path string) error {
	snapshot, err := readMuseSnapshot(path)
	if err != nil {
		return err
	}
	home, err := config.KataHome()
	if err != nil {
		return err
	}
	takenAtPath := filepath.Join(home, museTakenAtFile)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	// Held to the last write: two runs at once could each create an issue for
	// one item, or an older one could write over a newer one.
	lock := flock.New(takenAtPath+".lock", flock.SetPermissions(0o600))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return &cli.Error{
			Message: "another sync is running; nothing was changed",
			Kind:    cli.KindConflict, ExitCode: cli.ExitConflict,
		}
	}
	defer func() { _ = lock.Unlock() }()
	if err := checkMuseTakenAt(takenAtPath, snapshot.TakenAt); err != nil {
		return err
	}
	a, projectID, err := githubSyncProjectAPI(cmd, true)
	if failure, ok := errors.AsType[*cli.Error](err); ok && failure.HTTPStatus != 0 {
		return museDaemonError(failure)
	}
	if err != nil {
		return err
	}
	client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return err
	}
	actor, _ := cli.ResolveActor(a.Ctx, cli.Flags.As, nil)
	run := museRun{api: a, client: client, projectID: projectID, actor: actor}
	issues, err := run.linkedIssues()
	if err != nil {
		return err
	}
	result, steps := planMuse(snapshot.Items, issues)
	if err := checkMuseChangeLimit(steps); err != nil {
		return err
	}
	// Saved before the writes, and when there are none, so that no later run
	// acts on an older snapshot.
	if err := saveMuseTakenAt(takenAtPath, snapshot.TakenAt); err != nil {
		return err
	}
	for _, step := range steps {
		if err := run.apply(step, &result); err != nil {
			return err
		}
	}
	return printMuseResult(cmd.OutOrStdout(), result)
}

func readMuseSnapshot(path string) (museSnapshot, error) {
	var snapshot museSnapshot
	data, err := os.ReadFile(path) //nolint:gosec // the caller names the file
	if err == nil {
		// A misspelled field would be lost for good, since text is copied once.
		err = json.Unmarshal(data, &snapshot, json.RejectUnknownMembers(true))
	}
	if unknown, ok := errors.AsType[*json.SemanticError](err); ok && errors.Is(err, json.ErrUnknownName) {
		return snapshot, cli.ExternalCLIValidation("snapshot has an unknown field at " + string(unknown.JSONPointer) +
			"; the fields are taken_at and items, and each item has id, status, title and body")
	}
	if err != nil {
		return snapshot, cli.ExternalCLIValidation("read snapshot: " + err.Error())
	}
	// One time far ahead would block every later run.
	if snapshot.TakenAt.IsZero() || snapshot.TakenAt.After(time.Now().Add(time.Minute)) {
		return snapshot, cli.ExternalCLIValidation("taken_at is required and cannot be more than a minute in the future")
	}
	// An absent list is a broken snapshot, not an empty one.
	if snapshot.Items == nil {
		return snapshot, cli.ExternalCLIValidation("snapshot needs an items list; use [] when there are no items")
	}
	ids := map[string]bool{}
	for _, item := range snapshot.Items {
		switch {
		case strings.TrimSpace(item.ID) == "":
			return snapshot, cli.ExternalCLIValidation("every item needs an id")
		case ids[item.ID]:
			return snapshot, cli.ExternalCLIValidation("item " + item.ID + " is listed twice")
		case strings.TrimSpace(item.Title) == "":
			return snapshot, cli.ExternalCLIValidation("item " + item.ID + ": title is required")
		case item.Status != museActive && item.Status != museCompleted:
			return snapshot, cli.ExternalCLIValidation("item " + item.ID + ": status must be active or completed")
		}
		ids[item.ID] = true
	}
	return snapshot, nil
}

func checkMuseTakenAt(path string, takenAt time.Time) error {
	saved, ok, err := cli.ReadIfExists(path)
	if err != nil || !ok {
		return err
	}
	last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(saved))
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	// An equal time is the rerun after looking up missing items.
	if takenAt.Before(last) {
		return &cli.Error{
			Message: "snapshot is older than one already reconciled (taken_at " + last.Format(time.RFC3339Nano) + "); nothing was changed",
			Kind:    cli.KindConflict, ExitCode: cli.ExitConflict,
		}
	}
	return nil
}

func saveMuseTakenAt(path string, takenAt time.Time) error {
	return atomicfile.WriteFile(path, []byte(takenAt.UTC().Format(time.RFC3339Nano)+"\n"), atomicfile.WithPrivate())
}

// planMuse compares each item with its linked issues. It returns what needs no
// write, and the steps that do.
func planMuse(items []museItem, issues []generated.ListGlobalIssueOut) (museResult, []museStep) {
	var result museResult
	var steps []museStep
	linked := map[string][]*generated.ListGlobalIssueOut{}
	for i := range issues {
		id := museMeta(&issues[i], museIDKey)
		linked[id] = append(linked[id], &issues[i])
	}
	listed := map[string]bool{}
	for _, item := range items {
		listed[item.ID] = true
		if len(linked[item.ID]) == 0 && item.Status == museActive {
			steps = append(steps, museStep{item: item})
		}
		if len(linked[item.ID]) > 1 {
			// Nothing says which issue the item stands for, so none is written.
			row := museRow{ID: item.ID, Code: "linked_twice"}
			for _, issue := range linked[item.ID] {
				row.Candidates = append(row.Candidates, issue.QualifiedID)
			}
			result.Review = append(result.Review, row)
			continue
		}
		for _, issue := range linked[item.ID] {
			switch {
			case item.Status == museStatus(issue) && item.Status == museSeen(issue):
				result.Unchanged++
			case item.Status != museStatus(issue) && museSeen(issue) != museStatus(issue) && museSeen(issue) != museChanging:
				// Kata changed: ask until a snapshot shows the new status.
				row := museRow{ID: item.ID, Issue: issue.QualifiedID}
				// The work of a duplicate or superseded issue goes on elsewhere,
				// so finishing the item would lose it.
				if why := issue.ClosedReason; why != nil && (*why == "duplicate" || *why == "superseded") {
					row.Code = "closed_as_" + *why
					result.Review = append(result.Review, row)
				} else {
					row.Status = museStatus(issue)
					result.Ask = append(result.Ask, row)
				}
			default:
				steps = append(steps, museStep{item: item, issue: issue})
			}
		}
	}
	// A missing item never writes. Ask for it to be looked up unless both
	// sides are known to have finished it.
	for i := range issues {
		id := museMeta(&issues[i], museIDKey)
		finished := museSeen(&issues[i]) == museCompleted && museStatus(&issues[i]) == museCompleted
		if id != "" && !listed[id] && !finished && !slices.Contains(result.Check, id) {
			result.Check = append(result.Check, id)
		}
	}
	return result, steps
}

// checkMuseChangeLimit refuses a run that would close or reopen many issues,
// as a wrong snapshot would.
func checkMuseChangeLimit(steps []museStep) error {
	var closing, reopening []string
	for _, step := range steps {
		switch step.change() {
		case "closed":
			closing = append(closing, step.issue.QualifiedID)
		case "reopened":
			reopening = append(reopening, step.issue.QualifiedID)
		}
	}
	if len(closing)+len(reopening) <= museChangeLimit {
		return nil
	}
	return cli.ExternalCLIValidation(fmt.Sprintf(
		"snapshot would close %d and reopen %d issues, over the limit of %d; nothing was changed. "+
			"Close or reopen some by hand, then run again. Close: %s. Reopen: %s.",
		len(closing), len(reopening), museChangeLimit,
		cmp.Or(strings.Join(closing, " "), "none"), cmp.Or(strings.Join(reopening, " "), "none")))
}

type museRun struct {
	api       cli.DaemonAPI
	client    *kataclient.Client
	projectID int64
	actor     string
}

// linkedIssues reads every issue linked to a Muse item, in all projects, so an
// issue moved to another project keeps its link.
func (r museRun) linkedIssues() ([]generated.ListGlobalIssueOut, error) {
	response, callErr := r.client.ListAllIssuesWithResponse(r.api.Ctx, &generated.ListAllIssuesRequestOptions{
		Query: &generated.ListAllIssuesQuery{Limit: new(int64(0)), Meta: []string{museIDKey}},
	})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, callErr)
	}
	if response.StatusCode >= http.StatusBadRequest {
		return nil, museDaemonError(cli.APIErrFromBody(response.StatusCode, response.Body))
	}
	if callErr != nil {
		return nil, callErr
	}
	if response.JSON200 == nil {
		return nil, errors.New("daemon returned no issue list")
	}
	return response.JSON200.Issues, nil
}

func (r museRun) apply(step museStep, result *museResult) error {
	if step.issue == nil {
		return r.create(step.item, result)
	}
	change := step.change()
	if change != "" {
		// Marked first: if the record below is lost, neither status matches it,
		// so the next run follows what Muse shows.
		ok, err := r.record(step, museChanging, result)
		if ok {
			ok, err = r.setStatus(step, result)
		}
		if !ok {
			return err
		}
		result.Applied = append(result.Applied, museRow{ID: step.item.ID, Issue: step.issue.QualifiedID, Change: change})
	}
	ok, err := r.record(step, step.item.Status, result)
	if ok && change == "" {
		result.Unchanged++
	}
	return err
}

// record stores seen on the step's issue.
func (r museRun) record(step museStep, seen string, result *museResult) (bool, error) {
	response, callErr := r.client.PatchIssueMetadataWithResponse(r.api.Ctx, &generated.PatchIssueMetadataRequestOptions{
		PathParams: &generated.PatchIssueMetadataPath{ProjectID: step.issue.ProjectID, Ref: step.issue.ShortID},
		Body:       &generated.PatchIssueMetadataBody{Actor: &r.actor, Patch: map[string]any{museSeenKey: seen}},
	}, step.ifUnchanged)
	if response == nil {
		return false, cli.ExternalCLITransportError(response, callErr)
	}
	return result.accept(step.item.ID, step.issue, response.StatusCode, response.Body, callErr)
}

func (r museRun) create(item museItem, result *museResult) error {
	body := &generated.CreateIssueBody{
		Actor: &r.actor, Title: item.Title,
		Metadata:               map[string]any{museIDKey: item.ID, museSeenKey: museActive},
		Labels:                 []string{museLabel},
		LookalikeExcludeLabels: []string{museLabel},
	}
	if item.Body != "" {
		body.Body = &item.Body
	}
	// No force_new: work an agent already filed must not get a second issue.
	// Issues sync created are left out of that check, so that a repeated errand
	// gets its own.
	response, callErr := r.client.CreateIssueWithResponse(r.api.Ctx, &generated.CreateIssueRequestOptions{
		PathParams: &generated.CreateIssuePath{ProjectID: strconv.FormatInt(r.projectID, 10)},
		Body:       body,
	})
	if response == nil {
		return cli.ExternalCLITransportError(response, callErr)
	}
	ok, err := result.accept(item.ID, nil, response.StatusCode, response.Body, callErr)
	if !ok {
		return err
	}
	if response.JSON200 == nil || response.Headers200 == nil {
		return errors.New("daemon returned no created issue")
	}
	ref := cli.QualifiedIssueRef(response.JSON200.Issue.ShortID, response.Headers200.XKataProjectName)
	result.Applied = append(result.Applied, museRow{ID: item.ID, Issue: ref, Change: "created"})
	return nil
}

// setStatus closes or reopens the issue to match the item.
func (r museRun) setStatus(step museStep, result *museResult) (bool, error) {
	id, issue := step.item.ID, step.issue
	if step.item.Status == museActive {
		response, callErr := r.client.ReopenIssueWithResponse(r.api.Ctx, &generated.ReopenIssueRequestOptions{
			PathParams: &generated.ReopenIssuePath{ProjectID: issue.ProjectID, Ref: issue.ShortID},
			Body:       &generated.ReopenIssueBody{Actor: &r.actor},
		}, step.ifUnchanged)
		if response == nil {
			return false, cli.ExternalCLITransportError(response, callErr)
		}
		return result.accept(id, issue, response.StatusCode, response.Body, callErr)
	}
	response, callErr := r.client.CloseIssueWithResponse(r.api.Ctx, &generated.CloseIssueRequestOptions{
		PathParams: &generated.CloseIssuePath{ProjectID: issue.ProjectID, Ref: issue.ShortID},
		Body: &generated.CloseIssueBody{
			Actor:    &r.actor,
			Reason:   new(generated.CloseActionRequestBodyReason("done")),
			Message:  new("Completed in Muse: the tracked item " + id + " is marked done."),
			Evidence: []generated.Evidence{{Type: "external", Account: new("muse")}},
			// The daemon takes a conditional close only with this.
			RetryProtocol: new(generated.CloseActionRequestBodyRetryProtocol(api.CloseRetryProtocol)),
		},
	}, step.ifUnchanged)
	if response == nil {
		return false, cli.ExternalCLITransportError(response, callErr)
	}
	return result.accept(id, issue, response.StatusCode, response.Body, callErr)
}

// accept reports whether one item's request succeeded. A refusal of that item
// becomes a review entry and the run goes on; any other failure stops it. issue
// is nil for a create, and otherwise takes the revision the write left, which
// its next write expects.
func (r *museResult) accept(id string, issue *generated.ListGlobalIssueOut, status int, body []byte, callErr error) (bool, error) {
	var ref string
	if issue != nil {
		ref = issue.QualifiedID
	}
	if status < http.StatusBadRequest {
		if callErr == nil && issue != nil {
			var written struct {
				Issue struct {
					Revision int64 `json:"revision"`
				} `json:"issue"`
			}
			callErr = json.Unmarshal(body, &written)
			issue.Revision = written.Issue.Revision
		}
		return callErr == nil, callErr
	}
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests,
		http.StatusPreconditionFailed:
	default:
		return false, museDaemonError(cli.APIErrFromBody(status, body))
	}
	refusal := cli.APIErrFromBody(status, body)
	// Only refs are read from the refusal; the rest can quote titles.
	var data struct {
		QualifiedID string `json:"qualified_id"`
		Candidates  []struct {
			QualifiedID string `json:"qualified_id"`
		} `json:"candidates"`
	}
	_ = json.Unmarshal(refusal.Data, &data) // without data there are no refs
	review := museRow{ID: id, Issue: cmp.Or(ref, data.QualifiedID), Code: refusal.Code}
	for _, candidate := range data.Candidates {
		review.Candidates = append(review.Candidates, candidate.QualifiedID)
	}
	r.Review = append(r.Review, review)
	return false, nil
}

// museDaemonError keeps only the status and code of a failed request: Muse
// reads this output, and Kata's messages can quote other issues' titles.
func museDaemonError(failure *cli.Error) error {
	return &cli.Error{
		HTTPStatus: failure.HTTPStatus, Code: failure.Code, Kind: failure.Kind, ExitCode: failure.ExitCode,
		Message: strings.TrimSpace(fmt.Sprintf("daemon request failed: HTTP %d %s", failure.HTTPStatus, failure.Code)),
	}
}

func printMuseResult(w io.Writer, result museResult) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(w, result)
	}
	count := func(name string, n int) cli.AgentField { return cli.AgentRowField(name, strconv.Itoa(n)) }
	err := cli.WriteAgentOKLine(w, "muse-sync",
		count("applied", len(result.Applied)), count("ask", len(result.Ask)), count("check", len(result.Check)),
		count("review", len(result.Review)), count("unchanged", result.Unchanged))
	check := make([]museRow, 0, len(result.Check))
	for _, id := range result.Check {
		check = append(check, museRow{ID: id})
	}
	lists := [][]museRow{result.Applied, result.Ask, check, result.Review}
	for i, kind := range []string{"applied", "ask", "check", "review"} {
		for _, row := range lists[i] {
			if err == nil {
				err = cli.WriteAgentKVRow(w, cli.AgentRowField("result", kind), cli.AgentRowField("id", row.ID),
					cli.AgentOptionalRowField("issue", &row.Issue), cli.AgentOptionalRowField("change", &row.Change),
					cli.AgentOptionalRowField("status", &row.Status), cli.AgentOptionalRowField("code", &row.Code),
					cli.AgentRowListField("candidates", row.Candidates))
			}
		}
	}
	return err
}
