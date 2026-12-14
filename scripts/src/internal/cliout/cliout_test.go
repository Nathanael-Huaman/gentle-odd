package cliout

import (
	"flag"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPaletteConstants(t *testing.T) {
	if Reset != "\x1b[0m" || Bold != "\x1b[1m" || Dim != "\x1b[2m" {
		t.Fatalf("unexpected basic ANSI constants: %q %q %q", Reset, Bold, Dim)
	}
	if Pink != "\x1b[38;2;240;149;200m" || Rose != "\x1b[38;2;215;160;184m" || Cyan != "\x1b[38;2;125;211;252m" {
		t.Fatalf("unexpected accent ANSI constants")
	}
	if Green != "\x1b[38;2;134;239;172m" || Amber != "\x1b[38;2;253;224;71m" || Red != "\x1b[38;2;252;165;165m" {
		t.Fatalf("unexpected semantic ANSI constants")
	}
}

func TestColorEnabled(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "out-*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()

	// Non-TTY default is false.
	t.Setenv("GENTLE_ODD_COLOR", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	if IsTerminal(tmp) {
		t.Fatal("temp file must not be detected as terminal")
	}
	if ColorEnabled(tmp) {
		t.Fatal("non-TTY without overrides should disable color")
	}

	// GENTLE_ODD_COLOR=always enables color even on non-TTY.
	t.Setenv("GENTLE_ODD_COLOR", "always")
	if !ColorEnabled(tmp) {
		t.Fatal("GENTLE_ODD_COLOR=always should enable color")
	}

	// NO_COLOR disables color even with GENTLE_ODD_COLOR=always.
	t.Setenv("NO_COLOR", "1")
	if ColorEnabled(tmp) {
		t.Fatal("NO_COLOR=1 must disable color")
	}

	// TERM=dumb disables color.
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if ColorEnabled(tmp) {
		t.Fatal("TERM=dumb must disable color")
	}

	// GENTLE_ODD_COLOR=never disables color.
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("GENTLE_ODD_COLOR", "never")
	if ColorEnabled(tmp) {
		t.Fatal("GENTLE_ODD_COLOR=never must disable color")
	}
}

func TestResolveModeAndWantPretty(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "mode-*.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()

	parse := func(args []string) (*flag.FlagSet, *bool) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		pretty := RegisterOutputFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("parse %v failed: %v", args, err)
		}
		return fs, pretty
	}

	// Default on non-TTY -> JSON (pretty=false).
	t.Setenv("GENTLE_ODD_OUTPUT", "")
	fs, pf := parse(nil)
	got, err := ResolveModeWith(fs, *pf, tmp)
	if err != nil || got {
		t.Fatalf("expected (false, nil) on non-TTY default, got (%v, %v)", got, err)
	}

	// GENTLE_ODD_OUTPUT=pretty -> pretty=true on non-TTY.
	t.Setenv("GENTLE_ODD_OUTPUT", "pretty")
	fs, pf = parse(nil)
	got, err = ResolveModeWith(fs, *pf, tmp)
	if err != nil || !got {
		t.Fatalf("expected (true, nil) with GENTLE_ODD_OUTPUT=pretty, got (%v, %v)", got, err)
	}

	// Explicit --json overrides GENTLE_ODD_OUTPUT=pretty.
	fs, pf = parse([]string{"--json"})
	got, err = ResolveModeWith(fs, *pf, tmp)
	if err != nil || got {
		t.Fatalf("expected (false, nil) with explicit --json, got (%v, %v)", got, err)
	}

	// Explicit --json=false overrides GENTLE_ODD_OUTPUT=json.
	t.Setenv("GENTLE_ODD_OUTPUT", "json")
	fs, pf = parse([]string{"--json=false"})
	got, err = ResolveModeWith(fs, *pf, tmp)
	if err != nil || !got {
		t.Fatalf("expected (true, nil) with --json=false, got (%v, %v)", got, err)
	}

	// Explicit --pretty overrides GENTLE_ODD_OUTPUT=json.
	fs, pf = parse([]string{"--pretty"})
	got, err = ResolveModeWith(fs, *pf, tmp)
	if err != nil || !got {
		t.Fatalf("expected (true, nil) with --pretty, got (%v, %v)", got, err)
	}

	// Conflict: --json and --pretty together must fail.
	fs, pf = parse([]string{"--json", "--pretty"})
	if _, err := ResolveModeWith(fs, *pf, tmp); err == nil || !strings.Contains(err.Error(), "cannot combine --json and --pretty") {
		t.Fatalf("expected conflict error, got %v", err)
	}

	// Non-conflicting explicit combination: --json=false --pretty.
	fs, pf = parse([]string{"--json=false", "--pretty"})
	got, err = ResolveModeWith(fs, *pf, tmp)
	if err != nil || !got {
		t.Fatalf("expected (true, nil) for --json=false --pretty, got (%v, %v)", got, err)
	}
}

func TestVisibleLenAndStripANSI(t *testing.T) {
	plain := "→ Delegating · gentle-ai-worker · gemini-4-neon-high"
	colored := Pink + Bold + "→ Delegating" + Reset + Dim + " · " + Reset + Rose + "gentle-ai-worker" + Reset + Dim + " · " + Reset + Cyan + "gemini-4-neon-high" + Reset
	if got := StripANSI(colored); got != plain {
		t.Fatalf("StripANSI mismatch:\n got: %q\nwant: %q", got, plain)
	}
	if got, want := VisibleLen(colored), utf8.RuneCountInString(plain); got != want {
		t.Fatalf("VisibleLen = %d, want %d", got, want)
	}
}

func TestRenderBoxAlignmentAndWrapping(t *testing.T) {
	longProse := "This is a deliberately long rationale explaining why security and shared parser boundaries require independent review across multiple lines."
	longSHA := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	makeSections := func(color bool) [][]Row {
		return [][]Row{
			{
				{Label: "Branch", Value: Style("feat/response-and-cli-format", Cyan, color)},
				{Label: "Status", Value: StatusBadge("review_due", color) + " " + Style("(high_risk)", Amber, color)},
				{Label: "Summary", Value: "line one\nline two\n" + Style(longProse, Cyan, color)},
			},
			{
				{Label: "Digest", Value: longSHA},
			},
		}
	}

	plain := RenderBox("Gentle ODD · RDD Assess", makeSections(false), false)
	colored := RenderBox("Gentle ODD · RDD Assess", makeSections(true), true)

	if StripANSI(colored) != plain {
		t.Fatalf("StripANSI(colored) must match plain output exactly.\nPLAIN:\n%s\nSTRIPPED:\n%s", plain, StripANSI(colored))
	}

	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	if len(lines) < 7 {
		t.Fatalf("expected multiline wrapped box, got %d lines:\n%s", len(lines), plain)
	}
	width := utf8.RuneCountInString(lines[0])
	if width < 58 || width > 96 {
		t.Fatalf("expected box width in [58, 96], got %d\n%s", width, plain)
	}
	for i, line := range lines {
		if got := utf8.RuneCountInString(line); got != width {
			t.Fatalf("line %d width %d != %d: %q\n%s", i, got, width, line, plain)
		}
	}
	if !strings.HasPrefix(lines[0], "╭─ Gentle ODD · RDD Assess ") || !strings.HasSuffix(lines[0], "╮") {
		t.Fatalf("unexpected top border: %q", lines[0])
	}
	if !strings.HasPrefix(lines[len(lines)-1], "╰") || !strings.Contains(lines[len(lines)-1], "┴") || !strings.HasSuffix(lines[len(lines)-1], "╯") {
		t.Fatalf("unexpected bottom border: %q", lines[len(lines)-1])
	}
	if !strings.Contains(plain, "├") || !strings.Contains(plain, "┼") || !strings.Contains(plain, "┤") {
		t.Fatalf("expected section divider between sections:\n%s", plain)
	}
	if !strings.Contains(plain, "line one") || !strings.Contains(plain, "line two") {
		t.Fatalf("expected multiline rows in box:\n%s", plain)
	}
	// Colored output must include ANSI codes.
	if !strings.Contains(colored, Pink) || !strings.Contains(colored, Rose) || !strings.Contains(colored, Dim) {
		t.Fatalf("expected Pink/Rose/Dim ANSI codes in colored box:\n%q", colored)
	}
}

func TestStatusBadgeAndDelegationHeader(t *testing.T) {
	greenCases := []string{"PASS", "acknowledged", "approved", "already_reviewed", "on", "ok"}
	for _, s := range greenCases {
		if got := StatusBadge(s, true); !strings.HasPrefix(got, Green) || StripANSI(got) != s {
			t.Errorf("StatusBadge(%q, true) = %q, want Green prefix", s, got)
		}
		if got := StatusBadge(s, false); got != s {
			t.Errorf("StatusBadge(%q, false) = %q, want plain %q", s, got, s)
		}
	}
	amberCases := []string{"review_due", "frozen", "partial", "high_risk", "WARNING", "off"}
	for _, s := range amberCases {
		if got := StatusBadge(s, true); !strings.HasPrefix(got, Amber) || StripANSI(got) != s {
			t.Errorf("StatusBadge(%q, true) = %q, want Amber prefix", s, got)
		}
	}
	redCases := []string{"BLOCKER", "CRITICAL", "FAIL", "correction_required", "escalated", "abandoned"}
	for _, s := range redCases {
		if got := StatusBadge(s, true); !strings.HasPrefix(got, Red) || StripANSI(got) != s {
			t.Errorf("StatusBadge(%q, true) = %q, want Red prefix", s, got)
		}
	}

	hdrPlain := FormatDelegationHeader("gentle-ai-worker", "gemini-4-neon-high", "high", false)
	if hdrPlain != "→ Delegating · gentle-ai-worker · gemini-4-neon-high · high" {
		t.Fatalf("unexpected plain delegation header: %q", hdrPlain)
	}
	hdrColor := FormatDelegationHeader("gentle-ai-worker", "gemini-4-neon-high", "high", true)
	if StripANSI(hdrColor) != hdrPlain {
		t.Fatalf("StripANSI(hdrColor) = %q, want %q", StripANSI(hdrColor), hdrPlain)
	}
	if !strings.Contains(hdrColor, Pink) || !strings.Contains(hdrColor, Rose) || !strings.Contains(hdrColor, Cyan) {
		t.Fatalf("expected Pink/Rose/Cyan in delegation header: %q", hdrColor)
	}
}
