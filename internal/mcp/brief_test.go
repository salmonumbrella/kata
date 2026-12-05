package mcpserver

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/commentref"
)

func TestBriefFindingPredicateRequiresRootAndUnresolvedBacklinks(t *testing.T) {
	root := CommentSummary{Backlinks: []commentref.Link{{Kind: "reply"}}}
	reply := CommentSummary{Reply: &commentref.Link{Kind: "reply"}}
	resolved := CommentSummary{Backlinks: []commentref.Link{{Kind: "confirm"}}}
	require.True(t, isBriefOpenFinding(root))
	require.False(t, isBriefOpenFinding(reply))
	require.False(t, isBriefOpenFinding(resolved))
	require.True(t, isBriefOpenFinding(CommentSummary{}))
}

func TestBriefHasNamedOutputSchema(t *testing.T) {
	var output BriefOutput
	typeOf := reflect.TypeOf(output)
	require.Equal(t, "project", typeOf.Field(0).Tag.Get("json"))
	require.Equal(t, "issue", typeOf.Field(1).Tag.Get("json"))
	require.Equal(t, "context", typeOf.Field(5).Tag.Get("json"))
}

func TestBriefOutputSerializesFlat(t *testing.T) {
	raw, err := json.Marshal(BriefOutput{Project: ProjectIdentity{Name: "demo"}, Issue: IssueDetail{IssueSummary: IssueSummary{UID: "u", Ref: "r", QualifiedRef: "p#r", Owner: stringPtr("owner"), Priority: int64Ptr(2), Title: "title"}, Labels: []string{"label"}}, Guidance: "guide"})
	require.NoError(t, err)
	require.Contains(t, string(raw), `"project"`)
	require.Contains(t, string(raw), `"guidance"`)
	require.NotContains(t, string(raw), `"packet"`)
	require.Contains(t, string(raw), `"uid":"u"`)
	require.Contains(t, string(raw), `"qualified_ref":"p#r"`)
	require.Contains(t, string(raw), `"owner":"owner"`)
	require.Contains(t, string(raw), `"priority":2`)
	require.Contains(t, string(raw), `"labels":["label"]`)
}

func stringPtr(v string) *string { return &v }

func int64Ptr(v int64) *int64 { return &v }

func TestBriefPathWithoutWorkspaceIsUnknown(t *testing.T) {
	entry := briefPathEntry("relative.txt", "")
	require.Nil(t, entry.Exists)
}
