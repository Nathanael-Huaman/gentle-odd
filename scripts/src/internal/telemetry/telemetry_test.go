package telemetry

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPathsAndPermissions(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)

	repo := t.TempDir()
	// Create a symlink alias to verify canonicalization produces the same path.
	aliasParent := t.TempDir()
	alias := filepath.Join(aliasParent, "repo-link")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}

	p1 := RepoStatePath(repo)
	p2 := RepoStatePath(alias)
	if p1 != p2 {
		t.Fatalf("symlink alias path mismatch: %q != %q", p1, p2)
	}
	base := filepath.Base(p1)
	if !strings.HasPrefix(base, "repo-") || !strings.HasSuffix(base, ".json") || len(base) != len("repo-")+16+len(".json") {
		t.Fatalf("unexpected repo state filename %q", base)
	}
	if filepath.Dir(p1) != filepath.Join(stateDir, "live") {
		t.Fatalf("unexpected live dir: %q", filepath.Dir(p1))
	}

	if err := UpdateSession(repo, func(s *SessionInfo) {
		s.State = "working"
		s.ConversationID = "conv-1"
	}); err != nil {
		t.Fatalf("UpdateSession failed: %v", err)
	}

	dirInfo, err := os.Stat(LiveDir())
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("live dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Errorf("repo state file mode = %o, want 0600", fileInfo.Mode().Perm())
	}
}

func TestCacheHitPctMath(t *testing.T) {
	if pct, ok := CacheHitPct(TokenUsage{}); ok || pct != 0 {
		t.Errorf("zero usage = (%v, %v), want (0, false)", pct, ok)
	}
	if pct, ok := CacheHitPct(TokenUsage{OutputTokens: 500}); ok || pct != 0 {
		t.Errorf("output-only usage = (%v, %v), want (0, false)", pct, ok)
	}
	pct, ok := CacheHitPct(TokenUsage{InputTokens: 250, CacheReadTokens: 750})
	if !ok || pct != 75.0 {
		t.Errorf("75%% cache hit = (%v, %v), want (75, true)", pct, ok)
	}
}

func TestRecordStatuslinePreservesStateAndJobs(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()

	// Unknown state loads cleanly with ContextPct = -1.
	initSt, err := LoadRepoState(repo)
	if err != nil {
		t.Fatalf("LoadRepoState empty: %v", err)
	}
	if initSt.Session.ContextPct != -1 || initSt.Version != LiveStateVersion {
		t.Fatalf("unexpected initial state: %+v", initSt)
	}

	if err := UpdateSession(repo, func(s *SessionInfo) {
		s.State = "working"
		s.ConversationID = "c-42"
		s.LastTool = "run_command"
	}); err != nil {
		t.Fatal(err)
	}
	if err := StartJob(repo, JobEntry{ID: "j1", Label: "Unit tests", Command: "go test ./..."}); err != nil {
		t.Fatal(err)
	}
	if err := RecordStatusline(repo, "gemini-4-hydrogen-high", 42); err != nil {
		t.Fatal(err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.State != "working" || st.Session.ConversationID != "c-42" || st.Session.LastTool != "run_command" {
		t.Errorf("RecordStatusline clobbered session fields: %+v", st.Session)
	}
	if st.Session.ActiveModel != "gemini-4-hydrogen-high" || st.Session.ContextPct != 42 {
		t.Errorf("RecordStatusline did not update model/ctx: %+v", st.Session)
	}
	if len(st.Jobs) != 1 || st.Jobs[0].ID != "j1" {
		t.Errorf("RecordStatusline clobbered jobs: %+v", st.Jobs)
	}
}

func TestRecordStatuslinePreservesPriorContextPct(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()

	if err := RecordStatusline(repo, "model-a", 42); err != nil {
		t.Fatalf("RecordStatusline initial failed: %v", err)
	}
	if err := RecordStatusline(repo, "model-b", -1); err != nil {
		t.Fatalf("RecordStatusline partial failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatalf("LoadRepoState failed: %v", err)
	}
	if st.Session.ContextPct != 42 {
		t.Errorf("ContextPct = %d, want 42 preserved across partial update", st.Session.ContextPct)
	}
	if st.Session.ActiveModel != "model-b" {
		t.Errorf("ActiveModel = %q, want model-b", st.Session.ActiveModel)
	}

	// Verify clamping 0..100 when contextPct >= 0.
	if err := RecordStatusline(repo, "model-c", 150); err != nil {
		t.Fatalf("RecordStatusline clamp failed: %v", err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatalf("LoadRepoState failed: %v", err)
	}
	if st.Session.ContextPct != 100 {
		t.Errorf("ContextPct = %d, want 100 clamped", st.Session.ContextPct)
	}
}

func TestCorruptLiveStateRecoversWith0600Permissions(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	path := RepoStatePath(repo)

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{corrupt json!!!"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadRepoState(repo); err == nil {
		t.Fatal("expected LoadRepoState to return error on corrupt JSON")
	}

	if err := UpdateSession(repo, func(s *SessionInfo) {
		s.State = "working"
		s.ConversationID = "recovered-conv"
	}); err != nil {
		t.Fatalf("UpdateSession recovery failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatalf("LoadRepoState after recovery failed: %v", err)
	}
	if st.Session.State != "working" || st.Session.ConversationID != "recovered-conv" || st.Session.ContextPct != -1 {
		t.Fatalf("unexpected recovered session state: %+v", st.Session)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("recovered repo state file mode = %o, want 0600", info.Mode().Perm())
	}
}

func TestPruneJobsAndAgents(t *testing.T) {
	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	tExpired := now.Add(-24*time.Hour - time.Minute)
	tWithin24hOld := now.Add(-23 * time.Hour)
	t10m := now.Add(-10 * time.Minute)
	t5m := now.Add(-5 * time.Minute)
	t1m := now.Add(-1 * time.Minute)
	tStaleRun := now.Add(-16 * time.Minute)
	tStaleBg := now.Add(-31 * time.Minute)
	tFreshRun := now.Add(-5 * time.Minute)
	tFreshBg := now.Add(-20 * time.Minute)

	code0 := 0
	code1 := 1
	st := &RepoLiveState{
		Version: LiveStateVersion,
		Jobs: []JobEntry{
			{ID: "stale-run", Status: "running", StartedAt: tStaleRun},
			{ID: "stale-bg", Status: "bg", StartedAt: tStaleBg},
			{ID: "fresh-run", Status: "running", StartedAt: tFreshRun},
			{ID: "fresh-bg", Status: "bg", StartedAt: tFreshBg},
			{ID: "expired-24h", Status: "done", StartedAt: tExpired.Add(-time.Second), EndedAt: &tExpired, ExitCode: &code0},
			{ID: "fin-1", Status: "done", StartedAt: tWithin24hOld.Add(-time.Second), EndedAt: &tWithin24hOld, ExitCode: &code0},
			{ID: "fin-2", Status: "failed", StartedAt: t10m.Add(-time.Second), EndedAt: &t10m, ExitCode: &code1},
			{ID: "fin-3", Status: "done", StartedAt: t5m.Add(-time.Second), EndedAt: &t5m, ExitCode: &code0},
			{ID: "fin-4", Status: "done", StartedAt: t1m.Add(-time.Second), EndedAt: &t1m, ExitCode: &code0},
		},
		Agents: []AgentEntry{
			{ID: "ag-stale", Status: "running", StartedAt: now.Add(-31 * time.Minute)},
			{ID: "ag-active", Status: "running", StartedAt: now.Add(-20 * time.Minute)},
			{ID: "ag-expired-24h", Status: "done", StartedAt: tExpired.Add(-time.Second), EndedAt: &tExpired, ExitCode: &code0},
			{ID: "ag-1", Status: "done", StartedAt: tWithin24hOld.Add(-time.Second), EndedAt: &tWithin24hOld, ExitCode: &code0},
			{ID: "ag-2", Status: "failed", StartedAt: t10m.Add(-time.Second), EndedAt: &t10m, ExitCode: &code1},
			{ID: "ag-3", Status: "done", StartedAt: t5m.Add(-time.Second), EndedAt: &t5m, ExitCode: &code0},
			{ID: "ag-4", Status: "done", StartedAt: t1m.Add(-time.Second), EndedAt: &t1m, ExitCode: &code0},
		},
		Models: map[string]ModelUsageEntry{},
	}

	st.Prune(now)

	wantJobs := map[string]bool{"fresh-run": true, "fresh-bg": true, "fin-2": true, "fin-3": true, "fin-4": true}
	if len(st.Jobs) != len(wantJobs) {
		t.Fatalf("got %d jobs %+v, want %d", len(st.Jobs), st.Jobs, len(wantJobs))
	}
	for _, j := range st.Jobs {
		if !wantJobs[j.ID] {
			t.Errorf("unexpected job kept: %+v", j)
		}
	}

	wantAgents := map[string]bool{"ag-active": true, "ag-1": true, "ag-2": true, "ag-3": true, "ag-4": true}
	if len(st.Agents) != len(wantAgents) {
		t.Fatalf("got %d agents %+v, want %d", len(st.Agents), st.Agents, len(wantAgents))
	}
	for _, a := range st.Agents {
		if !wantAgents[a.ID] {
			t.Errorf("unexpected agent kept: %+v", a)
		}
	}

	// Verify fewer than 3 finished entries within 24h (all >60s old) are all retained,
	// while entries >24h old are pruned even if total finished < 3.
	stFew := &RepoLiveState{
		Version: LiveStateVersion,
		Jobs: []JobEntry{
			{ID: "too-old", Status: "done", StartedAt: tExpired.Add(-time.Second), EndedAt: &tExpired, ExitCode: &code0},
			{ID: "kept-10m", Status: "done", StartedAt: t10m.Add(-time.Second), EndedAt: &t10m, ExitCode: &code0},
			{ID: "kept-23h", Status: "failed", StartedAt: tWithin24hOld.Add(-time.Second), EndedAt: &tWithin24hOld, ExitCode: &code1},
		},
		Agents: []AgentEntry{
			{ID: "ag-too-old", Status: "done", StartedAt: tExpired.Add(-time.Second), EndedAt: &tExpired, ExitCode: &code0},
			{ID: "ag-kept-10m", Status: "done", StartedAt: t10m.Add(-time.Second), EndedAt: &t10m, ExitCode: &code0},
			{ID: "ag-kept-23h", Status: "failed", StartedAt: tWithin24hOld.Add(-time.Second), EndedAt: &tWithin24hOld, ExitCode: &code1},
		},
		Models: map[string]ModelUsageEntry{},
	}
	stFew.Prune(now)
	if len(stFew.Jobs) != 2 || stFew.Jobs[0].ID != "kept-10m" || stFew.Jobs[1].ID != "kept-23h" {
		t.Fatalf("expected 2 finished jobs within 24h retained, got %+v", stFew.Jobs)
	}
	if len(stFew.Agents) != 2 || stFew.Agents[0].ID != "ag-kept-10m" || stFew.Agents[1].ID != "ag-kept-23h" {
		t.Fatalf("expected 2 finished agents within 24h retained, got %+v", stFew.Agents)
	}
}

func TestPruneJobsCap3AndAgentsCap8(t *testing.T) {
	now := time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC)
	code0 := 0
	endAt := func(minsAgo int) *time.Time {
		ts := now.Add(-time.Duration(minsAgo) * time.Minute)
		return &ts
	}

	st := &RepoLiveState{
		Version: LiveStateVersion,
		Jobs: []JobEntry{
			{ID: "job-old-1", Status: "done", StartedAt: now.Add(-50 * time.Minute), EndedAt: endAt(49), ExitCode: &code0},
			{ID: "job-old-2", Status: "done", StartedAt: now.Add(-40 * time.Minute), EndedAt: endAt(39), ExitCode: &code0},
			{ID: "job-keep-3", Status: "done", StartedAt: now.Add(-30 * time.Minute), EndedAt: endAt(29), ExitCode: &code0},
			{ID: "job-keep-2", Status: "done", StartedAt: now.Add(-20 * time.Minute), EndedAt: endAt(19), ExitCode: &code0},
			{ID: "job-keep-1", Status: "done", StartedAt: now.Add(-10 * time.Minute), EndedAt: endAt(9), ExitCode: &code0},
		},
		Agents: []AgentEntry{
			// 2 oldest finished workers should be evicted once finished agents > 8
			{ID: "worker-evict-1", Role: "gentle-ai-worker", Status: "done", StartedAt: now.Add(-60 * time.Minute), EndedAt: endAt(59), ExitCode: &code0},
			{ID: "worker-evict-2", Role: "gentle-ai-explore", Status: "done", StartedAt: now.Add(-50 * time.Minute), EndedAt: endAt(49), ExitCode: &code0},
			// 3-lens RDD 4R batch + verifier + 4 follow-up workers = 8 finished agents retained
			{ID: "rdd-risk", Role: "review-risk", Status: "done", StartedAt: now.Add(-40 * time.Minute), EndedAt: endAt(39), ExitCode: &code0},
			{ID: "rdd-readability", Role: "review-readability", Status: "done", StartedAt: now.Add(-40 * time.Minute), EndedAt: endAt(38), ExitCode: &code0},
			{ID: "rdd-reliability", Role: "review-reliability", Status: "done", StartedAt: now.Add(-40 * time.Minute), EndedAt: endAt(37), ExitCode: &code0},
			{ID: "verifier", Role: "gentle-ai-verify", Status: "done", StartedAt: now.Add(-30 * time.Minute), EndedAt: endAt(25), ExitCode: &code0},
			{ID: "worker-t1", Role: "gentle-ai-worker", Status: "done", StartedAt: now.Add(-20 * time.Minute), EndedAt: endAt(18), ExitCode: &code0},
			{ID: "worker-t2", Role: "gentle-ai-worker", Status: "done", StartedAt: now.Add(-20 * time.Minute), EndedAt: endAt(16), ExitCode: &code0},
			{ID: "worker-t3", Role: "gentle-ai-worker", Status: "done", StartedAt: now.Add(-20 * time.Minute), EndedAt: endAt(14), ExitCode: &code0},
			{ID: "worker-t4", Role: "gentle-ai-worker", Status: "done", StartedAt: now.Add(-10 * time.Minute), EndedAt: endAt(5), ExitCode: &code0},
			// Plus 1 active running agent (never counts against the 8-finished cap)
			{ID: "worker-running", Role: "gentle-ai-worker", Status: "running", StartedAt: now.Add(-2 * time.Minute)},
		},
		Models: map[string]ModelUsageEntry{},
	}

	st.Prune(now)

	wantJobs := map[string]bool{"job-keep-1": true, "job-keep-2": true, "job-keep-3": true}
	if len(st.Jobs) != len(wantJobs) {
		t.Fatalf("got %d jobs %+v, want %d (maxFinishedJobs=3)", len(st.Jobs), st.Jobs, len(wantJobs))
	}
	for _, j := range st.Jobs {
		if !wantJobs[j.ID] {
			t.Errorf("unexpected job kept: %+v", j)
		}
	}

	wantAgents := map[string]bool{
		"rdd-risk":        true,
		"rdd-readability": true,
		"rdd-reliability": true,
		"verifier":        true,
		"worker-t1":       true,
		"worker-t2":       true,
		"worker-t3":       true,
		"worker-t4":       true,
		"worker-running":  true,
	}
	if len(st.Agents) != len(wantAgents) {
		t.Fatalf("got %d agents %+v, want %d (1 running + maxFinishedAgents=8)", len(st.Agents), st.Agents, len(wantAgents))
	}
	for _, a := range st.Agents {
		if !wantAgents[a.ID] {
			t.Errorf("unexpected agent kept: %+v", a)
		}
	}
}

func TestFinishNativeAgentAndCompleteSessionStop(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()

	if err := StartAgent(repo, AgentEntry{
		ID:     "runner-1",
		Role:   "gentle-ai-worker",
		Model:  "claude-sonnet-5-5-high",
		Effort: "high",
		Status: "running",
	}); err != nil {
		t.Fatal(err)
	}
	if err := StartAgent(repo, AgentEntry{
		ID:     "native-1",
		Role:   "gentle-ai-explore",
		Model:  "inherit",
		Effort: "native",
		Status: "running",
	}); err != nil {
		t.Fatal(err)
	}
	if err := StartAgent(repo, AgentEntry{
		ID:     "native-2",
		Role:   "research",
		Model:  "flash",
		Effort: "native",
		Status: "running",
	}); err != nil {
		t.Fatal(err)
	}

	if err := FinishNativeAgent(repo, "gentle-ai-explore", "done"); err != nil {
		t.Fatalf("FinishNativeAgent failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 3 {
		t.Fatalf("expected 3 agents, got %+v", st.Agents)
	}
	if st.Agents[0].Status != "running" {
		t.Errorf("runner agent should remain running, got %+v", st.Agents[0])
	}
	if st.Agents[1].Status != "done" || st.Agents[1].EndedAt == nil {
		t.Errorf("native-1 should be done with EndedAt, got %+v", st.Agents[1])
	}
	if st.Agents[2].Status != "running" {
		t.Errorf("native-2 should still be running, got %+v", st.Agents[2])
	}
	if len(st.Models) != 0 {
		t.Errorf("native agent finish should not pollute Models, got %+v", st.Models)
	}

	if err := CompleteSessionStop(repo, "conv-stop"); err != nil {
		t.Fatalf("CompleteSessionStop failed: %v", err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Agents[0].Status != "running" {
		t.Errorf("CompleteSessionStop must preserve runner-launched running agent, got %+v", st.Agents[0])
	}
	if st.Agents[2].Status != "done" || st.Agents[2].EndedAt == nil {
		t.Errorf("CompleteSessionStop must transition remaining native running agent to done, got %+v", st.Agents[2])
	}
}

func TestConcurrentUpdatesUnderRace(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()

	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers * 2)

	for i := 0; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			id := "ag-" + string(rune('a'+idx))
			if err := StartAgent(repo, AgentEntry{ID: id, Role: "gentle-ai-explore", Model: "gemini-4-carbon-low", Effort: "low"}); err != nil {
				t.Errorf("StartAgent(%s): %v", id, err)
				return
			}
			usage := TokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 300, TotalTokens: 450}
			if err := FinishAgent(repo, id, "done", 0, usage); err != nil {
				t.Errorf("FinishAgent(%s): %v", id, err)
			}
		}()
		go func() {
			defer wg.Done()
			cmd := "go test ./pkg-" + string(rune('a'+idx))
			if err := StartJob(repo, JobEntry{Label: "test", Command: cmd}); err != nil {
				t.Errorf("StartJob(%s): %v", cmd, err)
				return
			}
			code := 0
			if err := FinishJob(repo, cmd, "done", &code, "", ""); err != nil {
				t.Errorf("FinishJob(%s): %v", cmd, err)
			}
		}()
	}
	wg.Wait()

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatalf("LoadRepoState: %v", err)
	}
	m, ok := st.Models["gemini-4-carbon-low"]
	if !ok {
		t.Fatalf("missing model usage entry after concurrent FinishAgent")
	}
	if m.Runs != workers {
		t.Errorf("model Runs = %d, want %d", m.Runs, workers)
	}
	if m.Usage.InputTokens != int64(workers*100) || m.Usage.CacheReadTokens != int64(workers*300) || m.Usage.TotalTokens != int64(workers*450) {
		t.Errorf("unexpected accumulated token totals: %+v", m.Usage)
	}
	pct, hasPct := CacheHitPct(m.Usage)
	if !hasPct || pct != 75.0 {
		t.Errorf("accumulated CacheHitPct = (%v, %v), want (75, true)", pct, hasPct)
	}
}

func TestParseAgyUsageJSON(t *testing.T) {
	raw := []byte(`{
		"session_id": "abc",
		"response": "ok",
		"usage": {
			"input_tokens": 1200,
			"output_tokens": 350,
			"thinking_tokens": 450,
			"cache_read_tokens": 4800,
			"total_tokens": 6800
		}
	}`)
	u, ok := ParseAgyUsageJSON(raw)
	if !ok {
		t.Fatal("expected ParseAgyUsageJSON to succeed")
	}
	if u.InputTokens != 1200 || u.OutputTokens != 350 || u.ThinkingTokens != 450 || u.CacheReadTokens != 4800 || u.TotalTokens != 6800 {
		t.Fatalf("unexpected TokenUsage: %+v", u)
	}
	pct, has := CacheHitPct(u)
	if !has || pct != 80.0 {
		t.Fatalf("CacheHitPct = (%v, %v), want (80, true)", pct, has)
	}

	if _, ok := ParseAgyUsageJSON([]byte(`{"response":"no usage"}`)); ok {
		t.Error("expected ok=false when usage key is absent")
	}
	if _, ok := ParseAgyUsageJSON([]byte(`not json`)); ok {
		t.Error("expected ok=false for non-JSON input")
	}
}

func TestParseAndRefreshQuotaCLIJSON(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)

	raw := []byte(`{
		"command": {
			"data": {
				"groups": [
					{
						"name": "Gemini",
						"buckets": [
							{"id": "gemini-5h", "name": "5h window", "window": "5h", "remaining_fraction": 0.95, "reset_time": "2026-12-14T22:48:00Z", "description": "Gemini 5h"},
							{"id": "gemini-weekly", "name": "Weekly", "window": "weekly", "remaining_fraction": 0.88, "reset_time": "2026-12-20T00:00:00Z", "description": "Gemini weekly"}
						]
					},
					{
						"name": "Claude / GPT",
						"buckets": [
							{"id": "claude-5h", "name": "5h window", "window": "5h", "remaining_fraction": 0.42, "reset_time": "2026-12-14T21:10:00Z"}
						]
					}
				]
			}
		}
	}`)

	snap, err := ParseQuotaCLIJSON(raw, now)
	if err != nil {
		t.Fatalf("ParseQuotaCLIJSON failed: %v", err)
	}
	if len(snap.Groups) != 2 || snap.Groups[0].Name != "Gemini" || len(snap.Groups[0].Buckets) != 2 {
		t.Fatalf("unexpected parsed groups: %+v", snap.Groups)
	}
	if snap.Groups[0].Buckets[0].RemainingFraction != 0.95 || snap.Groups[0].Buckets[0].Window != "5h" {
		t.Fatalf("unexpected bucket: %+v", snap.Groups[0].Buckets[0])
	}

	// Write stub agy script that counts invocations to test TTL cache hit vs refresh.
	stubDir := t.TempDir()
	counterFile := filepath.Join(stubDir, "calls.txt")
	stubBin := filepath.Join(stubDir, "agy-stub.sh")
	script := "#!/bin/sh\n" +
		"echo x >> \"" + counterFile + "\"\n" +
		"if [ \"$1\" = \"usage\" ] && [ \"$2\" = \"--json\" ]; then\n" +
		"  cat <<'JSON'\n" + string(raw) + "\nJSON\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(stubBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// First call: cache miss -> executes stub.
	q1, err := RefreshQuota(context.Background(), stubBin, 60*time.Second)
	if err != nil || len(q1.Groups) != 2 {
		t.Fatalf("RefreshQuota initial failed: err=%v q=%+v", err, q1)
	}
	// Second call within TTL: cache hit -> does NOT execute stub.
	q2, err := RefreshQuota(context.Background(), stubBin, 60*time.Second)
	if err != nil || len(q2.Groups) != 2 {
		t.Fatalf("RefreshQuota cache hit failed: err=%v q=%+v", err, q2)
	}
	callsData, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(callsData), "\n"); got != 1 {
		t.Fatalf("expected exactly 1 stub invocation due to TTL cache, got %d", got)
	}

	// Force stale cache + failing binary -> returns stale cache alongside error.
	stale := *q1
	stale.FetchedAt = time.Now().Add(-2 * time.Minute)
	if err := SaveQuotaCache(&stale); err != nil {
		t.Fatal(err)
	}
	failBin := filepath.Join(stubDir, "agy-fail.sh")
	if err := os.WriteFile(failBin, []byte("#!/bin/sh\necho boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	q3, err := RefreshQuota(context.Background(), failBin, 60*time.Second)
	if err == nil {
		t.Fatal("expected error when agy usage fails on expired cache")
	}
	if q3 == nil || len(q3.Groups) != 2 {
		t.Fatalf("expected stale cache returned alongside error, got %+v", q3)
	}

	// Verify quota.json permissions and valid JSON.
	rawCached, err := os.ReadFile(QuotaCachePath())
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip QuotaSnapshot
	if err := json.Unmarshal(rawCached, &roundTrip); err != nil {
		t.Fatalf("invalid cached quota JSON: %v", err)
	}
}

func TestParseAndRefreshQuotaDisabledBuckets(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	raw := []byte(`{
		"command": {
			"data": {
				"groups": [
					{
						"name": "Gemini",
						"buckets": [
							{"id": "gemini-5h", "name": "5h window", "window": "5h", "remaining_fraction": 0.8149, "reset_time": "2026-12-15T16:00:00Z"}
						]
					},
					{
						"name": "Claude / GPT",
						"buckets": [
							{"id": "3p-weekly", "name": "Weekly", "window": "weekly", "remaining_fraction": 0.0, "reset_time": "2026-12-20T00:00:00Z"},
							{"id": "3p-5h", "name": "5h window", "window": "5h", "remaining_fraction": 0.73866695, "reset_time": "", "disabled": true}
						]
					}
				]
			}
		}
	}`)

	snap, err := ParseQuotaCLIJSON(raw, now)
	if err != nil {
		t.Fatalf("ParseQuotaCLIJSON failed: %v", err)
	}
	if len(snap.Groups) != 2 || len(snap.Groups[1].Buckets) != 2 {
		t.Fatalf("unexpected groups: %+v", snap.Groups)
	}
	if snap.Groups[0].Buckets[0].Disabled {
		t.Fatalf("expected active Gemini bucket Disabled=false, got true")
	}
	if snap.Groups[1].Buckets[0].Disabled {
		t.Fatalf("expected 3p-weekly Disabled=false, got true")
	}
	disabledBucket := snap.Groups[1].Buckets[1]
	if !disabledBucket.Disabled || disabledBucket.ID != "3p-5h" || disabledBucket.RemainingFraction != 0.73866695 {
		t.Fatalf("unexpected 3p-5h bucket: %+v", disabledBucket)
	}

	stubDir := t.TempDir()
	stubBin := filepath.Join(stubDir, "agy-disabled-stub.sh")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"usage\" ] && [ \"$2\" = \"--json\" ]; then\n" +
		"  cat <<'JSON'\n" + string(raw) + "\nJSON\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(stubBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	refreshed, err := RefreshQuota(context.Background(), stubBin, 60*time.Second)
	if err != nil {
		t.Fatalf("RefreshQuota failed: %v", err)
	}
	if !refreshed.Groups[1].Buckets[1].Disabled {
		t.Fatalf("expected RefreshQuota to preserve Disabled=true on 3p-5h: %+v", refreshed.Groups[1].Buckets[1])
	}

	reloaded, err := LoadQuotaCache()
	if err != nil {
		t.Fatalf("LoadQuotaCache failed: %v", err)
	}
	if !reloaded.Groups[1].Buckets[1].Disabled {
		t.Fatalf("expected reloaded quota.json to preserve Disabled=true on 3p-5h: %+v", reloaded.Groups[1].Buckets[1])
	}
	if reloaded.Groups[0].Buckets[0].Disabled || reloaded.Groups[1].Buckets[0].Disabled {
		t.Fatalf("expected non-disabled buckets to remain Disabled=false after reload")
	}

	// Backward compatibility: older quota.json without "disabled" field loads cleanly.
	legacyQuota := []byte(`{
		"fetched_at": "2026-12-15T11:00:00Z",
		"groups": [
			{"name": "Gemini", "buckets": [{"id": "g-5h", "window": "5h", "remaining_fraction": 0.9, "reset_time": ""}]}
		]
	}`)
	if err := os.WriteFile(QuotaCachePath(), legacyQuota, 0o600); err != nil {
		t.Fatal(err)
	}
	legacyLoaded, err := LoadQuotaCache()
	if err != nil {
		t.Fatalf("LoadQuotaCache on legacy quota.json failed: %v", err)
	}
	if len(legacyLoaded.Groups) != 1 || len(legacyLoaded.Groups[0].Buckets) != 1 || legacyLoaded.Groups[0].Buckets[0].Disabled {
		t.Fatalf("unexpected legacy quota load: %+v", legacyLoaded)
	}
}

func TestPruneTranscriptCursorsAndBackwardCompat(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_BRAIN_DIR", t.TempDir())

	// Legacy v1 JSON without transcript_path, conversation_id, or transcript_cursors must load cleanly.
	legacyJSON := `{
		"version": "gentle-odd.live/v1",
		"repo_root": "/tmp/repo",
		"session": {"conversation_id": "conv-12345678", "state": "idle", "context_pct": 10},
		"jobs": [],
		"agents": [{"id": "ag-1", "role": "research", "model": "inherit", "effort": "native", "status": "done"}],
		"models": {}
	}`
	var legacy RepoLiveState
	if err := json.Unmarshal([]byte(legacyJSON), &legacy); err != nil {
		t.Fatalf("unmarshal legacy state: %v", err)
	}
	norm := normalizeRepoLiveState(&legacy, "/tmp/repo")
	if norm.TranscriptCursors == nil {
		t.Fatal("normalizeRepoLiveState must initialize TranscriptCursors")
	}

	now := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)
	expired := now.Add(-25 * time.Hour)
	recent := now.Add(-1 * time.Hour)

	st := newRepoLiveState("/tmp/repo")
	st.Session.ConversationID = "session-conv-0001"
	st.Agents = []AgentEntry{
		{
			ID:             "ag-live",
			Role:           "explore",
			Model:          "inherit",
			Effort:         "native",
			Status:         "running",
			StartedAt:      now.Add(-5 * time.Minute),
			ConversationID: "agent-conv-00001",
		},
	}
	// Protected cursors (>24h old, must still be kept).
	st.TranscriptCursors["session-conv-0001"] = TranscriptCursor{ByteOffset: 100, LastStepIndex: 1, UpdatedAt: expired}
	st.TranscriptCursors["agent-conv-00001"] = TranscriptCursor{ByteOffset: 200, LastStepIndex: 2, IsSubagent: true, UpdatedAt: expired}
	// Unreferenced expired cursor (must be dropped).
	st.TranscriptCursors["stale-unreferenced-01"] = TranscriptCursor{ByteOffset: 50, LastStepIndex: 0, UpdatedAt: expired}

	// Add 70 recent unreferenced cursors; total cap is 64 so oldest unreferenced must be evicted.
	for i := 0; i < 70; i++ {
		id := "recent-cursor-" + string(rune('a'+(i/26))) + string(rune('a'+(i%26))) + "-000"
		st.TranscriptCursors[id] = TranscriptCursor{
			ByteOffset:    int64(i + 1),
			LastStepIndex: i,
			UpdatedAt:     recent.Add(time.Duration(i) * time.Second),
		}
	}

	st.Prune(now)

	if _, ok := st.TranscriptCursors["session-conv-0001"]; !ok {
		t.Error("expected session cursor to be preserved across Prune")
	}
	if _, ok := st.TranscriptCursors["agent-conv-00001"]; !ok {
		t.Error("expected active agent cursor to be preserved across Prune")
	}
	if _, ok := st.TranscriptCursors["stale-unreferenced-01"]; ok {
		t.Error("expected expired unreferenced cursor to be dropped")
	}
	if len(st.TranscriptCursors) != 64 {
		t.Errorf("TranscriptCursors len = %d, want 64 cap", len(st.TranscriptCursors))
	}
}

func TestRecordStatuslineUpdateCoalesced(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	brain := t.TempDir()
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brain)
	repo := t.TempDir()

	// Empty inputs must be a no-op with zero disk writes.
	if err := RecordStatuslineUpdate(repo, "", "", -1, false, "", ""); err != nil {
		t.Fatalf("RecordStatuslineUpdate empty failed: %v", err)
	}
	if _, err := os.Stat(RepoStatePath(repo)); !os.IsNotExist(err) {
		t.Fatalf("expected zero repo state writes on empty RecordStatuslineUpdate, stat err=%v", err)
	}
	if err := RecordStatuslineUpdate(repo, "sess-noop-1234", "   ", 40, false, "", ""); err != nil {
		t.Fatalf("RecordStatuslineUpdate noop session failed: %v", err)
	}
	if _, err := os.Stat(SessionStatePath(repo, "sess-noop-1234")); !os.IsNotExist(err) {
		t.Fatalf("expected zero session state writes on noop RecordStatuslineUpdate, stat err=%v", err)
	}

	convID := "c1234567-1111-2222-3333-444444444444"
	tPath := filepath.Join(brain, convID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tPath, []byte(`{"step_index":0}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed existing session fields to verify coalesced update preserves them.
	if err := UpdateSessionForSession(repo, convID, func(s *SessionInfo, _ time.Time) {
		s.State = "working"
		s.LastTool = "read_file"
	}); err != nil {
		t.Fatal(err)
	}

	if err := RecordStatuslineUpdate(repo, convID, "gemini-4-hydrogen-high", 42, true, convID, tPath); err != nil {
		t.Fatalf("RecordStatuslineUpdate coalesced failed: %v", err)
	}

	// Legacy repo state must remain untouched when sessionID is non-empty.
	if _, err := os.Stat(RepoStatePath(repo)); !os.IsNotExist(err) {
		t.Fatalf("expected legacy repo state untouched for session update, stat err=%v", err)
	}

	st, err := LoadSessionState(repo, convID)
	if err != nil {
		t.Fatalf("LoadSessionState failed: %v", err)
	}
	if st.Session.State != "working" || st.Session.LastTool != "read_file" {
		t.Errorf("RecordStatuslineUpdate clobbered existing session fields: %+v", st.Session)
	}
	if st.Session.ActiveModel != "gemini-4-hydrogen-high" || st.Session.ContextPct != 42 {
		t.Errorf("RecordStatuslineUpdate model/context mismatch: %+v", st.Session)
	}
	if st.Session.ConversationID != convID || st.Session.TranscriptPath != filepath.Clean(tPath) {
		t.Errorf("RecordStatuslineUpdate transcript metadata mismatch: %+v", st.Session)
	}

	// Partial update (hasContext=false) preserves prior ContextPct & TranscriptPath while updating model.
	if err := RecordStatuslineUpdate(repo, convID, "model-b", -1, false, convID, ""); err != nil {
		t.Fatalf("RecordStatuslineUpdate partial failed: %v", err)
	}
	st, err = LoadSessionState(repo, convID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "model-b" || st.Session.ContextPct != 42 || st.Session.TranscriptPath != filepath.Clean(tPath) {
		t.Errorf("partial RecordStatuslineUpdate clobbered fields: %+v", st.Session)
	}

	// Clamping >100 and invalid transcript metadata handling:
	// - When statusline fields are present alongside invalid conversationID/transcriptPath,
	//   ActiveModel/ContextPct are persisted cleanly while transcript metadata is rejected and err != nil is returned.
	// - When only invalid transcript metadata is present, disk is not touched and err != nil is returned.
	if err := RecordStatuslineUpdate(repo, convID, "", 150, true, "", ""); err != nil {
		t.Fatalf("RecordStatuslineUpdate clamp failed: %v", err)
	}
	st, err = LoadSessionState(repo, convID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ContextPct != 100 || st.Session.ActiveModel != "model-b" {
		t.Fatalf("clamped RecordStatuslineUpdate mismatch: %+v", st.Session)
	}

	convID2 := "d2345678-1111-2222-3333-444444444444"
	if err := RecordStatuslineUpdate(repo, convID, "model-invalid-conv", 10, true, "../bad", ""); err == nil {
		t.Fatal("expected error for invalid conversationID")
	}
	st, err = LoadSessionState(repo, convID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "model-invalid-conv" || st.Session.ContextPct != 10 {
		t.Errorf("expected statusline fields persisted despite invalid conversationID, got: %+v", st.Session)
	}
	if st.Session.ConversationID != convID || st.Session.TranscriptPath != filepath.Clean(tPath) {
		t.Errorf("invalid conversationID mutated transcript metadata: %+v", st.Session)
	}

	if err := RecordStatuslineUpdate(repo, convID, "model-invalid-tp", 15, true, convID2, "/etc/passwd.jsonl"); err == nil {
		t.Fatal("expected error for disallowed transcriptPath")
	}
	st, err = LoadSessionState(repo, convID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "model-invalid-tp" || st.Session.ContextPct != 15 {
		t.Errorf("expected statusline fields persisted despite invalid transcriptPath, got: %+v", st.Session)
	}
	if st.Session.ConversationID != convID || st.Session.TranscriptPath != filepath.Clean(tPath) {
		t.Errorf("invalid transcriptPath mutated transcript metadata: %+v", st.Session)
	}

	if err := RecordStatuslineUpdate(repo, "sess-invalid-only-1", "", -1, false, "../bad", ""); err == nil {
		t.Fatal("expected error for transcript-only invalid conversationID")
	}
	if _, err := os.Stat(SessionStatePath(repo, "sess-invalid-only-1")); !os.IsNotExist(err) {
		t.Fatalf("expected zero disk writes for transcript-only invalid conversationID, stat err=%v", err)
	}
	if err := RecordStatuslineUpdate(repo, "sess-invalid-only-2", "", -1, false, convID, "/etc/passwd.jsonl"); err == nil {
		t.Fatal("expected error for transcript-only invalid transcriptPath")
	}
	if _, err := os.Stat(SessionStatePath(repo, "sess-invalid-only-2")); !os.IsNotExist(err) {
		t.Fatalf("expected zero disk writes for transcript-only invalid transcriptPath, stat err=%v", err)
	}

	// Switching conversationID without transcriptPath clears prior TranscriptPath.
	if err := RecordStatuslineUpdate(repo, convID, "model-c", 20, true, convID2, ""); err != nil {
		t.Fatalf("RecordStatuslineUpdate conversation switch failed: %v", err)
	}
	st, err = LoadSessionState(repo, convID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ConversationID != convID2 || st.Session.TranscriptPath != "" || st.Session.ActiveModel != "model-c" || st.Session.ContextPct != 20 {
		t.Errorf("conversation switch state mismatch: %+v", st.Session)
	}

	// On a brand-new session file where sessionID fails ValidConversationID and is passed as both
	// sessionID and conversationID, statusline fields must persist and an error must be returned,
	// while the rejected ID must NOT be written into persisted Session.ConversationID.
	if err := RecordStatuslineUpdate(repo, "bad", "model-bad-sid", 33, true, "bad", ""); err == nil {
		t.Fatal("expected error when invalid sessionID is also passed as conversationID")
	}
	badRaw, err := os.ReadFile(SessionStatePath(repo, "bad"))
	if err != nil {
		t.Fatalf("expected brand-new session file to be written for statusline fields: %v", err)
	}
	var badPersisted RepoLiveState
	if err := json.Unmarshal(badRaw, &badPersisted); err != nil {
		t.Fatalf("unmarshal brand-new session file: %v", err)
	}
	if badPersisted.Session.ActiveModel != "model-bad-sid" || badPersisted.Session.ContextPct != 33 {
		t.Errorf("expected ActiveModel and ContextPct persisted on new session file, got: %+v", badPersisted.Session)
	}
	if badPersisted.Session.ConversationID != "" {
		t.Errorf("expected rejected session ID not written into persisted Session.ConversationID, got %q", badPersisted.Session.ConversationID)
	}
}

func TestWorkingSessionStalenessTTLReconciliation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	now := time.Now().UTC()

	// 1. Stale working session with zero active work -> reconciled to idle on LoadSessionState and ListRepoSessions.
	sidStale := "sess-working-stale"
	stStale := newRepoLiveState(CanonicalRepoRoot(repo))
	stStale.UpdatedAt = now.Add(-11 * time.Minute)
	stStale.Session = SessionInfo{
		ConversationID: sidStale,
		State:          "working",
		UpdatedAt:      now.Add(-11 * time.Minute),
	}
	if err := writeJSONAtomic(SessionStatePath(repo, sidStale), stStale); err != nil {
		t.Fatal(err)
	}
	loadedStale, err := LoadSessionState(repo, sidStale)
	if err != nil {
		t.Fatal(err)
	}
	if loadedStale.Session.State != "idle" {
		t.Errorf("stale working session State = %q, want idle", loadedStale.Session.State)
	}

	// 2. Stale working session WITH a live running job -> remains working.
	sidWithJob := "sess-working-job"
	stWithJob := newRepoLiveState(CanonicalRepoRoot(repo))
	stWithJob.UpdatedAt = now.Add(-11 * time.Minute)
	stWithJob.Session = SessionInfo{
		ConversationID: sidWithJob,
		State:          "working",
		UpdatedAt:      now.Add(-11 * time.Minute),
	}
	stWithJob.Jobs = []JobEntry{{ID: "j-live", Status: "running", StartedAt: now.Add(-2 * time.Minute)}}
	if err := writeJSONAtomic(SessionStatePath(repo, sidWithJob), stWithJob); err != nil {
		t.Fatal(err)
	}
	loadedWithJob, err := LoadSessionState(repo, sidWithJob)
	if err != nil {
		t.Fatal(err)
	}
	if loadedWithJob.Session.State != "working" {
		t.Errorf("working session with active job State = %q, want working", loadedWithJob.Session.State)
	}

	// 3. Stale working session WITH a live running agent -> remains working.
	sidWithAgent := "sess-working-agent"
	stWithAgent := newRepoLiveState(CanonicalRepoRoot(repo))
	stWithAgent.UpdatedAt = now.Add(-11 * time.Minute)
	stWithAgent.Session = SessionInfo{
		ConversationID: sidWithAgent,
		State:          "working",
		UpdatedAt:      now.Add(-11 * time.Minute),
	}
	stWithAgent.Agents = []AgentEntry{{ID: "a-live", Status: "running", StartedAt: now.Add(-2 * time.Minute)}}
	if err := writeJSONAtomic(SessionStatePath(repo, sidWithAgent), stWithAgent); err != nil {
		t.Fatal(err)
	}
	loadedWithAgent, err := LoadSessionState(repo, sidWithAgent)
	if err != nil {
		t.Fatal(err)
	}
	if loadedWithAgent.Session.State != "working" {
		t.Errorf("working session with active agent State = %q, want working", loadedWithAgent.Session.State)
	}

	// 4. Fresh working session (5m old) -> remains working.
	sidFresh := "sess-working-fresh"
	stFresh := newRepoLiveState(CanonicalRepoRoot(repo))
	stFresh.UpdatedAt = now.Add(-5 * time.Minute)
	stFresh.Session = SessionInfo{
		ConversationID: sidFresh,
		State:          "working",
		UpdatedAt:      now.Add(-5 * time.Minute),
	}
	if err := writeJSONAtomic(SessionStatePath(repo, sidFresh), stFresh); err != nil {
		t.Fatal(err)
	}
	loadedFresh, err := LoadSessionState(repo, sidFresh)
	if err != nil {
		t.Fatal(err)
	}
	if loadedFresh.Session.State != "working" {
		t.Errorf("fresh working session State = %q, want working", loadedFresh.Session.State)
	}

	// 5. Working session with zero UpdatedAt -> left untouched.
	sidZero := "sess-working-zero"
	stZero := newRepoLiveState(CanonicalRepoRoot(repo))
	stZero.Session = SessionInfo{
		ConversationID: sidZero,
		State:          "working",
	}
	if err := writeJSONAtomic(SessionStatePath(repo, sidZero), stZero); err != nil {
		t.Fatal(err)
	}
	loadedZero, err := LoadSessionState(repo, sidZero)
	if err != nil {
		t.Fatal(err)
	}
	if loadedZero.Session.State != "working" {
		t.Errorf("zero-UpdatedAt working session State = %q, want working", loadedZero.Session.State)
	}

	// Verify ListRepoSessions reflects reconciled idle state for sidStale.
	summaries, err := ListRepoSessions(repo)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]SessionSummary{}
	for _, s := range summaries {
		byID[s.ConversationID] = s
	}
	if byID[sidStale].State != "idle" {
		t.Errorf("ListRepoSessions stale session State = %q, want idle", byID[sidStale].State)
	}
	if byID[sidWithJob].State != "working" || byID[sidWithAgent].State != "working" || byID[sidFresh].State != "working" {
		t.Errorf("ListRepoSessions wrongly idled active/fresh session: %+v", byID)
	}

	// 6. Stale working session whose only running job is itself expired (>staleRunningJobTTL) -> reconciled to idle.
	stExpiredJob := newRepoLiveState(CanonicalRepoRoot(repo))
	stExpiredJob.Session = SessionInfo{
		ConversationID: "sess-working-expired-job",
		State:          "working",
		UpdatedAt:      now.Add(-20 * time.Minute),
	}
	stExpiredJob.Jobs = []JobEntry{{ID: "j-expired", Status: "running", StartedAt: now.Add(-20 * time.Minute)}}
	stExpiredJob.Prune(now)
	if stExpiredJob.Session.State != "idle" {
		t.Errorf("working session with expired job after Prune State = %q, want idle", stExpiredJob.Session.State)
	}
}

func TestCallIDPairingForJobsAndNativeAgents(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	sid := "sess-callid-01"

	// Start two concurrent jobs with identical command/label but distinct CallIDs.
	j1, err := StartJobWithCallIDForSession(repo, sid, "call-job-1", "test", "go test ./...")
	if err != nil {
		t.Fatal(err)
	}
	j2, err := StartJobWithCallIDForSession(repo, sid, "call-job-2", "test", "go test ./...")
	if err != nil {
		t.Fatal(err)
	}
	if j1 == "" || j2 == "" || j1 == j2 {
		t.Fatalf("expected distinct non-empty job IDs, got j1=%q j2=%q", j1, j2)
	}

	code1 := 1
	// Finish call-job-1 out of order (older job) -> must NOT finish call-job-2!
	if err := FinishJobByCallIDForSession(repo, sid, "call-job-1", "go test ./...", "failed", &code1, "t1", "/tmp/1.log"); err != nil {
		t.Fatal(err)
	}
	st, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	jobsByID := map[string]JobEntry{}
	for _, j := range st.Jobs {
		jobsByID[j.ID] = j
	}
	if jobsByID[j1].Status != "failed" || jobsByID[j1].CallID != "call-job-1" || jobsByID[j1].ExitCode == nil || *jobsByID[j1].ExitCode != 1 {
		t.Errorf("j1 mismatch: %+v", jobsByID[j1])
	}
	if jobsByID[j2].Status != "running" {
		t.Errorf("j2 should still be running after finishing call-job-1, got %+v", jobsByID[j2])
	}

	// Re-finishing already-finished call-job-1 must NOT steal running j2.
	code0 := 0
	if err := FinishJobByCallIDForSession(repo, sid, "call-job-1", "go test ./...", "done", &code0, "", ""); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadSessionState(repo, sid)
	for _, j := range st.Jobs {
		if j.ID == j2 && j.Status != "running" {
			t.Errorf("re-finishing call-job-1 stole j2: %+v", j)
		}
	}

	// Fallback when callID is unmatched -> finishes j2 by command/LIFO.
	if err := FinishJobByCallIDForSession(repo, sid, "call-job-unknown", "go test ./...", "done", &code0, "", ""); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadSessionState(repo, sid)
	for _, j := range st.Jobs {
		if j.ID == j2 && j.Status != "done" {
			t.Errorf("expected fallback finish to close j2, got %+v", j)
		}
	}

	// Native agents with identical role and distinct CallIDs.
	a1, err := StartNativeAgentWithCallIDForSession(repo, sid, "call-ag-1", "gentle-ai-explore", "flash")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := StartNativeAgentWithCallIDForSession(repo, sid, "call-ag-2", "gentle-ai-explore", "flash")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishNativeAgentByCallIDForSession(repo, sid, "call-ag-1", "gentle-ai-explore", "failed"); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadSessionState(repo, sid)
	agByID := map[string]AgentEntry{}
	for _, a := range st.Agents {
		agByID[a.ID] = a
	}
	if agByID[a1].Status != "failed" || agByID[a1].CallID != "call-ag-1" {
		t.Errorf("a1 mismatch: %+v", agByID[a1])
	}
	if agByID[a2].Status != "running" {
		t.Errorf("a2 should remain running after finishing call-ag-1, got %+v", agByID[a2])
	}
	// Re-finishing already-finished call-ag-1 must NOT steal running a2.
	if err := FinishNativeAgentByCallIDForSession(repo, sid, "call-ag-1", "gentle-ai-explore", "done"); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadSessionState(repo, sid)
	for _, a := range st.Agents {
		if a.ID == a2 && a.Status != "running" {
			t.Errorf("re-finishing call-ag-1 stole a2: %+v", a)
		}
	}
	// Fallback when callID is empty -> LIFO role match finishes a2.
	if err := FinishNativeAgentByCallIDForSession(repo, sid, "", "gentle-ai-explore", "done"); err != nil {
		t.Fatal(err)
	}
	st, _ = LoadSessionState(repo, sid)
	for _, a := range st.Agents {
		if a.ID == a2 && a.Status != "done" {
			t.Errorf("expected LIFO fallback to finish a2, got %+v", a)
		}
	}
}

func TestAgentPIDLivenessReconciliation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	sid := "sess-pid-01"

	origAlive := isProcessAlive
	t.Cleanup(func() { isProcessAlive = origAlive })
	aliveMap := map[int]bool{
		11111: false, // dead PID
		22222: true,  // alive PID
		33333: false, // dead PID on native agent (must NOT be PID-reaped)
	}
	isProcessAlive = func(pid int) bool {
		return aliveMap[pid]
	}

	deadAgID, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "gemini-4-neon-high", "high")
	if err != nil {
		t.Fatal(err)
	}
	aliveAgID, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "gemini-4-neon-high", "high")
	if err != nil {
		t.Fatal(err)
	}
	noPIDAgID, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "gemini-4-neon-high", "high")
	if err != nil {
		t.Fatal(err)
	}
	nativeID, err := StartNativeAgentForSession(repo, sid, "research", "inherit")
	if err != nil {
		t.Fatal(err)
	}

	if err := SetAgentPIDForSession(repo, sid, deadAgID, 11111); err != nil {
		t.Fatal(err)
	}
	if err := SetAgentPIDForSession(repo, sid, aliveAgID, 22222); err != nil {
		t.Fatal(err)
	}
	if err := SetAgentPIDForSession(repo, sid, nativeID, 33333); err != nil {
		t.Fatal(err)
	}
	if err := SetAgentPIDForSession(repo, sid, noPIDAgID, 0); err == nil {
		t.Error("expected error for non-positive PID")
	}

	st, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]AgentEntry{}
	for _, a := range st.Agents {
		byID[a.ID] = a
	}
	if byID[deadAgID].Status != "error" || byID[deadAgID].EndedAt == nil {
		t.Errorf("dead PID agent should transition to error with EndedAt, got %+v", byID[deadAgID])
	}
	if byID[deadAgID].PID != 11111 {
		t.Errorf("dead PID agent PID = %d, want 11111", byID[deadAgID].PID)
	}
	if byID[aliveAgID].Status != "running" || byID[aliveAgID].EndedAt != nil {
		t.Errorf("alive PID agent should remain running, got %+v", byID[aliveAgID])
	}
	if byID[noPIDAgID].Status != "running" {
		t.Errorf("zero-PID agent within TTL should remain running, got %+v", byID[noPIDAgID])
	}
	if byID[nativeID].Status != "running" {
		t.Errorf("native agent must not be reaped by PID check, got %+v", byID[nativeID])
	}

	// Verify defaultProcessAlive against current process (alive) and invalid PID (dead).
	if !defaultProcessAlive(os.Getpid()) {
		t.Errorf("defaultProcessAlive(os.Getpid()) = false, want true")
	}
	if defaultProcessAlive(0) || defaultProcessAlive(-1) {
		t.Errorf("defaultProcessAlive must return false for <= 0")
	}
}

func TestFinishAgentSkipsZeroTokenFailureAndRecordModelUsageForSession(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	sid := "sess-usage-01"

	// Failed zero-token run (nil usage) must NOT increment Runs.
	ag1, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "model-fail-nil", "high")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishAgentWithModelForSession(repo, sid, ag1, "failed", "", 1, nil); err != nil {
		t.Fatal(err)
	}

	// Timeout zero-token run (empty TokenUsage) must NOT increment Runs.
	ag2, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "model-timeout-zero", "high")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishAgentWithModelForSession(repo, sid, ag2, "timeout", "", 1, &TokenUsage{}); err != nil {
		t.Fatal(err)
	}

	// Failed run WITH non-zero tokens MUST still record Runs and tokens.
	ag3, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "model-fail-tokens", "high")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishAgentWithModelForSession(repo, sid, ag3, "failed", "", 1, &TokenUsage{InputTokens: 200, OutputTokens: 50, TotalTokens: 250}); err != nil {
		t.Fatal(err)
	}

	// Done/ok zero-token run still records Runs.
	ag4, err := StartAgentForSession(repo, sid, "gentle-ai-worker", "model-done-zero", "high")
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishAgentWithModelForSession(repo, sid, ag4, "done", "", 0, nil); err != nil {
		t.Fatal(err)
	}

	// RecordModelUsageForSession records non-zero retry usage and ignores zero usage.
	if err := RecordModelUsageForSession(repo, sid, "model-retry", TokenUsage{InputTokens: 300, OutputTokens: 40, TotalTokens: 340}); err != nil {
		t.Fatal(err)
	}
	if err := RecordModelUsageForSession(repo, sid, "model-retry-zero", TokenUsage{}); err != nil {
		t.Fatal(err)
	}

	st, err := LoadSessionState(repo, sid)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Models["model-fail-nil"]; ok {
		t.Errorf("failed nil-usage run polluted Models: %+v", st.Models["model-fail-nil"])
	}
	if _, ok := st.Models["model-timeout-zero"]; ok {
		t.Errorf("timeout zero-usage run polluted Models: %+v", st.Models["model-timeout-zero"])
	}
	if m := st.Models["model-fail-tokens"]; m.Runs != 1 || m.Usage.TotalTokens != 250 {
		t.Errorf("failed non-zero run missing from Models: %+v", m)
	}
	if m := st.Models["model-done-zero"]; m.Runs != 1 {
		t.Errorf("done zero-usage run should record Runs=1: %+v", m)
	}
	if m := st.Models["model-retry"]; m.Runs != 1 || m.Usage.TotalTokens != 340 {
		t.Errorf("RecordModelUsageForSession mismatch: %+v", m)
	}
	if _, ok := st.Models["model-retry-zero"]; ok {
		t.Errorf("RecordModelUsageForSession zero usage polluted Models: %+v", st.Models["model-retry-zero"])
	}
}

func TestBindScopeFastPathSkipsRewrite(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repoA := t.TempDir()
	repoB := t.TempDir()
	aliasParent := t.TempDir()
	repoAAlias := filepath.Join(aliasParent, "repo-a-link")
	if err := os.Symlink(repoA, repoAAlias); err != nil {
		t.Fatal(err)
	}

	scopeID := "scope-fast-path-1"
	conv1 := "conv-1111-2222-3333-444444444444"
	conv2 := "conv-2222-3333-4444-555555555555"

	if err := BindScope(scopeID, repoA, conv1); err != nil {
		t.Fatalf("initial BindScope failed: %v", err)
	}
	scopePath := ScopePath(scopeID)
	info1, err := os.Stat(scopePath)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := ResolveScope(scopeID)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(25 * time.Millisecond)

	// Identical binding (including canonicalized symlink alias) within 10m must skip rewrite.
	if err := BindScope(scopeID, repoAAlias, conv1); err != nil {
		t.Fatalf("fast-path BindScope failed: %v", err)
	}
	info2, err := os.Stat(scopePath)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := ResolveScope(scopeID)
	if err != nil {
		t.Fatal(err)
	}
	if !info2.ModTime().Equal(info1.ModTime()) {
		t.Errorf("expected scope file ModTime unchanged on fast path: %v -> %v", info1.ModTime(), info2.ModTime())
	}
	if !b2.UpdatedAt.Equal(b1.UpdatedAt) {
		t.Errorf("expected scope UpdatedAt unchanged on fast path: %v -> %v", b1.UpdatedAt, b2.UpdatedAt)
	}

	// Changing ConversationID must rewrite immediately.
	time.Sleep(15 * time.Millisecond)
	if err := BindScope(scopeID, repoA, conv2); err != nil {
		t.Fatalf("BindScope changed conversationID failed: %v", err)
	}
	b3, err := ResolveScope(scopeID)
	if err != nil {
		t.Fatal(err)
	}
	if b3.ConversationID != conv2 || !b3.UpdatedAt.After(b1.UpdatedAt) {
		t.Errorf("expected immediate rewrite on ConversationID change: %+v (prev UpdatedAt=%v)", b3, b1.UpdatedAt)
	}

	// Changing RepoRoot must rewrite immediately.
	time.Sleep(15 * time.Millisecond)
	if err := BindScope(scopeID, repoB, conv2); err != nil {
		t.Fatalf("BindScope changed repoRoot failed: %v", err)
	}
	b4, err := ResolveScope(scopeID)
	if err != nil {
		t.Fatal(err)
	}
	if b4.RepoRoot != CanonicalRepoRoot(repoB) || !b4.UpdatedAt.After(b3.UpdatedAt) {
		t.Errorf("expected immediate rewrite on RepoRoot change: %+v (prev UpdatedAt=%v)", b4, b3.UpdatedAt)
	}

	// Expired (>10m) identical binding must refresh UpdatedAt.
	expiredBinding := ScopeBinding{
		ScopeID:        scopeID,
		RepoRoot:       CanonicalRepoRoot(repoB),
		ConversationID: conv2,
		UpdatedAt:      time.Now().UTC().Add(-11 * time.Minute),
	}
	if err := writeJSONAtomic(scopePath, expiredBinding); err != nil {
		t.Fatal(err)
	}
	if err := BindScope(scopeID, repoB, conv2); err != nil {
		t.Fatalf("BindScope expired refresh failed: %v", err)
	}
	b5, err := ResolveScope(scopeID)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(b5.UpdatedAt) > time.Minute {
		t.Errorf("expected expired scope binding to refresh UpdatedAt, got %v", b5.UpdatedAt)
	}
}
