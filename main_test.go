package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lockyc/docgraph/v3/internal/audit"
)

// noCfg returns a leaks-config path guaranteed not to exist, so a test that isn't
// about leak rules stays deterministic (no rules → nothing scanned) instead of
// picking up the dev machine's real ~/.config/docgraph/leaks.toml.
func noCfg(dir string) string { return filepath.Join(dir, "no-leaks-cfg") }

// The default config home is XDG (~/.config), not os.UserConfigDir() — which on
// macOS is ~/Library/Application Support, the wrong GUI-app home for a CLI tool.
func TestResolveLeaksConfigXDG(t *testing.T) {
	if got, _ := resolveLeaksConfig("/explicit/x.toml"); got != "/explicit/x.toml" {
		t.Errorf("--leaks-config should win, got %q", got)
	}
	t.Setenv("DOCGRAPH_LEAKS", "/env/y.toml")
	if got, _ := resolveLeaksConfig(""); got != "/env/y.toml" {
		t.Errorf("$DOCGRAPH_LEAKS should win over XDG, got %q", got)
	}
	t.Setenv("DOCGRAPH_LEAKS", "")
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got, want := mustResolve(t), filepath.Join("/xdg", "docgraph", "leaks.toml"); got != want {
		t.Errorf("XDG default = %q, want %q", got, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	if got, want := mustResolve(t), filepath.Join(home, ".config", "docgraph", "leaks.toml"); got != want {
		t.Errorf("fallback = %q, want %q (~/.config, not ~/Library/Application Support)", got, want)
	}
}

func mustResolve(t *testing.T) string {
	t.Helper()
	got, err := resolveLeaksConfig("")
	if err != nil {
		t.Fatalf("resolveLeaksConfig: %v", err)
	}
	return got
}

func mkRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(p, c string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	write("CLAUDE.md", "[i](docs/index.md)\n")
	write("docs/index.md", "[gone](missing.md)\n")
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("init")
	git("add", "CLAUDE.md", "docs/index.md")
	return dir
}

func TestRunFindingsExit1(t *testing.T) {
	dir := mkRepo(t)
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n%s", code, out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("BROKEN LINKS (1)")) {
		t.Errorf("missing broken-links section:\n%s", out.String())
	}
}

func mkOrphanRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(p, c string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	// CLAUDE.md and docs/orphan.md each need a frontmatter block (it is
	// mandatory), which would otherwise make both metadata islands too — give
	// them a mutual frontmatter `see-also` edge to stay clean on that check. A
	// frontmatter edge doesn't feed content-graph reachability (stripped before link
	// scanning), so docs/orphan.md stays a genuine content-graph orphan below.
	write("CLAUDE.md", "---\ntype: index\nlinks:\n  - rel: see-also\n    to: docs/orphan.md\n---\nhub with no links\n")
	write("docs/orphan.md", "---\ntype: reference\n---\nunreferenced\n")
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("init")
	git("add", "CLAUDE.md", "docs/orphan.md")
	return dir
}

func TestRunSkipExcludesOrphans(t *testing.T) {
	dir := mkOrphanRepo(t)
	var out, errb bytes.Buffer
	code := run([]string{"--skip", "orphans", "--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (orphans skipped)\n%s", code, out.String())
	}
	if bytes.Contains(out.Bytes(), []byte("ORPHANS")) {
		t.Errorf("ORPHANS section shown despite --skip orphans:\n%s", out.String())
	}
}

func TestRunEnforcesOrphansByDefault(t *testing.T) {
	dir := mkOrphanRepo(t)
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (orphan gated by default)", code)
	}
}

// mkMetadataIslandRepo builds a repo where docs/a.md is reachable in the
// CONTENT graph (linked from the root, so `orphans` stays clean) but carries a
// frontmatter block with no doc->doc `links` edge — a metadata island for the
// `disconnected` check, isolated from the other checks.
func mkMetadataIslandRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(p, c string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	// CLAUDE.md needs a frontmatter block itself (it is mandatory), which
	// would make IT a second metadata island too unless it carries a real doc->doc
	// edge. Point that edge at README.md (frontmatter-exempt by basename, so it
	// doesn't need its own block) rather than at docs/a.md, so the island under test
	// stays isolated to exactly docs/a.md.
	write("README.md", "# repo\n")
	write("CLAUDE.md", "---\ntype: index\nlinks:\n  - rel: see-also\n    to: README.md\n---\nhub\n[a](docs/a.md)\n")
	write("docs/a.md", "---\ntype: reference\n---\nno metadata edges\n")
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("init")
	git("add", "CLAUDE.md", "docs/a.md", "README.md")
	return dir
}

func TestRunSkipExcludesDisconnected(t *testing.T) {
	dir := mkMetadataIslandRepo(t)
	var out, errb bytes.Buffer
	code := run([]string{"--skip", "disconnected", "--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (disconnected skipped)\n%s", code, out.String())
	}
	if bytes.Contains(out.Bytes(), []byte("DISCONNECTED")) {
		t.Errorf("DISCONNECTED section shown despite --skip disconnected:\n%s", out.String())
	}
}

func TestRunEnforcesDisconnectedByDefault(t *testing.T) {
	dir := mkMetadataIslandRepo(t)
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (metadata island gated by default)\n%s", code, out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("DISCONNECTED (1)")) || !bytes.Contains(out.Bytes(), []byte("docs/a.md")) {
		t.Errorf("missing disconnected finding for docs/a.md:\n%s", out.String())
	}
}

func TestPrintReportFrontmatterSection(t *testing.T) {
	var buf bytes.Buffer
	rep := audit.Report{FrontmatterFindings: []audit.FrontmatterFinding{{File: "docs/x.md", Detail: "missing type"}}}
	sel := map[string]bool{"frontmatter": true}
	if !printReport(&buf, rep, nil, sel) {
		t.Fatal("printReport returned false, want true (has a frontmatter finding)")
	}
	if !bytes.Contains(buf.Bytes(), []byte("FRONTMATTER (1)")) || !bytes.Contains(buf.Bytes(), []byte("docs/x.md")) {
		t.Errorf("output missing frontmatter section:\n%s", buf.String())
	}
}

func TestPrintReportDisconnectedSection(t *testing.T) {
	var buf bytes.Buffer
	rep := audit.Report{Disconnected: []string{"docs/only-covers.md"}}
	sel := map[string]bool{"disconnected": true}
	if !printReport(&buf, rep, nil, sel) {
		t.Fatal("printReport returned false, want true (a metadata island is a finding)")
	}
	if !bytes.Contains(buf.Bytes(), []byte("DISCONNECTED (1)")) || !bytes.Contains(buf.Bytes(), []byte("docs/only-covers.md")) {
		t.Errorf("output missing disconnected section:\n%s", buf.String())
	}
}

func TestPrintReportEdgesSection(t *testing.T) {
	var buf bytes.Buffer
	rep := audit.Report{BrokenEdges: []audit.BrokenEdge{{Source: "docs/a.md", Rel: "covers", Target: "scripts/x.sh", Reason: "target does not exist"}}}
	sel := map[string]bool{"edges": true}
	if !printReport(&buf, rep, nil, sel) {
		t.Fatal("printReport returned false, want true")
	}
	if !bytes.Contains(buf.Bytes(), []byte("EDGES (1)")) || !bytes.Contains(buf.Bytes(), []byte("scripts/x.sh")) {
		t.Errorf("output missing edges section:\n%s", buf.String())
	}
}

func TestRunSkipInvalidExit2(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"--skip", "bogus", t.TempDir()}, &out, &errb); code != 2 {
		t.Fatalf("exit = %d, want 2 for invalid check name", code)
	}
}

// The removed --checks flag must fail loudly with a migration message rather than
// flag's cryptic "flag provided but not defined", because old hooks bake in --checks.
func TestRunChecksFlagRemovedExit2(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"--checks", "orphans", t.TempDir()}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit = %d, want 2 for removed --checks flag", code)
	}
	if !strings.Contains(errb.String(), "--checks was removed") || !strings.Contains(errb.String(), "--skip") {
		t.Errorf("want a --checks migration message pointing at --skip, got: %s", errb.String())
	}
}

func gitInit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return dir
}

func TestInstallHookDefaultEnforcesAll(t *testing.T) {
	dir := gitInit(t)
	var out, errb bytes.Buffer
	if code := runInstallHook([]string{dir}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d\n%s", code, errb.String())
	}
	hook := filepath.Join(dir, ".githooks", "pre-push")
	b, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	// Default hook runs a bare `docgraph .` — no check selection — so a
	// newly-added check is enforced automatically without regenerating the hook.
	// No longer `exec`'d: a later line (footgun-drift) must run after it.
	if !strings.Contains(string(b), `"$bin" .`) {
		t.Errorf("default hook should run bare `docgraph .`:\n%s", b)
	}
	if strings.Contains(string(b), "--checks") || strings.Contains(string(b), "--skip") {
		t.Errorf("default hook should carry no check flags:\n%s", b)
	}
	// The hook must resolve docgraph even under a minimal PATH (git runs hooks
	// with the caller's PATH; GUI clients / agent harnesses often lack ~/go/bin).
	// Guard the Go-bin fallback so it can't regress to `command -v` only.
	if !strings.Contains(string(b), "$HOME/go/bin") || !strings.Contains(string(b), "docgraph_bin") {
		t.Errorf("hook lost its minimal-PATH fallback (would fail-closed when docgraph isn't on PATH):\n%s", b)
	}
	if fi, _ := os.Stat(hook); fi.Mode()&0o100 == 0 {
		t.Error("hook not executable")
	}
	hp, _ := exec.Command("git", "-C", dir, "config", "core.hooksPath").Output()
	if strings.TrimSpace(string(hp)) != ".githooks" {
		t.Errorf("core.hooksPath = %q, want .githooks", strings.TrimSpace(string(hp)))
	}
}

func TestInstallHookSkip(t *testing.T) {
	dir := gitInit(t)
	var out, errb bytes.Buffer
	if code := runInstallHook([]string{"--skip", "orphans", dir}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d\n%s", code, errb.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, ".githooks", "pre-push"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `--skip orphans`) {
		t.Errorf("hook missing --skip orphans:\n%s", b)
	}
}

func TestInstallHookRefusesExisting(t *testing.T) {
	dir := gitInit(t)
	os.MkdirAll(filepath.Join(dir, ".githooks"), 0o755)
	os.WriteFile(filepath.Join(dir, ".githooks", "pre-push"), []byte("#existing\n"), 0o755)
	var out, errb bytes.Buffer
	if code := runInstallHook([]string{dir}, &out, &errb); code != 2 {
		t.Fatalf("exit=%d, want 2 (refuse existing without --force)", code)
	}
}

func TestRunNotAGitRepoExit2(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{t.TempDir()}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

// Absent leak config is NON-fatal: leaks runs by default (incl. CI, which has no
// machine-local file), so it warns and scans nothing rather than exit 2.
func TestRunLeaksAbsentConfigNonFatal(t *testing.T) {
	dir := t.TempDir()
	write := func(p, c string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	write("README.md", "nothing sensitive here\n")
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "README.md").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (absent config is non-fatal, no findings)\n%s", code, out.String())
	}
	if !strings.Contains(errb.String(), "no leak rules file") || !strings.Contains(errb.String(), "nothing is scanned") {
		t.Errorf("want a warning that the absent config means nothing is scanned, got: %s", errb.String())
	}
}

// The config is the sole source of rules: with no config, a secret-shaped string
// is NOT flagged — there are no hidden built-in patterns to fall back on.
func TestRunLeaksNoRulesWithoutConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(p, c string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	write("README.md", "hello\n")
	write("secrets.env", "AWS=AKIAIOSFODNN7EXAMPLE\n")
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "README.md", "secrets.env").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (no config → no rules → nothing flagged)\n%s", code, out.String())
	}
	// A clean run prints only the terse one-liner (no per-check sections), so the
	// proof of "not flagged" is that the secret value never appears in the output.
	if bytes.Contains(out.Bytes(), []byte("AKIAIOSFODNN7EXAMPLE")) {
		t.Errorf("a secret-shaped string must NOT be flagged without a configured rule:\n%s", out.String())
	}
}

func TestInstallHookIgnorePassthrough(t *testing.T) {
	dir := gitInit(t)
	var out, errb bytes.Buffer
	code := runInstallHook([]string{"--ignore", "**/*_test.go", "--force", dir}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit = %d, want 0\n%s", code, errb.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, ".githooks", "pre-push"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "--ignore '**/*_test.go'") {
		t.Errorf("hook missing --ignore passthrough:\n%s", b)
	}
}

func TestHookScriptRunsBothChecks(t *testing.T) {
	s := hookScript("", nil, false, false)
	if !strings.Contains(s, `"$bin" `) || !strings.Contains(s, ".") {
		t.Fatal("hook must run the whole-state check")
	}
	if !strings.Contains(s, "footgun-drift") {
		t.Fatal("hook must run footgun-drift")
	}
	if !strings.Contains(s, `refs="$(cat)"`) {
		t.Fatal("hook must capture pre-push stdin to feed footgun-drift")
	}
	// footgun-drift is advisory: its hook line must never abort the push, even on
	// an operational error, so it is guarded with `|| true`.
	if !strings.Contains(s, `footgun-drift . || true`) {
		t.Fatal("footgun-drift hook line must be advisory (|| true), never blocking")
	}
}

// An --ignore glob is written into a tracked hook: one containing a quote must
// stay a single literal word, never a syntax error or an injected command.
func TestHookScriptQuotesIgnoreGlobs(t *testing.T) {
	globs := []string{"it's/**", "x'; touch PWNED; '"}
	s := hookScript("", globs, false, false)
	if out, err := exec.Command("bash", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Fatalf("generated hook is not valid bash: %v\n%s", err, out)
	}
	for _, g := range globs {
		out, err := exec.Command("bash", "-c", "printf '%s' "+shellQuote(g)).Output()
		if err != nil || string(out) != g {
			t.Fatalf("shellQuote(%q) round-trips as %q (err %v)", g, out, err)
		}
	}
}

func TestHookScriptNoFootgunDrift(t *testing.T) {
	s := hookScript("", nil, true, false)
	if strings.Contains(s, "footgun-drift") {
		t.Fatal("--no-footgun-drift must omit the footgun line")
	}
}

func TestRunLeaksBadRegexExit2(t *testing.T) {
	dir := gitInit(t)
	cfg := filepath.Join(dir, "leaks.toml")
	os.WriteFile(cfg, []byte("regex = ['(unclosed']\n"), 0o644)
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", cfg, dir}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (bad regex in config)\n%s", code, errb.String())
	}
	if strings.Contains(errb.String(), "nothing is scanned") {
		t.Errorf("a bad-regex config must fail, not degrade to the absent-config path: %s", errb.String())
	}
	if !strings.Contains(errb.String(), "leaks regex") {
		t.Errorf("want the regex error surfaced, got: %s", errb.String())
	}
}

func TestRunLeaksMalformedTomlExit2(t *testing.T) {
	dir := gitInit(t)
	cfg := filepath.Join(dir, "leaks.toml")
	os.WriteFile(cfg, []byte("this is not = valid = toml\n"), 0o644)
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", cfg, dir}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (malformed TOML)\n%s", code, errb.String())
	}
	if strings.Contains(errb.String(), "nothing is scanned") {
		t.Errorf("a malformed config must fail, not degrade to the absent-config path: %s", errb.String())
	}
}

// An unknown TOML key (e.g. the singular "ignore_group" typo for
// "ignore_groups") decodes with no error and a zero-value field, so a
// [[dir]] silently gets the DefaultGroup default instead of the named group
// the owner meant to suppress — inverting which deny class is live. The
// decode must reject it instead of accepting it quietly.
func TestRunLeaksUnknownKeyExit2(t *testing.T) {
	dir := gitInit(t)
	cfg := filepath.Join(dir, "leaks.toml")
	toml := `terms = ["needle"]

[[group]]
name = "footprint"
terms = ["local-thing"]

[[dir]]
path = "` + dir + `"
ignore = ["**"]
ignore_group = ["footprint"]
`
	os.WriteFile(cfg, []byte(toml), 0o644)
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", cfg, dir}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (unknown key ignore_group)\n%s", code, errb.String())
	}
	if strings.Contains(errb.String(), "nothing is scanned") {
		t.Errorf("an unknown-key config must fail, not degrade to the absent-config path: %s", errb.String())
	}
	if !strings.Contains(errb.String(), "ignore_group") {
		t.Errorf("want the offending key named in the error, got: %s", errb.String())
	}
}

// leaks is enforced by DEFAULT — no opt-in flag needed for a user-configured
// pattern to gate.
func TestLeaksRulesAbsentConfigIsNonFatal(t *testing.T) {
	dir := t.TempDir()
	var out, errb bytes.Buffer
	code := runLeaksRules([]string{"--leaks-config", noCfg(dir)}, &out, &errb)
	if code != 0 {
		t.Fatalf("absent config should exit 0, got %d (stderr: %s)", code, errb.String())
	}
	if out.String() != "" {
		t.Errorf("absent config should emit no rules, got %q", out.String())
	}
	if !strings.Contains(errb.String(), "nothing to export") {
		t.Errorf("expected absent-config warning, got %q", errb.String())
	}
}

func TestLeaksRulesEmitsRulesAndDropWarning(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "leaks.toml")
	if err := os.WriteFile(cfg, []byte(`terms = ["secret.host"]`+"\n"+`allow = ["secret.hostname"]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := runLeaksRules([]string{"--leaks-config", cfg}, &out, &errb)
	if code != 0 {
		t.Fatalf("valid config should exit 0, got %d (stderr: %s)", code, errb.String())
	}
	if got := strings.TrimSpace(out.String()); got != `regex:(?i)secret\.host` {
		t.Errorf("stdout = %q, want the escaped term rule", got)
	}
	if !strings.Contains(errb.String(), "ignores 1 allow/allow_regex") {
		t.Errorf("expected drop warning naming the allow count, got %q", errb.String())
	}
}

func TestLeaksRulesMalformedConfigIsFatal(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "leaks.toml")
	if err := os.WriteFile(cfg, []byte(`regex = ["(["]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := runLeaksRules([]string{"--leaks-config", cfg}, &out, &errb)
	if code != 2 {
		t.Fatalf("bad regex should exit 2, got %d", code)
	}
}

func TestLeaksRulesRejectsChecksFlag(t *testing.T) {
	var out, errb bytes.Buffer
	code := runLeaksRules([]string{"--checks", "leaks"}, &out, &errb)
	if code != 2 {
		t.Fatalf("--checks should be rejected with exit 2, got %d", code)
	}
	if !strings.Contains(errb.String(), "--checks was removed") {
		t.Errorf("expected migration message, got %q", errb.String())
	}
}

func TestRunEnforcesLeaksByDefault(t *testing.T) {
	dir := t.TempDir()
	write := func(p, c string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	write("README.md", "reach us at admin@example.com today\n")
	cfg := filepath.Join(dir, "leaks.toml")
	os.WriteFile(cfg, []byte("terms = [\"example.com\"]\n"), 0o644)
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "README.md").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", cfg, dir}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (leak present, enforced by default)\n%s", code, out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("LEAKS (1)")) {
		t.Errorf("missing LEAKS section:\n%s", out.String())
	}
}

// TestMain isolates every test in this package from the dev machine's real
// ~/.config, ~/.local/state and ~/.cache, so a test can never read the owner's
// config.toml, append junk to the real usage.jsonl if logging is enabled on this
// machine, or leave leaks-cache files behind for its temp repos.
func TestMain(m *testing.M) {
	cfg, _ := os.MkdirTemp("", "docgraph-cfg")
	state, _ := os.MkdirTemp("", "docgraph-state")
	cache, _ := os.MkdirTemp("", "docgraph-cache")
	os.Setenv("XDG_CONFIG_HOME", cfg)
	os.Setenv("XDG_STATE_HOME", state)
	os.Setenv("XDG_CACHE_HOME", cache)
	os.Unsetenv("DOCGRAPH_NO_CACHE")
	os.Unsetenv("DOCGRAPH_CONFIG")
	os.Unsetenv("DOCGRAPH_LOG")
	os.Unsetenv("DOCGRAPH_NO_LOG")
	os.Unsetenv("DOCGRAPH_LEAKS")
	code := m.Run()
	os.RemoveAll(cfg)
	os.RemoveAll(state)
	os.RemoveAll(cache)
	os.Exit(code)
}

func TestResolveConfigXDG(t *testing.T) {
	if got, _ := resolveConfig("/explicit/c.toml"); got != "/explicit/c.toml" {
		t.Errorf("--config should win, got %q", got)
	}
	t.Setenv("DOCGRAPH_CONFIG", "/env/c.toml")
	if got, _ := resolveConfig(""); got != "/env/c.toml" {
		t.Errorf("$DOCGRAPH_CONFIG should win over XDG, got %q", got)
	}
	t.Setenv("DOCGRAPH_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	got, err := resolveConfig("")
	if err != nil || got != filepath.Join("/xdg", "docgraph", "config.toml") {
		t.Errorf("XDG default = %q (%v), want /xdg/docgraph/config.toml", got, err)
	}
}

// A repo with a finding + logging enabled writes exactly one JSONL record.
func TestRunLogsWhenEnabled(t *testing.T) {
	dir := mkRepo(t) // broken link → exit 1
	logf := filepath.Join(t.TempDir(), "usage.jsonl")
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[log]\nenabled = true\nlevel = 1\npath = "+strconv.Quote(logf)+"\n"), 0o644)

	var out, errb bytes.Buffer
	code := run([]string{"--config", cfg, "--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n%s", code, out.String())
	}
	b, err := os.ReadFile(logf)
	if err != nil {
		t.Fatalf("log not written: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("want 1 log line, got %d: %q", len(lines), b)
	}
	if !strings.Contains(lines[0], `"cmd":"run"`) || !strings.Contains(lines[0], `"exit":1`) ||
		!strings.Contains(lines[0], `"broken":1`) {
		t.Errorf("record missing expected fields: %s", lines[0])
	}
}

// No config → logging silently off, nothing written (default state on CI/clones).
func TestRunNoLogWhenConfigAbsent(t *testing.T) {
	dir := mkRepo(t)
	logf := filepath.Join(t.TempDir(), "usage.jsonl")
	t.Setenv("DOCGRAPH_LOG", logf)
	var out, errb bytes.Buffer
	run([]string{"--config", noCfg(dir), "--leaks-config", noCfg(dir), dir}, &out, &errb)
	if _, err := os.Stat(logf); !os.IsNotExist(err) {
		t.Errorf("no config should mean no log file, but it exists (err=%v)", err)
	}
}

// A malformed config.toml is NON-fatal for logging: it warns, disables logging, and
// the run still returns its normal exit code — a log-config typo must not block a
// push. (This is the deliberate divergence from leaks, where malformed is fatal.)
func TestRunMalformedConfigNonFatal(t *testing.T) {
	dir := mkRepo(t) // exit 1 on its own
	logf := filepath.Join(t.TempDir(), "usage.jsonl")
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[log]\nenabled = this is not valid toml\n"), 0o644)
	t.Setenv("DOCGRAPH_LOG", logf)

	var out, errb bytes.Buffer
	code := run([]string{"--config", cfg, "--leaks-config", noCfg(dir), dir}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (malformed log config must NOT change the exit code)\n%s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "config") {
		t.Errorf("want a warning mentioning the config problem, got: %s", errb.String())
	}
	if _, err := os.Stat(logf); !os.IsNotExist(err) {
		t.Errorf("malformed config should disable logging (no file), but it exists")
	}
}

// DOCGRAPH_NO_LOG=1 disables logging even when the config enables it.
func TestRunNoLogEnvDisables(t *testing.T) {
	dir := mkRepo(t)
	logf := filepath.Join(t.TempDir(), "usage.jsonl")
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[log]\nenabled = true\nlevel = 1\npath = "+strconv.Quote(logf)+"\n"), 0o644)
	t.Setenv("DOCGRAPH_NO_LOG", "1")

	var out, errb bytes.Buffer
	run([]string{"--config", cfg, "--leaks-config", noCfg(dir), dir}, &out, &errb)
	if _, err := os.Stat(logf); !os.IsNotExist(err) {
		t.Errorf("DOCGRAPH_NO_LOG=1 should suppress logging, but the file exists")
	}
}

// contains reports whether s is present in sl.
func contains(sl []string, s string) bool {
	for _, v := range sl {
		if v == s {
			return true
		}
	}
	return false
}

// commitRepoMain builds a repo, commits `base` content, then commits `head`
// content, returning (dir, baseSHA, headSHA). Mirrors internal/audit's
// commitRepo, duplicated here because main is a separate package with no
// access to the audit package's unexported test helpers.
func commitRepoMain(t *testing.T, base, head map[string]string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	write := func(p, c string) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	git := func(a ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
		return string(out)
	}
	git("init")
	for p, c := range base {
		write(p, c)
		git("add", p)
	}
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "base")
	baseSHA := strings.TrimSpace(git("rev-parse", "HEAD"))
	for p, c := range head {
		write(p, c)
		git("add", p)
	}
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "head")
	headSHA := strings.TrimSpace(git("rev-parse", "HEAD"))
	return dir, baseSHA, headSHA
}

// Advisory, not blocking: an added declaration prints the nag but exits 0, so the
// push is never aborted — the message alone prompts the pusher to double-check.
func TestFootgunDriftSubcommandRangeIsAdvisory(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"CLAUDE.md": "intro\n"},
		map[string]string{"CLAUDE.md": "intro\n\n- **Footgun:** no why.\n"},
	)
	var out, errb bytes.Buffer
	code := runFootgunDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("footgun-drift is advisory — want exit 0, got %d\n%s", code, out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("footgun-drift:")) || !bytes.Contains(out.Bytes(), []byte("no why")) {
		t.Fatalf("want a footgun-drift finding naming the line, got:\n%s", out.String())
	}
}

// Without --range the ranges come from the ref lines git feeds a pre-push hook.
func TestFootgunDriftSubcommandReadsPrePushStdin(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"CLAUDE.md": "intro\n"},
		map[string]string{"CLAUDE.md": "intro\n\n- **Footgun:** no why.\n"},
	)
	stdin := strings.NewReader(fmt.Sprintf("refs/heads/dev %s refs/heads/dev %s\n", head, base))
	var out, errb bytes.Buffer
	if code := runFootgunDrift([]string{dir}, stdin, &out, &errb); code != 0 {
		t.Fatalf("footgun-drift is advisory — want exit 0, got %d\n%s", code, errb.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("footgun-drift:")) || !bytes.Contains(out.Bytes(), []byte("no why")) {
		t.Fatalf("want a footgun-drift finding from the stdin range, got:\n%s", out.String())
	}
}

// No added declaration → no output at all (nothing to nag about), exit 0.
func TestFootgunDriftSubcommandSilentWhenNoDeclaration(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"CLAUDE.md": "intro\n"},
		map[string]string{"CLAUDE.md": "intro\n\njust some added prose, no declaration.\n"},
	)
	var out, errb bytes.Buffer
	code := runFootgunDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("want exit 0, got %d\n%s", code, out.String())
	}
	if out.Len() != 0 {
		t.Fatalf("no declaration added → no output, got:\n%s", out.String())
	}
}

func TestFootgunDriftOffEnv(t *testing.T) {
	t.Setenv("DOCGRAPH_FOOTGUN_OFF", "1")
	var out, errb bytes.Buffer
	code := runFootgunDrift([]string{"--range", "x..y", "."}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("DOCGRAPH_FOOTGUN_OFF must short-circuit to 0, got %d", code)
	}
}

func TestFootgunsNotInStateChecks(t *testing.T) {
	if contains(checkNames, "footguns") {
		t.Fatal("footguns must NOT be a whole-state check")
	}
}

func TestDocDriftSubcommandBlocksOnDrift(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"x.go": "type OldWidget struct{}\n", "CLAUDE.md": "We use OldWidget.\n"},
		map[string]string{"x.go": "package x\n"},
	)
	var out, errb bytes.Buffer
	code := runDocDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
	if code != 2 {
		t.Fatalf("doc-drift blocks -> want exit 2, got %d\nstderr:\n%s", code, errb.String())
	}
	if !bytes.Contains(errb.Bytes(), []byte("doc-drift")) || !bytes.Contains(errb.Bytes(), []byte("OldWidget")) {
		t.Fatalf("want a doc-drift finding on stderr naming OldWidget, got:\n%s", errb.String())
	}
}

// The drift message names each drifting doc, but a symbol scan cannot see a doc
// that governs the changed code without naming a removed symbol. Pointing at
// `covers` is how the sweep it asks for is actionable — and the only thing that
// advertises the view to an agent that never trips a gate.
func TestDocDriftMessagePointsAtCovers(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"x.go": "type OldWidget struct{}\n", "CLAUDE.md": "We use OldWidget.\n"},
		map[string]string{"x.go": "package x\n"},
	)
	var out, errb bytes.Buffer
	if code := runDocDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb); code != 2 {
		t.Fatalf("want exit 2, got %d", code)
	}
	if !bytes.Contains(errb.Bytes(), []byte("docgraph covers <path>")) {
		t.Errorf("drift message must name `docgraph covers <path>` so the sweep it asks for is actionable, got:\n%s", errb.String())
	}
}

func TestDocDriftSubcommandSilentWhenClean(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"CLAUDE.md": "intro\n"},
		map[string]string{"CLAUDE.md": "intro\n\nmore prose\n"},
	)
	var out, errb bytes.Buffer
	code := runDocDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
	if code != 0 || errb.Len() != 0 {
		t.Fatalf("no drift -> want exit 0 and no stderr, got %d\n%s", code, errb.String())
	}
}

func TestDocDriftOffKillSwitch(t *testing.T) {
	t.Setenv("DOC_DRIFT_OFF", "1")
	var out, errb bytes.Buffer
	code := runDocDrift([]string{"--range", "a..b", "/nonexistent"}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("DOC_DRIFT_OFF=1 -> want exit 0 before any work, got %d", code)
	}
}

// TestDocDriftUnbornHeadNoOp regression-tests bare (no --range) doc-drift in a
// freshly `git init`'d repo with NO commit yet. Before the fix, bare mode
// resolved the diff base to "HEAD" (docDriftDiffBase's own rev-parse-HEAD
// fallback on failure), then `git diff HEAD` against an unborn HEAD exits 128,
// which runDocDrift surfaced as a real git error — wrongly BLOCKING the Stop
// (exit 2) on every turn during repo bootstrap, before any commit exists to
// diff against. It must instead no-op (exit 0, no stderr).
func TestDocDriftUnbornHeadNoOp(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Deliberately NOT committed -- this is the unborn-HEAD case.
	var out, errb bytes.Buffer
	code := runDocDrift([]string{dir}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("unborn HEAD -> want exit 0 (no-op), got %d\nstderr:\n%s", code, errb.String())
	}
	if errb.Len() != 0 {
		t.Fatalf("unborn HEAD -> want no stderr, got: %s", errb.String())
	}
}

const coversFM = "---\ntype: reference\nlinks:\n  - rel: covers\n    to: src/auth.go\n---\n\n# Auth\n"

// Advisory: a finding prints the nag but exits 0 — the push is never aborted.
func TestCoversDriftSubcommandRangeIsAdvisory(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"docs/auth.md": coversFM, "src/auth.go": "package auth\n"},
		map[string]string{"src/auth.go": "package auth\n\nfunc Login() {}\n"},
	)
	var out, errb bytes.Buffer
	code := runCoversDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("covers-drift is advisory — want exit 0, got %d\n%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "docs/auth.md") || !strings.Contains(out.String(), "src/auth.go") {
		t.Fatalf("want the doc and the covered path named, got:\n%s", out.String())
	}
}

// The generated hook drives runCoversDrift with NO --range at all — it feeds git's
// pre-push stdin lines instead — so that is the only path the production gate
// actually exercises. Every other covers-drift test above passes --range with an
// empty stdin reader, which leaves rangesFromPrePushStdin (main.go) completely
// uncovered. Drive it directly: the line format is git's pre-push hook protocol
// (`<local ref> <local sha1> <remote ref> <remote sha1>`, one ref update per line),
// which rangesFromPrePushStdin parses at main.go:657. A non-zero remote sha (the
// common case: the branch already exists upstream) maps straight to
// RevRange{Base: remoteSHA, Head: localSHA} with no ClosestBase fallback needed.
func TestCoversDriftSubcommandReadsPrePushStdin(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"docs/auth.md": coversFM, "src/auth.go": "package auth\n"},
		map[string]string{"src/auth.go": "package auth\n\nfunc Login() {}\n"},
	)
	stdin := strings.NewReader(fmt.Sprintf("refs/heads/dev %s refs/heads/dev %s\n", head, base))
	var out, errb bytes.Buffer
	code := runCoversDrift([]string{dir}, stdin, &out, &errb)
	if code != 0 {
		t.Fatalf("covers-drift is advisory — want exit 0, got %d\n%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "docs/auth.md") || !strings.Contains(out.String(), "src/auth.go") {
		t.Fatalf("want the doc and the covered path named, got:\n%s", out.String())
	}
}

// The nag lists the doc lines whose code names what the change touched, and says
// so when none does.
func TestCoversDriftPointsAtDocLines(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{
			"docs/auth.md":  coversFM + "\n`Login` issues the session.\n",
			"docs/other.md": strings.Replace(coversFM, "# Auth", "# Other", 1) + "\nNothing in code here.\n",
			"src/auth.go":   "package auth\n",
		},
		map[string]string{"src/auth.go": "package auth\n\nfunc Login() {}\n"},
	)
	var out, errb bytes.Buffer
	runCoversDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
	got := out.String()
	if !strings.Contains(got, "docs/auth.md:10: `Login` issues the session.") {
		t.Fatalf("want docs/auth.md:10 pointed, got:\n%s", got)
	}
	if !strings.Contains(got, "no code in the doc names what this change added or removed") {
		t.Fatalf("want docs/other.md reported as unpointed, got:\n%s", got)
	}
}

// No covers edge -> nothing to nag about -> no output at all.
func TestCoversDriftSubcommandSilentWithNoEdges(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"docs/auth.md": "---\ntype: reference\n---\n\n# Auth\n", "src/auth.go": "package auth\n"},
		map[string]string{"src/auth.go": "package auth\n\nfunc Login() {}\n"},
	)
	var out, errb bytes.Buffer
	code := runCoversDrift([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("want exit 0 and no output, got %d and:\n%s", code, out.String())
	}
}

func TestCoversDriftOffSwitch(t *testing.T) {
	t.Setenv("DOCGRAPH_COVERS_OFF", "1")
	var out, errb bytes.Buffer
	code := runCoversDrift([]string{"--range", "a..b", "/nonexistent"}, strings.NewReader(""), &out, &errb)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("DOCGRAPH_COVERS_OFF=1 -> want exit 0 before any work, got %d", code)
	}
}

func TestHookScriptInvokesCoversDrift(t *testing.T) {
	s := hookScript("", nil, false, false)
	if !strings.Contains(s, "covers-drift") {
		t.Fatalf("generated hook must invoke covers-drift:\n%s", s)
	}
	// covers-drift is advisory on the same terms as footgun-drift: its hook line
	// must never abort the push. The Go-side exit-0 tests can't catch this — the
	// breakage would be in the generated shell, where `set -euo pipefail` turns an
	// exit-2 tool error into a blocked push the moment `|| true` goes missing.
	if !strings.Contains(s, `covers-drift . || true`) {
		t.Fatalf("covers-drift hook line must be advisory (|| true), never blocking:\n%s", s)
	}
	off := hookScript("", nil, false, true)
	if strings.Contains(off, "covers-drift") {
		t.Fatalf("--no-covers-drift must omit it:\n%s", off)
	}
}

func setupRepoMain(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("init")
	git("branch", "-M", "wip") // not an integration-branch candidate -> base resolves to HEAD
	for p := range files {
		git("add", p)
	}
	return dir
}

func TestDocDriftLoopGuardNagsOncePerHead(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // isolate the marker store
	dir := setupRepoMain(t, map[string]string{
		"x.go": "type OldWidget struct{}\n", "CLAUDE.md": "We use OldWidget.\n",
	})
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "base")
	full := filepath.Join(dir, "x.go")
	os.WriteFile(full, []byte("package x\n"), 0o644) // uncommitted removal -> drift vs HEAD

	// Bare invocation (no --range) uses the guard; on a trunk repo the base is HEAD.
	first := runDocDrift([]string{dir}, strings.NewReader(""), io.Discard, io.Discard)
	if first != 2 {
		t.Fatalf("first bare run must block -> want exit 2, got %d", first)
	}
	second := runDocDrift([]string{dir}, strings.NewReader(""), io.Discard, io.Discard)
	if second != 0 {
		t.Fatalf("same HEAD already nagged -> want exit 0, got %d", second)
	}
}

// TestDocDriftToolErrorBlocksOncePerError pins that a bare run's tool error is
// heard once (blocks) and then only reported, so a persistent failure never
// wedges every Stop — and that a clean run re-arms it.
func TestDocDriftToolErrorBlocksOncePerError(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	boom := fmt.Errorf("git diff: exit status 128")
	if got := docDriftToolError(root, io.Discard, boom); got != 2 {
		t.Fatalf("first sighting must block -> want 2, got %d", got)
	}
	if got := docDriftToolError(root, io.Discard, boom); got != 1 {
		t.Fatalf("same error again must not block -> want 1, got %d", got)
	}
	if got := docDriftToolError(root, io.Discard, fmt.Errorf("another")); got != 2 {
		t.Fatalf("a different error must block -> want 2, got %d", got)
	}
	clearDocDriftError(root)
	if got := docDriftToolError(root, io.Discard, fmt.Errorf("another")); got != 2 {
		t.Fatalf("after a clean run the error blocks again -> want 2, got %d", got)
	}
}

// TestDocDriftLoopGuardNagsOncePerFinding pins that a new HEAD carrying only
// findings the last nag already raised stays silent, and that a NEW finding
// blocks again — a long-lived branch's distant merge-base must not re-block
// every later commit on a finding already judged.
func TestDocDriftLoopGuardNagsOncePerFinding(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := setupRepoMain(t, map[string]string{
		"x.go": "type OldWidget struct{}\ntype OtherWidget struct{}\n", "CLAUDE.md": "OldWidget and OtherWidget.\n",
	})
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	commit := func(msg string) { git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qam", msg) }
	commit("base")
	git("branch", "dev") // integration branch -> base is the merge-base, as on a long-lived trunk
	git("checkout", "-qb", "feature")
	run := func() int { return runDocDrift([]string{dir}, strings.NewReader(""), io.Discard, io.Discard) }

	os.WriteFile(filepath.Join(dir, "x.go"), []byte("type OtherWidget struct{}\n"), 0o644)
	commit("drop OldWidget")
	if code := run(); code != 2 {
		t.Fatalf("first nag must block -> want 2, got %d", code)
	}
	os.WriteFile(filepath.Join(dir, "y.go"), []byte("package x\n"), 0o644)
	git("add", "y.go")
	commit("unrelated")
	if code := run(); code != 0 {
		t.Fatalf("new HEAD, same finding -> want 0, got %d", code)
	}
	os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o644)
	commit("drop OtherWidget")
	if code := run(); code != 2 {
		t.Fatalf("a new finding must block -> want 2, got %d", code)
	}
}

// TestDocDriftFixedThenReintroducedBlocksAgain pins that a clean scan forgets the
// last nag: a finding fixed and later brought back is new, not "already seen".
func TestDocDriftFixedThenReintroducedBlocksAgain(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := setupRepoMain(t, map[string]string{
		"x.go": "type OldWidget struct{}\n", "CLAUDE.md": "We use OldWidget.\n",
	})
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	commit := func(msg string) { git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qam", msg) }
	commit("base")
	git("branch", "dev")
	git("checkout", "-qb", "feature")
	run := func() int { return runDocDrift([]string{dir}, strings.NewReader(""), io.Discard, io.Discard) }

	os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o644)
	commit("drop OldWidget")
	if code := run(); code != 2 {
		t.Fatalf("first nag must block -> want 2, got %d", code)
	}
	os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("We use nothing.\n"), 0o644)
	commit("fix the doc")
	if code := run(); code != 0 {
		t.Fatalf("fixed -> want 0, got %d", code)
	}
	os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("We use OldWidget again.\n"), 0o644)
	commit("bring the reference back")
	if code := run(); code != 2 {
		t.Fatalf("reintroduced finding must block -> want 2, got %d", code)
	}
}

// setupDriftRepoMain builds a committed repo whose working tree has removed a
// symbol a doc still names — i.e. a bare doc-drift run finds drift. Returns the
// repo dir and the root as audit.GitRoot resolves it (macOS symlinks /var ->
// /private/var, so the state-file key is derived from the RESOLVED root).
func setupDriftRepoMain(t *testing.T) (dir, root, head string) {
	t.Helper()
	dir = setupRepoMain(t, map[string]string{
		"x.go": "type OldWidget struct{}\n", "CLAUDE.md": "We use OldWidget.\n",
	})
	git := func(a ...string) []byte {
		out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
		return out
	}
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "base")
	os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o644) // uncommitted removal
	root, err := audit.GitRoot(dir)
	if err != nil {
		t.Fatalf("GitRoot: %v", err)
	}
	head = strings.TrimSpace(string(git("rev-parse", "HEAD")))
	return dir, root, head
}

// TestDocDriftSameHeadNewFindingBlocks pins that the same-HEAD shortcut is keyed
// on what was scanned, not on HEAD alone: an uncommitted removal made after a nag
// at the same HEAD must block, or on a trunk the next commit empties the
// worktree diff and the finding is never raised.
func TestDocDriftSameHeadNewFindingBlocks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := setupRepoMain(t, map[string]string{
		"x.go": "type OldWidget struct{}\ntype OtherWidget struct{}\n", "CLAUDE.md": "OldWidget and OtherWidget.\n",
	})
	if out, err := exec.Command("git", "-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "base").CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	run := func() int { return runDocDrift([]string{dir}, strings.NewReader(""), io.Discard, io.Discard) }

	os.WriteFile(filepath.Join(dir, "x.go"), []byte("type OtherWidget struct{}\n"), 0o644)
	if code := run(); code != 2 {
		t.Fatalf("first nag must block -> want 2, got %d", code)
	}
	if code := run(); code != 0 {
		t.Fatalf("same HEAD, same diff -> want 0, got %d", code)
	}
	os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0o644)
	if code := run(); code != 2 {
		t.Fatalf("same HEAD, new uncommitted finding -> want 2, got %d", code)
	}
}

// TestDocDriftMemoizesDiffBase pins that a bare run records the resolved base
// keyed by HEAD. ClosestBase costs a merge-base + rev-list per integration-branch
// candidate — ~85% of a warm run, re-derived on every Stop hook without this.
func TestDocDriftMemoizesDiffBase(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, root, head := setupDriftRepoMain(t)

	runDocDrift([]string{dir}, strings.NewReader(""), io.Discard, io.Discard)

	got, ok := readDocDriftBase(root, head)
	if !ok {
		t.Fatalf("bare run did not memoize a diff base for HEAD %s", head)
	}
	if got != "HEAD" { // setupRepoMain checks out `wip`: no integration-branch candidate
		t.Fatalf("memoized base = %q, want %q", got, "HEAD")
	}
}

// TestDocDriftBaseCacheKeyedByHead pins that an entry written for a DIFFERENT
// HEAD is ignored — the cache must re-resolve when HEAD moves, or a branch
// switch would keep diffing against the previous branch's base.
func TestDocDriftBaseCacheKeyedByHead(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, root, head := setupDriftRepoMain(t)

	writeDocDriftBase(root, "0000000000000000000000000000000000000000", "stale-base")
	if got, ok := readDocDriftBase(root, head); ok {
		t.Fatalf("entry for another HEAD must not be used, got %q", got)
	}
}

func TestRunSchema(t *testing.T) {
	var buf bytes.Buffer
	if code := runSchema(&buf); code != 0 {
		t.Fatalf("runSchema exit = %d, want 0", code)
	}
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("output not valid JSON: %v", err)
	}
	if m["title"] != "docgraph document frontmatter" {
		t.Errorf("title = %v", m["title"])
	}
}

// chdir switches the process cwd to dir and returns a func restoring the prior
// cwd. Needed because runCovers resolves the repo from "." (like the other
// subcommand entry points that default path to "."), so exercising it requires
// running with the target repo as cwd.
func chdir(t *testing.T, dir string) func() {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Chdir(old) }
}

func TestRunCovers(t *testing.T) {
	dir := setupRepoMain(t, map[string]string{
		"CLAUDE.md": "[a](docs/a.md)\n",
		"docs/a.md": "---\ntype: reference\nlinks: [{rel: covers, to: src/x.go}]\n---\n",
		"src/x.go":  "package x\n",
	})
	var out, errb bytes.Buffer
	// runCovers resolves the repo from ".", so run it with the repo as cwd.
	restore := chdir(t, dir)
	defer restore()
	if code := runCovers([]string{"src/x.go"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, stderr=%s", code, errb.String())
	}
	if got := out.String(); got != "docs/a.md\n" {
		t.Errorf("covers output = %q, want docs/a.md", got)
	}
}

// Every view writes a usage record when logging is on, so it shows whether
// agents use the views at all.
func TestViewsLogTheirUse(t *testing.T) {
	dir := setupRepoMain(t, map[string]string{"CLAUDE.md": "x\n"})
	restore := chdir(t, dir)
	defer restore()
	logf := filepath.Join(t.TempDir(), "usage.jsonl")
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[log]\nenabled = true\nlevel = 1\npath = "+strconv.Quote(logf)+"\n"), 0o644)
	t.Setenv("DOCGRAPH_CONFIG", cfg)
	for name, run := range map[string]func([]string, io.Writer, io.Writer) int{
		"index": runIndex, "stale": runStale, "graph": runGraph,
	} {
		var out, errb bytes.Buffer
		if code := run(nil, &out, &errb); code != 0 {
			t.Fatalf("%s: exit %d, stderr=%s", name, code, errb.String())
		}
	}
	var out, errb bytes.Buffer
	runCovers([]string{"x.go"}, &out, &errb)
	b, err := os.ReadFile(logf)
	if err != nil {
		t.Fatalf("log not written: %v", err)
	}
	for _, cmd := range []string{"index", "stale", "graph", "covers"} {
		if !strings.Contains(string(b), `"cmd":"`+cmd+`"`) {
			t.Errorf("no %s record in:\n%s", cmd, b)
		}
	}
}

// TestViewsRefuseStrayArguments pins that a view never silently ignores an
// argument: `graph ../other-repo` must not print the cwd's graph.
func TestViewsRefuseStrayArguments(t *testing.T) {
	dir := setupRepoMain(t, map[string]string{"CLAUDE.md": "x\n"})
	restore := chdir(t, dir)
	defer restore()
	for name, run := range map[string]func([]string, io.Writer, io.Writer) int{
		"index": runIndex, "stale": runStale, "graph": runGraph,
	} {
		var out, errb bytes.Buffer
		if code := run([]string{"../other-repo"}, &out, &errb); code != 2 || out.Len() != 0 {
			t.Errorf("%s with a stray argument: exit %d, stdout %q; want 2 and nothing", name, code, out.String())
		}
	}
	var out, errb bytes.Buffer
	if code := runCovers([]string{"a.go", "b.go"}, &out, &errb); code != 2 {
		t.Errorf("covers with two paths: exit %d, want 2", code)
	}
}

// TestRunGraphJSON exercises the graph subcommand end-to-end: exit 0, and
// stdout is valid JSON carrying the versioned schema stamp. graph is a
// read-only view (like covers/index/stale above) — never gates, never
// appears in checkNames or the generated hook; the invariant tests below
// confirm the isolation directly.
func TestRunGraphJSON(t *testing.T) {
	dir := setupRepoMain(t, map[string]string{
		"CLAUDE.md": "[a](docs/a.md)\n",
		"docs/a.md": "---\ntype: reference\n---\n# A\n",
	})
	var out, errb bytes.Buffer
	restore := chdir(t, dir)
	defer restore()
	if code := runGraph(nil, &out, &errb); code != 0 {
		t.Fatalf("markdown mode: exit = %d, stderr=%s", code, errb.String())
	}
	out.Reset()
	if code := runGraph([]string{"--json"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, stderr=%s", code, errb.String())
	}
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, out.String())
	}
	if sv, ok := v["schemaVersion"].(float64); !ok || sv != audit.GraphSchemaVersion {
		t.Fatalf("schemaVersion = %v, want %d", v["schemaVersion"], audit.GraphSchemaVersion)
	}
}

// graph is a read-only view, not a gated check — it must never appear in
// checkNames (the --skip vocabulary) nor in the generated pre-push hook.
func TestGraphNotAGatedCheck(t *testing.T) {
	if contains(checkNames, "graph") {
		t.Fatal("graph must NOT be a whole-state check (checkNames)")
	}
	s := hookScript("", nil, false, false)
	if strings.Contains(s, " graph") || strings.Contains(s, "\"$bin\" graph") {
		t.Fatalf("generated hook must never invoke graph:\n%s", s)
	}
}

// TestGraphRefOnBareRepo exercises `graph --ref` against a bare clone, where
// there is no working tree for GitRoot's `rev-parse --show-toplevel` to
// resolve — --ref must skip GitRoot entirely and read committed state via
// BuildGraphViewAtRef instead.
func TestGraphRefOnBareRepo(t *testing.T) {
	dir := mkRepo(t)
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "init")

	bare := t.TempDir() + "/repo.git"
	if out, err := exec.Command("git", "clone", "--bare", dir, bare).CombinedOutput(); err != nil {
		t.Fatalf("clone --bare: %v\n%s", err, out)
	}

	restore := chdir(t, bare)
	defer restore()

	var out, errb bytes.Buffer
	code := runGraph([]string{"--json", "--ref", "HEAD"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, out.String())
	}
	if sv, ok := v["schemaVersion"].(float64); !ok || sv != audit.GraphSchemaVersion {
		t.Fatalf("schemaVersion = %v, want %d", v["schemaVersion"], audit.GraphSchemaVersion)
	}
	if _, ok := v["nodes"]; !ok {
		t.Fatal("missing nodes")
	}
}

// TestGraphRefBadRefExitsNonZero confirms a nonexistent ref fails loudly
// (non-zero exit, no partial JSON on stdout) rather than silently falling
// back to the working tree.
func TestGraphRefBadRefExitsNonZero(t *testing.T) {
	dir := mkRepo(t)
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "init")

	restore := chdir(t, dir)
	defer restore()

	var out, errb bytes.Buffer
	code := runGraph([]string{"--json", "--ref", "does-not-exist"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero exit for a bad ref; stdout=%s", out.String())
	}
	if out.Len() != 0 {
		t.Fatalf("expected no JSON on stdout for a bad ref, got: %s", out.String())
	}
}

func TestPrintReportEdgesHeaderCountsCycles(t *testing.T) {
	var buf bytes.Buffer
	rep := audit.Report{EdgeCycles: [][]string{{"a.md", "b.md"}}}
	if !printReport(&buf, rep, nil, map[string]bool{"edges": true}) {
		t.Fatal("printReport returned false, want true (a cycle is a finding)")
	}
	if !bytes.Contains(buf.Bytes(), []byte("EDGES (1)")) {
		t.Errorf("cycle-only report should show EDGES (1), got:\n%s", buf.String())
	}
}

// Go's flag package stops parsing at the first non-flag argument, so `docgraph .
// --skip leaks` used to silently drop the skip and run the check anyway. A gate
// flag that quietly does nothing is worse than one that errors.
func TestFlagsParseAfterPositionalPath(t *testing.T) {
	call := func(args ...string) (string, int) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		return out.String() + errb.String(), code
	}
	before, codeBefore := call("--skip", "leaks,orphans,broken,anchors,untracked,frontmatter,edges,disconnected", ".")
	after, codeAfter := call(".", "--skip", "leaks,orphans,broken,anchors,untracked,frontmatter,edges,disconnected")
	if before != after || codeBefore != codeAfter {
		t.Errorf("flags must parse the same before and after the path\n before (%d): %q\n after  (%d): %q",
			codeBefore, before, codeAfter, after)
	}
	if !strings.Contains(after, "every check skipped") {
		t.Errorf("a --skip after the path must take effect, got %q", after)
	}
}

// A footgun declaration can be a 2000-character CLAUDE.md paragraph. The echo
// exists to say WHICH declaration, not to be read in the terminal, so it is
// capped — untrimmed it buried the file:line payload it is attached to.
func TestFootgunDriftEchoIsTrimmed(t *testing.T) {
	long := "- **Footgun — " + strings.Repeat("x", 2000) + "**"
	var out bytes.Buffer
	printFootgunDrift(&out, []audit.FootgunFinding{{File: "CLAUDE.md", Line: 117, Text: long}}, nil)
	got := out.String()
	if !strings.Contains(got, "CLAUDE.md:117") {
		t.Errorf("the file:line payload must survive: %q", got)
	}
	if strings.Contains(got, strings.Repeat("x", footgunEchoRunes+1)) {
		t.Errorf("declaration echo must be capped at %d runes, got %q", footgunEchoRunes, got)
	}
	if !strings.Contains(got, "…") {
		t.Errorf("a trimmed echo must be marked with an ellipsis: %q", got)
	}
}

// Trimming is rune-safe: it must never split a multi-byte character.
func TestFootgunDriftEchoIsRuneSafe(t *testing.T) {
	var out bytes.Buffer
	printFootgunDrift(&out, []audit.FootgunFinding{{File: "d.md", Line: 1, Text: strings.Repeat("é", 300)}}, nil)
	if !utf8.ValidString(out.String()) {
		t.Errorf("trimmed echo must stay valid UTF-8: %q", out.String())
	}
}

// A linked worktree whose gitdir pointer no longer resolves (its main repo was
// moved, pruned, or is unreachable from a sandbox) is the one failure that looks
// exactly like "you're not in a repo" — the dir has a `.git`, and every ordinary
// git command still fails. Only git's own stderr names the pointer target, so
// the report must carry it; without it the honest conclusion a user reaches is
// "docgraph can't run in a worktree".
func TestRunBrokenWorktreePointerNamesGitCause(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "main")
	wt := filepath.Join(base, "wt")
	os.MkdirAll(main, 0o755)
	git := func(a ...string) {
		if out, err := exec.Command("git", append([]string{"-C", main}, a...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	git("init")
	os.WriteFile(filepath.Join(main, "README.md"), []byte("# r\n"), 0o644)
	git("add", "README.md")
	git("-c", "user.email=a@b", "-c", "user.name=a", "commit", "-m", "init")
	git("worktree", "add", wt, "-b", "feature")
	if err := os.Rename(main, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	code := run([]string{"--leaks-config", noCfg(base), wt}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit = %d, want 2\n%s%s", code, out.String(), errb.String())
	}
	// Assert git's OWN message is carried through, not that it names the gitdir
	// path: git versions disagree on that detail (macOS git prints the worktrees
	// path, Ubuntu's prints "(null)"), and the invariant this test guards is the
	// parenthesised cause existing at all — before the fix there was none.
	if !strings.Contains(errb.String(), "(fatal:") {
		t.Errorf("stderr does not carry git's own cause:\n%s", errb.String())
	}
}

func TestLoadLogConfigDefaultsLevelToOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[log]\nenabled = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadLogConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Level != 1 || !cfg.Active() {
		t.Fatalf("level = %d, active = %v; want 1, true", cfg.Level, cfg.Active())
	}
}

// sessionRepo is a repo on a non-integration branch whose docs/auth.md covers
// src/, with one commit dated well before any test session starts.
type sessionRepo struct {
	t          *testing.T
	dir        string
	transcript string
}

const srcCoversFM = "---\ntype: reference\nlinks:\n  - rel: covers\n    to: src\n---\n\n# Auth\n"

func newSessionRepo(t *testing.T) *sessionRepo {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	r := &sessionRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	r.git("branch", "-M", "wip")
	r.write("docs/auth.md", srcCoversFM)
	r.write("src/base.go", "package src\n")
	r.commitAt("2020-01-01T00:00:00Z", "base")
	r.transcript = filepath.Join(t.TempDir(), "session.jsonl")
	start := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	os.WriteFile(r.transcript, []byte(`{"type":"mode"}`+"\n"+`{"timestamp":"`+start+`"}`+"\n"), 0o644)
	return r
}

func (r *sessionRepo) git(a ...string) {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir, "-c", "user.email=t@t", "-c", "user.name=t"}, a...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v\n%s", a, err, out)
	}
}

func (r *sessionRepo) write(p, c string) {
	full := filepath.Join(r.dir, filepath.FromSlash(p))
	os.MkdirAll(filepath.Dir(full), 0o755)
	os.WriteFile(full, []byte(c), 0o644)
}

// commitAt commits everything, dated at (RFC3339) or now when at is "".
func (r *sessionRepo) commitAt(at, msg string) {
	r.t.Helper()
	r.git("add", "-A")
	cmd := exec.Command("git", "-C", r.dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", msg)
	cmd.Env = os.Environ()
	if at != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+at, "GIT_COMMITTER_DATE="+at)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("commit %s: %v\n%s", msg, err, out)
	}
}

func (r *sessionRepo) change(p, msg string) {
	r.named(p)
	r.write(p, "package src\n// "+msg+"\n")
	r.commitAt("", msg)
}

// stop runs a bare doc-drift as the Stop hook would for session id.
func (r *sessionRepo) stop(id string) (int, string) {
	var errb bytes.Buffer
	payload := ""
	if id != "" {
		payload = fmt.Sprintf(`{"session_id":%q,"transcript_path":%q}`, id, r.transcript)
	}
	code := runDocDrift([]string{r.dir}, strings.NewReader(payload), io.Discard, &errb)
	return code, errb.String()
}

// A session's first Stop sees the commits made since the session started, and
// not the branch's older ones — which here change covered code too.
func TestDocDriftCoversFirstStopIsSessionScoped(t *testing.T) {
	r := newSessionRepo(t)
	r.write("src/old.go", "package src\n")
	r.commitAt("2020-06-01T00:00:00Z", "before the session")
	r.change("src/new.go", "in the session")

	code, msg := r.stop("s1")
	if code != 2 {
		t.Fatalf("covered code changed this session -> want 2, got %d\n%s", code, msg)
	}
	if !strings.Contains(msg, "docs/auth.md covers") || !strings.Contains(msg, "src/new.go") {
		t.Fatalf("want docs/auth.md and src/new.go named, got:\n%s", msg)
	}
	if strings.Contains(msg, "src/old.go") || strings.Contains(msg, "src/base.go") {
		t.Fatalf("pre-session commits must not count, got:\n%s", msg)
	}
}

// With logging on, a covers nag writes a doc-drift record, a quiet Stop writes
// none, and the Stop after the nagged doc is edited logs it as acted — once.
func TestDocDriftLogsNagsAndActedDocs(t *testing.T) {
	r := newSessionRepo(t)
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[log]\nenabled = true\nlevel = 2\n"), 0o644)
	logFile := filepath.Join(t.TempDir(), "usage.jsonl")
	t.Setenv("DOCGRAPH_CONFIG", cfg)
	t.Setenv("DOCGRAPH_LOG", logFile)
	records := func() []audit.UsageRecord {
		b, _ := os.ReadFile(logFile)
		var out []audit.UsageRecord
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var rec audit.UsageRecord
			if l != "" && json.Unmarshal([]byte(l), &rec) == nil {
				out = append(out, rec)
			}
		}
		return out
	}

	r.change("src/a.go", "first")
	if code, msg := r.stop("s1"); code != 2 {
		t.Fatalf("want a covers nag, got %d\n%s", code, msg)
	}
	if recs := records(); len(recs) != 1 || recs[0].Cmd != "doc-drift" || recs[0].Counts["covers"] != 1 {
		t.Fatalf("want one doc-drift record with covers=1, got %+v", recs)
	}
	r.stop("s1")
	if n := len(records()); n != 1 {
		t.Fatalf("a quiet Stop must not log, got %d records", n)
	}
	r.write("docs/auth.md", srcCoversFM+"\nupdated\n")
	r.stop("s1")
	recs := records()
	if len(recs) != 2 || recs[1].Counts["covers_acted"] != 1 || recs[1].Files["covers_acted"][0] != "docs/auth.md" {
		t.Fatalf("want an acted record for docs/auth.md, got %+v", recs)
	}
	r.stop("s1")
	if n := len(records()); n != 2 {
		t.Fatalf("acted is reported once, got %d records", n)
	}
}

// A later Stop sees only the commits since the previous Stop, and a pair already
// raised never blocks the session again.
func TestDocDriftCoversLaterStopSeesOnlyNewCommits(t *testing.T) {
	r := newSessionRepo(t)
	r.change("src/a.go", "first")
	if code, msg := r.stop("s1"); code != 2 {
		t.Fatalf("first Stop -> want 2, got %d\n%s", code, msg)
	}
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("nothing new -> want 0, got %d\n%s", code, msg)
	}
	r.change("src/b.go", "second")
	code, msg := r.stop("s1")
	if code != 2 || !strings.Contains(msg, "src/b.go") || strings.Contains(msg, "src/a.go") {
		t.Fatalf("want a block naming only src/b.go, got %d:\n%s", code, msg)
	}
	r.change("src/b.go", "third")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("pair already raised this session -> want 0, got %d\n%s", code, msg)
	}
}

// Merging another branch in brings its changes, not this session's: the merge
// commit and the merged side's commits are both out of the change set.
func TestDocDriftCoversExcludesMergeCommits(t *testing.T) {
	r := newSessionRepo(t)
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("no change yet -> want 0, got %d\n%s", code, msg)
	}
	r.git("checkout", "-qb", "trunk")
	r.change("src/theirs.go", "someone else's work")
	r.git("checkout", "-q", "wip")
	r.git("merge", "-q", "--no-ff", "-m", "merge trunk", "trunk")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("a merged-in change is not this session's -> want 0, got %d\n%s", code, msg)
	}
}

// The change set is judged whole: touching the doc in a later commit clears a
// finding raised by an earlier one.
func TestDocDriftCoversDocTouchedLaterClears(t *testing.T) {
	r := newSessionRepo(t)
	r.change("src/a.go", "change the code")
	r.write("docs/auth.md", srcCoversFM+"\nUpdated.\n")
	r.commitAt("", "reconcile the doc")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("doc touched in the change set -> want 0, got %d\n%s", code, msg)
	}
}

// Without a payload there is no session, so only the working tree counts.
func TestDocDriftCoversNoPayloadIsWorkingTree(t *testing.T) {
	r := newSessionRepo(t)
	r.change("src/committed.go", "committed")
	if code, msg := r.stop(""); code != 0 {
		t.Fatalf("no payload, clean tree -> want 0, got %d\n%s", code, msg)
	}
	r.write("src/dirty.go", "package src\n")
	code, msg := r.stop("")
	if code != 2 || !strings.Contains(msg, "src/dirty.go") || strings.Contains(msg, "src/committed.go") {
		t.Fatalf("want a block naming only the uncommitted file, got %d:\n%s", code, msg)
	}
	// A manual run keeps no seen set: the same finding is reported every run.
	if code, msg := r.stop(""); code != 2 || !strings.Contains(msg, "src/dirty.go") {
		t.Fatalf("no payload, second run -> want the same block again, got %d:\n%s", code, msg)
	}
}

// On a trunk the symbol scan covers what the session committed since its last
// Stop, not only the uncommitted tree — but never commits from before the session.
func TestDocDriftTrunkScansSessionCommits(t *testing.T) {
	r := newSessionRepo(t)
	r.write("src/w.go", "package src\n\ntype OldWidget struct{}\ntype NewWidget struct{}\ntype MidWidget struct{}\n")
	r.write("docs/widgets.md", "---\ntype: reference\n---\n\nOldWidget, NewWidget, MidWidget and PreWidget.\n")
	r.write("src/pre.go", "package src\n\ntype PreWidget struct{}\n")
	r.commitAt("2020-01-02T00:00:00Z", "widgets")
	r.write("src/pre.go", "package src\n")
	r.commitAt("2020-01-03T00:00:00Z", "drop PreWidget before the session")

	r.named("src/w.go")
	r.write("src/w.go", "package src\n\ntype NewWidget struct{}\ntype MidWidget struct{}\n")
	r.commitAt("", "drop OldWidget in the session")
	code, msg := r.stop("s1")
	if code != 2 || !strings.Contains(msg, "`OldWidget`") || strings.Contains(msg, "`PreWidget`") {
		t.Fatalf("committed-this-session removal -> want 2 naming only OldWidget, got %d:\n%s", code, msg)
	}

	r.write("src/w.go", "package src\n\ntype MidWidget struct{}\n")
	code, msg = r.stop("s1")
	if code != 2 || !strings.Contains(msg, "`NewWidget`") || strings.Contains(msg, "`PreWidget`") {
		t.Fatalf("uncommitted removal -> want 2 naming NewWidget, got %d:\n%s", code, msg)
	}

	r.commitAt("", "drop NewWidget")
	r.write("src/w.go", "package src\n")
	r.commitAt("", "drop MidWidget")
	code, msg = r.stop("s1")
	if code != 2 || !strings.Contains(msg, "`MidWidget`") || strings.Contains(msg, "`PreWidget`") {
		t.Fatalf("commits since the last Stop -> want 2 naming MidWidget, got %d:\n%s", code, msg)
	}
}

// A commit another agent landed on the shared trunk inside this session's
// window is not this session's to reconcile: it must not block this Stop.
func TestDocDriftTrunkIgnoresOtherSessionsCommits(t *testing.T) {
	r := newSessionRepo(t)
	r.write("src/w.go", "package src\n\ntype OldWidget struct{}\n")
	r.write("docs/widgets.md", "---\ntype: reference\n---\n\nOldWidget.\n")
	r.commitAt("2020-01-02T00:00:00Z", "widgets")

	r.write("src/w.go", "package src\n")
	r.commitAt("", "another agent drops OldWidget")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("foreign commit -> want 0, got %d:\n%s", code, msg)
	}
}

// --range is the deterministic manual check: that spec, no state, every run.
func TestDocDriftCoversRangeIsUnguarded(t *testing.T) {
	r := newSessionRepo(t)
	r.change("src/a.go", "change")
	for i := 0; i < 2; i++ {
		var errb bytes.Buffer
		if code := runDocDrift([]string{"--range", "HEAD~1..HEAD", r.dir}, strings.NewReader(""), io.Discard, &errb); code != 2 {
			t.Fatalf("run %d: want 2 every time, got %d\n%s", i, code, errb.String())
		}
	}
}

func TestDocDriftCoversOffSwitch(t *testing.T) {
	r := newSessionRepo(t)
	r.change("src/a.go", "change")
	t.Setenv("DOCGRAPH_COVERS_OFF", "1")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("DOCGRAPH_COVERS_OFF -> want 0, got %d\n%s", code, msg)
	}
}

// A doc edit from before the previous Stop does not clear code changed after it:
// each Stop's change set starts at the HEAD the previous Stop saw.
func TestDocDriftCoversEarlierDocEditDoesNotClearLaterCode(t *testing.T) {
	r := newSessionRepo(t)
	r.write("docs/auth.md", srcCoversFM+"\nEdited first.\n")
	r.commitAt("", "doc edit")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("doc-only change -> want 0, got %d\n%s", code, msg)
	}
	r.change("src/b.go", "code after the doc edit")
	if code, msg := r.stop("s1"); code != 2 || !strings.Contains(msg, "src/b.go") {
		t.Fatalf("code changed after the doc edit -> want 2 naming src/b.go, got %d:\n%s", code, msg)
	}
}

// named records in the session transcript an Edit tool call on p, as the
// harness would when this session edits the file.
func (r *sessionRepo) named(p string) {
	f, err := os.OpenFile(r.transcript, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":%q}}]}}`+"\n", filepath.Join(r.dir, p))
}

// A commit inside the session's window that this session's tool calls never
// named — another session sharing the branch — is not this session's to reconcile.
func TestDocDriftCoversIgnoresOtherSessionsCommits(t *testing.T) {
	r := newSessionRepo(t)
	r.write("src/theirs.go", "package src\n")
	r.commitAt("", "another session's commit")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("unnamed path -> want 0, got %d\n%s", code, msg)
	}
	r.change("src/mine.go", "this session's commit")
	if code, msg := r.stop("s1"); code != 2 || strings.Contains(msg, "theirs.go") {
		t.Fatalf("want a block naming only this session's file, got %d:\n%s", code, msg)
	}
}

// An edit to a same-named file elsewhere — another repo, another directory —
// does not make another session's change to this repo's path this session's.
func TestDocDriftCoversEditMatchesWholePath(t *testing.T) {
	r := newSessionRepo(t)
	r.toolUse("Edit", fmt.Sprintf(`{"file_path":%q}`, filepath.Join(t.TempDir(), "src/theirs.go")))
	r.toolUse("Edit", fmt.Sprintf(`{"file_path":%q}`, filepath.Join(r.dir, "vendor/src/theirs.go")))
	r.write("src/theirs.go", "package src\n")
	r.commitAt("", "another session's commit")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("only same-suffix edits elsewhere -> want 0, got %d\n%s", code, msg)
	}
}

// subagent creates subagent id's transcript where the harness keeps it, beside
// the session's, and returns its path.
func (r *sessionRepo) subagent(id string) string {
	sub := filepath.Join(strings.TrimSuffix(r.transcript, ".jsonl"), "subagents")
	os.MkdirAll(sub, 0o755)
	p := filepath.Join(sub, "agent-"+id+".jsonl")
	start := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	os.WriteFile(p, []byte(`{"timestamp":"`+start+`"}`+"\n"), 0o644)
	return p
}

// asAgent runs fn with the transcript helpers writing to transcript.
func (r *sessionRepo) asAgent(transcript string, fn func()) {
	parent := r.transcript
	r.transcript = transcript
	defer func() { r.transcript = parent }()
	fn()
}

// subagentStop runs a bare doc-drift as the SubagentStop hook would for
// subagent id of session.
func (r *sessionRepo) subagentStop(session, id, transcript string) (int, string) {
	var errb bytes.Buffer
	payload := fmt.Sprintf(`{"session_id":%q,"transcript_path":%q,"agent_id":%q,"agent_transcript_path":%q}`, session, r.transcript, id, transcript)
	code := runDocDrift([]string{r.dir}, strings.NewReader(payload), io.Discard, &errb)
	return code, errb.String()
}

// A parent that stops while its background subagent is mid-edit is not told
// about the subagent's file: the subagent owns it and is still working on it.
func TestDocDriftCoversParentSkipsSubagentEdits(t *testing.T) {
	r := newSessionRepo(t)
	r.asAgent(r.subagent("a1"), func() {
		r.named("src/sub.go")
		r.write("src/sub.go", "package src\n// in progress\n")
	})
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("subagent's uncommitted edit at the parent's Stop -> want 0, got %d:\n%s", code, msg)
	}
	r.asAgent(r.subagent("a2"), func() { r.change("src/sub2.go", "a subagent's commit") })
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("subagent's commit at the parent's Stop -> want 0, got %d:\n%s", code, msg)
	}
}

// A subagent is checked on its own work when it stops, and only its own: not
// the parent's edits, nor a sibling subagent's.
func TestDocDriftCoversSubagentStopChecksItsOwnWork(t *testing.T) {
	r := newSessionRepo(t)
	r.named("src/parent.go")
	r.write("src/parent.go", "package src\n// parent\n")
	sib := r.subagent("b")
	r.asAgent(sib, func() {
		r.named("src/sibling.go")
		r.write("src/sibling.go", "package src\n// sibling\n")
	})
	mine := r.subagent("a")
	r.asAgent(mine, func() {
		r.named("src/sub.go")
		r.write("src/sub.go", "package src\n// mine\n")
	})
	code, msg := r.subagentStop("s1", "a", mine)
	if code != 2 || !strings.Contains(msg, "src/sub.go") {
		t.Fatalf("subagent's own edit at its Stop -> want 2 naming src/sub.go, got %d:\n%s", code, msg)
	}
	if strings.Contains(msg, "src/parent.go") || strings.Contains(msg, "src/sibling.go") {
		t.Fatalf("only the subagent's own file is its to reconcile, got:\n%s", msg)
	}
	if code, msg := r.subagentStop("s1", "a", mine); code != 0 {
		t.Fatalf("same pair again at the subagent's next Stop -> want 0, got %d:\n%s", code, msg)
	}
	if code, msg := r.stop("s1"); code != 2 || !strings.Contains(msg, "src/parent.go") || strings.Contains(msg, "src/sub.go") {
		t.Fatalf("the parent keeps its own state and its own file -> want 2 naming only src/parent.go, got %d:\n%s", code, msg)
	}
}

// A SubagentStop that names no subagent transcript cannot be attributed, so it
// checks nothing rather than blame the subagent for everyone's changes.
func TestDocDriftSubagentStopWithoutTranscriptIsSilent(t *testing.T) {
	r := newSessionRepo(t)
	r.named("src/parent.go")
	r.write("src/parent.go", "package src\n// parent\n")
	if code, msg := r.subagentStop("s1", "a", ""); code != 0 {
		t.Fatalf("unattributable SubagentStop -> want 0, got %d:\n%s", code, msg)
	}
}

// toolUse records in the session transcript a tool call with the given input.
func (r *sessionRepo) toolUse(name, input string) {
	r.appendTranscript(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"` + name + `","input":` + input + `}]}}`)
}

// toolResult records in the session transcript a tool result carrying out.
func (r *sessionRepo) toolResult(out string) {
	b, _ := json.Marshal(out)
	r.appendTranscript(`{"type":"user","message":{"content":[{"type":"tool_result","content":` + string(b) + `}]}}`)
}

func (r *sessionRepo) appendTranscript(line string) {
	f, err := os.OpenFile(r.transcript, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// Reading or grepping a file another session changed does not make its change
// this session's.
func TestDocDriftCoversIgnoresReadOnlyMentions(t *testing.T) {
	r := newSessionRepo(t)
	abs := filepath.Join(r.dir, "src/theirs.go")
	r.toolUse("Bash", fmt.Sprintf(`{"command":%q}`, "grep -n foo src/theirs.go"))
	r.toolUse("Read", fmt.Sprintf(`{"file_path":%q}`, abs))
	r.toolUse("Agent", fmt.Sprintf(`{"prompt":%q}`, "look at src/theirs.go"))
	r.write("src/theirs.go", "package src\n")
	r.commitAt("", "another session's commit")
	if code, msg := r.stop("s1"); code != 0 {
		t.Fatalf("only read-only mentions -> want 0, got %d\n%s", code, msg)
	}
}

// A file this session changed from the shell, never through an edit tool, is
// still its own once the session commits it.
func TestDocDriftCoversCountsSessionCommits(t *testing.T) {
	r := newSessionRepo(t)
	r.write("src/sed.go", "package src\n")
	r.commitAt("", "edited with sed")
	out, _ := exec.Command("git", "-C", r.dir, "rev-parse", "--short", "HEAD").Output()
	r.toolResult(fmt.Sprintf("[wip %s] edited with sed\n 1 file changed", strings.TrimSpace(string(out))))
	if code, msg := r.stop("s1"); code != 2 || !strings.Contains(msg, "src/sed.go") {
		t.Fatalf("this session's commit -> want 2 naming src/sed.go, got %d:\n%s", code, msg)
	}
}

// A session that moves into a linked worktree of the same repo is still one
// session: a pair raised in the main checkout does not block again there.
func TestDocDriftCoversOncePerSessionAcrossWorktrees(t *testing.T) {
	r := newSessionRepo(t)
	r.change("src/a.go", "change")
	if code, msg := r.stop("s1"); code != 2 {
		t.Fatalf("first Stop -> want 2, got %d\n%s", code, msg)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	r.git("worktree", "add", "-q", "-b", "feature", wt)
	main := r.dir
	r.dir = wt
	r.change("src/a.go", "change again in the worktree")
	code, msg := r.stop("s1")
	r.dir = main
	if code != 0 {
		t.Fatalf("pair already raised this session -> want 0, got %d\n%s", code, msg)
	}
}

// A flag error used to fall through with the path argument dropped, auditing
// the cwd instead and printing "clean" for a repo that was never checked.
func TestBadFlagExits2WithoutRunning(t *testing.T) {
	dir := mkRepo(t) // has a broken link: a real run exits 1
	for name, f := range map[string]func([]string, io.Writer, io.Writer) int{
		"run":           run,
		"install-hook":  runInstallHook,
		"footgun-drift": func(a []string, o, e io.Writer) int { return runFootgunDrift(a, strings.NewReader(""), o, e) },
	} {
		var out, errb bytes.Buffer
		if code := f([]string{dir, "--skp", "leaks"}, &out, &errb); code != 2 {
			t.Errorf("%s: bad flag want exit 2, got %d\nstdout: %s", name, code, out.String())
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"--help"}, &out, &errb); code != 0 || strings.Contains(out.String(), "BROKEN") {
		t.Errorf("--help want exit 0 without an audit, got %d\n%s", code, out.String())
	}
}

func TestInstallHookSkipWithSpaceStaysOneArgument(t *testing.T) {
	dir := mkRepo(t)
	var out, errb bytes.Buffer
	if code := runInstallHook([]string{"--skip", "orphans, leaks", dir}, &out, &errb); code != 0 {
		t.Fatalf("install-hook exit %d: %s", code, errb.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, ".githooks", "pre-push"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"$bin" --skip leaks,orphans .`) && !strings.Contains(string(b), `"$bin" --skip orphans,leaks .`) {
		t.Fatalf("skip value must be one comma-joined word:\n%s", b)
	}
}

func TestPrePushZeroSHAAnyLength(t *testing.T) {
	z := strings.Repeat("0", 64)
	in := "refs/heads/gone " + z + " refs/heads/gone " + strings.Repeat("a", 64) + "\n"
	if got := rangesFromPrePushStdin(strings.NewReader(in), t.TempDir()); len(got) != 0 {
		t.Fatalf("a SHA-256 deletion must be skipped, got %+v", got)
	}
}

// Agents filter push output (`git push -q 2>&1 | tail -2`, `| grep -v docgraph`),
// so a push nag that names its docs mid-message and ends on fixed guidance
// reaches them as "advisory, push not blocked" with no doc in sight. The last
// line names the subjects without the word "docgraph", and the line before it
// is a rerun that reproduces the whole message.
func TestPushNagsEndNamingTheirSubject(t *testing.T) {
	dir, base, head := commitRepoMain(t,
		map[string]string{"docs/auth.md": coversFM, "src/auth.go": "package auth\n", "CLAUDE.md": "intro\n"},
		map[string]string{"src/auth.go": "package auth\n\nfunc Login() {}\n", "CLAUDE.md": "intro\n\n- **Footgun:** no why.\n"},
	)
	rng := shortRev(base) + ".." + shortRev(head)
	for _, tc := range []struct {
		name, subject string
		run           func(args []string, stdin io.Reader, stdout, stderr io.Writer) int
	}{
		{"covers-drift", "docs/auth.md", runCoversDrift},
		{"footgun-drift", "CLAUDE.md:3", runFootgunDrift},
	} {
		var out, errb bytes.Buffer
		tc.run([]string{"--range", base + ".." + head, dir}, strings.NewReader(""), &out, &errb)
		lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
		if len(lines) < 2 {
			t.Fatalf("%s: want a message, got %q", tc.name, out.String())
		}
		last, rerun := lines[len(lines)-1], lines[len(lines)-2]
		if !strings.Contains(last, tc.subject) || strings.Contains(last, "docgraph") {
			t.Errorf("%s: last line must name %s and survive `grep -v docgraph`, got %q", tc.name, tc.subject, last)
		}
		if want := "docgraph " + tc.name + " --range " + rng; !strings.Contains(rerun, want) {
			t.Errorf("%s: second-last line must be the rerun %q, got %q", tc.name, want, rerun)
		}
	}
}

// Every nag lands in an agent's context; an unbounded list (a doc covering a
// directory, a symbol named on 40 lines) is context burnt for nothing.
func TestNagListsAreCapped(t *testing.T) {
	var paths []string
	var hits []audit.DocHit
	for i := 0; i < 20; i++ {
		paths = append(paths, fmt.Sprintf("src/f%02d.go", i))
		hits = append(hits, audit.DocHit{File: "docs/a.md", Line: i + 1, Text: strings.Repeat("y", 400)})
	}
	var b bytes.Buffer
	reportDocDrift(&b,
		[]audit.DocDriftFinding{{Symbol: "OldWidget", Kind: audit.Dangling, Hits: hits}},
		[]audit.CoversFinding{{Doc: "docs/a.md", Paths: paths}})
	got := b.String()
	if strings.Contains(got, "src/f05.go") || !strings.Contains(got, "+15 more") {
		t.Errorf("covered paths must be capped at %d with a +N more, got:\n%s", nagListCap, got)
	}
	if strings.Contains(got, "docs/a.md:6:") {
		t.Errorf("hits must be capped at %d, got:\n%s", nagListCap, got)
	}
	if strings.Contains(got, strings.Repeat("y", footgunEchoRunes+1)) {
		t.Errorf("hit text must be trimmed like every other echo, got:\n%s", got)
	}
	if len(got) > 1500 {
		t.Errorf("a doc-drift nag with 40 capped items is %d bytes — keep it under 1500:\n%s", len(got), got)
	}
}

// The gate's failure output is read by an agent whose push just failed: it
// needs the findings and how to fix each, not a description of the tool.
func TestFailureReportIsLean(t *testing.T) {
	var b bytes.Buffer
	rep := audit.Report{Roots: []string{"README.md"}, Orphans: []string{"b.md"}, BrokenLinks: []audit.BrokenLink{{Source: "README.md", Line: 2, Target: "a.md"}}}
	printReport(&b, rep, nil, map[string]bool{"orphans": true, "broken": true})
	got := b.String()
	if !strings.Contains(got, "b.md") || !strings.Contains(got, "README.md:2 → a.md") || !strings.Contains(got, "aborted") {
		t.Errorf("want both findings and why the push failed, got:\n%s", got)
	}
	if len(got) > 700 {
		t.Errorf("a 2-finding failure report is %d bytes — keep it under 700:\n%s", len(got), got)
	}
}

// An anchor finding prints its own section and fix line, apart from broken links.
func TestReportPrintsBrokenAnchors(t *testing.T) {
	var b bytes.Buffer
	rep := audit.Report{Roots: []string{"README.md"}, BrokenAnchors: []audit.BrokenLink{{Source: "docs/approvals.md", Line: 7, Target: "docs/regulation.md#rates"}}}
	if !printReport(&b, rep, nil, map[string]bool{"anchors": true, "broken": true}) {
		t.Fatal("an anchor finding must fail the gate")
	}
	got := b.String()
	for _, want := range []string{"ANCHORS (1)", "docs/approvals.md:7 → docs/regulation.md#rates", "ANCHOR "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "BROKEN") {
		t.Errorf("an anchor finding is not a broken link:\n%s", got)
	}
	b.Reset()
	if printReport(&b, rep, nil, map[string]bool{"broken": true}) {
		t.Errorf("--skip anchors must silence it, got:\n%s", b.String())
	}
}

// The summary line git prints for a commit it creates names the commit in every form a
// session meets, a detached HEAD included.
func TestCommitLineMatchesEveryCommitSummaryForm(t *testing.T) {
	for line, sha := range map[string]string{
		"[main 1a2b3c4] subject":                 "1a2b3c4",
		"[dev (root-commit) 1a2b3c4] subject":    "1a2b3c4",
		"[detached HEAD 1a2b3c4] subject":        "1a2b3c4",
		"[feature/x 0123456789abcdef] a subject": "0123456789abcdef",
	} {
		m := commitLine.FindStringSubmatch(line)
		if m == nil || m[1] != sha {
			t.Errorf("%q: got %v, want sha %s", line, m, sha)
		}
	}
}
