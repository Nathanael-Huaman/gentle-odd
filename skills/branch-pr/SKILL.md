---
name: branch-pr
description: >-
  Trigger: creating a branch, preparing or opening a pull request, PR body formatting, branch naming hygiene. Enforce branch naming regex, evidence-based PR descriptions, and target repository CI/label policies.
---

# Branch & Pull Request Hygiene

Ported from `Gentleman-Programming/gentle-shell` (`skills/branch-pr/SKILL.md`).

## Branch Naming

Branch names MUST match:

```text
^(feat|fix|chore|docs|style|refactor|perf|test|build|ci|revert)\/[a-z0-9._-]+$
```

Lowercase, no spaces, only `a-z0-9._-` after the slash (e.g., `feat/user-login`, `fix/symlink-resolution`). Always verify the repository's actual default branch before branching or opening a PR.

## PR Workflow

1. Confirm working tree hygiene (`git status`, no stray scratch files) and verify the base branch.
2. If authored changed lines exceed ~400, load skill `chained-pr` before publishing.
3. Build the PR body using the repository's `.github/PULL_REQUEST_TEMPLATE.md` when present, or the structured template below, populated **strictly from observed evidence**:
   - **Linked Issue**: only when supplied or required (`Closes #N` / `Fixes #N` / `Refs #N`; never convert `Refs` into auto-close).
   - **Summary**: 1–3 concise bullets of what changed and why.
   - **Changes Table**: `| File | Change |` for touched files.
   - **Test Plan**: exact commands executed and directly observed outcomes; mark inapplicable checks honestly and never invent passing runs.
   - **Checklist**: never check an unverified `[x]` box.
4. Apply only labels that actually exist in the target repository and are authorized by target policy; never create missing labels or add protected labels without direct explicit instruction.
5. Inspect required CI checks after opening and report pending/failing checks honestly rather than claiming merge-readiness.

## Release Verification

When verifying a published GitHub release via `gh release view`, query only supported JSON fields (`tagName,name,url,publishedAt,isDraft,isPrerelease`):

```text
gh release view <tag> --json tagName,name,url,publishedAt,isDraft,isPrerelease
```

NEVER pass `--json isLatest` — `gh` rejects it with `Unknown JSON field: "isLatest"`.
