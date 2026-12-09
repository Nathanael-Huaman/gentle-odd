# ODD Memory & Feature Tracking Reference

Ported from `Gentleman-Programming/gentle-shell` (`assets/orchestrator-memory.md` and `assets/orchestrator-tracking.md`).

## Feature Document Schema (`odd/tasks/<feature-name>.md`)

Create only for **large** authorized work (fails the `git diff` resume test), automatically after exploration and before the first source write. Keep one canonical document in this fixed section order (stable content first, growing log last):

```markdown
# Feature: <feature-name>
Objective: <one sentence> | Branch: <branch> | Delivery: ask-on-risk | Runner: <test command>

## Specs
- S1: "<verbatim user strings, error messages, commands, examples in user's language>"
- S2: ...

## Tasks
- [ ] T1 | S1 | route: inline | status: pending | evidence: -
- [ ] T2 | S2 | route: delegated (gentle-ai-worker) | status: pending | evidence: -

## Log
- L1 (<YYYY-MM-DD>): <user's original request verbatim>
```

### Rules
- Quote exact user strings, error messages, CLI flags, and examples **verbatim** in `## Specs`; never paraphrase or add unrequested requirements. Mark assumptions explicitly.
- Update the feature document with targeted edits (`edit_file`); never rewrite the whole file to check off one task or append a log line.
- A requirement change appends its verbatim `## Log` entry, updates only affected `S#`, and reopens only its linked task — preserving valid completed work.
- Check off a task only after directly observing its outcome and checks.

## Engram Mirror Cadence & Recovery

- **Project scoping (CRITICAL)**: Because the bundled `engram` MCP server spawns from the plugin folder, always call `mem_current_project(directory="<repo-cwd>")` first. If the workspace project is not yet registered in Engram, call `mem_session_start(id="<conversation-id>", directory="<repo-cwd>")` once so Engram binds the session to the workspace project, then pass both `project` and `session_id` to `mem_save` / `mem_search` (and avoid embedding absolute local filesystem paths in saved content — use repo-relative paths like `odd/tasks/<feature-name>.md`). Never let observations fall back to `project: "gentle-odd"` unless you are actually working inside the `gentle-odd` plugin itself.
- **Topic key**: project-scoped `odd/<feature-name>/tasks`. Mirror the full current document and repository-relative locator (`odd/tasks/<feature-name>.md`), not just a summary.
- **Cadence**: write local file first, then call `mem_save` once per task transition (task starts, finishes, blocked, reopened, dropped, or material plan change) and at close. Intermediate log notes stay local until the next transition.
- **No redundant readbacks**: after a successful local write and explicit complete `mem_save` acknowledgement, inspect changed local lines only as needed; do not routinely re-read both full copies.
- **Degraded/offline Engram**: preserve local progress and mark mirror pending in `## Log`; never claim persistence succeeded and never block unrelated safe work.
- **Resume after interruption**:
  1. `mem_context`
  2. Project- and feature-scoped `mem_search`
  3. `mem_get_observation` for the full mirrored document
  4. `read_file` on `odd/tasks/<feature-name>.md`
  5. Reconcile requirements, git state, and evidence before resuming the next unfinished task. Preserve both versions on irreconcilable conflict and ask the user.
