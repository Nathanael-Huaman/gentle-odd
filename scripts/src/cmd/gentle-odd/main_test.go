package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeAgyScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake agy script: %v", err)
	}
	return path
}

func TestRun_StartNoSidebarExitCodes(t *testing.T) {
	dir := t.TempDir()
	okBin := writeFakeAgyScript(t, dir, "agy-ok", "exit 0")
	failBin := writeFakeAgyScript(t, dir, "agy-fail", "exit 7")
	missingBin := filepath.Join(dir, "missing-agy-bin")

	t.Run("exit_zero", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_AGY_BIN", okBin)
		var stderr bytes.Buffer
		code := run([]string{"start", "--no-sidebar", "--cwd", dir}, &stderr)
		if code != 0 {
			t.Fatalf("run exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr on exit 0, got %q", stderr.String())
		}
	})

	t.Run("nonzero_exit_error_propagates_code_silently", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_AGY_BIN", failBin)
		var stderr bytes.Buffer
		code := run([]string{"start", "--no-sidebar", "--cwd", dir}, &stderr)
		if code != 7 {
			t.Fatalf("run exit code = %d, want 7 (stderr=%q)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected zero gentle-odd error output for ExitError, got %q", stderr.String())
		}
	})

	t.Run("missing_binary_returns_1_with_error_prefix", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_AGY_BIN", missingBin)
		var stderr bytes.Buffer
		code := run([]string{"start", "--no-sidebar", "--cwd", dir}, &stderr)
		if code != 1 {
			t.Fatalf("run exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "gentle-odd error:") {
			t.Fatalf("expected stderr to contain 'gentle-odd error:', got %q", stderr.String())
		}
	})
}

func TestRun_UnknownCommandAndSubcommandHelp(t *testing.T) {
	t.Run("unknown_command", func(t *testing.T) {
		var stderr bytes.Buffer
		code := run([]string{"nonexistent-subcommand"}, &stderr)
		if code != 1 {
			t.Fatalf("run exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "gentle-odd error:") {
			t.Fatalf("expected stderr to contain 'gentle-odd error:', got %q", stderr.String())
		}
	})

	for _, sub := range []string{"start", "split", "sidebar"} {
		t.Run(sub+"_help", func(t *testing.T) {
			var stderr bytes.Buffer
			code := run([]string{sub, "--help"}, &stderr)
			if code != 0 {
				t.Fatalf("%s --help exit code = %d, want 0 (stderr=%q)", sub, code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("expected empty run stderr for %s --help, got %q", sub, stderr.String())
			}
		})
	}

	t.Run("sidebar_invalid_view_exits_1", func(t *testing.T) {
		var stderr bytes.Buffer
		code := run([]string{"sidebar", "--snapshot", "--view", "invalid"}, &stderr)
		if code != 1 {
			t.Fatalf("sidebar --view invalid exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "invalid --view") {
			t.Fatalf("expected invalid --view message on stderr, got %q", stderr.String())
		}
	})
}
