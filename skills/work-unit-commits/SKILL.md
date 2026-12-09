---
name: work-unit-commits
description: >-
  Trigger: commit splitting, work-unit commits, keeping tests and docs with code, planning ~400-line reviewable slices. Plan and structure commits as cohesive, independently reviewable work units.
---

# Work-Unit Commits

Ported from `Gentleman-Programming/gentle-shell` (`skills/work-unit-commits/SKILL.md`).

## When to Use

Load when deciding what belongs in each commit, preparing commits before opening a PR, or committing large ODD work in reviewable slices of ~400 authored changed lines.

## Critical Rules

| Rule | Requirement |
| --- | --- |
| **Commit by work unit** | Each commit represents one deliverable behavior, fix, migration, or docs unit. |
| **Never commit by file type** | Avoid `add models`, then `add services`, then `add tests` if none works alone. |
| **Keep tests with code** | Tests belong in the same commit as the behavior they verify. |
| **Keep docs with behavior** | User-visible doc/help updates belong in the same commit as the behavior change. |
| **Isolate high-risk units** | A unit whose `Risk:` line names high-risk item 1–6 gets its own commit so RDD review can inspect it alone. |
| **Budget is not code-golf** | ~400 authored changed lines (lockfiles excluded) is a slicing heuristic, never a reason to delete comments, blank lines, docs, or tests. |
| **Bounded slicing** | Make at most ONE honest slicing pass; if no cohesive split fits ~400 lines, keep the cleanest cohesive slice and report the overage. |

## Work-Unit Checklist

Before committing:
- [ ] One clear purpose with a Conventional Commit message explaining outcome, not file list.
- [ ] Repository builds and makes sense after applying only this commit.
- [ ] Applicable tests and docs for this behavior are included.
- [ ] Rollback is clean without reverting unrelated work.
- [ ] For large ODD work, record the commit SHA in `odd/tasks/<feature>.md` and monitor the `Commit slice:` signal.
