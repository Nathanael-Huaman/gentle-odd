package main

import (
	"fmt"
	"os"

	"gentle-odd/internal/design"
	"gentle-odd/internal/hooks"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/runner"
	"gentle-odd/internal/tui"
)

const version = "1.7.0"

func main() {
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
		fmt.Fprintf(os.Stderr, "gentle-odd error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`gentle-odd — Native Go runtime & TUI for Gentle ODD Antigravity plugin (contract v1.7.0)

Usage:
  gentle-odd [ui|tui] [--cwd <dir>] [--snapshot]
  gentle-odd hook <session-start|pre-invocation|pre-tool-use|post-tool-use|stop>
  gentle-odd profile <list|show|create|use|pin|unpin|mode|set-role> [flags]
  gentle-odd agent <run|run-parallel|roles> [flags]
  gentle-odd rdd <mode|backend|status|assess|freeze|record-lens|ack> [flags]
  gentle-odd design <mcp|serve|list|status> [flags]
  gentle-odd version`)
}
