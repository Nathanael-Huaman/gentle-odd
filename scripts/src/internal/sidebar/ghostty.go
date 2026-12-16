package sidebar

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"gentle-odd/internal/cliout"
)

const (
	defaultGhosttyCols   = 214
	defaultGhosttyCellPx = 8
	DefaultSplitRatio    = 33
	minSplitRatio        = 20
	maxSplitRatio        = 50
)

var (
	splitGOOSFn     = func() string { return runtime.GOOS }
	splitTermColsFn = defaultSplitTermCols
)

const ghosttySplitAppleScript = `on run argv
	set workDir to item 1 of argv
	set sidebarCmd to item 2 of argv
	set resizePx to (item 3 of argv) as integer
	set pathEnv to item 4 of argv
	tell application "Ghostty"
		set leftTerm to focused terminal of selected tab of front window
		set cfg to new surface configuration
		set initial working directory of cfg to workDir
		set command of cfg to sidebarCmd
		if pathEnv is not "" then set environment variables of cfg to {"PATH=" & pathEnv}
		set rightTerm to split leftTerm direction right with configuration cfg
		if resizePx > 0 then perform action ("resize_split:right," & (resizePx as text)) on leftTerm
		focus leftTerm
		return id of rightTerm
	end tell
end run`

const ghosttyCloseAppleScript = `on run argv
	set targetID to item 1 of argv
	if targetID is "" then return ""
	tell application "Ghostty"
		try
			close (first terminal whose id is targetID)
		end try
	end tell
end run`

type ghosttyLayout struct {
	TargetRightCols int
	RatioPct        int
	ResizePx        int
	ExplicitWidth   bool
}

func (l ghosttyLayout) summary() string {
	if l.ExplicitWidth {
		return fmt.Sprintf("%d cols (explicit)", l.TargetRightCols)
	}
	return fmt.Sprintf("~%d%% left / ~%d%% right (%d cols)", 100-l.RatioPct, l.RatioPct, l.TargetRightCols)
}

func defaultSplitTermCols() int {
	if !cliout.IsTerminal(os.Stdin) {
		return defaultGhosttyCols
	}
	cols, _ := queryTerminalSize()
	if cols <= 0 {
		return defaultGhosttyCols
	}
	return cols
}

func isGhosttyEnv() bool {
	if isHerdrEnv() {
		return false
	}
	return splitGOOSFn() == "darwin" &&
		strings.EqualFold(strings.TrimSpace(os.Getenv("TERM_PROGRAM")), "ghostty")
}

func clampSplitRatio(ratio int) int {
	if ratio < minSplitRatio {
		return minSplitRatio
	}
	if ratio > maxSplitRatio {
		return maxSplitRatio
	}
	return ratio
}

func resolveGhosttyLayout(widthSet bool, explicitWidth, ratio int) ghosttyLayout {
	clampedRatio := clampSplitRatio(ratio)
	totalCols := splitTermColsFn()
	if totalCols <= 0 {
		totalCols = defaultGhosttyCols
	}
	halfCols := totalCols / 2

	var targetRight int
	if widthSet {
		targetRight = ClampWidth(explicitWidth)
	} else {
		targetRight = (totalCols * clampedRatio) / 100
		if targetRight < MinWidth {
			targetRight = MinWidth
		}
		if halfCols > 0 && targetRight > halfCols {
			targetRight = halfCols
		}
	}

	resizePx := 0
	if targetRight < halfCols {
		resizePx = (halfCols - targetRight) * defaultGhosttyCellPx
	}

	return ghosttyLayout{
		TargetRightCols: targetRight,
		RatioPct:        clampedRatio,
		ResizePx:        resizePx,
		ExplicitWidth:   widthSet,
	}
}

func buildSidebarCommand(selfBin, absCwd string, widthSet bool, width int, target sidebarTarget) string {
	args := []string{shellQuote(selfBin), "sidebar", "--cwd", shellQuote(absCwd)}
	if widthSet {
		args = append(args, "--width", strconv.Itoa(width))
	}
	if sid := strings.TrimSpace(target.ScopeID); sid != "" {
		args = append(args, "--scope", shellQuote(sid))
	}
	if sess := strings.TrimSpace(target.SessionID); sess != "" {
		args = append(args, "--session", shellQuote(sess))
	}
	return strings.Join(args, " ")
}

func openGhosttySplit(absCwd, sidebarCmd string, resizePx int) (string, error) {
	args := []string{
		"-e", ghosttySplitAppleScript, "--",
		absCwd,
		sidebarCmd,
		strconv.Itoa(resizePx),
		os.Getenv("PATH"),
	}
	out, err := splitExecFn("osascript", args...)
	if err != nil {
		detail := sanitizeSingleLine(strings.TrimSpace(string(out)))
		if detail != "" {
			return "", fmt.Errorf("osascript ghostty split failed: %w (%s)", err, detail)
		}
		return "", fmt.Errorf("osascript ghostty split failed: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func closeGhosttyTerminal(termID string) error {
	termID = strings.TrimSpace(termID)
	if termID == "" {
		return nil
	}
	_, err := splitExecFn("osascript", "-e", ghosttyCloseAppleScript, "--", termID)
	return err
}
