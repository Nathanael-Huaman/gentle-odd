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
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GENTLE_ODD_SESSION_SCOPE", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")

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

	// Default view is session (newest = sidB); TASKS must be empty because sidB never touched odd/tasks/*.md.
	snapOut := captureStdout(t, func() {
		if err := RunCLI([]string{"--snapshot", "--cwd", repo, "--no-color"}); err != nil {
			t.Fatalf("RunCLI --snapshot failed: %v", err)
		}
	})
	if !strings.Contains(snapOut, "no tasks in this session") {
		t.Fatalf("expected empty session tasks message when Session B has no TaskFile:\n%s", snapOut)
	}
	if strings.Contains(snapOut, "Alpha task") || strings.Contains(snapOut, "Beta task") {
		t.Fatalf("session B must not borrow repo odd/tasks/*.md without TaskFile:\n%s", snapOut)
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
	absDir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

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
	_ = absDir
	_ = json.Marshal
	_ = context.Background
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

	// 3. Rebind scope (/new) to fresh Session B -> clears to $0 / empty tasks / empty jobs/agents.
	sidB := "bbbb3333-1111-2222-3333-444444444444"
	if err := telemetry.BindScope(scopeID, repo, sidB); err != nil {
		t.Fatal(err)
	}
	snapB := CollectSnapshot(context.Background(), repo, CollectOptions{
		CacheOnlyQuota: true,
		ViewMode:       ViewSession,
		ScopeID:        scopeID,
	})
	if snapB.SessionID != sidB || snapB.Tasks != nil || snapB.TotalCostUSD != nil {
		t.Fatalf("rebound /new Session B should be empty/$0, got sid=%q tasks=%+v cost=%v", snapB.SessionID, snapB.Tasks, snapB.TotalCostUSD)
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

	// 'v' toggles session -> project and resets scroll.
	view.ScrollOffset = 4
	quit, refresh := applyWatchKey(&view, "v", 10)
	if quit || !refresh || view.ViewMode != ViewProject || view.ScrollOffset != 0 {
		t.Fatalf("v toggle failed: quit=%v refresh=%v view=%+v", quit, refresh, view)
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
			if !strings.Contains(plain, "v view · s chat") {
				t.Fatalf("footer missing 'v view · s chat' at width=%d:\n%s", width, plain)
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
