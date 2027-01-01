package tui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"gentle-odd/internal/profiles"
)

// Version is the plugin release version displayed in the TUI header, synced from main.
var Version = "1.5.7"

const (
	ansiReset = "\x1b[0m"
	ansiBold  = "\x1b[1m"
	ansiDim   = "\x1b[2m"
	ansiPink  = "\x1b[38;2;240;149;200m"
	ansiRose  = "\x1b[38;2;215;160;184m"
	ansiGreen = "\x1b[38;2;134;239;172m"
	ansiAmber = "\x1b[38;2;253;224;71m"
	ansiRed   = "\x1b[38;2;252;165;165m"
	ansiCyan  = "\x1b[38;2;125;211;252m"
	ansiSelBg = "\x1b[48;2;56;36;50m"
)

func (a *App) boxWidth() int {
	w := a.Width - 4
	if w > 96 {
		w = 96
	}
	if w < 58 {
		w = 58
	}
	return w
}

// visibleLen measures printable rune width excluding ANSI escape sequences.
func visibleLen(s string) int {
	n := 0
	inEsc := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			inEsc = true
			i += 2
			continue
		}
		if inEsc {
			if (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') {
				inEsc = false
			}
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		n++
		i += size
	}
	return n
}

func truncatePlain(s string, maxLen int) string {
	if maxLen <= 1 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen-1]) + "…"
}

func boxTop(title string, width int) string {
	inner := width - 2
	if title == "" {
		return "  " + ansiRose + "╭" + strings.Repeat("─", inner) + "╮" + ansiReset + "\r\n"
	}
	tLen := visibleLen(title)
	right := inner - tLen - 3
	if right < 1 {
		right = 1
	}
	return "  " + ansiRose + "╭─ " + ansiReset + title + ansiRose + " " + strings.Repeat("─", right) + "╮" + ansiReset + "\r\n"
}

func boxLine(content string, width int) string {
	inner := width - 4 // 1 space padding left & right
	pad := inner - visibleLen(content)
	if pad < 0 {
		pad = 0
	}
	return "  " + ansiRose + "│ " + ansiReset + content + strings.Repeat(" ", pad) + ansiRose + " │" + ansiReset + "\r\n"
}

func boxSelectedLine(content string, width int) string {
	inner := width - 4
	pad := inner - visibleLen(content)
	if pad < 0 {
		pad = 0
	}
	return "  " + ansiRose + "│ " + ansiReset + ansiSelBg + content + strings.Repeat(" ", pad) + ansiReset + ansiRose + " │" + ansiReset + "\r\n"
}

func boxBottom(width int) string {
	return "  " + ansiRose + "╰" + strings.Repeat("─", width-2) + "╯" + ansiReset + "\r\n"
}

func pill(label string, active bool) string {
	if active {
		return ansiPink + ansiBold + "[● " + label + "]" + ansiReset
	}
	return ansiDim + " ○ " + label + " " + ansiReset
}

// Render builds the complete responsive ANSI UI buffer.
func (a *App) Render() string {
	w := a.boxWidth()
	var b strings.Builder

	// Top Header Card
	ver := strings.TrimSpace(Version)
	if ver == "" {
		ver = "1.5.7"
	}
	b.WriteString(boxTop(ansiPink+ansiBold+"gentle-odd v"+ver+ansiReset+ansiDim+" · ODD Control Panel"+ansiReset, w))
	b.WriteString(boxLine(ansiDim+"Workspace: "+ansiReset+truncatePlain(a.Cwd, w-16), w))

	modeColor := ansiGreen
	if a.EffectiveMode.Mode == profiles.ModeFullDelegation {
		modeColor = ansiAmber
	}
	rddColor := ansiGreen
	if a.RDDState.Mode == "off" {
		rddColor = ansiAmber
	}
	engColor := ansiGreen
	if a.EngramStatus == "offline" {
		engColor = ansiAmber
	}
	styleVal := a.EffectiveStyle.Style
	if styleVal == "" {
		styleVal = profiles.StyleNormal
	}
	styleColor := ansiGreen
	if styleVal == profiles.StylePlain {
		styleColor = ansiCyan
	}
	styleLabel := styleVal
	if a.EffectiveStyle.Source != "" {
		styleLabel = fmt.Sprintf("%s (%s)", styleVal, a.EffectiveStyle.Source)
	}
	modeStyleLine := fmt.Sprintf("Mode: %s%s%s  ·  Style: %s%s%s",
		modeColor+ansiBold, a.EffectiveMode.Mode, ansiReset,
		styleColor+ansiBold, styleLabel, ansiReset,
	)
	metaLine := fmt.Sprintf("Profile: %s%s%s  ·  RDD: %s%s%s  ·  Engram: %s%s%s",
		ansiCyan+ansiBold, a.ActiveProfile, ansiReset,
		rddColor+ansiBold, a.RDDState.Mode, ansiReset,
		engColor, a.EngramStatus, ansiReset,
	)
	b.WriteString(boxLine(modeStyleLine, w))
	b.WriteString(boxLine(metaLine, w))
	b.WriteString(boxBottom(w))

	// If an overlay is open, render the clean focused modal instead of cluttering the screen
	if a.Overlay != OverlayNone {
		a.renderOverlay(&b, w)
		a.renderFooter(&b, w)
		return b.String()
	}

	// Tab Bar
	tabs := []string{"1 Modes & Profile", "2 Role Models", "3 RDD & Repo Status"}
	var tabStr strings.Builder
	tabStr.WriteString("  ")
	for i, t := range tabs {
		if i == a.Tab {
			tabStr.WriteString(ansiPink + ansiBold + " [● " + t + "] " + ansiReset)
		} else {
			tabStr.WriteString(ansiDim + "  " + t + "  " + ansiReset)
		}
	}
	b.WriteString(tabStr.String() + "\r\n")

	// Active Tab Card + Contextual Help Card
	switch a.Tab {
	case TabModes:
		a.renderModesTab(&b, w)
	case TabRoles:
		a.renderRolesTab(&b, w)
	case TabRDD:
		a.renderRDDTab(&b, w)
	}

	a.renderFooter(&b, w)
	return b.String()
}

func (a *App) renderModesTab(b *strings.Builder, w int) {
	profMode := a.Profiles.Workflow[a.ActiveProfile].OrchestratorMode
	if profMode == "" {
		profMode = profiles.ModeOrganic
	}
	profStyle := profiles.EffectiveProfileStyle(*a.Profiles, a.ActiveProfile)
	repoRDDOn := !(a.RDDState.Mode == "off" && a.RDDState.Source == "repo")
	globalRDDOn := !(a.RDDState.Mode == "off" && a.RDDState.Source == "global")

	pinLabel := "Pin profile to repo"
	pinBadge := ansiDim + "(follows global)" + ansiReset
	if a.RepoPinned == a.ActiveProfile && a.RepoPinned != "" {
		pinLabel = "Unpin profile from repo"
		pinBadge = ansiGreen + "● pinned (" + a.RepoPinned + ")" + ansiReset
	}

	rows := []struct {
		label   string
		control string
		help    string
	}{
		{
			"Active Profile",
			ansiCyan + ansiBold + a.ActiveProfile + ansiReset + ansiDim + fmt.Sprintf("  (%d total · Enter to pick)", len(a.ProfileNames)) + ansiReset,
			"Select which named profile supplies your orchestrator mode and per-role models.",
		},
		{
			"Profile Mode",
			pill("organic", profMode == profiles.ModeOrganic) + "  " + pill("full-delegation", profMode == profiles.ModeFullDelegation),
			"organic: small tasks run inline. full-delegation: parent NEVER edits repo files; every edit goes to bounded workers.",
		},
		{
			"This Repo Mode",
			pill("inherit", a.RepoMode == "") + " " + pill("organic", a.RepoMode == profiles.ModeOrganic) + " " + pill("full-delegation", a.RepoMode == profiles.ModeFullDelegation),
			"Override orchestrator mode for THIS repository only without changing your global profile.",
		},
		{
			"Profile Style",
			pill("normal", profStyle == profiles.StyleNormal) + "  " + pill("plain", profStyle == profiles.StylePlain),
			"normal: standard technical responses. plain: everyday non-technical language with discreet links and plain-language risk summary.",
		},
		{
			"This Repo Style",
			pill("inherit", !a.RepoStyleSet) + " " + pill("normal", a.RepoStyleSet && a.RepoStyle == profiles.StyleNormal) + " " + pill("plain", a.RepoStyleSet && a.RepoStyle == profiles.StylePlain),
			"Override response style for THIS repository only without changing your global profile.",
		},
		{
			"RDD (This Repo)",
			pill("on", repoRDDOn) + "  " + pill("off", !repoRDDOn),
			"Toggle Receipt-Driven Development (4R risk review) for this repository. Global OFF still takes precedence.",
		},
		{
			"RDD (Global)",
			pill("on", globalRDDOn) + "  " + pill("off", !globalRDDOn),
			"Machine-wide RDD switch (ON by default). Turning Global OFF disables RDD across all repositories.",
		},
		{
			pinLabel,
			pinBadge,
			"Pinning locks this repository to the active profile so switching global profiles will not affect this repo.",
		},
		{
			"+ Create new profile",
			ansiPink + "Enter to create" + ansiReset,
			"Clone current role models into a new named profile (e.g. a dedicated full-delegation or budget profile).",
		},
	}

	b.WriteString(boxTop(ansiBold+"Overview & Modes"+ansiReset, w))
	for i, r := range rows {
		sel := a.Cursor[TabModes] == i
		marker := "  "
		if sel {
			marker = ansiPink + ansiBold + "▸ " + ansiReset
		}
		line := fmt.Sprintf("%s%-24s  %s", marker, truncatePlain(r.label, 24), r.control)
		if sel {
			b.WriteString(boxSelectedLine(line, w))
		} else {
			b.WriteString(boxLine(line, w))
		}
	}
	b.WriteString(boxBottom(w))

	// Contextual help box
	help := rows[a.Cursor[TabModes]].help
	b.WriteString(boxTop(ansiDim+"What this setting does"+ansiReset, w))
	for _, wrapped := range wrapText(help, w-6) {
		b.WriteString(boxLine(ansiDim+wrapped+ansiReset, w))
	}
	b.WriteString(boxBottom(w))
}

func (a *App) renderRolesTab(b *strings.Builder, w int) {
	b.WriteString(boxTop(ansiBold+"Role Models"+ansiReset+ansiDim+" (Enter on any role to configure Model, Effort & Fallback)"+ansiReset, w))
	b.WriteString(boxLine(ansiDim+fmt.Sprintf("  %-20s  %-25s  %-8s  %s", "ROLE", "MODEL", "EFFORT", "FALLBACK")+ansiReset, w))

	roleDesc := map[string]string{
		"gentle-ai-explore":  "Read-only codebase/web explorer triggered past 3 inline reads (fast economical model recommended).",
		"gentle-ai-worker":   "Bounded implementation writer restricted to Allowed edit surfaces (strong coding model recommended).",
		"gentle-ai-verify":   "Independent high-risk verifier probing behavior in an isolated mktemp -d scratch copy.",
		"review-risk":        "R1 Risk 4R lens — security, auth, secrets, guards, and privilege boundaries.",
		"review-readability": "R2 Readability 4R lens — API clarity, naming, duplication, and maintainability.",
		"review-reliability": "R3 Reliability 4R lens — behavior-first tests, edge cases, determinism, and contracts.",
		"review-resilience":  "R4 Resilience 4R lens — error handling, retries, fallbacks, concurrency, and rollback.",
		"jd-judge-a":         "Judgment Day blind adversarial Judge A (pair with a different model family than Judge B).",
		"jd-judge-b":         "Judgment Day blind adversarial Judge B (independent second opinion).",
		"jd-fix-agent":       "Surgical Judgment Day fix agent restricted to authorized severe frozen IDs.",
	}

	for i, role := range profiles.ValidRoles {
		cfg := a.Profiles.Profiles[a.ActiveProfile][role]
		model := cfg.Model
		if model == "" {
			model = "(inherit)"
		}
		effort := cfg.Effort
		if effort == "" {
			effort = "default"
		}
		fb := "-"
		if len(cfg.Fallbacks) > 0 {
			fb = strings.Join(cfg.Fallbacks, " → ")
		}
		sel := a.Cursor[TabRoles] == i
		marker := "  "
		if sel {
			marker = ansiPink + ansiBold + "▸ " + ansiReset
		}
		line := fmt.Sprintf("%s%-20s  %-25s  %-8s  %s", marker, role, truncatePlain(model, 25), effort, truncatePlain(fb, max(8, w-62)))
		if sel {
			b.WriteString(boxSelectedLine(line, w))
		} else {
			b.WriteString(boxLine(line, w))
		}
	}
	b.WriteString(boxBottom(w))

	curRole := profiles.ValidRoles[a.Cursor[TabRoles]]
	b.WriteString(boxTop(ansiDim+"Role: "+curRole+ansiReset, w))
	for _, wrapped := range wrapText(roleDesc[curRole], w-6) {
		b.WriteString(boxLine(ansiDim+wrapped+ansiReset, w))
	}
	b.WriteString(boxBottom(w))
}

func (a *App) renderRDDTab(b *strings.Builder, w int) {
	b.WriteString(boxTop(ansiBold+"Live RDD & Repository Status"+ansiReset, w))
	if a.AssessErr != "" {
		b.WriteString(boxLine(ansiAmber+a.AssessErr+ansiReset, w))
	} else if a.Assessment != nil {
		tierColor := ansiGreen
		if a.Assessment.Tier == "high_risk" {
			tierColor = ansiAmber
		}
		b.WriteString(boxLine(fmt.Sprintf("Tier: %s%s%s   ·   review_due: %v (%s)   ·   Authored lines: %d",
			tierColor+ansiBold, a.Assessment.Tier, ansiReset,
			a.Assessment.ReviewDue, a.Assessment.ReviewDueReason, a.Assessment.AuthoredLines), w))
		if len(a.Assessment.MatchedRiskItems) > 0 {
			b.WriteString(boxLine(ansiAmber+"Matched high-risk items:"+ansiReset, w))
			for _, item := range a.Assessment.MatchedRiskItems {
				b.WriteString(boxLine("  • "+truncatePlain(item, w-10), w))
			}
		} else {
			b.WriteString(boxLine("Matched high-risk items: "+ansiGreen+"none"+ansiReset, w))
		}
		if len(a.Assessment.RecommendedLenses) > 0 {
			b.WriteString(boxLine("Recommended 4R lenses: "+ansiCyan+strings.Join(a.Assessment.RecommendedLenses, ", ")+ansiReset, w))
		}
	}
	b.WriteString(boxLine("", w))
	if a.CommitSlice != "" {
		for _, wrapped := range wrapText(a.CommitSlice, w-6) {
			b.WriteString(boxLine(wrapped, w))
		}
	} else {
		b.WriteString(boxLine("Commit slice: "+ansiDim+"(on default branch or no feature commits yet)"+ansiReset, w))
	}
	if len(a.ActiveTasks) > 0 {
		b.WriteString(boxLine("Active ODD docs: "+ansiCyan+strings.Join(a.ActiveTasks, ", ")+ansiReset, w))
	} else {
		b.WriteString(boxLine("Active ODD docs: "+ansiDim+"none"+ansiReset, w))
	}
	b.WriteString(boxBottom(w))
}

func (a *App) renderOverlay(b *strings.Builder, w int) {
	switch a.Overlay {
	case OverlayProfilePicker:
		b.WriteString(boxTop(ansiPink+ansiBold+"Select Active Profile"+ansiReset, w))
		for i, name := range a.ProfileNames {
			wf := a.Profiles.Workflow[name].OrchestratorMode
			if wf == "" {
				wf = profiles.ModeOrganic
			}
			mark := "  ○ "
			if name == a.ActiveProfile {
				mark = ansiGreen + "  ● " + ansiReset
			}
			line := fmt.Sprintf("%s%-24s  %s(%s)%s", mark, name, ansiDim, wf, ansiReset)
			if i == a.PickerCursor {
				b.WriteString(boxSelectedLine(ansiPink+"▸ "+ansiReset+strings.TrimPrefix(line, "  "), w))
			} else {
				b.WriteString(boxLine(line, w))
			}
		}
		b.WriteString(boxBottom(w))

	case OverlayNewProfile:
		b.WriteString(boxTop(ansiPink+ansiBold+"Create New Profile"+ansiReset, w))
		nameDisplay := a.NewProfileInput
		if nameDisplay == "" {
			nameDisplay = ansiDim + a.suggestProfileName() + " (press Enter to use default or type name)" + ansiReset
		} else {
			nameDisplay = ansiBold + nameDisplay + ansiPink + "▏" + ansiReset
		}
		b.WriteString(boxLine("Name:  "+nameDisplay, w))
		b.WriteString(boxLine("Mode:  "+pill("organic", a.NewProfileMode == profiles.ModeOrganic)+"  "+pill("full-delegation", a.NewProfileMode == profiles.ModeFullDelegation)+"   "+ansiDim+"(Tab / ←→ to switch)"+ansiReset, w))
		b.WriteString(boxLine("", w))
		b.WriteString(boxLine(ansiDim+"Clones current role models from profile '"+a.ActiveProfile+"'."+ansiReset, w))
		b.WriteString(boxBottom(w))

	case OverlayRenameProfile:
		b.WriteString(boxTop(ansiPink+ansiBold+"Rename Profile"+ansiReset, w))
		nameDisplay := a.RenameInput
		if nameDisplay == "" {
			nameDisplay = ansiDim + "(type a name)" + ansiReset
		} else {
			nameDisplay = ansiBold + nameDisplay + ansiPink + "▏" + ansiReset
		}
		b.WriteString(boxLine("New name:  "+nameDisplay, w))
		b.WriteString(boxLine(ansiDim+fmt.Sprintf("Renames '%s'; Active moves with it.", a.ActiveProfile)+ansiReset, w))
		b.WriteString(boxBottom(w))

	case OverlayConfirmDeleteProfile:
		b.WriteString(boxTop(ansiPink+ansiBold+"Delete Profile"+ansiReset, w))
		b.WriteString(boxLine(ansiAmber+fmt.Sprintf("Really delete profile %q?", a.DeleteTarget)+ansiReset, w))
		b.WriteString(boxLine(ansiDim+"This cannot be undone. Enter confirms, Esc cancels."+ansiReset, w))
		b.WriteString(boxBottom(w))

	case OverlayRoleEditor:
		cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
		model := cur.Model
		if model == "" {
			model = "(inherit default)"
		}
		var effortPills strings.Builder
		for _, ef := range effortOrder {
			lbl := ef
			if lbl == "" {
				lbl = "default"
			}
			effortPills.WriteString(pill(lbl, cur.Effort == ef) + " ")
		}

		b.WriteString(boxTop(ansiPink+ansiBold+"Configure Role: "+a.RoleEditorRole+ansiReset, w))
		// Row 0: Model
		modelRow := fmt.Sprintf("%-12s  %s%s%s  %s(Enter to search & pick)%s", "Model", ansiCyan+ansiBold, model, ansiReset, ansiDim, ansiReset)
		if a.RoleEditorCursor == 0 {
			b.WriteString(boxSelectedLine(ansiPink+"▸ "+ansiReset+modelRow, w))
		} else {
			b.WriteString(boxLine("  "+modelRow, w))
		}
		// Row 1: Effort
		effortRow := fmt.Sprintf("%-12s  %s", "Effort", effortPills.String())
		if a.RoleEditorCursor == 1 {
			b.WriteString(boxSelectedLine(ansiPink+"▸ "+ansiReset+effortRow, w))
		} else {
			b.WriteString(boxLine("  "+effortRow, w))
		}
		// Row 2: Fallbacks (all ordered entries; Enter appends via picker)
		fbHeaderRow := fmt.Sprintf("%-12s  %s(%d — Enter to add, [/] select, K/J reorder, x remove, X clear)%s", "Fallbacks", ansiDim, len(cur.Fallbacks), ansiReset)
		if a.RoleEditorCursor == 2 {
			b.WriteString(boxSelectedLine(ansiPink+"▸ "+ansiReset+fbHeaderRow, w))
		} else {
			b.WriteString(boxLine("  "+fbHeaderRow, w))
		}
		if len(cur.Fallbacks) == 0 {
			b.WriteString(boxLine("    "+ansiDim+"(none)"+ansiReset, w))
		} else {
			sel := a.FallbackCursor()
			for i, fb := range cur.Fallbacks {
				mark := "  ○ "
				if i == sel {
					mark = ansiPink + "▸ " + ansiReset
				}
				line := fmt.Sprintf("%s%d. %s%s%s", mark, i+1, ansiCyan, fb, ansiReset)
				if i == sel && a.RoleEditorCursor == 2 {
					b.WriteString(boxSelectedLine(line, w))
				} else {
					b.WriteString(boxLine("    "+line, w))
				}
			}
		}
		b.WriteString(boxBottom(w))

	case OverlayModelPicker:
		title := "Pick Model for " + a.RoleEditorRole
		if a.PickerForFallbck {
			title = "Pick Fallback Model for " + a.RoleEditorRole
		}
		b.WriteString(boxTop(ansiPink+ansiBold+title+ansiReset, w))
		searchText := a.PickerQuery
		if searchText == "" {
			searchText = ansiDim + "type to filter (e.g. opus, sonnet, neon, carbon)..." + ansiReset
		} else {
			searchText = ansiBold + searchText + ansiPink + "▏" + ansiReset
		}
		b.WriteString(boxLine("Search: "+searchText, w))
		b.WriteString(boxLine(ansiDim+strings.Repeat("─", w-6)+ansiReset, w))

		items := a.FilteredModels()
		if len(items) == 0 {
			b.WriteString(boxLine(ansiAmber+"No models match '"+a.PickerQuery+"' (Backspace to clear)"+ansiReset, w))
		} else {
			maxVisible := a.Height - 14
			if maxVisible < 6 {
				maxVisible = 6
			}
			if maxVisible > 12 {
				maxVisible = 12
			}
			start := 0
			if a.PickerCursor >= maxVisible {
				start = a.PickerCursor - maxVisible + 1
			}
			end := start + maxVisible
			if end > len(items) {
				end = len(items)
			}
			curCfg := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
			activeVal := curCfg.Model
			if a.PickerForFallbck {
				// Add-mode picker: nothing is pre-marked; Enter appends.
				activeVal = "\x00add-fallback"
			}
			for i := start; i < end; i++ {
				m := items[i]
				label := m
				if label == "" {
					if a.PickerForFallbck {
						label = "(none — clear all fallbacks)"
					} else {
						label = "(inherit default agy model)"
					}
				}
				mark := "  ○ "
				if m == activeVal {
					mark = ansiGreen + "  ● " + ansiReset
				}
				if i == a.PickerCursor {
					b.WriteString(boxSelectedLine(ansiPink+"▸ "+ansiReset+strings.TrimPrefix(mark, "  ")+label, w))
				} else {
					b.WriteString(boxLine(mark+label, w))
				}
			}
			if len(items) > maxVisible {
				b.WriteString(boxLine(ansiDim+fmt.Sprintf("  Showing %d-%d of %d models (↑/↓ to scroll)", start+1, end, len(items))+ansiReset, w))
			}
		}
		b.WriteString(boxBottom(w))
	}
}

func (a *App) renderFooter(b *strings.Builder, w int) {
	if a.StatusToast != "" {
		col := ansiGreen
		icon := "✓ "
		if a.ToastIsError {
			col = ansiRed
			icon = "✗ "
		}
		b.WriteString("  " + col + icon + a.StatusToast + ansiReset + "\r\n")
	}
	var hint string
	switch a.Overlay {
	case OverlayNone:
		if a.Tab == TabModes {
			hint = "↑/↓ Move   ·   Enter / ←→ Select   ·   c/d Duplicate   ·   r Rename   ·   x Delete   ·   Tab Switch tab   ·   Esc / q Quit"
		} else {
			hint = "↑/↓ Move   ·   Enter / ←→ Select   ·   Tab Switch tab   ·   Esc / q Quit"
		}
	case OverlayProfilePicker:
		hint = "↑/↓ Move   ·   Enter Select   ·   Esc Back"
	case OverlayRoleEditor:
		hint = "↑/↓ Move   ·   Enter Pick/add   ·   [/] or h/l Select fallback   ·   K/J Reorder fallback   ·   x Remove fallback   ·   X Clear fallbacks   ·   Esc Back"
	case OverlayRenameProfile:
		hint = "Type name   ·   Enter Rename   ·   Backspace Delete   ·   Esc Cancel"
	case OverlayConfirmDeleteProfile:
		hint = "Enter Confirm delete   ·   Esc Cancel"
	case OverlayModelPicker:
		hint = "Type to filter   ·   ↑/↓ Move   ·   Enter Apply   ·   Backspace Clear   ·   Esc Back"
	case OverlayNewProfile:
		hint = "Type name   ·   Tab Switch mode   ·   Enter Create   ·   Esc Cancel"
	}
	b.WriteString("  " + ansiDim + truncatePlain(hint, w) + ansiReset + "\r\n")
}

func wrapText(s string, maxWidth int) []string {
	if maxWidth < 20 {
		maxWidth = 20
	}
	words := strings.Fields(s)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	cur := words[0]
	for _, w := range words[1:] {
		if len([]rune(cur))+1+len([]rune(w)) <= maxWidth {
			cur += " " + w
		} else {
			lines = append(lines, cur)
			cur = w
		}
	}
	lines = append(lines, cur)
	return lines
}
