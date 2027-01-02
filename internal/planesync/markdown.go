package planesync

import (
	"bytes"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/marker"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/strikethrough"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// descriptionMarkdown converts local content only; it never retrieves links,
// images, stylesheets or attachments. Validate URLs before the converter emits
// Markdown links, which otherwise could retain active unsafe URL schemes.
func descriptionMarkdown(input, pageURL string) (string, error) {
	return convertDescription(input, pageURL, false)
}

var markCodePipes = strings.NewReplacer(`\|`, `\|`, "|", string(marker.MarkerEscaping)+"|")

func convertDescription(input, pageURL string, legacy bool) (string, error) {
	if len(input) > maxDescriptionBytes || !utf8.ValidString(input) || strings.ContainsRune(input, '\x00') {
		return "", fmt.Errorf("plane description must be valid UTF-8 without NUL and at most 1 MiB")
	}
	markdown, err := renderDescription(input, pageURL, legacy, table.NewTablePlugin())
	if err != nil {
		return "", err
	}
	if !legacy && len(markdown) > maxDescriptionBytes {
		// Preserve existing imports. Reparse for the retry because conversion mutates the DOM.
		markdown, err = renderDescription(input, pageURL, legacy, table.NewTablePlugin(table.WithCellPaddingBehavior(table.CellPaddingBehaviorMinimal)))
		if err != nil {
			return "", err
		}
	}
	if len(markdown) > maxDescriptionBytes || !utf8.Valid(markdown) {
		return "", fmt.Errorf("plane description Markdown exceeds 1 MiB")
	}
	return strings.TrimSpace(string(markdown)), nil
}

func renderDescription(input, pageURL string, legacy bool, tablePlugin converter.Plugin) ([]byte, error) {
	doc, err := html.Parse(strings.NewReader(input))
	if err != nil {
		return nil, fmt.Errorf("cannot parse Plane description HTML")
	}
	page, err := url.Parse(pageURL)
	if err != nil {
		return nil, fmt.Errorf("invalid Plane description base URL")
	}
	type entry struct {
		node  *html.Node
		depth int
	}
	stack := []entry{{doc, 0}}
	for len(stack) > 0 {
		e := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if e.depth > 256 {
			return nil, fmt.Errorf("plane description HTML nesting exceeds 256 levels")
		}
		// Code skips normal escaping. The table plugin turns marked pipes
		// into escaped separators, and elsewhere the marker disappears.
		if !legacy && e.node.Type == html.TextNode && strings.Contains(e.node.Data, "|") {
			for parent := range e.node.Ancestors() {
				switch parent.DataAtom {
				case atom.Code, atom.Kbd, atom.Samp, atom.Tt, atom.Var:
					e.node.Data = markCodePipes.Replace(e.node.Data)
				default:
					continue
				}
				break
			}
		}
		attrs := e.node.Attr[:0]
		for _, attr := range e.node.Attr {
			if attr.Key != "href" && attr.Key != "src" {
				attrs = append(attrs, attr)
				continue
			}
			value := strings.TrimSpace(attr.Val)
			link, err := url.Parse(value)
			if err != nil || strings.IndexFunc(value, unicode.IsControl) >= 0 || link.User != nil {
				continue
			}
			switch strings.ToLower(link.Scheme) {
			case "", "https", "http", "mailto":
			default:
				continue
			}
			attr.Val = page.ResolveReference(link).String()
			attrs = append(attrs, attr)
		}
		e.node.Attr = attrs
		for child := e.node.FirstChild; child != nil; child = child.NextSibling {
			stack = append(stack, entry{child, e.depth + 1})
		}
	}
	conv := converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(), commonmark.NewCommonmarkPlugin(commonmark.WithLinkEmptyHrefBehavior(commonmark.LinkBehaviorSkip)), strikethrough.NewStrikethroughPlugin(), tablePlugin))
	if !legacy {
		conv.Register.Renderer(renderTableFallback, converter.PriorityEarly)
	}
	markdown, err := conv.ConvertNode(doc)
	if err != nil {
		return nil, fmt.Errorf("cannot convert Plane description to Markdown")
	}
	return markdown, nil
}

// The table plugin visits rows only when it falls back to plain text.
func renderTableFallback(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
	if n.DataAtom != atom.Tr {
		return converter.RenderTryNext
	}
	_, _ = w.WriteString("\n\n")
	sep := ""
	for cell := range n.ChildNodes() {
		if cell.DataAtom != atom.Td && cell.DataAtom != atom.Th {
			continue
		}
		_, _ = w.WriteString(sep)
		sep = " | "
		var buf bytes.Buffer
		ctx.RenderNodes(ctx, &buf, cell)
		content := bytes.TrimSpace(buf.Bytes())
		// Keep block content such as code fences on its own lines.
		if bytes.ContainsRune(content, '\n') || hasBlockElement(cell) {
			_, _ = w.WriteString("\n\n")
			_, _ = w.Write(content)
			_, _ = w.WriteString("\n\n")
		} else {
			_, _ = w.Write(content)
		}
	}
	_, _ = w.WriteString("\n\n")
	return converter.RenderSuccess
}

func hasBlockElement(cell *html.Node) bool {
	for node := range cell.Descendants() {
		switch node.DataAtom {
		case atom.Ul, atom.Ol, atom.Blockquote, atom.Hr, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
			return true
		}
	}
	return false
}
