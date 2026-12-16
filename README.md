# Gentle ODD — Antigravity Plugin

## Overview

Native Antigravity plugin implementing the Organic Driven Development (ODD) engineering methodology ported from [`Gentleman-Programming/gentle-shell`](https://github.com/Gentleman-Programming/gentle-shell) (provider contract `v1.7.0`), backed by a single compiled Go binary (using `mvdan.cc/sh/v3/syntax` for POSIX/Bash AST security guards) (`./scripts/gentle-odd`).

Gentle ODD brings always-on ODD discipline, synchronous low-latency lifecycle hooks (`~2-5 ms`), proportional routing (`organic` and `full-delegation` modes), per-role model dispatch via `agy -p`, persistent Engram MCP task mirroring, native Receipt-Driven Development (RDD) with 4R lens reviews, Judgment Day blind dual review, and an interactive terminal UI.

## Quick Install

### From GitHub Release (recommended)

```sh
curl -fsSL https://raw.githubusercontent.com/Nathanael-Huaman/gentle-odd/main/install.sh | sh
```

Install a specific version or skip automatic `agy plugin enable`:

```sh
curl -fsSL https://raw.githubusercontent.com/Nathanael-Huaman/gentle-odd/main/install.sh | sh -s -- --version v1.5.5
curl -fsSL https://raw.githubusercontent.com/Nathanael-Huaman/gentle-odd/main/install.sh | sh -s -- --no-enable
```

### From Source

Requires Go (`1.26+`, see `scripts/src/go.mod`):

```sh
git clone https://github.com/Nathanael-Huaman/gentle-odd.git
cd gentle-odd
./install.sh --from-source
```

The installer:
- Verifies SHA-256 checksums against `checksums.txt` for release archives.
- Installs plugin files into `~/.gemini/config/plugins/gentle-odd` while **preserving `~/.gemini/config/plugins/gentle-odd/.state/`** across upgrades.
- Replaces `scripts/gentle-odd` atomically on a fresh inode (and ad-hoc signs with `codesign` on macOS to prevent Apple Silicon `SIGKILL 137`).
- Symlinks `~/.local/bin/gentle-odd` and runs `agy plugin enable gentle-odd` + `agy plugin validate ... --strict` when `agy` is available.

## Included Components

- **Rules (`rules/AGENTS.md`)**: Always-on ODD v1.7.0 7-step protocol, Task Size, 6 High-Risk items, 7 Delegation Triggers, `organic` & `full-delegation` modes, Language Boundary, and RDD entry rules.
- **Lifecycle Hooks (`hooks.json`)**: Synchronous Go binary hooks (`~2-5 ms` startup) implementing `SessionStart`, `PreInvocation`, `PreToolUse` (destructive command guard, sensitive paths guard, full-delegation & child edit-surface enforcement, organic outside-workspace write confirmation, and a non-blocking advisory pre-delivery RDD gate — delivery commands (`git push`, `gh pr create/merge`, `git merge`, incl. `git -C <dir> push` and compound forms) detected via the AST shell parser warn when `review_due` but always allow and never override destructive-guard decisions), `PostToolUse` (evidence-budget tracker & commit-slice signal), and `Stop` (single-pass close verification check).
  - Outside-workspace organic write guard: parent file writes/edits outside the repo root (and outside `/tmp`, `/var/tmp`, `$TMPDIR`) require explicit confirmation naming the resolved path; reads stay exempt.
- **MCP Servers (`mcp_config.json`)**:
  - `engram` (`engram mcp --tools=agent`): persistent `odd/<feature>/tasks` memory mirroring.
  - `gentle-design` (`gentle-odd design mcp`): pure-Go stdio MCP server exposing `gentle_design` (`list`, `open`, `stop`, `implement`, `handoff`) and `gentle_design_comments` (`list`, `resolve`).
- **Native Agents (`agents/*.md`)**: Focused Antigravity subagents (`gentle-ai-explore`, `gentle-ai-worker`, `gentle-ai-verify`, `review-risk`, `review-readability`, `review-reliability`, `review-resilience`, `jd-judge-a`, `jd-judge-b`, `jd-fix-agent`).
- **Skills (`skills/`)**: `gentle-ai`, `rdd-4r-review`, `judgment-day`, `work-unit-commits`, `chained-pr`, `branch-pr`, `gentle-design`, `gentle-ui-design`, `tui-design`, `cognitive-doc-design`, `comment-writer`, `issue-creation`, `skill-creator`, `skill-improver`, and `skill-registry`.

## Interactive TUI & CLI Commands

```bash
# Open interactive TUI control panel (Overview & Modes, Role Models, RDD & Status)
gentle-odd
gentle-odd [ui|tui] [--cwd <repo>] [--snapshot]

# Live right-hand terminal sidebar, split pane launcher, one-command session launcher, and agy statusLine bridge
gentle-odd start [--cwd <repo>] [--width <38-64>] [--ratio <20-50>] [--keep-sidebar] [--no-sidebar] [--print-only] [--no-color] [-- <agy args...>]
gentle-odd sidebar|hud [--cwd <repo>] [--width <38-64>] [--view <session|project>] [--session <id>] [--scope <id>] [--snapshot] [--json] [--no-color] [--refresh <ms>]
gentle-odd split [--cwd <repo>] [--width <38-64>] [--ratio <20-50>] [--session <id>] [--scope <id>] [--print-only] [--no-color]
gentle-odd statusline [--cwd <repo>] [--json] [--no-color]
# TUI gestures:
# - Modes tab: Enter/←→ adjust the focused setting; c/d duplicate the active profile,
#   r rename it (on this tab `r` renames instead of refreshing), x/Backspace delete it
#   behind a confirmation overlay (the sole remaining profile is refused).
# - Role editor (Enter on a role): Model + Effort rows as before; the Fallbacks row lists
#   ALL ordered fallbacks. Enter appends a fallback via the model picker, K/J move the
#   selected fallback up/down, x removes it, X clears the whole chain.

# Orchestrator mode & per-role model profiles
gentle-odd profile list [--pretty|--json]
gentle-odd profile show [--cwd <repo>] [--pretty|--json]
gentle-odd profile use <name> [--pretty|--json]
gentle-odd profile mode status [--cwd <repo>] [--pretty|--json]
gentle-odd profile mode set <organic|full-delegation> [--scope profile|repo] [--cwd <repo>] [--pretty|--json]
gentle-odd profile set-role <role> [--model <id>] [--effort <level>] [--fallback <m1,m2>] [--profile <name>] [--pretty|--json]
gentle-odd profile pin <name> --cwd <repo> [--pretty|--json]
gentle-odd profile unpin [--cwd <repo>] [--pretty|--json]
gentle-odd profile create <name> [--mode organic|full-delegation] [--pretty|--json]
gentle-odd profile duplicate <from> <to> [--pretty|--json]
gentle-odd profile rename <from> <to> [--cwd <repo>] [--pretty|--json]   # moves Active + Workflow; updates a repo pin naming <from>
gentle-odd profile delete <name> [--cwd <repo>] [--pretty|--json]        # refuses the last profile; clears a repo pin naming <name>
gentle-odd profile export <name> [--out <file>] [--pretty|--json]        # single-profile JSON payload (kind gentle-odd.agent_model_profile)
gentle-odd profile import --in <file> [--name <override>] [--force] [--pretty|--json]
# Profile names are validated (1-64 chars, letters/digits/./_/- starting alphanumerically;
# no path separators, control chars, or reserved names). Import validates kind/version,
# role names, and efforts, and never clobbers an existing profile without --force.
# profiles.json stays byte-compatible with earlier stores.

# Per-role subagent dispatch via agy -p --model
gentle-odd agent roles [--cwd <repo>] [--pretty|--json]
gentle-odd agent run --role <role> [--cwd <repo>] (--prompt "..." | --prompt-file <path>) [--model <id>] [--effort <level>] [--json-schema <schema|file>] [--timeout <sec>] [--surface <path> ...] [--pretty|--json]
gentle-odd agent run-parallel --spec tasks.json [--concurrency <n>] [--pretty|--json]
# Role-scoped headless policy & diagnostics:
# - Read-only roles (`gentle-ai-explore`, `review-*`, `jd-judge-*`): strictly `--sandbox`.
# - Writers (`gentle-ai-worker`, `jd-fix-agent`) & `gentle-ai-verify`: always-on `--sandbox`
#   alongside `--mode auto` + trimmed ephemeral `--settings` matching the `PreToolUse` child
#   command allowlist (`Allowed edit surfaces`, read-only repo check on verify, destructive &
#   commit/push blocks).
# - Fail-loud `denied_actions`: aborted headless runs (non-empty `denied_actions` or `ERROR`/`FAILED`
#   status with empty `response`) fail with exit 1 (`DeniedActions` populated, telemetry `failed`,
#   no fallback retry) and surface sanitized `Denied` diagnostics in `--json` / `--pretty`.
# Organic admission gates (fail-closed, only when the effective mode is `organic`):
# - Single writer (`gentle-ai-worker`, `jd-fix-agent`) via `agent run` requires a line
#   `Spec: odd/tasks/<existing>.md, T<n>` in the prompt; the file must exist (symlink-safe)
#   under <cwd>/odd/tasks/.
# - `agent run-parallel` with >=2 disjoint writers admits them without Spec: (gentle-pi parity);
#   a single writer in a batch still needs Spec:.
# - Verifier (`gentle-ai-verify`) requires the Spec: line OR `Risk: item N` (N=1-6) at the start
#   of a line or sentence.
# - `full-delegation` exempts writers/verifiers from these gates; Allowed edit surfaces and all
#   other safety checks still apply.

# Native Receipt-Driven Development (RDD)
gentle-odd rdd backend status [--cwd <repo>] [--pretty|--json]
gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <repo>] [--pretty|--json]
gentle-odd rdd mode status|enable|disable [--scope global|repo] [--cwd <repo>] [--pretty|--json]
gentle-odd rdd status [--cwd <repo>] [--lineage <id>] [--pretty|--json]
gentle-odd rdd assess --cwd <repo> [--base-ref <ref>] [--committed-only] [--escalate-item <1-6> --escalate-reason "..."] [--pretty|--json]
gentle-odd rdd freeze --cwd <repo> --lenses review-risk,review-reliability --lenses-reason "..." [--base-ref <ref>] [--committed-only] [--escalate-item <1-6> --escalate-reason "..."] [--pretty|--json]
gentle-odd rdd record-lens --cwd <repo> --lineage <id> (--lens <lens> | --role <refuter|targeted-validator> [--request-hash <hash>]) --input findings.json [--pretty|--json]
gentle-odd rdd ack --cwd <repo> --lineage <id> [--pretty|--json]
# Explicit RDD maintenance (never auto-invoked; fail closed without required flags/support):
gentle-odd rdd recover --cwd <repo> --lineage <id> --successor-lineage <id> --actor <who> --reason <why> --confirm [--expected-predecessor-revision <rev>] [--disposition <scope_changed|invalidated|escalated>] [--base-ref <ref> --committed-only]
gentle-odd rdd reset --cwd <dir> --lineage <id> --actor <who> --reason <why> --confirm
gentle-odd rdd abandon --cwd <dir> --lineage <id> --actor <who> --reason <operator_disposition|retired_schema> --confirm [--expected-revision <rev>] [--snapshot-identity <id>] [--captured-lens-results <csv>] [--findings-present]
# `rdd status`, `rdd freeze`, and `rdd record-lens` surface `cost_forecast`, protocol
# `forecast` (steps/horizon/action/reason_code), typed `stop` reasons with continuation
# instructions, and pending `refuter` / `targeted-validator` capture slots.

# Gentle Design MCP & Canvas Studio
gentle-odd design mcp [--cwd <repo>]
gentle-odd design serve [--cwd <repo>] [--slug <slug>] [--port <n>] [--no-open] [slug]
gentle-odd design list [--cwd <repo>] [--json]
gentle-odd design status [--cwd <repo>]

# Version
gentle-odd version
```

### Right Sidebar, Split Launcher & `agy statusLine`

`gentle-odd sidebar` renders a live right-hand terminal panel (narrow `38–64` column rail, default `50`) scoped **per session by default** (`--view session|project`, `--session <id>`, `--scope <id>`). It displays repo/branch, active view/chat, state/ctx, session-scoped `TASKS` (showing the `odd/tasks/*.md` file touched by the active session, staying empty until that session creates or edits one; `project` view shows the latest repo task file), running/recent shell jobs (`JOBS`), subagents (`AGENTS`), working-tree diff & RDD status (`CHANGES & REVIEW`), per-model token & cache-hit stats (`MODEL USAGE`), and cached `agy usage` windows (`QUOTA`) with sleek horizontal `━`/`─` bars (`1–6` fold sections, `v` toggle `session` ↔ `project` view, `s` cycle repo chats, `↑`/`↓`/`j`/`k` scroll, `r` refresh, `q` quit).

Launch `agy` (left) together with a live `gentle-odd sidebar` right pane in one command inside **Herdr** (native `herdr-app` CLI via `HC_TERMINAL_ID` / `HC_TERMINAL_SOCKET`), **macOS Ghostty 1.3+** (via AppleScript, defaulting to a `~67% / ~33%` layout), or **`tmux`** — auto-closing the sidebar pane when `agy` exits unless `--keep-sidebar` is passed. Each `gentle-odd start` launch generates a unique `GENTLE_ODD_SESSION_SCOPE` passed to both `agy` and the sidebar (`--scope <id>`), so `/new` clears the sidebar to a fresh chat and `/resume` restores that resumed chat's history and `odd/tasks/*.md` file automatically:

```bash
gentle-odd start [--cwd <repo>] [--ratio 33] [--keep-sidebar] [-- <agy args...>]
gentle-odd start --print-only
```

Or open only the right-hand split pane automatically inside `tmux`, Herdr, or macOS Ghostty (keeping focus on your left `agy` pane, forwarding `--scope`/`--session` or `GENTLE_ODD_SESSION_SCOPE` / `ANTIGRAVITY_CONVERSATION_ID` from your shell), or print exact copyable commands for `tmux`, Herdr, Ghostty, iTerm2, Warp, and Zellij:

```bash
gentle-odd split [--cwd <repo>] [--ratio 33]      # Herdr/Ghostty percentage (20-50)
gentle-odd split [--cwd <repo>] [--width 50]      # explicit column width (38-64)
gentle-odd split [--cwd <repo>] [--scope <id>]   # or --session <id>
gentle-odd split --print-only
```

Bridge Antigravity's native bottom status bar (`statusLine`) into `gentle-odd statusline` to display a single-line pastel-dark bar **and** mirror the live active model and context usage into the right sidebar (`~/.gemini/antigravity-cli/settings.json`):

```json
{
  "statusLine": {
    "command": "~/.local/bin/gentle-odd statusline"
  }
}
```

Optional cost-estimation rate overrides for the sidebar (`MODEL USAGE`) can be placed at `~/.gemini/config/plugins/gentle-odd/.state/pricing.json` (or `$GENTLE_ODD_PRICING_FILE`), mapping normalized model names (or a `"models"` object) to `{"input_per_1m", "output_per_1m", "cache_read_per_1m"}`.

### CLI Output Formatting (`--pretty` / `--json`)

`gentle-odd profile`, `gentle-odd agent`, and `gentle-odd rdd` commands automatically adapt output to their caller:

- **Interactive TTY**: renders pastel-dark Unicode Design-B boxes (`╭─ Gentle ODD · ...`) matching the interactive TUI palette.
- **Piped / Non-TTY**: emits 100% backward-compatible JSON (`profile export` without `--out` always emits raw JSON).
- **Explicit flags & env overrides**:
  - `--pretty` / `--json`: force TUI-boxed human output or machine JSON (`--json` and `--pretty` cannot be combined).
  - `GENTLE_ODD_OUTPUT=pretty|json`: override the default TTY/pipe detection.
  - `NO_COLOR=1` or `TERM=dumb`: disable ANSI color sequences; `GENTLE_ODD_COLOR=always|never` forces color on or off.

### RDD Backend & `gentle-shell` (Pi) Interoperability

By default, `gentle-odd rdd` uses `backend = auto`, allowing you to alternate work in Antigravity (`gentle-odd`) and Pi (`gentle-shell`) on the same repository without split-brain review receipts:

- **`auto` (default)**: Probes `PATH` (or `$GENTLE_ODD_GENTLE_AI_BIN`, set to `none`/`disabled` to skip) for a compatible `gentle-ai` CLI (`review.start` + `compact_v2_authority`). When detected, `gentle-odd rdd` delegates mode, assess, freeze, lens capture, and acknowledgement to `gentle-ai`'s native v2 authority (`.git/gentle-ai/review-transactions/v2/`), so reviews approved in Antigravity are recognized as `consumed: true` / `already_reviewed` by `gentle-shell` (Pi) and vice versa. When `gentle-ai` is not installed, `auto` seamlessly falls back to the built-in `native` engine (`.git/gentle-odd/`).
- **`gentle-ai`**: Forces delegation to `gentle-ai` and fails closed if the CLI is missing, incompatible, or sandbox-blocked (never silently writing split-brain native receipts).
- **`native`**: Forces the built-in `.git/gentle-odd/` engine even when `gentle-ai` is installed.
- **Sandbox note**: When the `gentle-ai` backend is active inside Antigravity's sandbox, `gentle-ai` requires read access to `~/.gentle-ai/state.json` and write access to `.git/gentle-ai/` (re-run with `BypassSandbox: true` if an `EPERM` block occurs).

## Recommended Antigravity `/permissions` Allowlist

For smooth `full-delegation` orchestration, headless `agy -p` worker/verifier dispatch, RDD receipts, and Engram MCP mirroring without repetitive permission prompts, consider allowing these command/tool prefixes in Antigravity `/permissions`:

- **Gentle ODD CLI & headless workers/verifiers**:
  - `gentle-odd profile *`
  - `gentle-odd rdd *`
  - `gentle-odd agent run *`
  - `gentle-odd agent run-parallel *`
  - `~/.gemini/config/plugins/gentle-odd/scripts/gentle-odd *`
  - `agy -p *`
- **Engram MCP tools** (read/write project-scoped `odd/<feature>/tasks` memory):
  - `gentle-odd_engram` (`mem_current_project`, `mem_context`, `mem_search`, `mem_get_observation`, `mem_save`, `mem_update`)

Keep destructive git commands (`git push --force`, `git reset --hard`, `rm -rf`) unapproved so the `PreToolUse` safety guard and explicit human confirmation remain intact.

## Development / Testing

Run the full Go test suite with the race detector:

```bash
cd scripts/src
go test -v -count=1 -race ./...
```

Install your local checkout and validate the plugin manifest with Antigravity:

```bash
./install.sh --from-source
agy plugin validate ~/.gemini/config/plugins/gentle-odd --strict
```
