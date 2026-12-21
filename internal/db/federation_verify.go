package db

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

// ErrFederationRepairRequiresGroup prevents partial ownership or link repair.
var ErrFederationRepairRequiresGroup = errors.New("federation verification requires the entire binding group")

// FederationVerification describes drift observed before any requested repair.
// Drift contains table names only, never event payloads or issue content.
type FederationVerification struct {
	Projects []string `json:"projects"`
	Drift    []string `json:"drift"`
	Repaired bool     `json:"repaired"`
}

// FederationVerifier binds the transactional comparison to native history
// readers, collision resolution and relay-aware link reconciliation.
type FederationVerifier struct {
	Group  func(context.Context, *sql.Tx, int64) ([]int64, error)
	Events func(context.Context, *sql.Tx, int64) ([]FoldEvent, error)
	Issues func(context.Context, *sql.Tx, int64, FoldProjection) (bool, error)
	Reset  func(context.Context, Transaction, string) error
	Links  func(context.Context, *sql.Tx, []int64, []int64) (FederationLinkVerification, error)
	Scan   func(*sql.Rows) ([]FoldEvent, error)
	Apply  func(context.Context, *sql.Tx, int64, bool, []string, *CronReplayValidator) error
}

// Compare checks the authorized projection in one snapshot. A repair must
// run in a fenced writer transaction and converge before it can commit.
func (v FederationVerifier) Compare(ctx context.Context, tx *sql.Tx, projectID int64, group, repair bool, authorize func(context.Context, int64) error) (FederationVerification, error) {
	var empty FederationVerification
	if authorize == nil {
		return empty, errors.New("federation verification requires project authorization")
	}
	if err := authorize(ctx, projectID); err != nil {
		return empty, err
	}
	members, err := v.Group(ctx, tx, projectID)
	if err != nil {
		return empty, err
	}
	if !slices.Contains(members, projectID) {
		return empty, ErrNotFound
	}
	// A sibling can replace a local parent. Authorize its history even
	// when the comparison itself is restricted to one project's rows.
	for _, id := range members {
		if id != projectID {
			if err := authorize(ctx, id); err != nil {
				return empty, err
			}
		}
	}
	ids := []int64{projectID}
	if group {
		ids = members
	}
	report := FederationVerification{Drift: []string{}}
	var stale derivedDrift
	projectUIDs := make(map[int64]string, len(ids))
	for _, id := range ids {
		var name, uid, metadata, hubUID string
		if err := tx.QueryRowContext(ctx, `SELECT p.name,p.uid,p.metadata,b.hub_project_uid
FROM projects p JOIN federation_bindings b ON b.project_id=p.id WHERE p.id=$1`, id).Scan(&name, &uid, &metadata, &hubUID); err != nil {
			return empty, err
		}
		report.Projects = append(report.Projects, name)
		projectUIDs[id] = uid
		if err := stale.checkFolds(ctx, tx, id, v.Scan); err != nil {
			return empty, err
		}
		if err := stale.checkSources(ctx, tx, id); err != nil {
			return empty, err
		}
		events, err := v.Events(ctx, tx, id)
		if err != nil {
			return empty, err
		}
		for _, event := range events {
			if err := ValidateFederationEntries(event.Type, event.UID, event.Payload); err != nil {
				return empty, err
			}
		}
		fold := FoldEvents(events)
		moves := IndexFederatedMoveEvents(events)
		decisions, destinations, err := PlanFederatedMovedIssues(ctx, tx, moves, fold, id)
		if err != nil {
			return empty, err
		}
		for _, move := range decisions {
			// A cold replica has no holder row. RehomeFederatedMovedIssues
			// still emits a reset at the last move's declared source.
			if repair && !move.Exists && move.Active && move.Joined {
				from, _ := StringValue(PayloadMap(moves.Moves[move.IssueUID].Payload)["from_project_uid"])
				var sourceID int64
				err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, from).Scan(&sourceID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return empty, err
				}
				if err != nil || !slices.Contains(ids, sourceID) || !slices.Contains(ids, move.TargetID) {
					return empty, ErrFederationRepairRequiresGroup
				}
			}
			if move.SourceID != move.TargetID && move.Exists {
				if !slices.Contains(ids, move.SourceID) || !slices.Contains(ids, move.TargetID) {
					return empty, ErrFederationRepairRequiresGroup
				}
				report.Drift = append(report.Drift, "issues")
			}
		}
		if repair {
			for _, target := range destinations {
				if !slices.Contains(ids, target) {
					return empty, ErrFederationRepairRequiresGroup
				}
			}
		}
		RestrictFoldProject(&fold, uid)
		if want := fold.ProjectMetadata[hubUID]; len(want) > 0 && string(want) != metadata {
			report.Drift = append(report.Drift, "projects")
		}
		matches, err := v.Issues(ctx, tx, id, fold)
		if err != nil {
			return empty, err
		}
		if !matches {
			report.Drift = append(report.Drift, "issues")
		}
		if err := report.compareDiscussion(ctx, tx, id, fold); err != nil {
			return empty, err
		}
	}
	links, err := v.Links(ctx, tx, members, ids)
	if err != nil {
		return empty, err
	}
	if !links.Matches {
		report.Drift = append(report.Drift, "links")
	}
	if len(ids) == len(members) {
		if err := stale.checkGroup(ctx, tx, ids, links); err != nil {
			return empty, err
		}
	}
	visible := len(report.Drift) > 0
	report.Drift = append(report.Drift, stale.tables...)
	slices.Sort(report.Drift)
	report.Drift = slices.Compact(report.Drift)
	if !repair || len(report.Drift) == 0 {
		return report, nil
	}
	// Both backends may reconcile every sibling's links during pruning.
	if len(members) != len(ids) {
		return empty, ErrFederationRepairRequiresGroup
	}
	if err := stale.discard(ctx, tx, ids); err != nil {
		return empty, err
	}
	for _, id := range ids {
		// An empty accepted set skips cron replay. A nil set would rebuild
		// cron definitions and runs that this comparison does not inspect.
		if err := v.Apply(ctx, tx, id, true, []string{}, nil); err != nil {
			return empty, err
		}
	}
	after, err := v.Compare(ctx, tx, projectID, group, false, authorize)
	if err != nil {
		return empty, err
	}
	if !slices.Equal(after.Projects, report.Projects) || len(after.Drift) != 0 {
		return empty, errors.New("federation repair did not converge")
	}
	if visible {
		// Reserve a new local UI cursor without adding portable history.
		// The stores merge this attempt's capture only after commit.
		for _, id := range ids {
			uid := projectUIDs[id]
			if err := v.Reset(ctx, tx, uid); err != nil {
				return empty, err
			}
			var cursor int64
			if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, AttributionUIResetMetadataPrefix+uid).Scan(&cursor); err != nil {
				return empty, err
			}
			CommitFederationMoveResets(ctx, []FederationProjectReset{{ProjectID: id, EventID: cursor}})
		}
	}
	report.Repaired = true
	return report, nil
}

func (r *FederationVerification) compareDiscussion(ctx context.Context, tx *sql.Tx, id int64, fold FoldProjection) error {
	rows, err := tx.QueryContext(ctx, `SELECT c.uid,i.uid,c.author,c.body,CAST(c.created_at AS TEXT),
COALESCE(c.teammate,''), COALESCE(c.reply_to_uid,''), COALESCE(c.reply_kind,''), COALESCE(CAST(c.edited_at AS TEXT),'')
FROM comments c JOIN issues i ON i.id=c.issue_id WHERE i.project_id=$1`, id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	count := 0
	matches := true
	for rows.Next() {
		count++
		var c FoldComment
		if err := rows.Scan(&c.UID, &c.IssueUID, &c.Author, &c.Body, &c.CreatedAt, &c.Teammate, &c.ReplyToUID, &c.ReplyKind, &c.EditedAt); err != nil {
			return err
		}
		want, ok := fold.Comments[c.UID]
		if strings.TrimSpace(want.Author) == "" {
			want.Author = "federation"
		}
		if want.CreatedAt == "" {
			want.CreatedAt = "1970-01-01T00:00:00.000Z"
		}
		if !ok || c.IssueUID != want.IssueUID || c.Author != want.Author || c.Body != want.Body ||
			c.Teammate != want.Teammate || c.ReplyToUID != want.ReplyToUID || c.ReplyKind != want.ReplyKind ||
			!SameFederatedTimestamp(c.CreatedAt, want.CreatedAt) || !SameFederatedTimestamp(c.EditedAt, want.EditedAt) {
			matches = false
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !matches || count != len(fold.Comments) {
		r.Drift = append(r.Drift, "comments")
	}
	labels, err := tx.QueryContext(ctx, `SELECT i.uid,l.label FROM issue_labels l JOIN issues i ON i.id=l.issue_id WHERE i.project_id=$1`, id)
	if err != nil {
		return err
	}
	defer func() { _ = labels.Close() }()
	count, matches = 0, true
	for labels.Next() {
		count++
		var key FoldLabelKey
		if err := labels.Scan(&key.IssueUID, &key.Label); err != nil {
			return err
		}
		if !fold.Labels[key].Present {
			matches = false
		}
	}
	if err := labels.Err(); err != nil {
		return err
	}
	if !matches || count != len(fold.PresentLabels()) {
		r.Drift = append(r.Drift, "issue_labels")
	}
	return nil
}

// FederationLinksMatch checks the same physical ordering used by both stores.
// A missing endpoint defers an edge until both snapshots have arrived.
func FederationLinksMatch(fold FoldProjection, ids map[string]int64, count int, match func(FoldLinkKey, int64, int64, string, string) bool) bool {
	for _, edge := range fold.PresentLinks() {
		key := edge.Key
		from, to := ids[key.FromUID], ids[key.ToUID]
		if from == 0 || to == 0 {
			continue
		}
		if key.Type == "related" && from > to {
			from, to = to, from
			key.FromUID, key.ToUID = key.ToUID, key.FromUID
		}
		author := edge.State.Author
		if strings.TrimSpace(author) == "" {
			author = "federation"
		}
		if !match(key, from, to, author, edge.State.CreatedAt) {
			return false
		}
		count--
	}
	return count == 0
}
