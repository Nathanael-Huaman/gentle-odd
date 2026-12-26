# 4R Review Lenses & Compact-v2 Contract

Ported verbatim from `Gentleman-Programming/gentle-shell` (`assets/agents/review-risk.md`, `review-readability.md`, `review-reliability.md`, `review-resilience.md`).

## Lens Selection Matrix

- **`review-risk`** (R1 Risk): when a mistake could expose, lose, or irreversibly change stored data, credentials, permissions, guards, or contracts others consume.
- **`review-readability`** (R2 Readability): when it changes public APIs, command output/messages, documentation, or non-trivial code structure others depend on.
- **`review-reliability`** (R3 Reliability): when it changes logic or observable behavior that tests should pin.
- **`review-resilience`** (R4 Resilience): when it changes behavior under failure: errors, retries, timeouts, partial writes, load, or concurrency.

## Rules by Lens

### R1 Risk (`review-risk`)
- Flag hardcoded secrets, tokens, API keys, JWT secrets, or DB URLs in code or committed examples.
- Block frontend-only authz; require backend verification on every request.
- Flag unescaped/unsanitized user input reaching HTML/DOM sinks.
- Block SQL/NoSQL/command strings built by concatenation instead of parameterization.
- Flag auth cookies missing `httpOnly`, `secure`, or `sameSite`.
- Require evidence for dependency/security findings (cite scan failure or vulnerable package, not "looks risky").

### R2 Readability (`review-readability`)
- Flag magic numbers that should be named constants or business-rule objects.
- Flag long parameter lists that should be parameter objects.
- Flag duplicated logic across components/hooks/modules.
- Flag dead code: commented-out blocks, unused imports, unreachable branches, never-called functions.
- Flag naming that hides intent or requires comment-heavy explanation.
- Require concrete evidence for "too complex" claims (cite exact function, branch, or pattern); do not flag small, clear, self-explanatory local helpers.

### R3 Reliability (`review-reliability`)
- Block behavior changes without tests asserting externally visible contracts.
- Flag implementation-centric tests instead of user/behavior-centric tests.
- Flag missing edge cases: boundaries, invalid inputs, empty states, retries, failure paths.
- Block CI passing with `test.only`; require `forbidOnly` or equivalent.
- Flag misallocated coverage (heavy E2E where cheap deterministic unit/integration tests fit) and weak UI selectors.
- Require determinism (same input -> same output; controlled external dependencies) and documented contract/examples for new APIs.

### R4 Resilience (`review-resilience`)
- Flag failures with no fallback, retry, or graceful-degradation path.
- Block ignored production error-rate or build/test thresholds (anchors: test/build success <95%, prod error >1% investigate, >2% emergency, >5% all hands).
- Flag releases that can regress without observability/alerting hooks or concrete rollback/fix-forward readiness.
- Flag performance regressions exceeding user-visible budgets or lacking measurement; require evidence of SLO/latency/load impact (not generic "might be slow").

## Compact-v2 JSON Output Contract (Mandatory)

Every lens runs strictly read-only once against the frozen candidate diff and returns **ONLY** one single compact JSON object matching this envelope (zero markdown fences, zero trailing prose, zero multi-line NDJSON):

```json
{
  "review_result": {
    "lens_results": [
      {
        "lens": "review-risk",
        "findings": [
          {
            "id": "R1-001",
            "lens": "review-risk",
            "location": "path/to/file.go:42",
            "severity": "CRITICAL",
            "claim": "Concrete user-impact claim supported by the diff.",
            "evidence_class": "deterministic",
            "causal_disposition": "introduced",
            "proof_refs": ["path/to/file.go:42"]
          }
        ],
        "evidence": ["Concrete scope-reviewed evidence."]
      }
    ]
  }
}
```

- Required finding fields (all non-empty): `id` (`R1-001` for `review-risk`, `R2-001` for `review-readability`, `R3-001` for `review-reliability`, `R4-001` for `review-resilience`, matching `^R[1-4]-[A-Za-z0-9][A-Za-z0-9._-]*$`), `lens`, `location`, `severity`, `claim`, `evidence_class`, `causal_disposition`, and non-empty `proof_refs`.
- Allowed `severity`: `BLOCKER | CRITICAL | WARNING | SUGGESTION` (never empty `""`; only candidate-caused `BLOCKER`/`CRITICAL` require correction).
- Allowed `evidence_class`: `deterministic | inferential | insufficient`.
- Allowed `causal_disposition`: `introduced | behavior-activated | worsened | pre-existing | base-only | unknown`.
- Clean result: `"findings": []` and a **non-empty** `"evidence"` array naming the exact files/lines reviewed.
- Machine-enforceable JSON Schema path for `gentle-odd agent run-parallel` (`"json_schema"`): [compact-v2.schema.json](./compact-v2.schema.json).

### `gentle-ai` admission format

- Both `location` AND every `proof_refs` entry MUST be a single bare frozen repo-relative `<path/to/file>:<line>` or `<path/to/file>:<start>-<end>` with integer line numbers only — even for newly created files.
- Every finding's `location` MUST target a file present in the frozen candidate's `changed_paths` list (never report findings on untouched repository files).
- Forbidden in `location` and every `proof_refs` entry (triggers `proof_path_out_of_scope`):
  - NO leading `./` (e.g. `./apps/web/foo.ts:12` is INVALID; use `apps/web/foo.ts:12`).
  - NO absolute filesystem paths (e.g. `/Users/.../foo.ts:12` is INVALID).
  - NO backticks, parenthetical explanations, spaces, or prose inside `location` or any `proof_refs` string.
  - NO comma-separated multi-ranges (e.g. `foo.ts:10-20,30-40` is INVALID; split into separate `proof_refs` entries).
  - NO paths outside the frozen repository candidate and no synthetic or non-canonical prefixes (e.g. `candidate-created-path:`, `changed-hunk:`, `differential-test:`, `before-after:`).
- Base all findings strictly on frozen candidate files. Remain read-only and never attempt shell execution: `run_command` is not available to `review-*` lenses.
