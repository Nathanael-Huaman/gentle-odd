package sidebar

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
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
	origScope := startNewScopeIDFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
		startNewScopeIDFn = origScope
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
	startNewScopeIDFn = func() string { return "scope-test0001" }
	agyCalled := false
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		agyCalled = true
		return nil
	}

	// --help exits 0, writes usage to stderr, and runs no external commands.
	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--help"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --help returned error: %v", err)
	}
	if execCalled || agyCalled {
		t.Fatal("--help must not invoke splitExecFn or startRunAgyFn")
	}
	if out.Len() != 0 {
		t.Errorf("expected empty stdout for --help, got %q", out.String())
	}
	for _, want := range []string{"Usage: gentle-odd start", "Ghostty right sidebar width ratio percentage"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("--help stderr missing %q:\n%s", want, errOut.String())
		}
	}

	// -h also exits 0 and writes usage to stderr.
	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"-h"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI -h returned error: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("expected empty stdout for -h, got %q", out.String())
	}
	if !strings.Contains(errOut.String(), "Usage: gentle-odd start") {
		t.Errorf("-h stderr missing usage:\n%s", errOut.String())
	}

	// --print-only in Ghostty prints plan without executing osascript or agy.
	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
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

	// --print-only with --keep-sidebar in Ghostty.
	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir, "--keep-sidebar", "--print-only", "--no-color"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --keep-sidebar --print-only failed: %v", err)
	}
	if !strings.Contains(boxColumnText(out.String(), " "), "no (--keep-sidebar)") {
		t.Errorf("expected Auto-close no (--keep-sidebar) in plan:\n%s", out.String())
	}

	// Non-ghostty backends must not probe terminal cols via splitTermColsFn.
	splitTermColsFn = func() int {
		t.Fatal("splitTermColsFn must not be called for non-ghostty backend")
		return 0
	}

	// --print-only in tmux.
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	t.Setenv("TERM_PROGRAM", "")
	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir, "--width", "50", "--print-only", "--no-color"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI tmux --print-only failed: %v", err)
	}
	tmuxJoined := boxColumnText(out.String(), " ")
	for _, want := range []string{"tmux", "50 cols", "on agy exit", "--width 50"} {
		if !strings.Contains(tmuxJoined, want) {
			t.Errorf("tmux print-only output missing %q:\n%s", want, out.String())
		}
	}

	// --print-only with --no-sidebar.
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir, "--no-sidebar", "--print-only", "--no-color"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --no-sidebar --print-only failed: %v", err)
	}
	noSidebarJoined := boxColumnText(out.String(), " ")
	for _, want := range []string{"none (--no-sidebar)", "no sidebar", "n/a", "disabled (--no-sidebar)"} {
		if !strings.Contains(noSidebarJoined, want) {
			t.Errorf("--no-sidebar print-only output missing %q:\n%s", want, out.String())
		}
	}

	// --print-only in unsupported terminal.
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "Apple_Terminal")
	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir, "--print-only", "--no-color"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI unsupported --print-only failed: %v", err)
	}
	unsupportedJoined := boxColumnText(out.String(), " ")
	for _, want := range []string{"unsupported (agy only)", "no sidebar", "n/a"} {
		if !strings.Contains(unsupportedJoined, want) {
			t.Errorf("unsupported print-only output missing %q:\n%s", want, out.String())
		}
	}
	if execCalled || agyCalled {
		t.Fatal("--print-only variants must not invoke splitExecFn or startRunAgyFn")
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
	origScope := startNewScopeIDFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
		startNewScopeIDFn = origScope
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
	startNewScopeIDFn = func() string { return "scope-ghostty-1" }

	var gotAgyCwd string
	var gotAgyArgs []string
	var gotScopeID string
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		gotAgyCwd = cwd
		gotAgyArgs = append([]string(nil), agyArgs...)
		gotScopeID = scopeID
		return nil
	}

	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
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
	if gotScopeID != "scope-ghostty-1" {
		t.Errorf("scopeID = %q, want scope-ghostty-1", gotScopeID)
	}
	wantSidebarCmd := "/opt/bin/gentle-odd sidebar --cwd " + shellQuote(absDir) + " --scope scope-ghostty-1"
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
	origScope := startNewScopeIDFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
		startNewScopeIDFn = origScope
	})

	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }
	startNewScopeIDFn = func() string { return "scope-herdr-1" }

	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "ghostty")

	// 1. --keep-sidebar opens split, runs agy, does NOT close split; preserves agy ExitError code.
	var calls int
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls++
		return []byte("term-keep-1\n"), nil
	}
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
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
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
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
	origScope := startNewScopeIDFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		startRunAgyFn = origAgy
		startNewScopeIDFn = origScope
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
	startNewScopeIDFn = func() string { return "scope-tmux-1" }
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error { return nil }

	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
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
		"/opt/bin/gentle-odd", "sidebar", "--cwd", absDir, "--width", "48", "--scope", "scope-tmux-1",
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
	origCols := splitTermColsFn
	origAgy := startRunAgyFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
	})

	splitTermColsFn = func() int { return 214 }

	agyRuns := 0
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		agyRuns++
		return nil
	}

	// 1. Unsupported terminal prints concise notice to stderr and still launches agy.
	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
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

	// 3. tmux split error prints concise warning to stderr and still launches agy.
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	t.Setenv("TERM_PROGRAM", "")
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		return []byte("no space for new pane"), errors.New("exit status 1")
	}
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI soft tmux split error failed: %v", err)
	}
	if agyRuns != 3 {
		t.Fatalf("expected agy to still launch on tmux split error, got %d", agyRuns)
	}
	if !strings.Contains(errOut.String(), "warning") || !strings.Contains(errOut.String(), "no space for new pane") {
		t.Errorf("expected tmux warning with detail on stderr, got %q", errOut.String())
	}
}

func TestRunStartCLI_TmuxKeepSidebarAndEmptyIDsSuppressClose(t *testing.T) {
	dir := t.TempDir()

	origExec := splitExecFn
	origSelf := splitExecutableFn
	origGOOS := splitGOOSFn
	origCols := splitTermColsFn
	origAgy := startRunAgyFn
	origScope := startNewScopeIDFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
		startNewScopeIDFn = origScope
	})

	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }
	startNewScopeIDFn = func() string { return "scope-herdr-1" }
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error { return nil }

	// 1. tmux --keep-sidebar opens pane and skips kill-pane.
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "")
	var calls int
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		calls++
		return []byte("%77\n"), nil
	}
	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", dir, "--keep-sidebar"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI tmux --keep-sidebar failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("tmux --keep-sidebar expected 1 split call, got %d", calls)
	}

	// 2. Empty and whitespace-only tmux paneID suppress kill-pane.
	for _, rawID := range []string{"", "  \n\t "} {
		calls = 0
		splitExecFn = func(name string, args ...string) ([]byte, error) {
			calls++
			return []byte(rawID), nil
		}
		if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
			t.Fatalf("RunStartCLI tmux empty paneID failed: %v", err)
		}
		if calls != 1 {
			t.Fatalf("empty/whitespace tmux paneID %q expected 1 split call (no close), got %d", rawID, calls)
		}
	}

	// 3. Empty and whitespace-only Ghostty termID suppress closeGhosttyTerminal.
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	for _, rawID := range []string{"", "  \n\t "} {
		calls = 0
		splitExecFn = func(name string, args ...string) ([]byte, error) {
			calls++
			return []byte(rawID), nil
		}
		if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
			t.Fatalf("RunStartCLI ghostty empty termID failed: %v", err)
		}
		if calls != 1 {
			t.Fatalf("empty/whitespace ghostty termID %q expected 1 split call (no close), got %d", rawID, calls)
		}
	}
}

func TestRunStartCLI_InvalidFlagsAndQuoting(t *testing.T) {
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
		return []byte("term-1\n"), nil
	}
	agyCalled := false
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		agyCalled = true
		return nil
	}

	for _, badArgs := range [][]string{
		{"--unknown"},
		{"--width", "abc"},
		{"--ratio", "xyz"},
	} {
		var out, errOut bytes.Buffer
		err := RunStartCLI(badArgs, &out, &errOut)
		if err == nil {
			t.Fatalf("expected error for invalid flags %v", badArgs)
		}
		if errOut.Len() == 0 {
			t.Errorf("expected flag parse message on stderr for %v", badArgs)
		}
		if execCalled || agyCalled {
			t.Fatalf("invalid flags %v must not invoke splitExecFn or startRunAgyFn", badArgs)
		}
	}

	// Spaces and single quotes in --cwd and selfBin.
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
	origScopeQ := startNewScopeIDFn
	startNewScopeIDFn = func() string { return "scope-q '1'" }
	t.Cleanup(func() { startNewScopeIDFn = origScopeQ })

	var gotOpenArgs []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		if len(gotOpenArgs) == 0 {
			gotOpenArgs = append([]string(nil), args...)
			return []byte("term-quoted\n"), nil
		}
		return nil, nil
	}
	var gotAgyCwd string
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		gotAgyCwd = cwd
		return nil
	}

	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", quotedDir}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI with quoted cwd/selfBin failed: %v", err)
	}
	if gotAgyCwd != absQuotedDir {
		t.Errorf("agy cwd = %q, want %q", gotAgyCwd, absQuotedDir)
	}
	if len(gotOpenArgs) < 5 || gotOpenArgs[3] != absQuotedDir {
		t.Fatalf("expected argv[1] = %q, got %#v", absQuotedDir, gotOpenArgs)
	}
	wantSidebar := shellQuote(selfBin) + " sidebar --cwd " + shellQuote(absQuotedDir) + " --scope " + shellQuote("scope-q '1'")
	if gotOpenArgs[4] != wantSidebar {
		t.Errorf("sidebarCmd = %q, want %q", gotOpenArgs[4], wantSidebar)
	}
}

func TestDefaultStartRunAgy(t *testing.T) {
	t.Run("resolves_bin_cwd_and_args", func(t *testing.T) {
		dir := t.TempDir()
		workDir := filepath.Join(dir, "work dir")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		recordFile := filepath.Join(dir, "record.txt")
		scriptPath := filepath.Join(dir, "fake-agy")
		script := "#!/bin/sh\n{\n  pwd -P\n  for a in \"$@\"; do printf '%s\\n' \"$a\"; done\n} > " + shellQuote(recordFile) + "\nexit 0\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GENTLE_ODD_AGY_BIN", scriptPath)
		if err := defaultStartRunAgy(workDir, []string{"--flag", "two words", "o'ne"}, ""); err != nil {
			t.Fatalf("defaultStartRunAgy failed: %v", err)
		}

		data, err := os.ReadFile(recordFile)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		if len(lines) != 4 {
			t.Fatalf("recorded lines = %#v, want 4 lines (pwd + 3 args)", lines)
		}
		wantDir, err := filepath.EvalSymlinks(workDir)
		if err != nil {
			t.Fatal(err)
		}
		if lines[0] != wantDir {
			t.Errorf("child pwd = %q, want %q", lines[0], wantDir)
		}
		if !reflect.DeepEqual(lines[1:], []string{"--flag", "two words", "o'ne"}) {
			t.Errorf("forwarded args = %#v, want [--flag two words o'ne]", lines[1:])
		}
	})

	t.Run("injects_and_replaces_GENTLE_ODD_SESSION_SCOPE", func(t *testing.T) {
		dir := t.TempDir()
		envFile := filepath.Join(dir, "env.txt")
		scriptPath := filepath.Join(dir, "env-agy")
		script := "#!/bin/sh\nenv | grep '^GENTLE_ODD_SESSION_SCOPE=' > " + shellQuote(envFile) + "\nexit 0\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GENTLE_ODD_AGY_BIN", scriptPath)
		t.Setenv("GENTLE_ODD_SESSION_SCOPE", "stale-outer-scope")

		if err := defaultStartRunAgy(dir, nil, "scope-fresh-9999"); err != nil {
			t.Fatalf("defaultStartRunAgy failed: %v", err)
		}
		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(data)); got != "GENTLE_ODD_SESSION_SCOPE=scope-fresh-9999" {
			t.Fatalf("child env = %q, want GENTLE_ODD_SESSION_SCOPE=scope-fresh-9999", got)
		}
	})

	t.Run("nonzero_exit_wrapped_in_ExitError", func(t *testing.T) {
		dir := t.TempDir()
		scriptPath := filepath.Join(dir, "fail-agy")
		if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\nexit 9\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GENTLE_ODD_AGY_BIN", scriptPath)
		err := defaultStartRunAgy(dir, nil, "")
		var exitErr *ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 9 {
			t.Fatalf("expected *ExitError with code 9, got %v", err)
		}
	})

	t.Run("signal_terminated_child_returns_128_plus_sig", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("GENTLE_ODD_AGY_BIN", "/bin/sh")
		err := defaultStartRunAgy(dir, []string{"-c", "kill -TERM $$"}, "")
		var exitErr *ExitError
		wantCode := 128 + int(syscall.SIGTERM)
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != wantCode {
			t.Fatalf("expected *ExitError with code %d, got %v", wantCode, err)
		}
	})

	t.Run("missing_binary_returns_non_ExitError", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("GENTLE_ODD_AGY_BIN", filepath.Join(dir, "does-not-exist"))
		err := defaultStartRunAgy(dir, nil, "")
		if err == nil {
			t.Fatal("expected error for missing binary")
		}
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("expected non-*ExitError for missing binary, got %T (%v)", err, err)
		}
	})

	t.Run("forwards_SIGTERM_to_child_and_keeps_parent_alive", func(t *testing.T) {
		dir := t.TempDir()
		readyFile := filepath.Join(dir, "ready")
		scriptPath := filepath.Join(dir, "wait-agy")
		script := "#!/bin/sh\ntouch " + shellQuote(readyFile) + "\nexec sleep 30\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GENTLE_ODD_AGY_BIN", scriptPath)
		errCh := make(chan error, 1)
		go func() {
			errCh <- defaultStartRunAgy(dir, nil, "")
		}()

		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, statErr := os.Stat(readyFile); statErr == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for child ready file")
			}
			time.Sleep(5 * time.Millisecond)
		}

		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatalf("syscall.Kill(SIGTERM) failed: %v", err)
		}

		select {
		case err := <-errCh:
			var exitErr *ExitError
			wantCode := 128 + int(syscall.SIGTERM)
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != wantCode {
				t.Fatalf("expected *ExitError code %d after forwarded SIGTERM, got %v", wantCode, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for defaultStartRunAgy to exit after SIGTERM")
		}
	})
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

func TestRunStartCLI_HerdrOpenAutoCloseAndFallbacks(t *testing.T) {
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
	origScope := startNewScopeIDFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
		splitGOOSFn = origGOOS
		splitTermColsFn = origCols
		startRunAgyFn = origAgy
		startNewScopeIDFn = origScope
	})

	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }
	splitGOOSFn = func() string { return "darwin" }
	splitTermColsFn = func() int { return 214 }
	startNewScopeIDFn = func() string { return "scope-herdr-1" }

	const herdrLSBefore = `{"spaces":[{"id":"sp1","active":true,"tabs":[{"id":"tab1","active":true,"terminals":[{"terminal":"t3x","pane":"p-left"}]}]}]}`
	const herdrLSAfter = `{"spaces":[{"id":"sp1","active":true,"tabs":[{"id":"tab1","active":true,"terminals":[{"terminal":"t3x","pane":"p-left"},{"terminal":"t4y","pane":"p-right-ls"}]}]}]}`

	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	t.Setenv("HC_TERMINAL_ID", "t3x")
	t.Setenv("HC_TERMINAL_SOCKET", "/tmp/herdr.sock")

	// 1. --print-only in Herdr executes zero commands and prints Herdr plan.
	execCalled := false
	agyCalled := false
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		execCalled = true
		return nil, nil
	}
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		agyCalled = true
		return nil
	}
	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", dir, "--print-only", "--no-color", "--", "--resume", "s1"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI Herdr --print-only failed: %v", err)
	}
	if execCalled || agyCalled {
		t.Fatal("--print-only in Herdr must not invoke splitExecFn or startRunAgyFn")
	}
	planText := boxColumnText(out.String(), " ")
	for _, want := range []string{
		"Herdr (herdr-app)",
		"~67% left / ~33% right",
		"70 cols",
		"yes (on agy exit)",
		"agy --resume s1",
	} {
		if !strings.Contains(planText, want) {
			t.Errorf("Herdr print-only plan missing %q:\n%s", want, out.String())
		}
	}

	// 2. Direct JSON pane return + custom GENTLE_ODD_HERDR_APP_BIN + PATH env prefix + auto-close on agy exit.
	t.Setenv("GENTLE_ODD_HERDR_APP_BIN", "/custom/bin/herdr-app")
	t.Setenv("PATH", "/opt/herdr/bin:/usr/bin")
	var events []string
	var gotSplitArgv []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		if name != "/custom/bin/herdr-app" {
			t.Fatalf("herdr binary = %q, want /custom/bin/herdr-app", name)
		}
		if len(args) >= 2 && args[0] == "do" {
			events = append(events, args[1]+":"+args[2])
			if args[1] == "pane.split" {
				var payload struct {
					Argv []string `json:"argv"`
				}
				if uErr := json.Unmarshal([]byte(args[2]), &payload); uErr != nil {
					t.Fatalf("invalid pane.split JSON %q: %v", args[2], uErr)
				}
				gotSplitArgv = payload.Argv
				return []byte(`{"id":"req-1","result":{"pane":"p-right-json"}}`), nil
			}
			return nil, nil
		}
		events = append(events, strings.Join(args, " "))
		return []byte(herdrLSBefore), nil
	}
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		if cwd != absDir {
			t.Errorf("agy cwd = %q, want %q", cwd, absDir)
		}
		events = append(events, "agy:"+strings.Join(agyArgs, ","))
		return nil
	}

	out.Reset()
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir, "--", "--model", "opus"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI Herdr direct pane failed: %v", err)
	}
	wantSplitArgv := []string{"/usr/bin/env", "PATH=/opt/herdr/bin:/usr/bin", "/opt/bin/gentle-odd", "sidebar", "--cwd", absDir, "--scope", "scope-herdr-1"}
	if !reflect.DeepEqual(gotSplitArgv, wantSplitArgv) {
		t.Fatalf("pane.split argv = %#v, want %#v", gotSplitArgv, wantSplitArgv)
	}
	if len(events) != 6 {
		t.Fatalf("expected 6 events (ls, split, resize, focus, agy, close), got %d: %#v", len(events), events)
	}
	if events[0] != "ls" || !strings.HasPrefix(events[1], "pane.split:") ||
		!strings.HasPrefix(events[2], "pane.resize:") || !strings.HasPrefix(events[3], "pane.focus:") ||
		events[4] != "agy:--model,opus" || events[5] != `pane.close:{"pane":"p-right-json"}` {
		t.Fatalf("unexpected Herdr event sequence: %#v", events)
	}

	// 3. ls diff fallback when pane.split returns non-JSON output + --keep-sidebar skips pane.close.
	t.Setenv("GENTLE_ODD_HERDR_APP_BIN", "")
	events = nil
	lsCount := 0
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		if name != "herdr-app" {
			t.Fatalf("default herdr binary = %q, want herdr-app", name)
		}
		if len(args) == 1 && args[0] == "ls" {
			lsCount++
			events = append(events, "ls")
			if lsCount == 1 {
				return []byte(herdrLSBefore), nil
			}
			return []byte(herdrLSAfter), nil
		}
		events = append(events, args[1]+":"+args[2])
		if args[1] == "pane.split" {
			return []byte("ok\n"), nil
		}
		return nil, nil
	}
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		events = append(events, "agy")
		return nil
	}

	if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI Herdr ls-diff fallback failed: %v", err)
	}
	if len(events) != 7 || events[0] != "ls" || !strings.HasPrefix(events[1], "pane.split:") ||
		events[2] != "ls" || !strings.HasPrefix(events[3], "pane.resize:") ||
		!strings.HasPrefix(events[4], "pane.focus:") || events[5] != "agy" ||
		events[6] != `pane.close:{"pane":"p-right-ls"}` {
		t.Fatalf("unexpected Herdr ls-diff sequence: %#v", events)
	}

	// 4. --keep-sidebar skips pane.close in Herdr.
	events = nil
	lsCount = 0
	if err := RunStartCLI([]string{"--cwd", dir, "--keep-sidebar"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI Herdr --keep-sidebar failed: %v", err)
	}
	for _, ev := range events {
		if strings.HasPrefix(ev, "pane.close:") {
			t.Fatalf("--keep-sidebar must not invoke pane.close, got events: %#v", events)
		}
	}

	// 5. Soft herdr-app ls failure logs warning to stderr and still launches agy.
	agyRuns := 0
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		return []byte("socket unavailable"), errors.New("exit status 1")
	}
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		agyRuns++
		return nil
	}
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI Herdr soft failure failed: %v", err)
	}
	if agyRuns != 1 {
		t.Fatalf("expected agy to launch once on soft Herdr error, got %d", agyRuns)
	}
	if !strings.Contains(errOut.String(), "warning") || !strings.Contains(errOut.String(), "socket unavailable") {
		t.Errorf("expected Herdr warning on stderr, got %q", errOut.String())
	}

	// 6. Soft herdr-app pane.split failure after ls succeeds logs warning, skips resize/focus/close, and launches agy.
	events = nil
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		if len(args) == 1 && args[0] == "ls" {
			events = append(events, "ls")
			return []byte(herdrLSBefore), nil
		}
		events = append(events, args[1])
		if len(args) >= 2 && args[1] == "pane.split" {
			return []byte("pane split rejected"), errors.New("exit status 1")
		}
		return nil, nil
	}
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		events = append(events, "agy")
		return nil
	}
	errOut.Reset()
	if err := RunStartCLI([]string{"--cwd", dir}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI Herdr pane.split failure failed: %v", err)
	}
	if !reflect.DeepEqual(events, []string{"ls", "pane.split", "agy"}) {
		t.Fatalf("unexpected events on pane.split failure: %#v", events)
	}
	if !strings.Contains(errOut.String(), "herdr-app pane.split failed") || !strings.Contains(errOut.String(), "pane split rejected") {
		t.Errorf("expected pane.split failure warning on stderr, got %q", errOut.String())
	}
}
