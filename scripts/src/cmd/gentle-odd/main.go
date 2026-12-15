package main

import (
	"errors"
	"fmt"
	"os"

	"gentle-odd/internal/design"
	"gentle-odd/internal/hooks"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/runner"
	"gentle-odd/internal/sidebar"
	"gentle-odd/internal/tui"
)

var version = "1.5.7"

func main() {
	tui.Version = version
	if len(os.Args) < 2 {
		// Default to interactive TUI when invoked with no arguments
		if err := tui.RunCLI(nil); err != nil {
			fmt.Fprintf(os.Stderr, "gentle-odd error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	var err error
	switch os.Args[1] {
	case "--version", "-v", "version":
		fmt.Printf("gentle-odd %s\n", version)
		return
	case "-h", "--help", "help":
		printUsage()
		return
	case "ui", "tui":
		err = tui.RunCLI(os.Args[2:])
	case "sidebar", "hud":
		err = sidebar.RunCLI(os.Args[2:])
	case "statusline":
		err = sidebar.RunStatusline(os.Args[2:])
	case "split":
		err = sidebar.RunSplit(os.Args[2:])
	case "start":
		err = sidebar.RunStart(os.Args[2:])
	case "hook":
		err = hooks.RunCLI(os.Args[2:], os.Stdin, os.Stdout)
	case "profile":
		err = profiles.RunCLI(os.Args[2:])
	case "agent":
		err = runner.RunCLI(os.Args[2:])
	case "rdd":
		err = rdd.RunCLI(os.Args[2:])
	case "design":
		err = design.RunCLI(os.Args[2:], version)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}

	if err != nil {
		var exitErr *sidebar.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			if code == 0 {
				code = 1
			}
			os.Exit(code)
		}
		fmt.Fprintf(os.Stderr, "gentle-odd error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`gentle-odd — Native Go runtime & TUI for Gentle ODD Antigravity plugin (contract v1.7.0)

Usage:
  gentle-odd [ui|tui] [--cwd <dir>] [--snapshot]
  gentle-odd start [--cwd <dir>] [--width <38-64>] [--ratio <20-50>] [--keep-sidebar] [--no-sidebar] [--print-only] [--no-color] [-- <agy args...>]
  gentle-odd sidebar [--cwd <dir>] [--width <38-64>] [--snapshot] [--json] [--no-color] [--refresh <ms>]
  gentle-odd split [--cwd <dir>] [--width <38-64>] [--ratio <20-50>] [--print-only] [--no-color]
  gentle-odd statusline [--cwd <dir>] [--json] [--no-color]
  gentle-odd hook <session-start|pre-invocation|pre-tool-use|post-tool-use|stop>
  gentle-odd profile <list|show|create|use|pin|unpin|mode|set-role|duplicate|rename|delete|export|import> [--pretty|--json] [flags]
  gentle-odd agent <run|run-parallel|roles> [--pretty|--json] [flags]
  gentle-odd rdd <mode|backend|status|assess|freeze|record-lens|ack|recover|reset|abandon> [--pretty|--json] [flags]
  gentle-odd design <mcp|serve|list|status> [flags]
  gentle-odd version

Output formatting:
  Interactive TTY stdout defaults to pastel-dark TUI-boxed ANSI output (--pretty).
  Piped/non-TTY stdout defaults to backward-compatible JSON (--json).
  Overrides: --pretty | --json | GENTLE_ODD_OUTPUT=pretty|json | GENTLE_ODD_COLOR=always|never | NO_COLOR=1`)
}
