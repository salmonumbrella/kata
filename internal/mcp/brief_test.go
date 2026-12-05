package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/commentref"
)

func TestBriefFindingPredicateRequiresRootAndUnresolvedBacklinks(t *testing.T) {
	root := CommentSummary{}
	reply := CommentSummary{Reply: &commentref.Link{Kind: "reply"}}
	resolved := CommentSummary{Backlinks: []commentref.Link{{Kind: "confirm"}}}
	require.True(t, isBriefOpenFinding(root))
	require.False(t, isBriefOpenFinding(reply))
	require.False(t, isBriefOpenFinding(resolved))
}

func TestBriefPathWithoutWorkspaceIsUnknown(t *testing.T) {
	entry := briefPathEntry("relative.txt", "")
	require.Nil(t, entry.Exists)
}
