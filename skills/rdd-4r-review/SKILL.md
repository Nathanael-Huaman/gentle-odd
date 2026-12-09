---
name: rdd-4r-review
description: >-
  Native Antigravity Receipt-Driven Development (RDD) and 4R lens review workflow (R1 Risk, R2 Readability, R3 Reliability, R4 Resilience) using gentle-odd rdd and parallel read-only reviewer agents. Use when rdd assess reports review_due=true or the user explicitly requests a review.
---

# Native RDD + 4R Review Workflow

Ported from `Gentleman-Programming/gentle-shell` (`contracts/review-provider-contract-mirror/v1.7.0/bundle/orchestration/pi.md` and `assets/agents/review-*.md`).

CLI binary: `~/.gemini/config/plugins/gentle-odd/scripts/gentle-odd`

## Hard Boundaries

- **User-owned switch**: RDD is ON by default and opt-out (`gentle-odd rdd mode status|enable|disable [--scope global|repo]`). When RDD is `off`, do NOT start or prompt for RDD.
- **Never lower risk**: `--escalate-item <1-6> --escalate-reason "<one line>"` may raise a candidate to `high_risk`, never lower an assessed tier.
- **Delivery stays human-owned**: A review outcome or acknowledged receipt NEVER authorizes `git commit`, `git push`, PR creation, or merge.
- **Proportionate 4R selection**: Pick ONLY the lenses pertinent to what changed and how — never pay for all four by default.

## Execution Steps

1. **Check mode or inspect existing receipts** (read-only):
   ```bash
   gentle-odd rdd mode status --cwd <repo> --json
   gentle-odd rdd status --cwd <repo> [--lineage <lineage_id>] --json
   ```
   If `mode` is `off` and the user did not explicitly request a review, stop here and follow ordinary repository checks.

2. **Assess candidate**:
   ```bash
   gentle-odd rdd assess --cwd <repo> --committed-only [--base-ref <ref>] [--escalate-item <1-6> --escalate-reason "<reason>"] --json
   ```
   - `review_due: false` (`passive`, `under_budget`, `already_reviewed`) and user did not ask for review: record `review_due_reason` and continue without starting review.
   - `review_due: true` (`high_risk`) or user explicitly asked for review: proceed to Step 3.

3. **Obtain explicit human consent**:
   Use `ask_question` presenting:
   - Candidate scope (`head_sha`, `base_ref`, `authored_lines`, `matched_risk_items`)
   - Proposed 4R lenses from `{review-risk, review-readability, review-reliability, review-resilience}` and `lenses_reason`
   - Choice to proceed with review or decline (continuing under ordinary repository policy).

4. **Freeze candidate once**:
   ```bash
   gentle-odd rdd freeze --cwd <repo> --committed-only [--base-ref <ref>] --lenses <csv> --lenses-reason "<what you touched and how>" --json
   ```
   Retain the returned `lineage_id` and `candidate_sha256`.

5. **Dispatch selected 4R lenses in parallel (read-only)**:
   Read [references/4r-lenses.md](./references/4r-lenses.md) for each selected lens's exact rules and `compact-v2` JSON output contract.
   - **Primary (honors your TUI `profiles.json` per-lens models/effort/fallbacks)**: write a parallel spec JSON setting `"jsonSchema": "~/.gemini/config/plugins/gentle-odd/skills/rdd-4r-review/references/compact-v2.schema.json"` (`"json_schema"` and `"prompt_file"` snake_case aliases are also accepted and `~/` is auto-expanded) on each lens task so the model returns valid `compact-v2` fields (`location`, `claim`, `proof_refs`) on the first pass, then run `gentle-odd agent run-parallel --spec <spec.json>` (use `BypassSandbox: true` if `agy -p` needs network access).
   - **Fallback (native tier routing only if `gentle-odd agent run-parallel` is unavailable or declined)**: launch parallel `invoke_subagent` calls using `review-risk`, `review-readability`, `review-reliability`, `review-resilience` and state the fallback explicitly.

6. **Record & validate each lens output**:
   Save each lens's raw JSON output to a scratch file in `mktemp -d` and run:
   ```bash
   gentle-odd rdd record-lens --cwd <repo> --lineage <lineage_id> --lens <lens> --input <lens-output.json> --json
   ```
   - `approved`: proceed to Step 7.
   - `correction_required` (candidate-caused `BLOCKER`/`CRITICAL`): perform at most **one** bounded correction addressing only corroborated findings, commit/update candidate, freeze a new candidate, and re-verify affected lenses.
   - `escalated` (`unknown`/`insufficient`/malformed severe claims): stop and surface the exact findings to the user.

7. **Acknowledge approved lineage**:
   After reporting results and confirming with the user, burn terminal authority and advance the reviewed boundary:
   ```bash
   gentle-odd rdd ack --cwd <repo> --lineage <lineage_id> --json
   ```
   Clean up external scratch files. Never run delivery commands (`git push`, PR creation) without separate explicit user authorization.
