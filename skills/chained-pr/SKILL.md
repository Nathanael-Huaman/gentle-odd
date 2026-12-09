---
name: chained-pr
description: >-
  Trigger: PRs over 400 changed lines, stacked PRs, review slices, reviewer-load control. Split oversized changes into chained or stacked PRs while respecting the target repository policy.
---

# Chained PRs

Ported from `Gentleman-Programming/gentle-shell` (`skills/chained-pr/SKILL.md`).

## Activation Contract

Load when a planned PR exceeds ~400 authored changed lines (from work-unit commits or forecast) at publish time, or when the user asks for stacked/chained PRs. Never force a split before local work-unit commits; apply the delivery strategy only when publishing.

## Oversized Delivery Menu

When `delivery_strategy` is `ask-on-risk` (default) and changes exceed ~400 authored changed lines, ask the user using `ask_question` with these exact 3 options in order (localized to the user's conversation language, keeping machine strategy tokens intact):

1. **Feature/tracker branch chain** (`chain_strategy=feature-branch-chain`) — review child slices against a draft tracker branch before final integration.
2. **Verified default branch chain** (`chain_strategy=stacked-to-main`) — land independently reviewable slices sequentially onto the verified default branch (never assume the name is `main`; verify it first).
3. **One single PR — least recommended** (`delivery_strategy=single-pr`) — keep everything in one PR subject to the destination repository's size policy (does not imply an accepted size exception).

## Hard Rules

- Never delete comments, blank lines, docs, or tests to shrink a diff under 400 lines.
- Make at most **one** honest slicing pass; if no cohesive split fits ~400 lines, stop iterating and report the honest line count and rationale.
- Aim for each PR to be reviewable in <=60 minutes, containing one deliverable work unit with its tests and docs.
- Every child PR MUST include: start state, end state, prior dependencies, follow-up work, out-of-scope items, and a dependency diagram marking the current PR with `📍`.
- Treat polluted diffs as base bugs: retarget or rebase until only the current work unit appears.
- Do not mix chain strategies once chosen. Delivery selection never authorizes `git push`, PR creation, or merge without explicit user approval.
