package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/lockyc/docgraph/v3/internal/audit"
)

// notARepo reports a GitRoot failure, appending git's own explanation when it
// has one. The case that needs it: a linked worktree whose `.git` gitdir pointer
// no longer resolves (main repo moved or pruned, or unreachable from a sandbox)
// — the bare message reads as "docgraph can't run in a worktree", which is wrong
// and unactionable, while git's stderr names the dangling pointer target.
func notARepo(stderr io.Writer, path string, err error) int {
	if msg := strings.TrimSpace(fmt.Sprint(err)); msg != "" && !strings.Contains(msg, "exit status") {
		fmt.Fprintf(stderr, "docgraph: not a git repository: %s (%s)\n", path, msg)
	} else {
		fmt.Fprintf(stderr, "docgraph: not a git repository: %s\n", path)
	}
	return 2
}

type multiFlag []string

func (m *multiFlag) String() string     { return "" }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "install-hook":
			os.Exit(runInstallHook(args[1:], os.Stdout, os.Stderr))
		case "leaks-rules":
			os.Exit(runLeaksRules(args[1:], os.Stdout, os.Stderr))
		case "footgun-drift":
			os.Exit(runFootgunDrift(args[1:], os.Stdin, os.Stdout, os.Stderr))
		case "covers-drift":
			os.Exit(runCoversDrift(args[1:], os.Stdin, os.Stdout, os.Stderr))
		case "doc-drift":
			os.Exit(runDocDrift(args[1:], os.Stdin, os.Stdout, os.Stderr))
		case "schema":
			os.Exit(runSchema(os.Stdout))
		case "covers":
			os.Exit(runCovers(args[1:], os.Stdout, os.Stderr))
		case "index":
			os.Exit(runIndex(args[1:], os.Stdout, os.Stderr))
		case "stale":
			os.Exit(runStale(args[1:], os.Stdout, os.Stderr))
		case "graph":
			os.Exit(runGraph(args[1:], os.Stdout, os.Stderr))
		case "reflow":
			os.Exit(runReflow(args[1:], os.Stdout, os.Stderr))
		case "version", "--version", "-v":
			fmt.Println("docgraph " + version)
			os.Exit(0)
		}
	}
	os.Exit(run(args, os.Stdout, os.Stderr))
}

// checksFlagRemoved reports (with a migration message) whether args still use the
// removed --checks flag. docgraph enforces every check by default now — an
// allow-list of checks to *run* can't enforce, because a newly-added check is
// silently absent from every existing --checks list. Excluding a check is the
// explicit exception (--skip). Old hooks bake in `--checks …`, so a clear message
// beats flag's cryptic "flag provided but not defined".
func checksFlagRemoved(args []string, stderr io.Writer) bool {
	for _, a := range args {
		if a == "--checks" || a == "-checks" ||
			strings.HasPrefix(a, "--checks=") || strings.HasPrefix(a, "-checks=") {
			fmt.Fprintln(stderr, "docgraph: --checks was removed in v2 — all checks are enforced by default.")
			fmt.Fprintln(stderr, "  exclude one with --skip <check[,check]>, and regenerate any installed hook:")
			fmt.Fprintln(stderr, "  docgraph install-hook --force")
			return true
		}
	}
	return false
}

// runInstallHook writes a tracked .githooks/pre-push that runs docgraph, and
// points core.hooksPath at .githooks (activated for this clone). The hook fails
// closed: if docgraph isn't installed the push is blocked, because a gate that
// silently skips when its tool is missing is a false green, not a gate.
func runInstallHook(args []string, stdout, stderr io.Writer) int {
	if checksFlagRemoved(args, stderr) {
		return 2
	}
	fs := flag.NewFlagSet("docgraph install-hook", flag.ContinueOnError)
	fs.SetOutput(stderr)
	skip := fs.String("skip", "", "checks to EXCLUDE from the gate, comma-separated (default: none — all enforced)")
	var ignores multiFlag
	fs.Var(&ignores, "ignore", "path glob to exclude from the gated scan (repeatable)")
	force := fs.Bool("force", false, "overwrite an existing .githooks/pre-push")
	noFootgun := fs.Bool("no-footgun-drift", false, "omit the diff-scoped footgun-drift check from the generated hook")
	noCovers := fs.Bool("no-covers-drift", false, "omit the diff-scoped covers-drift check from the generated hook")
	positional, perr := parseArgs(fs, args)
	if perr != nil {
		return flagExit(perr)
	}
	selected, err := parseSkip(*skip)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	// Re-derive the value from the parsed set: hookScript writes it as one shell
	// word, and a user's "orphans, leaks" would otherwise split into two.
	var skipped []string
	for _, name := range checkNames {
		if !selected[name] {
			skipped = append(skipped, name)
		}
	}
	*skip = strings.Join(skipped, ",")
	path := "."
	if len(positional) > 0 {
		path = positional[0]
	}
	root, err := audit.GitRoot(path)
	if err != nil {
		return notARepo(stderr, path, err)
	}
	hookPath := filepath.Join(root, ".githooks", "pre-push")
	if _, err := os.Stat(hookPath); err == nil && !*force {
		fmt.Fprintf(stderr, "docgraph: %s already exists — integrate manually or pass --force\n", filepath.Join(".githooks", "pre-push"))
		return 2
	}
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	if err := os.WriteFile(hookPath, []byte(hookScript(*skip, ignores, *noFootgun, *noCovers)), 0o755); err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	if err := audit.GitCmd(root, "config", "core.hooksPath", ".githooks").Run(); err != nil {
		fmt.Fprintf(stderr, "docgraph: git config core.hooksPath failed: %v\n", err)
		return 2
	}
	if *skip == "" {
		fmt.Fprintln(stdout, "installed .githooks/pre-push (enforcing all checks); core.hooksPath -> .githooks")
	} else {
		fmt.Fprintf(stdout, "installed .githooks/pre-push (enforcing all checks except %s); core.hooksPath -> .githooks\n", *skip)
	}
	return 0
}

// runLeaksRules exports the global leak config as a git-filter-repo --replace-text
// rules file on stdout (rules only — filter-repo has no comment syntax), with
// warnings + a drop summary on stderr. It is NON-destructive: it reads only the
// TOML, never git history; the actual history rewrite is a separate, external
// `git filter-repo --replace-text` step. Config resolution and the absent/malformed
// exit contract mirror the leaks scan.
func runLeaksRules(args []string, stdout, stderr io.Writer) int {
	if checksFlagRemoved(args, stderr) {
		return 2
	}
	fs := flag.NewFlagSet("docgraph leaks-rules", flag.ContinueOnError)
	fs.SetOutput(stderr)
	leaksConfig := fs.String("leaks-config", "", "path to the global leaks.toml (default: $DOCGRAPH_LEAKS or $XDG_CONFIG_HOME/docgraph/leaks.toml, else ~/.config/docgraph/leaks.toml)")
	if _, perr := parseArgs(fs, args); perr != nil {
		return flagExit(perr)
	}
	cfgPath, err := resolveLeaksConfig(*leaksConfig)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	cfg, err := loadLeakConfig(cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		// Absent config is NOT fatal (same stance as the scan): the global rules file
		// is the normal machine-local-only artifact, absent in CI / fresh clones.
		fmt.Fprintf(stderr, "docgraph: no leak rules file at %s — nothing to export.\n", cfgPath)
		return 0
	} else if err != nil {
		fmt.Fprintf(stderr, "docgraph: leaks config %s: %v\n", cfgPath, err)
		return 2
	}
	// Malformed regex / non-absolute [[dir]] path aren't caught by TOML decode —
	// validate via the same compile the scan runs. Fatal, like the scan.
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(stderr, "docgraph: leaks config %s: %v\n", cfgPath, err)
		return 2
	}
	lines, dropped := audit.ReplaceTextRules(cfg)
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	if dropped.Allows > 0 || dropped.Dirs > 0 {
		fmt.Fprintf(stderr, "docgraph: leaks-rules ignores %d allow/allow_regex and %d [[dir]] rule(s) — filter-repo\n", dropped.Allows, dropped.Dirs)
		fmt.Fprintln(stderr, "  rewrites by content across all paths/history, so exceptions and dir-scoping do not")
		fmt.Fprintln(stderr, "  apply. Review the rewrite result.")
	}
	return 0
}

// docgraphBinFunc returns the docgraph_bin() shell function the generated hook
// uses to resolve docgraph even under a minimal hook PATH. Git runs hooks with
// whatever PATH the caller had; GUI clients and some agent harnesses push with a
// bare PATH that omits ~/go/bin, so 'command -v docgraph' alone is unreliable and
// would make the gate fail-closed (blocked) purely because it couldn't see an
// installed binary. Fall back to the Go install dirs before giving up. Both the
// whole-state check, footgun-drift and covers-drift share this one resolution; do not retype
// it inline a second time.
func docgraphBinFunc() string {
	return `docgraph_bin() {
  if command -v docgraph >/dev/null 2>&1; then command -v docgraph; return; fi
  local d
  for d in "${GOBIN:-}" "${GOPATH:+${GOPATH%%:*}/bin}" "$HOME/go/bin"; do
    [ -n "$d" ] && [ -x "$d/docgraph" ] && { printf '%s\n' "$d/docgraph"; return; }
  done
  if command -v go >/dev/null 2>&1; then
    d="$(go env GOBIN 2>/dev/null)"; [ -z "$d" ] && d="$(go env GOPATH 2>/dev/null)/bin"
    [ -x "$d/docgraph" ] && { printf '%s\n' "$d/docgraph"; return; }
  fi
  return 1
}`
}

// hookScript generates the tracked .githooks/pre-push gate. It runs the
// whole-state check (`docgraph .`) and then the diff-scoped riders — unless
// noFootgun, `docgraph footgun-drift`; unless noCovers, `docgraph covers-drift`
// — each fed git's pre-push stdin (ref lines: local/remote SHA pairs for what's
// being pushed) so they can scope themselves to the pushed commit range. The
// whole-state line is a plain command, not `exec` — `exec` would replace the
// shell process, so a failing `docgraph .` would never reach the rider lines
// below it. Under `set -e` a non-zero exit from the whole-state command aborts
// the script (and the push) immediately, so its fail-closed behavior is
// unchanged. Both rider lines are ADVISORY (`|| true`, and each subcommand exits
// 0 on findings): they print a nag but never block.
func hookScript(skip string, ignores []string, noFootgun, noCovers bool) string {
	args := ""
	if skip != "" {
		args += " --skip " + skip
	}
	for _, g := range ignores {
		args += " --ignore " + shellQuote(g)
	}
	stateLine := `"$bin"` + args + ` .`
	footgun := ""
	if !noFootgun {
		// Advisory, never blocks: footgun-drift exits 0 on findings, and `|| true`
		// swallows even an operational error so this line can never abort a push.
		footgun = `
# Diff-scoped ADVISORY nag: footgun declarations ADDED in the pushed range. Never blocks.
printf '%s' "$refs" | "$bin" footgun-drift . || true`
	}
	covers := ""
	if !noCovers {
		// Advisory on the same terms as footgun-drift above: covers-drift exits 0 on
		// findings, and `|| true` swallows even an operational error.
		covers = `
# Diff-scoped ADVISORY nag: docs whose 'covers' edge points at code this push changed. Never blocks.
printf '%s' "$refs" | "$bin" covers-drift . || true`
	}
	return `#!/usr/bin/env bash
# docgraph pre-push gate — installed by 'docgraph install-hook'. Activated per
# clone via core.hooksPath -> .githooks. Fails closed: if docgraph can't be found
# the push is blocked (install: go install ` + modulePath() + `@latest).
set -euo pipefail
refs="$(cat)"   # git feeds pre-push ref lines on stdin; captured before running anything

` + docgraphBinFunc() + `

if ! bin="$(docgraph_bin)"; then
  echo "docgraph: not found on PATH or in the Go bin dir — push blocked (fail-closed)." >&2
  echo "  install it: go install ` + modulePath() + `@latest" >&2
  exit 1
fi
` + stateLine + footgun + covers + `
`
}

// shellQuote single-quotes s for bash, closing and reopening the quotes around
// each embedded `'`, so a glob lands in the generated hook as one literal word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var checkNames = audit.CheckNames()

func run(args []string, stdout, stderr io.Writer) int {
	if checksFlagRemoved(args, stderr) {
		return 2
	}
	fs := flag.NewFlagSet("docgraph", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var roots, ignores multiFlag
	fs.Var(&roots, "root", "extra root doc to start reachability from (repeatable)")
	fs.Var(&ignores, "ignore", "glob to exclude from checks (repeatable)")
	skip := fs.String("skip", "", "checks to EXCLUDE, comma-separated (default: none, so all are enforced: "+strings.Join(checkNames, ",")+")")
	leaksConfig := fs.String("leaks-config", "", "path to the global leaks.toml (default: $DOCGRAPH_LEAKS or $XDG_CONFIG_HOME/docgraph/leaks.toml, else ~/.config/docgraph/leaks.toml)")
	config := fs.String("config", "", "path to the global config.toml, holding [log] (default: $DOCGRAPH_CONFIG or $XDG_CONFIG_HOME/docgraph/config.toml)")
	positional, perr := parseArgs(fs, args)
	if perr != nil {
		return flagExit(perr)
	}
	selected, err := parseSkip(*skip)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	if len(selected) == 0 {
		fmt.Fprintln(stderr, "docgraph: every check skipped — nothing is being enforced")
	}
	path := "."
	if len(positional) > 0 {
		path = positional[0]
	}
	root, err := audit.GitRoot(path)
	if err != nil {
		return notARepo(stderr, path, err)
	}
	rep, err := audit.Audit(root, audit.Options{ExtraRoots: roots, Ignores: ignores})
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	var leaks []audit.LeakFinding
	if selected["leaks"] {
		cfgPath, err := resolveLeaksConfig(*leaksConfig)
		if err != nil {
			fmt.Fprintf(stderr, "docgraph: %v\n", err)
			return 2
		}
		cfg, err := loadLeakConfig(cfgPath)
		if errors.Is(err, os.ErrNotExist) {
			// Absent config is NOT fatal: leaks runs by default (incl. CI, which has
			// no machine-local config), so a hard-fail would brick every push there.
			// The config is the sole source of rules — with none, the scan is a no-op,
			// and the warning nudges the owner to define their footprint file.
			fmt.Fprintf(stderr, "docgraph: no leak rules file at %s — the leaks check has no rules, so nothing is scanned;\n", cfgPath)
			fmt.Fprintln(stderr, "  add one (or pass --leaks-config) to define your leak patterns.")
			cfg = audit.LeakConfig{}
		} else if err != nil {
			// Present-but-malformed TOML IS fatal: a real config bug, not "not set up yet".
			fmt.Fprintf(stderr, "docgraph: leaks config %s: %v\n", cfgPath, err)
			return 2
		}
		leaks, err = audit.LeakScanCached(root, cfg, ignores, leakCache(root))
		if err != nil {
			// A bad regexp in an otherwise-valid config surfaces here — also fatal.
			fmt.Fprintf(stderr, "docgraph: leaks config %s: %v\n", cfgPath, err)
			return 2
		}
	}
	findings := printReport(stdout, rep, leaks, selected)
	exit := 0
	if findings {
		exit = 1
	}
	maybeLog(*config, "run", root, exit, rep, leaks, selected, stderr)
	return exit
}

// maybeLog appends one usage record for this run when logging is opted in. It is
// best-effort and side-channel: it never changes the exit code and never returns an
// error. DOCGRAPH_NO_LOG short-circuits it. A malformed config.toml is warned about
// and disables logging — NOT fatal, unlike a malformed leaks.toml: logging is
// auxiliary, so a log-config typo must not block a push.
func maybeLog(configFlag, cmd, root string, exit int, rep audit.Report, leaks []audit.LeakFinding, sel map[string]bool, stderr io.Writer) {
	logPath, level, ok := logTarget(configFlag, stderr)
	if !ok {
		return
	}
	rec := audit.BuildRecord(cmd, root, version, exit, rep, leaks, sel, level, time.Now())
	_ = audit.LogRun(logPath, rec) // best-effort: a gate never fails because the log is unwritable.
}

// runReflow rewrites hard-wrapped Markdown prose to one line per paragraph, list
// item and quote (audit.Reflow), in the named files or, with none, every tracked
// doc outside the ignores. --check writes nothing, lists what would change and
// exits 1 when anything would. A file whose words a reflow would change is
// refused, named on stderr, and left as it is (exit 2).
func runReflow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docgraph reflow", flag.ContinueOnError)
	fs.SetOutput(stderr)
	check := fs.Bool("check", false, "list the files a reflow would change, write nothing, exit 1 if any")
	var ignores multiFlag
	fs.Var(&ignores, "ignore", "glob to exclude (repeatable)")
	files, perr := parseArgs(fs, args)
	if perr != nil {
		return flagExit(perr)
	}
	root, err := audit.GitRoot(".")
	if err != nil {
		return notARepo(stderr, ".", err)
	}
	if len(files) == 0 {
		docs, err := audit.TrackedDocs(root, ignores)
		if err != nil {
			fmt.Fprintf(stderr, "docgraph: %v\n", err)
			return 2
		}
		for _, f := range docs {
			if strings.HasSuffix(f, ".md") {
				files = append(files, filepath.Join(root, f))
			}
		}
	}
	for i, f := range files {
		if abs, err := filepath.Abs(f); err == nil {
			files[i] = abs
		}
	}
	exit, changed := 0, 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			fmt.Fprintf(stderr, "docgraph: %v\n", err)
			exit = 2
			continue
		}
		got, err := audit.Reflow(string(b))
		if err != nil {
			fmt.Fprintf(stderr, "docgraph: %s: %v\n", f, err)
			exit = 2
			continue
		}
		if got == string(b) {
			continue
		}
		changed++
		rel, _ := filepath.Rel(root, f)
		fmt.Fprintln(stdout, rel)
		if !*check {
			if err := os.WriteFile(f, []byte(got), 0o644); err != nil {
				fmt.Fprintf(stderr, "docgraph: %v\n", err)
				exit = 2
			}
		}
	}
	logCmd("reflow", root, exit, map[string]int{"changed": changed}, nil, stderr)
	if exit == 0 && *check && changed > 0 {
		return 1
	}
	return exit
}

// logCmd appends a CmdRecord for a push rider or a view, best-effort like maybeLog.
func logCmd(cmd, root string, exit int, counts map[string]int, files map[string][]string, stderr io.Writer) {
	logPath, level, ok := logTarget("", stderr)
	if !ok {
		return
	}
	_ = audit.LogRun(logPath, audit.CmdRecord(cmd, root, version, exit, counts, files, level, time.Now()))
}

// logTarget resolves where and at what level to log, or ok=false when logging is
// off. Every logging command goes through it, so the opt-in, the kill switch and
// the non-fatal config handling are one decision.
func logTarget(configFlag string, stderr io.Writer) (path string, level int, ok bool) {
	if os.Getenv("DOCGRAPH_NO_LOG") != "" {
		return "", 0, false
	}
	cfgPath, err := resolveConfig(configFlag)
	if err != nil {
		return "", 0, false
	}
	logCfg, err := loadLogConfig(cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", 0, false // absent config → logging silently off (the normal CI/clone state).
	} else if err != nil {
		fmt.Fprintf(stderr, "docgraph: config %s: %v — logging disabled (non-fatal)\n", cfgPath, err)
		return "", 0, false
	}
	if !logCfg.Active() {
		return "", 0, false
	}
	if path, err = audit.LogPath(logCfg.Path); err != nil {
		fmt.Fprintf(stderr, "docgraph: config %s: %v — logging disabled (non-fatal)\n", cfgPath, err)
		return "", 0, false
	}
	return path, logCfg.Level, true
}

// resolveConfig resolves the global config.toml: --config > $DOCGRAPH_CONFIG >
// $XDG_CONFIG_HOME/docgraph/config.toml (else ~/.config/...; see audit.XDGDir).
func resolveConfig(flagVal string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if env := os.Getenv("DOCGRAPH_CONFIG"); env != "" {
		return env, nil
	}
	dir, err := audit.XDGDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "docgraph", "config.toml"), nil
}

// loadLogConfig decodes the [log] table of config.toml. An absent file returns
// os.ErrNotExist (the caller treats it as silently-off); a malformed file returns a
// decode error the caller warns on without failing the run. An absent `level`
// defaults to 1 (counts only), so `enabled = true` alone logs at the safe tier.
func loadLogConfig(path string) (audit.LogConfig, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return audit.LogConfig{}, err
	}
	var fc struct {
		Log audit.LogConfig `toml:"log"`
	}
	fc.Log.Level = 1
	_, err := toml.DecodeFile(path, &fc)
	return fc.Log, err
}

// flagExit is the exit code for a parseArgs error: 0 for -h/--help (the flag
// package already printed usage), 2 for a bad flag. Either way the command must
// not run — on error parseArgs drops the positionals, so running would audit the
// cwd instead of the named path.
func flagExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

// parseArgs parses flags that appear ANYWHERE in args, returning the positional
// arguments. Go's flag package stops at the first non-flag argument, so a plain
// fs.Parse turns `docgraph . --skip leaks` into path="." plus two ignored
// strings: the skip is silently dropped and the check it named runs anyway. A
// gate flag that quietly does nothing is the exact failure this tool exists to
// prevent, and it reads as "docgraph ignored me" rather than as a usage error.
// Re-parsing what follows each positional lets flag itself decide which tokens
// are flag values, so `--ignore x` is never mistaken for a positional.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		rest = fs.Args()[1:]
	}
}

// parseSkip returns the set of checks to RUN: every check by default, minus the
// comma-separated names in s. An unknown name is an error. Enforcement is the
// default; skipping is the explicit, per-repo exception (e.g. a nav-driven MkDocs
// repo skips orphans). A newly-added check is enforced everywhere automatically —
// nobody has to remember to add it to a run-list.
func parseSkip(s string) (map[string]bool, error) {
	sel := map[string]bool{}
	for _, name := range checkNames {
		sel[name] = true
	}
	for _, c := range strings.Split(s, ",") {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		valid := false
		for _, name := range checkNames {
			if c == name {
				valid = true
			}
		}
		if !valid {
			return nil, fmt.Errorf("unknown check %q (valid: %s)", c, strings.Join(checkNames, ","))
		}
		delete(sel, c)
	}
	return sel, nil
}

func resolveLeaksConfig(flagVal string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if env := os.Getenv("DOCGRAPH_LEAKS"); env != "" {
		return env, nil
	}
	dir, err := audit.XDGDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "docgraph", "leaks.toml"), nil
}

// loadLeakConfig decodes the global leaks.toml, rejecting any key the schema
// doesn't recognize. toml.DecodeFile silently ignores unknown keys by
// default, which is exactly the failure mode groups introduced: a typo like
// "ignore_group" for "ignore_groups" decodes with err == nil and a
// zero-value field, so a [[dir]] silently falls back to the DefaultGroup
// default instead of the named group the owner meant — inverting which deny
// class a blanket ignore leaves live. Checking MetaData.Undecoded() turns
// that into the same fatal-config path a malformed TOML file already takes.
func loadLeakConfig(path string) (audit.LeakConfig, error) {
	var cfg audit.LeakConfig
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return cfg, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return cfg, fmt.Errorf("unknown key(s): %s", strings.Join(keys, ", "))
	}
	return cfg, nil
}

// printReport prints the outcome of the checks being run and reports whether any
// has findings. A clean run is a single terse line. On findings the reader is
// often a fresh agent seeing only a failed `git push`, so it gets the sections
// that have findings, that the exit aborted the push, and one fix line per
// failing check — and nothing describing the tool, which it would pay for in
// context on every failed push.
func printReport(w io.Writer, r audit.Report, leaks []audit.LeakFinding, sel map[string]bool) bool {
	type section struct {
		check    audit.Check
		findings []audit.Finding
	}
	var failing []section
	n := 0
	for _, c := range audit.Checks {
		if fs := c.Findings(r, leaks); sel[c.Name] && len(fs) > 0 {
			failing = append(failing, section{c, fs})
			n += len(fs)
		}
	}
	if len(failing) == 0 {
		fmt.Fprintf(w, "docgraph: clean ✓ (%d tracked .md, %d reachable, 0 findings)\n", r.TrackedMD, r.Reachable)
		return false
	}

	fmt.Fprintf(w, "roots: %v   tracked .md: %d   reachable: %d\n\n", r.Roots, r.TrackedMD, r.Reachable)
	for _, s := range failing {
		fmt.Fprintf(w, "%s (%d) — %s:\n", s.check.Heading, len(s.findings), s.check.Title)
		for _, f := range s.findings {
			fmt.Fprintf(w, "  %s\n", f.Report)
		}
		fmt.Fprintln(w)
	}

	// The footer says why docgraph exits non-zero and how to act on it, so nobody
	// has to reverse-engineer the gate from a bare "failed to push some refs".
	fmt.Fprintf(w, "docgraph: %d finding(s) → exit 1 (as the pre-push gate, this aborted the push). Fix:\n", n)
	for _, s := range failing {
		for _, line := range s.check.Fix {
			fmt.Fprintln(w, line)
		}
	}
	return true
}

// runFootgunDrift checks only footgun declarations ADDED in a range. With
// --range it uses that range; otherwise it reads pre-push ref lines from stdin
// (`<localref> <localsha> <remoteref> <remotesha>`), deriving remotesha..localsha
// per ref (a new branch — zero remotesha — falls back to the closest base).
func runFootgunDrift(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if os.Getenv("DOCGRAPH_FOOTGUN_OFF") != "" {
		return 0
	}
	fs := flag.NewFlagSet("docgraph footgun-drift", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rangeFlag := fs.String("range", "", "explicit base..head to check (else read pre-push stdin)")
	positional, perr := parseArgs(fs, args)
	if perr != nil {
		return flagExit(perr)
	}
	path := "."
	if len(positional) > 0 {
		path = positional[0]
	}
	root, err := audit.GitRoot(path)
	if err != nil {
		return notARepo(stderr, path, err)
	}
	ranges, ok := pushRanges(*rangeFlag, stdin, root, stderr)
	if !ok {
		return 2
	}
	if len(ranges) == 0 {
		return 0
	}
	findings, err := audit.FootgunDrift(root, ranges)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	var where []string
	for _, f := range findings {
		where = append(where, fmt.Sprintf("%s:%d", f.File, f.Line))
	}
	logCmd("footgun-drift", root, 0, map[string]int{"footguns": len(findings)}, map[string][]string{"footguns": where}, stderr)
	if len(findings) == 0 {
		return 0
	}
	printFootgunDrift(stdout, findings, ranges)
	// Advisory, NOT a gate: exit 0 so a footgun declaration never aborts the push.
	// docgraph can't judge whether an added declaration is a real footgun, so it
	// nags (the two-question test) and trusts the pusher to double-check — rather
	// than blocking on something it can't evaluate and training a --no-verify habit.
	return 0
}

// pushRanges resolves the commit ranges an advisory pre-push rider scopes to:
// --range when given, else the pushed refs on stdin. One home so the riders can
// never scope a push differently. ok=false means a usage error (exit 2).
func pushRanges(rangeFlag string, stdin io.Reader, root string, stderr io.Writer) ([]audit.RevRange, bool) {
	if rangeFlag == "" {
		return rangesFromPrePushStdin(stdin, root), true
	}
	b, h, ok := splitRange(rangeFlag)
	if !ok {
		fmt.Fprintf(stderr, "docgraph: bad --range %q (want base..head)\n", rangeFlag)
		return nil, false
	}
	return []audit.RevRange{{Base: b, Head: h}}, true
}

func splitRange(s string) (string, string, bool) {
	i := strings.Index(s, "..")
	if i < 0 {
		return "", "", false
	}
	b, h := s[:i], s[i+2:]
	if b == "" || h == "" {
		return "", "", false
	}
	return b, h, true
}

// isZeroSHA reports git's null object id, in either hash format (40 or 64 zeros).
func isZeroSHA(sha string) bool { return sha != "" && strings.Trim(sha, "0") == "" }

// rangesFromPrePushStdin parses git's pre-push stdin into ranges. Deletions
// (zero local sha) are skipped; a new branch (zero remote sha) falls back to the
// closest base.
func rangesFromPrePushStdin(r io.Reader, root string) []audit.RevRange {
	var out []audit.RevRange
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 4 {
			continue
		}
		localSHA, remoteSHA := f[1], f[3]
		if isZeroSHA(localSHA) {
			continue // deletion
		}
		if isZeroSHA(remoteSHA) {
			if base, ok := audit.PushBase(root, localSHA); ok {
				out = append(out, audit.RevRange{Base: base, Head: localSHA})
			}
			continue
		}
		out = append(out, audit.RevRange{Base: remoteSHA, Head: localSHA})
	}
	return out
}

// footgunEchoRunes caps how much of a declaration line is echoed. The file:line
// is what makes a finding actionable — you open the file to judge it, since no
// terminal echo tells you whether a stated rationale is real. The line itself is
// only there to say WHICH declaration, so it is trimmed to a recognisable head:
// untrimmed, long CLAUDE.md lines dominate the output.
const footgunEchoRunes = 100

// echoLine trims a declaration line to footgunEchoRunes, rune-safe.
func echoLine(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= footgunEchoRunes {
		return string(r)
	}
	return string(r[:footgunEchoRunes]) + "…"
}

// nagListCap bounds every unbounded list a nag prints (covered paths, doc hits,
// declarations): the first few name the problem as well as all of them do, and
// each nag lands in an agent's context on every push or Stop. The rest collapse
// into one "+N more" — a rerun or `docgraph covers` gives the full set.
const nagListCap = 5

// joinCapped renders items inline, at most nagListCap of them.
func joinCapped(items []string) string {
	if len(items) <= nagListCap {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(items[:nagListCap], ", "), len(items)-nagListCap)
}

// writeCapped writes one indented line per item, at most nagListCap of them.
func writeCapped(w io.Writer, indent string, items []string) {
	for i, s := range items {
		if i == nagListCap {
			fmt.Fprintf(w, "%s+%d more\n", indent, len(items)-nagListCap)
			return
		}
		fmt.Fprintf(w, "%s%s\n", indent, s)
	}
}

// hitLines renders doc hits as trimmed file:line: text lines.
func hitLines(hs []audit.DocHit) []string {
	out := make([]string, len(hs))
	for i, h := range hs {
		out[i] = fmt.Sprintf("%s:%d: %s", h.File, h.Line, echoLine(h.Text))
	}
	return out
}

// shortRev abbreviates a full object id; anything else (a ref) passes through.
func shortRev(s string) string {
	if len(s) >= 40 && strings.Trim(s, "0123456789abcdef") == "" {
		return s[:12]
	}
	return s
}

// pushNagTail ends a push-time advisory. Agents filter push output (`| tail -2`,
// `| grep -v docgraph`), so whatever survives must still say what to look at:
// the last line names the subjects and never contains "docgraph", and the line
// before it is a rerun that reproduces the full message after the push.
func pushNagTail(w io.Writer, cmd string, ranges []audit.RevRange, subjects []string) {
	for _, r := range ranges {
		fmt.Fprintf(w, "rerun: docgraph %s --range %s..%s\n", cmd, shortRev(r.Base), shortRev(r.Head))
	}
	fmt.Fprintf(w, "%s: %s — advisory, push not blocked\n", cmd, joinCapped(subjects))
}

// printFootgunDrift renders findings with the two-question remediation. This is
// advisory (the caller exits 0): the message exists to prompt a double-check, not
// to justify a block.
func printFootgunDrift(w io.Writer, fs []audit.FootgunFinding, ranges []audit.RevRange) {
	fmt.Fprintln(w, "footgun-drift: this push adds footgun declarations. Keep each only if it is a real")
	fmt.Fprintln(w, "trap, stated with its why, at the right level (invariant → CLAUDE.md, rationale →")
	fmt.Fprintln(w, "docs/, prose → README); a fixed bug's story goes in the commit message instead.")
	lines := make([]string, len(fs))
	subjects := make([]string, len(fs))
	for i, f := range fs {
		subjects[i] = fmt.Sprintf("%s:%d", f.File, f.Line)
		lines[i] = subjects[i] + " → " + echoLine(f.Text)
	}
	writeCapped(w, "  ", lines)
	pushNagTail(w, "footgun-drift", ranges, subjects)
}

// runCoversDrift is the diff-scoped ADVISORY pre-push subcommand: it nags when a
// pushed range changed code a doc declares it `covers` while that doc went
// untouched, and exits 0 on a finding. It is the push-time pass over the whole
// pushed range; doc-drift raises the same join at Stop, scoped to the session.
func runCoversDrift(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if os.Getenv("DOCGRAPH_COVERS_OFF") != "" {
		return 0
	}
	fs := flag.NewFlagSet("docgraph covers-drift", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rangeFlag := fs.String("range", "", "explicit base..head to check (else read pre-push stdin)")
	positional, perr := parseArgs(fs, args)
	if perr != nil {
		return flagExit(perr)
	}
	path := "."
	if len(positional) > 0 {
		path = positional[0]
	}
	root, err := audit.GitRoot(path)
	if err != nil {
		return notARepo(stderr, path, err)
	}
	ranges, ok := pushRanges(*rangeFlag, stdin, root, stderr)
	if !ok {
		return 2
	}
	if len(ranges) == 0 {
		return 0
	}
	// An error from either call is a TOOL error, not a finding: stderr + exit 2.
	// The advisory-never-blocks rule governs findings, not bugs — swallowing a
	// genuine failure would hide it forever. The hook line's `|| true` still keeps
	// even this from aborting a push.
	docs, err := audit.RepoDocs(root, nil)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	findings, err := audit.CoversDrift(root, ranges, docs)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	var nagged []string
	for _, f := range findings {
		nagged = append(nagged, f.Doc)
	}
	logCmd("covers-drift", root, 0, map[string]int{"covers": len(findings)}, map[string][]string{"covers": nagged}, stderr)
	if len(findings) == 0 {
		return 0
	}
	var diff strings.Builder
	for _, r := range ranges {
		var d string
		if d, err = audit.RangeChangeDiff(root, r.Base+".."+r.Head, coveredPaths(findings)); err != nil {
			break
		}
		diff.WriteString(d)
	}
	printCoversDrift(stdout, pointCovers(root, findings, diff.String(), err, stderr), ranges)
	return 0
}

// coveredPaths is the distinct code paths across covers findings, sorted.
func coveredPaths(fs []audit.CoversFinding) []string {
	set := map[string]bool{}
	for _, f := range fs {
		for _, p := range f.Paths {
			set[p] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// pointCovers attaches the doc lines each finding should be checked at. Pointing
// is a reading aid, so a failure to compute it leaves the findings unpointed
// rather than failing the check.
func pointCovers(root string, fs []audit.CoversFinding, diff string, err error, stderr io.Writer) []audit.CoversFinding {
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: covers lines not pointed: %v\n", err)
		return fs
	}
	return audit.PointCovers(root, fs, diff)
}

// runDocDrift is the Stop-hook subcommand: it flags dangling doc references and
// anchored value drift over the branch's working-tree-inclusive diff, plus covers
// drift over what this session changed, and BLOCKS the Stop (exit 2, message on
// stderr) on any finding not already raised. Contrast footgun-drift, which is
// advisory. Bare invocation resolves the diff base and applies the once-per-finding
// loop-guards; --range runs a deterministic, guard-free check over that one spec.
func runDocDrift(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if os.Getenv("DOC_DRIFT_OFF") != "" {
		return 0
	}
	fs := flag.NewFlagSet("docgraph doc-drift", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rangeFlag := fs.String("range", "", "explicit git-diff spec (base, base..head) — bypasses the loop-guard")
	positional, perr := parseArgs(fs, args)
	if perr != nil {
		// Not 2: a Stop hook exiting 2 blocks, and a mistyped hook flag would then
		// block every turn. 1 surfaces the error without wedging the session.
		if errors.Is(perr, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	path := "."
	if len(positional) > 0 {
		path = positional[0]
	}
	payload := readStopPayload(stdin)
	if payload.AgentID != "" && payload.AgentTranscriptPath == "" {
		return 0 // a subagent whose edits can't be read: nothing here is attributable to it
	}

	root, err := audit.GitRoot(path)
	if err != nil {
		return 0 // not a work-tree (e.g. bare dotfiles repo) -> no-op
	}

	if spec := *rangeFlag; spec != "" {
		findings, err := audit.DocDrift(root, spec)
		if err != nil {
			fmt.Fprintf(stderr, "docgraph: %v\n", err)
			return 2
		}
		var covers []audit.CoversFinding
		if os.Getenv("DOCGRAPH_COVERS_OFF") == "" {
			code, md, err := audit.SpecChanges(root, spec)
			if covers = coversOf(root, code, md, err, stderr); len(covers) > 0 {
				diff, err := audit.RangeChangeDiff(root, spec, coveredPaths(covers))
				covers = pointCovers(root, covers, diff, err, stderr)
			}
		}
		return reportDocDrift(stderr, findings, covers)
	}

	h, err := audit.GitCmd(root, "rev-parse", "HEAD").Output()
	if err != nil {
		// Unborn HEAD (a freshly `git init`'d repo, no commits yet): there is no
		// commit to diff against, and `git diff HEAD` on one exits 128 — a real
		// git error, not a doc-drift finding. Blocking the Stop on that would gate
		// every turn during repo bootstrap. --range mode is unaffected: an
		// explicit ref is the caller's responsibility.
		return 0
	}
	head := strings.TrimSpace(string(h))

	var diff audit.CodeDiff
	nags := driftNags{root: root}
	if spec := docDriftDiffBase(root, head); spec == "HEAD" && payload.SessionID != "" {
		revs, edited := trunkSessionRevs(root, head, payload)
		diff, err = audit.SessionDocDriftDiff(root, revs, edited)
		nags.session = payload
	} else {
		diff, err = audit.DocDriftDiff(root, spec)
	}
	if err != nil {
		return docDriftToolError(root, stderr, err)
	}
	docs, err := diff.DocsDiff()
	if err != nil {
		return docDriftToolError(root, stderr, err)
	}
	var fresh []audit.DocDriftFinding
	// Already nagged over this exact code and doc state at this HEAD? Then the
	// greps would return the findings that nag carried and the guard would
	// suppress them all, so skip them on a hook that fires once per turn. Any
	// change to the code diff or the docs — committed or not — scans again, and
	// docDriftAllSeen decides.
	nagAt, seen := nags.load()
	if scanned := docDriftScanKey(head, diff.Text, docs); nagAt != scanned {
		findings, err := diff.Findings()
		if err != nil {
			return docDriftToolError(root, stderr, err)
		}
		// Clean records nothing: the last nag is forgotten, so a finding fixed here
		// and reintroduced later is new again, and with no scan key the next doc
		// edit still scans.
		nags.save(scanned, findings)
		if len(findings) > 0 && !docDriftAllSeen(findings, seen) {
			fresh = findings
		}
	}
	clearDocDriftError(root)
	logPath, level, logOn := logTarget("", stderr)
	covers, acted := sessionCoversDrift(root, head, payload, logOn, stderr)
	exit := reportDocDrift(stderr, fresh, covers)
	if logOn && (exit != 0 || len(acted) > 0) {
		_ = audit.LogRun(logPath, audit.DocDriftRecord(root, version, exit, fresh, covers, acted, level, time.Now()))
	}
	return exit
}

// docDriftToolError reports a docgraph or git failure from a bare (Stop-hook)
// run. It blocks (2) the first time a given error is seen, so the agent hears it
// — a non-blocking Stop-hook exit is barely heard — and returns 1 for the same
// error after that, so a persistent failure never wedges every turn. A clean run
// clears the record (clearDocDriftError), so the error recurring later blocks again.
func docDriftToolError(root string, stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "docgraph: %v\n", err)
	p := docDriftStatePath(root, ".error")
	if p == "" {
		return 1
	}
	key := err.Error()
	if b, rerr := os.ReadFile(p); rerr == nil && string(b) == key {
		return 1
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(key), 0o644)
	return 2
}

// clearDocDriftError forgets the last tool error once a bare run gets through.
func clearDocDriftError(root string) {
	if p := docDriftStatePath(root, ".error"); p != "" {
		_ = os.Remove(p)
	}
}

// trunkSessionRevs selects the commits the stopping agent made since its
// previous Stop — on its first Stop, since its transcript's first timestamp — for
// the trunk's symbol scan. It reads the state sessionCoversDrift keeps and must
// run before that function advances it. An empty selection (HEAD unmoved since
// the last Stop) is returned as a range that selects nothing.
//
// Within that window only this agent's commits count — one it made, or one
// touching a file it edited (readSessionWork) — so another agent's commit on the
// shared trunk never blocks this one. edited is the same limit for the
// uncommitted half (SessionDocDriftDiff's mine): the repo-relative paths this
// agent edited, so another agent's uncommitted edits in the shared checkout
// never block it either. An unreadable transcript keeps the whole window and a
// nil edited, the fallback sessionCoversDrift uses.
func trunkSessionRevs(root, head string, p stopPayload) (revs, edited []string) {
	none := []string{head + ".." + head}
	work, ok := readSessionWork(p.transcript())
	if ok {
		edited = work.editedIn(root)
	}
	st, known := readCoversSession(root, p.agent())
	if !known {
		st.since = transcriptStart(p.transcript())
	}
	rev := sessionRevs(root, head, st)
	if rev == nil {
		return none, edited
	}
	if !ok {
		return rev, nil
	}
	args := audit.SessionLog(rev, "--name-only", "--format=%x00%H")
	out, err := audit.GitCmd(root, args...).Output()
	if err != nil {
		return rev, nil
	}
	var mine []string
	for _, rec := range strings.Split(string(out), "\x00")[1:] {
		lines := strings.Split(strings.TrimSpace(rec), "\n")
		if sessionMadeCommit(root, work, lines[0], lines[1:]) {
			mine = append(mine, lines[0])
		}
	}
	if len(mine) == 0 {
		return none, edited
	}
	return append([]string{"--no-walk"}, mine...), edited
}

// editedIn returns the files w edited inside root, repo-relative and sorted:
// never nil, so an agent that edited nothing reads as nothing, not as unknown.
func (w sessionWork) editedIn(root string) []string {
	base := realPath(root)
	out := []string{}
	for p := range w.edited {
		if rel, err := filepath.Rel(base, p); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	sort.Strings(out)
	return out
}

// sessionMadeCommit reports whether commit sha, changing paths, is this
// session's: its sha is in the transcript's commit output, or it touches a file
// the session edited.
func sessionMadeCommit(root string, w sessionWork, sha string, paths []string) bool {
	for _, c := range w.commits {
		if strings.HasPrefix(sha, c) {
			return true
		}
	}
	for _, path := range paths {
		if path != "" && w.edited[realPath(filepath.Join(root, path))] {
			return true
		}
	}
	return false
}

// reportDocDrift prints whatever was found and returns the Stop hook's exit code.
func reportDocDrift(w io.Writer, findings []audit.DocDriftFinding, covers []audit.CoversFinding) int {
	if len(findings) == 0 && len(covers) == 0 {
		return 0
	}
	if len(findings) > 0 {
		printDocDrift(w, findings)
	}
	if len(covers) > 0 {
		writeCoversFindings(w, "doc-drift: you changed code these docs cover, and didn't touch the docs.", covers)
	}
	fmt.Fprintln(w, "These won't block again.")
	return 2
}

// coversOf joins a collected change set against the repo's covers edges. A
// failure anywhere here is a docgraph or git problem, not drift: it is reported
// and swallowed, because blocking on it would wedge every turn until fixed.
func coversOf(root string, code, md []string, err error, stderr io.Writer) []audit.CoversFinding {
	if err == nil && len(code) == 0 {
		return nil
	}
	var docs map[string]*audit.Doc
	if err == nil {
		docs, err = audit.RepoDocs(root, nil)
	}
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: covers check skipped: %v\n", err)
		return nil
	}
	return audit.CoversOfChanges(docs, code, md)
}

// stopPayload is the part of the Stop or SubagentStop hook's stdin JSON
// doc-drift reads. At SubagentStop, session_id and transcript_path are still the
// parent's; agent_id and agent_transcript_path name the subagent that stopped.
type stopPayload struct {
	SessionID           string `json:"session_id"`
	TranscriptPath      string `json:"transcript_path"`
	AgentID             string `json:"agent_id"`
	AgentTranscriptPath string `json:"agent_transcript_path"`
}

// agent keys the state of the agent that stopped: the session, or one of its
// subagents. Each agent is checked on its own edits at its own Stop, so a parent
// waiting on a background subagent is never told about a file that subagent is
// still working on. "" for a manual run.
func (p stopPayload) agent() string {
	if p.SessionID == "" || p.AgentID == "" {
		return p.SessionID
	}
	return p.SessionID + "/" + p.AgentID
}

// transcript is the stopping agent's own transcript.
func (p stopPayload) transcript() string {
	if p.AgentID != "" {
		return p.AgentTranscriptPath
	}
	return p.TranscriptPath
}

// readStopPayload drains stdin and decodes it; anything unparseable (a manual
// run, an empty pipe) is the zero payload.
func readStopPayload(r io.Reader) stopPayload {
	var p stopPayload
	b, _ := io.ReadAll(r)
	_ = json.Unmarshal(b, &p)
	return p
}

// sessionCoversDrift returns the covers findings in what the stopping agent (the
// session, or at SubagentStop one subagent) changed that it has not already been
// told about.
//
// The change set is the working tree plus the first-parent, non-merge commits
// since the HEAD seen at this agent's previous Stop. On an agent's first Stop
// there is no previous HEAD, so it is the commits since the agent started (its
// transcript's first timestamp); the commit date floor stays on for later Stops
// too, so fast-forwarding onto someone else's older commits never counts. A
// branch-wide diff is the wrong scope: an integration branch can sit hundreds of
// commits past its merge-base, and an agent committing as it goes leaves the
// working tree empty by the time it stops. Concurrent agents share the branch
// and often the checkout, so a changed path counts only if this agent edited it
// with an edit tool or committed it — see readSessionWork. Without a session id
// (a manual run) the change set is the working tree alone, unfiltered, and
// nothing is remembered between runs.
//
// Each (doc, path) pair blocks once per agent; the seen set accumulates, so a
// file the agent keeps editing does not re-nag every turn.
//
// With measure set (usage logging is on), it also returns acted: docs an earlier
// nag to this agent named that changed since the previous Stop, each reported once.
func sessionCoversDrift(root, head string, p stopPayload, measure bool, stderr io.Writer) (fresh []audit.CoversFinding, acted []string) {
	st, known := readCoversSession(root, p.agent())
	if !known && p.SessionID != "" {
		st.since = transcriptStart(p.transcript())
	}
	if os.Getenv("DOCGRAPH_COVERS_OFF") != "" {
		// The window (head, since) is also the trunk symbol scan's
		// (trunkSessionRevs), so it advances with covers drift off too.
		st.head = head
		writeCoversSession(root, p.agent(), st, !known)
		return nil, nil
	}
	code, md, err := audit.WorktreeChanges(root)
	var rev []string
	if err == nil && p.SessionID != "" {
		if rev = sessionRevs(root, head, st); rev != nil {
			cc, cm, cerr := audit.CommitChanges(root, rev...)
			code, md, err = append(code, cc...), append(md, cm...), cerr
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: covers check skipped: %v\n", err)
		return nil, nil
	}
	if measure && p.SessionID != "" {
		acted = actedDocs(root, rev, &st)
	}
	findings := coversOf(root, code, md, nil, stderr)
	var work sessionWork
	var mine map[string]bool
	filtered := false
	if len(findings) > 0 && p.SessionID != "" {
		if w, ok := readSessionWork(p.transcript()); ok {
			work, mine, filtered = w, committedPaths(root, w.commits), true
		}
	}

	for _, f := range findings {
		var paths []string
		for _, path := range f.Paths {
			if filtered && !mine[path] && !work.edited[realPath(filepath.Join(root, path))] {
				continue // someone else's change: this agent neither edited nor committed it
			}
			if k := f.Doc + "\t" + path; !st.seen[k] {
				st.seen[k] = true
				paths = append(paths, path)
			}
		}
		if len(paths) > 0 {
			fresh = append(fresh, audit.CoversFinding{Doc: f.Doc, Paths: paths})
		}
	}
	st.head = head
	writeCoversSession(root, p.agent(), st, !known)
	if len(fresh) > 0 {
		diff, err := audit.CoversChangeDiff(root, rev, coveredPaths(fresh))
		fresh = pointCovers(root, fresh, diff, err, stderr)
	}
	return fresh, acted
}

// actedDocs returns the docs an earlier covers nag this session named that the
// working tree or the session's commits since its previous Stop (rev) changed,
// marking each in st so it is reported once. It costs two git calls, and none
// while no nagged doc is outstanding. A concurrent session editing the same doc
// in that window counts too; the window is one turn, so that is rare.
func actedDocs(root string, rev []string, st *coversSession) []string {
	outstanding := map[string]bool{}
	for k := range st.seen {
		if doc, _, _ := strings.Cut(k, "\t"); !st.acted[doc] {
			outstanding[doc] = true
		}
	}
	if len(outstanding) == 0 {
		return nil
	}
	changed, _ := audit.GitCmd(root, "diff", "--name-only", "HEAD", "--", "*.md").Output()
	if rev != nil {
		args := append(audit.SessionLog(rev, "--name-only", "--format="), "--", "*.md")
		out, _ := audit.GitCmd(root, args...).Output()
		changed = append(changed, out...)
	}
	var acted []string
	for _, doc := range strings.Split(string(changed), "\n") {
		if outstanding[doc] {
			outstanding[doc] = false
			st.acted[doc] = true
			acted = append(acted, doc)
		}
	}
	sort.Strings(acted)
	return acted
}

// sessionRevs is the git-log selection for the session's commits since its last
// Stop, or nil for none.
func sessionRevs(root, head string, st coversSession) []string {
	var rev []string
	if st.since != "" {
		rev = append(rev, "--since="+st.since)
	}
	switch {
	case st.head == head:
		return nil
	case st.head != "" && audit.GitCmd(root, "merge-base", "--is-ancestor", st.head, head).Run() == nil:
		return append(rev, st.head+".."+head)
	case st.since != "":
		// First Stop, or HEAD moved off the previous one (rebase, branch switch):
		// the date floor alone bounds the walk.
		return append(rev, head)
	}
	return nil
}

// sessionWork is what a session's transcript says it changed itself: the files
// its edit-tool calls wrote, and the commits its tool output shows it
// making. Reading, grepping or prompting about a file is not changing it.
type sessionWork struct {
	edited  map[string]bool // edit-tool file_path/notebook_path inputs, as realPath
	commits []string        // shas from `git commit`-style "[branch sha] subject" output
}

// editTools are the tool calls whose path input is a file the session wrote.
var editTools = map[string]bool{"Edit": true, "MultiEdit": true, "Write": true, "NotebookEdit": true}

// commitLine matches the summary line `git commit`, `cherry-pick` and `revert`
// print for a commit they create: "[branch sha] subject", "[branch (root-commit) sha]" or,
// on a detached HEAD (a worktree or an automated run), "[detached HEAD sha]".
var commitLine = regexp.MustCompile(`\[(?:detached HEAD|[^\]\s"\\]+)(?: \([a-z-]+\))? ([0-9a-f]{7,40})\] `)

// readSessionWork reads one agent's own transcript (a subagent's is separate
// from its session's), or returns ok=false when it can't be read. A changed path
// the agent neither edited nor committed was changed by someone else sharing the
// branch or the checkout, so it is not this agent's to reconcile.
func readSessionWork(transcript string) (w sessionWork, ok bool) {
	w.edited = map[string]bool{}
	f, err := os.Open(transcript)
	if err != nil {
		return w, false
	}
	defer f.Close()
	useMarker, resultMarker := []byte(`"type":"tool_use"`), []byte(`"type":"tool_result"`)
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, resultMarker) {
			for _, m := range commitLine.FindAllSubmatch(line, -1) {
				w.commits = append(w.commits, string(m[1]))
			}
		}
		if bytes.Contains(line, useMarker) {
			var rec struct {
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			var items []struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				Input struct {
					FilePath     string `json:"file_path"`
					NotebookPath string `json:"notebook_path"`
				} `json:"input"`
			}
			if json.Unmarshal(line, &rec) == nil && json.Unmarshal(rec.Message.Content, &items) == nil {
				for _, it := range items {
					if it.Type == "tool_use" && editTools[it.Name] {
						for _, p := range []string{it.Input.FilePath, it.Input.NotebookPath} {
							if p != "" {
								w.edited[realPath(p)] = true
							}
						}
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return w, true
}

// realPath canonicalizes an absolute path so an edit-tool path and a repo path
// compare equal across symlinked prefixes (macOS /var vs /private/var). A path
// that no longer exists (deleted since) resolves through its parent directory.
func realPath(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if d, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(d, filepath.Base(p))
	}
	return p
}

// committedPaths returns the paths the given commits changed. A sha the repo
// doesn't know (another repo's commit, or one rewritten since) is skipped.
func committedPaths(root string, shas []string) map[string]bool {
	out := map[string]bool{}
	for _, sha := range shas {
		b, err := audit.GitCmd(root, "show", "--no-renames", "--name-only", "--format=", sha+"^{commit}", "--").Output()
		if err != nil {
			continue
		}
		for _, p := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if p != "" {
				out[p] = true
			}
		}
	}
	return out
}

// transcriptStart returns the first timestamp in a JSONL transcript, formatted
// for git's --since, or "" when none is found.
func transcriptStart(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for i := 0; i < 50; i++ {
		line, err := r.ReadBytes('\n')
		var rec struct {
			Timestamp string `json:"timestamp"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Timestamp != "" {
			if t, perr := time.Parse(time.RFC3339Nano, rec.Timestamp); perr == nil {
				return t.UTC().Format("2006-01-02 15:04:05 +0000")
			}
		}
		if err != nil {
			return ""
		}
	}
	return ""
}

// coversSession is one session's doc-drift state in one repo: its window, its
// covers-drift record, and on a trunk its symbol-scan nag (driftNags).
type coversSession struct {
	head  string          // HEAD at the session's previous Stop
	since string          // session start, git --since form; "" if unknown
	seen  map[string]bool // "doc\tpath" pairs already raised
	acted map[string]bool // nagged docs since changed, already logged (actedDocs)
	nagAt string          // the symbol scan's last nag scan key; "" for none
	nags  map[string]bool // docDriftKey of each finding that nag carried
}

// Line prefixes in the session file for everything but a "doc\tpath" seen line,
// which never starts with a control character.
const (
	actedPrefix = "\x01" // an acted doc
	nagAtPrefix = "\x02" // the nag scan key
	nagPrefix   = "\x03" // a nagged finding's docDriftKey
)

// coversSessionMaxAge bounds how long a session's state file outlives its last
// write; a session idle this long is not coming back to the same HEAD.
const coversSessionMaxAge = 14 * 24 * time.Hour

// coversSessionPath keys a session's state by the repo's shared git dir, not the
// worktree root: a session that moves into a linked worktree is still one
// session, and a pair raised in the main checkout must not block again there.
// No session (a manual run) has no state: "" reports every finding, like --range.
func coversSessionPath(root, session string) string {
	if session == "" {
		return ""
	}
	if b, err := audit.GitCmd(root, "rev-parse", "--path-format=absolute", "--git-common-dir").Output(); err == nil {
		root = strings.TrimSpace(string(b))
	}
	sum := sha256.Sum256([]byte(session))
	return docDriftStatePath(root, ".session-"+hex.EncodeToString(sum[:])[:16])
}

func readCoversSession(root, session string) (coversSession, bool) {
	st := coversSession{seen: map[string]bool{}, acted: map[string]bool{}, nags: map[string]bool{}}
	p := coversSessionPath(root, session)
	if p == "" {
		return st, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return st, false
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	st.head, st.since, _ = strings.Cut(lines[0], "\t")
	for _, k := range lines[1:] {
		if doc, ok := strings.CutPrefix(k, actedPrefix); ok {
			st.acted[doc] = true
		} else if at, ok := strings.CutPrefix(k, nagAtPrefix); ok {
			st.nagAt = at
		} else if nag, ok := strings.CutPrefix(k, nagPrefix); ok {
			st.nags[nag] = true
		} else {
			st.seen[k] = true
		}
	}
	return st, true
}

// writeCoversSession persists st. Best-effort, like every doc-drift state write.
// A session's first write also prunes state files no session has touched in
// coversSessionMaxAge, so the directory does not grow without bound.
func writeCoversSession(root, session string, st coversSession, first bool) {
	p := coversSessionPath(root, session)
	if p == "" {
		return
	}
	dir := filepath.Dir(p)
	_ = os.MkdirAll(dir, 0o755)
	if first {
		if ents, err := os.ReadDir(dir); err == nil {
			for _, e := range ents {
				if info, err := e.Info(); err == nil && strings.Contains(e.Name(), ".session-") && time.Since(info.ModTime()) > coversSessionMaxAge {
					_ = os.Remove(filepath.Join(dir, e.Name()))
				}
			}
		}
	}
	lines := []string{st.head + "\t" + st.since}
	for k := range st.seen {
		lines = append(lines, k)
	}
	for doc := range st.acted {
		lines = append(lines, actedPrefix+doc)
	}
	if st.nagAt != "" {
		lines = append(lines, nagAtPrefix+st.nagAt)
	}
	for k := range st.nags {
		lines = append(lines, nagPrefix+k)
	}
	_ = os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o644)
}

// docDriftDiffBase resolves what to `git diff` against: the closest integration
// branch's merge-base if this work sits ahead of it, else "HEAD" (on a trunk
// branch, where runDocDrift scans the session's commits plus the working tree
// instead — see trunkSessionRevs). Memoized per
// (repo, HEAD), because audit.ClosestBase costs a merge-base + a rev-list per
// integration-branch candidate — a dozen git subprocesses, ~85% of a warm
// doc-drift run, re-derived on every Stop hook to recompute an answer that only
// changes when HEAD does.
//
// Staleness is bounded and fails SAFE. The memo can only go stale when an
// integration branch advances while HEAD stays put (i.e. a fetch), and the
// remembered base is then an ANCESTOR of the true one — a superset diff, so
// doc-drift over-reports rather than missing drift. The next commit re-keys it.
func docDriftDiffBase(root, head string) string {
	if base, ok := readDocDriftBase(root, head); ok {
		return base
	}
	spec := "HEAD"
	if base, ok := audit.ClosestBase(root, "HEAD"); ok && base != "" && base != head {
		spec = base
	}
	writeDocDriftBase(root, head, spec)
	return spec
}

// docDriftStatePath is the per-repo state file for suffix — "" is the nag marker,
// ".base" the memoized diff base — or "" when no state dir resolves.
func docDriftStatePath(root, suffix string) string {
	dir := docDriftStateDir()
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+suffix)
}

// readDocDriftBase returns the base memoized for head, if the stored entry is
// keyed to that exact HEAD.
func readDocDriftBase(root, head string) (string, bool) {
	p := docDriftStatePath(root, ".base")
	if p == "" {
		return "", false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	h, spec, ok := strings.Cut(strings.TrimSpace(string(b)), " ")
	if !ok || h != head || spec == "" {
		return "", false
	}
	return spec, true
}

// writeDocDriftBase memoizes spec against head. Best-effort: a state dir that
// can't be written just means the next run re-resolves.
func writeDocDriftBase(root, head, spec string) {
	p := docDriftStatePath(root, ".base")
	if p == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(head+" "+spec), 0o644)
}

// driftNags is the symbol scan's record of its last nag: the scan key it nagged
// at (docDriftScanKey) and one docDriftKey per finding it carried. The record's
// scope is the scan's. On a trunk with a session the scan is that session's own
// commits, so the record is the session's, kept in its coversSession state, and
// another session's Stop in the same checkout never touches it. Otherwise the
// scan is the branch diff every session shares, so the record is per worktree
// root, and a finding one agent was told about stays quiet for the next
// (docDriftAllSeen).
type driftNags struct {
	root    string
	session stopPayload // zero: the per-root marker
}

// load returns the last nag's scan key and finding keys; "" and none for never,
// including an unresolvable state dir, which must never suppress.
func (n driftNags) load() (scanned string, keys map[string]bool) {
	keys = map[string]bool{}
	if id := n.session.agent(); id != "" {
		st, _ := readCoversSession(n.root, id)
		return st.nagAt, st.nags
	}
	p := docDriftStatePath(n.root, "")
	if p == "" {
		return "", keys
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", keys
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	for _, k := range lines[1:] {
		keys[k] = true
	}
	return lines[0], keys
}

// save records fs as the last nag at scan key scanned, replacing the previous
// record, so a finding that is fixed and later recurs blocks again. No findings
// clears the record.
func (n driftNags) save(scanned string, fs []audit.DocDriftFinding) {
	keys := map[string]bool{}
	for _, f := range fs {
		keys[docDriftKey(f)] = true
	}
	if len(fs) == 0 {
		scanned = ""
	}
	if id := n.session.agent(); id != "" {
		st, known := readCoversSession(n.root, id)
		if !known {
			st.since = transcriptStart(n.session.transcript())
		}
		st.nagAt, st.nags = scanned, keys
		writeCoversSession(n.root, id, st, !known)
		return
	}
	p := docDriftStatePath(n.root, "")
	if p == "" {
		return
	}
	if len(fs) == 0 {
		_ = os.Remove(p)
		return
	}
	lines := []string{scanned}
	for _, f := range fs {
		lines = append(lines, docDriftKey(f))
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o644)
}

// docDriftScanKey identifies what a bare doc-drift run scanned: HEAD plus a
// digest of the code diff and the docs' uncommitted diff, so an uncommitted
// change to either at an already-nagged HEAD is still scanned.
func docDriftScanKey(head, code, docs string) string {
	h := sha256.New()
	h.Write([]byte(code))
	h.Write([]byte{0})
	h.Write([]byte(docs))
	return head + " " + hex.EncodeToString(h.Sum(nil))[:16]
}

// docDriftKey identifies a finding across commits: the symbol and what went
// stale about it, never a line number, which any unrelated edit shifts.
func docDriftKey(f audit.DocDriftFinding) string {
	return fmt.Sprintf("%d\t%s\t%s", f.Kind, f.Symbol, f.Old)
}

// docDriftAllSeen reports whether every finding was already in the last nag.
// A long-lived branch diffs against a distant merge-base, so a finding one
// agent judged intentional would otherwise re-block every later commit's agent;
// only a finding the last nag did not carry blocks again.
func docDriftAllSeen(fs []audit.DocDriftFinding, seen map[string]bool) bool {
	for _, f := range fs {
		if !seen[docDriftKey(f)] {
			return false
		}
	}
	return true
}

// leakCache is the leaks clean-file cache under $XDG_CACHE_HOME (default
// ~/.cache), salted with this binary's own hash so any rebuild starts cold; nil —
// scan everything — under DOCGRAPH_NO_CACHE=1 or when the binary can't be read.
func leakCache(root string) *audit.LeakCache {
	if os.Getenv("DOCGRAPH_NO_CACHE") == "1" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	f, err := os.Open(exe)
	if err != nil {
		return nil
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil
	}
	dir, err := audit.XDGDir("XDG_CACHE_HOME", ".cache")
	if err != nil {
		return nil
	}
	return &audit.LeakCache{Path: audit.LeakCachePath(dir, root), Salt: hex.EncodeToString(h.Sum(nil))}
}

// docDriftStateDir resolves $XDG_STATE_HOME/docgraph/doc-drift (default
// ~/.local/state/...), matching the usage-log XDG-state convention.
func docDriftStateDir() string {
	dir, err := audit.XDGDir("XDG_STATE_HOME", ".local", "state")
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "docgraph", "doc-drift")
}

// printDocDrift renders findings grouped by kind, with the reconcile guidance.
// Self-contained prose — no machine-local path references.
func printDocDrift(w io.Writer, fs []audit.DocDriftFinding) {
	var dangling, value []audit.DocDriftFinding
	for _, f := range fs {
		if f.Kind == audit.Dangling {
			dangling = append(dangling, f)
		} else {
			value = append(value, f)
		}
	}
	fmt.Fprintln(w, "doc-drift: code on this branch changed, and these docs still describe the old way.")
	fmt.Fprintln(w, "Make each true by the smallest edit — swap the value, rename the symbol, or cut the")
	fmt.Fprintln(w, "sentence — or leave deliberate history. What changed and why goes in the commit message.")
	for _, f := range dangling {
		fmt.Fprintf(w, "  `%s` was removed, still named at:\n", f.Symbol)
		writeCapped(w, "    ", hitLines(f.Hits))
	}
	for _, f := range value {
		fmt.Fprintf(w, "  `%s` is no longer %s, still shown at:\n", f.Symbol, f.Old)
		writeCapped(w, "    ", hitLines(f.Hits))
	}
	fmt.Fprintln(w, "A symbol scan misses paraphrase: `docgraph covers <path>` lists the docs that govern a changed file.")
}

// writeCoversFindings renders covers findings. The pre-push and Stop-hook nags
// share it and its guidance, so both steer to the same smallest edit.
func writeCoversFindings(w io.Writer, lead string, fs []audit.CoversFinding) {
	fmt.Fprintln(w, lead)
	fmt.Fprintln(w, "Now false → correct or cut the false lines; what changed and why goes in the commit")
	fmt.Fprintln(w, "message. Still accurate → leave it: an edit made only to quiet this is doc bloat.")
	for _, f := range fs {
		fmt.Fprintf(w, "  %s covers %s\n", f.Doc, joinCapped(f.Paths))
		if len(f.Lines) == 0 {
			fmt.Fprintln(w, "    no code in the doc names what this change added or removed")
			continue
		}
		writeCapped(w, "    ", hitLines(f.Lines))
	}
}

func printCoversDrift(w io.Writer, fs []audit.CoversFinding, ranges []audit.RevRange) {
	writeCoversFindings(w, "covers-drift: this push changes code these docs cover, and leaves the docs untouched.", fs)
	docs := make([]string, len(fs))
	for i, f := range fs {
		docs[i] = f.Doc
	}
	pushNagTail(w, "covers-drift", ranges, docs)
}

// runSchema prints the JSON Schema describing docgraph frontmatter, stamped with
// this build's version. It is how non-owning consumers (compositor, Mycelium)
// obtain the vocabulary they must conform to without re-encoding it. Read-only —
// never part of the pre-push gate.
func runSchema(stdout io.Writer) int {
	stdout.Write(audit.SchemaJSON(version))
	return 0
}

// runCovers prints the docs that document the given repo-root-relative path (via
// a frontmatter `covers` edge, directly or by covering a parent directory). A
// read-only view — never part of the gate.
func runCovers(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docgraph covers", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var ignores multiFlag
	fs.Var(&ignores, "ignore", "glob to exclude (repeatable)")
	positional, perr := parseArgs(fs, args)
	if perr != nil {
		return flagExit(perr)
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, "docgraph: usage: docgraph covers <repo-relative-path>")
		return 2
	}
	root, err := audit.GitRoot(".")
	if err != nil {
		return notARepo(stderr, ".", err)
	}
	docs, err := audit.RepoDocs(root, ignores)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	srcs := audit.CoversOf(docs, positional[0])
	for _, src := range srcs {
		fmt.Fprintln(stdout, src)
	}
	logCmd("covers", root, 0, map[string]int{"docs": len(srcs)}, map[string][]string{"docs": srcs}, stderr)
	return 0
}

// viewArgs parses a cwd-scoped view's flags and refuses any positional argument:
// `docgraph graph ../other-repo` would otherwise print the cwd's graph, silently
// ignoring the argument (parseArgs' docblock). ok=false means return code.
func viewArgs(fs *flag.FlagSet, args []string, stderr io.Writer) (code int, ok bool) {
	positional, perr := parseArgs(fs, args)
	if perr != nil {
		return flagExit(perr), false
	}
	if len(positional) > 0 {
		fmt.Fprintf(stderr, "docgraph: %s takes no arguments (it reads the current repo): %s\n",
			strings.TrimPrefix(fs.Name(), "docgraph "), strings.Join(positional, " "))
		return 2, false
	}
	return 0, true
}

// runIndex prints a generated markdown index of the doc graph to stdout;
// `--for <dest>` shapes it to be redirected into dest. A read-only view — never
// part of the gate.
func runIndex(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docgraph index", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var ignores multiFlag
	fs.Var(&ignores, "ignore", "glob to exclude (repeatable)")
	dest := fs.String("for", "", "repo-root-relative `file` the output will be written to: links resolve from its directory and the page opens with type: index frontmatter")
	if code, ok := viewArgs(fs, args, stderr); !ok {
		return code
	}
	root, err := audit.GitRoot(".")
	if err != nil {
		return notARepo(stderr, ".", err)
	}
	docs, err := audit.RepoDocs(root, ignores)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	fmt.Fprint(stdout, audit.IndexMarkdown(docs, *dest))
	logCmd("index", root, 0, map[string]int{"docs": len(docs)}, nil, stderr)
	return 0
}

// runStale prints docs whose `verified` date is older than their staleness
// threshold (per-doc `review:` cadence, else --older-than). A read-only view —
// never part of the gate.
func runStale(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docgraph stale", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var ignores multiFlag
	fs.Var(&ignores, "ignore", "glob to exclude (repeatable)")
	olderThan := fs.Int("older-than", 180, "default staleness threshold in days (a per-doc `review:` cadence overrides it)")
	if code, ok := viewArgs(fs, args, stderr); !ok {
		return code
	}
	root, err := audit.GitRoot(".")
	if err != nil {
		return notARepo(stderr, ".", err)
	}
	docs, err := audit.RepoDocs(root, ignores)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	moved, err := audit.CodeMovedDocs(root, docs)
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	type line struct{ file, text string }
	var lines []line
	for _, s := range audit.StaleDocs(docs, time.Now(), *olderThan) {
		lines = append(lines, line{s.File, fmt.Sprintf("%s (verified %s — %dd old, threshold %dd)", s.File, s.Verified, s.AgeDays, s.Threshold)})
	}
	for _, m := range moved {
		lines = append(lines, line{m.File, fmt.Sprintf("%s (verified %s — covered code changed %s: %s)", m.File, m.Verified, m.Changed, m.Path)})
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].file < lines[j].file })
	var stale []string
	for _, l := range lines {
		fmt.Fprintln(stdout, l.text)
		stale = append(stale, l.file)
	}
	logCmd("stale", root, 0, map[string]int{"stale": len(lines)}, map[string][]string{"stale": stale}, stderr)
	return 0
}

// runGraph prints the doc graph — both the content and metadata graphs — as
// human-readable markdown by default, or a stable JSON payload with --json (the
// seam Mycelium ingests). --ref <ref> reads the committed state at that ref from
// the object store instead of the working tree (bare-repo capable). A read-only
// view, never part of the gate: 0, or 2 when it can't read the graph.
func runGraph(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docgraph graph", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var roots, ignores multiFlag
	fs.Var(&roots, "root", "extra root doc (repeatable)")
	fs.Var(&ignores, "ignore", "glob to exclude (repeatable)")
	asJSON := fs.Bool("json", false, "emit the graph as JSON (schemaVersion-stamped)")
	ref := fs.String("ref", "", "read the graph from this git ref (e.g. HEAD, dev); works on a bare repo, reads committed state not the working tree")
	if code, ok := viewArgs(fs, args, stderr); !ok {
		return code
	}

	var v audit.GraphView
	var err error
	if *ref != "" {
		// Ref mode: read from the object store at *ref via the cwd's git dir.
		// Do NOT call GitRoot — rev-parse --show-toplevel fails on a bare repo.
		v, err = audit.BuildGraphViewAtRef(".", *ref, roots, ignores)
	} else {
		root, gerr := audit.GitRoot(".")
		if gerr != nil {
			return notARepo(stderr, ".", gerr)
		}
		v, err = audit.BuildGraphView(root, roots, ignores)
	}
	if err != nil {
		fmt.Fprintf(stderr, "docgraph: %v\n", err)
		return 2
	}
	logCmd("graph", v.RepoRoot, 0, map[string]int{"docs": len(v.Nodes)}, nil, stderr)
	if *asJSON {
		b, err := v.JSON()
		if err != nil {
			fmt.Fprintf(stderr, "docgraph: %v\n", err)
			return 2
		}
		stdout.Write(b)
		fmt.Fprintln(stdout)
		return 0
	}
	fmt.Fprint(stdout, v.Markdown())
	return 0
}
