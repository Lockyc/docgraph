package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// wrappedDocs is the `wrapped` check: each tracked doc outside the ignore
// layers (the set `docgraph reflow` rewrites) that Reflow would rewrite. A doc
// Reflow refuses (its words wouldn't survive) is left to the writer, so it never
// blocks a push.
func wrappedDocs(repoRoot string, tracked, globs []string) []string {
	var wrapped []string
	for _, rel := range tracked {
		if matchesIgnore(rel, globs) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		if out, err := Reflow(string(data)); err == nil && out != string(data) {
			wrapped = append(wrapped, rel)
		}
	}
	return wrapped
}

// Reflow joins hard-wrapped prose so each paragraph, list item and blockquote
// paragraph sits on one line: a wrapped line breaks grep for a phrase and turns
// a one-word edit into a reflowed paragraph. Joining a paragraph's lines is a
// soft break either way, so the rendered page is unchanged.
//
// It leaves alone everything whose line breaks mean something: frontmatter,
// fenced and indented code, headings, tables, HTML blocks, rules, link
// reference definitions and hard breaks (two trailing spaces or a backslash).
// A line it can't place as prose is kept as it is, so the worst case is a
// paragraph left wrapped, never one merged into the wrong block.
//
// The result must carry the same words in the same order as the input; if it
// doesn't, Reflow returns the input unchanged with an error, and nothing is
// written.
func Reflow(content string) (string, error) {
	lines := strings.Split(content, "\n")
	var out []string
	i := 0
	// Frontmatter: a leading --- block, kept verbatim.
	if len(lines) > 0 && strings.TrimRight(strings.TrimPrefix(lines[0], "\xef\xbb\xbf"), " \t\r") == "---" {
		for j := 1; j < len(lines); j++ {
			if strings.TrimRight(lines[j], " \t\r") == "---" {
				out = append(out, lines[:j+1]...)
				i = j + 1
				break
			}
		}
	}

	const (
		none = iota
		para
		item
		quote
	)
	cur, kind, qprefix := -1, none, ""
	fence, qfence := "", "" // the open fence run, in the body and inside a quote
	html, htmlComment := false, false
	afterBlank, inList, indentCode := true, false, false

	for ; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if fence != "" {
			out = append(out, line)
			if run, info, ok := fenceMarker(line); ok && info == "" && run[0] == fence[0] && len(run) >= len(fence) {
				fence = ""
			}
			continue
		}
		if htmlComment {
			out = append(out, line)
			if strings.Contains(line, "-->") {
				htmlComment, html = false, false
			}
			continue
		}
		if trimmed == "" {
			out = append(out, line)
			cur, kind = -1, none
			afterBlank, html = true, false
			continue
		}
		if html {
			out = append(out, line)
			continue
		}
		indent := leadingIndent(line)
		if indentCode {
			if indent >= 4 {
				out = append(out, line)
				afterBlank = false
				continue
			}
			indentCode = false
		}
		wasAfterBlank := afterBlank
		afterBlank = false

		if run, _, ok := fenceMarker(line); ok {
			fence = run
			out = append(out, line)
			cur, kind = -1, none
			continue
		}
		if wasAfterBlank && !inList && indent >= 4 {
			indentCode = true
			out = append(out, line)
			cur, kind = -1, none
			continue
		}
		if htmlBlockStart(trimmed, cur >= 0 && (kind == para || kind == item)) {
			html = true
			htmlComment = strings.HasPrefix(trimmed, "<!--") && !strings.Contains(trimmed, "-->")
			out = append(out, line)
			cur, kind = -1, none
			continue
		}
		if isReflowBreaker(trimmed) {
			out = append(out, line)
			cur, kind = -1, none
			continue
		}
		if m := quoteRe.FindStringSubmatch(line); m != nil {
			prefix, body := m[1], m[2]
			bt := strings.TrimSpace(body)
			if qfence != "" {
				out = append(out, line)
				if run, info, ok := fenceMarker(bt); ok && info == "" && run[0] == qfence[0] && len(run) >= len(qfence) {
					qfence = ""
				}
				continue
			}
			if run, _, ok := fenceMarker(bt); ok {
				qfence = run
				out = append(out, line)
				cur, kind = -1, none
				continue
			}
			if bt == "" || isReflowBreaker(bt) || listItemRe.MatchString(body) || htmlBlockStart(bt, cur >= 0 && kind == quote) {
				out = append(out, line)
				cur, kind = -1, none
				continue
			}
			if cur >= 0 && kind == quote && strings.ReplaceAll(prefix, " ", "") == strings.ReplaceAll(qprefix, " ", "") && !hardBreak(out[cur]) {
				out[cur] = strings.TrimRight(out[cur], " \t") + " " + bt
				continue
			}
			out = append(out, line)
			cur, kind, qprefix = len(out)-1, quote, prefix
			continue
		}
		if listItemRe.MatchString(line) {
			out = append(out, line)
			cur, kind = len(out)-1, item
			inList = true
			continue
		}
		// Plain text: a continuation of the open paragraph or item, or a new paragraph.
		if cur >= 0 && (kind == para || kind == item) && !hardBreak(out[cur]) {
			out[cur] = strings.TrimRight(out[cur], " \t") + " " + trimmed
			continue
		}
		if wasAfterBlank && indent == 0 {
			inList = false
		}
		out = append(out, line)
		cur, kind = len(out)-1, para
	}

	result := strings.Join(out, "\n")
	if !sameWords(content, result) {
		return content, fmt.Errorf("reflow would change the words, so the file is left as it is")
	}
	return result, nil
}

var (
	listItemRe = regexp.MustCompile(`^\s*([-*+]|\d{1,9}[.)])(\s+|$)`)
	quoteRe    = regexp.MustCompile(`^(\s*(?:>\s?)+)(.*)$`)
	headingRe  = regexp.MustCompile(`^#{1,6}(\s|$)`)
	ruleRe     = regexp.MustCompile(`^([-*_])(\s*[-*_])*\s*$`)
	linkDefRe  = regexp.MustCompile(`^\[[^\]]+\]:\s`)
)

// isReflowBreaker reports a trimmed line that stands alone: never joined to
// the line before it, and never the start of a paragraph the next line joins.
func isReflowBreaker(t string) bool {
	return headingRe.MatchString(t) || strings.HasPrefix(t, "|") || ruleRe.MatchString(t) ||
		setextRe.MatchString(t) || linkDefRe.MatchString(t)
}

var (
	htmlBlockTagRe = regexp.MustCompile(`(?i)^</?(address|article|aside|base|basefont|blockquote|body|caption|center|col|colgroup|dd|details|dialog|dir|div|dl|dt|fieldset|figcaption|figure|footer|form|frame|frameset|h[1-6]|head|header|hr|html|iframe|legend|li|link|main|menu|menuitem|nav|noframes|ol|optgroup|option|p|param|pre|script|search|section|style|summary|table|tbody|td|textarea|tfoot|th|thead|title|tr|track|ul)(\s|/?>|$)`)
	htmlLoneTagRe  = regexp.MustCompile(`^(<[A-Za-z][A-Za-z0-9-]*(\s[^<>]*)?/?>|</[A-Za-z][A-Za-z0-9-]*\s*>)$`)
)

// htmlBlockStart reports a trimmed line that opens a CommonMark HTML block: a
// comment, a processing or declaration line, or a block-level tag, which may
// interrupt a paragraph; or, outside a paragraph, a lone complete tag. Any other
// line starting with < (an autolink, a <placeholder>) is prose.
func htmlBlockStart(t string, interrupting bool) bool {
	if strings.HasPrefix(t, "<!--") || strings.HasPrefix(t, "<?") || strings.HasPrefix(t, "<!") || htmlBlockTagRe.MatchString(t) {
		return true
	}
	return !interrupting && htmlLoneTagRe.MatchString(t)
}

// hardBreak reports a line that ends in a Markdown hard break.
func hardBreak(l string) bool {
	return strings.HasSuffix(l, "  ") || strings.HasSuffix(l, "\\")
}

// leadingIndent counts leading columns, a tab as four.
func leadingIndent(l string) int {
	n := 0
	for _, r := range l {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

// sameWords reports whether a and b carry the same words in the same order,
// ignoring the blockquote markers a join drops.
func sameWords(a, b string) bool {
	words := func(s string) []string {
		var w []string
		for _, l := range strings.Split(s, "\n") {
			if m := quoteRe.FindStringSubmatch(l); m != nil {
				l = m[2]
			}
			w = append(w, strings.Fields(l)...)
		}
		return w
	}
	wa, wb := words(a), words(b)
	if len(wa) != len(wb) {
		return false
	}
	for k := range wa {
		if wa[k] != wb[k] {
			return false
		}
	}
	return true
}
