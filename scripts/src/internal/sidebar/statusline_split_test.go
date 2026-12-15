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
	var vals []string
	for _, line := range strings.Split(cliout.StripANSI(box), "\n") {
		if !strings.HasPrefix(line, "│ ") {
			continue
		}
		cols := strings.Split(line, "│")
		if len(cols) < 4 {
			continue
		}
		vals = append(vals, strings.TrimSpace(cols[2]))
	}
	return strings.Join(vals, joinSep)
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
	t.Setenv("TERM_PROGRAM", " Ghostty ")
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin")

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
	t.Setenv("TERM_PROGRAM", "ghostty")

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
	if !strings.Contains(boxColumnText(out.String(), ""), "my '\\''weird'\\'' dir") {
		t.Errorf("expected shell-quoted directory in --print-only output:\n%s", out.String())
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

	live, err := telemetry.LoadRepoState(repoDir)
	if err != nil {
		t.Fatalf("LoadRepoState failed: %v", err)
	}
	if live.Session.ConversationID != convID {
		t.Errorf("Session.ConversationID = %q, want %q", live.Session.ConversationID, convID)
	}
	if live.Session.TranscriptPath != filepath.Clean(tPath) {
		t.Errorf("Session.TranscriptPath = %q, want %q", live.Session.TranscriptPath, filepath.Clean(tPath))
	}
}
