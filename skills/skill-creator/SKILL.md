---
name: skill-creator
description: >-
  Trigger: skill creation, skill creator, create skill, new skill. Create LLM-first skills with valid frontmatter.
---

# Skill Creator

Ported from `Gentleman-Programming/gentle-shell` (`skills/skill-creator/SKILL.md`).

## Activation Contract

Use this skill when creating or updating a reusable AI skill for Antigravity or another agent runtime.

Create a skill when:
- a workflow or convention is reused across sessions;
- generic agent behavior needs project-specific constraints;
- a decision tree helps the agent choose safely;
- examples, templates, or references would make future execution more reliable.

Do not create a skill for a one-off task, generic documentation, or rules that belong in code/tests.

## Hard Rules

- Follow `./references/skill-style-guide.md` as the normative source for skill structure and style.
- A skill is an LLM runtime contract, not human-facing docs.
- Keep `SKILL.md` concise: target 180–450 tokens, max 1000.
- Use imperative instructions and concrete gates; avoid tutorials and background prose.
- Frontmatter `description` must be valid YAML (`description: >-` folded block or a single physical quoted line) and include trigger words first.
- Do not add a `Keywords` section; put essential trigger words in `description`.
- Put templates, schemas, and generated examples in `assets/`.
- Put longer rationale or local doc links in `references/`.
- After changing plugin skills, validate with `agy plugin validate <plugin-root> --strict` and update any maintained skill index via `../skill-registry/SKILL.md`.

## Decision Gates

| Need | Action |
| --- | --- |
| Small reusable behavior | Create `skills/{skill-name}/SKILL.md` only |
| Templates, schemas, fixtures | Add `skills/{skill-name}/assets/` |
| Longer explanation or edge cases | Add `skills/{skill-name}/references/` |
| Existing skill covers it | Update the existing skill instead |
| Skill affects delegation discovery | Ensure trigger words appear in `description` |

## Execution Steps

1. Read `./references/skill-style-guide.md` before creating or updating skills.
2. Inspect existing skills and confirm the new skill does not duplicate one.
3. Choose a kebab-case skill name that matches the directory name and user-facing trigger.
4. Create or update this structure:

```text
skills/{skill-name}/
├── SKILL.md
├── assets/       # optional
└── references/   # optional
```

5. Use this frontmatter shape:

```yaml
---
name: {skill-name}
description: >-
  Trigger: {phrases users or agents will say}. {What this skill does}.
---
```

6. Write sections in this order: Activation Contract, Hard Rules, Decision Gates, Execution Steps, Output Contract, References.
7. If this is an Antigravity plugin skill, validate the plugin with `agy plugin validate <plugin-root> --strict`.
8. Update or document the skill registry path via `../skill-registry/SKILL.md` if `.atl/skill-registry.md` is maintained.

## Output Contract

Return:
- Files created or modified.
- Whether this created a new skill or updated an existing one.
- Any supporting `assets/` or `references/` files added.
- Plugin validation (`agy plugin validate --strict`) and skill registry status.

## References

- `./references/skill-style-guide.md` — normative LLM-first skill style guide.
- `../skill-registry/SKILL.md` — skill indexing and `.atl/skill-registry.md` maintenance contract.
