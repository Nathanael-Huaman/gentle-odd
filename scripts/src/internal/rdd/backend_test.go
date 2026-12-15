package rdd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeMockGentleAIScript(t *testing.T, dir, name, jsonOut string, exitCode int, counterFile string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	var counterSnippet string
	if counterFile != "" {
		counterSnippet = "printf 'x\\n' >> " + shellSingleQuote(counterFile) + "\n"
	}
	script := "#!/bin/sh\n" +
		counterSnippet +
		"if [ \"$1\" = \"review\" ] && [ \"$2\" = \"capabilities\" ]; then\n" +
		"  printf '%s\\n' " + shellSingleQuote(jsonOut) + "\n" +
		"  exit " + itoa(exitCode) + "\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = old
	}()

	runErr := fn()
	_ = w.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), runErr
}

const compatibleCapsJSON = `{"package":{"name":"gentle-ai","version":"5.2.0"},"operations":["review.assess","review.start","review.ack"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}`

func TestBackendDefaultAutoResolvesGentleAIAndFallsBack(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	// 1. Unavailable via "none" -> auto falls back to native, read-only (no files written)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	st := ResolveBackend(repo)
	if st.Configured != BackendAuto || st.Effective != BackendNative || st.Source != "default" || st.Available {
		t.Fatalf("expected auto->native fallback when unavailable, got %+v", st)
	}
	if st.Reason == "" {
		t.Error("expected non-empty Reason on fallback")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "rdd-backend.json")); !os.IsNotExist(err) {
		t.Error("ResolveBackend must not create global rdd-backend.json")
	}

	// 2. Incompatible gentle-ai (missing compact_v2_authority support) -> falls back to native
	binDir := t.TempDir()
	incompat1 := writeMockGentleAIScript(t, binDir, "gentle-ai-incompat1",
		`{"package":{"version":"5.1.0"},"operations":["review.start"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":false}]}}`,
		0, "")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", incompat1)
	st = ResolveBackend(repo)
	if st.Configured != BackendAuto || st.Effective != BackendNative || st.Available {
		t.Fatalf("expected incompatible binary to fall back to native, got %+v", st)
	}

	// 3. Incompatible gentle-ai (missing review.start operation) -> falls back to native
	incompat2 := writeMockGentleAIScript(t, binDir, "gentle-ai-incompat2",
		`{"package":{"version":"5.1.0"},"operations":["review.assess"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}`,
		0, "")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", incompat2)
	st = ResolveBackend(repo)
	if st.Configured != BackendAuto || st.Effective != BackendNative || st.Available {
		t.Fatalf("expected binary without review.start to fall back to native, got %+v", st)
	}

	// 4. Failing / malformed gentle-ai -> falls back to native
	incompat3 := writeMockGentleAIScript(t, binDir, "gentle-ai-bad", `not-json`, 1, "")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", incompat3)
	st = ResolveBackend(repo)
	if st.Configured != BackendAuto || st.Effective != BackendNative || st.Available {
		t.Fatalf("expected failing binary to fall back to native, got %+v", st)
	}

	// 5. Compatible gentle-ai -> resolves to gentle-ai and caches probe per binary path
	counterFile := filepath.Join(binDir, "calls.txt")
	compatBin := writeMockGentleAIScript(t, binDir, "gentle-ai-ok", compatibleCapsJSON, 0, counterFile)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", compatBin)

	st = ResolveBackend(repo)
	if st.Configured != BackendAuto || st.Effective != BackendGentleAI || st.Source != "default" || !st.Available {
		t.Fatalf("expected auto->gentle-ai when compatible binary present, got %+v", st)
	}
	if st.Binary != compatBin || st.GentleAIVersion != "5.2.0" {
		t.Fatalf("expected binary %q and version 5.2.0, got %+v", compatBin, st)
	}

	// Repeated calls must hit the process cache and not respawn the binary
	_ = ResolveBackend(repo)
	_ = ResolveBackend(repo)
	rawCalls, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(rawCalls), "\n"); lines != 1 {
		t.Fatalf("expected cached probe to invoke binary once, got %d calls", lines)
	}
}

func TestBackendPrecedenceRepoGlobalDefault(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	clearProbeCacheForTest()

	binDir := t.TempDir()
	compatBin := writeMockGentleAIScript(t, binDir, "gentle-ai", compatibleCapsJSON, 0, "")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", compatBin)

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	// Global native overrides default auto without probing gentle-ai
	st, err := SetBackend(repo, "global", BackendNative)
	if err != nil {
		t.Fatal(err)
	}
	if st.Configured != BackendNative || st.Effective != BackendNative || st.Source != "global" || st.Available || st.Binary != "" {
		t.Fatalf("expected global native override to skip probe (available=false, binary=\"\"), got %+v", st)
	}
	if info, sErr := os.Stat(filepath.Join(stateDir, "rdd-backend.json")); sErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 global rdd-backend.json, err=%v", sErr)
	}

	// Repo gentle-ai overrides global native
	st, err = SetBackend(repo, "repo", BackendGentleAI)
	if err != nil {
		t.Fatal(err)
	}
	if st.Configured != BackendGentleAI || st.Effective != BackendGentleAI || st.Source != "repo" {
		t.Fatalf("expected repo gentle-ai to override global native, got %+v", st)
	}
	if info, sErr := os.Stat(filepath.Join(repo, ".git", "gentle-odd", "rdd-backend.json")); sErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 repo rdd-backend.json, err=%v", sErr)
	}

	// Repo auto overrides global native
	st, err = SetBackend(repo, "repo", BackendAuto)
	if err != nil {
		t.Fatal(err)
	}
	if st.Configured != BackendAuto || st.Effective != BackendGentleAI || st.Source != "repo" {
		t.Fatalf("expected repo auto to override global native, got %+v", st)
	}
}

func TestBackendExplicitGentleAIFailsClosed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	// Default auto allows native fallback without error
	if st, err := RequireGentleAIBackend(repo); err != nil || st.Effective != BackendNative {
		t.Fatalf("expected auto without gentle-ai to return native without error, got %+v err=%v", st, err)
	}

	// Explicit gentle-ai with missing binary must fail closed
	st, err := SetBackend(repo, "repo", BackendGentleAI)
	if err != nil {
		t.Fatal(err)
	}
	if st.Configured != BackendGentleAI || st.Effective != BackendGentleAI || st.Available {
		t.Fatalf("expected explicit gentle-ai state unavailable, got %+v", st)
	}
	if _, err := RequireGentleAIBackend(repo); err == nil {
		t.Fatal("expected RequireGentleAIBackend to fail closed when gentle-ai is missing")
	}

	// Explicit gentle-ai with incompatible binary must also fail closed
	binDir := t.TempDir()
	incompat := writeMockGentleAIScript(t, binDir, "gentle-ai-old", `{"package":{"version":"4.0.0"},"operations":[],"features":{"mandatory":[]}}`, 0, "")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", incompat)
	if _, err := RequireGentleAIBackend(repo); err == nil {
		t.Fatal("expected RequireGentleAIBackend to fail closed when gentle-ai is incompatible")
	}

	// Explicit gentle-ai with compatible binary succeeds
	compat := writeMockGentleAIScript(t, binDir, "gentle-ai-ok", compatibleCapsJSON, 0, "")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", compat)
	st, err = RequireGentleAIBackend(repo)
	if err != nil || st.Effective != BackendGentleAI || !st.Available {
		t.Fatalf("expected RequireGentleAIBackend to succeed with compatible binary, got %+v err=%v", st, err)
	}
}

func TestBackendLinkedWorktreeSharesRepoConfig(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearProbeCacheForTest()

	mainRepo := t.TempDir()
	gitExec(t, mainRepo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("# test\n"), 0o644)
	gitExec(t, mainRepo, "add", ".")
	gitExec(t, mainRepo, "commit", "-m", "chore: init")

	wtParent := t.TempDir()
	wtDir := filepath.Join(wtParent, "wt-1")
	gitExec(t, mainRepo, "worktree", "add", wtDir, "-b", "feat/wt")

	c1, err := RepoGitCommonDir(mainRepo)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := RepoGitCommonDir(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	e1, _ := filepath.EvalSymlinks(c1)
	e2, _ := filepath.EvalSymlinks(c2)
	if e1 != e2 {
		t.Fatalf("expected linked worktree common dir %q to equal main %q", e2, e1)
	}

	if _, err := SetBackend(wtDir, "repo", BackendNative); err != nil {
		t.Fatal(err)
	}
	stMain := ResolveBackend(mainRepo)
	if stMain.Configured != BackendNative || stMain.Source != "repo" {
		t.Fatalf("expected main repo to see worktree repo backend setting, got %+v", stMain)
	}

	if _, err := SetBackend(mainRepo, "repo", BackendGentleAI); err != nil {
		t.Fatal(err)
	}
	stWT := ResolveBackend(wtDir)
	if stWT.Configured != BackendGentleAI || stWT.Source != "repo" {
		t.Fatalf("expected worktree to see main repo backend setting, got %+v", stWT)
	}
}

func TestBackendRepoPermissionFallback(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	gitDir := filepath.Join(repo, ".git")
	if err := os.Chmod(gitDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(gitDir, 0o700)
		_ = os.RemoveAll(fallbackRepoDir(repo))
	})

	st, err := SetBackend(repo, "repo", BackendNative)
	if err != nil {
		t.Fatalf("expected SetBackend to succeed via fallback dir, got %v", err)
	}
	if st.Configured != BackendNative || st.Source != "repo" {
		t.Fatalf("expected repo native from fallback, got %+v", st)
	}
	if _, err := os.Stat(fallbackBackendPath(repo)); err != nil {
		t.Fatalf("expected fallback rdd-backend.json to exist: %v", err)
	}
}

func TestBackendCLIAndNativeFields(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearProbeCacheForTest()

	binDir := t.TempDir()
	compatBin := writeMockGentleAIScript(t, binDir, "gentle-ai", compatibleCapsJSON, 0, "")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", compatBin)

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// `rdd backend --cwd <repo> --json`
	out, err := captureStdout(t, func() error {
		return RunCLI([]string{"backend", "--cwd", repo, "--json"})
	})
	if err != nil {
		t.Fatalf("RunCLI backend failed: %v", err)
	}
	var st RDDBackendState
	if uErr := json.Unmarshal([]byte(out), &st); uErr != nil {
		t.Fatalf("parse backend CLI JSON: %v\n%s", uErr, out)
	}
	if st.Configured != BackendAuto || st.Effective != BackendGentleAI || st.Source != "default" {
		t.Fatalf("unexpected CLI backend status: %+v", st)
	}

	// `rdd backend status --cwd <repo> --json`
	out, err = captureStdout(t, func() error {
		return RunCLI([]string{"backend", "status", "--cwd", repo, "--json"})
	})
	if err != nil {
		t.Fatalf("RunCLI backend status failed: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Effective != BackendGentleAI {
		t.Fatalf("unexpected CLI backend status output: %+v err=%v", st, err)
	}

	// `rdd backend set native --scope repo --cwd <repo> --json`
	out, err = captureStdout(t, func() error {
		return RunCLI([]string{"backend", "set", "native", "--scope", "repo", "--cwd", repo, "--json"})
	})
	if err != nil {
		t.Fatalf("RunCLI backend set native failed: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Configured != BackendNative || st.Source != "repo" {
		t.Fatalf("unexpected CLI backend set output: %+v err=%v", st, err)
	}

	// `rdd backend set --scope global auto --cwd <repo> --json`
	out, err = captureStdout(t, func() error {
		return RunCLI([]string{"backend", "set", "--scope", "global", "auto", "--cwd", repo, "--json"})
	})
	if err != nil {
		t.Fatalf("RunCLI backend set global auto failed: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Configured != BackendNative || st.Source != "repo" {
		t.Fatalf("expected repo native to still take precedence, got %+v err=%v", st, err)
	}

	// Error cases
	for _, badArgs := range [][]string{
		{"backend", "set"},
		{"backend", "set", "bogus", "--cwd", repo},
		{"backend", "set", "native", "--scope", "bogus", "--cwd", repo},
		{"backend", "unknown"},
	} {
		if err := RunCLI(badArgs); err == nil {
			t.Errorf("expected RunCLI(%v) to fail", badArgs)
		}
	}

	// Usage text must advertise `backend`
	helpOut, err := captureStdout(t, func() error {
		return RunCLI([]string{"--help"})
	})
	if err != nil || !strings.Contains(helpOut, "backend") {
		t.Fatalf("expected --help output to mention backend, got %q err=%v", helpOut, err)
	}

	// Native Assessment, Receipt, and StatusReport include backend: "native"
	a, err := Assess(AssessOptions{Cwd: repo})
	if err != nil || a.Backend != BackendNative {
		t.Fatalf("expected Assess Backend=native, got %+v err=%v", a, err)
	}
	rec, err := Freeze(repo, "", false, []string{"review-risk"}, "native check")
	if err != nil || rec.Backend != BackendNative {
		t.Fatalf("expected Freeze Backend=native, got %+v err=%v", rec, err)
	}
	rep, err := Status(repo, rec.LineageID)
	if err != nil || rep.Backend != BackendNative || rep.BackendState == nil {
		t.Fatalf("expected Status Backend=native and BackendState populated, got %+v err=%v", rep, err)
	}
}

func TestProbeGentleAIHookAndNonRepoBehavior(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "disabled")
	clearProbeCacheForTest()

	nonRepo := t.TempDir()
	st := ResolveBackend(nonRepo)
	if st.Configured != BackendAuto || st.Effective != BackendNative || st.Source != "default" || st.Available {
		t.Fatalf("expected ResolveBackend outside git repo to fall back cleanly, got %+v", st)
	}
	if _, err := SetBackend(nonRepo, "repo", BackendNative); err == nil {
		t.Fatal("expected SetBackend with scope=repo outside git repo to return error")
	}

	// Injectable probe hook
	SetProbeHookForTest(func() ProbeResult {
		return ProbeResult{
			Binary:    "/mock/gentle-ai",
			Version:   "5.2.0",
			Available: true,
			Reason:    "mocked compatible gentle-ai",
		}
	})
	t.Cleanup(func() { SetProbeHookForTest(nil) })

	st = ResolveBackend(nonRepo)
	if st.Effective != BackendGentleAI || !st.Available || st.Binary != "/mock/gentle-ai" || st.GentleAIVersion != "5.2.0" {
		t.Fatalf("expected injected probe hook to drive ResolveBackend, got %+v", st)
	}
}

func TestBackendNativeSkipsProbeHook(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	if _, err := SetBackend(repo, "repo", BackendNative); err != nil {
		t.Fatal(err)
	}

	probeCalls := 0
	SetProbeHookForTest(func() ProbeResult {
		probeCalls++
		return ProbeResult{
			Binary:    "/mock/gentle-ai",
			Version:   "5.2.0",
			Available: true,
		}
	})
	t.Cleanup(func() { SetProbeHookForTest(nil) })

	st := ResolveBackend(repo)
	if probeCalls != 0 {
		t.Fatalf("expected ProbeGentleAI not to be called when native is forced, got %d calls", probeCalls)
	}
	if st.Configured != BackendNative || st.Effective != BackendNative || st.Available {
		t.Fatalf("expected forced native state, got %+v", st)
	}
}

func TestBackendSandboxBlockedFailsClosedInAutoAndExplicit(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	binDir := t.TempDir()
	blockedBin := filepath.Join(binDir, "gentle-ai-blocked")
	script := "#!/bin/sh\n" +
		"echo 'open /Users/test/.gentle-ai/state.json: operation not permitted' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(blockedBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", blockedBin)

	probe := ProbeGentleAI()
	if probe.Available || !probe.SandboxBlocked || !strings.Contains(probe.Reason, "operation not permitted") {
		t.Fatalf("expected ProbeGentleAI to mark SandboxBlocked=true and capture stderr reason, got %+v", probe)
	}

	// Default auto mode must fail closed with ErrGentleAISandboxBlocked (never fall back to native)
	st := ResolveBackend(repo)
	if st.Effective != BackendGentleAI || st.Available || !st.SandboxBlocked {
		t.Fatalf("expected auto resolution when sandbox-blocked to stay fail-closed (effective=gentle-ai, available=false, sandbox_blocked=true), got %+v", st)
	}
	if _, err := RequireGentleAIBackend(repo); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected RequireGentleAIBackend in auto mode to return ErrGentleAISandboxBlocked, got %v", err)
	}

	// Explicit gentle-ai mode must also fail closed with ErrGentleAISandboxBlocked
	if _, err := SetBackend(repo, "repo", BackendGentleAI); err != nil {
		t.Fatal(err)
	}
	if _, err := RequireGentleAIBackend(repo); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected RequireGentleAIBackend in explicit gentle-ai mode to return ErrGentleAISandboxBlocked, got %v", err)
	}

	// Permission denied variant and non-sandbox stderr propagation
	clearProbeCacheForTest()
	permDeniedBin := filepath.Join(binDir, "gentle-ai-eperm2")
	if err := os.WriteFile(permDeniedBin, []byte("#!/bin/sh\necho 'permission denied accessing .git/gentle-ai' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", permDeniedBin)
	if _, err := SetBackend(repo, "repo", BackendAuto); err != nil {
		t.Fatal(err)
	}
	if _, err := RequireGentleAIBackend(repo); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected permission denied to return ErrGentleAISandboxBlocked in auto mode, got %v", err)
	}

	// Non-sandbox failure still falls back to native in auto mode, while preserving stderr in Reason
	clearProbeCacheForTest()
	otherFailBin := filepath.Join(binDir, "gentle-ai-fail")
	if err := os.WriteFile(otherFailBin, []byte("#!/bin/sh\necho 'boom-stderr-detail' >&2\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", otherFailBin)
	probeOther := ProbeGentleAI()
	if probeOther.SandboxBlocked || !strings.Contains(probeOther.Reason, "boom-stderr-detail") {
		t.Fatalf("expected non-sandbox probe failure to keep SandboxBlocked=false and include stderr in Reason, got %+v", probeOther)
	}
	stOther, err := RequireGentleAIBackend(repo)
	if err != nil || stOther.Effective != BackendNative {
		t.Fatalf("expected non-sandbox failure in auto mode to fall back to native, got %+v err=%v", stOther, err)
	}
}

func TestBackendPrimaryWinsOverNewerFallback(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(fallbackBackendPath(repo))) })

	if _, err := SetBackend(repo, "repo", BackendNative); err != nil {
		t.Fatal(err)
	}

	fbPath := fallbackBackendPath(repo)
	if err := writePrivateJSON(fbPath, backendFile{Backend: BackendGentleAI}); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(fbPath, future, future); err != nil {
		t.Fatal(err)
	}

	st := ResolveBackend(repo)
	if st.Configured != BackendNative || st.Source != "repo" {
		t.Fatalf("expected primary repo rdd-backend.json to win over newer fallback, got %+v", st)
	}
}

func TestBackendLinkedWorktreeFallbackPathMatchesMainRepo(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearProbeCacheForTest()

	mainRepo := t.TempDir()
	gitExec(t, mainRepo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("# test\n"), 0o644)
	gitExec(t, mainRepo, "add", ".")
	gitExec(t, mainRepo, "commit", "-m", "chore: init")

	subDir := filepath.Join(mainRepo, "nested", "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	wtParent := t.TempDir()
	wtDir := filepath.Join(wtParent, "wt-fallback")
	gitExec(t, mainRepo, "worktree", "add", wtDir, "-b", "feat/wt-fb")

	fbMain := fallbackBackendPath(mainRepo)
	fbSub := fallbackBackendPath(subDir)
	fbWT := fallbackBackendPath(wtDir)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(fbMain)) })

	if fbMain != fbSub || fbMain != fbWT {
		t.Fatalf("expected identical fallbackBackendPath across main (%q), subdir (%q), and worktree (%q)", fbMain, fbSub, fbWT)
	}

	// Simulate unwritable common .git dir: worktree and main share the fallback file
	gitDir := filepath.Join(mainRepo, ".git")
	if err := os.Chmod(gitDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitDir, 0o700) })

	if _, err := SetBackend(mainRepo, "repo", BackendNative); err != nil {
		t.Fatalf("SetBackend fallback failed: %v", err)
	}
	stWT := ResolveBackend(wtDir)
	if stWT.Configured != BackendNative || stWT.Source != "repo" {
		t.Fatalf("expected linked worktree to read main repo fallback backend, got %+v", stWT)
	}
}

func TestProbeGentleAIEROFSAndTransientNotCached(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	binDir := t.TempDir()

	// 1. EROFS error in probe must set SandboxBlocked=true and fail closed
	erofsBin := filepath.Join(binDir, "gentle-ai-erofs")
	if err := os.WriteFile(erofsBin, []byte("#!/bin/sh\necho 'open /repo/.git/gentle-ai: read-only file system' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", erofsBin)
	probeEROFS := ProbeGentleAI()
	if probeEROFS.Available || !probeEROFS.SandboxBlocked {
		t.Fatalf("expected EROFS probe to set SandboxBlocked=true, got %+v", probeEROFS)
	}
	if _, err := RequireGentleAIBackend(repo); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected EROFS to fail closed with ErrGentleAISandboxBlocked, got %v", err)
	}

	// 2. Transient probe failure must NOT be permanently cached and must recover on next ProbeGentleAI()
	clearProbeCacheForTest()
	marker := filepath.Join(binDir, "first-fail.flag")
	counter := filepath.Join(binDir, "transient-calls.txt")
	flakyBin := filepath.Join(binDir, "gentle-ai-flaky")
	flakyScript := "#!/bin/sh\n" +
		"printf 'x\\n' >> " + shellSingleQuote(counter) + "\n" +
		"if [ ! -f " + shellSingleQuote(marker) + " ]; then\n" +
		"  touch " + shellSingleQuote(marker) + "\n" +
		"  echo 'temporary failure' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"printf '%s\\n' " + shellSingleQuote(compatibleCapsJSON) + "\n"
	if err := os.WriteFile(flakyBin, []byte(flakyScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", flakyBin)

	p1 := ProbeGentleAI()
	if p1.Available {
		t.Fatalf("expected first transient failure probe to be unavailable, got %+v", p1)
	}
	p2 := ProbeGentleAI()
	if !p2.Available || p2.Version != "5.2.0" {
		t.Fatalf("expected second ProbeGentleAI call to recover after transient failure, got %+v", p2)
	}
	// Third call should hit cache now that Available==true
	p3 := ProbeGentleAI()
	if !p3.Available {
		t.Fatalf("expected third call to return cached available result, got %+v", p3)
	}
	rawCalls, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(rawCalls), "\n"); lines != 2 {
		t.Fatalf("expected 2 total binary invocations (transient failure not cached, success cached), got %d", lines)
	}
}

func TestResolveGentleAIBinaryFallbackWithEmptyPATH(t *testing.T) {
	t.Run("finds_executable_in_HOME_go_bin", func(t *testing.T) {
		clearProbeCacheForTest()
		home := t.TempDir()
		goBinDir := filepath.Join(home, "go", "bin")
		if err := os.MkdirAll(goBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		binPath := writeMockGentleAIScript(t, goBinDir, "gentle-ai", compatibleCapsJSON, 0, "")

		t.Setenv("PATH", "")
		t.Setenv("GOPATH", "")
		t.Setenv("HOME", home)
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "")

		got, err := resolveGentleAIBinary()
		if err != nil {
			t.Fatalf("resolveGentleAIBinary() error = %v", err)
		}
		if got != binPath {
			t.Fatalf("resolveGentleAIBinary() = %q, want %q", got, binPath)
		}

		probe := ProbeGentleAI()
		if !probe.Available || probe.Binary != binPath || probe.Version != "5.2.0" {
			t.Fatalf("ProbeGentleAI() = %+v, want Available=true Binary=%q Version=5.2.0", probe, binPath)
		}
	})

	t.Run("finds_executable_in_GOPATH_bin_first", func(t *testing.T) {
		clearProbeCacheForTest()
		home := t.TempDir()
		gopath := t.TempDir()
		gopathBinDir := filepath.Join(gopath, "bin")
		homeGoBinDir := filepath.Join(home, "go", "bin")
		if err := os.MkdirAll(gopathBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(homeGoBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		gopathBin := writeMockGentleAIScript(t, gopathBinDir, "gentle-ai", compatibleCapsJSON, 0, "")
		_ = writeMockGentleAIScript(t, homeGoBinDir, "gentle-ai", compatibleCapsJSON, 0, "")

		t.Setenv("PATH", "")
		t.Setenv("GOPATH", gopath)
		t.Setenv("HOME", home)
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "")

		got, err := resolveGentleAIBinary()
		if err != nil {
			t.Fatalf("resolveGentleAIBinary() error = %v", err)
		}
		if got != gopathBin {
			t.Fatalf("resolveGentleAIBinary() = %q, want GOPATH binary %q", got, gopathBin)
		}
	})

	t.Run("skips_directories_and_non_executable_files_and_finds_local_bin", func(t *testing.T) {
		clearProbeCacheForTest()
		home := t.TempDir()
		gopath := t.TempDir()

		// Directory named gentle-ai in GOPATH/bin must be ignored.
		if err := os.MkdirAll(filepath.Join(gopath, "bin", "gentle-ai"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Non-executable 0o644 file in $HOME/go/bin/gentle-ai must be ignored.
		homeGoBinDir := filepath.Join(home, "go", "bin")
		if err := os.MkdirAll(homeGoBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeGoBinDir, "gentle-ai"), []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Executable in $HOME/.local/bin/gentle-ai should be selected.
		localBinDir := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(localBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		localBin := writeMockGentleAIScript(t, localBinDir, "gentle-ai", compatibleCapsJSON, 0, "")

		t.Setenv("PATH", "")
		t.Setenv("GOPATH", gopath)
		t.Setenv("HOME", home)
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "")

		got, err := resolveGentleAIBinary()
		if err != nil {
			t.Fatalf("resolveGentleAIBinary() error = %v", err)
		}
		if got != localBin {
			t.Fatalf("resolveGentleAIBinary() = %q, want %q", got, localBin)
		}

		probe := ProbeGentleAI()
		if !probe.Available || probe.Binary != localBin {
			t.Fatalf("ProbeGentleAI() = %+v, want Available=true Binary=%q", probe, localBin)
		}
	})

	t.Run("finds_executable_in_HOME_gentle_ai_bin", func(t *testing.T) {
		clearProbeCacheForTest()
		home := t.TempDir()
		gaBinDir := filepath.Join(home, ".gentle-ai", "bin")
		if err := os.MkdirAll(gaBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		gaBin := writeMockGentleAIScript(t, gaBinDir, "gentle-ai", compatibleCapsJSON, 0, "")

		t.Setenv("PATH", "")
		t.Setenv("GOPATH", "")
		t.Setenv("HOME", home)
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "")

		got, err := resolveGentleAIBinary()
		if err != nil {
			t.Fatalf("resolveGentleAIBinary() error = %v", err)
		}
		if got != gaBin {
			t.Fatalf("resolveGentleAIBinary() = %q, want %q", got, gaBin)
		}
	})

	t.Run("still_respects_GENTLE_ODD_GENTLE_AI_BIN_none", func(t *testing.T) {
		clearProbeCacheForTest()
		home := t.TempDir()
		goBinDir := filepath.Join(home, "go", "bin")
		if err := os.MkdirAll(goBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = writeMockGentleAIScript(t, goBinDir, "gentle-ai", compatibleCapsJSON, 0, "")

		t.Setenv("PATH", "")
		t.Setenv("GOPATH", "")
		t.Setenv("HOME", home)
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")

		probe := ProbeGentleAI()
		if probe.Available || !strings.Contains(probe.Reason, "disabled") {
			t.Fatalf("expected disabled ProbeResult when GENTLE_ODD_GENTLE_AI_BIN=none, got %+v", probe)
		}
	})
}
