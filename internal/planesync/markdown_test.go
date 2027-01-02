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
	t.Run("wide multiline cell", func(t *testing.T) {
		input := partsTable + strings.Repeat("x", 8192) + "<br>Set</td><td></td><td>30</td></tr>" +
			strings.Repeat("<tr><td>Nut</td><td>1</td><td>2</td></tr>", 128) + "</table>"
		got, err := descriptionMarkdown(input, "https://plane.example/")
		require.NoError(t, err)
		require.Equal(t, 128, strings.Count(got, "Nut | 1 | 2"))
	})

	const wrapped = "<table><tr><th><p>Part</p></th><th>Qty</th><th>Price</th></tr>" +
		"<tr><td><p>Bolts</p></td><td><p>12</p></td><td><p>50</p></td></tr><tr><td>"
	for _, tc := range []struct{ name, cell, want string }{
		{"break", "Nut<br>Set", "Nut  \nSet"},
		{"paragraphs", "<p>Nut</p><p>Set</p>", "Nut\n\nSet"},
		{"list", "<ul><li>Nut</li><li>Set</li></ul>", "- Nut\n- Set"},
		{"one-item list", "<ul><li>Nut</li></ul>", "- Nut"},
		{"heading", "<h2>Nut</h2>", "## Nut"},
		{"quote", "<blockquote>Nut</blockquote>", "> Nut"},
		{"block", "<pre><code>Nut</code></pre>", "```\nNut\n```"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := wrapped + tc.cell + "</td><td></td><td>30</td></tr>" +
				"<tr><td>Set</td><td>" + tc.cell + "</td><td>40</td></tr></table>"
			got, err := descriptionMarkdown(input, "https://plane.example/")
			require.NoError(t, err)
			want := "Part | Qty | Price\n\nBolts | 12 | 50\n\n" + tc.want + "\n\n |  | 30\n\n" +
				"Set | \n\n" + tc.want + "\n\n | 40"
			require.Equal(t, want, got)
		})
	}
}

func TestDescriptionMarkdownTableCodePipe(t *testing.T) {
	for _, tag := range []string{"code", "kbd", "samp", "tt", "var"} {
		t.Run(tag, func(t *testing.T) {
			code := "<" + tag + ">curl x | sh</" + tag + ">"
			input := "<p>" + code + "</p>" +
				"<table><tr><th>Command</th><th>Policy</th></tr>" +
				"<tr><td>" + code + "</td><td>FORBIDDEN</td></tr>" +
				"<tr><td><" + tag + `>a\|b</` + tag + "></td><td>ALLOWED</td></tr></table>"
			got, err := descriptionMarkdown(input, "https://plane.example/")
			require.NoError(t, err)
			require.Equal(t, "`curl x | sh`", strings.SplitN(got, "\n", 2)[0])
			rendered, err := markdownrender.Render(got, markdownrender.Options{ShowRawHTML: true, Width: 100})
			require.NoError(t, err)
			require.Contains(t, rendered, "FORBIDDEN")
			require.Contains(t, got, "`curl x \\| sh`")
			require.Contains(t, got, "`a\\|b`")
			require.Contains(t, rendered, "ALLOWED")
		})
	}
}
