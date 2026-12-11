---
name: docgraph
description: Use when you need to find which documentation governs a file or subsystem before changing it, when asked "where are the docs for X" / "which doc covers this" / "is there a doc for this code", when reconciling docs after a code change, or when auditing a repo's doc graph (orphans, broken links, stale docs, doc index, the content/metadata graphs). Wraps the docgraph CLI's read-only views — covers, index, stale, graph — and its audit gate, including the `leaks` content scan (the automated leak checker, rules in ~/.config/docgraph/leaks.toml).
argument-hint: "[file, subsystem or audit]"
---

# docgraph — finding the doc that governs code

`docgraph` answers **"which doc do I read before changing this file?"** from a
declared graph, not from grepping. Reach for it before editing unfamiliar code
and after changing code, to find the docs that need reconciling.

## Why not just grep

Grepping mentions does not answer this question. In one real repo `tools/hl` is
*mentioned* by ~100 docs and *governed* by exactly one; in another,
`app/Enums/Features.php` is mentioned by nine docs and owned only by
`docs/feature-flags.md`. `covers` returns the owner. It also answers for files
**no doc names at all** — a `covers: tools/nextdns-admin/` edge covers every
file under it, so `covers tools/nextdns-admin/main.go` resolves even though no
doc mentions that file.

## The commands

All four are read-only, never gate, and exit 0 even when they print nothing.

```bash
docgraph covers <path>    # which docs govern <path> — REPO-ROOT-RELATIVE
docgraph index            # generated markdown index of the doc graph
docgraph index --for docs/index.md > docs/index.md   # ...as a page that passes the gate
docgraph stale            # docs past their freshness threshold, or verified before their covered code changed
docgraph stale --older-than 90
docgraph graph            # both doc graphs (part-of tree + cross-refs + islands)
docgraph graph --json     # ...as a stable schemaVersion-stamped JSON payload
```

`graph` serves **both** doc graphs docgraph gates on: the **content graph**
(prose findability — what `orphans` reads) and the **metadata graph** (frontmatter
doc→doc structure — what `disconnected` reads). Default output is human markdown
(the `part-of` hierarchy, cross-references, and both island lists); `--json` is
the machine seam a catalog or Mycelium ingests. Like the others it answers little
in a repo with no frontmatter/edges — an empty graph means "nothing declared", not
"docgraph is broken".

**`covers <path>` takes a repo-root-relative path**, unlike every markdown link
you've seen — frontmatter edges resolve against the repo root, not the source
doc's directory. `covers app/Models/Plant.php`, never `../app/Models/Plant.php`.

Zero, one, or several docs may govern a path. Several is normal and not a bug:
a policy doc and a mechanics runbook can both legitimately own one script.

## Reading an empty result

**Empty output means "no doc declares this", NOT "docgraph is broken".** A repo
only answers `covers` if its docs carry `covers:` frontmatter edges — many don't
yet. Before concluding a path is undocumented, check whether the repo
participates at all:

```bash
docgraph index | head     # empty/bare "# Index" => this repo has no frontmatter
```

If the repo has no frontmatter, `covers` cannot answer and grep is your
fallback. Do not report "there is no doc for X" on the strength of an empty
`covers` in a repo that never declared any edges.

## Declaring an edge

A doc claims what it governs in its own frontmatter:

```yaml
---
type: architecture
links:
  - rel: covers
    to: app/Models/Plant.php
  - rel: covers
    to: app/Enums/PlantCategory.php
---
```

`to:` is repo-root-relative; a trailing `/` covers everything beneath it. The
pre-push gate existence-checks every target, so a moved file fails the push
rather than rotting silently.

**Declare ownership, not mention.** A doc covers a path if it is where you'd go
to understand or safely change that file. It does *not* cover a shared primitive
it merely references — that belongs to the primitive's own register. A wrong
edge misdirects the next agent and is worse than a missing one; when unsure,
leave it out.

## Rolling edges out across a repo

**What an edge buys scales with the repo, but it is never nothing.**

- **Many docs** → `covers` answers *which of the N*, which is the question an
  agent genuinely can't answer by reading. This is where a rollout pays most.
- **Few docs, or only the auto-loaded roots** → "which doc" is obvious, but the
  edge still buys three things the auto-load doesn't: it's **gate-checked**, so a
  moved or renamed path breaks the push instead of rotting silently; a `note:` on
  the edge pins *what that doc holds about this path*, which having the doc in
  context does not tell you; and it arms covers drift (below).

**An edge buys reconciliation pressure, not just a query.** When your session
changes code a doc declares it `covers` and leaves the doc untouched, the
`doc-drift` Stop hook blocks once to name the doc: read the parts describing what
you changed, fix only what is now false, otherwise carry on. `covers-drift`
repeats the check as an advisory pre-push nag. A repo with no `covers` edges never
sees either.

**Roots may carry frontmatter and edges** — docgraph's own `CLAUDE.md` covers
`internal/audit` and `main.go`, each with a `note:`. Some repos (homelab, ops)
leave their roots bare instead. Both are fine: it's a per-repo choice, not a rule
— don't "fix" either shape into the other.

**But prefer `CLAUDE.md` and `docs/` over `README.md`.** GitHub renders a leading
YAML frontmatter block as a metadata table above the page content, so a
frontmattered `README.md` greets every visitor with a table of `type` and `links`
rows. Frontmatter is agent-facing and the README is the human's front door.
docgraph itself follows this: its README carries no frontmatter at all.

Use `note:` when the edge isn't self-explaining. It's the field that survives the
reader already having the doc: `note: CLI surface, exit contracts, hook wiring`
says which slice of a long doc governs the path.

**Derive the edges from what the docs already assert — do not guess.** Repos
encode ownership in prose long before anyone declares it: a hand-maintained
"Docs" column, "this page owns the *policy*; the runbook carries the mechanics",
"Full design: <other doc>". Transcribe those claims; they are the owner's own
answer. **Mention frequency is worthless** as a signal — one real repo mentions
`tools/hl` in ~100 docs and it has exactly one owner.

**Granularity follows the code's layout, not a rule.** Use a directory edge when
the unit *is* a directory (`tools/nextdns-admin/` — one tool, one dir). Use file
edges when a feature's code is scattered across layer directories, as in a
Laravel app (`app/Models/X.php` + `app/Policies/XPolicy.php` +
`app/Enums/XKind.php`). `covers` supports exact paths and directory prefixes —
**there are no globs** — so a layer-organised repo needs many small edges, and
that's correct rather than a smell.

**Never stamp `verified:` you didn't earn.** It means "last checked against
reality". Adding today's date to docs you merely read makes `stale` vouch for
them forever. Declare `type:` and `covers:`; leave `verified:` to whoever
actually verifies.

**Check the result mechanically, not by eye.** Before committing a batch: every
target exists (a missing one fails the gate), no path is claimed by two docs, and
no doc claims a file sitting inside another doc's directory edge.

## The audit gate

`docgraph .` runs the whole-state checks (orphans, disconnected, broken links,
anchors, untracked, leaks, frontmatter, edges) and exits non-zero on a finding — it's the
pre-push gate (`docgraph install-hook`), and `docgraph doc-drift` is a Stop hook;
you rarely invoke them by hand.

`docgraph schema` emits the frontmatter JSON Schema — use it instead of
re-encoding the vocabulary if you're building something that reads the graph.

## If the binary is missing

`go install github.com/lockyc/docgraph/v3@latest` (it lands in `~/go/bin`, which
may not be on a minimal PATH — try `~/go/bin/docgraph` before concluding it
isn't installed). Nothing auto-updates it.
