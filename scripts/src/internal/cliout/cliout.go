package cliout

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

// Pastel-dark ANSI palette matching scripts/src/internal/tui/render.go.
const (
	Reset = "\x1b[0m"
	Bold  = "\x1b[1m"
	Dim   = "\x1b[2m"
	Pink  = "\x1b[38;2;240;149;200m" // #F095C8 — box title, → Delegating prefix
	Rose  = "\x1b[38;2;215;160;184m" // #D7A0B8 — row labels / roles
	Cyan  = "\x1b[38;2;125;211;252m" // #7DD3FC — branches, models, paths, IDs
	Green = "\x1b[38;2;134;239;172m" // #86EFAC — ok, PASS, acknowledged, approved, already_reviewed, on
	Amber = "\x1b[38;2;253;224;71m"  // #FDE047 — review_due, frozen, partial, WARNING, high_risk, off
	Red   = "\x1b[38;2;252;165;165m" // #FCA5A5 — FAIL, BLOCKER, CRITICAL, escalated, correction_required, errors
)

const (
	minBoxWidth = 58
	maxBoxWidth = 96
)

// Row represents one label/value entry inside a Design-B box section.
type Row struct {
	Label string
	Value string
}

// IsTerminal reports whether f refers to an interactive character device.
func IsTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// ColorEnabled reports whether ANSI colors should be emitted for f.
func ColorEnabled(f *os.File) bool {
	override := strings.ToLower(strings.TrimSpace(os.Getenv("GENTLE_ODD_COLOR")))
	if override == "never" || os.Getenv("NO_COLOR") != "" {
		return false
	}
	if override == "always" {
		return true
	}
	return os.Getenv("TERM") != "dumb" && IsTerminal(f)
}

// RegisterOutputFlags registers --json (default true for backward-compatible flag
// presence) and --pretty on fs, returning the --pretty bool pointer.
func RegisterOutputFlags(fs *flag.FlagSet) *bool {
	_ = fs.Bool("json", true, "json output")
	return fs.Bool("pretty", false, "pretty TUI-boxed output")
}

func inspectOutputFlags(fs *flag.FlagSet, prettyFlag bool) (jsonVisited, jsonVal, prettyVisited, prettyVal bool) {
	prettyVal = prettyFlag
	if fs == nil {
		return
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "json":
			jsonVisited = true
			jsonVal = strings.EqualFold(strings.TrimSpace(f.Value.String()), "true")
		case "pretty":
			prettyVisited = true
			prettyVal = strings.EqualFold(strings.TrimSpace(f.Value.String()), "true")
		}
	})
	return
}

// WantPretty resolves whether to emit human-friendly boxed output on os.Stdout.
func WantPretty(fs *flag.FlagSet, prettyFlag bool) bool {
	return WantPrettyWith(fs, prettyFlag, os.Stdout)
}

// WantPrettyWith resolves whether to emit human-friendly boxed output on out.
func WantPrettyWith(fs *flag.FlagSet, prettyFlag bool, out *os.File) bool {
	jsonVisited, jsonVal, prettyVisited, prettyVal := inspectOutputFlags(fs, prettyFlag)
	if jsonVisited {
		return !jsonVal
	}
	if prettyVisited {
		return prettyVal
	}
	if prettyFlag {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GENTLE_ODD_OUTPUT"))) {
	case "json":
		return false
	case "pretty":
		return true
	}
	return IsTerminal(out)
}

// ResolveMode resolves output mode for os.Stdout, rejecting conflicting --json and --pretty.
func ResolveMode(fs *flag.FlagSet, prettyFlag bool) (bool, error) {
	return ResolveModeWith(fs, prettyFlag, os.Stdout)
}

// ResolveModeWith resolves output mode for out, rejecting conflicting --json and --pretty.
func ResolveModeWith(fs *flag.FlagSet, prettyFlag bool, out *os.File) (bool, error) {
	jsonVisited, jsonVal, prettyVisited, prettyVal := inspectOutputFlags(fs, prettyFlag)
	if jsonVisited && prettyVisited && jsonVal == prettyVal {
		return false, fmt.Errorf("cannot combine --json and --pretty")
	}
	if jsonVisited && jsonVal && prettyFlag {
		return false, fmt.Errorf("cannot combine --json and --pretty")
	}
	return WantPrettyWith(fs, prettyFlag, out), nil
}

// Style wraps sanitized text in ansi + Reset when color is true and ansi is non-empty.
func Style(text, ansi string, color bool) string {
	text = SanitizeText(text)
	if !color || ansi == "" || text == "" {
		return text
	}
	return ansi + text + Reset
}

// StatusBadge colors known status tokens according to the Gentle ODD palette.
func StatusBadge(status string, color bool) string {
	status = sanitizeSingleLine(status)
	if !color || status == "" {
		return status
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pass", "acknowledged", "approved", "already_reviewed", "on", "ok", "clean", "available":
		return Green + status + Reset
	case "review_due", "frozen", "partial", "high_risk", "warning", "off", "under_budget", "medium":
		return Amber + status + Reset
	case "blocker", "critical", "fail", "correction_required", "escalated", "abandoned", "error", "failed", "blocked":
		return Red + status + Reset
	default:
		return status
	}
}

// FormatDelegationHeader returns a single-line delegation banner:
// → Delegating · <role> · <model> · <effort>
func FormatDelegationHeader(role, model, effort string, color bool) string {
	role = sanitizeSingleLine(role)
	model = sanitizeSingleLine(model)
	effort = sanitizeSingleLine(effort)
	parts := make([]string, 0, 4)
	if color {
		parts = append(parts, Pink+"→ Delegating"+Reset)
		if role != "" {
			parts = append(parts, Rose+role+Reset)
		}
		if model != "" {
			parts = append(parts, Cyan+model+Reset)
		}
		if effort != "" {
			parts = append(parts, Dim+effort+Reset)
		}
		return strings.Join(parts, Dim+" · "+Reset)
	}
	parts = append(parts, "→ Delegating")
	if role != "" {
		parts = append(parts, role)
	}
	if model != "" {
		parts = append(parts, model)
	}
	if effort != "" {
		parts = append(parts, effort)
	}
	return strings.Join(parts, " · ")
}

// StripANSI removes CSI ANSI escape sequences from s.
func StripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if seqLen := csiSeqLen(s[i:]); seqLen > 0 {
			i += seqLen
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// VisibleLen measures printable rune width excluding CSI ANSI escape sequences.
func VisibleLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if seqLen := csiSeqLen(s[i:]); seqLen > 0 {
			i += seqLen
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		n++
		i += size
	}
	return n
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

func isSGRSeq(seq string) bool {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	for i := 2; i < len(seq)-1; i++ {
		if seq[i] < 0x30 || seq[i] > 0x3f {
			return false
		}
	}
	return true
}

func oscOrStringSeqLen(s string) int {
	if len(s) < 2 || s[0] != 0x1b {
		return 0
	}
	switch s[1] {
	case ']', 'P', '_', '^', 'X':
		for j := 2; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			if s[j] == 0xc2 && j+1 < len(s) && s[j+1] == 0x9c {
				return j + 2
			}
		}
		return len(s)
	default:
		return 0
	}
}

func isDisallowedControlRune(r rune) bool {
	if r == '\n' {
		return false
	}
	if r >= 0x00 && r <= 0x1f {
		return true
	}
	if r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return true
	}
	if r == 0x200e || r == 0x200f {
		return true
	}
	if r >= 0x202a && r <= 0x202e {
		return true
	}
	if r >= 0x2066 && r <= 0x2069 {
		return true
	}
	return false
}

func sanitizeTerminal(s string, keepSGR bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if seqLen := csiSeqLen(s[i:]); seqLen > 0 {
				if keepSGR && isSGRSeq(s[i:i+seqLen]) {
					b.WriteString(s[i : i+seqLen])
				}
				i += seqLen
				continue
			}
			if seqLen := oscOrStringSeqLen(s[i:]); seqLen > 0 {
				i += seqLen
				continue
			}
			i++
			continue
		}
		if s[i] == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			b.WriteByte('\n')
			continue
		}
		if s[i] == '\t' {
			b.WriteByte(' ')
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i += size
			continue
		}
		if isDisallowedControlRune(r) {
			i += size
			continue
		}
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

// SanitizeText strips all ANSI/VT escape sequences (CSI, OSC, DCS/APC/PM/SOS,
// lone ESC), normalizes CR/CRLF to LF and tabs to spaces, and removes C0/C1
// control characters and Unicode BiDi override controls.
func SanitizeText(s string) string {
	return sanitizeTerminal(s, false)
}

func sanitizeSingleLine(s string) string {
	return strings.ReplaceAll(SanitizeText(s), "\n", " ")
}

func sanitizeBoxPreserveSGR(s string) string {
	return sanitizeTerminal(s, true)
}

type ansiAtom struct {
	ch          rune
	leadingANSI string
}

func parseANSIAtoms(s string) ([]ansiAtom, string) {
	atoms := make([]ansiAtom, 0, len(s))
	var pending strings.Builder
	for i := 0; i < len(s); {
		if seqLen := csiSeqLen(s[i:]); seqLen > 0 {
			pending.WriteString(s[i : i+seqLen])
			i += seqLen
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		atoms = append(atoms, ansiAtom{ch: r, leadingANSI: pending.String()})
		pending.Reset()
		i += size
	}
	return atoms, pending.String()
}

func applySGR(active, seqs string) string {
	if seqs == "" {
		return active
	}
	for i := 0; i < len(seqs); {
		seqLen := csiSeqLen(seqs[i:])
		if seqLen == 0 {
			i++
			continue
		}
		seq := seqs[i : i+seqLen]
		if seq == Reset || seq == "\x1b[m" {
			active = ""
		} else {
			active += seq
		}
		i += seqLen
	}
	return active
}

func wrapANSIParagraph(line string, maxW int) []string {
	line = strings.ReplaceAll(line, "\t", "  ")
	if maxW <= 0 || VisibleLen(line) <= maxW {
		return []string{line}
	}
	atoms, trailingANSI := parseANSIAtoms(line)
	if len(atoms) == 0 {
		return []string{line}
	}

	var out []string
	start := 0
	activeAtStart := ""

	for start < len(atoms) {
		if len(atoms)-start <= maxW {
			out = append(out, emitAtomSlice(atoms[start:], activeAtStart, trailingANSI))
			break
		}
		// Find last space within [start, start+maxW].
		breakIdx := -1
		for k := start + maxW; k > start; k-- {
			if k < len(atoms) && atoms[k].ch == ' ' {
				breakIdx = k
				break
			}
		}
		if breakIdx > start {
			chunk := atoms[start:breakIdx]
			emitted, nextActive := emitAtomChunk(chunk, activeAtStart)
			out = append(out, emitted)
			// Advance past the breaking space and update active SGR across it.
			nextActive = applySGR(nextActive, atoms[breakIdx].leadingANSI)
			start = breakIdx + 1
			for start < len(atoms) && atoms[start].ch == ' ' {
				nextActive = applySGR(nextActive, atoms[start].leadingANSI)
				start++
			}
			activeAtStart = nextActive
			if start >= len(atoms) && trailingANSI != "" && len(out) > 0 {
				// Nothing left after trailing spaces.
				break
			}
		} else {
			end := start + maxW
			chunk := atoms[start:end]
			emitted, nextActive := emitAtomChunk(chunk, activeAtStart)
			out = append(out, emitted)
			start = end
			activeAtStart = nextActive
		}
	}

	if len(out) == 0 {
		return []string{""}
	}
	return out
}

func emitAtomChunk(chunk []ansiAtom, activeAtStart string) (string, string) {
	var b strings.Builder
	active := activeAtStart
	if activeAtStart != "" && (len(chunk) == 0 || chunk[0].leadingANSI == "") {
		b.WriteString(activeAtStart)
	}
	for idx, a := range chunk {
		if idx == 0 && activeAtStart != "" && a.leadingANSI != "" {
			b.WriteString(activeAtStart)
		}
		if a.leadingANSI != "" {
			b.WriteString(a.leadingANSI)
			active = applySGR(active, a.leadingANSI)
		}
		b.WriteRune(a.ch)
	}
	if active != "" {
		b.WriteString(Reset)
	}
	return b.String(), active
}

func emitAtomSlice(chunk []ansiAtom, activeAtStart, trailingANSI string) string {
	var b strings.Builder
	active := activeAtStart
	if activeAtStart != "" {
		b.WriteString(activeAtStart)
	}
	for _, a := range chunk {
		if a.leadingANSI != "" {
			b.WriteString(a.leadingANSI)
			active = applySGR(active, a.leadingANSI)
		}
		b.WriteRune(a.ch)
	}
	if trailingANSI != "" {
		b.WriteString(trailingANSI)
		active = applySGR(active, trailingANSI)
	}
	if active != "" {
		b.WriteString(Reset)
	}
	return b.String()
}

func splitAndWrapValue(val string, maxW int) []string {
	normalized := strings.ReplaceAll(val, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")
	var out []string
	for _, rl := range rawLines {
		out = append(out, wrapANSIParagraph(rl, maxW)...)
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// RenderBox renders a Design-B Unicode table box with sections separated by
// horizontal dividers, accurate ANSI-aware alignment, and clean multiline wrapping.
func RenderBox(title string, sections [][]Row, color bool) string {
	// Filter empty sections and apply defense-in-depth sanitization.
	nonEmpty := make([][]Row, 0, len(sections))
	for _, sec := range sections {
		if len(sec) == 0 {
			continue
		}
		cleanSec := make([]Row, len(sec))
		for i, r := range sec {
			cleanSec[i] = Row{
				Label: sanitizeSingleLine(r.Label),
				Value: sanitizeBoxPreserveSGR(r.Value),
			}
		}
		nonEmpty = append(nonEmpty, cleanSec)
	}

	labelW := 0
	maxValW := 0
	for _, sec := range nonEmpty {
		for _, r := range sec {
			if lw := VisibleLen(r.Label); lw > labelW {
				labelW = lw
			}
			for _, ln := range strings.Split(r.Value, "\n") {
				if vw := VisibleLen(ln); vw > maxValW {
					maxValW = vw
				}
			}
		}
	}
	if labelW < 6 {
		labelW = 6
	}

	// Box line format: "│ " + label(labelW) + " │ " + value(valueW) + " │"
	// Total rune width = labelW + valueW + 7.
	totalW := labelW + maxValW + 7
	if totalW < minBoxWidth {
		totalW = minBoxWidth
	}
	if totalW > maxBoxWidth {
		totalW = maxBoxWidth
	}
	titlePlain := sanitizeSingleLine(title)
	if titlePlain != "" {
		minTitleBox := VisibleLen(titlePlain) + 6
		if totalW < minTitleBox {
			totalW = minTitleBox
		}
	}
	valueW := totalW - labelW - 7
	if valueW < 20 {
		valueW = 20
		totalW = labelW + valueW + 7
	}

	border := func(s string) string {
		return Style(s, Dim, color)
	}

	var b strings.Builder

	// Top border: ╭─ <title> ───╮
	if titlePlain == "" {
		b.WriteString(border("╭"+strings.Repeat("─", totalW-2)+"╮") + "\n")
	} else {
		styledTitle := Style(titlePlain, Pink+Bold, color)
		right := totalW - VisibleLen(titlePlain) - 5
		if right < 1 {
			right = 1
		}
		b.WriteString(border("╭─ ") + styledTitle + border(" "+strings.Repeat("─", right)+"╮") + "\n")
	}

	if len(nonEmpty) == 0 {
		b.WriteString(border("╰"+strings.Repeat("─", totalW-2)+"╯") + "\n")
		return b.String()
	}

	divider := border("├"+strings.Repeat("─", labelW+2)+"┼"+strings.Repeat("─", valueW+2)+"┤") + "\n"

	for si, sec := range nonEmpty {
		if si > 0 {
			b.WriteString(divider)
		}
		for _, r := range sec {
			wrapped := splitAndWrapValue(r.Value, valueW)
			for wi, valLine := range wrapped {
				lbl := ""
				if wi == 0 {
					lbl = r.Label
				}
				lblPad := labelW - VisibleLen(lbl)
				if lblPad < 0 {
					lblPad = 0
				}
				valPad := valueW - VisibleLen(valLine)
				if valPad < 0 {
					valPad = 0
				}
				styledLbl := Style(lbl, Rose, color)
				b.WriteString(border("│ ") + styledLbl + strings.Repeat(" ", lblPad) + border(" │ ") + valLine + strings.Repeat(" ", valPad) + border(" │") + "\n")
			}
		}
	}

	b.WriteString(border("╰"+strings.Repeat("─", labelW+2)+"┴"+strings.Repeat("─", valueW+2)+"╯") + "\n")
	return b.String()
}
