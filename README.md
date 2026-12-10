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
curl -fsSL https://raw.githubusercontent.com/Nathanael-Huaman/gentle-odd/main/install.sh | sh -s -- --version v1.0.0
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
- **Lifecycle Hooks (`hooks.json`)**: Synchronous Go binary hooks (`~2-5 ms` startup) implementing `SessionStart`, `PreInvocation`, `PreToolUse` (destructive command guard, sensitive paths guard, full-delegation & child edit-surface enforcement), `PostToolUse` (evidence-budget tracker & commit-slice signal), and `Stop` (single-pass close verification check).
- **MCP Servers (`mcp_config.json`)**:
  - `engram` (`engram mcp --tools=agent`): persistent `odd/<feature>/tasks` memory mirroring.
  - `gentle-design` (`gentle-odd design mcp`): pure-Go stdio MCP server exposing `gentle_design` (`list`, `open`, `stop`, `implement`, `handoff`) and `gentle_design_comments` (`list`, `resolve`).
- **Native Agents (`agents/*.md`)**: Focused Antigravity subagents (`gentle-ai-explore`, `gentle-ai-worker`, `gentle-ai-verify`, `review-risk`, `review-readability`, `review-reliability`, `review-resilience`, `jd-judge-a`, `jd-judge-b`, `jd-fix-agent`).
- **Skills (`skills/`)**: `gentle-ai`, `rdd-4r-review`, `judgment-day`, `work-unit-commits`, `chained-pr`, `branch-pr`, `gentle-design`, `gentle-ui-design`, `tui-design`, `cognitive-doc-design`, `comment-writer`, `issue-creation`, `skill-creator`, `skill-improver`, and `skill-registry`.

## Interactive TUI & CLI Commands

```bash
# Open interactive TUI control panel (Overview & Modes, Role Models, RDD & Status)
gentle-odd
gentle-odd ui [--cwd <repo>] [--snapshot]

# Orchestrator mode & per-role model profiles
gentle-odd profile list
gentle-odd profile show [--cwd <repo>]
gentle-odd profile mode status|set organic|full-delegation [--scope profile|repo]
gentle-odd profile set-role gentle-ai-explore --model gemini-4-carbon-low --effort low
gentle-odd profile pin <name> --cwd <repo>

# Per-role subagent dispatch via agy -p --model
gentle-odd agent roles
gentle-odd agent run --role gentle-ai-explore --cwd <repo> --prompt "..."
gentle-odd agent run-parallel --spec tasks.json

# Native Receipt-Driven Development (RDD)
gentle-odd rdd backend status [--cwd <repo>] [--json]
gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <repo>] [--json]
gentle-odd rdd mode status|enable|disable [--scope global|repo]
gentle-odd rdd status [--cwd <repo>]
gentle-odd rdd assess --cwd <repo> [--base-ref <ref>] [--committed-only] [--json]
gentle-odd rdd freeze --cwd <repo> --lenses review-risk,review-reliability --lenses-reason "..."
gentle-odd rdd record-lens --cwd <repo> --lineage <id> --lens review-risk --input findings.json
gentle-odd rdd ack --cwd <repo> --lineage <id>

# Gentle Design MCP & Canvas Studio
gentle-odd design mcp [--cwd <repo>]
gentle-odd design serve [--cwd <repo>] [--slug <slug>] [--port <n>] [--no-open]
gentle-odd design list [--cwd <repo>] [--json]
gentle-odd design status [--cwd <repo>]

# Version
gentle-odd version
```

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
