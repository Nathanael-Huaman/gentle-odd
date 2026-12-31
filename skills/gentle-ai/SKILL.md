---
name: gentle-ai
description: >-
  Gentle AI ODD v1.7.0 orchestrator discipline for Antigravity: clarify first, track large ODD work with Engram mirroring, run organic or full-delegation mode, dispatch focused agents with per-role models via gentle-odd agent run or invoke_subagent, and protect review workload.
---

# Gentle AI Harness (Antigravity ODD v1.7.0)

Use this skill for non-trivial, risky, multi-step, or `full-delegation` ODD work.

## Runtime Binary & Modes

CLI path: `~/.gemini/config/plugins/gentle-odd/scripts/gentle-odd`

- Inspect active mode & per-role models: `gentle-odd profile show`
- Switch orchestrator mode: `gentle-odd profile mode set organic|full-delegation --scope repo --cwd <repo>` (or `--scope profile`). Modes are user-owned — never switch silently. Under global/profile `full-delegation` on small single-file or creative repos without automated tests, you may offer the user the repo-scoped `organic` override and wait for explicit consent.
- Assign exact `agy models` ID and effort to any role:
  `gentle-odd profile set-role <role> --model <model-id> --effort <low|medium|high|xhigh|max> [--fallback <m1,m2>]`
- Pin a profile to the current repository: `gentle-odd profile pin <name> --cwd <repo>`

## Work Routing

```text
small task (organic)        -> inline direct, RED -> GREEN -> REFACTOR, focused test & suite inline
understanding > 3 lookups   -> delegate one read-only gentle-ai-explore (<=2k tokens, path:line)
large authorized work       -> track odd/tasks/<feature>.md + Engram mirror + work-unit commits
full-delegation mode        -> parent NEVER edits repo files; every edit goes to bounded gentle-ai-worker (offer repo-scoped organic override with user consent on small single-file/creative repos without automated tests)
high-risk item (1-6)        -> independent gentle-ai-verify + RDD assess/4R review when RDD is on
```

## Choosing Dispatch Path

1. **Managed ODD roles — mandatory when profile configures a model** (`gentle-ai-explore`, `gentle-ai-worker`, `gentle-ai-verify`, `review-*`, `jd-judge-a`, `jd-judge-b`, `jd-fix-agent` — per-role exact model / effort / fallback / JSON schema via `agy -p --model`):
   - Single child: `gentle-odd agent run --role <role> --cwd <repo> --prompt-file <file> [--surface <glob>...]`
   - Parallel disjoint workers, 4R lenses, or Judgment Day judges: `gentle-odd agent run-parallel --spec <tasks.json>`
   - Enforces `GENTLE_ODD_CHILD=1`, max depth 1, read-only sandboxing, and runtime `Allowed edit surfaces`.
2. **Native Antigravity subagents via `invoke_subagent`** (unmanaged generic roles or `(inherit)` only):
   - Restricted to unmanaged generic roles (`research`, `image-generator`, `self`) or managed roles whose active profile explicitly leaves the model empty (`(inherit)`).
   - `PreToolUse` blocks native `invoke_subagent` for managed ODD roles with a configured profile model.

## Detailed References

Load only what the current task needs:
- [references/memory-and-tracking.md](./references/memory-and-tracking.md) — Exact `odd/tasks/<feature>.md` schema, Engram mirror cadence (without redundant readbacks), recovery protocol, memory lifecycle (`needs_review` = stale/unverified, never auto-`mark_reviewed`), and the skill registry handoff (`## Skills to load before work`, `skill_resolution`).
- [references/focused-agents.md](./references/focused-agents.md) — Exact handoff contracts, `## Allowed edit surfaces` (termination/backticks/replacement rules), language domain contract (reply language, technical artifacts, neutral professional Spanish), deterministic worker return schema + `## Known environmental failures`, verifier spec-derived probes/boundary/invariant/interaction checks/baseline reproduction/preparation-failure protocol, explorer fact-vs-inference and capability-gap reporting, `jd-fix-agent` exact dispatch/SHA-256 verification, worker exhaustion/partial handling, and authorized work continuity.
- [references/response-format.md](./references/response-format.md) — Adaptive executive-first and backtick-accented response templates (quick answer, 3-beat mid-flight update, plan/proposal, diagnostic/blocker, task closure) plus the terminal readability checklist.
