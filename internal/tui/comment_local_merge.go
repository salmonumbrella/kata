package tui

import (
	"context"
	"encoding/json/v2"
	"reflect"
	"time"

	"go.kenn.io/kata/pkg/client/generated"
)

// mergeCommentLocalAttribution keeps the portable response and its selection authoritative.
func (c *Client) mergeCommentLocalAttribution(ctx context.Context, body *showIssueBody) {
	for i := range body.Comments {
		body.Comments[i].LocalAttribution = nil
		body.Comments[i].ReplyLocalAttribution = nil
	}
	uid := body.Issue.UID
	if uid == "" || len(body.Comments) == 0 {
		return
	}
	client, err := c.generatedClient()
	if err != nil {
		return
	}
	response, err := client.ReadUISnapshotWithResponse(ctx, &generated.ReadUISnapshotRequestOptions{Query: &generated.ReadUISnapshotQuery{SelectedIssueUID: &uid}})
	if err != nil || response == nil || response.StatusCode != 200 {
		return
	}
	var snapshot struct {
		Selected *struct {
			Issue *struct {
				UID string `json:"uid"`
			} `json:"issue"`
			Comments []CommentEntry `json:"comments"`
		} `json:"selected"`
	}
	if json.Unmarshal(response.Body, &snapshot) != nil || snapshot.Selected == nil || snapshot.Selected.Issue == nil || snapshot.Selected.Issue.UID != uid {
		return
	}
	mergeLocalComments(uid, body.Comments, snapshot.Selected.Comments)
}

func equalCommentTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func mergeLocalComments(issueUID string, comments, snapshot []CommentEntry) {
	portableCounts := make(map[string]int, len(comments))
	for i := range comments {
		portableCounts[comments[i].UID]++
	}
	snapshotCounts := make(map[string]int, len(snapshot))
	snapshotByUID := make(map[string]*CommentEntry, len(snapshot))
	for i := range snapshot {
		s := &snapshot[i]
		snapshotCounts[s.UID]++
		snapshotByUID[s.UID] = s
	}
	for i := range comments {
		c := &comments[i]
		c.LocalAttribution = nil
		c.ReplyLocalAttribution = nil
		if issueUID == "" || c.UID == "" || c.IssueUID != issueUID || portableCounts[c.UID] != 1 || snapshotCounts[c.UID] != 1 {
			continue
		}
		match := snapshotByUID[c.UID]
		if match != nil && match.IssueUID == issueUID && match.Author == c.Author && match.Body == c.Body && match.CreatedAt.Equal(c.CreatedAt) && equalCommentTime(match.EditedAt, c.EditedAt) {
			c.LocalAttribution = match.LocalAttribution
			if c.ProjectID != 0 && c.Reply != nil && c.Reply.ProjectID == c.ProjectID && c.Reply.UID != "" && c.Reply.Author != "" && (c.Reply.Status == "" || c.Reply.Status == "moved") && reflect.DeepEqual(c.Reply, match.Reply) {
				c.ReplyLocalAttribution = match.ReplyLocalAttribution
			}
		}
	}
}
