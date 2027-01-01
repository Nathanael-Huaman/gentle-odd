package sidebar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/telemetry"
)

func isolatePerSessionEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))
	t.Setenv("GENTLE_ODD_BRAIN_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_AGY_BIN", filepath.Join(t.TempDir(), "missing-agy"))
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	if err := telemetry.SaveQuotaCache(&telemetry.QuotaSnapshot{
		FetchedAt: time.Now().UTC(),
		Groups: []telemetry.QuotaGroup{
			{
				Name: "Gemini Models",
				Buckets: []telemetry.QuotaBucket{
					{ID: "g-5h", Window: "5h", RemainingFraction: 0.90},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	origClient := engramHTTPClient
	engramHTTPClient = &http.Client{
		Timeout: 100 * time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Body:       http.NoBody,
				Header:     make(http.Header),
			}, nil
		}),
	}
	t.Cleanup(func() {
		engramHTTPClient = origClient
	})
}

func TestPerSessionDefaultIsolationAndTasksRule(t *testing.T) {
	isolatePerSessionEnv(t)
	repo := t.TempDir()

	// Create two task files in odd/tasks/.
	tasksDir := filepath.Join(repo, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	taskA := filepath.Join(tasksDir, "alpha.md")
	taskB := filepath.Join(tasksDir, "beta.md")
	if err := os.WriteFile(taskA, []byte("## Tasks\n- [x] T1 | Alpha task | done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-1 * time.Hour)
	_ = os.Chtimes(taskA, old, old)
	if err := os.WriteFile(taskB, []byte("## Tasks\n- [ ] T1 | Beta task | in_progress\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sidA := "aaaa1111-2222-3333-4444-555555555555"
	sidB := "bbbb1111-2222-3333-4444-555555555555"

	// Session A has job-a, agent-a, model usage, and touched odd/tasks/alpha.md.
	if err := telemetry.RecordStatuslineForSession(repo, sidA, "gemini-4-neon-high", 22, true); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.RecordSessionTaskFile(repo, sidA, "odd/tasks/alpha.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := telemetry.StartJobForSession(repo, sidA, "test-alpha", "go test ./alpha"); err != nil {
		t.Fatal(err)
	}
	agA, err := telemetry.StartAgentForSession(repo, sidA, "gentle-ai-worker", "gemini-4-neon-high", "high")
	if err != nil {
		t.Fatal(err)
	}
	if err := telemetry.FinishAgentWithModelForSession(repo, sidA, agA, "done", "gemini-4-neon-high", 0, &telemetry.TokenUsage{
		InputTokens:  1000,
		OutputTokens: 200,
		TotalTokens:  1200,
	}); err != nil {
		t.Fatal(err)
	}

	// Ensure sidB has a strictly newer UpdatedAt by sleeping briefly.
	time.Sleep(15 * time.Millisecond)

	// Session B has NO TaskFile, different model, and its own job.
	if err := telemetry.RecordStatuslineForSession(repo, sidB, "claude-sonnet-5-5-high", 48, true); err != nil {
		t.Fatal(err)
	}
	if _, err := telemetry.StartJobForSession(repo, sidB, "test-beta", "go test ./beta"); err != nil {
		t.Fatal(err)
	}

	// Default view is session (newest = sidB); empty TaskFile falls back to active incomplete repo task file (beta.md) per S5,
	// while jobs/agents/models stay isolated to Session B.
	snapOut := captureStdout(t, func() {
		if err := RunCLI([]string{"--snapshot", "--cwd", repo, "--no-color"}); err != nil {
			t.Fatalf("RunCLI --snapshot failed: %v", err)
		}
	})
	if !strings.Contains(snapOut, "TASKS · beta (0/1)") || !strings.Contains(snapOut, "Beta task") {
		t.Fatalf("expected session B with empty TaskFile to fall back to incomplete repo task file (beta):\n%s", snapOut)
	}
	if strings.Contains(snapOut, "Alpha task") {
		t.Fatalf("session B must not borrow completed alpha.md:\n%s", snapOut)
	}
	if !strings.Contains(snapOut, "test-beta") || strings.Contains(snapOut, "test-alpha") {
		t.Fatalf("session B must show only test-beta job:\n%s", snapOut)
	}

	// Pinning --session sidA shows Session A's jobs, agents, models, and odd/tasks/alpha.md.
	snapAOut := captureStdout(t, func() {
		if err := RunCLI([]string{"--snapshot", "--cwd", repo, "--session", sidA, "--no-color"}); err != nil {
			t.Fatalf("RunCLI --session sidA failed: %v", err)
		}
	})
	if !strings.Contains(snapAOut, "TASKS · alpha (1/1)") || !strings.Contains(snapAOut, "Alpha task") {
		t.Fatalf("session A missing alpha tasks:\n%s", snapAOut)
	}
	if !strings.Contains(snapAOut, "test-alpha") || strings.Contains(snapAOut, "test-beta") {
		t.Fatalf("session A must show only test-alpha:\n%s", snapAOut)
	}

	// --view project aggregates both sessions and renders latest odd/tasks/*.md (beta.md).
	projOut := captureStdout(t, func() {
		if err := RunCLI([]string{"--snapshot", "--cwd", repo, "--view", "project", "--no-color"}); err != nil {
			t.Fatalf("RunCLI --view project failed: %v", err)
		}
	})
	if !strings.Contains(projOut, "TASKS · beta (0/1)") || !strings.Contains(projOut, "Beta task") {
		t.Fatalf("project view should render latest odd/tasks/*.md (beta):\n%s", projOut)
	}
	if !strings.Contains(projOut, "test-alpha") || !strings.Contains(projOut, "test-beta") {
		t.Fatalf("project view should aggregate jobs from both sessions:\n%s", projOut)
	}
	if !strings.Contains(projOut, "project · 2 chats") {
		t.Fatalf("project view header missing chat count:\n%s", projOut)
	}
}

func TestStatuslinePerSessionAndScopeBinding(t *testing.T) {
	isolateStatuslineEnv(t)
	repoDir := initTestGitRepoForStatusline(t, "feat/scope-bind")

	scopeID := "scope-deadbeef12345678"
	convID := "cccc1111-2222-3333-4444-555555555555"
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", scopeID)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", convID)

	payload := `{"model":"gemini-4-hydrogen-high","context_pct":33,"workspace":{"current_dir":"` + filepath.ToSlash(repoDir) + `"}}`
	var out bytes.Buffer
	if err := RunStatuslineCLI([]string{"--no-color"}, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("RunStatuslineCLI failed: %v", err)
	}

	sessState, err := telemetry.LoadSessionState(repoDir, convID)
	if err != nil {
		t.Fatalf("LoadSessionState failed: %v", err)
	}
	if sessState.Session.ActiveModel != "gemini-4-hydrogen-high" || sessState.Session.ContextPct != 33 {
		t.Fatalf("unexpected session state: %+v", sessState.Session)
	}

	boundConv, found := telemetry.ResolveScopeConversation(scopeID, repoDir)
	if !found || boundConv != convID {
		t.Fatalf("ResolveScopeConversation = (%q, %v), want (%q, true)", boundConv, found, convID)
	}

	// Legacy repo state must remain untouched when sessionID is known.
	legacyState, err := telemetry.LoadRepoState(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if legacyState.Session.ActiveModel != "" {
		t.Fatalf("legacy repo state mutated unexpectedly: %+v", legacyState.Session)
	}
}

func TestRunCLIRejectsInvalidViewMode(t *testing.T) {
	isolatePerSessionEnv(t)
	err := RunCLI([]string{"--snapshot", "--cwd", t.TempDir(), "--view", "bogus"})
	if err == nil {
		t.Fatal("expected error for --view bogus")
	}
}

func TestRunSplitCLI_ForwardsScopeSessionAndEnvFallback(t *testing.T) {
	dir := t.TempDir()

	origExec := splitExecFn
	origSelf := splitExecutableFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
	})
	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }

	var gotArgs []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}

	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "scope-from-env")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-from-env")

	// 1. No flags -> prefers GENTLE_ODD_SESSION_SCOPE over ANTIGRAVITY_CONVERSATION_ID.
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", dir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI env scope failed: %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--scope scope-from-env") || strings.Contains(joined, "--session") {
		t.Fatalf("expected --scope scope-from-env without --session, got %#v", gotArgs)
	}

	// 2. No --scope in env -> falls back to ANTIGRAVITY_CONVERSATION_ID.
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", dir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI env session failed: %v", err)
	}
	joined = strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--session conv-from-env") || strings.Contains(joined, "--scope") {
		t.Fatalf("expected --session conv-from-env without --scope, got %#v", gotArgs)
	}

	// 3. Explicit --session overrides env scope.
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "scope-from-env")
	out.Reset()
	if err := RunSplitCLI([]string{"--cwd", dir, "--session", "explicit-sess", "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI explicit --session failed: %v", err)
	}
	joined = strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--session explicit-sess") || strings.Contains(joined, "scope-from-env") {
		t.Fatalf("expected explicit --session to suppress env scope, got %#v", gotArgs)
	}
}

func TestScopeLifecycleWaitingNewAndResume(t *testing.T) {
	isolatePerSessionEnv(t)
	repo := t.TempDir()

	// Seed another session in the same repo BEFORE launching a new scope.
	otherSID := "other111-2222-3333-4444-555555555555"
	if err := telemetry.RecordStatuslineForSession(repo, otherSID, "gemini-4-neon-high", 60, true); err != nil {
		t.Fatal(err)
	}
	if _, err := telemetry.StartJobForSession(repo, otherSID, "other-tab-job", "echo other"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "odd", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "odd", "tasks", "other.md"), []byte("## Tasks\n- [ ] T1 | Other tab task | in_progress\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.RecordSessionTaskFile(repo, otherSID, "odd/tasks/other.md"); err != nil {
		t.Fatal(err)
	}

	// 1. Unbound scope must show clean waiting state and NEVER borrow otherSID.
	scopeID := "scope-live-0001"
	if err := telemetry.InitScope(scopeID, repo); err != nil {
		t.Fatal(err)
	}
	snapWaiting := CollectSnapshot(context.Background(), repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewSession,
		ScopeID:        scopeID,
	})
	if snapWaiting.SessionID != "" || snapWaiting.Tasks != nil {
		t.Fatalf("unbound scope must have empty SessionID and nil Tasks, got sid=%q tasks=%+v", snapWaiting.SessionID, snapWaiting.Tasks)
	}
	if snapWaiting.Live == nil || len(snapWaiting.Live.Jobs) != 0 || len(snapWaiting.Live.Models) != 0 {
		t.Fatalf("unbound scope must have empty jobs/models, got %+v", snapWaiting.Live)
	}
	renderedWaiting := Render(snapWaiting, ViewState{Width: 50, ViewMode: ViewSession, ScopeID: scopeID}, false)
	if !strings.Contains(renderedWaiting, "session · waiting") || !strings.Contains(renderedWaiting, "no tasks in this session") {
		t.Fatalf("expected waiting header & empty session tasks:\n%s", renderedWaiting)
	}
	if strings.Contains(renderedWaiting, "other-tab-job") || strings.Contains(renderedWaiting, "Other tab task") {
		t.Fatalf("unbound scope leaked another tab session:\n%s", renderedWaiting)
	}

	// 2. Bind scope to Session A with model usage, job, agent, and TaskFile.
	sidA := "aaaa2222-1111-2222-3333-444444444444"
	if err := os.WriteFile(filepath.Join(repo, "odd", "tasks", "sess-a.md"), []byte("## Tasks\n- [x] T1 | Session A task | done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.RecordStatuslineForSession(repo, sidA, "gemini-4-hydrogen-high", 25, true); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.RecordSessionTaskFile(repo, sidA, "odd/tasks/sess-a.md"); err != nil {
		t.Fatal(err)
	}
	agA, err := telemetry.StartAgentForSession(repo, sidA, "gentle-ai-worker", "gemini-4-neon-high", "high")
	if err != nil {
		t.Fatal(err)
	}
	if err := telemetry.FinishAgentWithModelForSession(repo, sidA, agA, "done", "gemini-4-neon-high", 0, &telemetry.TokenUsage{
		InputTokens:  420_000,
		OutputTokens: 12_000,
		TotalTokens:  432_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.BindScope(scopeID, repo, sidA); err != nil {
		t.Fatal(err)
	}

	snapA := CollectSnapshot(context.Background(), repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewSession,
		ScopeID:        scopeID,
	})
	if snapA.SessionID != sidA || snapA.Tasks == nil || snapA.Tasks.Feature != "sess-a" {
		t.Fatalf("bound Session A mismatch: sid=%q tasks=%+v", snapA.SessionID, snapA.Tasks)
	}
	if snapA.TotalCostUSD == nil || *snapA.TotalCostUSD <= 0 {
		t.Fatalf("expected positive TotalCostUSD for Session A, got %v", snapA.TotalCostUSD)
	}

	// 3. Rebind scope (/new) to fresh Session B -> clears jobs/agents/models/$0, while empty TaskFile falls back to active incomplete repo task file (other.md) per S5.
	sidB := "bbbb3333-1111-2222-3333-444444444444"
	if err := telemetry.BindScope(scopeID, repo, sidB); err != nil {
		t.Fatal(err)
	}
	snapB := CollectSnapshot(context.Background(), repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewSession,
		ScopeID:        scopeID,
	})
	if snapB.SessionID != sidB || snapB.TotalCostUSD != nil {
		t.Fatalf("rebound /new Session B should be $0, got sid=%q cost=%v", snapB.SessionID, snapB.TotalCostUSD)
	}
	if snapB.Tasks == nil || snapB.Tasks.Feature != "other" {
		t.Fatalf("rebound /new Session B with empty TaskFile should fall back to incomplete repo task file (other.md), got tasks=%+v", snapB.Tasks)
	}
	if len(snapB.Live.Jobs) != 0 || len(snapB.Live.Agents) != 0 || len(snapB.Live.Models) != 0 {
		t.Fatalf("rebound /new Session B should have empty jobs/agents/models: %+v", snapB.Live)
	}

	// 4. Rebind scope (/resume) back to Session A -> restores history & TaskFile.
	if err := telemetry.BindScope(scopeID, repo, sidA); err != nil {
		t.Fatal(err)
	}
	snapResumed := CollectSnapshot(context.Background(), repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewSession,
		ScopeID:        scopeID,
	})
	if snapResumed.SessionID != sidA || snapResumed.Tasks == nil || snapResumed.Tasks.Feature != "sess-a" || snapResumed.TotalCostUSD == nil {
		t.Fatalf("resumed Session A did not restore state: sid=%q tasks=%+v cost=%v", snapResumed.SessionID, snapResumed.Tasks, snapResumed.TotalCostUSD)
	}
}

func TestProjectAggregationNoDoubleCountingAndSnapshotJSON(t *testing.T) {
	isolatePerSessionEnv(t)
	repo := t.TempDir()

	sid1 := "11110000-1111-2222-3333-444444444444"
	sid2 := "22220000-1111-2222-3333-444444444444"

	ag1, _ := telemetry.StartAgentForSession(repo, sid1, "gentle-ai-worker", "gemini-4-neon-high", "high")
	_ = telemetry.FinishAgentWithModelForSession(repo, sid1, ag1, "done", "gemini-4-neon-high", 0, &telemetry.TokenUsage{
		InputTokens:  100_000,
		OutputTokens: 10_000,
		TotalTokens:  110_000,
	})
	ag2, _ := telemetry.StartAgentForSession(repo, sid2, "gentle-ai-worker", "gemini-4-neon-high", "high")
	_ = telemetry.FinishAgentWithModelForSession(repo, sid2, ag2, "done", "gemini-4-neon-high", 0, &telemetry.TokenUsage{
		InputTokens:  200_000,
		OutputTokens: 20_000,
		TotalTokens:  220_000,
	})

	snap := CollectSnapshot(context.Background(), repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewProject,
		ScopeID:        "scope-proj-1",
	})
	if snap.ViewMode != ViewProject || snap.SessionCount != 2 || len(snap.Sessions) != 2 {
		t.Fatalf("unexpected project snapshot metadata: view=%q count=%d len=%d", snap.ViewMode, snap.SessionCount, len(snap.Sessions))
	}
	if snap.SessionID != "" {
		t.Fatalf("expected empty SessionID in project view, got %q", snap.SessionID)
	}
	m := snap.Live.Models["gemini-4-neon-high"]
	if m.Runs != 2 || m.Usage.InputTokens != 300_000 || m.Usage.OutputTokens != 30_000 {
		t.Fatalf("project model aggregation mismatch (double-counting?): %+v", m)
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"view_mode", "scope_id", "session_count", "sessions", "live"} {
		if _, ok := decoded[field]; !ok {
			t.Errorf("JSON missing %q: %s", field, string(raw))
		}
	}
}

func TestParseFeatureTaskFileValidation(t *testing.T) {
	repo := t.TempDir()
	tasksDir := filepath.Join(repo, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	validFile := filepath.Join(tasksDir, "valid.md")
	if err := os.WriteFile(validFile, []byte("## Tasks\n- [x] T1 | Valid | done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(repo, "secret.md")
	if err := os.WriteFile(outsideFile, []byte("## Tasks\n- [ ] T1 | Secret | pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkEscape := filepath.Join(tasksDir, "escape.md")
	_ = os.Symlink(outsideFile, symlinkEscape)

	if ft := ParseFeatureTaskFile(repo, "odd/tasks/valid.md"); ft == nil || ft.Feature != "valid" || ft.Done != 1 {
		t.Fatalf("valid ParseFeatureTaskFile failed: %+v", ft)
	}
	if ft := ParseFeatureTaskFile(repo, `odd\tasks\valid.md`); ft == nil || ft.Feature != "valid" {
		t.Fatalf("windows-slash ParseFeatureTaskFile failed: %+v", ft)
	}

	for _, bad := range []string{
		"",
		"   ",
		"/etc/passwd",
		"../secret.md",
		"odd/tasks/../secret.md",
		"odd/tasks/sub/nested.md",
		"odd/tasks/missing.md",
		"odd/tasks/not-md.txt",
		"odd/tasks/.md",
		"odd/tasks/escape.md",
		"odd/tasks/valid\x00.md",
	} {
		if got := ParseFeatureTaskFile(repo, bad); got != nil {
			t.Errorf("ParseFeatureTaskFile(%q) = %+v, want nil", bad, got)
		}
	}

	// Symlinked repoRoot still resolves its own odd/tasks/valid.md.
	repoAlias := filepath.Join(t.TempDir(), "repo-alias")
	if err := os.Symlink(repo, repoAlias); err != nil {
		t.Fatal(err)
	}
	if ft := ParseFeatureTaskFile(repoAlias, "odd/tasks/valid.md"); ft == nil || ft.Feature != "valid" || ft.Done != 1 {
		t.Fatalf("symlinked repoRoot ParseFeatureTaskFile failed: %+v", ft)
	}

	// Symlinked odd/tasks directory pointing outside the repo must be rejected.
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.md"), []byte("## Tasks\n- [x] T1 | Outside | done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoSymTasks := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoSymTasks, "odd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoSymTasks, "odd", "tasks")); err != nil {
		t.Fatal(err)
	}
	if got := ParseFeatureTaskFile(repoSymTasks, "odd/tasks/secret.md"); got != nil {
		t.Fatalf("ParseFeatureTaskFile accepted symlinked odd/tasks outside repo: %+v", got)
	}

	// Symlinked odd directory pointing outside the repo must also be rejected.
	outsideOdd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outsideOdd, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideOdd, "tasks", "secret.md"), []byte("## Tasks\n- [x] T1 | OutsideOdd | done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoSymOdd := t.TempDir()
	if err := os.Symlink(outsideOdd, filepath.Join(repoSymOdd, "odd")); err != nil {
		t.Fatal(err)
	}
	if got := ParseFeatureTaskFile(repoSymOdd, "odd/tasks/secret.md"); got != nil {
		t.Fatalf("ParseFeatureTaskFile accepted symlinked odd dir outside repo: %+v", got)
	}
}

func TestWatchHotkeysViewAndSessionCycle(t *testing.T) {
	s1 := "sess-1111-aaaa"
	s2 := "sess-2222-bbbb"

	// 1. With --scope: cycle s1 -> s2 -> clears manual pin back to scope.
	view := ViewState{
		Width:           50,
		ViewMode:        ViewSession,
		ScopeID:         "scope-watch-1",
		ActiveSessionID: s1,
		Sessions: []telemetry.SessionSummary{
			{ConversationID: s1},
			{ConversationID: s2},
		},
	}

	// 'v' toggles session -> project -> session and resets scroll.
	view.ScrollOffset = 4
	quit, refresh := applyWatchKey(&view, "v", 10)
	if quit || !refresh || view.ViewMode != ViewProject || view.ScrollOffset != 0 {
		t.Fatalf("v toggle failed: quit=%v refresh=%v view=%+v", quit, refresh, view)
	}
	quit, refresh = applyWatchKey(&view, "v", 10)
	if quit || !refresh || view.ViewMode != ViewSession || view.ScrollOffset != 0 {
		t.Fatalf("second v toggle failed: quit=%v refresh=%v view=%+v", quit, refresh, view)
	}
	quit, refresh = applyWatchKey(&view, "v", 10)
	if quit || !refresh || view.ViewMode != ViewProject || view.ScrollOffset != 0 {
		t.Fatalf("third v toggle failed: quit=%v refresh=%v view=%+v", quit, refresh, view)
	}

	// 's' from project switches to session view on newest session (s1).
	quit, refresh = applyWatchKey(&view, "s", 10)
	if quit || !refresh || view.ViewMode != ViewSession || view.SessionID != s1 {
		t.Fatalf("s from project failed: quit=%v refresh=%v view=%+v", quit, refresh, view)
	}

	// 's' advances s1 -> s2.
	_, _ = applyWatchKey(&view, "s", 10)
	if view.SessionID != s2 {
		t.Fatalf("expected s2 after cycling from s1, got %q", view.SessionID)
	}

	// 's' past last session with --scope clears manual pin (returns to scope).
	_, _ = applyWatchKey(&view, "s", 10)
	if view.SessionID != "" {
		t.Fatalf("expected empty SessionID to resume following --scope, got %q", view.SessionID)
	}

	// 1b. With --scope following the LAST session in view.Sessions (SessionID == ""),
	// pressing 's' must wrap cleanly to Sessions[0] instead of no-oping.
	viewScopeLast := ViewState{
		Width:           50,
		ViewMode:        ViewSession,
		ScopeID:         "scope-watch-last",
		ActiveSessionID: s2,
		Sessions: []telemetry.SessionSummary{
			{ConversationID: s1},
			{ConversationID: s2},
		},
	}
	_, _ = applyWatchKey(&viewScopeLast, "s", 10)
	if viewScopeLast.SessionID != s1 {
		t.Fatalf("expected 's' from last scoped session to wrap to %q, got %q", s1, viewScopeLast.SessionID)
	}
	_, _ = applyWatchKey(&viewScopeLast, "s", 10)
	if viewScopeLast.SessionID != s2 {
		t.Fatalf("expected second 's' to advance to %q, got %q", s2, viewScopeLast.SessionID)
	}
	_, _ = applyWatchKey(&viewScopeLast, "s", 10)
	if viewScopeLast.SessionID != "" {
		t.Fatalf("expected third 's' to clear manual pin back to scope, got %q", viewScopeLast.SessionID)
	}

	// 1c. With --scope and single session, pressing 's' toggles manual pin cleanly.
	viewScopeSingle := ViewState{
		Width:           50,
		ViewMode:        ViewSession,
		ScopeID:         "scope-watch-single",
		ActiveSessionID: s1,
		Sessions:        []telemetry.SessionSummary{{ConversationID: s1}},
	}
	_, _ = applyWatchKey(&viewScopeSingle, "s", 10)
	if viewScopeSingle.SessionID != s1 {
		t.Fatalf("expected 's' on single scoped session to pin %q, got %q", s1, viewScopeSingle.SessionID)
	}
	_, _ = applyWatchKey(&viewScopeSingle, "s", 10)
	if viewScopeSingle.SessionID != "" {
		t.Fatalf("expected second 's' on single scoped session to clear pin, got %q", viewScopeSingle.SessionID)
	}

	// 2. Without --scope: 's' wraps around s1 -> s2 -> s1.
	viewNoScope := ViewState{
		Width:           50,
		ViewMode:        ViewSession,
		ActiveSessionID: s1,
		Sessions: []telemetry.SessionSummary{
			{ConversationID: s1},
			{ConversationID: s2},
		},
	}
	_, _ = applyWatchKey(&viewNoScope, "s", 10)
	if viewNoScope.SessionID != s2 {
		t.Fatalf("expected s2 without scope, got %q", viewNoScope.SessionID)
	}
	_, _ = applyWatchKey(&viewNoScope, "s", 10)
	if viewNoScope.SessionID != s1 {
		t.Fatalf("expected wrap-around to s1 without scope, got %q", viewNoScope.SessionID)
	}
}

func TestRenderWidthsAndHeaderSanitization(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.ViewMode = ViewSession
	snap.SessionID = "abcd1234-5678-90ab-cdef-\x1b[31mevil\x07"
	snap.SessionCount = 3
	snap.Sessions = []telemetry.SessionSummary{
		{ConversationID: snap.SessionID},
		{ConversationID: "other-2"},
		{ConversationID: "other-3"},
	}

	for _, width := range []int{38, 50, 64} {
		for _, color := range []bool{false, true} {
			out := Render(snap, ViewState{Width: width}, color)
			if strings.Contains(out, "\x1b[31m") || strings.Contains(out, "\x07") {
				t.Fatalf("unsanitized control sequence leaked at width=%d color=%v:\n%q", width, color, out)
			}
			plain := cliout.StripANSI(out)
			switch {
			case width >= 54:
				if !strings.Contains(plain, "v view · s chat · l lang · t") {
					t.Fatalf("footer missing 'v view · s chat · l lang · t' at width=%d:\n%s", width, plain)
				}
			case width >= 50:
				if !strings.Contains(plain, "v · s chat · l · t") {
					t.Fatalf("footer missing 'v · s chat · l · t' at width=%d:\n%s", width, plain)
				}
			default:
				if !strings.Contains(plain, "v · s · l · t") {
					t.Fatalf("footer missing compact 'v · s · l · t' hints at width=%d:\n%s", width, plain)
				}
			}
			if !strings.Contains(plain, "session · abcd1234 (1/3)") {
				t.Fatalf("header missing sanitized session indicator at width=%d:\n%s", width, plain)
			}
			for i, ln := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
				if w := cliout.VisibleLen(ln); w != width {
					t.Fatalf("line %d width = %d, want %d (color=%v): %q", i, w, width, color, ln)
				}
			}
		}
	}
}

func TestStartScopeInitCleanupAndIDFormat(t *testing.T) {
	isolatePerSessionEnv(t)
	repo := t.TempDir()

	id := defaultStartNewScopeID()
	if !strings.HasPrefix(id, "scope-") || len(id) != 22 {
		t.Fatalf("defaultStartNewScopeID() = %q, want scope- + 16 hex chars", id)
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

	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		return []byte("%55\n"), nil
	}
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")

	// 1. Default run initializes scope before agy runs, and removes it on exit.
	const scopeAuto = "scope-autoclose-1111"
	wantScope := scopeAuto
	startNewScopeIDFn = func() string { return scopeAuto }
	sawInitDuringAgy := false
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		if scopeID != wantScope {
			t.Errorf("agy scopeID = %q, want %q", scopeID, wantScope)
		}
		if convID, found := telemetry.ResolveScopeConversation(wantScope, repo); found && convID == "" {
			sawInitDuringAgy = true
		}
		return nil
	}
	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", repo}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI failed: %v", err)
	}
	if !sawInitDuringAgy {
		t.Fatal("expected scope file to be initialized (unbound) before agy ran")
	}
	if _, err := telemetry.ResolveScope(scopeAuto); !os.IsNotExist(err) {
		t.Fatalf("expected scope file removed after exit, got err=%v", err)
	}

	// 2. --keep-sidebar preserves scope file after agy exits.
	const scopeKeep = "scope-keepside-2222"
	wantScope = scopeKeep
	sawInitDuringAgy = false
	startNewScopeIDFn = func() string { return scopeKeep }
	if err := RunStartCLI([]string{"--cwd", repo, "--keep-sidebar"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --keep-sidebar failed: %v", err)
	}
	if !sawInitDuringAgy {
		t.Fatal("expected scope file to be initialized (unbound) during --keep-sidebar run")
	}
	if _, err := telemetry.ResolveScope(scopeKeep); err != nil {
		t.Fatalf("expected --keep-sidebar to preserve scope file, got err=%v", err)
	}
}

func TestRunSplitCLI_RejectsUnsafeFlagsAndIgnoresUnsafeEnv(t *testing.T) {
	dir := t.TempDir()

	origExec := splitExecFn
	origSelf := splitExecutableFn
	t.Cleanup(func() {
		splitExecFn = origExec
		splitExecutableFn = origSelf
	})
	splitExecutableFn = func() (string, error) { return "/opt/bin/gentle-odd", nil }

	execCalled := false
	var gotArgs []string
	splitExecFn = func(name string, args ...string) ([]byte, error) {
		execCalled = true
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}

	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

	badIDs := []string{
		"-evil",
		"--option",
		"bad\nid",
		"bad\rid",
		"bad\x00id",
		"bad\x7fid",
		"bad id",
		"bad\tid",
		"bad;rm",
		"bad$(id)",
		"bad`id`",
		"bad'quote'",
		`bad"quote"`,
		"bad&bg",
		"bad|pipe",
	}

	for _, bad := range badIDs {
		for _, flagName := range []string{"--scope", "--session"} {
			execCalled = false
			var out bytes.Buffer
			err := RunSplitCLI([]string{"--cwd", dir, flagName, bad, "--no-color"}, &out)
			if err == nil {
				t.Errorf("RunSplitCLI(%s %q) succeeded, want error", flagName, bad)
			}
			if execCalled {
				t.Errorf("RunSplitCLI(%s %q) invoked splitExecFn despite invalid flag", flagName, bad)
			}
		}
	}

	// Unsafe env values are ignored cleanly without failing or embedding tokens.
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "-evil")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "bad\nsession")
	var out bytes.Buffer
	if err := RunSplitCLI([]string{"--cwd", dir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI with unsafe env failed: %v", err)
	}
	for _, arg := range gotArgs {
		if arg == "--scope" || arg == "--session" || arg == "-evil" || strings.Contains(arg, "bad\nsession") {
			t.Fatalf("unsafe env token leaked into tmux args: %#v", gotArgs)
		}
	}

	// Unsafe GENTLE_ODD_SESSION_SCOPE falls back to safe ANTIGRAVITY_CONVERSATION_ID.
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "scope;evil")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-safe-123")
	out.Reset()
	gotArgs = nil
	if err := RunSplitCLI([]string{"--cwd", dir, "--no-color"}, &out); err != nil {
		t.Fatalf("RunSplitCLI fallback with unsafe scope env failed: %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--session conv-safe-123") || strings.Contains(joined, "--scope") {
		t.Fatalf("expected safe --session fallback without --scope, got %#v", gotArgs)
	}

	// Direct target builders also strip unsafe scope/session tokens.
	unsafeTarget := sidebarTarget{ScopeID: "-evil", SessionID: "bad\nid;rm"}
	cmdStr := buildSidebarCommand("/opt/bin/gentle-odd", dir, true, 50, unsafeTarget)
	if strings.Contains(cmdStr, "--scope") || strings.Contains(cmdStr, "--session") || strings.Contains(cmdStr, "-evil") || strings.Contains(cmdStr, "bad") {
		t.Fatalf("buildSidebarCommand leaked unsafe target: %q", cmdStr)
	}
	argv := buildSidebarArgv("/opt/bin/gentle-odd", dir, true, 50, unsafeTarget)
	for _, a := range argv {
		if a == "--scope" || a == "--session" || a == "-evil" || strings.Contains(a, "bad") {
			t.Fatalf("buildSidebarArgv leaked unsafe target: %#v", argv)
		}
	}
	gotArgs = nil
	if _, err := openTmuxSplit(dir, "/opt/bin/gentle-odd", 50, false, unsafeTarget); err != nil {
		t.Fatalf("openTmuxSplit failed: %v", err)
	}
	for _, a := range gotArgs {
		if a == "--scope" || a == "--session" || a == "-evil" || strings.Contains(a, "bad") {
			t.Fatalf("openTmuxSplit leaked unsafe target: %#v", gotArgs)
		}
	}
}

func TestStartNoSidebarStripsInheritedScopeEnv(t *testing.T) {
	isolatePerSessionEnv(t)
	dir := t.TempDir()
	envFile := filepath.Join(dir, "child-env.txt")
	scriptPath := filepath.Join(dir, "fake-agy-env")
	script := "#!/bin/sh\nenv > " + shellQuote(envFile) + "\nexit 0\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GENTLE_ODD_AGY_BIN", scriptPath)
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "parent-window-scope-1234")
	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "")

	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", dir, "--no-sidebar"}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI --no-sidebar failed: %v", err)
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, telemetry.EnvSessionScope+"=") {
			t.Fatalf("expected %s to be stripped on start --no-sidebar, got %q", telemetry.EnvSessionScope, line)
		}
	}
}

func TestRunStartCLI_InitScopeErrorWarnsToStderr(t *testing.T) {
	isolatePerSessionEnv(t)
	repo := t.TempDir()

	// Point GENTLE_ODD_STATE_DIR at a regular file so InitScope cannot create live/scopes/.
	blockingFile := filepath.Join(t.TempDir(), "state-as-file")
	if err := os.WriteFile(blockingFile, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_STATE_DIR", blockingFile)
	t.Setenv("TMUX", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("TERM_PROGRAM", "Apple_Terminal")

	origGOOS := splitGOOSFn
	origAgy := startRunAgyFn
	origScope := startNewScopeIDFn
	t.Cleanup(func() {
		splitGOOSFn = origGOOS
		startRunAgyFn = origAgy
		startNewScopeIDFn = origScope
	})
	splitGOOSFn = func() string { return "darwin" }
	startNewScopeIDFn = func() string { return "scope-err-warn-1" }

	agyRan := false
	startRunAgyFn = func(cwd string, agyArgs []string, scopeID string) error {
		agyRan = true
		return nil
	}

	var out, errOut bytes.Buffer
	if err := RunStartCLI([]string{"--cwd", repo}, &out, &errOut); err != nil {
		t.Fatalf("RunStartCLI should not block on InitScope error, got: %v", err)
	}
	if !agyRan {
		t.Fatal("expected agy to still run when InitScope fails")
	}
	if !strings.Contains(errOut.String(), "warning:") || !strings.Contains(strings.ToLower(errOut.String()), "scope") {
		t.Fatalf("expected scope initialization warning on stderr, got %q", errOut.String())
	}
}

func TestMergeFastStateSessionTaskFallbackAndMissingPinnedSessionFallback(t *testing.T) {
	isolatePerSessionEnv(t)
	repo := t.TempDir()

	tasksDir := filepath.Join(repo, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasksDir, "active.md"), []byte("## Tasks\n- [/] T1 | Active worker task | in_progress\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasksDir, "explicit.md"), []byte("## Tasks\n- [x] T1 | Explicit done | done\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sidActive := "aaaa5555-1111-2222-3333-444444444444"
	if err := telemetry.RecordStatuslineForSession(repo, sidActive, "gemini-4-hydrogen-high", 20, true); err != nil {
		t.Fatal(err)
	}

	// 1. Session view with empty TaskFile falls back to incomplete active repo task file.
	snap := &Snapshot{}
	MergeFastState(context.Background(), snap, repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewSession,
		SessionID:      "pruned-ghost-session-id",
	}, time.Now().UTC())
	// Missing pinned session must auto-fallback to sessions[0].
	if snap.SessionID != sidActive {
		t.Fatalf("missing pinned SessionID should fall back to %q, got %q", sidActive, snap.SessionID)
	}
	if snap.Tasks == nil || snap.Tasks.Feature != "active" {
		t.Fatalf("expected session fallback to incomplete active.md, got %+v", snap.Tasks)
	}

	// 2. Explicit existing TaskFile remains authoritative even if all-done.
	if err := telemetry.RecordSessionTaskFile(repo, sidActive, "odd/tasks/explicit.md"); err != nil {
		t.Fatal(err)
	}
	snapExplicit := &Snapshot{}
	MergeFastState(context.Background(), snapExplicit, repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewSession,
		SessionID:      sidActive,
	}, time.Now().UTC())
	if snapExplicit.Tasks == nil || snapExplicit.Tasks.Feature != "explicit" {
		t.Fatalf("explicit TaskFile must stay authoritative, got %+v", snapExplicit.Tasks)
	}
}
