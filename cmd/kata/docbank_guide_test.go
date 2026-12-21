package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	katadocs "go.kenn.io/kata/docs"
)

// Commands copied from the guide must parse against the real command tree.
func TestDocbankGuideCommandsExist(t *testing.T) {
	source, err := katadocs.FS.ReadFile("guide/connect-docbank.md")
	require.NoError(t, err)
	var commands []string
	require.NoError(t, ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := node.(type) {
		case *ast.CodeSpan:
			var span strings.Builder
			for child := node.FirstChild(); child != nil; child = child.NextSibling() {
				span.Write(child.(*ast.Text).Segment.Value(source))
			}
			if command := strings.ReplaceAll(span.String(), "\n", " "); strings.HasPrefix(command, "kata ") {
				commands = append(commands, command)
			}
		case *ast.FencedCodeBlock:
			if string(node.Language(source)) == "sh" {
				for line := range strings.SplitSeq(string(node.Lines().Value(source)), "\n") {
					if command := strings.TrimSpace(line); strings.HasPrefix(command, "kata ") {
						commands = append(commands, command)
					}
				}
			}
		}
		return ast.WalkContinue, nil
	}))
	require.GreaterOrEqual(t, len(commands), 6)
	for _, command := range commands {
		require.NoError(t, validateHelpCommand(command), command)
	}
}
