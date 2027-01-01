package sidebar

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/telemetry"
)

func initTestGitRepoForStatusline(t *testing.T, branch string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", branch)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	return dir
}

func isolateStatuslineEnv(t *testing.T) {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("NO_COLOR", "")
	t.Setenv("GENTLE_ODD_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
}

func TestRunStatuslineCLI_NestedJSONAndTelemetryMirror(t *testing.T) {
	isolateStatuslineEnv(t)
	repoDir := initTestGitRepoForStatusline(t, "feat/right-sidebar")

	payload := `{
		"model": {"id": "claude-opus-5-5-high", "display_name": "Claude Opus 5.5"},
		"context_window": {"used_percentage": 34.2},
		"workspace": {"current_dir": "` + filepath.ToSlash(repoDir) + `"}
	}`

	var out bytes.Buffer
	if err := RunStatuslineCLI([]string{"--no-color"}, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("RunStatuslineCLI failed: %v", err)
	}

	line := out.String()
	if strings.Contains(line, "\x1b[") {
		t.Fatalf("expected no ANSI codes with --no-color, got %q", line)
	}
	if strings.Count(line, "\n") != 1 {
		t.Fatalf("expected single newline-terminated line, got %q", line)
	}
	trimmed := strings.TrimRight(line, "\n")
	for _, want := range []string{
		"✿ Gentle ODD",
		"organic",
		"opus-5-5-high",
		"ctx ━━━─────── 34%",
		"feat/right-sidebar",
		"RDD ",
	} {
		if !strings.Contains(trimmed, want) {
			t.Errorf("statusline %q missing %q", trimmed, want)
		}
	}

	// Verify telemetry mirror persisted active model & context pct for the right sidebar.
	live, err := telemetry.LoadRepoState(repoDir)
	if err != nil {
		t.Fatalf("LoadRepoState failed: %v", err)
	}
	if live.Session.ActiveModel != "claude-opus-5-5-high" {
		t.Errorf("mirrored ActiveModel = %q, want %q", live.Session.ActiveModel, "claude-opus-5-5-high")
	}
	if live.Session.ContextPct != 34 {
		t.Errorf("mirrored ContextPct = %d, want 34", live.Session.ContextPct)
	}
}

func TestRunStatuslineCLI_AllInputShapes(t *testing.T) {
	cases := []struct {
		name         string
		payload      string
		wantModel    string
		wantShort    string
		wantCtxPct   int
		wantCtxChunk string
	}{
		{
			name:         "used_fraction_and_display_name",
			payload:      `{"model":{"display_name":"Gemini Pro"},"context_window":{"used_fraction":0.66}}`,
			wantModel:    "Gemini Pro",
			wantShort:    "Gemini Pro",
			wantCtxPct:   66,
			wantCtxChunk: "ctx ━━━━━━━─── 66%",
		},
		{
			name:         "numeric_current_usage_ratio",
			payload:      `{"model":"gemini-4-hydrogen-high","context_window":{"current_usage":68000,"context_window_size":200000}}`,
			wantModel:    "gemini-4-hydrogen-high",
			wantShort:    "hydrogen-high",
			wantCtxPct:   34,
			wantCtxChunk: "ctx ━━━─────── 34%",
		},
		{
			name:         "object_current_usage_ratio",
			payload:      `{"model":{"name":"claude-sonnet-5-5"},"context_window":{"current_usage":{"input_tokens":50000,"cache_creation_input_tokens":10000,"cache_read_input_tokens":8000},"context_window_size":200000}}`,
			wantModel:    "claude-sonnet-5-5",
			wantShort:    "sonnet-5-5",
			wantCtxPct:   34,
			wantCtxChunk: "ctx ━━━─────── 34%",
		},
		{
			name:         "flat_context_pct_and_model_id",
			payload:      `{"model_id":"openai-gpt-5","context_pct":85}`,
			wantModel:    "openai-gpt-5",
			wantShort:    "gpt-5",
			wantCtxPct:   85,
			wantCtxChunk: "ctx ━━━━━━━━━─ 85%",
		},
		{
			name:         "flat_context_percent_zero_explicit",
			payload:      `{"model_name":"custom-v1","context_percent":0}`,
			wantModel:    "custom-v1",
			wantShort:    "custom-v1",
			wantCtxPct:   0,
			wantCtxChunk: "ctx ────────── 0%",
		},
		{
			name:         "context_object_used_percentage",
			payload:      `{"model":"gemini-3-flash","context":{"used_percentage":50}}`,
			wantModel:    "gemini-3-flash",
			wantShort:    "flash",
			wantCtxPct:   50,
			wantCtxChunk: "ctx ━━━━━───── 50%",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateStatuslineEnv(t)
			dir := t.TempDir()

			var out bytes.Buffer
			if err := RunStatuslineCLI([]string{"--cwd", dir, "--no-color"}, strings.NewReader(tc.payload), &out); err != nil {
				t.Fatalf("RunStatuslineCLI failed: %v", err)
			}
			got := strings.TrimSpace(out.String())
			if !strings.Contains(got, tc.wantShort) {
				t.Errorf("output %q missing short model %q", got, tc.wantShort)
			}
			if !strings.Contains(got, tc.wantCtxChunk) {
				t.Errorf("output %q missing ctx chunk %q", got, tc.wantCtxChunk)
			}

			live, err := telemetry.LoadRepoState(dir)
			if err != nil {
				t.Fatalf("LoadRepoState failed: %v", err)
			}
			if live.Session.ActiveModel != tc.wantModel {
				t.Errorf("telemetry ActiveModel = %q, want %q", live.Session.ActiveModel, tc.wantModel)
			}
			if live.Session.ContextPct != tc.wantCtxPct {
				t.Errorf("telemetry ContextPct = %d, want %d", live.Session.ContextPct, tc.wantCtxPct)
			}
		})
	}
}

func TestRunStatuslineCLI_ColorAndNoColorEnv(t *testing.T) {
	isolateStatuslineEnv(t)
	dir := t.TempDir()
	payload := `{"model":"gemini-4-hydrogen-high","context_pct":88}`

	var colored bytes.Buffer
	if err := RunStatuslineCLI([]string{"--cwd", dir}, strings.NewReader(payload), &colored); err != nil {
		t.Fatalf("colored RunStatuslineCLI failed: %v", err)
	}
	if !strings.Contains(colored.String(), cliout.Pink) {
		t.Errorf("expected Pink ANSI in colored statusline, got %q", colored.String())
	}
	if !strings.Contains(colored.String(), cliout.Red) {
		t.Errorf("expected Red ANSI for 88%% ctx bar, got %q", colored.String())
	}
	if !strings.Contains(cliout.StripANSI(colored.String()), "ctx ━━━━━━━━━─ 88%") {
		t.Errorf("stripped colored statusline = %q, missing ctx bar", cliout.StripANSI(colored.String()))
	}

	t.Setenv("NO_COLOR", "1")
	var envPlain bytes.Buffer
	if err := RunStatuslineCLI([]string{"--cwd", dir}, strings.NewReader(payload), &envPlain); err != nil {
		t.Fatalf("NO_COLOR RunStatuslineCLI failed: %v", err)
	}
	if strings.Contains(envPlain.String(), "\x1b[") {
		t.Errorf("expected zero ANSI escapes with NO_COLOR=1, got %q", envPlain.String())
	}
}

func TestRunStatuslineCLI_JSONOutput(t *testing.T) {
	isolateStatuslineEnv(t)
	repoDir := initTestGitRepoForStatusline(t, "main")
	payload := `{"model":{"id":"claude-opus-5-5-high"},"context_window":{"used_percentage":42},"workspace":{"project_dir":"` + filepath.ToSlash(repoDir) + `"}}`

	var out bytes.Buffer
	if err := RunStatuslineCLI([]string{"--json"}, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("RunStatuslineCLI --json failed: %v", err)
	}

	var data StatuslineData
	if err := json.Unmarshal(out.Bytes(), &data); err != nil {
		t.Fatalf("invalid JSON output %q: %v", out.String(), err)
	}
	if data.Model != "claude-opus-5-5-high" {
		t.Errorf("Model = %q, want claude-opus-5-5-high", data.Model)
	}
	if data.ShortModel != "opus-5-5-high" {
		t.Errorf("ShortModel = %q, want opus-5-5-high", data.ShortModel)
	}
	if data.ContextPct != 42 {
		t.Errorf("ContextPct = %d, want 42", data.ContextPct)
	}
	if data.ContextBar != "━━━━──────" {
		t.Errorf("ContextBar = %q, want ━━━━──────", data.ContextBar)
	}
	if data.Branch != "main" {
		t.Errorf("Branch = %q, want main", data.Branch)
	}
	if data.Mode == "" || data.RDDStatus == "" {
		t.Errorf("expected non-empty Mode (%q) and RDDStatus (%q)", data.Mode, data.RDDStatus)
	}
	if strings.Contains(data.Rendered, "\x1b[") {
		t.Errorf("expected plain Rendered in JSON, got %q", data.Rendered)
	}
}

func TestRunStatuslineCLI_EmptyMalformedAndSanitization(t *testing.T) {
	isolateStatuslineEnv(t)
	dir := t.TempDir()

	// Seed prior live telemetry to verify empty/malformed stdin does NOT clobber it.
	if err := telemetry.RecordStatusline(dir, "gemini-4-hydrogen-high", 55); err != nil {
		t.Fatalf("seed RecordStatusline failed: %v", err)
	}

	for _, tc := range []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"whitespace", "   \n\t "},
		{"malformed_json", "{broken json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := RunStatuslineCLI([]string{"--cwd", dir, "--no-color"}, strings.NewReader(tc.input), &out); err != nil {
				t.Fatalf("RunStatuslineCLI(%s) returned error: %v", tc.name, err)
			}
			got := strings.TrimSpace(out.String())
			if !strings.HasPrefix(got, "✿ Gentle ODD") {
				t.Errorf("expected prefix ✿ Gentle ODD, got %q", got)
			}
			if strings.Contains(got, "ctx ") {
				t.Errorf("expected ctx omitted when absent from stdin, got %q", got)
			}
			live, err := telemetry.LoadRepoState(dir)
			if err != nil {
				t.Fatalf("LoadRepoState failed: %v", err)
			}
			if live.Session.ActiveModel != "gemini-4-hydrogen-high" || live.Session.ContextPct != 55 {
				t.Errorf("empty/malformed stdin clobbered live telemetry: got model=%q pct=%d", live.Session.ActiveModel, live.Session.ContextPct)
			}
		})
	}

	// Sanitization: ANSI CSI, OSC, and newlines in untrusted model name must be stripped.
	t.Run("sanitizes_control_sequences", func(t *testing.T) {
		var out bytes.Buffer
		payload := `{"model":"\u001b[31mclaude-evil\u001b]0;pwn\u0007\nline2","context_pct":20}`
		if err := RunStatuslineCLI([]string{"--cwd", dir, "--no-color"}, strings.NewReader(payload), &out); err != nil {
			t.Fatalf("RunStatuslineCLI failed: %v", err)
		}
		raw := out.String()
		if strings.Count(raw, "\n") != 1 {
			t.Errorf("expected single line output, got %q", raw)
		}
		if strings.Contains(raw, "\x1b") || strings.Contains(raw, "\x07") {
			t.Errorf("control sequences leaked into output: %q", raw)
		}
	})
}

func boxColumnText(box, joinSep string) string {
	var b strings.Builder
	hasPrev := false
	prevWrappedFull := false
	for _, line := range strings.Split(cliout.StripANSI(box), "\n") {
		if !strings.HasPrefix(line, "│ ") {
			continue
		}
		cols := strings.Split(line, "│")
		if len(cols) < 4 {
			continue
		}
		lbl := strings.TrimSpace(cols[1])
		val := strings.TrimSpace(cols[2])
		cellW := utf8.RuneCountInString(cols[2]) - 2
		if hasPrev {
			if lbl != "" {
				b.WriteString(joinSep)
			} else if !prevWrappedFull {
				// Wrap broke at whitespace (which RenderBox elides) or explicit newline.
				b.WriteByte(' ')
			}
		}
		b.WriteString(val)
		hasPrev = true
		prevWrappedFull = cellW > 0 && utf8.RuneCountInString(val) >= cellW
	}
	return b.String()
}

func TestRunSplitCLI_PrintOnlyAndOutsideTmux(t *testing.T) {
	dir := t.TempDir()
	origExec := splitExecFn
	origSelf := splitExecutableFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
	})

	execCalled := false
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		execCalled = true
		return nil, nil
	}
	splitExecutableFn = func() (string, error) {
		return "/usr/local/bin/gentle-odd", nil
	}

	// Case 1: --print-only even when TMUX is set.
	t.Setenv("TMUX", "/tmp/tmux-1000/default,99,0")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", dir, "--width", "99", "--print-only", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI --print-only failed: %v", err)
	}
	if execCalled {
		t.Fatal("splitExecFn must NOT be called when --print-only is true")
	}
	text := out.String()
	joinedSpaced := boxColumnText(text, " ")
	for _, want := range []string{
		"Gentle ODD · Right Sidebar Split",
		"tmux",
		"Ghostty / iTerm2 / Warp",
		"Zellij",
		"agy statusLine",
		"64 cols",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("print-only box missing %q:\n%s", want, text)
		}
	}
	for _, want := range []string{
		"settings.json",
		"--width 64",
		"sidebar",
		"gentle-odd start",
	} {
		if !strings.Contains(joinedSpaced, want) {
			t.Errorf("print-only box values missing %q:\n%s", want, text)
		}
	}

	// Case 2: outside TMUX and Ghostty without --print-only falls back to instructions box.
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "")
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", dir, "--width", "20", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI outside tmux failed: %v", err)
	}
	if execCalled {
		t.Fatal("splitExecFn must NOT be called when TMUX is empty and not in Ghostty")
	}
	if !strings.Contains(boxColumnText(out.String(), " "), "--width 38") {
		t.Errorf("expected width clamped to 38, got:\n%s", out.String())
	}
}

func TestRunSplitCLI_TmuxExecArgsAndError(t *testing.T) {
	dir := t.TempDir()
	absDir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

	origExec := splitExecFn
	origSelf := splitExecutableFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
	})

	var gotName string
	var gotArgs []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		gotName = name
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}
	splitExecutableFn = func() (string, error) {
		return "/opt/bin/gentle-odd", nil
	}

	t.Setenv("TMUX", "/tmp/tmux-1000/default,42,0")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", dir, "--width", "52", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI in tmux failed: %v", err)
	}

	if gotName != "tmux" {
		t.Fatalf("exec binary = %q, want tmux", gotName)
	}
	wantArgs := []string{
		"split-window", "-h", "-d", "-l", "52", "-c", absDir,
		"/opt/bin/gentle-odd", "sidebar", "--cwd", absDir, "--width", "52",
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("tmux args =\n  %#v\nwant:\n  %#v", gotArgs, wantArgs)
	}

	box := out.String()
	for _, want := range []string{
		"Gentle ODD · Sidebar Split",
		"52 cols",
	} {
		if !strings.Contains(box, want) {
			t.Errorf("tmux confirmation box missing %q:\n%s", want, box)
		}
	}
	if !strings.Contains(boxColumnText(box, ""), absDir) {
		t.Errorf("tmux confirmation box missing directory %q:\n%s", absDir, box)
	}
	if !strings.Contains(boxColumnText(box, " "), "/opt/bin/gentle-odd") {
		t.Errorf("tmux confirmation box missing command binary:\n%s", box)
	}

	// Verify tmux failure propagates cleanly.
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		return []byte("no space for new pane"), errors.New("exit status 1")
	}
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", dir, "--no-color"}, &out); err == nil {
		t.Fatal("expected error when tmux split-window fails")
	} else if !strings.Contains(err.Error(), "no space for new pane") {
		t.Errorf("expected tmux stderr detail in error, got: %v", err)
	}
}

func TestRunSplitCLI_EscapesTmuxFormatHashInCwd(t *testing.T) {
	base := t.TempDir()
	evilDir := filepath.Join(base, "proj-#(id)")
	if err := os.MkdirAll(evilDir, 0o755); err != nil {
		t.Fatal(err)
	}
	absEvilDir, err := filepath.Abs(evilDir)
	if err != nil {
		t.Fatal(err)
	}
	wantTmuxCwd := strings.ReplaceAll(absEvilDir, "#", "##")

	origExec := splitExecFn
	origSelf := splitExecutableFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
	})

	var gotArgs []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}
	splitExecutableFn = func() (string, error) {
		return "/opt/bin/gentle-odd", nil
	}

	t.Setenv("TMUX", "/tmp/tmux-1000/default,42,0")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", evilDir, "--width", "50", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI failed: %v", err)
	}

	wantArgs := []string{
		"split-window", "-h", "-d", "-l", "50", "-c", wantTmuxCwd,
		"/opt/bin/gentle-odd", "sidebar", "--cwd", absEvilDir, "--width", "50",
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("tmux args =\n  %#v\nwant:\n  %#v", gotArgs, wantArgs)
	}
}

func TestRunSplitCLI_GhosttyAndRatioAndSafeAppleScript(t *testing.T) {
	base := t.TempDir()
	// Include quotes and spaces to prove zero interpolation into AppleScript source.
	trickyDir := filepath.Join(base, `proj "quoted" dir`)
	if err := os.MkdirAll(trickyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	absDir, err := filepath.Abs(trickyDir)
	if err != nil {
		t.Fatal(err)
	}

	origExec := splitExecFn
	origSelf := splitExecutableFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
	})

	var gotName string
	var gotArgs []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		gotName = name
		gotArgs = append([]string(nil), args...)
		return []byte("ghostty-term-9\n"), nil
	}
	splitExecutableFn = func() (string, error) {
		return "/opt/bin/gentle-odd", nil
	}
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }

	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", " Ghostty ")
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	// 1. Default ratio 33% on 214 cols -> 70 cols right, resizePx = (107-70)*8 = 296, no --width in sidebarCmd.
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", trickyDir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI in Ghostty failed: %v", err)
	}
	if gotName != "osascript" {
		t.Fatalf("exec binary = %q, want osascript", gotName)
	}
	if len(gotArgs) < 7 || gotArgs[0] != "-e" || gotArgs[2] != "--" {
		t.Fatalf("unexpected osascript arg structure: %#v", gotArgs)
	}
	script := gotArgs[1]
	if strings.Contains(script, absDir) || strings.Contains(script, "296") || strings.Contains(script, "quoted") {
		t.Fatalf("dynamic arguments must NEVER be interpolated into AppleScript source:\n%s", script)
	}
	if !strings.Contains(script, "on run argv") || !strings.Contains(script, "split leftTerm direction right with configuration cfg") {
		t.Fatalf("AppleScript missing expected static structure:\n%s", script)
	}
	if gotArgs[3] != absDir {
		t.Errorf("argv[1] workDir = %q, want %q", gotArgs[3], absDir)
	}
	wantCmd := "/opt/bin/gentle-odd sidebar --cwd " + shellQuote(absDir)
	if gotArgs[4] != wantCmd {
		t.Errorf("argv[2] sidebarCmd = %q, want %q", gotArgs[4], wantCmd)
	}
	if gotArgs[5] != "296" {
		t.Errorf("argv[3] resizePx = %q, want 296", gotArgs[5])
	}
	if gotArgs[6] != "/opt/homebrew/bin:/usr/bin" {
		t.Errorf("argv[4] pathEnv = %q, want /opt/homebrew/bin:/usr/bin", gotArgs[6])
	}

	box := out.String()
	for _, want := range []string{
		"Gentle ODD · Sidebar Split",
		"Ghostty (AppleScript)",
		"~67% left / ~33% right",
		"70 cols",
	} {
		if !strings.Contains(box, want) {
			t.Errorf("Ghostty confirmation box missing %q:\n%s", want, box)
		}
	}

	// 2. Explicit --width 50 overrides ratio and appends --width 50 to sidebar command; resizePx = (107-50)*8 = 456.
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", trickyDir, "--width", "50", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI --width 50 in Ghostty failed: %v", err)
	}
	if !strings.Contains(gotArgs[4], "--width 50") {
		t.Errorf("expected explicit --width 50 in sidebarCmd, got %q", gotArgs[4])
	}
	if gotArgs[5] != "456" {
		t.Errorf("resizePx for --width 50 = %q, want 456", gotArgs[5])
	}

	// 3. Ratio clamping (10 -> 20, 80 -> 50) and cols <= 0 fallback to 214.
	splitTermColsFn = func() int { return 0 }
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", trickyDir, "--ratio", "10", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI --ratio 10 failed: %v", err)
	}
	// 214 * 20 / 100 = 42; (107 - 42) * 8 = 520.
	if gotArgs[5] != "520" {
		t.Errorf("resizePx for clamped --ratio 20 on fallback 214 cols = %q, want 520", gotArgs[5])
	}

	splitTermColsFn = func() int { return 200 }
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", trickyDir, "--ratio", "80", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI --ratio 80 failed: %v", err)
	}
	// Clamped to 50% -> 100 cols == halfCols -> resizePx = 0.
	if gotArgs[5] != "0" {
		t.Errorf("resizePx for clamped --ratio 50 = %q, want 0", gotArgs[5])
	}

	// 4. Non-darwin GOOS falls back to instructions box without calling osascript.
	splitGOOSFn = func() string { return "linux" }
	calledOnLinux := false
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calledOnLinux = true
		return nil, nil
	}
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", trickyDir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI on linux failed: %v", err)
	}
	if calledOnLinux {
		t.Fatal("osascript must NOT be called when GOOS != darwin")
	}

	// 5. osascript failure propagates cleanly.
	splitGOOSFn = func() string { return "darwin" }
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		return []byte("Ghostty got an error: AppleEvent handler failed"), errors.New("exit status 1")
	}
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", trickyDir, "--no-color"}, &out); err == nil {
		t.Fatal("expected error when osascript fails")
	} else if !strings.Contains(err.Error(), "AppleEvent handler failed") {
		t.Errorf("expected osascript stderr detail in error, got: %v", err)
	}
}

func TestRunSplitCLI_TmuxPreferredInsideGhostty(t *testing.T) {
	dir := t.TempDir()
	origExec := splitExecFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
	})

	var gotName string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		gotName = name
		return nil, nil
	}
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }

	t.Setenv("TMUX", "/tmp/tmux-1000/default,7,0")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "ghostty")

	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", dir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI failed: %v", err)
	}
	if gotName != "tmux" {
		t.Fatalf("expected tmux to take precedence over Ghostty when $TMUX is set, got %q", gotName)
	}
}

func TestRunSplitCLI_HelpInvalidFlagsAndQuoting(t *testing.T) {
	origExec := splitExecFn
	origSelf := splitExecutableFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
	})

	execCalled := false
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		execCalled = true
		return []byte("term-1\n"), nil
	}

	// 1. --help and -h write usage to caller-provided stdout without executing anything.
	for _, helpFlag := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if err := RunSplitCLI([]string{helpFlag}, &out); err != nil {
			t.Fatalf("RunSplitCLI(%s) returned error: %v", helpFlag, err)
		}
		if execCalled {
			t.Fatalf("RunSplitCLI(%s) must not call splitExecFn", helpFlag)
		}
		if !strings.Contains(out.String(), "Ghostty right sidebar width ratio percentage") {
			t.Errorf("RunSplitCLI(%s) stdout missing ratio help text:\n%s", helpFlag, out.String())
		}
	}

	// 2. Invalid flags write to caller-provided stdout and never call splitExecFn.
	for _, badArgs := range [][]string{
		{"--unknown"},
		{"--width", "abc"},
		{"--ratio", "xyz"},
	} {
		var out bytes.Buffer
		err := RunSplitCLI(badArgs, &out)
		if err == nil {
			t.Fatalf("expected error for invalid split flags %v", badArgs)
		}
		if out.Len() == 0 {
			t.Errorf("expected flag parse message on stdout for %v", badArgs)
		}
		if execCalled {
			t.Fatalf("invalid split flags %v must not invoke splitExecFn", badArgs)
		}
	}

	// 3. Spaces and single quotes in --cwd and selfBin.
	base := t.TempDir()
	quotedDir := filepath.Join(base, "my 'weird' dir")
	if err := os.MkdirAll(quotedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	absQuotedDir, err := filepath.Abs(quotedDir)
	if err != nil {
		t.Fatal(err)
	}
	selfBin := "/opt/my 'bin'/gentle-odd"
	splitExecutableFn = func() (string, error) { return selfBin, nil }
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }

	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	var gotArgs []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return []byte("term-q\n"), nil
	}
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", quotedDir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI quoted Ghostty failed: %v", err)
	}
	if len(gotArgs) < 5 || gotArgs[3] != absQuotedDir {
		t.Fatalf("expected argv[1] = %q, got %#v", absQuotedDir, gotArgs)
	}
	wantSidebar := shellQuote(selfBin) + " sidebar --cwd " + shellQuote(absQuotedDir)
	if gotArgs[4] != wantSidebar {
		t.Errorf("sidebarCmd = %q, want %q", gotArgs[4], wantSidebar)
	}

	// --print-only with quoted cwd/selfBin executes nothing and quotes safely.
	execCalled = false
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		execCalled = true
		return nil, nil
	}
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", quotedDir, "--print-only", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI quoted --print-only failed: %v", err)
	}
	if execCalled {
		t.Fatal("--print-only must not call splitExecFn")
	}
	wantQuoted := shellQuote(absQuotedDir)
	if !strings.Contains(boxColumnText(out.String(), ""), wantQuoted) {
		t.Errorf("expected shell-quoted directory %q in --print-only output:\n%s", wantQuoted, out.String())
	}
}

func TestRenderStatusline_SanitizesUnsafeFields(t *testing.T) {
	data := StatuslineData{
		Mode:       "organic\x1b[31m\nMODE2",
		ShortModel: "opus\x1b]0;pwn\x07\r\nMODEL2",
		ContextPct: 42,
		Branch:     "feat/\x1b[2Jevil\x07\nBRANCH2",
		RDDStatus:  "up\x1b]52;c;YQ==\x07\nSTATUS2",
	}

	for _, color := range []bool{false, true} {
		out := renderStatusline(data, color)
		if strings.ContainsAny(out, "\n\r\x07") {
			t.Fatalf("control chars/newlines leaked into statusline (color=%v): %q", color, out)
		}
		if strings.Contains(out, "\x1b]0;") || strings.Contains(out, "\x1b]52;") || strings.Contains(out, "\x1b[2J") {
			t.Fatalf("unsafe escape sequence leaked into statusline (color=%v): %q", color, out)
		}
		if !color && strings.Contains(out, "\x1b") {
			t.Fatalf("unexpected ANSI escape in plain statusline: %q", out)
		}
		plain := cliout.StripANSI(out)
		for _, expected := range []string{"organic", "opus", "42%", "feat/", "up"} {
			if !strings.Contains(plain, expected) {
				t.Errorf("sanitized statusline missing %q: %q", expected, plain)
			}
		}
	}
}

func TestRunStatuslineCLI_ForwardsSessionAndTranscriptMetadata(t *testing.T) {
	isolateStatuslineEnv(t)
	brain := t.TempDir()
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brain)

	repoDir := initTestGitRepoForStatusline(t, "feat/transcript-sync")
	convID := "c1234567-1111-2222-3333-444444444444"
	tPath := filepath.Join(brain, convID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tPath, []byte(`{"step_index":0}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	payload := `{
		"model": {"id": "gemini-4-neon-high"},
		"context_pct": 25,
		"session_id": "` + convID + `",
		"transcript_path": "` + filepath.ToSlash(tPath) + `",
		"workspace": {"current_dir": "` + filepath.ToSlash(repoDir) + `"}
	}`

	var out bytes.Buffer
	if err := RunStatuslineCLI([]string{"--no-color"}, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("RunStatuslineCLI failed: %v", err)
	}

	live, err := telemetry.LoadSessionState(repoDir, convID)
	if err != nil {
		t.Fatalf("LoadSessionState failed: %v", err)
	}
	if live.Session.ConversationID != convID {
		t.Errorf("Session.ConversationID = %q, want %q", live.Session.ConversationID, convID)
	}
	if live.Session.TranscriptPath != filepath.Clean(tPath) {
		t.Errorf("Session.TranscriptPath = %q, want %q", live.Session.TranscriptPath, filepath.Clean(tPath))
	}
	legacy, err := telemetry.LoadRepoState(repoDir)
	if err != nil {
		t.Fatalf("LoadRepoState failed: %v", err)
	}
	if legacy.Session.ConversationID != "" {
		t.Errorf("expected legacy repo state untouched, got ConversationID=%q", legacy.Session.ConversationID)
	}
}

func TestHerdrEnv_MutualExclusionAndTmuxPrecedence(t *testing.T) {
	origGOOS := splitGOOSFn
	origExec := splitExecFn
	origCols := splitTermColsFn
	t.Cleanup(func() {
		splitGOOSFn = origGOOS
		splitExecFn = origExec
		splitTermColsFn = origCols
	})

	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }

	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	t.Setenv("HC_TERMINAL_ID", "t3x")
	t.Setenv("HC_TERMINAL_SOCKET", "")

	if !isHerdrEnv() {
		t.Fatal("expected isHerdrEnv() == true when HC_TERMINAL_ID is set")
	}
	if isGhosttyEnv() {
		t.Fatal("expected isGhosttyEnv() == false when inside Herdr even with TERM_PROGRAM=ghostty")
	}
	if got := resolveStartBackend(false); got != "herdr" {
		t.Fatalf("resolveStartBackend(false) = %q, want herdr", got)
	}

	// HC_TERMINAL_SOCKET alone also activates Herdr and excludes Ghostty.
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "/tmp/herdr.sock")
	if !isHerdrEnv() || isGhosttyEnv() {
		t.Fatal("expected HC_TERMINAL_SOCKET alone to enable Herdr and disable standalone Ghostty")
	}

	// $TMUX takes precedence over Herdr.
	dir := t.TempDir()
	var gotBin string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		gotBin = name
		return nil, nil
	}
	t.Setenv("TMUX", "/tmp/tmux-1000/default,7,0")
	if got := resolveStartBackend(false); got != "tmux" {
		t.Fatalf("resolveStartBackend(false) with TMUX+Herdr = %q, want tmux", got)
	}
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", dir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI with TMUX+Herdr failed: %v", err)
	}
	if gotBin != "tmux" {
		t.Fatalf("expected tmux to take precedence over Herdr, got binary %q", gotBin)
	}
}

func TestRunSplitCLI_HerdrSplitResizeFocusAndQuoting(t *testing.T) {
	base := t.TempDir()
	quotedDir := filepath.Join(base, `proj "herdr" 'dir'`)
	if err := os.MkdirAll(quotedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	absDir, err := filepath.Abs(quotedDir)
	if err != nil {
		t.Fatal(err)
	}

	origExec := splitExecFn
	origSelf := splitExecutableFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
	})

	selfBin := "/opt/my 'bin'/gentle-odd"
	splitExecutableFn = func() (string, error) { return selfBin, nil }
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }

	const multiSpaceLS = `{
		"spaces": [
			{"id":"sp-bg","active":false,"tabs":[{"id":"tab-bg","active":true,"terminals":[{"terminal":"t0","pane":"p-bg"}]}]},
			{"id":"sp-main","active":true,"tabs":[
				{"id":"tab-1","active":false,"terminals":[{"terminal":"t1","pane":"p-1"}]},
				{"id":"tab-2","active":true,"terminals":[{"terminal":"t3x","pane":"p-left"}]}
			]}
		]
	}`

	type herdrCall struct {
		bin  string
		args []string
	}
	var calls []herdrCall
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, herdrCall{bin: name, args: append([]string(nil), args...)})
		if len(args) == 1 && args[0] == "ls" {
			return []byte(multiSpaceLS), nil
		}
		if len(args) >= 2 && args[1] == "pane.split" {
			return []byte(`{"result":{"pane":"p-right-9"}}`), nil
		}
		return nil, nil
	}

	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	t.Setenv("HC_TERMINAL_ID", "t3x")
	t.Setenv("HC_TERMINAL_SOCKET", "/tmp/herdr.sock")
	t.Setenv("GENTLE_ODD_HERDR_APP_BIN", "")
	t.Setenv("PATH", "/opt/custom/bin:/usr/bin")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	// 1. Default 33% ratio on 214 cols -> 70 cols right, resizePx = 296, PATH prefix in argv without --width.
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", quotedDir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI in Herdr failed: %v", err)
	}
	if len(calls) != 4 {
		t.Fatalf("expected 4 herdr-app calls (ls, split, resize, focus), got %d: %#v", len(calls), calls)
	}
	for i, c := range calls {
		if c.bin != "herdr-app" {
			t.Fatalf("call[%d] bin = %q, want herdr-app", i, c.bin)
		}
	}
	if !reflect.DeepEqual(calls[0].args, []string{"ls"}) {
		t.Fatalf("call[0] args = %#v, want [ls]", calls[0].args)
	}
	if len(calls[1].args) != 3 || calls[1].args[0] != "do" || calls[1].args[1] != "pane.split" {
		t.Fatalf("call[1] args = %#v", calls[1].args)
	}
	var splitPayload struct {
		Direction string   `json:"direction"`
		Pane      string   `json:"pane"`
		Argv      []string `json:"argv"`
	}
	if err := json.Unmarshal([]byte(calls[1].args[2]), &splitPayload); err != nil {
		t.Fatalf("invalid pane.split JSON %q: %v", calls[1].args[2], err)
	}
	if splitPayload.Direction != "right" || splitPayload.Pane != "p-left" {
		t.Errorf("pane.split payload = %+v, want direction=right pane=p-left", splitPayload)
	}
	wantArgv := []string{"/usr/bin/env", "PATH=/opt/custom/bin:/usr/bin", selfBin, "sidebar", "--cwd", absDir}
	if !reflect.DeepEqual(splitPayload.Argv, wantArgv) {
		t.Errorf("pane.split argv = %#v, want %#v", splitPayload.Argv, wantArgv)
	}

	if len(calls[2].args) != 3 || calls[2].args[1] != "pane.resize" {
		t.Fatalf("call[2] args = %#v", calls[2].args)
	}
	var resizePayload struct {
		Direction string `json:"direction"`
		Pane      string `json:"pane"`
		Px        int    `json:"px"`
	}
	if err := json.Unmarshal([]byte(calls[2].args[2]), &resizePayload); err != nil {
		t.Fatalf("invalid pane.resize JSON: %v", err)
	}
	if resizePayload.Direction != "right" || resizePayload.Pane != "p-left" || resizePayload.Px != 296 {
		t.Errorf("pane.resize payload = %+v, want direction=right pane=p-left px=296", resizePayload)
	}

	if len(calls[3].args) != 3 || calls[3].args[1] != "pane.focus" || calls[3].args[2] != `{"pane":"p-left"}` {
		t.Fatalf("call[3] pane.focus = %#v", calls[3].args)
	}

	box := out.String()
	for _, want := range []string{
		"Gentle ODD · Sidebar Split",
		"Herdr (herdr-app)",
		"~67% left / ~33% right",
		"70 cols",
	} {
		if !strings.Contains(box, want) {
			t.Errorf("Herdr confirmation box missing %q:\n%s", want, box)
		}
	}

	// 2. Explicit --width 50 appends --width 50 to argv; soft pane.resize error does not fail split.
	calls = nil
	t.Setenv("HC_TERMINAL_ID", "") // exercise active-space/active-tab fallback
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, herdrCall{bin: name, args: append([]string(nil), args...)})
		if len(args) == 1 && args[0] == "ls" {
			return []byte(multiSpaceLS), nil
		}
		if len(args) >= 2 && args[1] == "pane.split" {
			return []byte(`{"id":"p-right-active"}`), nil
		}
		if len(args) >= 2 && args[1] == "pane.resize" {
			return []byte("window too narrow"), errors.New("exit status 1")
		}
		return nil, nil
	}
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", quotedDir, "--width", "50", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI Herdr --width 50 failed: %v", err)
	}
	if len(calls) != 4 {
		t.Fatalf("expected 4 calls even when resize fails softly, got %d", len(calls))
	}
	if err := json.Unmarshal([]byte(calls[1].args[2]), &splitPayload); err != nil {
		t.Fatal(err)
	}
	wantWidthArgv := []string{"/usr/bin/env", "PATH=/opt/custom/bin:/usr/bin", selfBin, "sidebar", "--cwd", absDir, "--width", "50"}
	if !reflect.DeepEqual(splitPayload.Argv, wantWidthArgv) {
		t.Errorf("explicit --width argv = %#v, want %#v", splitPayload.Argv, wantWidthArgv)
	}

	// 3. Empty PATH falls back to bare selfBin argv without /usr/bin/env wrapper.
	calls = nil
	t.Setenv("PATH", "")
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", quotedDir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI Herdr empty PATH failed: %v", err)
	}
	if err := json.Unmarshal([]byte(calls[1].args[2]), &splitPayload); err != nil {
		t.Fatal(err)
	}
	wantBareArgv := []string{selfBin, "sidebar", "--cwd", absDir}
	if !reflect.DeepEqual(splitPayload.Argv, wantBareArgv) {
		t.Errorf("empty PATH argv = %#v, want %#v", splitPayload.Argv, wantBareArgv)
	}

	// 4. herdr-app ls failure propagates cleanly.
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		return []byte("connection refused"), errors.New("exit status 1")
	}
	if err := RunSplitCLI([]string{"--cwd", quotedDir, "--no-color"}, &out); err == nil {
		t.Fatal("expected error when herdr-app ls fails")
	} else if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("expected herdr-app ls error detail, got: %v", err)
	}

	// 5. herdr-app pane.split failure after ls succeeds propagates error and skips resize/focus.
	calls = nil
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, herdrCall{bin: name, args: append([]string(nil), args...)})
		if len(args) == 1 && args[0] == "ls" {
			return []byte(multiSpaceLS), nil
		}
		if len(args) >= 2 && args[1] == "pane.split" {
			return []byte("pane split rejected"), errors.New("exit status 1")
		}
		return nil, nil
	}
	if err := RunSplitCLI([]string{"--cwd", quotedDir, "--no-color"}, &out); err == nil {
		t.Fatal("expected error when herdr-app pane.split fails")
	} else if !strings.Contains(err.Error(), "herdr-app pane.split failed") || !strings.Contains(err.Error(), "pane split rejected") {
		t.Errorf("expected pane.split error detail, got: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 calls (ls + pane.split, no resize/focus), got %d: %#v", len(calls), calls)
	}
}

func TestHerdrPaneIDAndDiffHardening(t *testing.T) {
	t.Run("extractHerdrPaneID_RPC_precedence", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{
				name: "rpc_envelope_prefers_result_pane_over_request_id",
				raw:  `{"id":"req-1","result":{"pane":"p-right"}}`,
				want: "p-right",
			},
			{
				name: "rpc_envelope_prefers_result_id_over_request_id",
				raw:  `{"id":"req-1","result":{"id":"p-right-id"}}`,
				want: "p-right-id",
			},
			{
				name: "top_level_pane_wins_first",
				raw:  `{"pane":"p-top","id":"req-1","result":{"pane":"p-nested"}}`,
				want: "p-top",
			},
			{
				name: "top_level_id_used_when_no_pane_or_result",
				raw:  `{"id":"p-direct-id"}`,
				want: "p-direct-id",
			},
			{
				name: "invalid_json_returns_empty",
				raw:  `not-json`,
				want: "",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := extractHerdrPaneID([]byte(tc.raw)); got != tc.want {
					t.Errorf("extractHerdrPaneID(%s) = %q, want %q", tc.raw, got, tc.want)
				}
			})
		}
	})

	t.Run("findNewHerdrPane_refuses_ambiguous_diff", func(t *testing.T) {
		before := map[string]struct{}{"p-left": {}}

		// 1 new pane -> returns it.
		oneAdded := `{"spaces":[{"id":"sp1","active":true,"tabs":[{"id":"tab1","active":true,"terminals":[{"terminal":"t1","pane":"p-left"},{"terminal":"t2","pane":"p-right"}]}]}]}`
		if got := findNewHerdrPane([]byte(oneAdded), "tab1", "p-left", before); got != "p-right" {
			t.Errorf("single new pane = %q, want p-right", got)
		}

		// >1 new panes in target tab -> returns "" instead of guessing.
		twoAdded := `{"spaces":[{"id":"sp1","active":true,"tabs":[{"id":"tab1","active":true,"terminals":[{"terminal":"t1","pane":"p-left"},{"terminal":"t2","pane":"p-right-1"},{"terminal":"t3","pane":"p-right-2"}]}]}]}`
		if got := findNewHerdrPane([]byte(twoAdded), "tab1", "p-left", before); got != "" {
			t.Errorf("ambiguous multi-pane diff (tabID) = %q, want empty", got)
		}
		if got := findNewHerdrPane([]byte(twoAdded), "", "p-left", before); got != "" {
			t.Errorf("ambiguous multi-pane diff (leftPane fallback) = %q, want empty", got)
		}

		// 0 new panes -> returns "".
		zeroAdded := `{"spaces":[{"id":"sp1","active":true,"tabs":[{"id":"tab1","active":true,"terminals":[{"terminal":"t1","pane":"p-left"}]}]}]}`
		if got := findNewHerdrPane([]byte(zeroAdded), "tab1", "p-left", before); got != "" {
			t.Errorf("zero new panes = %q, want empty", got)
		}
	})
}

func TestRunStatuslineCLI_ZeroSubprocessesAndWorktreeDetached(t *testing.T) {
	isolateStatuslineEnv(t)
	brain := t.TempDir()
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brain)

	// 1. Standard repo on feat/zero-subproc.
	mainRepo := initTestGitRepoForStatusline(t, "feat/zero-subproc")

	// 2. Linked worktree on feat/wt-branch.
	wtParent := t.TempDir()
	worktreeDir := filepath.Join(wtParent, "wt-branch")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(mainRepo, "worktree", "add", "-b", "feat/wt-branch", worktreeDir)

	// 3. Detached HEAD repo with 7-char short SHA.
	detachedRepo := initTestGitRepoForStatusline(t, "main")
	runGit(detachedRepo, "checkout", "--detach", "HEAD")
	fullSHA := runGit(detachedRepo, "rev-parse", "HEAD")
	if len(fullSHA) < 7 {
		t.Fatalf("unexpected HEAD SHA %q", fullSHA)
	}
	wantDetachedSHA := fullSHA[:7]

	convID := "e1234567-1111-2222-3333-444444444444"
	tPath := filepath.Join(brain, convID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tPath, []byte(`{"step_index":0}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Empty PATH guarantees zero git / gentle-ai subprocesses can execute.
	t.Setenv("PATH", "")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "scope-zero-subproc")

	cases := []struct {
		name       string
		dir        string
		wantBranch string
		wantPct    int
	}{
		{name: "standard_repo", dir: mainRepo, wantBranch: "feat/zero-subproc", wantPct: 28},
		{name: "linked_worktree", dir: worktreeDir, wantBranch: "feat/wt-branch", wantPct: 44},
		{name: "detached_head", dir: detachedRepo, wantBranch: wantDetachedSHA, wantPct: 61},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{
				"model": {"id": "gemini-4-hydrogen-high"},
				"context_window": {"used_percentage": ` + strings.TrimSpace(jsonNumberString(tc.wantPct)) + `},
				"session_id": "` + convID + `",
				"transcript_path": "` + filepath.ToSlash(tPath) + `",
				"workspace": {"current_dir": "` + filepath.ToSlash(tc.dir) + `"}
			}`

			var out bytes.Buffer
			if err := RunStatuslineCLI([]string{"--json"}, strings.NewReader(payload), &out); err != nil {
				t.Fatalf("RunStatuslineCLI(%s) failed: %v", tc.name, err)
			}

			var data StatuslineData
			if err := json.Unmarshal(out.Bytes(), &data); err != nil {
				t.Fatalf("invalid JSON output %q: %v", out.String(), err)
			}
			if data.Branch != tc.wantBranch {
				t.Errorf("Branch = %q, want %q", data.Branch, tc.wantBranch)
			}
			if data.Mode != "organic" {
				t.Errorf("Mode = %q, want organic", data.Mode)
			}
			if data.RDDStatus == "" {
				t.Errorf("expected non-empty RDDStatus, got empty")
			}

			st, err := telemetry.LoadSessionState(tc.dir, convID)
			if err != nil {
				t.Fatalf("LoadSessionState failed: %v", err)
			}
			if st.Session.ActiveModel != "gemini-4-hydrogen-high" || st.Session.ContextPct != tc.wantPct {
				t.Errorf("mirrored statusline mismatch: %+v", st.Session)
			}
			if st.Session.ConversationID != convID || st.Session.TranscriptPath != filepath.Clean(tPath) {
				t.Errorf("mirrored transcript metadata mismatch: %+v", st.Session)
			}
			boundConv, found := telemetry.ResolveScopeConversation("scope-zero-subproc", tc.dir)
			if !found || boundConv != convID {
				t.Errorf("ResolveScopeConversation = (%q, %v), want (%q, true)", boundConv, found, convID)
			}
		})
	}
}

func jsonNumberString(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestRenderStatuslineStaleWarningColor(t *testing.T) {
	data := StatuslineData{
		Mode:       "organic",
		Branch:     "feat/demo",
		ContextPct: -1,
		RDDStatus:  "stale",
	}
	plain := renderStatusline(data, false)
	if !strings.Contains(plain, "RDD stale") {
		t.Fatalf("plain statusline missing 'RDD stale': %q", plain)
	}
	colored := renderStatusline(data, true)
	want := cliout.Style("stale", cliout.Amber, true)
	if !strings.Contains(colored, want) {
		t.Fatalf("colored statusline expected amber stale (%q), got %q", want, colored)
	}
	if strings.Contains(colored, cliout.Style("stale", cliout.Green, true)) {
		t.Fatalf("stale statusline must never render green: %q", colored)
	}
}

func seedNativeRDDReceipt(t *testing.T, repoDir, lineageID, status, headSHA string, committedOnly bool) {
	t.Helper()
	rdir := filepath.Join(repoDir, ".git", "gentle-odd", "receipts")
	if err := os.MkdirAll(rdir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		"backend":          "native",
		"lineage_id":       lineageID,
		"created_at":       time.Now().UTC().Format(time.RFC3339),
		"status":           status,
		"head_sha":         headSHA,
		"committed_only":   committedOnly,
		"candidate_sha256": "deadbeef",
		"lenses":           []string{"review-risk"},
		"lenses_reason":    "test",
		"recorded_lenses":  map[string]any{},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rdir, lineageID+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveFastRDDStatus_UsesVerdictCacheAndRespectsOff(t *testing.T) {
	isolateStatuslineEnv(t)
	repoDir := initTestGitRepoForStatusline(t, "feat/sync")

	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD failed: %v", err)
	}
	headSHA := strings.TrimSpace(string(out))

	// Seed prior-HEAD acknowledged receipt so rdd.FastStatus reports "stale" for current HEAD.
	seedNativeRDDReceipt(t, repoDir, "lin-0000000000000001", "acknowledged", "1111111111111111111111111111111111111111", true)

	// 1. Cached verdict matching current HEAD overrides stale fast status.
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA:   headSHA,
		Status:    "up to date",
		Tier:      "low",
		ReviewDue: false,
	}); err != nil {
		t.Fatalf("SaveRDDVerdict failed: %v", err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "up to date" {
		t.Fatalf("resolveFastRDDStatus (cache hit) = %q, want %q", got, "up to date")
	}

	// 2. When HEAD advances past cached verdict, cache is ignored and falls back to FastStatus/stale.
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA: "0000000000000000000000000000000000000000",
		Status:  "up to date",
	}); err != nil {
		t.Fatalf("SaveRDDVerdict stale failed: %v", err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "stale" {
		t.Fatalf("expected stale cache for old HEAD to fall back to 'stale', got %q", got)
	}

	// 3. RDD mode off takes precedence over cached verdict.
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA: headSHA,
		Status:  "up to date",
	}); err != nil {
		t.Fatalf("SaveRDDVerdict failed: %v", err)
	}
	cfgDir := filepath.Join(repoDir, ".git", "gentle-odd")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "rdd-mode.json"), []byte(`{"mode":"off"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "off" {
		t.Fatalf("resolveFastRDDStatus (mode off) = %q, want %q", got, "off")
	}
}

func TestResolveFastRDDStatus_LiveReceiptsOverrideCache(t *testing.T) {
	liveStatuses := []string{
		"correction_required",
		"escalated",
		"frozen",
		"approved",
		"acknowledged",
	}
	for _, st := range liveStatuses {
		t.Run(st, func(t *testing.T) {
			isolateStatuslineEnv(t)
			repoDir := initTestGitRepoForStatusline(t, "feat/live-precedence")
			cmd := exec.Command("git", "rev-parse", "HEAD")
			cmd.Dir = repoDir
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			headSHA := strings.TrimSpace(string(out))

			seedNativeRDDReceipt(t, repoDir, "lin-1111111111111111", st, headSHA, true)
			if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
				HeadSHA:   headSHA,
				Status:    "up to date",
				UpdatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}

			got := resolveFastRDDStatus(repoDir)
			if got != st {
				t.Fatalf("resolveFastRDDStatus with live %q receipt = %q, want %q (cached 'up to date' must not shadow live receipt)", st, got, st)
			}
		})
	}
}

func TestResolveFastRDDStatus_CacheTTLExpiration(t *testing.T) {
	isolateStatuslineEnv(t)
	repoDir := initTestGitRepoForStatusline(t, "feat/ttl")
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	headSHA := strings.TrimSpace(string(out))

	seedNativeRDDReceipt(t, repoDir, "lin-2222222222222222", "acknowledged", "1111111111111111111111111111111111111111", true)

	// Expired (>5m old) cache must be ignored and fall back to "stale".
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA:   headSHA,
		Status:    "up to date",
		UpdatedAt: time.Now().UTC().Add(-6 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "stale" {
		t.Fatalf("resolveFastRDDStatus (expired 6m cache) = %q, want %q", got, "stale")
	}

	// Future clock skew (>1m ahead) cache must be ignored and fall back to "stale".
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA:   headSHA,
		Status:    "up to date",
		UpdatedAt: time.Now().UTC().Add(2 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "stale" {
		t.Fatalf("resolveFastRDDStatus (future +2m cache) = %q, want %q", got, "stale")
	}

	// Fresh (4m old) cache is accepted.
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA:   headSHA,
		Status:    "up to date",
		UpdatedAt: time.Now().UTC().Add(-4 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "up to date" {
		t.Fatalf("resolveFastRDDStatus (fresh 4m cache) = %q, want %q", got, "up to date")
	}
}

func TestResolveFastRDDStatus_TrackedDirtyGuard(t *testing.T) {
	isolateStatuslineEnv(t)
	repoDir := initTestGitRepoForStatusline(t, "feat/dirty-guard")
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	headSHA := strings.TrimSpace(string(out))

	seedNativeRDDReceipt(t, repoDir, "lin-3333333333333333", "acknowledged", "1111111111111111111111111111111111111111", true)
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA:   headSHA,
		Status:    "up to date",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Untracked-only file must still allow cached "up to date" verdict.
	mcpDir := filepath.Join(repoDir, ".playwright-mcp")
	if err := os.MkdirAll(mcpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mcpDir, "trace.log"), []byte("noise\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "up to date" {
		t.Fatalf("resolveFastRDDStatus (untracked only) = %q, want %q", got, "up to date")
	}

	// Tracked modified file must invalidate cached "up to date" verdict and fall back to "stale".
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("modified\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveFastRDDStatus(repoDir); got != "stale" {
		t.Fatalf("resolveFastRDDStatus (tracked dirty) = %q, want %q", got, "stale")
	}

	// defaultStatuslineHasTrackedDirty must fail closed (true) on git errors (non-git directory).
	if !defaultStatuslineHasTrackedDirty(t.TempDir()) {
		t.Fatalf("defaultStatuslineHasTrackedDirty on non-git dir returned false, want true (fail closed)")
	}

	// Injected statuslineTrackedDirtyFn and statuslineNowFn are respected cleanly under statuslineProbeMu.
	statuslineProbeMu.Lock()
	origNow := statuslineNowFn
	origDirty := statuslineTrackedDirtyFn
	statuslineNowFn = func() time.Time { return time.Now().UTC() }
	statuslineTrackedDirtyFn = func(string) bool { return false }
	statuslineProbeMu.Unlock()
	t.Cleanup(func() {
		statuslineProbeMu.Lock()
		statuslineNowFn = origNow
		statuslineTrackedDirtyFn = origDirty
		statuslineProbeMu.Unlock()
	})
	if got := resolveFastRDDStatus(repoDir); got != "up to date" {
		t.Fatalf("resolveFastRDDStatus with clean injected probe = %q, want %q", got, "up to date")
	}
	statuslineProbeMu.Lock()
	statuslineTrackedDirtyFn = func(string) bool { return true }
	statuslineProbeMu.Unlock()
	if got := resolveFastRDDStatus(repoDir); got != "stale" {
		t.Fatalf("resolveFastRDDStatus with dirty injected probe = %q, want %q", got, "stale")
	}
}

func TestRunStatuslineCLI_SpanishAndLangPrecedence(t *testing.T) {
	isolateStatuslineEnv(t)
	repoDir := initTestGitRepoForStatusline(t, "feat/i18n")
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = repoDir
	outSHA, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	headSHA := strings.TrimSpace(string(outSHA))
	seedNativeRDDReceipt(t, repoDir, "lin-4444444444444444", "acknowledged", "1111111111111111111111111111111111111111", true)
	if err := telemetry.SaveRDDVerdict(repoDir, telemetry.RDDVerdict{
		HeadSHA: headSHA,
		Status:  "up to date",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Persisted ui-prefs.json -> es
	if err := telemetry.SaveUILang("es"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	payload := `{"workspace":{"current_dir":"` + filepath.ToSlash(repoDir) + `"},"context_pct":20}`
	if err := RunStatuslineCLI([]string{"--no-color"}, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("RunStatuslineCLI (saved es) failed: %v", err)
	}
	if !strings.Contains(out.String(), "RDD al día") {
		t.Fatalf("expected 'RDD al día' from saved ui-prefs.json, got %q", out.String())
	}

	// 2. --lang en overrides saved es
	out.Reset()
	if err := RunStatuslineCLI([]string{"--no-color", "--lang", "en"}, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("RunStatuslineCLI (--lang en) failed: %v", err)
	}
	if !strings.Contains(out.String(), "RDD up to date") {
		t.Fatalf("expected 'RDD up to date' with --lang en, got %q", out.String())
	}

	// 3. GENTLE_ODD_LANG=es overrides saved en
	if err := telemetry.SaveUILang("en"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_LANG", "es")
	out.Reset()
	if err := RunStatuslineCLI([]string{"--json"}, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("RunStatuslineCLI (env es --json) failed: %v", err)
	}
	var data StatuslineData
	if err := json.Unmarshal(out.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data.Lang != "es" || data.RDDStatus != "up to date" || data.RDDLabel != "al día" {
		t.Fatalf("unexpected JSON statusline data: %+v", data)
	}
	if !strings.Contains(data.Rendered, "RDD al día") {
		t.Fatalf("expected Rendered to contain 'RDD al día', got %q", data.Rendered)
	}

	// 4. All Spanish and English badge colors
	esCases := []struct {
		raw   string
		label string
		color string
	}{
		{"up to date", "al día", cliout.Green},
		{"acknowledged", "confirmada", cliout.Green},
		{"approved", "aprobada", cliout.Green},
		{"frozen", "en curso", cliout.Amber},
		{"review_due", "revisión pendiente", cliout.Amber},
		{"stale", "cambios nuevos", cliout.Amber},
		{"correction_required", "requiere corrección", cliout.Red},
		{"escalated", "escalada", cliout.Red},
		{"off", "desactivada", cliout.Dim},
		{"unavailable", "no disponible", cliout.Dim},
	}
	for _, tc := range esCases {
		got := formatStatuslineRDDBadgeForLang(tc.raw, LangES, true)
		want := cliout.Style(tc.label, tc.color, true)
		if got != want {
			t.Errorf("ES badge(%q) = %q, want %q", tc.raw, got, want)
		}
	}

	// EN colors for up to date (Green) and review_due/stale (Amber)
	if got := formatStatuslineRDDBadgeForLang("up to date", LangEN, true); got != cliout.Style("up to date", cliout.Green, true) {
		t.Errorf("EN badge(up to date) = %q, want green", got)
	}
	if got := formatStatuslineRDDBadgeForLang("review_due", LangEN, true); got != cliout.Style("review due", cliout.Amber, true) {
		t.Errorf("EN badge(review_due) = %q, want amber 'review due'", got)
	}
	if got := formatStatuslineRDDBadgeForLang("stale", LangEN, true); got != cliout.Style("stale", cliout.Amber, true) {
		t.Errorf("EN badge(stale) = %q, want amber 'stale'", got)
	}
}
