package sidebar

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/telemetry"
)

// ExitError preserves a child process exit code so callers can exit with that
// exact code without printing a redundant wrapper error prefix.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *ExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ExitCode returns the wrapped non-zero process exit code.
func (e *ExitError) ExitCode() int {
	if e == nil {
		return 0
	}
	return e.Code
}

var (
	startRunAgyFn     = defaultStartRunAgy
	startNewScopeIDFn = defaultStartNewScopeID
)

func defaultStartNewScopeID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "scope-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("scope-%016x", time.Now().UnixNano())
}

// RunStart executes `gentle-odd start` using os.Stdout and os.Stderr.
func RunStart(args []string) error {
	return RunStartCLI(args, os.Stdout, os.Stderr)
}

// RunStartCLI launches `agy` alongside a right-hand `gentle-odd sidebar` pane in
// Herdr, Ghostty, or tmux, auto-closing the sidebar when `agy` exits unless --keep-sidebar is set.
func RunStartCLI(args []string, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}

	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cwdFlag := fs.String("cwd", "", "workspace directory")
	widthFlag := fs.Int("width", DefaultWidth, "right sidebar width in columns (38-64)")
	ratioFlag := fs.Int("ratio", DefaultSplitRatio, "Herdr/Ghostty right sidebar width ratio percentage (20-50, used when --width is omitted)")
	keepSidebar := fs.Bool("keep-sidebar", false, "keep the sidebar pane open after agy exits")
	noSidebar := fs.Bool("no-sidebar", false, "launch agy without opening a sidebar pane")
	printOnly := fs.Bool("print-only", false, "print the resolved launch plan without opening a pane or running agy")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: gentle-odd start [--cwd <dir>] [--width <38-64>] [--ratio <20-50>] [--keep-sidebar] [--no-sidebar] [--print-only] [--no-color] [-- <agy args...>]\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	widthSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "width" {
			widthSet = true
		}
	})

	absCwd := resolveAbsCwd(*cwdFlag)
	agyArgs := append([]string(nil), fs.Args()...)
	selfBin := resolveSelfBin()
	width := ClampWidth(*widthFlag)

	scopeID := ""
	if !*noSidebar {
		scopeID = strings.TrimSpace(startNewScopeIDFn())
	}
	target := sidebarTarget{ScopeID: scopeID}

	backend := resolveStartBackend(*noSidebar)
	var layout ghosttyLayout
	var sidebarCmd string
	switch backend {
	case "none":
		sidebarCmd = "disabled (--no-sidebar)"
	case "tmux":
		sidebarCmd = buildSidebarCommand(selfBin, absCwd, true, width, target)
	case "herdr", "ghostty":
		layout = resolveGhosttyLayout(widthSet, *widthFlag, *ratioFlag)
		sidebarCmd = buildSidebarCommand(selfBin, absCwd, widthSet, layout.TargetRightCols, target)
	default:
		sidebarCmd = buildSidebarCommand(selfBin, absCwd, widthSet, width, target)
	}

	if *printOnly {
		color := splitColorEnabled(*noColor, stdout)
		autoCloseVal := "yes (on agy exit)"
		if *keepSidebar {
			autoCloseVal = "no (--keep-sidebar)"
		} else if *noSidebar || backend == "unsupported" {
			autoCloseVal = "n/a"
		}

		backendLabel := startBackendLabel(backend)
		layoutLabel := layout.summary()
		if backend == "tmux" {
			layoutLabel = fmt.Sprintf("%d cols", width)
		} else if backend == "none" || backend == "unsupported" {
			layoutLabel = "no sidebar"
		}

		agyCmdDisplay := formatCommandForDisplay("agy", agyArgs)
		box := cliout.RenderBox("Gentle ODD · Session Launch Plan", [][]cliout.Row{
			{
				{Label: "Backend", Value: backendLabel},
				{Label: "Layout", Value: layoutLabel},
				{Label: "Auto-close", Value: autoCloseVal},
				{Label: "Directory", Value: cliout.Style(absCwd, cliout.Cyan, color)},
			},
			{
				{Label: "Sidebar", Value: cliout.Style(sidebarCmd, cliout.Dim, color)},
				{Label: "Session", Value: cliout.Style(agyCmdDisplay, cliout.Cyan, color)},
			},
		}, color)
		_, err := fmt.Fprint(stdout, box)
		return err
	}

	if !*noSidebar && scopeID != "" {
		if err := telemetry.InitScope(scopeID, absCwd); err != nil {
			fmt.Fprintf(stderr, "gentle-odd start: warning: could not initialize session scope (%v); continuing\n", err)
		}
		if !*keepSidebar {
			defer func() {
				_ = telemetry.RemoveScope(scopeID)
			}()
		}
	}

	var closeSidebar func()
	switch backend {
	case "none":
		// Explicitly disabled.
	case "tmux":
		paneID, err := openTmuxSplit(absCwd, selfBin, width, true, target)
		if err != nil {
			fmt.Fprintf(stderr, "gentle-odd start: warning: could not open tmux sidebar split (%v); continuing with agy\n", err)
		} else if !*keepSidebar && paneID != "" {
			closeSidebar = func() {
				_, _ = splitExecFn("tmux", "kill-pane", "-t", paneID)
			}
		}
	case "herdr":
		paneID, err := openHerdrSplit(selfBin, absCwd, widthSet, layout.TargetRightCols, layout.ResizePx, target)
		if err != nil {
			fmt.Fprintf(stderr, "gentle-odd start: warning: could not open Herdr sidebar split (%v); continuing with agy\n", err)
		} else if !*keepSidebar && paneID != "" {
			closeSidebar = func() {
				_ = closeHerdrPane(paneID)
			}
		}
	case "ghostty":
		termID, err := openGhosttySplit(absCwd, sidebarCmd, layout.ResizePx)
		if err != nil {
			fmt.Fprintf(stderr, "gentle-odd start: warning: could not open Ghostty sidebar split (%v); continuing with agy\n", err)
		} else if !*keepSidebar && termID != "" {
			closeSidebar = func() {
				_ = closeGhosttyTerminal(termID)
			}
		}
	default:
		fmt.Fprintf(stderr, "gentle-odd start: notice: sidebar auto-split requires Herdr, macOS Ghostty, or tmux; launching agy without sidebar\n")
	}

	if closeSidebar != nil {
		defer closeSidebar()
	}

	return startRunAgyFn(absCwd, agyArgs, scopeID)
}

func resolveStartBackend(noSidebar bool) string {
	if noSidebar {
		return "none"
	}
	if strings.TrimSpace(os.Getenv("TMUX")) != "" {
		return "tmux"
	}
	if isHerdrEnv() {
		return "herdr"
	}
	if isGhosttyEnv() {
		return "ghostty"
	}
	return "unsupported"
}

func startBackendLabel(backend string) string {
	switch backend {
	case "herdr":
		return "Herdr (herdr-app)"
	case "ghostty":
		return "Ghostty (AppleScript)"
	case "tmux":
		return "tmux"
	case "none":
		return "none (--no-sidebar)"
	default:
		return "unsupported (agy only)"
	}
}

func formatCommandForDisplay(bin string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, shellQuote(bin))
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

func stripEnvVar(environ []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func replaceEnvVar(environ []string, key, value string) []string {
	return append(stripEnvVar(environ, key), key+"="+value)
}

func defaultStartRunAgy(absCwd string, agyArgs []string, scopeID string) error {
	agyBin := strings.TrimSpace(os.Getenv("GENTLE_ODD_AGY_BIN"))
	if agyBin == "" {
		agyBin = "agy"
	}
	cmd := exec.Command(agyBin, agyArgs...)
	cmd.Dir = absCwd
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if sid := strings.TrimSpace(scopeID); sid != "" {
		cmd.Env = replaceEnvVar(os.Environ(), telemetry.EnvSessionScope, sid)
	} else {
		cmd.Env = stripEnvVar(os.Environ(), telemetry.EnvSessionScope)
	}

	// Catch SIGINT, SIGTERM, and SIGHUP in the parent wrapper (instead of
	// signal.Ignore, which is inherited across execve). On SIGINT, let the
	// foreground process group deliver it to agy; on SIGTERM or SIGHUP, forward
	// it to cmd.Process so agy terminates cleanly while keeping the wrapper alive
	// to run deferred sidebar cleanup.
	sigCh := make(chan os.Signal, 8)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		signal.Stop(sigCh)
		return fmt.Errorf("failed to launch %s: %w", agyBin, err)
	}

	proc := cmd.Process
	stopDrain := make(chan struct{})
	var drainWG sync.WaitGroup
	drainWG.Add(1)
	go func() {
		defer drainWG.Done()
		for {
			select {
			case sig := <-sigCh:
				if (sig == syscall.SIGTERM || sig == syscall.SIGHUP) && proc != nil {
					_ = proc.Signal(sig)
				}
			case <-stopDrain:
				return
			}
		}
	}()
	defer func() {
		signal.Stop(sigCh)
		close(stopDrain)
		drainWG.Wait()
	}()

	err := cmd.Wait()
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		} else if code <= 0 {
			code = 1
		}
		return &ExitError{Code: code, Err: err}
	}
	return fmt.Errorf("failed to launch %s: %w", agyBin, err)
}
