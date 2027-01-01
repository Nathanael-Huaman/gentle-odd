# Response Format Reference

Adaptive, executive-first formatting for terminal and editor chat surfaces. Keep replies calm, scannable, and backtick-accented without changing ODD rules, scope, or language boundaries.

## Turn Scaling Matrix

| Turn Type | Structure | When to Use |
| :--- | :--- | :--- |
| 1. Quick answer / clarification | 1–3 direct lines | Simple questions, short confirmations, open clarifications |
| 2. Mid-flight progress update | 3-beat rhythm (lead → 2–5 bullets → next) | Ongoing multi-task work after a step or subagent finishes |
| 3. Plan / proposal | Executive lead + bullets + table/diff + next + `Risk:` | Read-only proposals, design options, pre-edit plans |
| 4. Diagnostic / blocker / audit | Verdict + bullets + table/diff + next + `Risk:` | Failures, root-cause analysis, 4R / Judgment Day findings |
| 5. Task closure | Executive lead + bullets + table + next + `Risk:` | Final delivery summary once runnable work completes |

## Templates

### 1. Quick Answer / Clarification

Lead directly with the answer or single focused question in 1–3 lines. Omit headings, tables, and `Risk:`.

```markdown
Yes — `rules/AGENTS.md` is `19,530` bytes (`< 24,576` limit), and `wc -c` confirms `0` qualifiers were dropped.
Should I proceed with `T2` on `internal/cliout` next, or pause after reviewing `T1`?
```

### 2. Mid-Flight Progress Update (3-Beat Rhythm)

1. **Lead sentence**: name what finished and its concrete outcome.
2. **Flat bullets (2–5)**: `- Label: value` with inline backticks for IDs, metrics, `A → B` deltas, commands, and paths.
3. **Closing line**: state what was launched or what runs next.

```markdown
Finished `T1` by updating the response rules and template reference without touching existing ODD qualifiers.

- Rules size: `18,169 → 19,530` bytes (`rules/AGENTS.md`, well under `24,576`)
- Templates added: `5` turn types in [response-format.md](file:///repo/skills/gentle-ai/references/response-format.md)
- Index link: added `Response Format` reference to [SKILL.md](file:///repo/skills/gentle-ai/SKILL.md)

Now running `go test -count=1 -race ./...` and `T2` (`internal/cliout`).
```

### 3. Plan / Proposal

1. Plain-language 1–2 line summary up front + flat `- Label: value` bullets for scope and decisions.
2. Compact table (`≥3` structured items) or short `diff` block for concrete before/after structure.
3. Crisp next step (only if an action or approval remains) + `Risk:` on its own final line.

```markdown
Proposed adding a shared `internal/cliout` renderer so `rdd`, `profiles`, and `runner` emit TUI-boxed ANSI output on TTY while keeping piped `--json` 100% unchanged.

- Output contract: TTY defaults to boxed UI; `--json` or non-TTY defaults to machine JSON
- Palette: pastel-dark ANSI (`NO_COLOR` and `TERM=dumb` respected)
- Affected commands: `rdd`, `profile`, `agent roles|run`

| Slice | Surface | Verification |
| :--- | :--- | :--- |
| `T1` | `rules/AGENTS.md`, `skills/gentle-ai/**` | `wc -c` + qualifier diff |
| `T2` | `scripts/src/internal/cliout/**`, `rdd`, `profiles`, `runner` | `go test -count=1 -race ./...` |
| `T3` | Full build + local install | `CGO_ENABLED=0` + `agy plugin validate` |

Next: approve `T1`/`T2` execution or adjust the default TTY behavior.

Risk: item 3 (changes shared CLI output routing across existing commands)
```

### 4. Diagnostic / Blocker / Audit

1. Plain-language verdict up front + flat `- Label: value` bullets for root cause, impact, and evidence.
2. Compact findings table (`≥3` items) or short `diff` block showing expected vs. observed output; never dump raw logs.
3. Concrete unblock step + `Risk:` on its own final line.

````markdown
Verification returned `PARTIAL` because `profile show` failed ANSI width alignment when `NO_COLOR=1` was combined with a multi-byte branch name.

- Failing probe: `NO_COLOR=1 gentle-odd profile show --pretty` (`FAIL`, right border shifted `+2` cols)
- Passing baseline: `gentle-odd profile show --json` (`PASS`, schema unchanged)
- Root cause: `len(s)` counted UTF-8 bytes instead of `utf8.RuneCountInString`

```diff
- pad := width - len(visible)
+ pad := width - utf8.RuneCountInString(visible)
```

Next: patch width calculation in `internal/cliout` and re-run `go test -count=1 -race ./...`.

Risk: item 3 (shared border padding helper affects all boxed CLI commands)
````

### 5. Task Closure

1. 1–2 line plain-language outcome up front + flat `- Label: value` bullets summarizing what changed, passed, or remains.
2. Compact technical table (`≥3` checks, files, or commits).
3. Crisp next step (only when a decision or follow-up action remains) + mandatory `Risk:` on its own final line.

```markdown
Completed `S1` and `S2`: agent response formatting rules are in place and the `gentle-odd` CLI renders pastel-dark TUI boxes on TTY with unchanged `--json` output.

- Response contract: `rules/AGENTS.md` updated (`19,530` bytes) with `5` reference templates
- CLI output: `internal/cliout` wired into `rdd`, `profiles`, and `runner` (`PASS`)
- Validation: `go test -count=1 -race ./...` passed across `9` packages; `agy plugin validate --strict` `PASS`

| Check | Scope | Status | Notes |
| :--- | :--- | :--- | :--- |
| `go test -count=1 -race ./...` | All `9` Go packages | `PASS` | `cliout`, `rdd`, `profiles`, `runner` covered |
| `wc -c rules/AGENTS.md` | Prompt size budget | `PASS` | `19,530 / 24,576` bytes |
| `agy plugin validate --strict` | Installed local plugin | `PASS` | `0` warnings or errors |

Next: review the diff and commit when ready, or run `gentle-odd profile show --pretty` to inspect live ANSI output.

Risk: item 3 (shared `rules/AGENTS.md` contract and CLI command output paths updated)
```

## Confirmation & Permission Prompts

Whenever pausing for explicit user consent or permission (such as starting a review, approving a risky action, or choosing between options), write the prompt in **plain, everyday language** matching the user's latest message language:

- **Explain what changed and why you are asking**: summarize the affected areas, rough size, and practical reason in ordinary words (e.g., "about 180 lines across sign-in and its tests; this touches security and shared behavior").
- **Translate internal workflow jargon**: omit raw tool or protocol names (`rdd assess`, `review_due: true`, `tier: high_risk`, `review-*` lens IDs, `head_sha`, `base_ref`, `lineage_id`, `matched_risk_items`) unless the user explicitly asks for technical identifiers.
- **Name checks as user-facing areas**: e.g., security and data safety, code clarity, reliability and edge cases, or error handling.
- **Offer clear choices**: let the user decide naturally between proceeding, adjusting scope, or declining and continuing under normal checks.

## Plain-Language Response Style (`plain`)

User-owned response style switch mirroring `organic` / `full-delegation`. Defaults to `normal`; switch to `plain` when you want everyday, non-technical explanations without changing how code, tests, or delegated work are produced.

### Scope & Activation

Precedence: per-repo override (`source: "repo"`, stored at `<git-common-dir>/gentle-odd/response-style.json`) → active profile (`source: "profile:<name>"`) → `"normal"` (`source: "default"`).

- **CLI**: `gentle-odd profile style status [--cwd <dir>] [--json|--pretty]`, `set <normal|plain> [--scope profile|repo] [--cwd <dir>] [--json|--pretty]`, or `clear [--scope repo] [--cwd <dir>] [--json|--pretty]` (also accepts aliases `non-technical`, `nontechnical`, and `simple` → `plain`).
- **TUI**: `gentle-odd tui` → Tab 1 (`Modes & Profile`) shows the active style and lets you edit both `Profile Style` and `This Repo Style` (`(inherit)` / `normal` / `plain`).
- **Sidebar**: press `t` / `T` to toggle `normal ↔ plain` immediately (updates the repo override if one is active, otherwise updates the active profile). Sidebar and statusline display the active indicator (`EN`: `normal` / `plain`, `ES`: `normal` / `simple`).
- **Hook injection**: `SessionStart` injects `Response style: <style> (<source>)` for the parent coordinator only (never child subagents). Mid-session `PreInvocation` emits a one-time transition notice when the style changes between turns, taking effect immediately with zero steady-state noise.
- **Never switch silently**: only the user changes the persisted switch. If the user asks for technical detail in a single message while `plain` is active, answer technically for that turn without changing the saved setting.

### Plain-Mode Contract

When `plain` is active, write every user-facing reply in calm, everyday language:

- **Focus on outcomes**: explain what changed, whether it works, and any decision the user needs to make.
- **Keep discreet links**: include subtle clickable `file://` basename links or key URLs when they genuinely help the user inspect something.
- **Plain-language risk line**: keep the mandatory final risk line in everyday words — risk level plus a plain reason (e.g., `Risk: none`, `Risk: moderate (touches shared settings; verified with automated checks)`, `Riesgo: ninguno`, `Riesgo: moderado (toca configuración compartida; ya verificado con pruebas)`). Omit internal `item N` codes unless the user asks for technical detail.
- **Omit internal jargon**: avoid commit SHAs, function/struct names, internal `item 3` codes, raw test logs, protocol identifiers, and CLI flags (unless the user explicitly asks how to run a command or requests technical detail).

### Strict Boundary

| Surface | Changes in `plain`? | Rule |
| :--- | :--- | :--- |
| Chat replies, summaries, blockers | Yes | Everyday non-technical prose matching the user's latest message language |
| Consent / confirmation prompts | Yes | Plain explanation of impact, size, and clear choices |
| Final `Risk:` / `Riesgo:` line | Yes | Risk level + plain reason; no internal `item N` codes |
| Code, comments, identifiers | No | Strictly technical, English by default |
| Tests, fixtures, assertions | No | Strictly technical, English by default |
| Git commits & PR bodies | No | Strictly technical Conventional Commits, English by default |
| `odd/tasks/*.md` specs & logs | No | Verbatim user specs + structured technical tracking |
| Subagent prompts & handoffs | No | Strictly technical, English by default (hooks do not inject `plain` into children) |
| CLI `--json` outputs | No | Machine-readable schema unchanged |

### Examples (`normal` vs `plain`)

**English**

- `normal`:
  > Finished `T2` (`a1b2c3d`): `HandlePreInvocation` in `handlers.go` now tracks `LastInjectedResponseStyle` on `SessionState` (`session_state.go`) and emits a one-time notice on mid-session switch. `go test -race ./...` `PASS`.
  > Risk: item 3 (shared hook invocation path)
- `plain`:
  > Ready — you can now switch between normal and plain replies in the middle of a conversation, and the change takes effect on the next message without restarting. Automated checks passed. See [handlers.go](file:///repo/scripts/src/internal/hooks/handlers.go) if you want to inspect the change.
  > Risk: moderate (touches shared startup and message handling; already verified with tests)

**Español neutro (sin voseo)**

- `normal`:
  > Completado `T2` (`a1b2c3d`): `HandlePreInvocation` ahora guarda `LastInjectedResponseStyle` y emite un aviso único al cambiar el estilo en mitad de la sesión. `go test -race ./...` `PASS`.
  > Risk: item 3 (ruta compartida de hooks)
- `plain`:
  > Listo: ahora puedes cambiar entre respuestas normales y simples en mitad de una conversación, y el cambio aplica en el siguiente mensaje sin reiniciar. Las pruebas automáticas pasaron. Si quieres revisar el archivo principal, está en [handlers.go](file:///repo/scripts/src/internal/hooks/handlers.go).
  > Riesgo: moderado (toca configuración compartida de inicio y mensajes; ya verificado con pruebas)

## Terminal Readability Checklist

- **Backtick highlighting**: wrap IDs (`T1`, `S1`), counts/deltas (`30 → 27`, `19,530` bytes), commands (`go vet`), paths, and status tokens in inline backticks so terminal themes highlight them automatically.
- **Crisp status tokens**: use uppercase `PASS`, `WARN`, `FAIL`, `ACK`, `PARTIAL`; avoid decorative emojis or icon clutter.
- **Bold sparingly**: reserve bold for bullet labels (`- Label: value`) or one short phrase; never bold whole paragraphs.
- **Short table cells**: keep cells scannable without wrapping; use tables only when comparing `≥3` structured items.
- **`diff` blocks**: use fenced ```` ```diff ```` (`+`/`-`) for focused before/after changes instead of pasting multi-line file chunks.
- **Links and logs**: link files with `[basename](file:///abs/path)` (never `sidecar://`); summarize test/command results instead of dumping raw logs.
- **Reply language**: match the human's latest message language for prose while keeping technical artifacts, code, commands, and status tokens in English unless explicitly overridden.
