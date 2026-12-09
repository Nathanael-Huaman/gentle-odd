---
name: skill-registry
description: >-
  Trigger: update skills, skill registry, actualizar skills, after skill changes. Index available skills by trigger and path.
---

# Skill Registry

Ported from `Gentleman-Programming/gentle-shell` (`skills/skill-registry/SKILL.md`).

## Activation Contract

Use this skill after installing, removing, creating, moving, or renaming skills, or when a delegator needs a fresh skill index.

## Hard Rules

- The registry is an index, not a compiler or summary. `SKILL.md` remains the source of truth.
- Do not generate or inject compact rules by default; preserve author intent by passing exact skill paths to subagents.
- When maintaining `.atl/skill-registry.md`, keep it as an optional shared disk-only index; do not save session-only runtime rows to the file or Engram.
- Skip `sdd-*`, `_shared`, and `skill-registry`; deduplicate by skill name, preferring project-level skills over plugin/user-level skills.
- In Antigravity, the effective runtime view is the `<skills>` block in the system prompt together with plugin and workspace `skills/*/SKILL.md` files on disk.
- Preserve Git-tracked targets during automatic refresh. Update a Git-tracked `.atl/skill-registry.md` only on explicit user/manual refresh, and leave unchanged rendered bytes untouched even on force.

## Decision Gates

| Situation | Action |
| --- | --- |
| Same skill exists globally/in plugin and in project | Keep the project-level skill |
| Session `<skills>` entry and disk scan share a path | Use the active `<skills>` record for runtime selection; the shared disk index remains independent |
| Same skill exists in multiple global locations | Keep the first source in scan order |
| No skills found | Write an empty registry (when maintained) so agents stop searching blindly |
| Agent will delegate work | Select matching `<skills>` or index rows and pass their exact `SKILL.md` paths |

## Execution Steps

1. For Antigravity runtime selection, consult the `<skills>` block (and workspace/plugin `skills/*/SKILL.md` files on disk).
2. When refreshing an optional `.atl/skill-registry.md` disk index, scan known project, plugin, and user skill roots, read frontmatter, apply deduplication and Git-tracked safety rules, and publish deterministic rows without rewriting byte-identical files.
3. Pass selected exact `SKILL.md` paths to subagents and require them to read each `SKILL.md` before work.
4. Return the registry path (if maintained), disk skill count, and whether bytes changed.

## Output Contract

Return:
- Project name and `.atl/skill-registry.md` path (or note if not maintained).
- Number of indexed skills.
- Whether the registry changed or was already byte-identical.
- Any skipped or duplicate skills when relevant.

## References

- `../skill-creator/references/skill-style-guide.md` — how skills should be authored before indexing.
