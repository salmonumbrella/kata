package planesync

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/markdownrender"
)

func TestDescriptionMarkdownPreservesRichContent(t *testing.T) {
	input := "<p>Text &amp; Unicode café.</p><ol><li>First<ul><li>Nested</li></ul></li></ol><blockquote>Quote</blockquote><p><del>Old</del><img src=\"/image.png\" alt=\"Diagram\"></p><table><tr><th>Key</th><th>Value</th></tr><tr><td>example</td><td>42</td></tr></table><p><a href=\"../other\">Relative</a></p><script>unsafe code</script>"
	got, err := descriptionMarkdown(input, "https://plane.example/example-workspace/projects/example/issues/example/")
	require.NoError(t, err)
	for _, text := range []string{"Unicode café", "First", "Nested", "> Quote", "~~Old~~", "![Diagram](https://plane.example/image.png)", "Key", "Value", "example", "42", "[Relative](https://plane.example/example-workspace/projects/example/issues/other)"} {
		require.Contains(t, got, text)
	}
	require.NotContains(t, got, "unsafe code")
}

func TestDescriptionRejectsExpansionAndMalformedText(t *testing.T) {
	for _, input := range []string{strings.Repeat("*", 600000), "<p>\x00</p>", "<p>\xff</p>", strings.Repeat("<div>", 300) + "Deep" + strings.Repeat("</div>", 300)} {
		_, err := descriptionMarkdown(input, "https://plane.example/")
		require.Error(t, err)
	}
}

const partsTable = "<table><tr><th>Part</th><th>Qty</th><th>Price</th></tr>" +
	"<tr><td>Bolts</td><td>12</td><td>50</td></tr><tr><td>"

func TestDescriptionMarkdownTableCells(t *testing.T) {
	for _, tc := range []struct{ name, cell, want string }{
		{"break", "Nut<br>Set", "Nut <br />Set"},
		{"paragraphs", "<p>Nut</p><p>Set</p>", "Nut<br /><br /><br /><br />Set"},
		{"list", "<ul><li>Nut</li></ul>", "- Nut"},
		{"block", "<pre><code>Nut</code></pre>", "```\nNut\n```"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := descriptionMarkdown(partsTable+tc.cell+"</td><td></td><td>30</td></tr></table>", "https://plane.example/")
			require.NoError(t, err)
			if tc.name == "list" || tc.name == "block" {
				require.Equal(t, "Part | Qty | Price\n\nBolts | 12 | 50\n\n"+tc.want+"\n\n |  | 30", got)
				return
			}
			lines := strings.Split(got, "\n")
			require.Len(t, lines, 4)
			require.Regexp(t, `^\|-+\|-+\|-+\|$`, lines[1])
			require.Equal(t, "| Bolts | 12 | 50 |", strings.Join(strings.Fields(lines[2]), " "))
			require.Equal(t, "| "+tc.want+" | | 30 |", strings.Join(strings.Fields(lines[3]), " "))
		})
	}
}

func TestDescriptionMarkdownTableCodePipe(t *testing.T) {
	const input = "<p><code>curl x | sh</code></p>" +
		"<table><tr><th>Command</th><th>Policy</th></tr>" +
		"<tr><td><code>curl x | sh</code></td><td>FORBIDDEN</td></tr></table>"
	got, err := descriptionMarkdown(input, "https://plane.example/")
	require.NoError(t, err)
	require.Equal(t, "`curl x | sh`", strings.SplitN(got, "\n", 2)[0])
	rendered, err := markdownrender.Render(got, markdownrender.Options{ShowRawHTML: true, Width: 100})
	require.NoError(t, err)
	require.Contains(t, rendered, "FORBIDDEN")
	require.Contains(t, got, "`curl x \\| sh`")
}
