package tui

import (
	"testing"
	"time"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
)

func TestMergeLocalReplyAttribution(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "model", Harness: "agent"}
	reply := &commentref.Link{UID: "target", IssueUID: "other", ProjectID: 1, Author: "author", Body: "body"}
	base := CommentEntry{UID: "comment", IssueUID: "issue", ProjectID: 1, Reply: reply}
	snapshot := base
	snapshot.ReplyLocalAttribution = label
	comments := []CommentEntry{base}
	mergeLocalComments("issue", comments, []CommentEntry{snapshot})
	if comments[0].ReplyLocalAttribution != label {
		t.Fatal("matching reply omitted")
	}
	changed := *reply
	changed.Body = "changed"
	snapshot.Reply = &changed
	mergeLocalComments("issue", comments, []CommentEntry{snapshot})
	if comments[0].ReplyLocalAttribution != nil {
		t.Fatal("changed reply attributed")
	}
	changed = *reply
	changed.ProjectID = 2
	comments[0].Reply = &changed
	snapshot.Reply = &changed
	mergeLocalComments("issue", comments, []CommentEntry{snapshot})
	if comments[0].ReplyLocalAttribution != nil {
		t.Fatal("cross-project reply attributed")
	}
}

func TestMergeLocalCommentsGuarded(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "model", Harness: "agent", MatchedBy: "window"}
	base := CommentEntry{UID: "comment", IssueUID: "issue", Author: "author", Body: "body", CreatedAt: time.Unix(1, 0)}
	snapshot := base
	snapshot.LocalAttribution = label
	for _, tc := range []struct {
		name  string
		local []CommentEntry
		want  bool
	}{
		{"match", []CommentEntry{snapshot}, true},
		{"missing", nil, false},
		{"duplicate", []CommentEntry{snapshot, snapshot}, false},
		{"cross issue", []CommentEntry{{UID: "comment", IssueUID: "other", Author: "author", Body: "body", CreatedAt: base.CreatedAt, LocalAttribution: label}}, false},
		{"changed", []CommentEntry{{UID: "comment", IssueUID: "issue", Author: "author", Body: "changed", CreatedAt: base.CreatedAt, LocalAttribution: label}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comments := []CommentEntry{base}
			mergeLocalComments("issue", comments, tc.local)
			if (comments[0].LocalAttribution != nil) != tc.want {
				t.Fatal("unexpected attribution")
			}
		})
	}
}

func TestMergeLocalCommentsDuplicatePortable(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "synthetic"}
	base := CommentEntry{UID: "same", IssueUID: "issue", Author: "author", Body: "body", CreatedAt: time.Unix(1, 0), LocalAttribution: label}
	comments := []CommentEntry{base, base}
	mergeLocalComments("issue", comments, []CommentEntry{base})
	for i := range comments {
		if comments[i].LocalAttribution != nil {
			t.Fatal("duplicate portable UID retained attribution")
		}
	}
}

func TestMergeLocalCommentsNoComments(t *testing.T) {
	body := &showIssueBody{}
	body.Issue.UID = "issue"
	var client *Client
	client.mergeCommentLocalAttribution(t.Context(), body)
}
