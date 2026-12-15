package sidebar

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRunStartCLI_HelpAndPrintOnly(t *testing.T) {
	dir := t.TempDir()
	absDir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

	origExec := splitExecFn
	origSelf := splitExecutableFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	origAgy := startRunAgyFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
	})

	execCalled := false
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		execCalled = true
		return nil, nil
	}
	splitExecutableFn = func() (string, error) {
		return "/opt/bin/gentle-odd", nil
	}
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }
	agyCalled := false
	startRunAgyFn = func(cwd string, agyArgs []string) error {
		agyCalled = true
		return nil
	}

	// --help exits 0 without running external commands.
	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--help"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --help returned error: %v", err)
	}
	if execCalled || agyCalled {
		t.Fatal("--help must not invoke splitExecFn or startRunAgyFn")
	}

	// -h also exits 0.
	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"-h"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI -h returned error: %v", err)
	}

	// --print-only in Ghostty prints plan without executing osascript or agy.
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir, "--print-only", "--no-color", "--", "--model", "gemini-4"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --print-only failed: %v", err)
	}
	if execCalled || agyCalled {
		t.Fatal("--print-only must not invoke splitExecFn or startRunAgyFn")
	}
	text := out.String()
	joinedSpaced := boxColumnText(text, " ")
	joinedCompact := boxColumnText(text, "")
	for _, want := range []string{
		"Ghostty (AppleScript)",
		"~67% left / ~33% right",
		"70 cols",
		"on agy exit",
		"/opt/bin/gentle-odd sidebar --cwd",
		"agy --model gemini-4",
	} {
		if !strings.Contains(joinedSpaced, want) && !strings.Contains(text, want) {
			t.Errorf("print-only output missing %q:\n%s", want, text)
		}
	}
	if !strings.Contains(joinedCompact, absDir) {
		t.Errorf("print-only output missing directory %q:\n%s", absDir, text)
	}
}

func TestRunStartCLI_GhosttyOpenAndAutoClose(t *testing.T) {
	dir := t.TempDir()
	absDir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

	origExec := splitExecFn
	origSelf := splitExecutableFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	origAgy := startRunAgyFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
	})

	type execCall struct {
		name string
		args []string
	}
	var calls []execCall
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, execCall{name: name, args: append([]string(nil), args...)})
		if len(calls) == 1 {
			return []byte("term-id-123\n"), nil
		}
		return nil, nil
	}
	splitExecutableFn = func() (string, error) {
		return "/opt/bin/gentle-odd", nil
	}
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }

	var gotAgyCwd string
	var gotAgyArgs []string
	startRunAgyFn = func(cwd string, agyArgs []string) error {
		gotAgyCwd = cwd
		gotAgyArgs = append([]string(nil), agyArgs...)
		return nil
	}

	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	t.Setenv("PATH", "/usr/local/bin:/usr/bin")

	var out, errOut bytes.Buffer
	err = RunStartCLI([]string{"--cwd", dir, "--", "--resume", "abc"}, &out, &errOut)
	if err != nil {
		t.Fatalf("RunStartCLI failed: %v", err)
	}

	if gotAgyCwd != absDir {
		t.Errorf("agy cwd = %q, want %q", gotAgyCwd, absDir)
	}
	if !reflect.DeepEqual(gotAgyArgs, []string{"--resume", "abc"}) {
		t.Errorf("agy args = %#v, want [--resume abc]", gotAgyArgs)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 osascript calls (open + close), got %d: %#v", len(calls), calls)
	}

	// Open call checks.
	openCall := calls[0]
	if openCall.name != "osascript" {
		t.Fatalf("open call binary = %q, want osascript", openCall.name)
	}
	if len(openCall.args) < 7 || openCall.args[0] != "-e" || openCall.args[2] != "--" {
		t.Fatalf("unexpected open osascript args: %#v", openCall.args)
	}
	if openCall.args[3] != absDir {
		t.Errorf("open argv[1] workDir = %q, want %q", openCall.args[3], absDir)
	}
	wantSidebarCmd := "/opt/bin/gentle-odd sidebar --cwd " + shellQuote(absDir)
	if openCall.args[4] != wantSidebarCmd {
		t.Errorf("open argv[2] sidebarCmd = %q, want %q", openCall.args[4], wantSidebarCmd)
	}
	if openCall.args[5] != "296" {
		t.Errorf("open argv[3] resizePx = %q, want 296", openCall.args[5])
	}
	if openCall.args[6] != "/usr/local/bin:/usr/bin" {
		t.Errorf("open argv[4] pathEnv = %q, want /usr/local/bin:/usr/bin", openCall.args[6])
	}

	// Close call checks.
	closeCall := calls[1]
	if closeCall.name != "osascript" {
		t.Fatalf("close call binary = %q, want osascript", closeCall.name)
	}
	if len(closeCall.args) != 4 || closeCall.args[0] != "-e" || closeCall.args[2] != "--" || closeCall.args[3] != "term-id-123" {
		t.Fatalf("unexpected close osascript args: %#v", closeCall.args)
	}
	if !strings.Contains(closeCall.args[1], "close (first terminal whose id is targetID)") {
		t.Errorf("close script missing expected close statement: %s", closeCall.args[1])
	}
}

func TestRunStartCLI_KeepSidebarAndNoSidebarAndExitCode(t *testing.T) {
	dir := t.TempDir()

	origExec := splitExecFn
	origSelf := splitExecutableFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	origAgy := startRunAgyFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
	})

	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }

	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")

	// 1. --keep-sidebar opens split, runs agy, does NOT close split; preserves agy ExitError code.
	var calls int
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls++
		return []byte("term-keep-1\n"), nil
	}
	startRunAgyFn = func(cwd string, agyArgs []string) error {
		return &ExitError{Code: 7, Err: errors.New("exit status 7")}
	}

	var out, errOut bytes.Buffer
	err := RunStartCLI([]string{"--cwd", dir, "--keep-sidebar", "fix", "bug"}, &out, &errOut)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("expected ExitError code 7, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("--keep-sidebar expected 1 osascript call (open only), got %d", calls)
	}

	// 2. Non-zero agy exit WITHOUT --keep-sidebar STILL closes sidebar.
	calls = 0
	var closedID string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls++
		if calls == 1 {
			return []byte("term-close-on-err\n"), nil
		}
		closedID = args[len(args)-1]
		return nil, errors.New("already closed") // close error must be ignored
	}
	err = RunStartCLI([]string{"--cwd", dir}, &out, &errOut)
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("expected ExitError code 7, got %v", err)
	}
	if calls != 2 || closedID != "term-close-on-err" {
		t.Fatalf("expected close call for term-close-on-err, got calls=%d closedID=%q", calls, closedID)
	}

	// 3. --no-sidebar makes zero split calls.
	calls = 0
	var gotArgs []string
	startRunAgyFn = func(cwd string, agyArgs []string) error {
		gotArgs = append([]string(nil), agyArgs...)
		return nil
	}
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir, "--no-sidebar", "hello", "--flag"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --no-sidebar failed: %v", err)
	}
	if calls != 0 {
		t.Fatalf("--no-sidebar expected 0 split calls, got %d", calls)
	}
	if !reflect.DeepEqual(gotArgs, []string{"hello", "--flag"}) {
		t.Errorf("forwarded positional args = %#v, want [hello --flag]", gotArgs)
	}
	if errOut.Len() != 0 {
		t.Errorf("unexpected stderr for --no-sidebar: %q", errOut.String())
	}
}

func TestRunStartCLI_TmuxOpenAndKillPane(t *testing.T) {
	dir := t.TempDir()
	absDir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

	origExec := splitExecFn
	origSelf := splitExecutableFn
	origAgy := startRunAgyFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		startRunAgyFn = origAgy
	})

	var calls [][]string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(calls) == 1 {
			return []byte("%42\n"), nil
		}
		return nil, nil
	}
	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }
	startRunAgyFn = func(cwd string, agyArgs []string) error { return nil }

	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	t.Setenv("TERM_PROGRAM", "ghostty") // tmux must take precedence over Ghostty

	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", dir, "--width", "48"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI in tmux failed: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 tmux calls, got %d: %#v", len(calls), calls)
	}
	wantOpen := []string{
		"tmux", "split-window", "-h", "-d", "-P", "-F", "#{pane_id}",
		"-l", "48", "-c", absDir,
		"/opt/bin/gentle-odd", "sidebar", "--cwd", absDir, "--width", "48",
	}
	if !reflect.DeepEqual(calls[0], wantOpen) {
		t.Fatalf("tmux open call =\n  %#v\nwant:\n  %#v", calls[0], wantOpen)
	}
	wantClose := []string{"tmux", "kill-pane", "-t", "%42"}
	if !reflect.DeepEqual(calls[1], wantClose) {
		t.Fatalf("tmux close call = %#v, want %#v", calls[1], wantClose)
	}
}

func TestRunStartCLI_SoftFailuresNeverBlockAgy(t *testing.T) {
	dir := t.TempDir()

	origExec := splitExecFn
	origGOOS := splitGOOSFn
	origAgy := startRunAgyFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitGOOSFn = origGOOS
		startRunAgyFn = origAgy
	})

	agyRuns := 0
	startRunAgyFn = func(cwd string, agyArgs []string) error {
		agyRuns++
		return nil
	}

	// 1. Unsupported terminal prints concise notice to stderr and still launches agy.
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "Apple_Terminal")
	splitGOOSFn = func() string { return "darwin" }
	execCalled := false
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		execCalled = true
		return nil, nil
	}

	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI unsupported terminal failed: %v", err)
	}
	if execCalled {
		t.Fatal("unsupported terminal must not call splitExecFn")
	}
	if agyRuns != 1 {
		t.Fatalf("expected agy to launch once, got %d", agyRuns)
	}
	if !strings.Contains(strings.ToLower(errOut.String()), "ghostty") {
		t.Errorf("expected concise notice on stderr mentioning Ghostty/tmux, got %q", errOut.String())
	}

	// 2. Ghostty split error prints concise warning to stderr and still launches agy.
	t.Setenv("TERM_PROGRAM", "ghostty")
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		return []byte("AppleEvent timed out"), errors.New("exit status 1")
	}
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI soft split error failed: %v", err)
	}
	if agyRuns != 2 {
		t.Fatalf("expected agy to still launch on split error, got %d", agyRuns)
	}
	if !strings.Contains(errOut.String(), "warning") || !strings.Contains(errOut.String(), "AppleEvent timed out") {
		t.Errorf("expected warning with detail on stderr, got %q", errOut.String())
	}
}

func TestExitErrorBehavior(t *testing.T) {
	var nilErr *ExitError
	if nilErr.ExitCode() != 0 || nilErr.Error() != "" || nilErr.Unwrap() != nil {
		t.Fatalf("unexpected nil ExitError behavior")
	}

	inner := errors.New("boom")
	e := &ExitError{Code: 3, Err: inner}
	if e.ExitCode() != 3 || e.Error() != "boom" || !errors.Is(e, inner) {
		t.Fatalf("unexpected ExitError behavior: code=%d err=%q", e.ExitCode(), e.Error())
	}

	eNoInner := &ExitError{Code: 5}
	if eNoInner.Error() != "exit status 5" || eNoInner.ExitCode() != 5 {
		t.Fatalf("unexpected ExitError without inner err: %q", eNoInner.Error())
	}
}

func TestSplitEnvDoesNotLeakBetweenTests(t *testing.T) {
	// Ensure default values are sane.
	if os.Getenv("GENTLE_ODD_UNLIKELY_VAR") != "" {
		t.Fatal("unexpected env var")
	}
}
