package sidebar

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/telemetry"
)

const (
	MinWidth     = 38
	MaxWidth     = 64
	DefaultWidth = 50
)

// ViewState controls width, viewport height, section folding, scroll offset, and active view/session selection.
type ViewState struct {
	Width           int
	Height          int
	Folded          [6]bool
	ScrollOffset    int
	Lang            string
	RepoRoot        string
	ViewMode        string
	ScopeID         string
	SessionID       string
	ActiveSessionID string
	Sessions        []telemetry.SessionSummary
}

// ClampWidth normalizes width into [MinWidth, MaxWidth], defaulting to DefaultWidth.
func ClampWidth(w int) int {
	if w <= 0 {
		return DefaultWidth
	}
	if w < MinWidth {
		return MinWidth
	}
	if w > MaxWidth {
		return MaxWidth
	}
	return w
}

// RenderHBar renders a sleek horizontal progress bar using `━` for filled cells and `─` for empty cells.
func RenderHBar(pct float64, width int, color bool, mode string) string {
	if width <= 0 {
		width = 10
	}
	pct = clampPct(pct)
	filled := int(math.Round(pct / 100.0 * float64(width)))
	if pct == 0 {
		filled = 0
	} else if pct < 100 && filled >= width {
		filled = width - 1
	} else if pct >= 100 {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}
	if filled > width {
		filled = width
	}
	empty := width - filled

	filledStr := strings.Repeat("━", filled)
	emptyStr := strings.Repeat("─", empty)
	if !color {
		return filledStr + emptyStr
	}

	fillColor := cliout.Cyan
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "quota":
		switch {
		case pct >= 50:
			fillColor = cliout.Green
		case pct >= 20:
			fillColor = cliout.Amber
		default:
			fillColor = cliout.Red
		}
	default: // "ctx"
		switch {
		case pct < 60:
			fillColor = cliout.Cyan
		case pct < 85:
			fillColor = cliout.Amber
		default:
			fillColor = cliout.Red
		}
	}

	var b strings.Builder
	if filled > 0 {
		b.WriteString(fillColor)
		b.WriteString(filledStr)
		b.WriteString(cliout.Reset)
	}
	if empty > 0 {
		b.WriteString(cliout.Dim)
		b.WriteString(emptyStr)
		b.WriteString(cliout.Reset)
	}
	return b.String()
}

// FormatTokens formats token counts compactly (e.g., 850, 5.4k, 420k, 1.2M).
func FormatTokens(n int64) string {
	if n <= 0 {
		return "0"
	}
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 100_000 {
		s := fmt.Sprintf("%.1fk", float64(n)/1000.0)
		return strings.ReplaceAll(s, ".0k", "k")
	}
	if n < 1_000_000 {
		return fmt.Sprintf("%.0fk", float64(n)/1000.0)
	}
	if n < 100_000_000 {
		s := fmt.Sprintf("%.1fM", float64(n)/1_000_000.0)
		return strings.ReplaceAll(s, ".0M", "M")
	}
	return fmt.Sprintf("%.0fM", float64(n)/1_000_000.0)
}

// FormatCostUSD formats an estimated USD cost compactly (e.g., ~$0.00, ~$0.004, ~$14.28).
func FormatCostUSD(usd float64) string {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd <= 0 {
		return "~$0.00"
	}
	if usd < 0.01 {
		return fmt.Sprintf("~$%.3f", usd)
	}
	return fmt.Sprintf("~$%.2f", usd)
}

// FormatElapsed formats a duration as MM:SS (or XhYYm when >= 1 hour).
func FormatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSec := int64(d.Seconds())
	if totalSec >= 3600 {
		h := totalSec / 3600
		m := (totalSec % 3600) / 60
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	m := totalSec / 60
	s := totalSec % 60
	return fmt.Sprintf("%02d:%02d", m, s)
}

// FormatResetCountdown formats an RFC3339 reset timestamp into a concise countdown (e.g. "reset 3h 48m").
func FormatResetCountdown(resetRFC3339 string, now time.Time) string {
	s := sanitizeSingleLine(strings.TrimSpace(resetRFC3339))
	if s == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return ""
		}
	}
	d := t.Sub(now)
	if d <= 0 {
		return ""
	}
	if d >= 24*time.Hour {
		days := int(d / (24 * time.Hour))
		hours := int((d % (24 * time.Hour)) / time.Hour)
		return fmt.Sprintf("reset %dd %dh", days, hours)
	}
	if d >= time.Hour {
		hours := int(d / time.Hour)
		mins := int((d % time.Hour) / time.Minute)
		return fmt.Sprintf("reset %dh %dm", hours, mins)
	}
	mins := int(d / time.Minute)
	if mins < 1 {
		mins = 1
	}
	return fmt.Sprintf("reset %dm", mins)
}

// ShortModelName compacts verbose model IDs for the narrow rail while preserving unknown names.
func ShortModelName(m string) string {
	clean := sanitizeSingleLine(strings.TrimSpace(m))
	if clean == "" {
		return ""
	}
	for _, prefix := range []string{"gemini-4-", "gemini-3-", "claude-", "openai-"} {
		if strings.HasPrefix(clean, prefix) {
			return strings.TrimPrefix(clean, prefix)
		}
	}
	return clean
}

// Render renders the complete narrow pastel-dark sidebar frame.
func Render(snap *Snapshot, state ViewState, color bool) string {
	frame, _ := RenderFrame(snap, state, color)
	return frame
}

// RenderFrame renders the sidebar frame and returns the maximum valid scroll offset.
func RenderFrame(snap *Snapshot, state ViewState, color bool) (string, int) {
	if snap == nil {
		snap = &Snapshot{CollectedAt: time.Now().UTC()}
	}
	now := snap.CollectedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	w := ClampWidth(state.Width)
	innerW := w - 4
	lang := effectiveLang(state.Lang)

	border := func(s string) string {
		return cliout.Style(s, cliout.Dim, color)
	}
	frameLine := func(content string) string {
		return border("│ ") + fitANSI(content, innerW) + border(" │") + "\n"
	}
	dividerLine := func() string {
		return border("├"+strings.Repeat("─", w-2)+"┤") + "\n"
	}

	mode := sanitizeSingleLine(snap.Mode)
	if mode == "" {
		mode = "organic"
	}
	rawStyle := sanitizeSingleLine(snap.ResponseStyle)
	styleLabel := ResponseStyleLabel(lang, rawStyle)
	styleColor := cliout.Dim
	if strings.EqualFold(strings.TrimSpace(rawStyle), profiles.StylePlain) {
		styleColor = cliout.Amber + cliout.Bold
	}

	maxTitleLen := w - 6
	if maxTitleLen < 4 {
		maxTitleLen = 4
	}
	buildTitle := func(m string) string {
		return cliout.Style("✿ Gentle ODD", cliout.Pink+cliout.Bold, color) +
			cliout.Style(" · ", cliout.Dim, color) +
			cliout.Style(m, cliout.Cyan, color) +
			cliout.Style(" · ", cliout.Dim, color) +
			cliout.Style(styleLabel, styleColor, color)
	}
	titleStyled := buildTitle(mode)
	if cliout.VisibleLen(titleStyled) > maxTitleLen {
		compactMode := mode
		if compactMode == profiles.ModeFullDelegation {
			compactMode = "full"
		}
		if cand := buildTitle(compactMode); cliout.VisibleLen(cand) <= maxTitleLen {
			titleStyled = cand
		} else {
			prefixLen := cliout.VisibleLen("✿ Gentle ODD · ")
			suffixLen := cliout.VisibleLen(" · " + styleLabel)
			modeBudget := maxTitleLen - prefixLen - suffixLen
			if modeBudget >= 4 {
				titleStyled = buildTitle(truncateANSI(mode, modeBudget))
			} else {
				titlePlain := "✿ Gentle ODD · " + mode + " · " + styleLabel
				titleStyled = cliout.Style(truncateANSI(titlePlain, maxTitleLen), cliout.Pink+cliout.Bold, color)
			}
		}
	}
	rightBorderLen := w - 5 - cliout.VisibleLen(titleStyled)
	if rightBorderLen < 1 {
		rightBorderLen = 1
	}
	topBorder := border("╭─ ") + titleStyled + border(" "+strings.Repeat("─", rightBorderLen)+"╮") + "\n"

	// Pinned Header (always 4 lines: repo, view, state, ctx).
	headerLines := renderHeaderLines(snap, innerW, lang, color)

	// Scrollable Body Sections in exact order:
	// 1. TASKS, 2. JOBS, 3. AGENTS, 4. CHANGES & REVIEW, 5. MODEL USAGE, 6. QUOTA.
	var body []string
	appendSection := func(sec []string) {
		if len(sec) == 0 {
			return
		}
		body = append(body, dividerLine())
		for _, ln := range sec {
			body = append(body, frameLine(ln))
		}
	}

	appendSection(renderTasksSection(snap, state.Folded[0], innerW, lang, color))
	appendSection(renderJobsSection(snap, now, state.Folded[1], innerW, lang, color))
	appendSection(renderAgentsSection(snap, now, state.Folded[2], innerW, lang, color))
	appendSection(renderChangesSection(snap, state.Folded[3], innerW, lang, color))
	appendSection(renderModelUsageSection(snap, state.Folded[4], innerW, lang, color))
	appendSection(renderQuotaSection(snap, now, state.Folded[5], innerW, lang, color))

	maxScroll := 0
	visibleBody := body
	scrolledInfo := ""

	if state.Height > 0 {
		// Chrome = 1 top border + len(headerLines) + 1 divider + 1 footer + 1 bottom border.
		budget := state.Height - (4 + len(headerLines))
		if budget < 1 {
			budget = 1
		}
		if len(body) > budget {
			maxScroll = len(body) - budget
			off := state.ScrollOffset
			if off < 0 {
				off = 0
			}
			if off > maxScroll {
				off = maxScroll
			}
			visibleBody = body[off : off+budget]
			scrolledInfo = fmt.Sprintf("↑↓ %d/%d", off+1, maxScroll+1)
		}
	}

	var b strings.Builder
	b.WriteString(topBorder)
	for _, hl := range headerLines {
		b.WriteString(frameLine(hl))
	}
	for _, bl := range visibleBody {
		b.WriteString(bl)
	}

	if scrolledInfo != "" {
		tag := " " + scrolledInfo + " "
		if cliout.VisibleLen(tag) < w-4 {
			left := 2
			right := w - 2 - left - cliout.VisibleLen(tag)
			b.WriteString(border("├"+strings.Repeat("─", left)) + cliout.Style(tag, cliout.Dim, color) + border(strings.Repeat("─", right)+"┤") + "\n")
		} else {
			b.WriteString(dividerLine())
		}
	} else {
		b.WriteString(dividerLine())
	}

	footerText := footerTextForLangStyle(innerW, lang, snap.ResponseStyle)
	b.WriteString(frameLine(cliout.Style(footerText, cliout.Dim, color)))
	b.WriteString(border("╰"+strings.Repeat("─", w-2)+"╯") + "\n")

	return b.String(), maxScroll
}

func renderHeaderLines(snap *Snapshot, innerW int, lang string, color bool) []string {
	c := copyForLang(lang)
	lbl := func(s string) string {
		return cliout.Style(fmt.Sprintf("%-8s", s), cliout.Rose, color)
	}

	// 1. repo
	repoName := sanitizeSingleLine(snap.Git.RepoName)
	if repoName == "" {
		repoName = "workspace"
	}
	var repoVal string
	if snap.Git.IsRepo {
		branch := sanitizeSingleLine(snap.Git.Branch)
		if branch == "" {
			branch = "HEAD"
		}
		dirtyPart := ""
		if snap.Git.DirtyCount > 0 {
			dirtyPart = cliout.Style(fmt.Sprintf(" (±%d)", snap.Git.DirtyCount), cliout.Amber, color)
		}
		repoVal = cliout.Style(repoName, cliout.Bold, color) +
			cliout.Style(" · ", cliout.Dim, color) +
			cliout.Style(branch, cliout.Cyan, color) +
			dirtyPart
	} else {
		repoVal = cliout.Style(repoName, cliout.Bold, color) + cliout.Style(c.noGitPar, cliout.Dim, color)
	}
	repoLine := lbl(c.lblRepo) + repoVal

	// 2. view
	viewLine := lbl(c.lblView) + renderHeaderViewValue(snap, lang, color)

	// 3. state
	stateName := "idle"
	activeModel := ""
	ctxPct := -1
	if snap.Live != nil {
		if st := strings.ToLower(strings.TrimSpace(snap.Live.Session.State)); st != "" {
			stateName = st
		}
		activeModel = ShortModelName(snap.Live.Session.ActiveModel)
		ctxPct = snap.Live.Session.ContextPct
	}
	var stateStr string
	switch stateName {
	case "working":
		stateStr = cliout.Style(c.working, cliout.Amber, color)
	case "blocked":
		stateStr = cliout.Style(c.blocked, cliout.Red, color)
	default:
		stateStr = cliout.Style(c.idle, cliout.Green, color)
	}
	if activeModel != "" {
		stateStr += cliout.Style(" · ", cliout.Dim, color) + cliout.Style(activeModel, cliout.Cyan, color)
	}
	stateLine := lbl(c.lblState) + stateStr

	// 4. ctx
	var ctxLine string
	if ctxPct >= 0 {
		pct := clampPct(float64(ctxPct))
		bar := RenderHBar(pct, 10, color, "ctx")
		pctCol := cliout.Cyan
		if pct >= 85 {
			pctCol = cliout.Red
		} else if pct >= 60 {
			pctCol = cliout.Amber
		}
		ctxLine = lbl(c.lblCtx) + bar + "  " + cliout.Style(fmt.Sprintf("%2.0f%%", pct), pctCol, color)
	} else {
		ctxLine = lbl(c.lblCtx) + cliout.Style(c.ctxNA, cliout.Dim, color)
	}

	_ = innerW
	return []string{repoLine, viewLine, stateLine, ctxLine}
}

func effectiveViewMode(snap *Snapshot) string {
	if snap != nil && strings.EqualFold(strings.TrimSpace(snap.ViewMode), ViewProject) {
		return ViewProject
	}
	return ViewSession
}

func shortSessionID(id string) string {
	clean := sanitizeSingleLine(strings.TrimSpace(id))
	if len(clean) > 8 {
		return clean[:8]
	}
	return clean
}

func renderHeaderViewValue(snap *Snapshot, lang string, color bool) string {
	c := copyForLang(lang)
	if effectiveViewMode(snap) == ViewProject {
		count := snap.SessionCount
		if count == 0 {
			count = len(snap.Sessions)
		}
		out := cliout.Style(c.viewProj, cliout.Cyan, color)
		if count > 0 {
			out += cliout.Style(" · "+formatCount(count, "chat", "chats"), cliout.Dim, color)
		}
		return out
	}

	sid := ""
	if snap != nil {
		sid = strings.TrimSpace(snap.SessionID)
		if sid == "" && snap.Live != nil {
			sid = strings.TrimSpace(snap.Live.Session.ConversationID)
		}
	}
	if sid != "" {
		short := shortSessionID(sid)
		pos := 0
		if snap != nil {
			for i, sess := range snap.Sessions {
				if sess.ConversationID == sid {
					pos = i + 1
					break
				}
			}
		}
		total := 0
		if snap != nil {
			total = snap.SessionCount
			if len(snap.Sessions) > total {
				total = len(snap.Sessions)
			}
		}
		suffix := ""
		if total > 1 {
			if pos > 0 {
				suffix = fmt.Sprintf(" (%d/%d)", pos, total)
			} else {
				suffix = fmt.Sprintf(" (%d)", total)
			}
		}
		out := cliout.Style(c.viewSess, cliout.Cyan, color) +
			cliout.Style(" · ", cliout.Dim, color) +
			cliout.Style(short, cliout.Bold, color)
		if suffix != "" {
			out += cliout.Style(suffix, cliout.Dim, color)
		}
		return out
	}

	waitColor := cliout.Dim
	if snap != nil && strings.TrimSpace(snap.ScopeID) != "" {
		waitColor = cliout.Amber
	}
	return cliout.Style(c.viewSess, cliout.Cyan, color) +
		cliout.Style(" · ", cliout.Dim, color) +
		cliout.Style(c.waiting, waitColor, color)
}

func sectionTitle(title string, color bool) string {
	return cliout.Style(title, cliout.Pink+cliout.Bold, color)
}

func renderTasksSection(snap *Snapshot, folded bool, innerW int, lang string, color bool) []string {
	c := copyForLang(lang)
	if snap.Tasks == nil || len(snap.Tasks.Items) == 0 {
		noneHeader := c.tasksTitle + " · " + c.tasksNone
		if folded {
			return []string{sectionTitle("▸ "+noneHeader, color)}
		}
		emptyText := c.tasksEmpty
		if effectiveViewMode(snap) == ViewSession && snap.Tasks == nil {
			emptyText = c.tasksEmptySession
		}
		return []string{
			sectionTitle(noneHeader, color),
			cliout.Style(emptyText, cliout.Dim, color),
		}
	}

	feat := sanitizeSingleLine(snap.Tasks.Feature)
	headerText := fmt.Sprintf("%s · %s (%d/%d)", c.tasksTitle, feat, snap.Tasks.Done, snap.Tasks.Total)
	if folded {
		return []string{sectionTitle("▸ "+headerText, color)}
	}

	lines := []string{sectionTitle(headerText, color)}
	for _, it := range snap.Tasks.Items {
		id := sanitizeSingleLine(it.ID)
		title := sanitizeSingleLine(it.Title)
		var glyph string
		var titleStyled string
		switch it.Status {
		case "done":
			glyph = cliout.Style("✓", cliout.Green, color)
			titleStyled = cliout.Style(title, cliout.Dim, color)
		case "in_progress":
			glyph = cliout.Style("◐", cliout.Amber, color)
			titleStyled = title
		case "failed":
			glyph = cliout.Style("✗", cliout.Red, color)
			titleStyled = cliout.Style(title, cliout.Red, color)
		case "skipped":
			glyph = cliout.Style("–", cliout.Dim, color)
			titleStyled = cliout.Style(title, cliout.Dim, color)
		default:
			glyph = cliout.Style("○", cliout.Dim, color)
			titleStyled = cliout.Style(title, cliout.Dim, color)
		}
		_ = innerW
		lines = append(lines, fmt.Sprintf("%s %s  %s", glyph, cliout.Style(id, cliout.Cyan, color), titleStyled))
	}
	return lines
}

func renderJobsSection(snap *Snapshot, now time.Time, folded bool, innerW int, lang string, color bool) []string {
	c := copyForLang(lang)
	var jobs []telemetry.JobEntry
	if snap.Live != nil {
		jobs = snap.Live.Jobs
	}
	if len(jobs) == 0 {
		idleHeader := c.jobsTitle + " · " + c.jobsIdle
		if folded {
			return []string{sectionTitle("▸ "+idleHeader, color)}
		}
		return []string{
			sectionTitle(idleHeader, color),
			cliout.Style(c.jobsEmpty, cliout.Dim, color),
		}
	}

	running := 0
	for _, j := range jobs {
		if j.Status == "running" || j.Status == "bg" {
			running++
		}
	}
	suffix := c.jobsRecent
	if running > 0 {
		suffix = formatJobsRunning(running, lang)
	}
	headerText := c.jobsTitle + " · " + suffix
	if folded {
		return []string{sectionTitle("▸ "+headerText, color)}
	}

	lines := []string{sectionTitle(headerText, color)}
	for _, j := range jobs {
		label := sanitizeSingleLine(j.Label)
		if label == "" {
			label = sanitizeSingleLine(j.Command)
		}
		if label == "" {
			label = c.jobDefaultLbl
		}
		glyph := jobStatusGlyph(j.Status, color)
		elapsed := elapsedSince(j.StartedAt, j.EndedAt, now)
		left := glyph + " " + label
		right := cliout.Style(FormatElapsed(elapsed), cliout.Dim, color)
		lines = append(lines, renderLeftRight(left, right, innerW))
	}
	return lines
}

func renderAgentsSection(snap *Snapshot, now time.Time, folded bool, innerW int, lang string, color bool) []string {
	c := copyForLang(lang)
	var agents []telemetry.AgentEntry
	if snap.Live != nil {
		agents = snap.Live.Agents
	}
	if len(agents) == 0 {
		idleHeader := c.agentsTitle + " · " + c.agentsIdle
		if folded {
			return []string{sectionTitle("▸ "+idleHeader, color)}
		}
		return []string{
			sectionTitle(idleHeader, color),
			cliout.Style(c.agentsEmpty, cliout.Dim, color),
		}
	}

	active := 0
	for _, a := range agents {
		if a.Status == "running" {
			active++
		}
	}
	suffix := c.agentsRecent
	if active > 0 {
		suffix = formatAgentsActive(active, lang)
	}
	headerText := c.agentsTitle + " · " + suffix
	if folded {
		return []string{sectionTitle("▸ "+headerText, color)}
	}

	lines := []string{sectionTitle(headerText, color)}
	for _, a := range agents {
		glyph := jobStatusGlyph(a.Status, color)
		role := shortRoleNameForLang(a.Role, lang)
		model := ShortModelName(a.Model)
		left := glyph + " " + cliout.Style(role, cliout.Rose, color)
		if model != "" {
			left += cliout.Style(" · ", cliout.Dim, color) + cliout.Style(model, cliout.Cyan, color)
		}
		elapsed := elapsedSince(a.StartedAt, a.EndedAt, now)
		right := cliout.Style(FormatElapsed(elapsed), cliout.Dim, color)
		lines = append(lines, renderLeftRight(left, right, innerW))
	}
	return lines
}

func renderChangesSection(snap *Snapshot, folded bool, innerW int, lang string, color bool) []string {
	c := copyForLang(lang)
	lbl := func(s string) string {
		return cliout.Style(fmt.Sprintf("%-8s", s), cliout.Rose, color)
	}
	rddSummary := formatRDDStatusTextForLang(snap, lang, color)
	g := snap.Git
	hasWTChanges := g.DirtyCount > 0 || g.AddedLines > 0 || g.DeletedLines > 0
	hasBranchDiff := !hasWTChanges && g.CommitsAhead > 0 && (g.BranchFiles > 0 || g.BranchAdded > 0 || g.BranchDeleted > 0)

	if folded {
		diffSummary := c.diffNoGit
		if g.IsRepo {
			switch {
			case hasWTChanges:
				diffSummary = formatCount(g.DirtyCount, c.fileSingular, c.filePlural)
			case hasBranchDiff:
				diffSummary = formatCount(g.BranchFiles, c.fileSingular, c.filePlural)
			default:
				diffSummary = c.diffClean
			}
		}
		plainStatus := plainRDDStatusForLang(snap.RDDStatus, lang)
		return []string{sectionTitle(fmt.Sprintf("▸ %s · %s · %s", c.changesTitle, diffSummary, plainStatus), color)}
	}

	// diff line
	var diffLine string
	switch {
	case !g.IsRepo:
		diffLine = lbl(c.lblDiff) + cliout.Style(c.diffNotGitRepo, cliout.Dim, color)
	case hasWTChanges:
		diffLine = lbl(c.lblDiff) + formatDiffStatsForLang(g.DirtyCount, g.AddedLines, g.DeletedLines, " (wt)", g.CommitsAhead, lang, color)
	case hasBranchDiff:
		diffLine = lbl(c.lblDiff) + formatDiffStatsForLang(g.BranchFiles, g.BranchAdded, g.BranchDeleted, "", g.CommitsAhead, lang, color)
	default:
		diffLine = lbl(c.lblDiff) + cliout.Style(c.diffClean, cliout.Green, color)
		if g.CommitsAhead > 0 {
			diffLine += cliout.Style(" · "+formatCount(g.CommitsAhead, c.commitSingular, c.commitPlural), cliout.Dim, color)
		}
	}

	// RDD line
	rddLine := lbl(c.lblRDD) + rddSummary

	// infra line
	backend := sanitizeSingleLine(snap.RDDBackend)
	if backend == "" {
		backend = "native"
	}
	backendVer := sanitizeSingleLine(snap.RDDBackendVersion)
	backendText := backend
	if backendVer != "" {
		backendText += " " + backendVer
	}
	engLabel, engColor := c.engramOff, cliout.Amber
	switch {
	case snap.EngramOK && snap.EngramMode == EngramModeMCP:
		engLabel, engColor = c.engramMCP, cliout.Green
	case snap.EngramOK:
		engLabel, engColor = c.engramOK, cliout.Green
	}
	engText := cliout.Style(engLabel, engColor, color)
	infraLine := lbl(c.lblInfra) + backendText + cliout.Style(" · ", cliout.Dim, color) + engText

	_ = innerW
	return []string{
		sectionTitle(c.changesTitle, color),
		diffLine,
		rddLine,
		infraLine,
	}
}

func formatCount(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func formatDiffStats(files, added, deleted int, suffix string, commitsAhead int, color bool) string {
	return formatDiffStatsForLang(files, added, deleted, suffix, commitsAhead, LangEN, color)
}

func formatDiffStatsForLang(files, added, deleted int, suffix string, commitsAhead int, lang string, color bool) string {
	c := copyForLang(lang)
	out := formatCount(files, c.fileSingular, c.filePlural) + " · " +
		cliout.Style(fmt.Sprintf("+%d", added), cliout.Green, color) + " " +
		cliout.Style(fmt.Sprintf("-%d", deleted), cliout.Red, color)
	if suffix != "" {
		out += cliout.Style(suffix, cliout.Dim, color)
	}
	if commitsAhead > 0 {
		out += cliout.Style(" · "+formatCount(commitsAhead, c.commitSingular, c.commitPlural), cliout.Dim, color)
	}
	return out
}

func formatRDDStatusText(snap *Snapshot, color bool) string {
	status := strings.ToLower(strings.TrimSpace(sanitizeSingleLine(snap.RDDStatus)))
	lineage := sanitizeSingleLine(snap.RDDLineage)
	tier := sanitizeSingleLine(snap.RDDTier)

	switch status {
	case "acknowledged":
		if lineage != "" {
			return cliout.Style("✓ acknowledged", cliout.Green, color) + cliout.Style(" ("+lineage+")", cliout.Dim, color)
		}
		return cliout.Style("✓ acknowledged", cliout.Green, color)
	case "approved":
		if lineage != "" {
			return cliout.Style("✓ approved", cliout.Green, color) + cliout.Style(" ("+lineage+")", cliout.Dim, color)
		}
		return cliout.Style("✓ approved", cliout.Green, color)
	case "frozen":
		if lineage != "" {
			return cliout.Style("◐ frozen", cliout.Amber, color) + cliout.Style(" ("+lineage+")", cliout.Dim, color)
		}
		return cliout.Style("◐ frozen", cliout.Amber, color)
	case "correction_required", "escalated":
		if lineage != "" {
			return cliout.Style("✗ "+status, cliout.Red, color) + cliout.Style(" ("+lineage+")", cliout.Dim, color)
		}
		return cliout.Style("✗ "+status, cliout.Red, color)
	case "review_due":
		detail := tier
		if detail == "" {
			detail = "high_risk"
		}
		return cliout.Style("⚠ review due", cliout.Amber, color) + cliout.Style(" ("+detail+")", cliout.Dim, color)
	case "stale":
		if lineage != "" {
			return cliout.Style("⚠ stale", cliout.Amber, color) + cliout.Style(" ("+lineage+")", cliout.Dim, color)
		}
		return cliout.Style("⚠ stale", cliout.Amber, color)
	case "off":
		return cliout.Style("○ off", cliout.Dim, color)
	case "no git":
		return cliout.Style("○ no git", cliout.Dim, color)
	case "up to date", "already_reviewed", "":
		return cliout.Style("✓ up to date", cliout.Green, color)
	default:
		return cliout.Style("○ "+status, cliout.Dim, color)
	}
}

func renderModelUsageSection(snap *Snapshot, folded bool, innerW int, lang string, color bool) []string {
	c := copyForLang(lang)
	type keyedModel struct {
		key   string
		entry telemetry.ModelUsageEntry
	}
	var models []keyedModel
	totalRuns := 0
	var totalIn, totalCache int64

	if snap.Live != nil {
		for key, entry := range snap.Live.Models {
			models = append(models, keyedModel{key: key, entry: entry})
			totalRuns += entry.Runs
			totalIn += entry.Usage.InputTokens
			totalCache += entry.Usage.CacheReadTokens
		}
	}

	if len(models) == 0 || totalRuns == 0 {
		emptyHeader := c.modelUsageTitle + " · " + c.noRunsYet
		if folded {
			return []string{sectionTitle("▸ "+emptyHeader, color)}
		}
		return []string{
			sectionTitle(emptyHeader, color),
			cliout.Style(c.noRunsRecorded, cliout.Dim, color),
		}
	}

	sort.Slice(models, func(i, j int) bool {
		if models[i].entry.Runs != models[j].entry.Runs {
			return models[i].entry.Runs > models[j].entry.Runs
		}
		if models[i].entry.Usage.TotalTokens != models[j].entry.Usage.TotalTokens {
			return models[i].entry.Usage.TotalTokens > models[j].entry.Usage.TotalTokens
		}
		return models[i].entry.Model < models[j].entry.Model
	})

	globalHit, hasGlobalHit := telemetry.CacheHitPct(telemetry.TokenUsage{
		InputTokens:     totalIn,
		CacheReadTokens: totalCache,
	})

	hasSnapCosts := snap.TotalCostUSD != nil && snap.ModelCostUSD != nil
	var totalCost float64
	pricedCount := 0
	unpricedCount := 0
	if hasSnapCosts {
		totalCost = *snap.TotalCostUSD
		for _, km := range models {
			mapKey := strings.TrimSpace(km.key)
			if mapKey == "" {
				mapKey = strings.TrimSpace(km.entry.Model)
			}
			if _, ok := snap.ModelCostUSD[mapKey]; ok {
				pricedCount++
			} else if modelHasTokens(km.entry.Usage) {
				unpricedCount++
			}
		}
	} else {
		var allUnpriced int
		totalCost, pricedCount, allUnpriced = telemetry.TotalEstimatedCostUSD(snap.Live.Models)
		if allUnpriced > 0 {
			for _, km := range models {
				if _, ok := telemetry.EstimateCostUSD(km.entry.Model, km.entry.Usage); !ok && modelHasTokens(km.entry.Usage) {
					unpricedCount++
				}
			}
		}
	}

	runsLabel := formatModelUsageRuns(totalRuns, lang)
	var header string
	switch {
	case pricedCount > 0 && hasGlobalHit:
		header = fmt.Sprintf("%s · %s · %s · %s", c.modelUsageTitle, runsLabel, FormatCostUSD(totalCost), formatModelUsageCacheHit(globalHit, true, lang))
	case pricedCount > 0:
		header = fmt.Sprintf("%s · %s · %s", c.modelUsageTitle, runsLabel, FormatCostUSD(totalCost))
	case hasGlobalHit:
		header = fmt.Sprintf("%s · %s · %s", c.modelUsageTitle, runsLabel, formatModelUsageCacheHit(globalHit, false, lang))
	default:
		header = fmt.Sprintf("%s · %s", c.modelUsageTitle, runsLabel)
	}
	if pricedCount > 0 && unpricedCount > 0 {
		header += formatModelUsageUnpriced(unpricedCount, lang)
	}
	if folded {
		return []string{sectionTitle("▸ "+header, color)}
	}

	lines := []string{sectionTitle(header, color)}
	for i, km := range models {
		if i > 0 {
			lines = append(lines, "")
		}
		m := km.entry
		name := ShortModelName(m.Model)
		if name == "" {
			name = c.unknownModel
		}
		line1 := cliout.Style(name, cliout.Cyan, color) + cliout.Style(fmt.Sprintf(" (%d×)", m.Runs), cliout.Dim, color)
		var cost float64
		var hasCost bool
		if hasSnapCosts {
			mapKey := strings.TrimSpace(km.key)
			if mapKey == "" {
				mapKey = strings.TrimSpace(m.Model)
			}
			cost, hasCost = snap.ModelCostUSD[mapKey]
		} else {
			cost, hasCost = telemetry.EstimateCostUSD(m.Model, m.Usage)
		}
		if hasCost {
			line1 += cliout.Style(" · "+FormatCostUSD(cost), cliout.Amber, color)
		} else if modelHasTokens(m.Usage) {
			line1 += cliout.Style(" · "+c.unpricedItem, cliout.Dim, color)
		}
		lines = append(lines, line1)

		inTok := FormatTokens(m.Usage.InputTokens)
		outTok := FormatTokens(m.Usage.OutputTokens)
		breakdown := fmt.Sprintf("  %s %s · %s %s", c.tokIn, inTok, c.tokOut, outTok)
		if hit, ok := telemetry.CacheHitPct(m.Usage); ok {
			cacheTok := FormatTokens(m.Usage.CacheReadTokens)
			breakdown += fmt.Sprintf(" · %s %s (%.0f%%)", c.tokCache, cacheTok, hit)
		}
		lines = append(lines, cliout.Style(breakdown, cliout.Dim, color))
	}
	_ = innerW
	return lines
}

func modelHasTokens(u telemetry.TokenUsage) bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadTokens > 0 || u.TotalTokens > 0
}

func renderQuotaSection(snap *Snapshot, now time.Time, folded bool, innerW int, lang string, color bool) []string {
	c := copyForLang(lang)
	if snap.Quota == nil || len(snap.Quota.Groups) == 0 {
		unavailHeader := c.quotaTitle + " · " + c.quotaUnavailable
		if folded {
			return []string{sectionTitle("▸ "+unavailHeader, color)}
		}
		return []string{
			sectionTitle(unavailHeader, color),
			cliout.Style(c.quotaOfflineHint, cliout.Dim, color),
		}
	}

	if folded {
		parts := make([]string, 0, len(snap.Quota.Groups))
		for _, g := range snap.Quota.Groups {
			gName := compactQuotaFoldGroupNameForLang(g.Name, lang)
			pcts := make([]string, 0, len(g.Buckets))
			for _, b := range g.Buckets {
				if b.Disabled {
					pcts = append(pcts, c.quotaOffShort)
				} else {
					pcts = append(pcts, fmt.Sprintf("%d%%", quotaDisplayPct(b.RemainingFraction)))
				}
			}
			if len(pcts) > 0 {
				parts = append(parts, gName+" "+strings.Join(pcts, "/"))
			}
		}
		summary := c.quotaTitle
		if len(parts) > 0 {
			summary += " · " + strings.Join(parts, " · ")
		}
		return []string{sectionTitle("▸ "+summary, color)}
	}

	ageStr := formatAgeForLang(snap.Quota.FetchedAt, now, lang)
	lines := []string{sectionTitle(fmt.Sprintf("%s · %s (%s)", c.quotaTitle, c.quotaUsageLabel, ageStr), color)}

	winFmt := "  %-6s  %s  %s"
	if effectiveLang(lang) == LangES {
		winFmt = "  %-7s  %s  %s"
	}

	for _, g := range snap.Quota.Groups {
		lines = append(lines, "")
		lines = append(lines, cliout.Style(compactQuotaGroupNameForLang(g.Name, lang), cliout.Rose+cliout.Bold, color))
		for _, b := range g.Buckets {
			win := sanitizeSingleLine(strings.TrimSpace(b.Window))
			if win == "" {
				win = sanitizeSingleLine(strings.TrimSpace(b.Name))
			}
			if win == "" {
				win = c.quotaFallbackWin
			}
			win = formatQuotaWindowForLang(win, lang)
			resetStr := formatResetCountdownForLang(b.ResetTime, now, lang)
			if b.Disabled {
				emptyBar := cliout.Style(strings.Repeat("─", 10), cliout.Dim, color)
				lbl := cliout.Style(c.quotaDisabled, cliout.Dim, color)
				row := fmt.Sprintf(winFmt, win, emptyBar, lbl)
				if resetStr != "" {
					row += "   " + cliout.Style(resetStr, cliout.Dim, color)
				}
				lines = append(lines, row)
				continue
			}
			pct := quotaDisplayPct(b.RemainingFraction)
			bar := RenderHBar(float64(pct), 10, color, "quota")
			pctCol := cliout.Green
			if pct < 20 {
				pctCol = cliout.Red
			} else if pct < 50 {
				pctCol = cliout.Amber
			}
			pctStr := cliout.Style(fmt.Sprintf("%3d%%", pct), pctCol, color)

			row := fmt.Sprintf(winFmt, win, bar, pctStr)
			if resetStr != "" {
				row += "   " + cliout.Style(resetStr, cliout.Dim, color)
			}
			lines = append(lines, row)
		}
	}
	_ = innerW
	return lines
}

func compactQuotaGroupNameForLang(name, lang string) string {
	clean := sanitizeSingleLine(strings.TrimSpace(name))
	low := strings.ToLower(clean)
	switch {
	case strings.Contains(low, "gemini"):
		return "Gemini"
	case strings.Contains(low, "claude") && strings.Contains(low, "gpt"):
		return "Claude / GPT"
	case strings.Contains(low, "claude"):
		return "Claude"
	case clean == "":
		return copyForLang(lang).quotaFallbackGrp
	default:
		return clean
	}
}

func compactQuotaFoldGroupNameForLang(name, lang string) string {
	clean := sanitizeSingleLine(strings.TrimSpace(name))
	low := strings.ToLower(clean)
	switch {
	case strings.Contains(low, "gemini"):
		return "Gemini"
	case strings.Contains(low, "claude"):
		return "Claude"
	case clean == "":
		return copyForLang(lang).quotaFallbackGrp
	default:
		return clean
	}
}

func formatAge(fetchedAt, now time.Time) string {
	if fetchedAt.IsZero() {
		return "cached"
	}
	d := now.Sub(fetchedAt)
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh ago", int(d.Hours()))
}

func jobStatusGlyph(status string, color bool) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running", "bg":
		return cliout.Style("◐", cliout.Amber, color)
	case "done":
		return cliout.Style("✓", cliout.Green, color)
	case "failed", "error":
		return cliout.Style("✗", cliout.Red, color)
	default:
		return cliout.Style("○", cliout.Dim, color)
	}
}

func shortRoleName(role string) string {
	clean := sanitizeSingleLine(strings.TrimSpace(role))
	switch clean {
	case "gentle-ai-worker":
		return "worker"
	case "gentle-ai-verify":
		return "verify"
	case "gentle-ai-explore":
		return "explore"
	case "review-risk":
		return "risk"
	case "review-reliability":
		return "reliab."
	case "review-readability":
		return "readab."
	case "review-resilience":
		return "resil."
	case "jd-judge-a":
		return "judge-a"
	case "jd-judge-b":
		return "judge-b"
	case "jd-fix-agent":
		return "jd-fix"
	case "":
		return "agent"
	default:
		return clean
	}
}

func elapsedSince(start time.Time, end *time.Time, now time.Time) time.Duration {
	if start.IsZero() {
		return 0
	}
	ref := now
	if end != nil && !end.IsZero() {
		ref = *end
	}
	d := ref.Sub(start)
	if d < 0 {
		return 0
	}
	return d
}

// quotaDisplayPct returns the floored integer quota percentage [0, 100] matching `agy usage` truncation.
func quotaDisplayPct(remainingFraction float64) int {
	return int(math.Floor(clampPct(remainingFraction * 100.0)))
}

func clampPct(pct float64) float64 {
	if math.IsNaN(pct) || math.IsInf(pct, 0) {
		return 0
	}
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func sanitizeSingleLine(s string) string {
	return strings.ReplaceAll(cliout.SanitizeText(s), "\n", " ")
}

func renderLeftRight(left, right string, innerW int) string {
	rLen := cliout.VisibleLen(right)
	if rLen >= innerW {
		return fitANSI(right, innerW)
	}
	maxLeft := innerW - rLen - 1
	if cliout.VisibleLen(left) > maxLeft {
		left = truncateANSI(left, maxLeft)
	}
	gap := innerW - cliout.VisibleLen(left) - rLen
	if gap < 1 {
		gap = 1
	}
	return fitANSI(left+strings.Repeat(" ", gap)+right, innerW)
}

func fitANSI(s string, width int) string {
	if width <= 0 {
		return ""
	}
	v := cliout.VisibleLen(s)
	if v == width {
		return s
	}
	if v < width {
		return s + strings.Repeat(" ", width-v)
	}
	trunc := truncateANSI(s, width)
	if tv := cliout.VisibleLen(trunc); tv < width {
		trunc += strings.Repeat(" ", width-tv)
	}
	return trunc
}

func truncateANSI(s string, maxVisible int) string {
	if maxVisible <= 0 {
		return ""
	}
	if cliout.VisibleLen(s) <= maxVisible {
		return s
	}
	if maxVisible == 1 {
		return "…"
	}

	limit := maxVisible - 1
	var b strings.Builder
	visible := 0
	hasSGR := false

	for i := 0; i < len(s); {
		if seqLen := csiSeqLen(s[i:]); seqLen > 0 {
			seq := s[i : i+seqLen]
			b.WriteString(seq)
			if seq == cliout.Reset || seq == "\x1b[m" {
				hasSGR = false
			} else {
				hasSGR = true
			}
			i += seqLen
			continue
		}
		if visible >= limit {
			break
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		visible++
		i += size
	}

	if hasSGR {
		b.WriteString(cliout.Reset)
	}
	b.WriteRune('…')
	return b.String()
}

func csiSeqLen(s string) int {
	if len(s) < 2 || s[0] != 0x1b || s[1] != '[' {
		return 0
	}
	for i := 2; i < len(s); i++ {
		b := s[i]
		if b >= 0x40 && b <= 0x7e {
			return i + 1
		}
		if b < 0x20 || b > 0x3f {
			return 2
		}
	}
	return len(s)
}
