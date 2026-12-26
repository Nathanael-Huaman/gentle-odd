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
   Use `ask_question` written in **plain, everyday language matching the user's conversation language** (for example, clear natural Spanish when the user writes in Spanish, English when in English). Do **not** dump internal system jargon (`rdd assess`, `review_due: true`, `tier: high_risk`, raw `review-*` lens identifiers, `head_sha`, `base_ref`, `authored_lines`, or `matched_risk_items`) unless the user explicitly asks for technical identifiers. Present:
   - **What changed and why a review is suggested**: a concise plain-language summary of the affected areas, rough size, and practical reason (e.g., touches security, shared behavior, or data handling).
   - **What areas will be checked**: translate selected 4R lenses into everyday labels plus a short reason (security and data safety for `review-risk`, code clarity for `review-readability`, reliability and edge cases for `review-reliability`, error handling and recovery for `review-resilience`).
   - **Clear user choices**: proceed with the review, adjust which areas to check, or decline and continue under ordinary repository checks.

4. **Freeze candidate once**:
   Write the full `--json` payload to a scratch file inside `$SCRATCH_DIR` (`mktemp -d`) and print only a compact 1-line summary to stdout (omitting `--base-ref` when reviewing against the default base):
   ```bash
   gentle-odd rdd freeze --cwd "$REPO" --committed-only --base-ref "$BASE_REF" \
     --lenses "$LENSES" --lenses-reason "$LENSES_REASON" --json > "$SCRATCH_DIR/freeze.json"
   LINEAGE_ID="$(jq -er '.lineage_id | select(type == "string" and length > 0)' "$SCRATCH_DIR/freeze.json")"
   CHANGED_PATHS="$(jq -r '(.changed_paths // []) | join(",")' "$SCRATCH_DIR/freeze.json")"
   jq -er \
     '"FREEZE | " + .lineage_id + " | status=" + (.status // "unknown") + " | candidate=" + (.candidate_sha256 // "unknown") + " | files=" + ((.changed_paths // []) | length | tostring) + (if ((.stop_reason // "") != "") then " | stop=" + .stop_reason else "" end)' \
     "$SCRATCH_DIR/freeze.json"
   ```
   Retain `LINEAGE_ID`, `candidate_sha256`, and `CHANGED_PATHS` from `"$SCRATCH_DIR/freeze.json"`.

5. **Dispatch selected 4R lenses in parallel (read-only)**:
   Read [references/4r-lenses.md](./references/4r-lenses.md) for each selected lens's exact rules and `compact-v2` JSON output contract.
   - **Primary (honors your TUI `profiles.json` per-lens models/effort/fallbacks)**: write a parallel spec JSON setting `"jsonSchema": "~/.gemini/config/plugins/gentle-odd/skills/rdd-4r-review/references/compact-v2.schema.json"` (`"json_schema"` and `"prompt_file"` snake_case aliases are also accepted and `~/` is auto-expanded) on each lens task so the model returns valid `compact-v2` fields (`location`, `claim`, `proof_refs`) on the first pass, include the frozen `CHANGED_PATHS` list (from `freeze.json`'s `.changed_paths`) in every reviewer prompt so findings stay strictly in scope, then run `gentle-odd agent run-parallel --spec <spec.json> --json` passing `BypassSandbox: true` on the first `run_command` call when supported by the runtime schema (omit if unsupported) to avoid predictable `EPERM`/network blocks on `~/.gemini/antigravity-cli/installation_id` and `agy -p`.
   - **Fallback (native tier routing only if `gentle-odd agent run-parallel` is unavailable or declined)**: launch parallel `invoke_subagent` calls using `review-risk`, `review-readability`, `review-reliability`, `review-resilience` (passing the same frozen `CHANGED_PATHS` list) and state the fallback explicitly.

   **`gentle-ai` admission format for every lens**:
   - Both `location` AND every `proof_refs` entry MUST be a single bare frozen repo-relative `<path/to/file>:<line>` or `<path/to/file>:<start>-<end>` with integer line numbers only — even for newly created files.
   - Every finding's `location` MUST target a file present in the frozen candidate's `changed_paths` list (never report findings on untouched repository files).
   - Forbidden in `location` and every `proof_refs` entry (triggers `proof_path_out_of_scope`):
     - NO leading `./` (e.g. `./apps/web/foo.ts:12` is INVALID; use `apps/web/foo.ts:12`).
     - NO absolute filesystem paths (e.g. `/Users/.../foo.ts:12` is INVALID).
     - NO backticks, parenthetical explanations, spaces, or prose inside `location` or any `proof_refs` string.
     - NO comma-separated multi-ranges (e.g. `foo.ts:10-20,30-40` is INVALID; split into separate `proof_refs` entries).
     - NO paths outside the frozen repository candidate and no synthetic or non-canonical prefixes (e.g. `candidate-created-path:`, `changed-hunk:`, `differential-test:`, `before-after:`).
   - Base all findings strictly on frozen candidate files. Remain read-only and never attempt shell execution: `run_command` is not available to `review-*` lenses.

6. **Record & validate each lens output**:
   Save each lens's raw JSON output to a scratch file in `$SCRATCH_DIR` (`mktemp -d`), redirect the full `--json` response from `record-lens` to `"$SCRATCH_DIR/record-${lens}.json"`, and print only a compact 1-line summary to stdout so 50 KB+ JSON payloads never flood conversation context or `<SYSTEM_MESSAGE>` logs:
   ```bash
   gentle-odd rdd record-lens --cwd "$REPO" --lineage "$LINEAGE_ID" --lens "$lens" \
     --input "$SCRATCH_DIR/${lens}.json" --json > "$SCRATCH_DIR/record-${lens}.json"
   jq -er --arg lens "$lens" \
     '"RECORD | " + (.lineage_id // "unknown") + " | " + $lens + " | status=" + (.status // "unknown") + " | findings=" + (((.recorded_lenses[$lens].findings // []) | length) | tostring) + (if ((.stop_reason // "") != "") then " | stop=" + .stop_reason else "" end)' \
     "$SCRATCH_DIR/record-${lens}.json"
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
   After reporting results and confirming with the user in plain, everyday language (no raw internal jargon unless requested), burn terminal authority and advance the reviewed boundary. Redirect the full `--json` payload to `"$SCRATCH_DIR/ack.json"` and print only a compact 1-line summary:
   ```bash
   gentle-odd rdd ack --cwd "$REPO" --lineage "$LINEAGE_ID" --json > "$SCRATCH_DIR/ack.json"
   jq -er \
     '"ACK | " + (.lineage_id // "unknown") + " | status=" + (.status // "unknown") + (if ((.stop_reason // "") != "") then " | stop=" + .stop_reason else "" end)' \
     "$SCRATCH_DIR/ack.json"
   ```
   Clean up external scratch files. Never run delivery commands (`git push`, PR creation) without separate explicit user authorization.

## Handling `lens_context_budget_exceeded` (Multi-Slice RDD)

When `rdd assess`, `rdd freeze`, or `gentle-ai` reports `lens_context_budget_exceeded` (or an oversized candidate exceeds a lens context budget), split the review into chronological commit-range slices (~400 authored changed lines per slice, aligned with `chained-pr`) instead of trimming code, tests, or comments.

> **Proactive early slicing**: When a feature branch accumulates multiple commits exceeding ~400 authored changed lines, slice and freeze chronologically early instead of waiting for `lens_context_budget_exceeded`.

1. **Plan chronological slices**: Identify commit boundaries `base_ref = C0 < C1 < C2 ... <= HEAD` on the feature branch so each range `C(i-1)..Ci` forms a cohesive, self-contained work unit.
2. **Checkout a unique temporary slice branch**: Record the original branch or detached HEAD commit (`ORIG_REF="$(git -C "$REPO" symbolic-ref --quiet --short HEAD || git -C "$REPO" rev-parse HEAD)"`) before switching branches. For each slice `i` at commit `Ci`, derive a collision-proof branch name (`SLICE_BRANCH="rdd-slice-$(git rev-parse --short <Ci>)-<i>"`; if re-slicing the same commit/index, add a unique run suffix such as `-$(date +%s)` or clean up the stale branch first) instead of a static `rdd-slice-<i>`. Create it with `git checkout -b "$SLICE_BRANCH" <Ci>` and run `gentle-odd rdd assess` / `gentle-odd rdd freeze --cwd <repo> --committed-only --base-ref <C(i-1)> ... --json` (passing `BypassSandbox: true` on the first call when supported under `gentle-ai`).
3. **Run lenses cleanly with redirected `--json` and 1-line summaries**: Invoke `gentle-odd agent run-parallel --spec <spec.json> --cwd <repo> --json` (both a top-level JSON array `[...]` and a `{cwd, timeoutSeconds, tasks}` object spec are accepted; pass `BypassSandbox: true` on the first call when supported), write each lens's structured `compact-v2` JSON payload to its own `mktemp -d` file, and validate non-empty JSON before calling `gentle-odd rdd record-lens --input <file>`. Redirect every `rdd freeze`, `rdd record-lens`, and `rdd ack` `--json` payload to a file inside `$SCRATCH_DIR` and print only a compact 1-line summary per slice/lens to stdout so 50 KB+ JSON dumps never flood conversation context or `<SYSTEM_MESSAGE>` logs. **Never** run unguarded pipes (`| tail`, `| head`, or `| gentle-odd rdd record-lens`) without `set -euo pipefail`: a zero exit from `tail`/`head` masks a failed `record-lens` call and risks advancing slices with unrecorded lenses.

   ```bash
   set -euo pipefail

   REPO="${REPO:-$(pwd)}"
   ORIG_REF="$(git -C "$REPO" symbolic-ref --quiet --short HEAD || git -C "$REPO" rev-parse HEAD)"
   SLICE_BRANCH="rdd-slice-$(git -C "$REPO" rev-parse --short "$SLICE_COMMIT")-${SLICE_INDEX}"
   CREATED_SLICE_BRANCH=0
   SCRATCH_DIR="$(mktemp -d)"

   cleanup() {
     rc=$?
     cleanup_rc=0
     # Always return to the original branch or detached HEAD commit before deleting the temporary slice branch.
     current_ref="$(git -C "$REPO" symbolic-ref --quiet --short HEAD || git -C "$REPO" rev-parse HEAD || true)"
     if [ "$current_ref" != "$ORIG_REF" ]; then
       if ! git -C "$REPO" checkout "$ORIG_REF"; then
         echo "ERROR: failed to restore original ref '$ORIG_REF'" >&2
         cleanup_rc=1
       fi
     fi
     if [ "$CREATED_SLICE_BRANCH" -eq 1 ] && git -C "$REPO" show-ref --verify --quiet "refs/heads/${SLICE_BRANCH}"; then
       current_branch="$(git -C "$REPO" symbolic-ref --quiet --short HEAD || true)"
       if [ "$current_branch" = "$SLICE_BRANCH" ]; then
         echo "ERROR: skipping deletion of slice branch '$SLICE_BRANCH' because HEAD is still on it" >&2
         cleanup_rc=1
       elif ! git -C "$REPO" branch -D "$SLICE_BRANCH"; then
         echo "ERROR: failed to delete temporary slice branch '$SLICE_BRANCH'" >&2
         cleanup_rc=1
       fi
     fi
     if [ "$rc" -eq 0 ] && [ "$cleanup_rc" -eq 0 ]; then
       rm -rf "$SCRATCH_DIR"
     else
       echo "Preserved RDD scratch for retry: $SCRATCH_DIR" >&2
     fi
     if [ "$rc" -eq 0 ] && [ "$cleanup_rc" -ne 0 ]; then
       exit "$cleanup_rc"
     fi
   }
   trap cleanup EXIT

   git -C "$REPO" checkout -b "$SLICE_BRANCH" "$SLICE_COMMIT"
   CREATED_SLICE_BRANCH=1

   # Freeze once per slice; keep full JSON in scratch and emit a 1-line summary.
   gentle-odd rdd freeze --cwd "$REPO" --committed-only --base-ref "$BASE_REF" \
     --lenses "$LENSES" --lenses-reason "$LENSES_REASON" --json > "$SCRATCH_DIR/freeze.json"
   LINEAGE_ID="$(jq -er '.lineage_id | select(type == "string" and length > 0)' "$SCRATCH_DIR/freeze.json")"
   CHANGED_PATHS="$(jq -r '(.changed_paths // []) | join(",")' "$SCRATCH_DIR/freeze.json")"
   jq -er --arg slice "$SLICE_INDEX" \
     '"SLICE " + $slice + " | " + .lineage_id + " | freeze | status=" + (.status // "unknown") + " | files=" + ((.changed_paths // []) | length | tostring) + " | lenses=" + ((.lenses // []) | join(",")) + (if ((.stop_reason // "") != "") then " | stop=" + .stop_reason else "" end)' \
     "$SCRATCH_DIR/freeze.json"

   # <spec.json> accepts either a JSON array [...] or {cwd, timeoutSeconds, tasks}.
   # Include "Frozen changed paths: $CHANGED_PATHS" in each reviewer task prompt.
   gentle-odd agent run-parallel --spec "$SCRATCH_DIR/spec.json" --cwd "$REPO" --json > "$SCRATCH_DIR/parallel.json"

   while IFS= read -r lens; do
     [ -n "$lens" ] || continue
     jq -e -r --arg lens "$lens" '.results[] | select(.role == $lens) | .output' \
       "$SCRATCH_DIR/parallel.json" > "$SCRATCH_DIR/${lens}.json"
     jq -e '.review_result.lens_results[0]' "$SCRATCH_DIR/${lens}.json" > /dev/null
     gentle-odd rdd record-lens --cwd "$REPO" --lineage "$LINEAGE_ID" --lens "$lens" \
       --input "$SCRATCH_DIR/${lens}.json" --json > "$SCRATCH_DIR/record-${lens}.json"
     jq -er --arg slice "$SLICE_INDEX" --arg lens "$lens" \
       '"SLICE " + $slice + " | " + (.lineage_id // "unknown") + " | " + $lens + " | status=" + (.status // "unknown") + " | findings=" + (((.recorded_lenses[$lens].findings // []) | length) | tostring) + (if ((.stop_reason // "") != "") then " | stop=" + .stop_reason else "" end)' \
       "$SCRATCH_DIR/record-${lens}.json"
   done <<EOF
   $(printf '%s\n' "$LENSES" | tr ',' '\n')
   EOF

   # Run ack only after explicit user confirmation (set ACK_AFTER_CONFIRM=1).
   if [ "${ACK_AFTER_CONFIRM:-0}" = "1" ]; then
     gentle-odd rdd ack --cwd "$REPO" --lineage "$LINEAGE_ID" --json > "$SCRATCH_DIR/ack.json"
     jq -er --arg slice "$SLICE_INDEX" \
       '"SLICE " + $slice + " | " + (.lineage_id // "unknown") + " | ack | status=" + (.status // "unknown") + (if ((.stop_reason // "") != "") then " | stop=" + .stop_reason else "" end)' \
       "$SCRATCH_DIR/ack.json"
   fi
   ```
4. **Record and acknowledge per slice**: Run `gentle-odd rdd record-lens` for each lens and `gentle-odd rdd ack --cwd "$REPO" --lineage "$LINEAGE_ID" --json > "$SCRATCH_DIR/ack.json"` (after user confirmation in plain language) before advancing to slice `i + 1`, printing only the compact 1-line summary per step.
5. **Clean up and verify no temporary slice branches remain**: Once the final slice reaching `HEAD` is acknowledged (or after an interrupted run), return to `"$ORIG_REF"`, delete every temporary `rdd-slice-*` branch with `git branch -D <branch>`, remove external scratch files, and verify `git branch --list "rdd-slice-*"` returns empty output so stale branches never collide or remain orphaned.
