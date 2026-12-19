package main

import (
	"context"
	"encoding/json/v2"
	"reflect"

	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// mergeShowLocalAttribution never changes the portable response or its selection.
func mergeShowLocalAttribution(ctx context.Context, client *kataclient.Client, show *showResponseForCLI) {
	for i := range show.Comments {
		show.Comments[i].LocalAttribution = nil
		show.Comments[i].ReplyLocalAttribution = nil
	}
	uid := show.Issue.UID
	if uid == "" || len(show.Comments) == 0 {
		return
	}
	response, err := client.ReadUISnapshotWithResponse(ctx, &generated.ReadUISnapshotRequestOptions{Query: &generated.ReadUISnapshotQuery{SelectedIssueUID: &uid}})
	if err != nil || response == nil || response.StatusCode != 200 {
		return
	}
	var snapshot struct {
		Selected *struct {
			State string `json:"state"`
			Issue *struct {
				UID string `json:"uid"`
			} `json:"issue"`
			Comments []cliShowComment `json:"comments"`
		} `json:"selected"`
	}
	if json.Unmarshal(response.Body, &snapshot) != nil || snapshot.Selected == nil || snapshot.Selected.Issue == nil || snapshot.Selected.Issue.UID != uid {
		return
	}
	mergeShowComments(uid, show.Comments, snapshot.Selected.Comments)
}

func mergeShowComments(issueUID string, comments, snapshot []cliShowComment) {
	portableCounts := make(map[string]int, len(comments))
	for i := range comments {
		portableCounts[comments[i].UID]++
	}
	// A nil map value marks a duplicate UID, which must fail closed.
	index := make(map[string]*cliShowComment, len(snapshot))
	for i := range snapshot {
		s := &snapshot[i]
		if _, exists := index[s.UID]; exists {
			index[s.UID] = nil
		} else {
			index[s.UID] = s
		}
	}
	for i := range comments {
		c := &comments[i]
		c.LocalAttribution = nil
		c.ReplyLocalAttribution = nil
		if issueUID == "" || c.UID == "" || c.IssueUID != issueUID || portableCounts[c.UID] != 1 {
			continue
		}
		match := index[c.UID]
		if match != nil && match.IssueUID == issueUID && match.Author == c.Author && match.Body == c.Body && match.CreatedAt == c.CreatedAt && match.EditedAt == c.EditedAt {
			c.LocalAttribution = match.LocalAttribution
			if c.ProjectID != 0 && c.Reply != nil && c.Reply.ProjectID == c.ProjectID && c.Reply.UID != "" && c.Reply.Author != "" && (c.Reply.Status == "" || c.Reply.Status == "moved") && reflect.DeepEqual(c.Reply, match.Reply) {
				c.ReplyLocalAttribution = match.ReplyLocalAttribution
			}
		}
	}
}
