---
name: gentle-design
description: >-
  Trigger: design a screen or page, mockup, landing page, UI directions, artboards, try a different approach, design system sync. HTML design directions in design/<slug>/.
---

# Gentle Design

Ported from Gentleman-Programming/gentle-shell (skills/design/SKILL.md) (Apache-2.0).

## Activation Contract

Use this skill by default whenever the user asks, in plain words, for a UI design, mockup, screen, landing page, or visual directions, or iterates on artboards under `design/`. Do not use it to implement production code in the project's stack.

Every action works from a plain request through this skill and the `gentle_design` and `gentle_design_comments` MCP tools (provided by the `gentle-design` MCP server in `gentle-odd`). When needed from the CLI, `gentle-odd design serve <slug>`, `gentle-odd design list`, and `gentle-odd design status` are also available.

In Antigravity stdio MCP mode there is no live push channel from the browser canvas into an active turn (`#gd-config` sets `delivery.comment` to `true` and live push flags `batch`, `implement`, `variant`, and `part` to `false`): canvas comments and layout persist directly to `design/<slug>/comments.json` and `design/<slug>/layout.json` (and any saved handoffs/parts to `design/<slug>/handoffs.json` and `design/<slug>/parts.json`), while artboard/part implementation handoffs are tracked via `gentle_design` (`implement`/`handoff`) in `handoffs.json`/`parts.json` and open comments are picked up via `gentle_design_comments` when the user asks to apply or implement them.

## Coordinator vs. Headless Worker Boundary

- **ONLY the coordinator** invokes `gentle_design` and `gentle_design_comments` MCP tools (`list`, `open`, `stop`, `implement`, `handoff`, `resolve`).
- **Headless `gentle-ai-worker` instances** (`GENTLE_ODD_CHILD=1`) NEVER call MCP tools (`agy -p` auto-denies `McpTool`). They edit only `design/<slug>/*.html`, `design/<slug>/design.json`, `design/system.*`, or app files inside their `Allowed edit surfaces` (reading `design/<slug>/comments.json` directly when resolving comments), and report requested `open`/`implement`/`handoff`/`resolve` actions (plus resolved comment IDs and changed paths) in their return handoff so the coordinator executes the MCP calls.

## Git Hygiene & Large Artboard Timeouts

- **Canvas state git hygiene**: `design/<slug>/handoffs.json` (along with `parts.json`, `layout.json`, `comments.json`, and `.screenshots/`) is local canvas state written by `implement`/`handoff` and the canvas UI. Either `.gitignore` these files when ephemeral or stage/commit them intentionally before running `gentle-odd rdd assess --committed-only` or cutting a release.
- **Large artboards & parallel sharding**: for large HTML artboards (100+ KB) or multi-artboard batches, shard one artboard per parallel worker with strictly disjoint `design/<slug>/0N-<name>.html` edit surfaces (keeping shared `design/<slug>/design.json` coordinator-owned or assigned to a single writer) and pass `--timeout 900` (or `timeoutSeconds: 900` in the `gentle-odd agent run-parallel` spec).

## Hard Rules

- Every artboard is one self-contained HTML file: inline CSS, JS, and SVG; system font stacks only. Never reference external URLs, CDNs, remote fonts, images, or scripts. One exception, under "Vendored libraries": a library vendored inside the design folder and served from there.
- Use realistic content for the audience; no lorem ipsum or placeholder names.
- Accessible markup: semantic elements and landmarks, WCAG AA contrast, visible focus styles, `prefers-reduced-motion` respected for any motion.
- When `design/system.md` exists, read it first and use only its tokens and component rules; run the Self-check from "Design system sync" before finishing any artboard.
- Ask at most one clarifying question, and only when the brief lacks the goal or the content.
- Iterating edits only the targeted artboard. Never rewrite the others.

## Decision Gates

| Situation | Action |
| --- | --- |
| New brief | Write N clearly different directions (3 by default, or the number asked) to a new `design/<slug>/` |
| Feedback on one artboard | Edit that file only; keep its manifest entry, update `tradeoff` if it changed |
| "Save and try a different approach" | Add a new artboard with the next `NN`; keep previous ones; append it to the manifest |
| User wants to tune values (spacing, color, type scale) | Add sliders or controls in the artboard plus a "Copy as prompt" button that copies the chosen values as a prompt |
| `design/<slug>/` already exists for a new brief | Pick a new slug; never overwrite another design |
| Saved canvas comments exist in `design/<slug>/comments.json`, or the user asks to apply them | Follow "Canvas comments" below |
| The brief asks for 3D, WebGL, a camera journey, or timeline animation | Say plainly that artboards cannot load from a CDN: their CSP blocks cross-origin modules, network loads, and WebAssembly. A hand-written scene is allowed under "Self-contained 3D scenes"; a 3D library is allowed only as a vendored file inside the design under "Vendored libraries", and never a runtime fetch of a model or a texture. Offer the static or CSS-motion direction when the scene adds nothing to the job, following `gentle-ui-design`'s `motion-and-spatial.md` |
| User asks to sync or capture the project's design system | Follow "Design system sync" below |
| The user asks to show, stop, or list designs, or to implement an artboard | Call the `gentle_design` MCP tool (`open`, `stop`, `list`, or `implement` with `<slug>/<artboard>`); follow the handoff text `implement` returns, and report progress with `action: "handoff"`: `status: "in_progress"` when you start, `status: "implemented"` when done, with `previewUrl` set to the running app's loopback URL when one is running |

## Self-contained 3D scenes

A 3D brief can still get a real scene: it lives inside the artboard, built by you, under these limits.

1. Hand-write the WebGL. One perspective camera, a depth test and per-face normals; generate the geometry in the file from primitives. No three.js, no GLTF or any other model file, no texture fetched from anywhere.
2. Ask for `webgl`, then `experimental-webgl`. A null context is a normal outcome, not a failure to swallow silently.
3. Keep a CSS 3D fallback that also turns: `transform-style: preserve-3d` on a turntable plus a `rotateY` keyframe. A machine without WebGL must still see the scene move.
4. One turn, then still. Under `prefers-reduced-motion: reduce` the scene renders a single posed frame and schedules nothing.
5. Keep the content in the DOM: price, labels and the primary action read and work with no scene at all.
6. Hide the canvas with its own selector, `.stage canvas[hidden] { display: none }`: an author `display` rule outranks the user-agent `[hidden]` rule, so `canvas.hidden = true` alone leaves an empty box on the page.
7. Verify what you can without a browser: `node --check` the inline script, and project the scene through its own matrices at several angles to confirm the geometry stays inside the frustum.

## Vendored libraries

One library may be vendored into a design, and only with all of these:

1. It lives inside the design folder as `design/<slug>/vendor/<name>.<version>.min.js`. The canvas serves files only from inside a design, so a sibling `design/vendor/` is not reachable and an `assets/` copy is not either.
2. The artboard loads it same-origin with a relative path (`./vendor/<name>.<version>.min.js`). Any other origin is refused by the artboard CSP, so never write a CDN URL.
3. `design/<slug>/vendor/README.md` records the name, the exact version, the source URL and the `sha256` of the file, and the license text ships beside it. A vendor file nobody can trace is not allowed.
4. One library per design. No transitive bundle, and no loader that fetches at runtime: `connect-src 'none'` blocks every request, so a model or a texture is embedded bytes or it does not exist.
5. The artboard stays self-contained for everything else: inline CSS and SVG, system fonts, content in the DOM.
6. A scene that needs the library still degrades: when the vendor file is missing or WebGL is unavailable, the artboard shows a designed fallback that still turns or holds a posed frame. A blank box means this rule was not followed.

## Before designing

Run this gate before every new brief: call the `gentle_design` tool with `action: "list"`, then:

| `list` reports | Action |
| --- | --- |
| `system.exists` false and `designSources` present | Run "Design system sync" first, tell the user in one line that you synced the project's design system, then design with it |
| No `designSources` | Skip the sync and design freely |
| `system.staleSources` present | Name those sources, say `design/system.md` may be outdated, and offer to sync again before designing; re-sync only with the user's OK, and never use the stale tokens silently |

## Execution Steps

1. Take the brief: goal, layout, content, audience.
2. Load `gentle-ui-design`: read its `SKILL.md` and only the references that match the brief's audience, primary job, and success condition. This skill owns delivery; that one owns UX quality.
3. Choose a kebab-case slug from the brief.
4. Make the directions differ in structure or visual strategy, not only in color. Label each with the tradeoff it makes.
5. Write `design/<slug>/NN-<name>.html` per artboard (`01-…`, `02-…`; kebab-case name).
6. Write `design/<slug>/design.json`:

```json
{
  "title": "Pricing page",
  "brief": "Pricing page for a note-taking app aimed at students",
  "feature": "odd/tasks/pricing-page.md",
  "artboards": [
    { "file": "01-comparison-table.html", "title": "Comparison table", "tradeoff": "Dense and scannable; weaker emotional pull", "width": 1440, "height": 900 },
    { "file": "02-single-plan-hero.html", "title": "Single plan hero", "tradeoff": "Strong focus; hides plan differences", "width": 1440, "height": 900 }
  ]
}
```

7. Set `width`/`height` to the artboard's intended viewport in CSS pixels; keep the manifest in sync with the files on every change. Fields: `title`, `brief`, optional `feature`, and `artboards[]` with `file`, `title`, `tradeoff`, `width`, `height`.
8. ODD link: when the design comes from a tracked ODD feature (an existing `odd/tasks/<feature>.md` for the current work), set `feature` to that path and append one entry to that document's `## Log` naming `design/<slug>/` and its artboards. When an artboard of that design is handed off to implement, the Log entry also names the chosen artboard (the one handed off; `list` reports it as `Chosen`) and that the others are alternatives. For small untracked work, omit `feature` and leave the design standalone; never create a feature document just to link it.
9. UX self-check, for every artboard you finish: pass it against the `gentle-ui-design` composition-and-feedback (hierarchy, density, feedback) and adaptive-interfaces (narrow screens, input access, states) guidance, and fix every gap before you report.
10. After writing or changing artboards, call the `gentle_design` tool with `action: "open"` and the slug, unless the user said not to. It refreshes an open canvas tab instead of opening another, so call it after every change. Report the URL it returns.

## Design system sync

1. Read only, and never edit project source. Sources: CSS custom properties (`:root`, `@theme`, `[data-theme]`), the Tailwind config or v4 `@theme`, component library folders, existing token files, and the fonts they declare.
2. Write `design/system.md`: colors (token name, value, usage), typography, spacing, radius, shadows, motion (durations, easing curves, stagger, and reduced-motion behavior), and component rules. Keep shadows and motion in separate `##` sections. For each CSS custom property, use a table row under a `##` section, with the backticked token name in the first cell and its backticked value in the second cell. Each entry names its source `path`. Record only values found in the sources.
3. Write `design/system.html`: one self-contained artboard, 1440 px wide, that renders those tokens (swatches, type scale, spacing, radius, shadows, motion) and the core components, under the same no-external-URL rules. The canvas shows it as the first board of every design.
4. When no design sources exist, say so and propose a minimal starter system for the user to accept; never present invented values as project tokens.
5. Self-check, for every artboard you finish while `design/system.md` exists: list the colors and font families the artboard uses, compare them with the system tokens, and fix every deviation before you report.

## Canvas comments

Canvas comments live in `design/<slug>/comments.json` (saved from the canvas UI for agent pickup in Antigravity stdio MCP mode; similarly, handoffs and selected parts are persisted in `design/<slug>/handoffs.json` and `design/<slug>/parts.json`).

1. Read the open comments with the `gentle_design_comments` tool (`action: "list"`, optional `slug` and `file`). Without the tool, read `design/<slug>/comments.json` directly and use the entries whose `status` is `"open"`.
2. Apply each comment by editing only the artboard in its `file`; use `selector` and `excerpt` to find the element. When a comment has a `screenshot`, open `design/<slug>/<screenshot>` with `read_file` first: it shows what the user saw, often a transient state the static artboard lacks.
3. Mark each applied comment resolved with the tool (`action: "resolve"`, `slug`, `ids`). Without the tool, set its `status` to `"resolved"` and `resolvedAt` to the current ISO time, keeping every other entry and field as is. Leave comments you did not apply open, and say why.

The file format, for agents that only have file access:

```json
{
  "version": 1,
  "comments": [
    { "id": "k3x9p2ab", "file": "02-bold.html", "selector": "body > header > h1", "excerpt": "Ship faster", "comment": "Make the headline shorter.", "createdAt": "2026-10-26T10:00:00.000Z", "status": "open", "sentAt": null, "resolvedAt": null },
    { "id": "m7q2w9cd", "file": "02-bold.html", "selector": "#cta", "excerpt": "Start", "comment": "The button jumps during the hover transition.", "screenshot": ".screenshots/m7q2w9cd.png", "createdAt": "2026-10-26T10:05:00.000Z", "status": "open", "sentAt": null, "resolvedAt": null }
  ]
}
```

`screenshot` is optional: a path relative to the design folder, under `.screenshots/`, present only when the user attached an image.

Never delete or reorder entries, and keep the file valid JSON: the canvas refuses to overwrite a file it cannot parse.

## Output Contract

Return: the slug, each artboard file with its title and tradeoff, which files changed in this turn, the comment ids resolved in this turn, and any open question. Give the canvas URL from step 10, or mention that `gentle_design` (`action: "open"`) or `gentle-odd design serve <slug>` shows the canvas when you did not open it. For a sync, return the source paths read, the token counts per group, and whether the system is a proposed starter; after an automatic sync from "Before designing", say it ran and report it the same way.

## References

- `design/system.md` in the project, when present — the design tokens to follow.
- `gentle-ui-design` skill — UX quality guidance paired with every artboard.
