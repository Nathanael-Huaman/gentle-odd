package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"gentle-odd/internal/design"
	"gentle-odd/internal/hooks"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/runner"
	"gentle-odd/internal/sidebar"
	"gentle-odd/internal/tui"
)

var version = "1.6.16"

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	if stderr == nil {
		stderr = os.Stderr
	}
	tui.Version = version
	if len(args) < 1 {
		// Default to interactive TUI when invoked with no arguments
		if err := tui.RunCLI(nil); err != nil {
			fmt.Fprintf(stderr, "gentle-odd error: %v\n", err)
			return 1
		}
		return 0
	}

	var err error
	switch args[0] {
	case "--version", "-v", "version":
		fmt.Printf("gentle-odd %s\n", version)
		return 0
	case "-h", "--help", "help":
		printUsage()
		return 0
	case "ui", "tui":
		err = tui.RunCLI(args[1:])
	case "sidebar", "hud":
		err = sidebar.RunCLI(args[1:])
	case "statusline":
		err = sidebar.RunStatusline(args[1:])
	case "split":
		err = sidebar.RunSplit(args[1:])
	case "start":
		err = sidebar.RunStart(args[1:])
	case "hook":
		err = hooks.RunCLI(args[1:], os.Stdin, os.Stdout)
	case "profile":
		err = profiles.RunCLI(args[1:])
	case "agent":
		err = runner.RunCLI(args[1:])
	case "rdd":
		err = rdd.RunCLI(args[1:])
	case "design":
		err = design.RunCLI(args[1:], version)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}

	if err != nil {
		var exitErr *sidebar.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			if code == 0 {
				code = 1
			}
			return code
		}
		fmt.Fprintf(stderr, "gentle-odd error: %v\n", err)
		return 1
	}
	return 0
}

func printUsage() {
	fmt.Println(`gentle-odd — Native Go runtime & TUI for Gentle ODD Antigravity plugin (contract v1.7.0)

Usage:
  gentle-odd [ui|tui] [--cwd <dir>] [--snapshot]
  gentle-odd start [--cwd <dir>] [--width <38-64>] [--ratio <20-50>] [--keep-sidebar] [--no-sidebar] [--print-only] [--no-color] [-- <agy args...>]
  gentle-odd sidebar [--cwd <dir>] [--width <38-64>] [--view <session|project>] [--lang <en|es>] [--session <id>] [--scope <id>] [--snapshot] [--json] [--no-color] [--refresh <ms>]
  gentle-odd sidebar lang [status|set <en|es>] [--json]
  gentle-odd split [--cwd <dir>] [--width <38-64>] [--ratio <20-50>] [--session <id>] [--scope <id>] [--print-only] [--no-color]
  gentle-odd statusline [--cwd <dir>] [--lang <en|es>] [--json] [--no-color]
  gentle-odd hook <session-start|pre-invocation|pre-tool-use|post-tool-use|stop>
  gentle-odd profile <list|show|create|use|pin|unpin|mode|style|set-role|duplicate|rename|delete|export|import> [--pretty|--json] [flags]
  gentle-odd agent <run|run-parallel|roles> [--pretty|--json] [flags]
  gentle-odd rdd <mode|backend|status|assess|freeze|record-lens|ack|recover|reset|abandon> [--pretty|--json] [flags]
  gentle-odd design <mcp|serve|list|status> [flags]
  gentle-odd version

Output formatting:
  Interactive TTY stdout defaults to pastel-dark TUI-boxed ANSI output (--pretty).
  Piped/non-TTY stdout defaults to backward-compatible JSON (--json).
  Overrides: --pretty | --json | GENTLE_ODD_OUTPUT=pretty|json | GENTLE_ODD_COLOR=always|never | NO_COLOR=1`)
}
