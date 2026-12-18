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
- **Backend authority (`auto` default)**: Check or configure the RDD backend with:
  ```bash
  gentle-odd rdd backend status --cwd <repo> --json
  gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] --cwd <repo> --json
  ```
  - Default `auto` probes for a compatible `gentle-ai` CLI on `PATH` (or `$GENTLE_ODD_GENTLE_AI_BIN`, set to `none`/`disabled` to disable). When detected, `gentle-odd` delegates RDD state and receipts to `gentle-ai`'s native v2 authority (`.git/gentle-ai/review-transactions/v2/`), keeping reviews bidirectionally compatible with `gentle-shell` (Pi) when alternating turns on the same repository (`ack` marks the candidate `already_reviewed` / `consumed: true` for both tools). When `gentle-ai` is absent or incompatible, `auto` seamlessly falls back to `native` (`.git/gentle-odd/`).
  - Explicit `gentle-ai` fails closed if `gentle-ai` is unavailable or blocked (never falling back to split-brain native receipts); explicit `native` forces `.git/gentle-odd/`.
- **Sandbox note (`gentle-ai` backend)**: `gentle-ai` needs read access to `~/.gentle-ai/state.json` and write access to `.git/gentle-ai/`. Pass `BypassSandbox: true` directly on the first `run_command` call for `gentle-odd rdd` commands when `gentle-ai` is active (including `auto` resolved to `gentle-ai`) if supported by the runtime schema (omit if unsupported) to avoid predictable `EPERM` round-trips; never fall back to split-brain native receipts.
- **Never lower risk**: `--escalate-item <1-6> --escalate-reason "<one line>"` on `rdd assess` may raise a candidate to `high_risk`, never lower an assessed tier.
- **Delivery stays human-owned**: A review outcome or acknowledged receipt NEVER authorizes `git commit`, `git push`, PR creation, or merge.
- **Proportionate 4R selection**: Pick ONLY the lenses pertinent to what changed and how — never pay for all four by default.

## Execution Steps

1. **Check mode, backend, or existing receipts** (read-only):
   ```bash
   gentle-odd rdd backend status --cwd <repo> --json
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
   - **Primary (honors your TUI `profiles.json` per-lens models/effort/fallbacks)**: write a parallel spec JSON setting `"jsonSchema": "~/.gemini/config/plugins/gentle-odd/skills/rdd-4r-review/references/compact-v2.schema.json"` (`"json_schema"` and `"prompt_file"` snake_case aliases are also accepted and `~/` is auto-expanded) on each lens task so the model returns valid `compact-v2` fields (`location`, `claim`, `proof_refs`) on the first pass, then run `gentle-odd agent run-parallel --spec <spec.json> --json` passing `BypassSandbox: true` on the first `run_command` call when supported by the runtime schema (omit if unsupported) to avoid predictable `EPERM`/network blocks on `~/.gemini/antigravity-cli/installation_id` and `agy -p`.
   - **Fallback (native tier routing only if `gentle-odd agent run-parallel` is unavailable or declined)**: launch parallel `invoke_subagent` calls using `review-risk`, `review-readability`, `review-reliability`, `review-resilience` and state the fallback explicitly.

   **`gentle-ai` admission format for every lens**:
   - `location` MUST be a single `<repo-relative-path>:<line>` or `<repo-relative-path>:<start>-<end>` with integer line numbers only. NEVER use comma-separated multi-ranges (such as `auth.js:146-157,216-223`), prose, or paths outside the frozen candidate.
   - Every `proof_refs` entry MUST be `<repo-relative-path>:<line>` or `<repo-relative-path>:<start>-<end>`; for newly created files it may instead be `candidate-created-path:<repo-relative-path>:<line[-end]>`. NEVER include prose, spaces within an entry, or paths outside the frozen repository candidate.
   - Base all findings strictly on frozen candidate files. Lenses are read-only and must never attempt shell execution: `run_command` is not available to `review-*` lenses.

6. **Record & validate each lens output**:
   Save each lens's raw JSON output to a scratch file in `mktemp -d` and run:
   ```bash
   gentle-odd rdd record-lens --cwd <repo> --lineage <lineage_id> --lens <lens> --input <lens-output.json> --json
   ```
   - `approved`: proceed to Step 7.
   - `correction_required` (candidate-caused `BLOCKER`/`CRITICAL`): perform at most **one** bounded correction addressing only corroborated findings, commit/update candidate, freeze a new candidate, and re-verify affected lenses.
   - `escalated` (`unknown`/`insufficient`/malformed severe claims): stop and surface the exact findings to the user.

   **Forecast / stop surface (S3)**: `rdd status`, `rdd freeze`, and `rdd record-lens` JSON now surface the provider's protocol `forecast` (`horizon`, `steps[]` with `step`/`kind`/`reason_code`/`description`, plus legacy `action`/`reason_code`), any `cost_forecast` (`transport`, `model_runs`, `lenses`, `roles`), and typed `stop` details (`stop_reason`, `stop_continuation`, `stop_detail`) instead of dropping or flattening them into opaque errors. A `stop` transition (e.g. `managed_assets_outdated` with its `gentle-ai sync` continuation) is reported with its reason code and continuation command — follow the continuation, never invent a substitute.

   **Refuter & targeted-validator slots (S3)**: When `gentle-ai` offers non-lens role captures, `rdd status` surfaces them as `pending_slots` (each with `role`/`lens` = `refuter` or `targeted-validator`, its `capture_operation` — `review.capture-refuter` / `review.capture-validation` — schema, exact opaque `binding`, and submission descriptor). Submit them through:
   ```bash
   gentle-odd rdd record-lens --cwd <repo> --lineage <lineage_id> --role <refuter|targeted-validator> --input <role-output.json> --json
   # equivalently: --lens review-refuter | review-validator | refuter | targeted-validator
   ```
   `gentle-odd` routes refuter results to `gentle-ai review capture-refuter` and targeted-validator results to `gentle-ai review capture-validation` (never `capture-result`), validating the provider role schemas (`refuter_request_hash` + `results[]`; `targeted_validation_request_hash` + `correction_target_identity`) and the exact provider-issued binding (target / expected-revision / repository-context / request-hash) from fresh status or the frozen session. When a role capture closes the lineage, the acknowledgement token is captured and `rdd ack` burns it as usual. The `native` backend has no role slots and fails closed.

   **Explicit maintenance operations (S3)**: Destructive authority maintenance is never automatic and always requires `--confirm` plus explicit arguments (fail-closed when missing; values starting with `-` are rejected as option injection):
   ```bash
   gentle-odd rdd reset   --cwd <repo> --lineage <id> --actor <who> --reason "<why>" --confirm
   gentle-odd rdd recover --cwd <repo> --lineage <predecessor> --successor-lineage <new-id> --expected-predecessor-revision <rev> --actor <who> --reason "<why>" --confirm [--disposition <scope_changed|invalidated|escalated>] [--base-ref <ref> --committed-only]
   gentle-odd rdd abandon --cwd <repo> --lineage <id> --expected-revision <rev> --snapshot-identity <id> --actor <who> --reason <operator_disposition|retired_schema> --confirm [--captured-lens-results <csv>] [--findings-present]
   ```
   - `reset` routes to `gentle-ai review reclaim` (quarantines one incomplete store entry; entries holding authoritative artifacts are refused by `gentle-ai`).
   - `recover` routes to `gentle-ai review recover`: `gentle-odd` reads fresh provider status first, uses the provider-published `action_disposition` (a conflicting `--disposition` is refused), builds the exact `gentle-ai.review-recovery-authorization/v1` binding from the live `target_identity`, and requires the caller-supplied `--expected-predecessor-revision` — it never invents authorization, revisions, or lineages.
   - `abandon` routes to `gentle-ai review abandon` with the exact eight-line `gentle-ai.review-abandon-authorization/v2` maintainer binding (`lineage`/`revision`/`snapshot_identity`/`reason`/`captured_lens_results`/`findings_present`/`actor`) derived from the caller-supplied fresh-status values; missing `--expected-revision`/`--snapshot-identity` fails closed with that diagnostic.
   - On the `native` backend all three fail closed with a diagnostic naming the backend — native receipts have no gentle-ai maintenance authority to route to.

7. **Acknowledge approved lineage**:
   After reporting results and confirming with the user, burn terminal authority and advance the reviewed boundary:
   ```bash
   gentle-odd rdd ack --cwd <repo> --lineage <lineage_id> --json
   ```
   Clean up external scratch files. Never run delivery commands (`git push`, PR creation) without separate explicit user authorization.

## Handling `lens_context_budget_exceeded` (Multi-Slice RDD)

When `rdd assess`, `rdd freeze`, or `gentle-ai` reports `lens_context_budget_exceeded` (or an oversized candidate exceeds a lens context budget), split the review into chronological commit-range slices (~400 authored changed lines per slice, aligned with `chained-pr`) instead of trimming code, tests, or comments:

1. **Plan chronological slices**: Identify commit boundaries `base_ref = C0 < C1 < C2 ... <= HEAD` on the feature branch so each range `C(i-1)..Ci` forms a cohesive, self-contained work unit.
2. **Checkout a temporary slice branch**: For each slice `i`, create a temporary branch at `Ci` (`git checkout -b rdd-slice-<i> <Ci>`) and run `gentle-odd rdd assess` / `gentle-odd rdd freeze --cwd <repo> --committed-only --base-ref <C(i-1)> ... --json` (passing `BypassSandbox: true` on the first call when supported under `gentle-ai`).
3. **Run lenses cleanly with `--json`**: Invoke `gentle-odd agent run-parallel --spec <spec.json> --cwd <repo> --json` (both a top-level JSON array `[...]` and a `{cwd, timeoutSeconds, tasks}` object spec are accepted; pass `BypassSandbox: true` on the first call when supported), write each lens's structured `compact-v2` JSON payload to its own `mktemp -d` file, and validate non-empty JSON before calling `gentle-odd rdd record-lens --input <file>`. **Never** run unguarded pipes (`| tail`, `| head`, or `| gentle-odd rdd record-lens`) without `set -euo pipefail`: a zero exit from `tail`/`head` masks a failed `record-lens` call and risks advancing slices with unrecorded lenses.

   ```bash
   set -euo pipefail

   SCRATCH_DIR="$(mktemp -d)"
   trap 'rc=$?; if [ "$rc" -eq 0 ]; then rm -rf "$SCRATCH_DIR"; else echo "Preserved RDD scratch for retry: $SCRATCH_DIR" >&2; fi' EXIT

   # <spec.json> accepts either a JSON array [...] or {cwd, timeoutSeconds, tasks}.
   gentle-odd agent run-parallel --spec "$SCRATCH_DIR/spec.json" --cwd "$REPO" --json > "$SCRATCH_DIR/parallel.json"

   for lens in review-risk review-reliability; do
     jq -e -r --arg lens "$lens" '.results[] | select(.role == $lens) | .output' \
       "$SCRATCH_DIR/parallel.json" > "$SCRATCH_DIR/${lens}.json"
     jq -e '.review_result.lens_results[0]' "$SCRATCH_DIR/${lens}.json" > /dev/null
     gentle-odd rdd record-lens --cwd "$REPO" --lineage "$LINEAGE_ID" --lens "$lens" \
       --input "$SCRATCH_DIR/${lens}.json" --json
   done
   ```
4. **Record and acknowledge per slice**: Run `gentle-odd rdd record-lens` for each lens and `gentle-odd rdd ack --cwd <repo> --lineage <lineage_id> --json` (after user confirmation) before advancing to slice `i + 1`.
5. **Clean up temporary slice branches**: Once the final slice reaching `HEAD` is acknowledged, switch back to the original feature branch, delete all temporary slice branches (`git branch -d rdd-slice-<i>`), and remove external scratch files.
