package main

import (
	"io"
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// htmlToMarkdown flattens an HTML document into grep-friendly Markdown-ish
// text for an assistant to search: headings become "#" lines (so `grep '^#'`
// is a table of contents), <pre> blocks become fenced code, list items become
// "- " lines, and markup, scripts, styles and navigation are dropped.
//
// The Zig language reference is ~1 MB of HTML and the release notes ~200 KB;
// as text they are less than half that, and a grep hit is a readable line
// instead of a fragment between tags. It is a best-effort converter for these
// documents, not a general HTML renderer.
func htmlToMarkdown(r io.Reader) string {
	z := html.NewTokenizer(r)
	var b strings.Builder
	skip := 0       // depth inside elements whose text is dropped
	pre := 0        // depth inside <pre>
	inCode := false // inside inline <code> (outside <pre>)
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return tidyMarkdown(b.String())
		case html.TextToken:
			if skip > 0 {
				continue
			}
			text := string(z.Text())
			if pre == 0 {
				text = collapseSpace(text)
			}
			b.WriteString(text)
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := string(name)
			start := tt != html.EndTagToken
			switch tag {
			case "script", "style", "head", "nav", "noscript", "svg":
				if tt == html.StartTagToken {
					skip++
				} else if tt == html.EndTagToken && skip > 0 {
					skip--
				}
				continue
			}
			if skip > 0 {
				continue
			}
			switch tag {
			case "h1", "h2", "h3", "h4", "h5", "h6":
				if start {
					b.WriteString("\n\n" + strings.Repeat("#", int(tag[1]-'0')) + " ")
				} else {
					b.WriteString("\n\n")
				}
			case "pre":
				if start {
					pre++
					b.WriteString("\n\n```\n")
				} else if pre > 0 {
					pre--
					b.WriteString("\n```\n\n")
				}
			case "code":
				if pre == 0 && start != inCode {
					inCode = start
					b.WriteString("`")
				}
			case "li":
				if start {
					b.WriteString("\n- ")
				}
			case "br":
				b.WriteString("\n")
			case "p", "div", "section", "article", "ul", "ol", "dl", "dt", "dd", "table", "tr", "blockquote", "figure", "figcaption", "header", "footer":
				b.WriteString("\n\n")
			case "td", "th":
				if start {
					b.WriteString(" | ")
				}
			}
		}
	}
}

var (
	spaceRun   = regexp.MustCompile(`[ \t\r\n]+`)
	blankLines = regexp.MustCompile(`\n{3,}`)
)

func collapseSpace(s string) string { return spaceRun.ReplaceAllString(s, " ") }

// tidyMarkdown trims each line outside code fences and collapses blank runs.
func tidyMarkdown(s string) string {
	lines := strings.Split(s, "\n")
	fenced := false
	for i, ln := range lines {
		if strings.HasPrefix(ln, "```") {
			fenced = !fenced
			continue
		}
		if !fenced {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "#") {
				ln = strings.TrimSpace(strings.TrimSuffix(ln, "§")) // heading anchor links
			}
			lines[i] = ln
		} else {
			lines[i] = strings.TrimRight(ln, " \t\r")
		}
	}
	return strings.TrimSpace(blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")) + "\n"
}
