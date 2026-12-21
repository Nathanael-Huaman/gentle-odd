package main

import (
	"bytes"
	"io"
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

func TestRun_SidebarHelpDocumentsFlagsAndHotkeys(t *testing.T) {
	origStdout := os.Stdout
	origStderr := os.Stderr

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		t.Fatalf("stderr pipe: %v", err)
	}

	os.Stdout = outW
	os.Stderr = errW
	defer func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
	}()

	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(outR)
		outCh <- string(b)
	}()
	go func() {
		b, _ := io.ReadAll(errR)
		errCh <- string(b)
	}()

	var runStderr bytes.Buffer
	code := run([]string{"sidebar", "--help"}, &runStderr)

	_ = outW.Close()
	_ = errW.Close()
	os.Stdout = origStdout
	os.Stderr = origStderr

	stdoutText := <-outCh
	stderrText := <-errCh
	_ = outR.Close()
	_ = errR.Close()

	if code != 0 {
		t.Fatalf("sidebar --help exit code = %d, want 0 (runStderr=%q)", code, runStderr.String())
	}
	if runStderr.Len() != 0 {
		t.Fatalf("expected empty run error output for sidebar --help, got %q", runStderr.String())
	}

	helpText := stdoutText + stderrText
	for _, want := range []string{
		"Usage: gentle-odd sidebar",
		"--cwd",
		"--width",
		"--view",
		"--session",
		"--scope",
		"--snapshot",
		"--json",
		"--refresh",
		"--no-color",
		"1-6",
		"Toggle session/project view",
		"Cycle repository sessions/chats",
		"j/k, up/down",
		"g/G",
		"Refresh",
		"Quit",
	} {
		if !strings.Contains(strings.ToLower(helpText), strings.ToLower(want)) {
			t.Errorf("sidebar --help output missing %q:\n%s", want, helpText)
		}
	}
	// Verify explicit hotkey letters v and s are documented cleanly.
	for _, lineWant := range []string{"  v ", "  s ", "  r ", "  q"} {
		if !strings.Contains(helpText, lineWant) {
			t.Errorf("sidebar --help output missing hotkey marker %q:\n%s", lineWant, helpText)
		}
	}
}

func TestRun_AgentHelpDocumentsNewFlags(t *testing.T) {
	origStdout := os.Stdout
	origStderr := os.Stderr
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "agent_run_help",
			args: []string{"agent", "run", "--help"},
			want: []string{"--scratch", "--keep-scratch", "--keep-session", "--telemetry-cwd", "--timeout"},
		},
		{
			name: "agent_run_parallel_help",
			args: []string{"agent", "run-parallel", "--help"},
			want: []string{
				"--spec", "--cwd", "--telemetry-cwd", "--timeout", "--concurrency", "--keep-session",
				"TaskSpec JSON schema",
				"[]TaskSpec",
				"tasks",
				"prompt_file",
				"surfaces",
				"allowed_surfaces",
				"allowed_edit_surfaces",
				"json_schema",
				"timeout_seconds",
				"scratch",
				"keep_scratch",
				"keep_session",
				`"surfaces"`,
				`"tasks"`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outR, outW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			errR, errW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stdout = outW
			os.Stderr = errW
			var runStderr bytes.Buffer
			code := run(tc.args, &runStderr)
			_ = outW.Close()
			_ = errW.Close()
			os.Stdout = origStdout
			os.Stderr = origStderr

			outB, _ := io.ReadAll(outR)
			errB, _ := io.ReadAll(errR)
			_ = outR.Close()
			_ = errR.Close()

			if code != 0 {
				t.Fatalf("%v exit code = %d, want 0 (stderr=%q)", tc.args, code, runStderr.String())
			}
			helpText := string(outB) + string(errB)
			for _, w := range tc.want {
				needle := w
				if strings.HasPrefix(w, "--") {
					needle = "-" + strings.TrimPrefix(w, "--")
				}
				if !strings.Contains(helpText, needle) {
					t.Errorf("%v help missing %q (expected %q):\n%s", tc.args, w, needle, helpText)
				}
			}
		})
	}
}

