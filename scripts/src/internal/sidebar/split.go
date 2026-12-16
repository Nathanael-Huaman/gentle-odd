package sidebar

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/telemetry"
)

type sidebarTarget struct {
	ScopeID   string
	SessionID string
}

var (
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		cmd := exec.Command(name, args...)
		return cmd.CombinedOutput()
	}
	splitExecutableFn = os.Executable
)

// RunSplit executes `gentle-odd split` writing output to os.Stdout.
func RunSplit(args []string) error {
	return RunSplitCLI(args, os.Stdout)
}

// RunSplitCLI opens a right-hand split pane running `gentle-odd sidebar` in tmux, Herdr,
// or macOS Ghostty (unless --print-only is set), or prints copyable terminal split instructions otherwise.
func RunSplitCLI(args []string, stdout io.Writer) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	fs := flag.NewFlagSet("split", flag.ContinueOnError)
	fs.SetOutput(stdout)
	cwdFlag := fs.String("cwd", "", "workspace directory")
	widthFlag := fs.Int("width", DefaultWidth, "right sidebar width in columns (38-64)")
	ratioFlag := fs.Int("ratio", DefaultSplitRatio, "Herdr/Ghostty right sidebar width ratio percentage (20-50, used when --width is omitted)")
	sessionFlag := fs.String("session", "", "pin sidebar to a specific session/conversation ID")
	scopeFlag := fs.String("scope", "", "follow a gentle-odd start session scope ID")
	printOnly := fs.Bool("print-only", false, "print copyable split commands instead of executing tmux, herdr-app, or osascript")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	fs.Usage = func() {
		fmt.Fprintf(stdout, "Usage: gentle-odd split [--cwd <dir>] [--width <38-64>] [--ratio <20-50>] [--session <id>] [--scope <id>] [--print-only] [--no-color]\n")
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

	if *scopeFlag != "" {
		if err := validateSidebarTargetID("scope", *scopeFlag); err != nil {
			return err
		}
	}
	if *sessionFlag != "" {
		if err := validateSidebarTargetID("session", *sessionFlag); err != nil {
			return err
		}
	}

	target := sidebarTarget{
		ScopeID:   *scopeFlag,
		SessionID: *sessionFlag,
	}
	if target.ScopeID == "" && target.SessionID == "" {
		if envScope := os.Getenv(telemetry.EnvSessionScope); isSafeSidebarTargetID(envScope) {
			target.ScopeID = envScope
		} else if envSession := os.Getenv(telemetry.EnvAntigravityConversationID); isSafeSidebarTargetID(envSession) {
			target.SessionID = envSession
		}
	}

	absCwd := resolveAbsCwd(*cwdFlag)
	width := ClampWidth(*widthFlag)
	widthStr := strconv.Itoa(width)
	selfBin := resolveSelfBin()
	color := splitColorEnabled(*noColor, stdout)

	tmuxCwd := tmuxSafeCwd(absCwd)
	sidebarCmdDisplay := buildSidebarCommand(selfBin, absCwd, true, width, target)
	tmuxCmdDisplay := fmt.Sprintf("tmux split-window -h -d -l %s -c %s %s", widthStr, shellQuote(tmuxCwd), sidebarCmdDisplay)

	if !*printOnly && strings.TrimSpace(os.Getenv("TMUX")) != "" {
		if _, execErr := openTmuxSplit(absCwd, selfBin, width, false, target); execErr != nil {
			return execErr
		}

		box := cliout.RenderBox("Gentle ODD · Sidebar Split", [][]cliout.Row{
			{
				{Label: "Status", Value: cliout.StatusBadge("ok", color) + " (right pane opened, focus kept on left)"},
				{Label: "Width", Value: fmt.Sprintf("%d cols", width)},
				{Label: "Directory", Value: cliout.Style(absCwd, cliout.Cyan, color)},
				{Label: "Command", Value: cliout.Style(sidebarCmdDisplay, cliout.Dim, color)},
			},
		}, color)
		_, writeErr := fmt.Fprint(stdout, box)
		return writeErr
	}

	if !*printOnly && isHerdrEnv() {
		layout := resolveGhosttyLayout(widthSet, *widthFlag, *ratioFlag)
		herdrSidebarCmd := buildSidebarCommand(selfBin, absCwd, widthSet, layout.TargetRightCols, target)
		if _, execErr := openHerdrSplit(selfBin, absCwd, widthSet, layout.TargetRightCols, layout.ResizePx, target); execErr != nil {
			return execErr
		}

		box := cliout.RenderBox("Gentle ODD · Sidebar Split", [][]cliout.Row{
			{
				{Label: "Status", Value: cliout.StatusBadge("ok", color) + " (right pane opened, focus kept on left)"},
				{Label: "Backend", Value: "Herdr (herdr-app)"},
				{Label: "Layout", Value: layout.summary()},
				{Label: "Directory", Value: cliout.Style(absCwd, cliout.Cyan, color)},
				{Label: "Command", Value: cliout.Style(herdrSidebarCmd, cliout.Dim, color)},
			},
		}, color)
		_, writeErr := fmt.Fprint(stdout, box)
		return writeErr
	}

	if !*printOnly && isGhosttyEnv() {
		layout := resolveGhosttyLayout(widthSet, *widthFlag, *ratioFlag)
		ghosttySidebarCmd := buildSidebarCommand(selfBin, absCwd, widthSet, layout.TargetRightCols, target)
		if _, execErr := openGhosttySplit(absCwd, ghosttySidebarCmd, layout.ResizePx); execErr != nil {
			return execErr
		}

		box := cliout.RenderBox("Gentle ODD · Sidebar Split", [][]cliout.Row{
			{
				{Label: "Status", Value: cliout.StatusBadge("ok", color) + " (right pane opened, focus kept on left)"},
				{Label: "Backend", Value: "Ghostty (AppleScript)"},
				{Label: "Layout", Value: layout.summary()},
				{Label: "Directory", Value: cliout.Style(absCwd, cliout.Cyan, color)},
				{Label: "Command", Value: cliout.Style(ghosttySidebarCmd, cliout.Dim, color)},
			},
		}, color)
		_, writeErr := fmt.Fprint(stdout, box)
		return writeErr
	}

	startCmdDisplay := fmt.Sprintf("%s start --cwd %s", shellQuote(selfBin), shellQuote(absCwd))
	if widthSet {
		startCmdDisplay = fmt.Sprintf("%s --width %d", startCmdDisplay, width)
	}
	zellijCmdDisplay := fmt.Sprintf("zellij action new-pane --direction right --cwd %s -- %s", shellQuote(absCwd), sidebarCmdDisplay)
	statuslineSnippet := fmt.Sprintf("~/.gemini/antigravity-cli/settings.json:\n{\"statusLine\": {\"command\": \"%s statusline\"}}", escapeJSONString(selfBin))

	box := cliout.RenderBox("Gentle ODD · Right Sidebar Split", [][]cliout.Row{
		{
			{Label: "Directory", Value: cliout.Style(absCwd, cliout.Cyan, color)},
			{Label: "Width", Value: fmt.Sprintf("%d cols", width)},
		},
		{
			{Label: "Session launch", Value: cliout.Style(startCmdDisplay, cliout.Cyan, color)},
			{Label: "tmux", Value: cliout.Style(tmuxCmdDisplay, cliout.Cyan, color)},
			{Label: "Herdr / Ghostty / iTerm2 / Warp", Value: "Herdr & Ghostty split natively via `gentle-odd split` / `gentle-odd start`, or split right (Cmd+D) and run:\n" + cliout.Style(sidebarCmdDisplay, cliout.Cyan, color)},
			{Label: "Zellij", Value: cliout.Style(zellijCmdDisplay, cliout.Cyan, color)},
		},
		{
			{Label: "agy statusLine", Value: statuslineSnippet},
		},
	}, color)
	_, writeErr := fmt.Fprint(stdout, box)
	return writeErr
}

func resolveAbsCwd(raw string) string {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			dir = wd
		} else {
			dir = "."
		}
	}
	absCwd, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	return filepath.Clean(absCwd)
}

func resolveSelfBin() string {
	if exe, exeErr := splitExecutableFn(); exeErr == nil && strings.TrimSpace(exe) != "" {
		return filepath.Clean(strings.TrimSpace(exe))
	}
	return "gentle-odd"
}

func tmuxSafeCwd(absCwd string) string {
	return strings.ReplaceAll(absCwd, "#", "##")
}

func openTmuxSplit(absCwd, selfBin string, width int, capturePaneID bool, target sidebarTarget) (string, error) {
	widthStr := strconv.Itoa(ClampWidth(width))
	tmuxCwd := tmuxSafeCwd(absCwd)
	tmuxArgs := []string{"split-window", "-h", "-d"}
	if capturePaneID {
		tmuxArgs = append(tmuxArgs, "-P", "-F", "#{pane_id}")
	}
	tmuxArgs = append(tmuxArgs, "-l", widthStr, "-c", tmuxCwd,
		selfBin, "sidebar", "--cwd", absCwd, "--width", widthStr,
	)
	if isSafeSidebarTargetID(target.ScopeID) {
		tmuxArgs = append(tmuxArgs, "--scope", target.ScopeID)
	}
	if isSafeSidebarTargetID(target.SessionID) {
		tmuxArgs = append(tmuxArgs, "--session", target.SessionID)
	}
	out, execErr := splitExecFn("tmux", tmuxArgs...)
	if execErr != nil {
		detail := sanitizeSingleLine(strings.TrimSpace(string(out)))
		if detail != "" {
			return "", fmt.Errorf("tmux split-window failed: %w (%s)", execErr, detail)
		}
		return "", fmt.Errorf("tmux split-window failed: %w", execErr)
	}
	return strings.TrimSpace(string(out)), nil
}

func splitColorEnabled(noColorFlag bool, stdout io.Writer) bool {
	if noColorFlag || os.Getenv("NO_COLOR") != "" {
		return false
	}
	if f, ok := stdout.(*os.File); ok {
		return cliout.ColorEnabled(f)
	}
	override := strings.ToLower(strings.TrimSpace(os.Getenv("GENTLE_ODD_COLOR")))
	return override == "always"
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\r'\"\\$`!&|;<>(){}[]*?~#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func escapeJSONString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return r.Replace(sanitizeSingleLine(s))
}

func validateSidebarTargetID(flagName, val string) error {
	if val == "" {
		return fmt.Errorf("invalid --%s: value is empty", flagName)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("invalid --%s %q: leading '-' is not allowed", flagName, val)
	}
	for _, r := range val {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return fmt.Errorf("invalid --%s: control characters are not allowed", flagName)
		}
		if unicode.IsSpace(r) {
			return fmt.Errorf("invalid --%s %q: whitespace is not allowed", flagName, val)
		}
		if !isAllowedSidebarTargetRune(r) {
			return fmt.Errorf("invalid --%s %q: disallowed character %q", flagName, val, r)
		}
	}
	return nil
}

func isSafeSidebarTargetID(val string) bool {
	return val != "" && validateSidebarTargetID("id", val) == nil
}

func isAllowedSidebarTargetRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '-' || r == '_' || r == '.' || r == ':'
}
