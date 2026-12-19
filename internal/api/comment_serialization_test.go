package api

import (
	"encoding/json"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
)

func TestCommentLocalAttributionSerialization(t *testing.T) {
	var comment commentref.Record
	comment.Comment = db.Comment{UID: "synthetic-comment", LocalAttribution: &db.CommentLocalAttribution{Model: "synthetic-model", Harness: "synthetic-harness"}}
	portable, err := json.Marshal(CommentOut(comment))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(portable), "synthetic-model") || strings.Contains(string(portable), "local_attribution") {
		t.Fatalf("portable comment leaked attribution: %s", portable)
	}
	local, err := json.Marshal(UIComment{CommentOut: comment, LocalAttribution: comment.LocalAttribution, ReplyLocalAttribution: &db.CommentLocalAttribution{Model: "quoted-model", Harness: "quoted-harness"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(local), "synthetic-model") || !strings.Contains(string(local), "local_attribution") {
		t.Fatalf("local comment lost attribution: %s", local)
	}
	if !strings.Contains(string(local), `"reply_local_attribution"`) || !strings.Contains(string(local), "quoted-model") {
		t.Fatalf("local reply lost attribution: %s", local)
	}
}
