# Visual Loop (eyes)

Ported from Gentleman-Programming/gentle-shell (skills/tui-design/references/visual-loop.md) (Apache-2.0; see `../NOTICE.md`).

## Gentle ODD snapshot & general TUI capture

### Gentle ODD interactive TUI

Capture deterministic text renders of `gentle-odd`'s built-in TUI control panel (Overview & Modes, Role Models, RDD & Status) without requiring an interactive TTY:

```bash
gentle-odd ui [--cwd <dir>] [--snapshot]
```

Run `gentle-odd ui --cwd <dir> --snapshot` before and after edits to inspect alignment, truncation, glyphs, hierarchy, and panel layout across tabs or states.

### General terminal UIs

When reviewing or refining any terminal UI (or checking rendered colors, contrast, and live resize beyond a text snapshot):

1. Capture representative viewport sizes that match the shipped layout breakpoints (for example: wide `180x50`, breakpoint `140x40`, narrow `80x24`).
2. Run capture sessions in an isolated `mktemp -d` scratch directory so source sessions, state files, and configuration are never mutated.
3. Prefer your project's deterministic snapshot runner or a headless terminal-to-PNG capture pipeline (and read captured PNGs with `read_file`, which supports image files). Never send interactive prompts into a captured live agent session.
4. Remove any temporary scratch directories when done.

## Loop

1. Capture "before" at the sizes that matter; name files by size and step.
2. Write the critique or brief before editing.
3. Edit, re-capture, read both snapshots or PNGs, and compare against the brief point by point.
4. Stop after 3 rounds or when no P0-P2 remains; report what is left.
5. Pair visual checks with the repo's focused render tests (render counts, overflow, breakpoints).

## Mockups first

For redesigns, draw directions with `gentle-design` before code. Constrain artboards to the terminal: a fixed monospace grid in `ch` units at the real column count, theme colors only, no font sizes or radii, glyphs from the `DESIGN.md` family. Then match the implementation capture to the chosen artboard.
