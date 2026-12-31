package telemetry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestEnvHelpersAndSafePathTraversal(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv(EnvSessionScope, "  scope-abc-123  ")
	t.Setenv(EnvAntigravityConversationID, "  conv-xyz-789  ")

	if got := ActiveScopeIDFromEnv(); got != "scope-abc-123" {
		t.Fatalf("ActiveScopeIDFromEnv() = %q, want %q", got, "scope-abc-123")
	}
	if got := ActiveSessionIDFromEnv(); got != "conv-xyz-789" {
		t.Fatalf("ActiveSessionIDFromEnv() = %q, want %q", got, "conv-xyz-789")
	}

	repo := t.TempDir()
	sessionsDir := SessionsDir(repo)
	scopesDir := ScopesDir()
	if !strings.HasPrefix(sessionsDir, filepath.Join(LiveDir(), "sessions")+string(filepath.Separator)) {
		t.Fatalf("unexpected SessionsDir: %q", sessionsDir)
	}
	if scopesDir != filepath.Join(LiveDir(), "scopes") {
		t.Fatalf("unexpected ScopesDir: %q", scopesDir)
	}

	unsafeIDs := []string{
		"",
		".",
		"..",
		"../evil",
		"../../etc/passwd",
		"a/b/c",
		`a\b\c`,
		"bad\x00null",
		"bad\nnewline",
		strings.Repeat("x", 200),
	}
	for _, bad := range unsafeIDs {
		sp := SessionStatePath(repo, bad)
		if filepath.Dir(sp) != sessionsDir {
			t.Errorf("SessionStatePath(%q) escaped SessionsDir: %q (dir=%q)", bad, sp, sessionsDir)
		}
		if strings.Contains(filepath.Base(sp), "..") || strings.ContainsRune(filepath.Base(sp), '\x00') {
			t.Errorf("SessionStatePath(%q) unsafe basename: %q", bad, filepath.Base(sp))
		}
		scp := ScopePath(bad)
		if filepath.Dir(scp) != scopesDir {
			t.Errorf("ScopePath(%q) escaped ScopesDir: %q (dir=%q)", bad, scp, scopesDir)
		}
		if strings.Contains(filepath.Base(scp), "..") || strings.ContainsRune(filepath.Base(scp), '\x00') {
			t.Errorf("ScopePath(%q) unsafe basename: %q", bad, filepath.Base(scp))
		}
	}

	// Clean readable IDs preserve direct filename while staying inside directory.
	uuid := "a6e8b517-251e-4a5e-ae36-48bae8661fd3"
	if got := SessionStatePath(repo, uuid); got != filepath.Join(sessionsDir, uuid+".json") {
		t.Errorf("SessionStatePath(uuid) = %q, want %q", got, filepath.Join(sessionsDir, uuid+".json"))
	}
	if got := ScopePath("scope-1"); got != filepath.Join(scopesDir, "scope-1.json") {
		t.Errorf("ScopePath(scope-1) = %q, want %q", got, filepath.Join(scopesDir, "scope-1.json"))
	}

	// Verify 0700 dir and 0600 file permissions for session state.
	if err := UpdateSessionForSession(repo, uuid, func(s *SessionInfo, _ time.Time) {
		s.State = "working"
	}); err != nil {
		t.Fatal(err)
	}
	if dInfo, err := os.Stat(sessionsDir); err != nil || dInfo.Mode().Perm() != 0o700 {
		t.Errorf("SessionsDir stat=(%v, %v), want mode 0700", dInfo, err)
	}
	if fInfo, err := os.Stat(SessionStatePath(repo, uuid)); err != nil || fInfo.Mode().Perm() != 0o600 {
		t.Errorf("SessionStatePath stat=(%v, %v), want mode 0600", fInfo, err)
	}
}

func TestScopeBindingLifecycleAndStalePruning(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repoA := t.TempDir()
	repoB := t.TempDir()
	scopeID := "scope-main-1"

	// Missing scope returns os.ErrNotExist and found=false.
	if _, err := ResolveScope(scopeID); !os.IsNotExist(err) {
		t.Fatalf("ResolveScope missing err = %v, want os.ErrNotExist", err)
	}
	if convID, found := ResolveScopeConversation(scopeID, repoA); found || convID != "" {
		t.Fatalf("ResolveScopeConversation missing = (%q, %v), want (\"\", false)", convID, found)
	}

	// InitScope creates unbound marker with 0700/0600 permissions.
	if err := InitScope(scopeID, repoA); err != nil {
		t.Fatalf("InitScope failed: %v", err)
	}
	dirInfo, err := os.Stat(ScopesDir())
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("ScopesDir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(ScopePath(scopeID))
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("ScopePath mode = %o, want 0600", fileInfo.Mode().Perm())
	}

	if convID, found := ResolveScopeConversation(scopeID, repoA); !found || convID != "" {
		t.Fatalf("ResolveScopeConversation unbound = (%q, %v), want (\"\", true)", convID, found)
	}
	// Mismatched repo must be rejected.
	if convID, found := ResolveScopeConversation(scopeID, repoB); found || convID != "" {
		t.Fatalf("ResolveScopeConversation wrong repo = (%q, %v), want (\"\", false)", convID, found)
	}

	// BindScope binds conversationID; subsequent InitScope must NOT overwrite it.
	if err := BindScope(scopeID, repoA, "conv-first-0001"); err != nil {
		t.Fatalf("BindScope failed: %v", err)
	}
	if err := InitScope(scopeID, repoA); err != nil {
		t.Fatalf("InitScope on bound scope failed: %v", err)
	}
	if convID, found := ResolveScopeConversation(scopeID, repoA); !found || convID != "conv-first-0001" {
		t.Fatalf("ResolveScopeConversation after InitScope = (%q, %v), want (conv-first-0001, true)", convID, found)
	}

	// Rebind (/new or /resume) updates conversationID atomically.
	if err := BindScope(scopeID, repoA, "conv-resumed-0002"); err != nil {
		t.Fatalf("BindScope rebind failed: %v", err)
	}
	b, err := ResolveScope(scopeID)
	if err != nil {
		t.Fatalf("ResolveScope failed: %v", err)
	}
	if b.ConversationID != "conv-resumed-0002" || b.RepoRoot != CanonicalRepoRoot(repoA) {
		t.Fatalf("unexpected bound scope: %+v", b)
	}

	// Seed a stale >24h scope file; next BindScope/InitScope prunes it best-effort.
	staleID := "scope-stale-old"
	stalePath := ScopePath(staleID)
	staleBinding := ScopeBinding{
		ScopeID:        staleID,
		RepoRoot:       CanonicalRepoRoot(repoA),
		ConversationID: "conv-old",
		UpdatedAt:      time.Now().UTC().Add(-25 * time.Hour),
	}
	rawStale, _ := json.Marshal(staleBinding)
	if err := os.WriteFile(stalePath, rawStale, 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-25 * time.Hour)
	_ = os.Chtimes(stalePath, oldTime, oldTime)

	if err := BindScope(scopeID, repoA, "conv-new-0003"); err != nil {
		t.Fatalf("BindScope failed: %v", err)
	}
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Errorf("expected stale scope file %q to be pruned, stat err=%v", stalePath, err)
	}

	// RemoveScope removes scope and .lock cleanly and ignores missing.
	if err := RemoveScope(scopeID); err != nil {
		t.Fatalf("RemoveScope failed: %v", err)
	}
	if _, err := os.Stat(ScopePath(scopeID)); !os.IsNotExist(err) {
		t.Errorf("expected scope file removed, stat err=%v", err)
	}
	if _, err := os.Stat(ScopePath(scopeID) + ".lock"); !os.IsNotExist(err) {
		t.Errorf("expected scope lock removed, stat err=%v", err)
	}
	if err := RemoveScope(scopeID); err != nil {
		t.Fatalf("RemoveScope idempotent failed: %v", err)
	}
}

func TestRecordSessionTaskFileValidationAndNoMutationOnReject(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	sid := "sess-task-0001"

	// Valid task path sets TaskFile.
	if err := RecordSessionTaskFile(repo, sid, `odd\tasks\per-session-sidebar.md`); err != nil {
		t.Fatalf("RecordSessionTaskFile valid failed: %v", err)
	}
	st, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.TaskFile != "odd/tasks/per-session-sidebar.md" {
		t.Fatalf("TaskFile = %q, want odd/tasks/per-session-sidebar.md", st.Session.TaskFile)
	}

	// Invalid paths must return error AND leave existing TaskFile untouched.
	invalidPaths := []string{
		"",
		"   ",
		"/abs/odd/tasks/foo.md",
		`C:\odd\tasks\foo.md`,
		"../odd/tasks/foo.md",
		"odd/tasks/../secret.md",
		"odd/tasks/sub/nested.md",
		"odd/tasks/not-markdown.txt",
		"odd/tasks/.md",
		"odd/tasks/",
		"README.md",
		"odd/other/foo.md",
		"odd/tasks/foo\x00.md",
	}
	for _, bad := range invalidPaths {
		if err := RecordSessionTaskFile(repo, sid, bad); err == nil {
			t.Errorf("RecordSessionTaskFile(%q) expected error, got nil", bad)
		}
	}
	stAfter, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Session.TaskFile != "odd/tasks/per-session-sidebar.md" {
		t.Fatalf("rejected RecordSessionTaskFile mutated TaskFile to %q", stAfter.Session.TaskFile)
	}

	// Rejected path on a fresh session must not create the session file.
	freshSID := "sess-task-fresh"
	if err := RecordSessionTaskFile(repo, freshSID, "../evil.md"); err == nil {
		t.Fatal("expected error for ../evil.md")
	}
	if _, err := os.Stat(SessionStatePath(repo, freshSID)); !os.IsNotExist(err) {
		t.Fatalf("rejected RecordSessionTaskFile must not create session file, stat err=%v", err)
	}
}

func TestTwoConcurrentSessionsIsolatedInSameRepo(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	sidA := "aaaaaaaa-0000-1111-2222-333333333333"
	sidB := "bbbbbbbb-0000-1111-2222-333333333333"
	subA := "cccccccc-0000-1111-2222-333333333333"

	writeTranscriptLines(t, brainTranscriptPath(brain, sidA),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","content":"Created the following subagent: conversationId: %s"}`, subA),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subA),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":50,"output_tokens":10,"cache_read_tokens":100}`,
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, sidB),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"claude-sonnet-5-5-high","input_tokens":300,"output_tokens":60,"cache_read_tokens":400}`,
	)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := UpdateSessionForSession(repo, sidA, func(s *SessionInfo, _ time.Time) {
			s.State = "working"
		}); err != nil {
			t.Errorf("UpdateSessionForSession A: %v", err)
		}
		if err := RecordStatuslineForSession(repo, sidA, "gemini-4-neon-high", 25, true); err != nil {
			t.Errorf("RecordStatuslineForSession A: %v", err)
		}
		if err := RecordSessionTaskFile(repo, sidA, "odd/tasks/task-a.md"); err != nil {
			t.Errorf("RecordSessionTaskFile A: %v", err)
		}
		jobA, err := StartJobForSession(repo, sidA, "test-a", "go test ./a")
		if err != nil {
			t.Errorf("StartJobForSession A: %v", err)
			return
		}
		if _, err := StartNativeAgentForSession(repo, sidA, "research", "flash"); err != nil {
			t.Errorf("StartNativeAgentForSession A: %v", err)
		}
		if err := RecordSessionTranscriptForSession(repo, sidA, sidA, ""); err != nil {
			t.Errorf("RecordSessionTranscriptForSession A: %v", err)
		}
		if err := SyncSessionTranscriptsForSession(repo, sidA); err != nil {
			t.Errorf("SyncSessionTranscriptsForSession A: %v", err)
		}
		code := 0
		if err := FinishJobForSession(repo, sidA, jobA, "go test ./a", "done", &code, "T1", ""); err != nil {
			t.Errorf("FinishJobForSession A: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := UpdateSessionForSession(repo, sidB, func(s *SessionInfo, _ time.Time) {
			s.State = "working"
		}); err != nil {
			t.Errorf("UpdateSessionForSession B: %v", err)
		}
		if err := RecordStatuslineForSession(repo, sidB, "claude-sonnet-5-5-high", 60, true); err != nil {
			t.Errorf("RecordStatuslineForSession B: %v", err)
		}
		if _, err := StartJobForSession(repo, sidB, "test-b", "go test ./b"); err != nil {
			t.Errorf("StartJobForSession B: %v", err)
		}
		if _, err := StartNativeAgentForSession(repo, sidB, "gentle-ai-explore", "inherit"); err != nil {
			t.Errorf("StartNativeAgentForSession B: %v", err)
		}
		if err := RecordSessionTranscriptForSession(repo, sidB, sidB, ""); err != nil {
			t.Errorf("RecordSessionTranscriptForSession B: %v", err)
		}
		if err := SyncSessionTranscriptsForSession(repo, sidB); err != nil {
			t.Errorf("SyncSessionTranscriptsForSession B: %v", err)
		}
	}()
	wg.Wait()

	// Stopping session A must ONLY stop A, leaving session B working with its running job & native agent!
	if err := CompleteSessionStopForSession(repo, sidA); err != nil {
		t.Fatalf("CompleteSessionStopForSession A failed: %v", err)
	}

	stA, err := LoadSessionState(repo, sidA)
	if err != nil {
		t.Fatal(err)
	}
	stB, err := LoadSessionState(repo, sidB)
	if err != nil {
		t.Fatal(err)
	}

	if stA.Session.State != "idle" || stA.Session.TaskFile != "odd/tasks/task-a.md" || stA.Session.ContextPct != 25 {
		t.Errorf("unexpected session A state: %+v", stA.Session)
	}
	if _, ok := stA.Models["claude-sonnet-5-5-high"]; ok {
		t.Errorf("session A leaked session B model: %+v", stA.Models)
	}
	if _, ok := stA.Models["gemini-4-neon-high"]; !ok {
		t.Errorf("session A missing its model usage: %+v", stA.Models)
	}

	if stB.Session.State != "working" || stB.Session.TaskFile != "" || stB.Session.ContextPct != 60 {
		t.Errorf("session B was clobbered by session A: %+v", stB.Session)
	}
	if len(stB.Jobs) != 1 || stB.Jobs[0].Status != "running" {
		t.Errorf("session B running job should remain running after A stopped, got %+v", stB.Jobs)
	}
	if len(stB.Agents) != 1 || stB.Agents[0].Status != "running" {
		t.Errorf("session B running native agent should remain running after A stopped, got %+v", stB.Agents)
	}
	if _, ok := stB.Models["gemini-4-neon-high"]; ok {
		t.Errorf("session B leaked session A model: %+v", stB.Models)
	}
}

func TestFinishAgentWithModelForSessionAndNativeAgentByID(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	sid := "sess-agent-0001"

	agID, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "gemini-4-hydrogen-high", "high")
	if err != nil {
		t.Fatal(err)
	}
	usage := &TokenUsage{InputTokens: 400, OutputTokens: 100, CacheReadTokens: 1200, TotalTokens: 1700}
	if err := FinishAgentWithModelForSession(repo, sid, agID, "done", "gemini-4-neon-high", 0, usage); err != nil {
		t.Fatalf("FinishAgentWithModelForSession failed: %v", err)
	}
	// Nil usage must also succeed cleanly.
	agID2, err := StartAgentForSession(repo, sid, "gentle-ai-explore", "gemini-4-flash", "low")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishAgentWithModelForSession(repo, sid, agID2, "", "", 1, nil); err != nil {
		t.Fatalf("FinishAgentWithModelForSession nil usage failed: %v", err)
	}

	nat1, err := StartNativeAgentForSession(repo, sid, "research", "inherit")
	if err != nil {
		t.Fatal(err)
	}
	nat2, err := StartNativeAgentForSession(repo, sid, "research", "inherit")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishNativeAgentForSession(repo, sid, nat1, "failed"); err != nil {
		t.Fatalf("FinishNativeAgentForSession by ID failed: %v", err)
	}

	st, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	if st.Models["gemini-4-neon-high"].Runs != 1 || st.Models["gemini-4-neon-high"].Usage.TotalTokens != 1700 {
		t.Errorf("unexpected runner model usage: %+v", st.Models)
	}
	if _, ok := st.Models["gemini-4-flash"]; ok {
		t.Errorf("expected failed nil-usage agent NOT to pollute Models, got %+v", st.Models["gemini-4-flash"])
	}
	byID := map[string]AgentEntry{}
	for _, a := range st.Agents {
		byID[a.ID] = a
	}
	if byID[agID2].Status != "failed" {
		t.Errorf("agID2 status = %q, want failed", byID[agID2].Status)
	}
	if byID[nat1].Status != "failed" || byID[nat2].Status != "running" {
		t.Errorf("FinishNativeAgentForSession by ID affected wrong agent: nat1=%+v nat2=%+v", byID[nat1], byID[nat2])
	}
}

func TestListRepoSessionsOrderingAndPruning(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	now := time.Now().UTC()

	writeSessionFixture := func(sid string, updatedAt time.Time, tokens int64, runningJob bool) {
		st := newRepoLiveState(CanonicalRepoRoot(repo))
		st.UpdatedAt = updatedAt
		st.Session.ConversationID = sid
		st.Session.State = "idle"
		st.Session.UpdatedAt = updatedAt
		if tokens > 0 {
			st.Models["gemini-4-neon-high"] = ModelUsageEntry{
				Model: "gemini-4-neon-high",
				Runs:  1,
				Usage: TokenUsage{TotalTokens: tokens},
			}
		}
		if runningJob {
			st.Jobs = append(st.Jobs, JobEntry{ID: "j-" + sid, Status: "running", StartedAt: now.Add(-time.Minute)})
		}
		if err := writeJSONAtomic(SessionStatePath(repo, sid), st); err != nil {
			t.Fatal(err)
		}
	}

	// Create 52 sessions all >7d old: newest 50 (including tie-break) must be retained
	// even though >7d old, while sessions beyond 50 and >7d old must be pruned.
	oldBase := now.Add(-8 * 24 * time.Hour)
	for i := 0; i < 49; i++ {
		sid := fmt.Sprintf("sess-%02d", i)
		ts := oldBase.Add(-time.Duration(i+1) * time.Minute)
		writeSessionFixture(sid, ts, int64(100+i), i == 0)
	}
	// Tie-break session with identical timestamp to sess-01 (both >7d old).
	tieTS := oldBase.Add(-2 * time.Minute)
	writeSessionFixture("sess-01a", tieTS, 50, false)
	// Align sess-01 timestamp exactly with sess-01a.
	writeSessionFixture("sess-01", tieTS, 101, false)
	// Write two overflow >7d sessions at index >= 50 that must be pruned.
	writeSessionFixture("sess-50", now.Add(-9*24*time.Hour), 20, false)
	writeSessionFixture("sess-stale-old", now.Add(-10*24*time.Hour), 10, false)

	list, err := ListRepoSessions(repo)
	if err != nil {
		t.Fatalf("ListRepoSessions failed: %v", err)
	}
	if len(list) != 50 {
		t.Fatalf("expected 50 retained >7d sessions (top 50 kept, 2 overflow >7d pruned), got %d", len(list))
	}
	if list[0].ConversationID != "sess-00" || list[0].ActiveJobs != 1 || list[0].TotalTokens != 100 {
		t.Errorf("unexpected first session summary: %+v", list[0])
	}
	if list[1].ConversationID != "sess-01" || list[2].ConversationID != "sess-01a" {
		t.Errorf("unexpected tie-break order: [1]=%q [2]=%q", list[1].ConversationID, list[2].ConversationID)
	}
	if list[49].ConversationID != "sess-48" {
		t.Errorf("expected oldest retained top-50 session sess-48, got %q", list[49].ConversationID)
	}
	for _, pruned := range []string{"sess-50", "sess-stale-old"} {
		if _, err := os.Stat(SessionStatePath(repo, pruned)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be pruned, stat err=%v", pruned, err)
		}
	}
}

func TestLoadProjectAggregateStateZeroDoubleCounting(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	now := time.Now().UTC()

	// Session 1 (older)
	s1 := newRepoLiveState(CanonicalRepoRoot(repo))
	s1.UpdatedAt = now.Add(-10 * time.Minute)
	s1.Session = SessionInfo{ConversationID: "conv-1", State: "idle", ActiveModel: "gemini-4-neon-high", ContextPct: 20, UpdatedAt: s1.UpdatedAt}
	s1.Models["gemini-4-neon-high"] = ModelUsageEntry{
		Model:      "gemini-4-neon-high",
		Runs:       1,
		Usage:      TokenUsage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150},
		LastUsedAt: s1.UpdatedAt,
	}
	s1.Jobs = []JobEntry{{ID: "j-shared", Label: "build", Status: "done", StartedAt: s1.UpdatedAt, EndedAt: &s1.UpdatedAt}}
	if err := writeJSONAtomic(SessionStatePath(repo, "conv-1"), s1); err != nil {
		t.Fatal(err)
	}

	// Session 2 (newest)
	s2 := newRepoLiveState(CanonicalRepoRoot(repo))
	s2.UpdatedAt = now.Add(-1 * time.Minute)
	s2.Session = SessionInfo{ConversationID: "conv-2", State: "working", ActiveModel: "claude-sonnet-5-5-high", ContextPct: 55, TaskFile: "odd/tasks/t2.md", UpdatedAt: s2.UpdatedAt}
	s2.Models["gemini-4-neon-high"] = ModelUsageEntry{
		Model:      "gemini-4-neon-high",
		Runs:       2,
		Usage:      TokenUsage{InputTokens: 200, OutputTokens: 100, TotalTokens: 300},
		LastUsedAt: s2.UpdatedAt,
	}
	s2.Models["claude-sonnet-5-5-high"] = ModelUsageEntry{
		Model:      "claude-sonnet-5-5-high",
		Runs:       1,
		Usage:      TokenUsage{InputTokens: 400, OutputTokens: 80, TotalTokens: 480},
		LastUsedAt: s2.UpdatedAt,
	}
	s2.Agents = []AgentEntry{{ID: "ag-2", Role: "explore", Model: "flash", Effort: "native", Status: "running", StartedAt: s2.UpdatedAt}}
	if err := writeJSONAtomic(SessionStatePath(repo, "conv-2"), s2); err != nil {
		t.Fatal(err)
	}

	// Legacy repo state duplicates conv-1 -> MUST NOT double-count!
	legacyDup := *s1
	if err := writeJSONAtomic(RepoStatePath(repo), &legacyDup); err != nil {
		t.Fatal(err)
	}

	agg, err := LoadProjectAggregateState(repo)
	if err != nil {
		t.Fatalf("LoadProjectAggregateState failed: %v", err)
	}
	if agg.Session.ConversationID != "conv-2" || agg.Session.TaskFile != "odd/tasks/t2.md" {
		t.Errorf("expected newest session conv-2 in agg.Session, got %+v", agg.Session)
	}
	if m := agg.Models["gemini-4-neon-high"]; m.Runs != 3 || m.Usage.InputTokens != 300 || m.Usage.TotalTokens != 450 {
		t.Errorf("double-counted or wrong neon aggregate: %+v", m)
	}
	if m := agg.Models["claude-sonnet-5-5-high"]; m.Runs != 1 || m.Usage.TotalTokens != 480 {
		t.Errorf("wrong sonnet aggregate: %+v", m)
	}

	// Now change legacy ConversationID to an unseen legacy-only conversation -> MUST be included!
	legacyOnly := newRepoLiveState(CanonicalRepoRoot(repo))
	legacyOnly.UpdatedAt = now.Add(-20 * time.Minute)
	legacyOnly.Session = SessionInfo{ConversationID: "conv-legacy-only", State: "idle", ContextPct: 10, UpdatedAt: legacyOnly.UpdatedAt}
	legacyOnly.Models["gemini-4-neon-high"] = ModelUsageEntry{
		Model:      "gemini-4-neon-high",
		Runs:       1,
		Usage:      TokenUsage{InputTokens: 50, OutputTokens: 25, TotalTokens: 75},
		LastUsedAt: legacyOnly.UpdatedAt,
	}
	legacyOnly.Jobs = []JobEntry{{ID: "j-shared", Label: "build", Status: "done", StartedAt: legacyOnly.UpdatedAt, EndedAt: &legacyOnly.UpdatedAt}}
	if err := writeJSONAtomic(RepoStatePath(repo), legacyOnly); err != nil {
		t.Fatal(err)
	}

	agg2, err := LoadProjectAggregateState(repo)
	if err != nil {
		t.Fatalf("LoadProjectAggregateState with legacy-only failed: %v", err)
	}
	if m := agg2.Models["gemini-4-neon-high"]; m.Runs != 4 || m.Usage.InputTokens != 350 || m.Usage.TotalTokens != 525 {
		t.Errorf("expected legacy-only included without double-counting, got %+v", m)
	}
	// Duplicate job ID "j-shared" must be deduped to 1 entry.
	if len(agg2.Jobs) != 1 {
		t.Errorf("expected 1 deduped job, got %+v", agg2.Jobs)
	}
}

func TestSyncAllRepoSessionTranscriptsCapAndLegacyCoexistence(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	now := time.Now().UTC()

	// Create 18 recent sessions + 1 old (>24h) session + 1 legacy state.
	for i := 0; i < 19; i++ {
		sid := fmt.Sprintf("11111111-1111-1111-1111-%012d", i)
		ts := now.Add(-time.Duration(i+1) * time.Minute)
		if i == 18 {
			ts = now.Add(-25 * time.Hour)
		}
		writeTranscriptLines(t, brainTranscriptPath(brain, sid),
			fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":%d,"output_tokens":10}`, 100+i),
		)
		st := newRepoLiveState(CanonicalRepoRoot(repo))
		st.UpdatedAt = ts
		st.Session.ConversationID = sid
		st.Session.UpdatedAt = ts
		if err := writeJSONAtomic(SessionStatePath(repo, sid), st); err != nil {
			t.Fatal(err)
		}
	}

	legacyID := "99999999-9999-9999-9999-999999999999"
	writeTranscriptLines(t, brainTranscriptPath(brain, legacyID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":77,"output_tokens":3}`,
	)
	if err := RecordSessionTranscript(repo, legacyID, ""); err != nil {
		t.Fatal(err)
	}

	if err := SyncAllRepoSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncAllRepoSessionTranscripts failed: %v", err)
	}

	// Newest 16 synced; 17th (index 16) and >24h (index 18) untouched; legacy synced.
	st0, _ := LoadSessionState(repo, "11111111-1111-1111-1111-000000000000")
	if st0.Models["gemini-4-neon-high"].Usage.InputTokens != 100 {
		t.Errorf("session 0 not synced: %+v", st0.Models)
	}
	st16, _ := LoadSessionState(repo, "11111111-1111-1111-1111-000000000016")
	if len(st16.Models) != 0 {
		t.Errorf("session 16 beyond cap of 16 should not be synced: %+v", st16.Models)
	}
	st18, _ := LoadSessionState(repo, "11111111-1111-1111-1111-000000000018")
	if len(st18.Models) != 0 {
		t.Errorf("session >24h should not be synced: %+v", st18.Models)
	}
	stLegacy, _ := LoadRepoState(repo)
	if stLegacy.Models["gemini-4-flash"].Usage.InputTokens != 77 {
		t.Errorf("legacy repo state not synced: %+v", stLegacy.Models)
	}
}

func TestRecordStatuslineForSessionAndEmptySessionLegacyDelegation(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)

	// Empty repo aggregate returns initialized idle state.
	emptyAgg, err := LoadProjectAggregateState(repo)
	if err != nil {
		t.Fatalf("LoadProjectAggregateState empty failed: %v", err)
	}
	if emptyAgg.Version != LiveStateVersion || emptyAgg.Session.State != "idle" || emptyAgg.Session.ContextPct != -1 {
		t.Fatalf("unexpected empty aggregate: %+v", emptyAgg)
	}

	// hasContext=false must leave ContextPct=-1 even when contextPct=0 is passed.
	sid := "sess-status-01"
	if err := RecordStatuslineForSession(repo, sid, "gemini-4-neon-high", 0, false); err != nil {
		t.Fatal(err)
	}
	st, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ContextPct != -1 || st.Session.ActiveModel != "gemini-4-neon-high" {
		t.Fatalf("hasContext=false clobbered ContextPct: %+v", st.Session)
	}
	// hasContext=true with contextPct=0 sets ContextPct=0.
	if err := RecordStatuslineForSession(repo, sid, "", 0, true); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadSessionState(repo, sid)
	if st.Session.ContextPct != 0 || st.Session.ActiveModel != "gemini-4-neon-high" {
		t.Fatalf("hasContext=true contextPct=0 failed: %+v", st.Session)
	}

	// Empty sessionID delegates cleanly to legacy RepoStatePath for all ForSession helpers.
	legacyConv := "dddddddd-1111-2222-3333-444444444444"
	writeTranscriptLines(t, brainTranscriptPath(brain, legacyConv),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":50,"output_tokens":10}`,
	)
	if err := UpdateSessionForSession(repo, "", func(s *SessionInfo, _ time.Time) {
		s.State = "working"
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordStatuslineForSession(repo, "", "gemini-4-carbon-low", 33, true); err != nil {
		t.Fatal(err)
	}
	if err := RecordSessionTaskFile(repo, "", "odd/tasks/legacy.md"); err != nil {
		t.Fatal(err)
	}
	jID, err := StartJobForSession(repo, "", "leg-job", "echo hi")
	if err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := FinishJobForSession(repo, "", jID, "echo hi", "done", &code, "", ""); err != nil {
		t.Fatal(err)
	}
	aID, err := StartAgentForSession(repo, "", "worker", "gemini-4-flash", "low")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishAgentWithModelForSession(repo, "", aID, "done", "", 0, &TokenUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}); err != nil {
		t.Fatal(err)
	}
	if _, err := StartNativeAgentForSession(repo, "", "research", "inherit"); err != nil {
		t.Fatal(err)
	}
	if err := RecordSessionTranscriptForSession(repo, "", legacyConv, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscriptsForSession(repo, ""); err != nil {
		t.Fatal(err)
	}
	if err := CompleteSessionStopForSession(repo, ""); err != nil {
		t.Fatal(err)
	}

	leg, err := LoadSessionState(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if leg.Session.State != "idle" || leg.Session.TaskFile != "odd/tasks/legacy.md" || leg.Session.ContextPct != 33 {
		t.Errorf("legacy session mismatch: %+v", leg.Session)
	}
	if leg.Models["gemini-4-carbon-low"].Usage.InputTokens != 50 || leg.Models["gemini-4-flash"].Usage.TotalTokens != 15 {
		t.Errorf("legacy models mismatch: %+v", leg.Models)
	}
	if len(leg.Agents) != 2 || leg.Agents[1].Status != "done" {
		t.Errorf("legacy native agent should be stopped by CompleteSessionStopForSession: %+v", leg.Agents)
	}
}

func TestAttachNativeAgentConversationForSessionIsolationAndConcurrency(t *testing.T) {
	repo, _ := setupTranscriptEnv(t)

	sessA := "aaaa1111-1111-1111-1111-111111111111"
	sessB := "bbbb2222-2222-2222-2222-222222222222"
	subA := "1111aaaa-1111-4111-8111-111111111111"
	subB := "2222bbbb-2222-4222-8222-222222222222"
	subLegacy := "3333cccc-3333-4333-8333-333333333333"

	if _, err := StartNativeAgentForSession(repo, sessA, "gentle-ai-explore", "inherit"); err != nil {
		t.Fatal(err)
	}
	if _, err := StartNativeAgentForSession(repo, sessB, "gentle-ai-explore", "inherit"); err != nil {
		t.Fatal(err)
	}
	if _, err := StartNativeAgentForSession(repo, "", "gentle-ai-explore", "inherit"); err != nil {
		t.Fatal(err)
	}

	// Invalid conversation ID must fail without mutating state.
	if err := AttachNativeAgentConversationForSession(repo, sessA, "gentle-ai-explore", "../bad"); err == nil {
		t.Fatal("expected error for invalid conversationID, got nil")
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- AttachNativeAgentConversationForSession(repo, sessA, "gentle-ai-explore", subA)
	}()
	go func() {
		defer wg.Done()
		errs <- AttachNativeAgentConversationForSession(repo, sessB, "gentle-ai-explore", subB)
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("AttachNativeAgentConversationForSession failed: %v", err)
		}
	}

	stA, err := LoadSessionState(repo, sessA)
	if err != nil {
		t.Fatal(err)
	}
	if len(stA.Agents) != 1 || stA.Agents[0].ConversationID != subA {
		t.Fatalf("sessA agents = %+v, want 1 agent attached to %s", stA.Agents, subA)
	}
	if cur, ok := stA.TranscriptCursors[subA]; !ok || !cur.IsSubagent {
		t.Fatalf("sessA missing subagent cursor for %s: %+v", subA, stA.TranscriptCursors)
	}
	if _, leaked := stA.TranscriptCursors[subB]; leaked {
		t.Fatalf("sessB subagent %s leaked into sessA", subB)
	}

	stB, err := LoadSessionState(repo, sessB)
	if err != nil {
		t.Fatal(err)
	}
	if len(stB.Agents) != 1 || stB.Agents[0].ConversationID != subB {
		t.Fatalf("sessB agents = %+v, want 1 agent attached to %s", stB.Agents, subB)
	}
	if cur, ok := stB.TranscriptCursors[subB]; !ok || !cur.IsSubagent {
		t.Fatalf("sessB missing subagent cursor for %s: %+v", subB, stB.TranscriptCursors)
	}
	if _, leaked := stB.TranscriptCursors[subA]; leaked {
		t.Fatalf("sessA subagent %s leaked into sessB", subA)
	}

	// Legacy state must remain unattached until explicitly called with empty sessionID.
	stLegBefore, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(stLegBefore.Agents) != 1 || stLegBefore.Agents[0].ConversationID != "" || len(stLegBefore.TranscriptCursors) != 0 {
		t.Fatalf("session attachments leaked into legacy RepoStatePath: agents=%+v cursors=%+v", stLegBefore.Agents, stLegBefore.TranscriptCursors)
	}

	if err := AttachNativeAgentConversationForSession(repo, "", "gentle-ai-explore", subLegacy); err != nil {
		t.Fatalf("AttachNativeAgentConversationForSession legacy failed: %v", err)
	}
	stLegAfter, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(stLegAfter.Agents) != 1 || stLegAfter.Agents[0].ConversationID != subLegacy {
		t.Fatalf("legacy agents = %+v, want 1 agent attached to %s", stLegAfter.Agents, subLegacy)
	}
	if cur, ok := stLegAfter.TranscriptCursors[subLegacy]; !ok || !cur.IsSubagent {
		t.Fatalf("legacy missing subagent cursor for %s: %+v", subLegacy, stLegAfter.TranscriptCursors)
	}
}

func TestWithFileLockRetriesOnUnlinkedInodeAndPreservesMutualExclusion(t *testing.T) {
	dir := t.TempDir()
	targetPath := filepath.Join(dir, "scope.json")
	lockPath := targetPath + ".lock"

	// Simulate an external process holding LOCK_EX on inode 1.
	f1, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f1.Fd()), syscall.LOCK_EX); err != nil {
		_ = f1.Close()
		t.Fatal(err)
	}

	var f2Holding atomic.Bool
	var enteredWhileF2Held atomic.Bool
	var callbackRan atomic.Bool
	done := make(chan error, 1)

	go func() {
		done <- withFileLock(targetPath, func() error {
			if f2Holding.Load() {
				enteredWhileF2Held.Store(true)
			}
			callbackRan.Store(true)
			return nil
		})
	}()

	// Let withFileLock open inode 1 and hit EWOULDBLOCK on it.
	time.Sleep(30 * time.Millisecond)

	// Unlink inode 1 and have a second external process create & lock inode 2
	// before releasing inode 1.
	if err := os.Remove(lockPath); err != nil {
		_ = syscall.Flock(int(f1.Fd()), syscall.LOCK_UN)
		_ = f1.Close()
		t.Fatal(err)
	}
	f2, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		_ = syscall.Flock(int(f1.Fd()), syscall.LOCK_UN)
		_ = f1.Close()
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f2.Fd()), syscall.LOCK_EX); err != nil {
		_ = f2.Close()
		_ = syscall.Flock(int(f1.Fd()), syscall.LOCK_UN)
		_ = f1.Close()
		t.Fatal(err)
	}
	f2Holding.Store(true)

	// Release inode 1 while inode 2 is still locked.
	_ = syscall.Flock(int(f1.Fd()), syscall.LOCK_UN)
	_ = f1.Close()

	time.Sleep(80 * time.Millisecond)
	if enteredWhileF2Held.Load() {
		f2Holding.Store(false)
		_ = syscall.Flock(int(f2.Fd()), syscall.LOCK_UN)
		_ = f2.Close()
		<-done
		t.Fatal("withFileLock entered critical section on unlinked inode while new lock inode was held")
	}

	f2Holding.Store(false)
	_ = syscall.Flock(int(f2.Fd()), syscall.LOCK_UN)
	_ = f2.Close()

	if err := <-done; err != nil {
		t.Fatalf("withFileLock failed: %v", err)
	}
	if !callbackRan.Load() {
		t.Fatal("expected withFileLock callback to run")
	}
}

func TestScopePruneRemoveTOCTOUAndConcurrency(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	oldTS := time.Now().UTC().Add(-25 * time.Hour)

	seedStaleScope := func(id string) {
		p := ScopePath(id)
		if err := ensureLiveDir(filepath.Dir(p)); err != nil {
			t.Fatal(err)
		}
		b := ScopeBinding{
			ScopeID:        id,
			RepoRoot:       CanonicalRepoRoot(repo),
			ConversationID: "conv-old-" + id,
			UpdatedAt:      oldTS,
		}
		if err := writeJSONAtomic(p, b); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, oldTS, oldTS)
	}

	// Deterministic TOCTOU & lock-respect test:
	// Hold external flock on scope-aaa.lock so pruneStaleScopes blocks on it,
	// verify scope-aaa is NOT removed while locked, then refresh scope-target
	// via BindScope before releasing scope-aaa.lock.
	seedStaleScope("scope-aaa")
	seedStaleScope("scope-target")

	blockerLockPath := ScopePath("scope-aaa") + ".lock"
	blockerFD, err := os.OpenFile(blockerLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_EX); err != nil {
		_ = blockerFD.Close()
		t.Fatal(err)
	}

	pruneDone := make(chan struct{})
	go func() {
		pruneStaleScopes(time.Now().UTC(), "")
		close(pruneDone)
	}()

	time.Sleep(30 * time.Millisecond)
	if _, err := os.Stat(ScopePath("scope-aaa")); err != nil {
		_ = syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_UN)
		_ = blockerFD.Close()
		<-pruneDone
		t.Fatalf("pruneStaleScopes deleted scope-aaa while its lock was held: %v", err)
	}

	bindErrCh := make(chan error, 1)
	go func() {
		bindErrCh <- BindScope("scope-target", repo, "conv-fresh")
	}()

	bindDeadline := time.Now().Add(500 * time.Millisecond)
	for {
		if conv, found := ResolveScopeConversation("scope-target", repo); found && conv == "conv-fresh" {
			break
		}
		if time.Now().After(bindDeadline) {
			_ = syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_UN)
			_ = blockerFD.Close()
			<-pruneDone
			_ = <-bindErrCh
			t.Fatal("timed out waiting for BindScope to update scope-target")
		}
		time.Sleep(5 * time.Millisecond)
	}

	_ = syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_UN)
	_ = blockerFD.Close()
	<-pruneDone
	if err := <-bindErrCh; err != nil {
		t.Fatalf("BindScope failed: %v", err)
	}

	if _, err := os.Stat(ScopePath("scope-aaa")); !os.IsNotExist(err) {
		t.Errorf("expected unlocked stale scope-aaa to be pruned, stat err=%v", err)
	}
	if conv, found := ResolveScopeConversation("scope-target", repo); !found || conv != "conv-fresh" {
		t.Fatalf("freshly updated scope-target was deleted or corrupted: found=%v conv=%q", found, conv)
	}

	// Verify RemoveScope respects active flock before unlinking.
	if err := BindScope("scope-rem", repo, "conv-rem"); err != nil {
		t.Fatal(err)
	}
	remLockFD, err := os.OpenFile(ScopePath("scope-rem")+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(remLockFD.Fd()), syscall.LOCK_EX); err != nil {
		_ = remLockFD.Close()
		t.Fatal(err)
	}
	remErrCh := make(chan error, 1)
	go func() {
		remErrCh <- RemoveScope("scope-rem")
	}()
	time.Sleep(30 * time.Millisecond)
	if _, err := os.Stat(ScopePath("scope-rem")); err != nil {
		_ = syscall.Flock(int(remLockFD.Fd()), syscall.LOCK_UN)
		_ = remLockFD.Close()
		<-remErrCh
		t.Fatalf("RemoveScope deleted scope-rem while its lock was held: %v", err)
	}
	_ = syscall.Flock(int(remLockFD.Fd()), syscall.LOCK_UN)
	_ = remLockFD.Close()
	if err := <-remErrCh; err != nil {
		t.Fatalf("RemoveScope failed: %v", err)
	}
	if _, err := os.Stat(ScopePath("scope-rem")); !os.IsNotExist(err) {
		t.Errorf("expected scope-rem removed, stat err=%v", err)
	}
	if _, err := os.Stat(ScopePath("scope-rem") + ".lock"); !os.IsNotExist(err) {
		t.Errorf("expected scope-rem.lock removed, stat err=%v", err)
	}

	// Concurrent stress under -race across BindScope, InitScope, RemoveScope, and pruneStaleScopes.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				sid := fmt.Sprintf("scope-race-%d", i%3)
				switch (worker + i) % 4 {
				case 0:
					if err := InitScope(sid, repo); err != nil {
						t.Errorf("InitScope(%s): %v", sid, err)
					}
				case 1:
					if err := BindScope(sid, repo, fmt.Sprintf("conv-%d-%d", worker, i)); err != nil {
						t.Errorf("BindScope(%s): %v", sid, err)
					}
				case 2:
					if err := RemoveScope(sid); err != nil {
						t.Errorf("RemoveScope(%s): %v", sid, err)
					}
				case 3:
					pruneStaleScopes(time.Now().UTC(), "")
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestListRepoSessionsPruneTOCTOUAndConcurrency(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	now := time.Now().UTC()

	writeFixture := func(sid string, updatedAt time.Time, taskFile string, activeAgent bool) {
		st := newRepoLiveState(CanonicalRepoRoot(repo))
		st.UpdatedAt = updatedAt
		st.Session.ConversationID = sid
		st.Session.State = "idle"
		st.Session.TaskFile = taskFile
		st.Session.UpdatedAt = updatedAt
		if activeAgent {
			st.Agents = append(st.Agents, AgentEntry{
				ID:        "ag-" + sid,
				Role:      "worker",
				Status:    "running",
				StartedAt: now.Add(-time.Minute),
			})
		}
		if err := writeJSONAtomic(SessionStatePath(repo, sid), st); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 50; i++ {
		writeFixture(fmt.Sprintf("sess-recent-%02d", i), now.Add(-time.Duration(i+1)*time.Minute), "", false)
	}
	// Overflow sessions (>50 and >7d): sess-zzz-blocker sorts before sess-zzz-resumed and sess-zzz-active.
	writeFixture("sess-zzz-blocker", now.Add(-8*24*time.Hour), "", false)
	writeFixture("sess-zzz-resumed", now.Add(-9*24*time.Hour), "odd/tasks/keep-me.md", false)
	writeFixture("sess-zzz-active", now.Add(-10*24*time.Hour), "odd/tasks/active-me.md", true)

	blockerLockPath := SessionStatePath(repo, "sess-zzz-blocker") + ".lock"
	blockerFD, err := os.OpenFile(blockerLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_EX); err != nil {
		_ = blockerFD.Close()
		t.Fatal(err)
	}

	type listRes struct {
		items []SessionSummary
		err   error
	}
	listDone := make(chan listRes, 1)
	go func() {
		items, err := ListRepoSessions(repo)
		listDone <- listRes{items: items, err: err}
	}()

	time.Sleep(30 * time.Millisecond)
	if _, err := os.Stat(SessionStatePath(repo, "sess-zzz-blocker")); err != nil {
		_ = syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_UN)
		_ = blockerFD.Close()
		<-listDone
		t.Fatalf("ListRepoSessions deleted sess-zzz-blocker while lock was held: %v", err)
	}

	// Concurrently resume sess-zzz-resumed before ListRepoSessions reaches it.
	if err := UpdateSessionForSession(repo, "sess-zzz-resumed", func(s *SessionInfo, _ time.Time) {
		s.State = "working"
	}); err != nil {
		_ = syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_UN)
		_ = blockerFD.Close()
		<-listDone
		t.Fatal(err)
	}

	_ = syscall.Flock(int(blockerFD.Fd()), syscall.LOCK_UN)
	_ = blockerFD.Close()

	res := <-listDone
	if res.err != nil {
		t.Fatalf("ListRepoSessions failed: %v", res.err)
	}
	if _, err := os.Stat(SessionStatePath(repo, "sess-zzz-blocker")); !os.IsNotExist(err) {
		t.Errorf("expected stale sess-zzz-blocker to be pruned, stat err=%v", err)
	}

	stResumed, err := LoadSessionState(repo, "sess-zzz-resumed")
	if err != nil {
		t.Fatalf("LoadSessionState(sess-zzz-resumed) failed: %v", err)
	}
	if stResumed.Session.State != "working" || stResumed.Session.TaskFile != "odd/tasks/keep-me.md" {
		t.Fatalf("resumed session was deleted or corrupted: %+v", stResumed.Session)
	}
	if _, err := os.Stat(SessionStatePath(repo, "sess-zzz-active")); err != nil {
		t.Fatalf("stale session with active agent should NOT be deleted: %v", err)
	}

	foundResumed, foundActive := false, false
	for _, s := range res.items {
		if s.ConversationID == "sess-zzz-resumed" {
			foundResumed = true
		}
		if s.ConversationID == "sess-zzz-active" {
			foundActive = true
		}
	}
	if !foundResumed || !foundActive {
		t.Fatalf("expected resumed (%v) and active (%v) sessions in ListRepoSessions summaries", foundResumed, foundActive)
	}

	// Concurrent -race stress: UpdateSessionForSession while ListRepoSessions runs pruning.
	writeFixture("sess-zzz-stale-for-race", now.Add(-11*24*time.Hour), "", false)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if err := UpdateSessionForSession(repo, "sess-zzz-resumed", func(s *SessionInfo, _ time.Time) {
				s.LastTool = fmt.Sprintf("tool-%d", i)
			}); err != nil {
				t.Errorf("UpdateSessionForSession: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if _, err := ListRepoSessions(repo); err != nil {
				t.Errorf("ListRepoSessions: %v", err)
			}
		}
	}()
	wg.Wait()

	if _, err := LoadSessionState(repo, "sess-zzz-resumed"); err != nil {
		t.Fatalf("LoadSessionState after concurrent stress failed: %v", err)
	}
}

func TestScopeValidationRejectsEmptyAndPreservesBinding(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	scopeID := "scope-valid-01"

	// InitScope, ResolveScope, RemoveScope reject empty/whitespace scopeID and empty repoRoot.
	for _, badScope := range []string{"", "   ", "\t\n"} {
		if err := InitScope(badScope, repo); err == nil {
			t.Errorf("InitScope(%q, repo) expected error, got nil", badScope)
		}
		if err := BindScope(badScope, repo, "conv-1234"); err == nil {
			t.Errorf("BindScope(%q, repo, conv) expected error, got nil", badScope)
		}
		if _, err := ResolveScope(badScope); err == nil {
			t.Errorf("ResolveScope(%q) expected error, got nil", badScope)
		}
		if err := RemoveScope(badScope); err == nil {
			t.Errorf("RemoveScope(%q) expected error, got nil", badScope)
		}
	}
	for _, badRepo := range []string{"", "   "} {
		if err := InitScope("scope-no-repo", badRepo); err == nil {
			t.Errorf("InitScope(scope, %q) expected error, got nil", badRepo)
		}
		if _, err := os.Stat(ScopePath("scope-no-repo")); !os.IsNotExist(err) {
			t.Errorf("InitScope with empty repo created scope file: %v", err)
		}
		if err := BindScope("scope-no-repo", badRepo, "conv-1234"); err == nil {
			t.Errorf("BindScope(scope, %q, conv) expected error, got nil", badRepo)
		}
		if _, err := os.Stat(ScopePath("scope-no-repo")); !os.IsNotExist(err) {
			t.Errorf("BindScope with empty repo created scope file: %v", err)
		}
	}

	// BindScope rejects empty/whitespace/control conversationID on a fresh scope without creating file.
	for _, badConv := range []string{"", "   ", "\t", "conv\x00bad", "conv\x1b[31m"} {
		if err := BindScope("scope-fresh-reject", repo, badConv); err == nil {
			t.Errorf("BindScope(fresh, %q) expected error, got nil", badConv)
		}
		if _, err := os.Stat(ScopePath("scope-fresh-reject")); !os.IsNotExist(err) {
			t.Errorf("BindScope(%q) must not create scope file, stat err=%v", badConv, err)
		}
	}

	// Establish valid binding, then verify invalid BindScope calls leave prior binding intact.
	if err := BindScope(scopeID, repo, "conv-existing-1234"); err != nil {
		t.Fatalf("BindScope valid failed: %v", err)
	}
	for _, badConv := range []string{"", "   ", "conv\x1b", "conv\x7f"} {
		if err := BindScope(scopeID, repo, badConv); err == nil {
			t.Errorf("BindScope(existing, %q) expected error, got nil", badConv)
		}
	}
	if err := BindScope(scopeID, "", "conv-other"); err == nil {
		t.Errorf("BindScope(existing, empty repo) expected error, got nil")
	}

	b, err := ResolveScope(scopeID)
	if err != nil {
		t.Fatalf("ResolveScope failed after rejected binds: %v", err)
	}
	if b.ConversationID != "conv-existing-1234" || b.RepoRoot != CanonicalRepoRoot(repo) {
		t.Fatalf("rejected BindScope mutated existing binding: %+v", b)
	}
}

func TestSafeStorageKeyCaseDistinct(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()

	lowerKey := safeStorageKey("conv-a")
	upperKey := safeStorageKey("conv-A")
	if lowerKey != "conv-a" {
		t.Fatalf("safeStorageKey(conv-a) = %q, want conv-a", lowerKey)
	}
	if upperKey == "conv-A" || upperKey == lowerKey {
		t.Fatalf("safeStorageKey(conv-A) = %q collided with conv-a (%q)", upperKey, lowerKey)
	}
	if !strings.HasPrefix(upperKey, "key-") || len(upperKey) != len("key-")+32 {
		t.Fatalf("safeStorageKey(conv-A) = %q, want key-<32hex>", upperKey)
	}

	if err := UpdateSessionForSession(repo, "conv-a", func(s *SessionInfo, _ time.Time) {
		s.ActiveModel = "model-lower"
	}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionForSession(repo, "conv-A", func(s *SessionInfo, _ time.Time) {
		s.ActiveModel = "model-upper"
	}); err != nil {
		t.Fatal(err)
	}

	stLower, err := LoadSessionState(repo, "conv-a")
	if err != nil {
		t.Fatal(err)
	}
	stUpper, err := LoadSessionState(repo, "conv-A")
	if err != nil {
		t.Fatal(err)
	}
	if stLower.Session.ActiveModel != "model-lower" || stUpper.Session.ActiveModel != "model-upper" {
		t.Fatalf("case-distinct sessions collided: lower=%+v upper=%+v", stLower.Session, stUpper.Session)
	}
}

func TestSyncAllRepoSessionTranscriptsStorageKeyStability(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "12345678-1111-2222-3333-444444444444"
	writeTranscriptLines(t, brainTranscriptPath(brain, convID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":123,"output_tokens":45}`,
	)

	// Persist state under a storage key distinct from ConversationID.
	aliasPath := filepath.Join(SessionsDir(repo), "alias-storage-key.json")
	st := newRepoLiveState(CanonicalRepoRoot(repo))
	st.UpdatedAt = time.Now().UTC().Add(-time.Minute)
	st.Session.ConversationID = convID
	st.Session.UpdatedAt = st.UpdatedAt
	if err := writeJSONAtomic(aliasPath, st); err != nil {
		t.Fatal(err)
	}

	if err := SyncAllRepoSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncAllRepoSessionTranscripts failed: %v", err)
	}

	// Phantom file at SessionStatePath(repo, convID) must NOT be created.
	phantomPath := SessionStatePath(repo, convID)
	if _, err := os.Stat(phantomPath); !os.IsNotExist(err) {
		t.Fatalf("SyncAllRepoSessionTranscripts created phantom session file at %q (err=%v)", phantomPath, err)
	}

	updated, err := readRepoStateUnlocked(aliasPath, CanonicalRepoRoot(repo))
	if err != nil {
		t.Fatalf("read updated alias state failed: %v", err)
	}
	if updated.Models["gemini-4-neon-high"].Usage.InputTokens != 123 {
		t.Fatalf("expected alias file at %q to be synced, got models=%+v", aliasPath, updated.Models)
	}
}

func TestRecordSessionTaskFileRejectsAllASCIIControlChars(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	sid := "sess-ctrl-01"

	if err := RecordSessionTaskFile(repo, sid, "odd/tasks/good.md"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"odd/tasks/esc\x1b[31m.md",
		"odd/tasks/bel\x07.md",
		"odd/tasks/del\x7f.md",
		"\x1bodd/tasks/good.md",
		"odd/tasks/tab\t.md",
	} {
		if err := RecordSessionTaskFile(repo, sid, bad); err == nil {
			t.Errorf("RecordSessionTaskFile(%q) expected error for control char, got nil", bad)
		}
	}
	st, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.TaskFile != "odd/tasks/good.md" {
		t.Fatalf("rejected control-char path mutated TaskFile to %q", st.Session.TaskFile)
	}
}

func TestSymlinkAndOversizedFileRejection(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	outside := t.TempDir()

	// Seed external JSON targets that symlinks attempt to read.
	secretScope := filepath.Join(outside, "secret-scope.json")
	if err := os.WriteFile(secretScope, []byte(`{"scope_id":"scope-sym","repo_root":"`+CanonicalRepoRoot(repo)+`","conversation_id":"conv-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureLiveDir(ScopesDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretScope, ScopePath("scope-sym")); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveScope("scope-sym"); err == nil {
		t.Fatalf("ResolveScope must reject symlinked scope file")
	}
	if conv, found := ResolveScopeConversation("scope-sym", repo); found || conv != "" {
		t.Fatalf("ResolveScopeConversation must reject symlink, got (%q, %v)", conv, found)
	}

	secretSession := filepath.Join(outside, "secret-session.json")
	secretState := newRepoLiveState(CanonicalRepoRoot(repo))
	secretState.UpdatedAt = time.Now().UTC()
	secretState.Session.ConversationID = "conv-secret-session"
	secretState.Models["secret-model"] = ModelUsageEntry{Model: "secret-model", Runs: 1, Usage: TokenUsage{TotalTokens: 999}}
	rawSecret, _ := json.Marshal(secretState)
	if err := os.WriteFile(secretSession, rawSecret, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ensureLiveDir(SessionsDir(repo)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretSession, SessionStatePath(repo, "sess-sym")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretSession, RepoStatePath(repo)); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadSessionState(repo, "sess-sym"); err == nil {
		t.Fatalf("LoadSessionState must reject symlinked session file")
	}
	sessions, err := ListRepoSessions(repo)
	if err != nil {
		t.Fatalf("ListRepoSessions failed: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("ListRepoSessions must ignore symlinked session files, got %+v", sessions)
	}
	agg, err := LoadProjectAggregateState(repo)
	if err != nil {
		t.Fatalf("LoadProjectAggregateState failed: %v", err)
	}
	if _, leaked := agg.Models["secret-model"]; leaked || len(agg.Models) != 0 {
		t.Fatalf("LoadProjectAggregateState leaked data from symlinked files: %+v", agg.Models)
	}

	// Oversized (>4 MiB) session file must be rejected cleanly.
	bigPath := SessionStatePath(repo, "sess-oversized")
	f, err := os.OpenFile(bigPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxLiveStateFileBytes + 1024); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := LoadSessionState(repo, "sess-oversized"); err == nil {
		t.Fatalf("LoadSessionState must reject oversized session file")
	}
}

func TestLoadProjectAggregateStateIncludesLegacyWithEmptyConversationID(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	now := time.Now().UTC()

	s1 := newRepoLiveState(CanonicalRepoRoot(repo))
	s1.UpdatedAt = now.Add(-2 * time.Minute)
	s1.Session = SessionInfo{ConversationID: "conv-1", State: "working", ContextPct: 30, UpdatedAt: s1.UpdatedAt}
	s1.Models["gemini-4-neon-high"] = ModelUsageEntry{
		Model: "gemini-4-neon-high", Runs: 1, Usage: TokenUsage{InputTokens: 100, TotalTokens: 100}, LastUsedAt: s1.UpdatedAt,
	}
	if err := writeJSONAtomic(SessionStatePath(repo, "conv-1"), s1); err != nil {
		t.Fatal(err)
	}

	// Legacy state has empty ConversationID, non-empty Models & Jobs -> MUST be included.
	legacy := newRepoLiveState(CanonicalRepoRoot(repo))
	legacy.UpdatedAt = now.Add(-10 * time.Minute)
	legacy.Session = SessionInfo{ConversationID: "", State: "idle", ContextPct: -1, UpdatedAt: legacy.UpdatedAt}
	legacy.Models["gemini-4-flash"] = ModelUsageEntry{
		Model: "gemini-4-flash", Runs: 2, Usage: TokenUsage{InputTokens: 200, TotalTokens: 200}, LastUsedAt: legacy.UpdatedAt,
	}
	legacy.Jobs = []JobEntry{{ID: "j-legacy", Label: "lint", Status: "done", StartedAt: legacy.UpdatedAt, EndedAt: &legacy.UpdatedAt}}
	if err := writeJSONAtomic(RepoStatePath(repo), legacy); err != nil {
		t.Fatal(err)
	}

	agg, err := LoadProjectAggregateState(repo)
	if err != nil {
		t.Fatalf("LoadProjectAggregateState failed: %v", err)
	}
	if m := agg.Models["gemini-4-flash"]; m.Runs != 2 || m.Usage.TotalTokens != 200 {
		t.Fatalf("expected legacy state with empty ConversationID to be included, got %+v", agg.Models)
	}
	if len(agg.Jobs) != 1 || agg.Jobs[0].ID != "j-legacy" {
		t.Fatalf("expected legacy job j-legacy to be included, got %+v", agg.Jobs)
	}
	if agg.Session.ConversationID != "conv-1" {
		t.Fatalf("expected newest session conv-1 in agg.Session, got %+v", agg.Session)
	}
}

func TestSweepStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	now := time.Now().UTC()

	if staleTempFileTTL != 10*time.Minute {
		t.Fatalf("staleTempFileTTL = %v, want 10m", staleTempFileTTL)
	}

	writeWithAge := func(p string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(p, []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	staleTmp1 := filepath.Join(dir, "repo-1234.json.tmp.111")
	staleTmp2 := filepath.Join(dir, "quota.json.tmp.222")
	freshTmp := filepath.Join(dir, "repo-1234.json.tmp.fresh")
	boundaryTmp := filepath.Join(dir, "repo-1234.json.tmp.boundary")
	oldJSON := filepath.Join(dir, "repo-1234.json")
	oldLock := filepath.Join(dir, "repo-1234.json.lock")
	subDirTmp := filepath.Join(dir, "subdir.tmp.dir")

	writeWithAge(staleTmp1, staleTempFileTTL+time.Minute)
	writeWithAge(staleTmp2, 24*time.Hour)
	writeWithAge(freshTmp, staleTempFileTTL-time.Minute)
	writeWithAge(boundaryTmp, staleTempFileTTL)
	writeWithAge(oldJSON, 48*time.Hour)
	writeWithAge(oldLock, 48*time.Hour)
	if err := os.MkdirAll(subDirTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTS := now.Add(-time.Hour)
	_ = os.Chtimes(subDirTmp, oldTS, oldTS)

	outsideTarget := filepath.Join(outside, "target.json")
	writeWithAge(outsideTarget, 2*time.Hour)
	symlinkTmp := filepath.Join(dir, "escape.json.tmp.sym")
	if err := os.Symlink(outsideTarget, symlinkTmp); err != nil {
		t.Fatal(err)
	}

	outsideDir := filepath.Join(outside, "dir")
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dirSymlinkTmp := filepath.Join(dir, "dirlink.tmp.sym")
	if err := os.Symlink(outsideDir, dirSymlinkTmp); err != nil {
		t.Fatal(err)
	}

	// Missing directory must be a safe no-op.
	sweepStaleTempFiles(filepath.Join(dir, "does-not-exist"), now, staleTempFileTTL)

	// Zero grace falls back to staleTempFileTTL.
	sweepStaleTempFiles(dir, now, 0)

	for _, removed := range []string{staleTmp1, staleTmp2} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Errorf("expected stale temp file %q to be removed, lstat err=%v", removed, err)
		}
	}
	for _, kept := range []string{freshTmp, boundaryTmp, oldJSON, oldLock, subDirTmp, symlinkTmp, dirSymlinkTmp, outsideTarget} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("expected %q to be preserved, lstat err=%v", kept, err)
		}
	}
}

func TestStaleTempFileSweepWiredIntoScopesSessionsAndLiveDir(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	outside := t.TempDir()
	now := time.Now().UTC()

	seedTempArtifacts := func(dir, prefix string) (stalePath, freshPath, keepJSON, keepLock, symPath, outsideFile string) {
		t.Helper()
		if err := ensureLiveDir(dir); err != nil {
			t.Fatal(err)
		}
		setAge := func(p string, content string, age time.Duration) {
			t.Helper()
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			ts := now.Add(-age)
			if err := os.Chtimes(p, ts, ts); err != nil {
				t.Fatal(err)
			}
		}
		stalePath = filepath.Join(dir, prefix+".json.tmp.stale")
		freshPath = filepath.Join(dir, prefix+".json.tmp.fresh")
		keepJSON = filepath.Join(dir, prefix+"-keep.json")
		keepLock = filepath.Join(dir, prefix+"-keep.json.lock")
		outsideFile = filepath.Join(outside, prefix+"-outside.txt")
		symPath = filepath.Join(dir, prefix+".json.tmp.sym")

		setAge(stalePath, "stale", staleTempFileTTL+2*time.Minute)
		setAge(freshPath, "fresh", 30*time.Second)
		setAge(keepJSON, "{}", 2*time.Hour)
		setAge(keepLock, "", 2*time.Hour)
		setAge(outsideFile, "secret", 2*time.Hour)
		if err := os.Symlink(outsideFile, symPath); err != nil {
			t.Fatal(err)
		}
		return
	}

	// 1. ScopesDir via BindScope -> pruneStaleScopes.
	scopeStale, scopeFresh, scopeJSON, scopeLock, scopeSym, scopeOutside := seedTempArtifacts(ScopesDir(), "scope-orphan")
	if err := BindScope("scope-active", repo, "conv-active"); err != nil {
		t.Fatalf("BindScope failed: %v", err)
	}
	if _, err := os.Lstat(scopeStale); !os.IsNotExist(err) {
		t.Errorf("ScopesDir stale temp %q not removed: %v", scopeStale, err)
	}
	for _, kept := range []string{scopeFresh, scopeJSON, scopeLock, scopeSym, scopeOutside} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("ScopesDir preserved file %q missing: %v", kept, err)
		}
	}

	// 2a. SessionsDir with zero valid .json files via ListRepoSessions -> listAndPruneRepoSessionFiles.
	sessStaleEmpty, sessFreshEmpty, _, _, _, _ := seedTempArtifacts(SessionsDir(repo), "sess-empty")
	sessions, err := ListRepoSessions(repo)
	if err != nil {
		t.Fatalf("ListRepoSessions failed: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %+v", sessions)
	}
	if _, err := os.Lstat(sessStaleEmpty); !os.IsNotExist(err) {
		t.Errorf("SessionsDir (empty) stale temp %q not removed: %v", sessStaleEmpty, err)
	}
	if _, err := os.Lstat(sessFreshEmpty); err != nil {
		t.Errorf("SessionsDir (empty) fresh temp %q missing: %v", sessFreshEmpty, err)
	}

	// 2b. SessionsDir with an active session file via ListRepoSessions.
	if err := UpdateSessionForSession(repo, "sess-active-1", func(s *SessionInfo, _ time.Time) {
		s.State = "working"
	}); err != nil {
		t.Fatal(err)
	}
	sessStale, sessFresh, sessJSON, sessLock, sessSym, sessOutside := seedTempArtifacts(SessionsDir(repo), "sess-orphan")
	sessions, err = ListRepoSessions(repo)
	if err != nil {
		t.Fatalf("ListRepoSessions with active session failed: %v", err)
	}
	if len(sessions) != 1 || sessions[0].ConversationID != "sess-active-1" {
		t.Fatalf("unexpected sessions: %+v", sessions)
	}
	if _, err := os.Lstat(sessStale); !os.IsNotExist(err) {
		t.Errorf("SessionsDir stale temp %q not removed: %v", sessStale, err)
	}
	for _, kept := range []string{sessFresh, sessJSON, sessLock, sessSym, sessOutside, SessionStatePath(repo, "sess-active-1")} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("SessionsDir preserved file %q missing: %v", kept, err)
		}
	}

	// 3a. LiveDir via UpdateSession -> updateStateAtPath.
	liveStale1, liveFresh1, liveJSON1, liveLock1, liveSym1, liveOutside1 := seedTempArtifacts(LiveDir(), "repo-orphan-1")
	if err := UpdateSession(repo, func(s *SessionInfo) {
		s.State = "working"
	}); err != nil {
		t.Fatalf("UpdateSession failed: %v", err)
	}
	if _, err := os.Lstat(liveStale1); !os.IsNotExist(err) {
		t.Errorf("LiveDir stale temp %q not removed by UpdateSession: %v", liveStale1, err)
	}
	for _, kept := range []string{liveFresh1, liveJSON1, liveLock1, liveSym1, liveOutside1} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("LiveDir preserved file %q missing after UpdateSession: %v", kept, err)
		}
	}

	// 3b. LiveDir via UpdateSessionForSession -> updateStateAtPath (even though target is in SessionsDir).
	liveStale2 := filepath.Join(LiveDir(), "repo-orphan-2.json.tmp.stale")
	if err := os.WriteFile(liveStale2, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTS := now.Add(-staleTempFileTTL - time.Minute)
	if err := os.Chtimes(liveStale2, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSessionForSession(repo, "sess-active-2", func(s *SessionInfo, _ time.Time) {
		s.State = "working"
	}); err != nil {
		t.Fatalf("UpdateSessionForSession failed: %v", err)
	}
	if _, err := os.Lstat(liveStale2); !os.IsNotExist(err) {
		t.Errorf("LiveDir stale temp %q not removed by UpdateSessionForSession: %v", liveStale2, err)
	}

	// 3c. LiveDir via SaveQuotaCache.
	quotaStale, quotaFresh, quotaKeepJSON, quotaKeepLock, quotaSym, quotaOutside := seedTempArtifacts(LiveDir(), "quota-orphan")
	if err := SaveQuotaCache(&QuotaSnapshot{FetchedAt: now, Groups: []QuotaGroup{}}); err != nil {
		t.Fatalf("SaveQuotaCache failed: %v", err)
	}
	if _, err := os.Lstat(quotaStale); !os.IsNotExist(err) {
		t.Errorf("LiveDir stale temp %q not removed by SaveQuotaCache: %v", quotaStale, err)
	}
	for _, kept := range []string{quotaFresh, quotaKeepJSON, quotaKeepLock, quotaSym, quotaOutside, QuotaCachePath()} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("LiveDir preserved file %q missing after SaveQuotaCache: %v", kept, err)
		}
	}
}

func TestListRepoSessionsFiltersGhostNativeSubagents(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	now := time.Now().UTC()

	parentID := "aaaa0000-1111-2222-3333-444444444444"
	childByAgentID := "bbbb0000-1111-2222-3333-444444444444"
	childByTranscriptID := "cccc0000-1111-2222-3333-444444444444"
	taskCronSessionID := "dddd0000-1111-2222-3333-444444444444"
	selfMentionID := "eeee0000-1111-2222-3333-444444444444"

	parentTP := brainTranscriptPath(brain, parentID)
	writeTranscriptLines(t, parentTP,
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"hello"}`,
	)

	// Native subagent transcript: starts with SYSTEM_MESSAGE [Message] ... sender=<parent> without "/task-" and before any USER_INPUT.
	childTP := brainTranscriptPath(brain, childByTranscriptID)
	writeTranscriptLines(t, childTP,
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] from sender=aaaa0000-1111-2222-3333-444444444444: explore repo"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":50,"output_tokens":10}`,
	)

	// Scheduled task message containing "/task-" is NOT a native subagent handoff.
	taskTP := brainTranscriptPath(brain, taskCronSessionID)
	writeTranscriptLines(t, taskTP,
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] sender=scheduler/task-123 run nightly check"}`,
	)

	// Session with USER_INPUT before any SYSTEM_MESSAGE is a real top-level chat.
	selfTP := brainTranscriptPath(brain, selfMentionID)
	writeTranscriptLines(t, selfTP,
		`{"step_index":0,"source":"USER","type":"USER_INPUT","status":"DONE","content":"hi"}`,
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] sender=other-id"}`,
	)

	// Persist parent session referencing childByAgentID in Agents.
	parentState := newRepoLiveState(CanonicalRepoRoot(repo))
	parentState.UpdatedAt = now.Add(-1 * time.Minute)
	parentState.Session = SessionInfo{ConversationID: parentID, TranscriptPath: parentTP, State: "idle", UpdatedAt: parentState.UpdatedAt}
	parentState.Agents = []AgentEntry{
		{ID: "ag-child", Role: "gentle-ai-explore", Effort: "native", ConversationID: childByAgentID, Status: "done", StartedAt: now.Add(-2 * time.Minute)},
	}
	parentState.Models["gemini-4-neon-high"] = ModelUsageEntry{Model: "gemini-4-neon-high", Runs: 1, Usage: TokenUsage{InputTokens: 100, TotalTokens: 100}}
	if err := writeJSONAtomic(SessionStatePath(repo, parentID), parentState); err != nil {
		t.Fatal(err)
	}

	// Ghost session 1: matches parent's AgentEntry.ConversationID.
	ghost1 := newRepoLiveState(CanonicalRepoRoot(repo))
	ghost1.UpdatedAt = now
	ghost1.Session = SessionInfo{ConversationID: childByAgentID, State: "working", UpdatedAt: now}
	ghost1.Models["gemini-4-flash"] = ModelUsageEntry{Model: "gemini-4-flash", Runs: 1, Usage: TokenUsage{InputTokens: 30, TotalTokens: 30}}
	if err := writeJSONAtomic(SessionStatePath(repo, childByAgentID), ghost1); err != nil {
		t.Fatal(err)
	}

	// Ghost session 2: identified only by native subagent handoff transcript header.
	ghost2 := newRepoLiveState(CanonicalRepoRoot(repo))
	ghost2.UpdatedAt = now.Add(-30 * time.Second)
	ghost2.Session = SessionInfo{ConversationID: childByTranscriptID, TranscriptPath: childTP, State: "working", UpdatedAt: ghost2.UpdatedAt}
	if err := writeJSONAtomic(SessionStatePath(repo, childByTranscriptID), ghost2); err != nil {
		t.Fatal(err)
	}

	// Real session with /task- sender header -> MUST stay visible.
	taskState := newRepoLiveState(CanonicalRepoRoot(repo))
	taskState.UpdatedAt = now.Add(-2 * time.Minute)
	taskState.Session = SessionInfo{ConversationID: taskCronSessionID, TranscriptPath: taskTP, State: "idle", UpdatedAt: taskState.UpdatedAt}
	if err := writeJSONAtomic(SessionStatePath(repo, taskCronSessionID), taskState); err != nil {
		t.Fatal(err)
	}

	// Real session that lists its own ConversationID in Agents and has USER_INPUT before SYSTEM_MESSAGE -> MUST stay visible.
	selfState := newRepoLiveState(CanonicalRepoRoot(repo))
	selfState.UpdatedAt = now.Add(-3 * time.Minute)
	selfState.Session = SessionInfo{ConversationID: selfMentionID, TranscriptPath: selfTP, State: "idle", UpdatedAt: selfState.UpdatedAt}
	selfState.Agents = []AgentEntry{
		{ID: "ag-self", Role: "self", ConversationID: selfMentionID, Status: "done", StartedAt: now.Add(-3 * time.Minute)},
	}
	if err := writeJSONAtomic(SessionStatePath(repo, selfMentionID), selfState); err != nil {
		t.Fatal(err)
	}

	sessions, err := ListRepoSessions(repo)
	if err != nil {
		t.Fatalf("ListRepoSessions failed: %v", err)
	}
	got := map[string]bool{}
	for _, s := range sessions {
		got[s.ConversationID] = true
	}
	if len(sessions) != 3 || !got[parentID] || !got[taskCronSessionID] || !got[selfMentionID] {
		t.Fatalf("expected only [parent, task, self] sessions, got %+v", sessions)
	}
	if got[childByAgentID] || got[childByTranscriptID] {
		t.Fatalf("ghost native subagent sessions leaked into ListRepoSessions: %+v", sessions)
	}

	// Verify helper directly.
	if !isNativeSubagentTranscriptFile(childTP) {
		t.Errorf("isNativeSubagentTranscriptFile(childTP) = false, want true")
	}
	if isNativeSubagentTranscriptFile(parentTP) {
		t.Errorf("isNativeSubagentTranscriptFile(parentTP) = true, want false")
	}
	if isNativeSubagentTranscriptFile(taskTP) {
		t.Errorf("isNativeSubagentTranscriptFile(taskTP) = true, want false")
	}
	if isNativeSubagentTranscriptFile(selfTP) {
		t.Errorf("isNativeSubagentTranscriptFile(selfTP) = true, want false")
	}
	if isNativeSubagentTranscriptFile(filepath.Join(brain, "missing.jsonl")) {
		t.Errorf("isNativeSubagentTranscriptFile(missing) = true, want false")
	}

	// Verify LoadProjectAggregateState does NOT drop token usage recorded on childByAgentID.
	agg, err := LoadProjectAggregateState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if agg.Models["gemini-4-neon-high"].Usage.TotalTokens != 100 || agg.Models["gemini-4-flash"].Usage.TotalTokens != 30 {
		t.Fatalf("LoadProjectAggregateState dropped legitimate token usage: %+v", agg.Models)
	}
}
