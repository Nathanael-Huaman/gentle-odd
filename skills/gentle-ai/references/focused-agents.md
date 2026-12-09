# Focused Agents, Full Delegation & Verification Reference

Ported from `Gentleman-Programming/gentle-shell` (`assets/orchestrator-delegation.md`, `assets/orchestrator-full-delegation.md`, `assets/orchestrator-full-delegation-card.md`, `assets/orchestrator-verification.md`, and `assets/agents/gentle-ai-*.md`).

## Handoff Rules

- Write subagent instructions in English by default, preserving exact user quotes, error messages, UI copy, commands, and domain terms verbatim in their original language.
- Pass specs **by reference**: `Spec: odd/tasks/<feature>.md (read until "## Log"). Do T#; S#.` Never paraphrase specs. Without a feature document, include the user's request verbatim.
- Name existing shared-state helpers and invariants (ordering, uniqueness, validation, normalization) in every writer prompt so parallel writers reuse them instead of re-implementing divergent shapes.

## Allowed Edit Surfaces (Mandatory for Writers)

Before launching `gentle-ai-worker` or `jd-fix-agent`:
- Derive narrow repository-relative paths or globs (e.g., `internal/auth/**`, `tests/auth_test.go`).
- Never pass `.`, bare repo root, `*`, `**`, absolute paths, or `..` traversal.
- Parallel writers MUST have strictly disjoint surfaces (`gentle-odd agent run-parallel` rejects overlapping surfaces in preflight).
- A writer NEVER widens its surface itself: it reports needed paths and reasons to the parent; only the parent issues a replacement surface list.

## Role Contracts

### 1. `gentle-ai-explore` (Read-Only Explorer)
- Triggered when discovery exceeds 1 parallel batch (<=3 calls, ~10k tokens).
- Strictly read-only: no edits, no commands mutating state, no nested subagents.
- Returns <=2k tokens with `path:line` or verified URL/passage evidence, relationships, and remaining uncertainty. Parent does at most 1 spot check.

### 2. `gentle-ai-worker` (Bounded Writer)
- Triggered in `organic` mode only for 2+ independent behavior units (~100+ lines each, disjoint surfaces) or context backstop; triggered in `full-delegation` mode for EVERY authorized repo edit.
- Reads the feature document until `## Log` before editing.
- Observes RED -> GREEN -> REFACTOR, keeps tests and docs with the behavior, runs focused checks + differential check on shared code, and reports `<command>: <observed result>` and covered `S#`.
- When dispatched via `gentle-odd agent run --role gentle-ai-worker` (using the profile's exact TUI model): tell the worker to use `read_file`/`write_file`/`edit_file` (never `ls`/`find`/`grep`/`cat` via shell) and run **one simple prefix-matchable command per shell call** (`node --test ...`, `npm test`, `go test ./...`, `git status --short` — no `&&`, `||`, `;`, `|`, or `2>/dev/null`) so headless `agy -p` matches allowlisted commands cleanly.
- Never commits, pushes, runs repo-wide formatters/installs, or invokes RDD review tools.

### 3. `gentle-ai-verify` (Independent Verifier)
- Triggered ONLY when a change's `Risk:` line names high-risk item 1–6 (never for file count, size, or model choice).
- Runs against an isolated `mktemp -d` scratch copy outside the worktree (using `git clone --shared` or `tar --exclude=./.git`) with a clean environment.
- **Exact TUI model path (`gentle-odd agent run --role gentle-ai-verify`)**: the **parent** creates the isolated `mktemp -d` scratch copy of the repo (excluding `.git`) and passes `--cwd <scratch-repo>` directly to `gentle-odd agent run --role gentle-ai-verify`, instructing the verifier to inspect files with `read_file` and run simple single commands (`npm test`, `node --test ...`, `node --input-type=module -e ...`) directly inside `<scratch-repo>` without running `mktemp`/`tar`/`env`/`&&` shell chains. The parent removes `<scratch-repo>` after verification completes.
- Never edits repository files; reports every scratch path created so the parent removes them.
- Returns verdict per `S#`, exact commands, exit codes, blockers with `path:line`, and any unverified checks.
- **One correction rule**: verify blockers get one correction batch fixing every reported blocker + one scoped re-verify of those blockers only. A second correction runs only if the same blocker still fails; unresolved blockers after that leave the unit `status: partial` and surface any human decision.
- **Parent seam check**: after parallel writers finish, parent runs one full-suite spot check to catch seams between units.
