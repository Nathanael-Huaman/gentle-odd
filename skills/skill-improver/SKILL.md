---
name: skill-improver
description: >-
  Trigger: improve skills, audit skills, refactor skills, skill quality. Audit and upgrade existing LLM-first skills.
---

# Skill Improver

Ported from `Gentleman-Programming/gentle-shell` (`skills/skill-improver/SKILL.md`).

## Activation Contract

Use this skill when auditing, refactoring, normalizing, or improving existing `SKILL.md` files. Use `skill-creator` (`../skill-creator/SKILL.md`) when creating a brand-new skill from a reusable pattern.

## Hard Rules

- Read `../skill-creator/references/skill-style-guide.md` first and treat it as the normative style contract.
- Treat `SKILL.md` as the source of truth; preserve author intent, critical rules, activation semantics, and output requirements.
- In Antigravity, use the session `<skills>` block plus installed plugin and workspace `skills/*/SKILL.md` paths for names, triggers, and exact paths. `.atl/skill-registry.md` is an optional disk-only index and omits runtime-only or newly added skills.
- Default to audit-only. Modify files only when the user explicitly asks to apply improvements.
- Never delete meaningful content silently; move long explanation, examples, templates, or schemas into local `references/` or `assets/`.
- Do not invent triggers, policies, or domain rules. Mark ambiguous cases for human review.

## Decision Gates

| Situation | Action |
| --- | --- |
| Missing or invalid frontmatter | Fix `name` (matching directory) and YAML-safe `description` (`description: >-` or single-line quoted) |
| Skill reads like tutorial docs | Convert to runtime instructions and move background to `references/` |
| Body exceeds budget | Preserve rules, move examples/background to supporting files |
| Branching logic hidden in prose | Convert to a compact decision table |
| Rules conflict or intent is unclear | Report the issue; do not rewrite that rule automatically |

## Execution Steps

1. Read `../skill-creator/references/skill-style-guide.md`.
2. Use the session `<skills>` block and scan plugin/workspace `skills/*/SKILL.md` directories to select skills. If an optional `.atl/skill-registry.md` exists, consult it only as a disk-only index fallback.
3. For each selected skill, audit metadata, trigger clarity, section order, body budget, actionability, decision gates, output contract, and local references.
4. Return an audit report grouped by skill with severity and exact proposed changes.
5. In apply mode, edit only safe issues, preserve content, create supporting files when needed, run `agy plugin validate <plugin-root> --strict` for plugin skills, and update `.atl/skill-registry.md` via `../skill-registry/SKILL.md` if maintained.

## Output Contract

Return:
- Skills audited and paths used.
- Issues found, grouped by severity.
- Files changed, if apply mode was requested.
- Plugin validation (`agy plugin validate --strict`) and `.atl/skill-registry.md` update recommendation when skill metadata or paths changed.
- Ambiguities that need human review.

## References

- `../skill-creator/references/skill-style-guide.md` — normative LLM-first skill style guide.
- `../skill-creator/SKILL.md` — creating brand-new skills.
- `../skill-registry/SKILL.md` — skill indexing and `.atl/skill-registry.md` maintenance contract.
