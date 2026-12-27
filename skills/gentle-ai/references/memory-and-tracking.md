# ODD Memory, Tracking, Lifecycle & Skill Registry Reference

Adapted from `Gentleman-Programming/gentle-pi`/`gentle-shell` (`assets/orchestrator-memory.md`, `assets/orchestrator-tracking.md`, `assets/orchestrator-skills.md`) to Antigravity (`update_steps`, `gentle-odd` CLI, native `invoke_subagent` / `gentle-odd agent run`). Pi-only mechanisms (`gentle_odd_phase`, `todo` tooling, background `subagent_run`) do not exist here; the `update_steps` projection is the visible-task equivalent.

## Feature Document Schema (`odd/tasks/<feature-name>.md`)

Create only for **large** authorized work (fails the `git diff` resume test), automatically after exploration and before the first source write, without asking permission for tracking. Tell the user in one line which feature document was created and how many tasks it holds. Keep one canonical document in this fixed section order (stable content first, growing log last):

```markdown
# Feature: <feature-name>
Objective: <one sentence> | Branch: <branch> | Delivery: <strategy> | Runner: <test command>

## Specs
- S1: "<verbatim user strings, error messages, commands, examples in user's language>"
- S2: ...

## Tasks
- [ ] T1 | S1 | route: inline | Short imperative task title | status: pending | evidence: -
- [ ] T2 | S2 | route: delegated (gentle-ai-worker) | Short imperative task title | status: pending | evidence: -

## Log
- L1 (<YYYY-MM-DD>): <user's original request verbatim>
```

### Rules
- Every `## Tasks` line MUST include a short human-readable title (not only metadata columns) so the sidebar displays meaningful task descriptions instead of falling back to `evidence:` or the bare task ID.
- Quote exact user strings, error messages, CLI flags, and examples **verbatim** in `## Specs`; never paraphrase or add unrequested requirements. Mark assumptions explicitly.
- Update the feature document with targeted edits (`edit_file`); never rewrite the whole file to check off one task or append a log line.
- A requirement change appends its verbatim `## Log` entry, updates only affected `S#`, and reopens only its linked task — preserving valid completed work. Findings alone never authorize scope expansion or automatic acceptance; new business scope still requires user authorization. Check off only observed outcomes with applicable proof; record failed, unavailable, skipped, or pending checks honestly.
- ~400 authored changed lines per ODD task is a planning heuristic only (additions + deletions), never an acceptance criterion, hard cap, counter-trigger, automatic stop, forced split, or RDD trigger. If the correct clear solution naturally exceeds it, briefly explain why and continue without size-only rework loops. Never delete spaces/blank lines/comments for cosmetic savings, omit tests, minify, or split artificially to fit. Forward this advisory-only instruction when delegating.
- Route declaration: for large work, record the chosen route per task (inline or delegated) and its trigger evidence, so skipped delegation is observable instead of silent.

## Engram Mirror Cadence & Recovery

- **Project scoping (CRITICAL)**: Because the bundled `engram` MCP server spawns from the plugin folder, always call `mem_current_project(directory="<repo-cwd>")` first. If the workspace project is not yet registered in Engram, call `mem_session_start(id="<conversation-id>", directory="<repo-cwd>")` once so Engram binds the session to the workspace project, then pass both `project` and `session_id` to `mem_save` / `mem_search` (and avoid embedding absolute local filesystem paths in saved content — use repo-relative paths like `odd/tasks/<feature-name>.md`). Never let observations fall back to `project: "gentle-odd"` unless you are actually working inside the `gentle-odd` plugin itself.
- **Topic key**: project-scoped `odd/<feature-name>/tasks`. Mirror the parent maintains (not workers): mirror the full current document and repository-relative locator (`odd/tasks/<feature-name>.md`), not just a summary.
- **Cadence**: write local file first, then call `mem_save` once per task transition (task starts, finishes, blocked, reopened, dropped, or material plan change) and at close. Intermediate log notes stay local until the next transition. After a successful local write and explicit complete `mem_save` acknowledgement, inspect changed local lines only as needed; do not routinely re-read both full copies. These writes are not atomic: never author comparison/reconciliation scripts or gates for them; a missing/partial/uncertain acknowledgement requires checking which writes already applied before any retry — never replay an applied write. The file is the source: a mirror that differs from the file just written is refreshed from the file, never a blocker.
- **Degraded/offline Engram**: preserve local progress and mark mirror pending in `## Log`; never claim persistence succeeded and never block unrelated safe work. Resynchronize when available; if a file write is unsafe/unavailable, preserve existing state and report the limitation.
- **Resume after interruption**:
  1. `mem_context`
  2. Project- and feature-scoped `mem_search`
  3. `mem_get_observation` for the full mirrored document
  4. `read_file` on `odd/tasks/<feature-name>.md`
  5. Reconcile requirements, git state, and evidence before resuming the next unfinished task. Preserve both versions on irreconcilable conflict and ask only about the real conflict (never silently prefer a newer timestamp); a missing copy is not permission to overwrite surviving progress.
- **Visible projection**: large ODD work requires the visible task list — here `update_steps`, created/rebuilt from the reconciled feature tasks before the first source write and updated in the same turn as every task transition and material plan change. It is a projection, never a third authority: its replay or clearing must not delete or replace the durable file or Engram copy. If unavailable, record the limitation without pretending it is synchronized. Obsolete tasks are marked `dropped` in `## Tasks` + `## Log` reason and projected `dropped` in the same turn — never `done` or left `pending`; a dropped task never satisfies its dependents (rework, reorder, or drop those too). A task waiting on something outside the list is `blocked` (naming what it waits for and the observable unblock condition); a prerequisite inside the list is ordering, not blocking. Small/read-only work acquires no document or task list merely because the UI can display tasks.
- **Progress questions** do not restart preparation: answer briefly with the concrete change, pending check, or blocker, then continue the authorized task. New scope, external edits, stale proof, or missing context require inspecting the affected state before editing.
- **Workers save validated facts only** when the parent supplies a validated project name (concise conclusions, never source dumps, secrets, or speculative findings); unvalidated facts are reported as risks instead of persisted. The parent owns task continuity; workers read the document until `## Log` and report covered `S#`.

## Memory Lifecycle (`needs_review`)

- At session start or before architecture-sensitive work, call the injected Engram review tool with action `list` for the current project when available; if unavailable, do not fail the task — continue with injected context/search and still apply any lifecycle metadata returned.
- `active` memories may be used normally.
- `needs_review` memories are **stale context, not trusted facts**: surface the stale context to the user and verify it against current evidence before relying on it.
- **Never auto-`mark_reviewed`**: only after explicit user confirmation or through a dedicated memory-maintenance command.

## Skill Registry Handoff

The parent resolves skill paths once per session and passes **only matching exact paths** to subagents under `## Skills to load before work` — matched to the delegated task's own files and actions, never a fixed set (a child that will not commit gets no commit skill; one that writes no docs gets no docs skill). Subagents read those exact `SKILL.md` files before reading, writing, reviewing, testing, or creating artifacts, and never rediscover the registry or other project/user `SKILL.md` files during normal runtime.

- **Intent discovery**: an available-skills view is a discovery aid only, never overriding a concrete ask or turning a small request into a larger workflow. Consult it before acting/delegating; if unavailable, disclose the limitation (a disk-only registry may omit runtime-only skills). Prefer the most specific project skill over a global one with the same intent. If no matching skill exists, continue with the smallest safe fallback and say which expected skill was unavailable.
- **Parent execution**: when the parent executes work itself that a resolved skill covers, it follows the same read discipline — read the exact indexed `SKILL.md` in-session before acting; if unreadable, proceed unskilled. Never present a skill's output-contract markers without the in-session read.
- **`skill_resolution` reporting** (among package subagents, only `gentle-ai-worker` reports it):
  - `paths-injected`: parent supplied `## Skills to load before work` with exact paths and every path was read before repository work.
  - `paths-invalid`: any injected path is unreadable → `status: blocked`, stop before repository work, unreadable path named in `risks`.
  - `none`: no skill paths were injected.
  - Fallback values (`fallback-registry`, `fallback-path`) come from non-package agents that self-loaded because parent paths were missing; treat any fallback report as an orchestration gap and correct future delegations by passing exact paths directly. Never report a fallback value from `gentle-ai-worker`.
- If the view is unavailable, say so; disk changes appear at the next agent start, not mid-run.
