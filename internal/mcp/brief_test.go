package mcpserver

import (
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
	require.False(t, isBriefOpenFinding(CommentSummary{}))
}

func TestBriefHasNamedOutputSchema(t *testing.T) {
	var output BriefOutput
	require.Equal(t, "packet", reflect.TypeOf(output).Field(0).Tag.Get("json"))
}

func TestBriefPathWithoutWorkspaceIsUnknown(t *testing.T) {
	entry := briefPathEntry("relative.txt", "")
	require.Nil(t, entry.Exists)
}
