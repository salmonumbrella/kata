package main

import (
	"testing"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
)

func TestMergeShowReplyAttribution(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "model", Harness: "agent"}
	reply := &commentref.Link{UID: "target", IssueUID: "other", ProjectID: 1, Author: "author", Body: "body"}
	base := cliShowComment{UID: "comment", IssueUID: "issue", ProjectID: 1, Reply: reply}
	snapshot := base
	snapshot.ReplyLocalAttribution = label
	comments := []cliShowComment{base}
	mergeShowComments("issue", comments, []cliShowComment{snapshot})
	if comments[0].ReplyLocalAttribution != label {
		t.Fatal("matching reply omitted")
	}
	changed := *reply
	changed.Body = "changed"
	snapshot.Reply = &changed
	mergeShowComments("issue", comments, []cliShowComment{snapshot})
	if comments[0].ReplyLocalAttribution != nil {
		t.Fatal("changed reply attributed")
	}
	changed = *reply
	changed.ProjectID = 2
	comments[0].Reply = &changed
	snapshot.Reply = &changed
	mergeShowComments("issue", comments, []cliShowComment{snapshot})
	if comments[0].ReplyLocalAttribution != nil {
		t.Fatal("cross-project reply attributed")
	}
}

func TestMergeShowCommentsGuarded(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "example", Harness: "agent", MatchedBy: "window"}
	base := cliShowComment{UID: "comment", IssueUID: "issue", Author: "author", Body: "body", CreatedAt: "time"}
	snapshot := base
	snapshot.LocalAttribution = label
	comments := []cliShowComment{base}
	mergeShowComments("issue", comments, []cliShowComment{snapshot})
	if comments[0].LocalAttribution != label {
		t.Fatal("matching comment omitted")
	}
	for _, other := range []cliShowComment{
		{UID: "comment", IssueUID: "other", Author: "author", Body: "body", CreatedAt: "time", LocalAttribution: label},
		{UID: "comment", IssueUID: "issue", Author: "author", Body: "changed", CreatedAt: "time", LocalAttribution: label},
	} {
		mergeShowComments("issue", comments, []cliShowComment{other})
		if comments[0].LocalAttribution != nil {
			t.Fatal("mismatched comment attributed")
		}
	}
	mergeShowComments("issue", comments, []cliShowComment{snapshot, snapshot})
	if comments[0].LocalAttribution != nil {
		t.Fatal("ambiguous comment attributed")
	}
}

func TestShowLocalContribution(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "model-x", Harness: "agent", MatchedBy: "window"}
	for _, tc := range []struct {
		teammate string
		label    *db.CommentLocalAttribution
		want     string
	}{
		{"", nil, ""},
		{"agent", nil, "agent"},
		{"", label, "model-x (agent)"},
		{"agent", label, "model-x (agent)"},
		{"worker", label, "worker · model-x (agent)"},
	} {
		if got := showLocalContribution(tc.teammate, tc.label); got != tc.want {
			t.Errorf("contribution(%q, %v) = %q, want %q", tc.teammate, tc.label, got, tc.want)
		}
	}
}

func TestMergeShowCommentsRejectsCrossIssue(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "model-x", Harness: "agent", MatchedBy: "window"}
	comment := cliShowComment{UID: "comment", IssueUID: "other", Author: "author", Body: "body", CreatedAt: "time", LocalAttribution: label}
	comments := []cliShowComment{comment}
	mergeShowComments("selected", comments, []cliShowComment{comment})
	if comments[0].LocalAttribution != nil {
		t.Fatal("cross-issue comment attributed without an authorized source")
	}
}

func TestMergeShowCommentsRejectsDuplicatePortableUID(t *testing.T) {
	label := &db.CommentLocalAttribution{Model: "synthetic"}
	comment := cliShowComment{UID: "comment", IssueUID: "issue", Author: "author", Body: "body", CreatedAt: "time", LocalAttribution: label}
	comments := []cliShowComment{comment, comment}
	mergeShowComments("issue", comments, []cliShowComment{comment})
	for _, c := range comments {
		if c.LocalAttribution != nil {
			t.Fatal("ambiguous portable comment attributed")
		}
	}
}
