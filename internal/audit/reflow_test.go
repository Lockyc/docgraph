package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReflow(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"paragraph", "one two\nthree four\n", "one two three four\n"},
		{"two paragraphs", "a\nb\n\nc\nd\n", "a b\n\nc d\n"},
		{"list item with indented continuation", "- first\n  more\n- second\n", "- first more\n- second\n"},
		{"ordered item", "1. one\n   two\n2) three\n", "1. one two\n2) three\n"},
		{"nested item stays its own line", "- a\n  b\n  - c\n    d\n", "- a b\n  - c d\n"},
		{"lazy continuation", "- a\nb\n", "- a b\n"},
		{"blockquote", "> one\n> two\n>\n> three\n", "> one two\n>\n> three\n"},
		{"heading never joins", "# Title\nbody\nmore\n", "# Title\nbody more\n"},
		{"fence untouched", "text\nmore\n```\ncode\nline\n```\nafter\nthis\n", "text more\n```\ncode\nline\n```\nafter this\n"},
		{"tilde fence", "~~~\na\nb\n~~~\n", "~~~\na\nb\n~~~\n"},
		{"indented code after a blank", "para\n\n    code\n    line\n\nnext\n", "para\n\n    code\n    line\n\nnext\n"},
		{"indented continuation is prose", "para\n    still para\n", "para still para\n"},
		{"table untouched", "| a | b |\n|---|---|\n| 1 | 2 |\n", "| a | b |\n|---|---|\n| 1 | 2 |\n"},
		{"hard break kept", "line one  \nline two\n", "line one  \nline two\n"},
		{"backslash break kept", "one\\\ntwo\n", "one\\\ntwo\n"},
		{"html block untouched", "<details>\n<summary>x</summary>\nbody\n</details>\n", "<details>\n<summary>x</summary>\nbody\n</details>\n"},
		{"multi-line comment untouched", "<!--\na\n\nb\n-->\ntext\nmore\n", "<!--\na\n\nb\n-->\ntext more\n"},
		{"frontmatter untouched", "---\ntype: x\nlinks:\n  - a\n---\n\nbody\nmore\n", "---\ntype: x\nlinks:\n  - a\n---\n\nbody\nmore\n"[:len("---\ntype: x\nlinks:\n  - a\n---\n\n")] + "body more\n"},
		{"setext heading", "Title\n=====\nbody\n", "Title\n=====\nbody\n"},
		{"rule", "a\n\n---\n\nb\n", "a\n\n---\n\nb\n"},
		{"link definition", "[x]: https://e.com\n[y]: https://f.com\n", "[x]: https://e.com\n[y]: https://f.com\n"},
		{"fence inside a quote", "> ```\n> a\n> b\n> ```\n", "> ```\n> a\n> b\n> ```\n"},
		{"second paragraph of an item keeps its indent", "- a\n  b\n\n  c\n  d\n", "- a b\n\n  c d\n"},
		{"crlf-free trailing newline kept", "a\nb", "a b"},
		{"a placeholder continues a paragraph", "see\n<hub URL>/q for more\n", "see <hub URL>/q for more\n"},
		{"a placeholder continues a quote", "> see\n> <hub URL>/q\n", "> see <hub URL>/q\n"},
		{"an autolink starts prose", "<https://e.com> is\nthe site\n", "<https://e.com> is the site\n"},
		{"a block tag interrupts", "text\n<div>\nx\n</div>\n", "text\n<div>\nx\n</div>\n"},
	}
	for _, c := range cases {
		got, err := Reflow(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
		again, _ := Reflow(got)
		if again != got {
			t.Errorf("%s: not idempotent:\n%q\n%q", c.name, got, again)
		}
	}
}

// sameWords is the guard that keeps a reflow from ever writing a changed text.
func TestReflowSameWords(t *testing.T) {
	if !sameWords("a b\nc", "a b c") || !sameWords("> a\n> b", "> a b") {
		t.Fatal("a join keeps the words")
	}
	if sameWords("a b c", "a c b") || sameWords("a b", "a") {
		t.Fatal("a reorder or a drop changes the words")
	}
	if got, err := Reflow(strings.Repeat("word ", 3)); err != nil || got != "word word word " {
		t.Fatalf("a single line is unchanged: %q %v", got, err)
	}
}

// The wrapped check flags a doc Reflow would rewrite, and passes one already on
// one line per paragraph and one the ignore layers exclude, as reflow skips it.
func TestWrappedDocsFlagsOnlyRewritableDocs(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("wrapped.md", "# T\n\nOne paragraph\nhard wrapped.\n")
	write("flat.md", "# T\n\nOne paragraph on one line.\n")
	if err := os.MkdirAll(filepath.Join(dir, "transcripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("transcripts/a.md", "# T\n\nIgnored and\nwrapped.\n")
	got := wrappedDocs(dir, []string{"wrapped.md", "flat.md", "missing.md", "transcripts/a.md"}, []string{"transcripts/**"})
	if len(got) != 1 || got[0] != "wrapped.md" {
		t.Fatalf("wrappedDocs = %v, want [wrapped.md]", got)
	}
}
