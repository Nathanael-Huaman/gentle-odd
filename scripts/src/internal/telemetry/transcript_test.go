package telemetry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func setupTranscriptEnv(t *testing.T) (repo string, brain string) {
	t.Helper()
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	brain = t.TempDir()
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brain)
	repo = t.TempDir()
	return repo, brain
}

func writeTranscriptLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func brainTranscriptPath(brain, convID string) string {
	return filepath.Join(brain, convID, ".system_generated", "logs", "transcript.jsonl")
}

func TestValidConversationIDAndExtractSubagentID(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_BRAIN_DIR", t.TempDir())

	valid := []string{
		"a6e8b517-251e-4a5e-ae36-48bae8661fd3",
		"conv_1234",
		"AbCdEfGh",
		"A" + strings.Repeat("0", 63),
	}
	for _, id := range valid {
		if !ValidConversationID(id) {
			t.Errorf("ValidConversationID(%q) = false, want true", id)
		}
	}

	invalid := []string{
		"",
		"short",
		"1234567",
		strings.Repeat("a", 65),
		"-leading-dash",
		"_leading_under",
		"../evil-id-1234",
		"a/b/cdefgh",
		`a\b\cdefgh`,
		"has space 1234",
		"has\nnewline12",
		"has\x00null12",
		"has.dot.1234",
	}
	for _, id := range invalid {
		if ValidConversationID(id) {
			t.Errorf("ValidConversationID(%q) = true, want false", id)
		}
	}

	uuid := "8dfd7320-3df9-4e64-9ac5-1122f8a32c74"
	cases := []struct {
		name string
		text string
		want string
	}{
		{
			name: "json camelCase",
			text: fmt.Sprintf(`{"status":"created","conversationId":"%s"}`, uuid),
			want: uuid,
		},
		{
			name: "json snake_case",
			text: fmt.Sprintf(`{"conversation_id": "%s"}`, uuid),
			want: uuid,
		},
		{
			name: "colon text",
			text: fmt.Sprintf("Created subagent\nconversationId: %s\n", uuid),
			want: uuid,
		},
		{
			name: "brain path",
			text: fmt.Sprintf("Transcript at /Users/x/.gemini/antigravity-cli/brain/%s/.system_generated/logs/transcript.jsonl", uuid),
			want: uuid,
		},
		{
			name: "conversation uri",
			text: fmt.Sprintf("Inspect [subagent](conversation://%s)", uuid),
			want: uuid,
		},
		{
			name: "no match",
			text: "plain text without any id",
			want: "",
		},
	}
	for _, tc := range cases {
		if got := ExtractSubagentConversationID(tc.text); got != tc.want {
			t.Errorf("%s: ExtractSubagentConversationID = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSyncSessionTranscriptsEmptyStateNoWrites(t *testing.T) {
	repo, _ := setupTranscriptEnv(t)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts on empty state failed: %v", err)
	}
	if _, err := os.Stat(RepoStatePath(repo)); !os.IsNotExist(err) {
		t.Fatalf("expected zero disk writes for empty state, got stat err=%v", err)
	}
}

func TestSyncSessionTranscriptsParentThreeTurnsAndIdempotentFastPath(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "a6e8b517-251e-4a5e-ae36-48bae8661fd3"
	tPath := brainTranscriptPath(brain, convID)

	writeTranscriptLines(t, tPath,
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"hello"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":1000,"cache_read_tokens":0,"output_tokens":200,"thinking_tokens":50}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","content":"tool output"}`,
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":500,"cache_read_tokens":1500,"output_tokens":150}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":500,"cache_read_tokens":2500,"output_tokens":150,"total_tokens":3200}`,
	)

	if err := RecordSessionTranscript(repo, convID, tPath); err != nil {
		t.Fatalf("RecordSessionTranscript failed: %v", err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "gemini-4-neon-high" {
		t.Errorf("ActiveModel = %q, want gemini-4-neon-high", st.Session.ActiveModel)
	}
	if st.Session.TranscriptPath != tPath {
		t.Errorf("TranscriptPath = %q, want %q", st.Session.TranscriptPath, tPath)
	}
	m, ok := st.Models["gemini-4-neon-high"]
	if !ok {
		t.Fatalf("missing Models[gemini-4-neon-high]")
	}
	if m.Runs != 1 {
		t.Errorf("Runs = %d, want 1", m.Runs)
	}
	// Input: 1000+500+500=2000; Output: 200+150+150=500; CacheRead: 0+1500+2500=4000; Thinking: 50; Total: 1200+650+3200=5050
	if m.Usage.InputTokens != 2000 || m.Usage.OutputTokens != 500 || m.Usage.CacheReadTokens != 4000 || m.Usage.ThinkingTokens != 50 || m.Usage.TotalTokens != 5050 {
		t.Errorf("unexpected usage: %+v", m.Usage)
	}
	pct, hasPct := CacheHitPct(m.Usage)
	// 4000 / (2000 + 4000) * 100 = 66.666...
	if !hasPct || pct < 66.6 || pct > 66.7 {
		t.Errorf("CacheHitPct = (%v, %v), want ~66.67", pct, hasPct)
	}
	cur, ok := st.TranscriptCursors[convID]
	if !ok || cur.LastStepIndex != 4 || cur.IsSubagent {
		t.Errorf("unexpected cursor: %+v (ok=%v)", cur, ok)
	}

	// Idempotent fast path: stat unchanged => zero disk writes & unchanged counts.
	infoBefore, err := os.Stat(RepoStatePath(repo))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("second SyncSessionTranscripts failed: %v", err)
	}
	infoAfter, err := os.Stat(RepoStatePath(repo))
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Errorf("expected zero writes on unchanged transcript, modtime changed %v -> %v", infoBefore.ModTime(), infoAfter.ModTime())
	}
	st2, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Models["gemini-4-neon-high"].Usage != m.Usage || st2.Models["gemini-4-neon-high"].Runs != 1 {
		t.Errorf("second sync altered counts: %+v", st2.Models["gemini-4-neon-high"])
	}
}

func TestSyncSessionTranscriptsIncrementalPartialOversizedAndTruncated(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "11111111-2222-3333-4444-555555555555"
	tPath := brainTranscriptPath(brain, convID)
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}

	line1 := `{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":300}` + "\n"
	partialLine2 := `{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":50,`
	if err := os.WriteFile(tPath, []byte(line1+partialLine2), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RecordSessionTranscript(repo, convID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Models["gemini-4-neon-high"].Usage.InputTokens; got != 100 {
		t.Fatalf("after partial write InputTokens = %d, want 100", got)
	}
	if got := st.TranscriptCursors[convID].ByteOffset; got != int64(len(line1)) {
		t.Fatalf("ByteOffset = %d, want %d (stop before partial line)", got, len(line1))
	}

	// Finish writing line 2 + an oversized >4MiB line + line 3.
	restLine2 := `"output_tokens":10,"cache_read_tokens":150}` + "\n"
	oversized := `{"step_index":2,"type":"GENERIC","content":"` + strings.Repeat("x", 4*1024*1024+128) + `"}` + "\n"
	line3 := `{"step_index":3,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":25,"output_tokens":5,"cache_read_tokens":75}` + "\n"
	f, err := os.OpenFile(tPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(restLine2 + oversized + line3); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts with completed + oversized line failed: %v", err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	m := st.Models["gemini-4-neon-high"]
	if m.Runs != 1 {
		t.Errorf("Runs = %d, want 1 (zero double-count)", m.Runs)
	}
	if m.Usage.InputTokens != 175 || m.Usage.OutputTokens != 35 || m.Usage.CacheReadTokens != 525 {
		t.Errorf("unexpected incremental totals: %+v", m.Usage)
	}

	// Truncate/rotate file to smaller size: must reset ByteOffset and LastStepIndex without inflating Runs.
	rotated := `{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":5,"cache_read_tokens":0}` + "\n"
	if err := os.WriteFile(tPath, []byte(rotated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts after truncation failed: %v", err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	m = st.Models["gemini-4-neon-high"]
	if m.Runs != 1 {
		t.Errorf("Runs after rotation = %d, want 1 (preserved CountedModels)", m.Runs)
	}
	if m.Usage.InputTokens != 185 || st.TranscriptCursors[convID].LastStepIndex != 0 {
		t.Errorf("unexpected post-rotation state: usage=%+v cursor=%+v", m.Usage, st.TranscriptCursors[convID])
	}
}

func TestSyncSessionTranscriptsNativeSubagent(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	subID := "8dfd7320-3df9-4e64-9ac5-1122f8a32c74"

	if err := StartAgent(repo, AgentEntry{
		ID:     "native-1",
		Role:   "gentle-ai-explore",
		Model:  "inherit",
		Effort: "native",
		Status: "running",
	}); err != nil {
		t.Fatal(err)
	}
	if err := AttachNativeAgentConversation(repo, "gentle-ai-explore", subID); err != nil {
		t.Fatalf("AttachNativeAgentConversation failed: %v", err)
	}

	writeTranscriptLines(t, brainTranscriptPath(brain, subID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":400,"output_tokens":100,"cache_read_tokens":1200}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":200,"output_tokens":50,"cache_read_tokens":800}`,
	)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %+v", st.Agents)
	}
	ag := st.Agents[0]
	if ag.ConversationID != subID {
		t.Errorf("Agent.ConversationID = %q, want %q", ag.ConversationID, subID)
	}
	if ag.Model != "gemini-4-carbon-low" {
		t.Errorf("Agent.Model = %q, want gemini-4-carbon-low", ag.Model)
	}
	if ag.Usage.InputTokens != 600 || ag.Usage.OutputTokens != 150 || ag.Usage.CacheReadTokens != 2000 || ag.Usage.TotalTokens != 750 {
		t.Errorf("Agent.Usage = %+v, unexpected", ag.Usage)
	}
	m := st.Models["gemini-4-carbon-low"]
	if m.Runs != 1 || m.Usage != ag.Usage {
		t.Errorf("Models[subModel] = %+v, want Runs=1 Usage=%+v", m, ag.Usage)
	}
}

func TestSyncSessionTranscriptsAutoDiscoverSubagentIgnoresRunner(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "a6e8b517-251e-4a5e-ae36-48bae8661fd3"
	subID := "8dfd7320-3df9-4e64-9ac5-1122f8a32c74"
	runnerID := "99999999-aaaa-bbbb-cccc-dddddddddddd"

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":300,"output_tokens":60,"cache_read_tokens":900}`,
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","content":"Created the following subagent: conversationId: %s"}`, subID),
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","status":"DONE","exit_code":0,"content":"Created At: 2026-12-14T12:00:00Z\nCommand exited with code 0.\n\nCommand output:\n{\"conversation_id\":\"%s\",\"response\":\"ok\",\"usage\":{\"input_tokens\":5000,\"output_tokens\":1000}}"}`, runnerID),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-flash","input_tokens":120,"output_tokens":30,"cache_read_tokens":480}`,
	)
	// Even if a runner transcript exists on disk in BrainDir, it MUST NOT be auto-discovered from run_command output.
	writeTranscriptLines(t, brainTranscriptPath(brain, runnerID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"claude-sonnet-5-5-high","input_tokens":9999,"output_tokens":1111,"cache_read_tokens":0}`,
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Models["gemini-4-neon-high"]; !ok {
		t.Error("expected parent model usage")
	}
	if _, ok := st.Models["gemini-4-flash"]; !ok {
		t.Error("expected auto-discovered native subagent model usage")
	}
	if _, ok := st.Models["claude-sonnet-5-5-high"]; ok {
		t.Error("runner conversation from run_command MUST NOT be discovered or counted")
	}
	if _, ok := st.TranscriptCursors[runnerID]; ok {
		t.Error("runner conversation MUST NOT have a transcript cursor")
	}
	if cur, ok := st.TranscriptCursors[subID]; !ok || !cur.IsSubagent {
		t.Errorf("expected subagent cursor for %s, got %+v (ok=%v)", subID, cur, ok)
	}
}

func TestSyncSessionTranscriptsPathAndSymlinkSafety(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.jsonl")
	writeTranscriptLines(t, outsideFile,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"evil-model","input_tokens":999,"output_tokens":999}`,
	)

	// Invalid conversation IDs rejected.
	for _, bad := range []string{"../evil", "a/b", "", "bad.id.1"} {
		if err := AttachNativeAgentConversation(repo, "explore", bad); err == nil {
			t.Errorf("AttachNativeAgentConversation(%q) expected error, got nil", bad)
		}
		if _, err := transcriptPathFor(bad, ""); err == nil {
			t.Errorf("transcriptPathFor(%q, \"\") expected error, got nil", bad)
		}
	}
	if err := RecordSessionTranscript(repo, "../evil", ""); err == nil {
		t.Error("RecordSessionTranscript expected error for invalid conversationID")
	}
	if err := RecordSessionTranscript(repo, "valid-conv-0001", "/etc/passwd"); err == nil {
		t.Error("RecordSessionTranscript expected error for unsafe explicit path")
	}

	// Symlink escaping BrainDir() must be rejected.
	symID := "22222222-3333-4444-5555-666666666666"
	symTarget := brainTranscriptPath(brain, symID)
	if err := os.MkdirAll(filepath.Dir(symTarget), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, symTarget); err != nil {
		t.Fatal(err)
	}
	if _, err := transcriptPathFor(symID, ""); err == nil {
		t.Fatal("expected transcriptPathFor to reject symlink escaping BrainDir")
	}

	if err := RecordSessionTranscript(repo, symID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts should safely skip symlinked transcript, got err=%v", err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Models) != 0 {
		t.Errorf("symlink escaping BrainDir must not be read into Models, got %+v", st.Models)
	}

	// Verify serialized JSON omits empty optional fields cleanly for backward compatibility.
	raw, err := json.Marshal(SessionInfo{State: "idle", ContextPct: -1})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "transcript_path") {
		t.Errorf("expected transcript_path omitempty, got %s", string(raw))
	}
}

func TestSyncSessionTranscriptsConcurrentRace(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	subID := "ffffffff-1111-2222-3333-444444444444"

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":50,"cache_read_tokens":200}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":50,"cache_read_tokens":200}`,
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low","input_tokens":300,"output_tokens":40,"cache_read_tokens":600}`,
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := StartAgent(repo, AgentEntry{
		ID:     "native-race-1",
		Role:   "research",
		Model:  "inherit",
		Effort: "native",
		Status: "running",
	}); err != nil {
		t.Fatal(err)
	}
	if err := AttachNativeAgentConversation(repo, "research", subID); err != nil {
		t.Fatal(err)
	}

	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			if err := SyncSessionTranscripts(repo); err != nil {
				t.Errorf("concurrent SyncSessionTranscripts: %v", err)
			}
		}()
	}
	wg.Wait()

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	pModel := st.Models["gemini-4-neon-high"]
	if pModel.Runs != 1 || pModel.Usage.InputTokens != 200 || pModel.Usage.OutputTokens != 100 || pModel.Usage.CacheReadTokens != 400 {
		t.Errorf("concurrent parent totals mismatch: %+v", pModel)
	}
	sModel := st.Models["gemini-4-carbon-low"]
	if sModel.Runs != 1 || sModel.Usage.InputTokens != 300 || sModel.Usage.OutputTokens != 40 || sModel.Usage.CacheReadTokens != 600 {
		t.Errorf("concurrent subagent totals mismatch: %+v", sModel)
	}
	if len(st.Agents) != 1 || st.Agents[0].Usage.InputTokens != 300 || st.Agents[0].Model != "gemini-4-carbon-low" {
		t.Errorf("concurrent agent state mismatch: %+v", st.Agents)
	}
}

func TestSyncSessionTranscriptsModelSwitchMalformedLineAndPreservesActiveModel(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "bbbbbbbb-1111-2222-3333-444444444444"
	subID := "cccccccc-1111-2222-3333-444444444444"

	// Pre-populate ActiveModel via statusline; sync must not clobber it.
	if err := RecordStatusline(repo, "preset-active-model", 55); err != nil {
		t.Fatal(err)
	}
	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
		`{not-valid-json`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"claude-sonnet-5-5-high","input_tokens":80,"output_tokens":30,"cache_read_tokens":120}`,
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","content":"Created the following subagent: conversation://%s and self conversation://%s"}`, subID, parentID),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"gemini-4-flash","input_tokens":50,"output_tokens":10,"cache_read_tokens":100}`,
	)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "claude-sonnet-5-5-high" {
		t.Errorf("ActiveModel = %q, want claude-sonnet-5-5-high", st.Session.ActiveModel)
	}
	if st.Models["gemini-4-neon-high"].Runs != 1 || st.Models["claude-sonnet-5-5-high"].Runs != 1 || st.Models["gemini-4-flash"].Runs != 1 {
		t.Errorf("unexpected model runs on model switch + subagent: %+v", st.Models)
	}
	cur := st.TranscriptCursors[parentID]
	if cur.IsSubagent {
		t.Errorf("parent cursor must not be marked IsSubagent even if parent UUID appeared in content")
	}
	if len(cur.CountedModels) != 2 {
		t.Errorf("CountedModels = %v, want 2 models", cur.CountedModels)
	}
}

func TestSyncSessionTranscriptsUpsertsAndTracksNativeSubagentStatus(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "12345678-aaaa-bbbb-cccc-111111111111"
	subDoneID := "8dfd7320-3df9-4e64-9ac5-1122f8a32c74"
	subActiveID := "9abc1234-3df9-4e64-9ac5-223344556677"
	subFallbackID := "7def5678-3df9-4e64-9ac5-334455667788"
	runnerID := "deadbeef-3df9-4e64-9ac5-445566778899"

	base := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	ts := func(offsetSec int) string {
		return base.Add(time.Duration(offsetSec) * time.Second).Format(time.RFC3339)
	}

	// Parent transcript calls invoke_subagent WITHOUT any PreToolUse StartAgent entry.
	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":400,"output_tokens":80,"cache_read_tokens":1200,"created_at":"%s","tool_calls":[{"id":"tc-1","name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Role":"Codebase Explorer","Model":"inherit"}}]}`, ts(0)),
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","tool_call_id":"tc-1","created_at":"%s","content":"Created the following subagent: {\"conversationId\":\"%s\"}"}`, ts(1), subDoneID),
		fmt.Sprintf(`{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":200,"output_tokens":40,"cache_read_tokens":800,"created_at":"%s","tool_calls":[{"id":"tc-2","name":"invoke_subagent","arguments_json":"{\"TypeName\":\"gentle-ai-worker\",\"Model\":\"inherit\"}"}]}`, ts(60)),
		fmt.Sprintf(`{"step_index":3,"type":"GENERIC","status":"DONE","tool_call_id":"tc-2","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`, ts(61), subActiveID),
		// Runner command output MUST NEVER upsert or touch AgentEntry.
		fmt.Sprintf(`{"step_index":4,"type":"GENERIC","status":"DONE","created_at":"%s","content":"Command exited with code 0.\n\nCommand output:\n{\"conversation_id\":\"%s\",\"response\":\"ok\"}"}`, ts(120), runnerID),
	)

	// subDoneID executes a tool first (status=DONE with tool_calls -> still running), then terminal PLANNER_RESPONSE (no tool_calls).
	writeTranscriptLines(t, brainTranscriptPath(brain, subDoneID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":300,"output_tokens":60,"cache_read_tokens":900,"created_at":"%s","tool_calls":[{"name":"read_file"}]}`, ts(2)),
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","created_at":"%s","content":"file contents"}`, ts(5)),
		fmt.Sprintf(`{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":150,"output_tokens":40,"cache_read_tokens":1050,"created_at":"%s"}`, ts(10)),
	)

	// subActiveID only has a PLANNER_RESPONSE with pending tool_calls -> must remain "running".
	writeTranscriptLines(t, brainTranscriptPath(brain, subActiveID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":250,"output_tokens":50,"cache_read_tokens":500,"created_at":"%s","tool_calls":[{"name":"grep_search"}]}`, ts(65)),
	)

	// Runner transcript exists on disk, must stay ignored.
	writeTranscriptLines(t, brainTranscriptPath(brain, runnerID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"claude-sonnet-5-5-high","input_tokens":9000,"output_tokens":900,"created_at":"%s"}`, ts(125)),
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 2 {
		t.Fatalf("expected 2 upserted native agents (zero runner agents), got %d: %+v", len(st.Agents), st.Agents)
	}

	byConv := map[string]AgentEntry{}
	for _, ag := range st.Agents {
		byConv[ag.ConversationID] = ag
	}

	doneAg, ok := byConv[subDoneID]
	if !ok {
		t.Fatalf("missing upserted agent for %s", subDoneID)
	}
	if doneAg.ID != "native-"+subDoneID[:8] {
		t.Errorf("doneAg.ID = %q, want %q", doneAg.ID, "native-"+subDoneID[:8])
	}
	if doneAg.Role != "gentle-ai-explore" || doneAg.Effort != "native" {
		t.Errorf("doneAg Role/Effort = %q/%q, want gentle-ai-explore/native", doneAg.Role, doneAg.Effort)
	}
	if doneAg.Model != "gemini-4-carbon-low" {
		t.Errorf("doneAg.Model = %q, want gemini-4-carbon-low", doneAg.Model)
	}
	if doneAg.Status != "done" || doneAg.EndedAt == nil || doneAg.ExitCode == nil || *doneAg.ExitCode != 0 {
		t.Errorf("expected doneAg status=done with EndedAt and ExitCode=0, got status=%q ended=%v exit=%v", doneAg.Status, doneAg.EndedAt, doneAg.ExitCode)
	}
	if doneAg.Usage.InputTokens != 450 || doneAg.Usage.OutputTokens != 100 || doneAg.Usage.CacheReadTokens != 1950 {
		t.Errorf("doneAg.Usage = %+v, unexpected", doneAg.Usage)
	}

	activeAg, ok := byConv[subActiveID]
	if !ok {
		t.Fatalf("missing upserted agent for %s", subActiveID)
	}
	if activeAg.Role != "gentle-ai-worker" || activeAg.Model != "gemini-4-flash" {
		t.Errorf("activeAg Role/Model = %q/%q, want gentle-ai-worker/gemini-4-flash", activeAg.Role, activeAg.Model)
	}
	if activeAg.Status != "running" || activeAg.EndedAt != nil {
		t.Errorf("subagent with pending tool_calls must stay running with nil EndedAt, got status=%q ended=%v", activeAg.Status, activeAg.EndedAt)
	}

	// Now append a terminal PLANNER_RESPONSE (with 0 tokens) to subActiveID -> must transition to "done".
	f, err := os.OpenFile(brainTranscriptPath(brain, subActiveID), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","created_at":"%s"}`+"\n", ts(80))); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	// Also append a subagent result line WITHOUT preceding tool_calls in the new read window -> fallback role "subagent".
	pf, err := os.OpenFile(brainTranscriptPath(brain, parentID), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pf.WriteString(fmt.Sprintf(`{"step_index":5,"type":"GENERIC","status":"DONE","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`+"\n", ts(180), subFallbackID)); err != nil {
		pf.Close()
		t.Fatal(err)
	}
	pf.Close()

	writeTranscriptLines(t, brainTranscriptPath(brain, subFallbackID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-hydrogen-high","input_tokens":50,"output_tokens":10,"cache_read_tokens":100,"created_at":"%s"}`, ts(185)),
	)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("second SyncSessionTranscripts failed: %v", err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 3 {
		t.Fatalf("expected 3 native agents, got %d: %+v", len(st.Agents), st.Agents)
	}
	byConv = map[string]AgentEntry{}
	for _, ag := range st.Agents {
		byConv[ag.ConversationID] = ag
	}
	if ag := byConv[subActiveID]; ag.Status != "done" || ag.EndedAt == nil || ag.ExitCode == nil || *ag.ExitCode != 0 {
		t.Errorf("expected subActiveID to transition to done, got %+v", ag)
	}
	if ag := byConv[subFallbackID]; ag.Role != "subagent" || ag.Model != "gemini-4-hydrogen-high" || ag.Status != "done" {
		t.Errorf("expected fallback role 'subagent' with resolved model and done status, got %+v", ag)
	}
	if _, ok := st.Models["claude-sonnet-5-5-high"]; ok {
		t.Error("runner model must never be recorded")
	}
}

func TestSyncSessionTranscriptsDeduplicatesPreToolUseNativeAgent(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "22222222-aaaa-bbbb-cccc-111111111111"
	subID := "33333333-aaaa-bbbb-cccc-222222222222"
	nowTS := time.Now().UTC().Add(-1 * time.Minute).Truncate(time.Second).Format(time.RFC3339)

	// PreToolUse already created an unattached native AgentEntry without ConversationID.
	if err := StartAgent(repo, AgentEntry{
		ID:     "pretool-native-1",
		Role:   "gentle-ai-explore",
		Model:  "inherit",
		Effort: "native",
		Status: "running",
	}); err != nil {
		t.Fatal(err)
	}

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":300,"tool_calls":[{"name":"invoke_subagent","arguments":{"TypeName":"gentle-ai-explore"}}]}`,
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","content":"Created the following subagent: conversationId: %s"}`, subID),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":200,"output_tokens":40,"cache_read_tokens":600,"created_at":"%s"}`, nowTS),
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 {
		t.Fatalf("expected deduplication into 1 agent (no duplicate upsert), got %d: %+v", len(st.Agents), st.Agents)
	}
	ag := st.Agents[0]
	if ag.ID != "pretool-native-1" {
		t.Errorf("expected existing PreToolUse entry ID preserved, got %q", ag.ID)
	}
	if ag.ConversationID != subID {
		t.Errorf("ConversationID = %q, want %q", ag.ConversationID, subID)
	}
	if ag.Model != "gemini-4-carbon-low" || ag.Status != "done" || ag.EndedAt == nil {
		t.Errorf("expected resolved model and done status, got %+v", ag)
	}
	if ag.Usage.InputTokens != 200 || ag.Usage.OutputTokens != 40 || ag.Usage.CacheReadTokens != 600 {
		t.Errorf("unexpected agent usage: %+v", ag.Usage)
	}
}

func TestSyncSessionTranscriptsConversationSwitchClearsStaleTranscriptPath(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convA := "aaaaaaaa-1111-2222-3333-444444444444"
	convB := "bbbbbbbb-1111-2222-3333-444444444444"
	convC := "cccccccc-1111-2222-3333-444444444444"

	pathA := brainTranscriptPath(brain, convA)
	pathB := brainTranscriptPath(brain, convB)
	pathC := brainTranscriptPath(brain, convC)

	writeTranscriptLines(t, pathA,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"model-a","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
	)
	writeTranscriptLines(t, pathB,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"model-b","input_tokens":300,"output_tokens":40,"cache_read_tokens":600}`,
	)
	writeTranscriptLines(t, pathC,
		`{"step_index":0,"type":"PLANNER_RESPONSE","model":"model-c","input_tokens":500,"output_tokens":60,"cache_read_tokens":1000}`,
	)

	// Start in conversation A with explicit TranscriptPath A.
	if err := RecordSessionTranscript(repo, convA, pathA); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}

	// Switch to conversation B via RecordSessionTranscript with empty transcriptPath.
	if err := RecordSessionTranscript(repo, convB, ""); err != nil {
		t.Fatal(err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ConversationID != convB {
		t.Fatalf("ConversationID = %q, want %q", st.Session.ConversationID, convB)
	}
	if st.Session.TranscriptPath != "" {
		t.Fatalf("expected stale TranscriptPath cleared on RecordSessionTranscript switch, got %q", st.Session.TranscriptPath)
	}

	// Append a new step to convA's transcript; syncing convB must NOT read pathA or double-count model-a.
	fA, err := os.OpenFile(pathA, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fA.WriteString(`{"step_index":1,"type":"PLANNER_RESPONSE","model":"model-a","input_tokens":999,"output_tokens":999}` + "\n"); err != nil {
		fA.Close()
		t.Fatal(err)
	}
	fA.Close()

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if mA := st.Models["model-a"]; mA.Runs != 1 || mA.Usage.InputTokens != 100 {
		t.Errorf("model-a must not be re-read or double-counted after switch to convB: %+v", mA)
	}
	if mB := st.Models["model-b"]; mB.Runs != 1 || mB.Usage.InputTokens != 300 || mB.Usage.OutputTokens != 40 || mB.Usage.CacheReadTokens != 600 {
		t.Errorf("expected convB model-b usage recorded, got %+v", mB)
	}

	// Set explicit pathB for convB, then switch to convC via UpdateSession without modifying TranscriptPath.
	if err := RecordSessionTranscript(repo, convB, pathB); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSession(repo, func(s *SessionInfo) {
		s.ConversationID = convC
	}); err != nil {
		t.Fatal(err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ConversationID != convC {
		t.Fatalf("ConversationID = %q, want %q", st.Session.ConversationID, convC)
	}
	if st.Session.TranscriptPath != "" {
		t.Fatalf("expected stale TranscriptPath cleared on UpdateSession switch, got %q", st.Session.TranscriptPath)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if mB := st.Models["model-b"]; mB.Runs != 1 || mB.Usage.InputTokens != 300 {
		t.Errorf("model-b must not be double-counted after switch to convC: %+v", mB)
	}
	if mC := st.Models["model-c"]; mC.Runs != 1 || mC.Usage.InputTokens != 500 {
		t.Errorf("expected convC model-c usage recorded, got %+v", mC)
	}

	// Defense-in-depth: collectSyncCandidates ignores a mismatched /brain/<other-uuid>/ explicit path.
	mismatchedBrainPath := "/Users/x/.gemini/antigravity-cli/brain/" + convA + "/.system_generated/logs/transcript.jsonl"
	cands, parentID := collectSyncCandidates(&RepoLiveState{
		Session: SessionInfo{
			ConversationID: convC,
			TranscriptPath: mismatchedBrainPath,
		},
	})
	if parentID != convC || len(cands) != 1 || cands[0].explicitPath != "" {
		t.Errorf("expected mismatched /brain/<other-uuid>/ explicitPath ignored, got parentID=%q cands=%+v", parentID, cands)
	}

	// Defense-in-depth end-to-end: even if state on disk had stale TranscriptPath=pathA with ConversationID=convC,
	// SyncSessionTranscripts derives pathC instead of reading pathA.
	if err := UpdateSession(repo, func(s *SessionInfo) {
		s.TranscriptPath = pathA
	}); err != nil {
		t.Fatal(err)
	}
	fC, err := os.OpenFile(pathC, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fC.WriteString(`{"step_index":1,"type":"PLANNER_RESPONSE","model":"model-c","input_tokens":50,"output_tokens":10,"cache_read_tokens":100}` + "\n"); err != nil {
		fC.Close()
		t.Fatal(err)
	}
	fC.Close()

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if mA := st.Models["model-a"]; mA.Runs != 1 || mA.Usage.InputTokens != 100 {
		t.Errorf("stale pathA must not be read when ConversationID=convC, got model-a=%+v", mA)
	}
	if mC := st.Models["model-c"]; mC.Runs != 1 || mC.Usage.InputTokens != 550 {
		t.Errorf("expected convC step 1 read via derived path, got model-c=%+v", mC)
	}
}

func TestSyncSessionTranscriptsIgnoresReadFileSubagentMentions(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "dddddddd-1111-2222-3333-444444444444"
	unrelatedID1 := "eeeeeeee-1111-2222-3333-444444444444"
	unrelatedID2 := "ffffffff-1111-2222-3333-444444444444"
	realSubID := "11111111-aaaa-bbbb-cccc-444444444444"

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","content":"Showing lines 1-10 of transcript.jsonl\ninvoke_subagent docs: conversation://%s"}`, unrelatedID1),
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","status":"DONE","content":"Showing lines 1-5 of notes.md\nMentioned subagent invoke_subagent at brain/%s/.system_generated/logs/transcript.jsonl"}`, unrelatedID2),
		fmt.Sprintf(`{"step_index":3,"type":"GENERIC","status":"DONE","content":"Created the following subagent: conversationId: %s"}`, realSubID),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, unrelatedID1),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"phantom-model-1","input_tokens":5000,"output_tokens":500}`,
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, unrelatedID2),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"phantom-model-2","input_tokens":6000,"output_tokens":600}`,
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, realSubID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":80,"output_tokens":15,"cache_read_tokens":160}`,
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Models["phantom-model-1"]; ok {
		t.Error("read_file output with invoke_subagent + conversation:// MUST NOT credit phantom-model-1")
	}
	if _, ok := st.Models["phantom-model-2"]; ok {
		t.Error("read_file output with invoke_subagent + brain/.../transcript.jsonl MUST NOT credit phantom-model-2")
	}
	if _, ok := st.TranscriptCursors[unrelatedID1]; ok {
		t.Error("unrelatedID1 MUST NOT have a transcript cursor")
	}
	if _, ok := st.TranscriptCursors[unrelatedID2]; ok {
		t.Error("unrelatedID2 MUST NOT have a transcript cursor")
	}
	if len(st.Agents) != 1 || st.Agents[0].ConversationID != realSubID {
		t.Errorf("expected only realSubID (%s) in Agents, got %+v", realSubID, st.Agents)
	}
	if m := st.Models["gemini-4-flash"]; m.Runs != 1 || m.Usage.InputTokens != 80 {
		t.Errorf("expected real subagent model usage, got %+v", m)
	}
	if m := st.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 100 {
		t.Errorf("expected parent model usage, got %+v", m)
	}
}

func TestSyncSessionTranscriptsIgnoresCheckpointAndReadFileHeaders(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "aaaa1111-1111-2222-3333-444444444444"
	checkpointNewID := "bbbb1111-1111-2222-3333-444444444444"
	checkpointPrunedID := "cccc1111-1111-2222-3333-444444444444"
	readFileHeaderID := "dddd1111-1111-2222-3333-444444444444"
	runCmdID := "dddd2222-1111-2222-3333-444444444444"
	sysMsgID := "dddd3333-1111-2222-3333-444444444444"

	prunedPath := brainTranscriptPath(brain, checkpointPrunedID)
	writeTranscriptLines(t, prunedPath,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":50,"output_tokens":10,"cache_read_tokens":100}`,
	)
	prunedInfo, err := os.Stat(prunedPath)
	if err != nil {
		t.Fatal(err)
	}
	resolvedPrunedPath, err := filepath.EvalSymlinks(prunedPath)
	if err != nil {
		t.Fatal(err)
	}

	// Seed an already-synced pruned historical subagent cursor (present in TranscriptCursors, absent from Agents).
	if err := updateRepoState(repo, func(st *RepoLiveState, now time.Time) {
		st.TranscriptCursors[checkpointPrunedID] = TranscriptCursor{
			Path:          resolvedPrunedPath,
			ByteOffset:    prunedInfo.Size(),
			LastStepIndex: 0,
			IsSubagent:    true,
			LastModel:     "gemini-4-flash",
			CountedModels: []string{"gemini-4-flash"},
			UpdatedAt:     now,
		}
		st.Models["gemini-4-flash"] = ModelUsageEntry{
			Model: "gemini-4-flash",
			Runs:  1,
			Usage: TokenUsage{InputTokens: 50, OutputTokens: 10, CacheReadTokens: 100, TotalTokens: 60},
		}
	}); err != nil {
		t.Fatal(err)
	}

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
		fmt.Sprintf(`{"step_index":1,"type":"CHECKPOINT","status":"DONE","content":"Compaction summary:\nCreated the following subagent: {\"conversationId\":\"%s\"}\nPrevious subagent: conversationId: %s"}`, checkpointNewID, checkpointPrunedID),
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","status":"DONE","content":"Created At: 2026-12-15T05:00:00Z\nCompleted At: 2026-12-15T05:00:01Z\n\nShowing lines 1-20 of transcript.jsonl\nCreated the following subagent: conversationId: %s"}`, readFileHeaderID),
		fmt.Sprintf(`{"step_index":3,"type":"GENERIC","status":"DONE","content":"Created At: 2026-12-15T05:00:02Z\nCommand exited with code 0.\n\nCommand output:\nCreated the following subagent: conversationId: %s"}`, runCmdID),
		fmt.Sprintf(`{"step_index":4,"type":"SYSTEM_MESSAGE","status":"DONE","content":"Created the following subagent: conversationId: %s"}`, sysMsgID),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, checkpointNewID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"checkpoint-phantom-model","input_tokens":5000,"output_tokens":500}`,
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, readFileHeaderID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"readfile-phantom-model","input_tokens":6000,"output_tokens":600}`,
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, runCmdID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"runcmd-phantom-model","input_tokens":7000,"output_tokens":700}`,
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, sysMsgID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"sysmsg-phantom-model","input_tokens":8000,"output_tokens":800}`,
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 0 {
		t.Fatalf("expected 0 agents from CHECKPOINT and read_file lines, got %d: %+v", len(st.Agents), st.Agents)
	}
	if _, ok := st.Models["checkpoint-phantom-model"]; ok {
		t.Error("CHECKPOINT content MUST NOT discover subagent or credit checkpoint-phantom-model")
	}
	if _, ok := st.Models["readfile-phantom-model"]; ok {
		t.Error("read_file output with Created At/Completed At/Showing lines MUST NOT discover subagent or credit readfile-phantom-model")
	}
	if _, ok := st.Models["runcmd-phantom-model"]; ok {
		t.Error("run_command output containing Created the following subagent MUST NOT discover subagent or credit runcmd-phantom-model")
	}
	if _, ok := st.Models["sysmsg-phantom-model"]; ok {
		t.Error("SYSTEM_MESSAGE containing Created the following subagent MUST NOT discover subagent or credit sysmsg-phantom-model")
	}
	if _, ok := st.TranscriptCursors[checkpointNewID]; ok {
		t.Error("checkpointNewID MUST NOT have a transcript cursor")
	}
	if _, ok := st.TranscriptCursors[readFileHeaderID]; ok {
		t.Error("readFileHeaderID MUST NOT have a transcript cursor")
	}
	if _, ok := st.TranscriptCursors[runCmdID]; ok {
		t.Error("runCmdID MUST NOT have a transcript cursor")
	}
	if _, ok := st.TranscriptCursors[sysMsgID]; ok {
		t.Error("sysMsgID MUST NOT have a transcript cursor")
	}
	cur := st.TranscriptCursors[checkpointPrunedID]
	if cur.ByteOffset != prunedInfo.Size() || cur.LastStepIndex != 0 || cur.LastModel != "gemini-4-flash" {
		t.Errorf("existing pruned cursor altered: %+v", cur)
	}
	if m := st.Models["gemini-4-flash"]; m.Runs != 1 || m.Usage.InputTokens != 50 {
		t.Errorf("existing model usage altered: %+v", m)
	}
	if m := st.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 100 {
		t.Errorf("expected parent model usage, got %+v", m)
	}
}

func TestSyncSessionTranscriptsDoesNotResurrectPrunedSubagentCursor(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "eeee1111-1111-2222-3333-444444444444"
	prunedSubID := "ffff1111-1111-2222-3333-444444444444"

	subPath := brainTranscriptPath(brain, prunedSubID)
	writeTranscriptLines(t, subPath,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":200,"output_tokens":40,"cache_read_tokens":400}`,
	)
	subInfo, err := os.Stat(subPath)
	if err != nil {
		t.Fatal(err)
	}
	resolvedSubPath, err := filepath.EvalSymlinks(subPath)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a historical subagent whose transcript was already fully synced (ByteOffset > 0)
	// and whose AgentEntry was pruned from st.Agents.
	if err := updateRepoState(repo, func(st *RepoLiveState, now time.Time) {
		st.TranscriptCursors[prunedSubID] = TranscriptCursor{
			Path:          resolvedSubPath,
			ByteOffset:    subInfo.Size(),
			LastStepIndex: 0,
			IsSubagent:    true,
			LastModel:     "gemini-4-carbon-low",
			CountedModels: []string{"gemini-4-carbon-low"},
			UpdatedAt:     now,
		}
	}); err != nil {
		t.Fatal(err)
	}

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","content":"Created the following subagent: conversationId: %s"}`, prunedSubID),
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 0 {
		t.Fatalf("expected pruned historical subagent NOT to be resurrected, got %d agents: %+v", len(st.Agents), st.Agents)
	}
	cur := st.TranscriptCursors[prunedSubID]
	if cur.ByteOffset != subInfo.Size() || cur.LastStepIndex != 0 || cur.LastModel != "gemini-4-carbon-low" {
		t.Errorf("pruned cursor unexpectedly changed: %+v", cur)
	}
}

func TestSyncSessionTranscriptsInvokeSubagentWithAndWithoutHeaders(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "11112222-1111-2222-3333-444444444444"
	subHeadersID := "22223333-1111-2222-3333-444444444444"
	subPlainID := "33334444-1111-2222-3333-444444444444"
	subToolResultID := "44445555-1111-2222-3333-444444444444"

	nowTS := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"created_at":"%s","tool_calls":[{"id":"tc-h","name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Model":"inherit"}}]}`, nowTS),
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","tool_call_id":"tc-h","created_at":"%s","content":"Created At: 2026-12-15T04:00:00Z\nCompleted At: 2026-12-15T04:00:30Z\n\nCreated the following subagent:\n{\"conversationId\":\"%s\"}"}`, nowTS, subHeadersID),
		fmt.Sprintf(`{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"created_at":"%s","tool_calls":[{"id":"tc-p","name":"invoke_subagent","args":{"TypeName":"gentle-ai-worker","Model":"inherit"}}]}`, nowTS),
		fmt.Sprintf(`{"step_index":3,"type":"GENERIC","status":"DONE","tool_call_id":"tc-p","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`, nowTS, subPlainID),
		fmt.Sprintf(`{"step_index":4,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"created_at":"%s","tool_calls":[{"id":"tc-tr","name":"invoke_subagent","args":{"TypeName":"research","Model":"inherit"}}]}`, nowTS),
		fmt.Sprintf(`{"step_index":5,"type":"TOOL_RESULT","status":"DONE","tool_call_id":"tc-tr","created_at":"%s","content":"Created At: 2026-12-15T04:01:00Z\nCreated the following subagent: conversationId: %s"}`, nowTS, subToolResultID),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subHeadersID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":120,"output_tokens":30,"cache_read_tokens":240,"created_at":"%s"}`, nowTS),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subPlainID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":180,"output_tokens":45,"cache_read_tokens":360,"created_at":"%s"}`, nowTS),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, subToolResultID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-hydrogen-high","input_tokens":90,"output_tokens":15,"cache_read_tokens":180,"created_at":"%s"}`, nowTS),
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 3 {
		t.Fatalf("expected 3 discovered subagents, got %d: %+v", len(st.Agents), st.Agents)
	}
	byConv := map[string]AgentEntry{}
	for _, ag := range st.Agents {
		byConv[ag.ConversationID] = ag
	}
	if ag, ok := byConv[subHeadersID]; !ok || ag.Role != "gentle-ai-explore" || ag.Model != "gemini-4-flash" || ag.Status != "done" || ag.Usage.InputTokens != 120 {
		t.Errorf("subagent with headers mismatch: %+v (ok=%v)", ag, ok)
	}
	if ag, ok := byConv[subPlainID]; !ok || ag.Role != "gentle-ai-worker" || ag.Model != "gemini-4-carbon-low" || ag.Status != "done" || ag.Usage.InputTokens != 180 {
		t.Errorf("subagent without headers mismatch: %+v (ok=%v)", ag, ok)
	}
	if ag, ok := byConv[subToolResultID]; !ok || ag.Role != "research" || ag.Model != "gemini-4-hydrogen-high" || ag.Status != "done" || ag.Usage.InputTokens != 90 {
		t.Errorf("TOOL_RESULT subagent mismatch: %+v (ok=%v)", ag, ok)
	}
}

func TestSyncSessionTranscriptsRejectsReadFileSpoofWithoutHeaders(t *testing.T) {
	cases := []struct {
		name       string
		toolCallID string
	}{
		{name: "empty_id", toolCallID: ""},
		{name: "explicit_id", toolCallID: "tc-read"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, brain := setupTranscriptEnv(t)
			parentID := "55551111-1111-2222-3333-444444444444"
			spoofID := "66662222-1111-2222-3333-444444444444"

			toolCallJSON := `{"name":"read_file","args":{"Path":"notes.md"}}`
			resultToolCallField := ""
			if tc.toolCallID != "" {
				toolCallJSON = fmt.Sprintf(`{"id":%q,"name":"read_file","args":{"Path":"notes.md"}}`, tc.toolCallID)
				resultToolCallField = fmt.Sprintf(`"tool_call_id":%q,`, tc.toolCallID)
			}

			writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
				fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"tool_calls":[%s]}`, toolCallJSON),
				fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE",%s"content":"Created the following subagent: {\"conversationId\":\"%s\"}"}`, resultToolCallField, spoofID),
			)
			writeTranscriptLines(t, brainTranscriptPath(brain, spoofID),
				`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"spoof-phantom-model","input_tokens":5000,"output_tokens":500}`,
			)

			if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
				t.Fatal(err)
			}
			if err := SyncSessionTranscripts(repo); err != nil {
				t.Fatalf("SyncSessionTranscripts failed: %v", err)
			}

			st, err := LoadRepoState(repo)
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Agents) != 0 {
				t.Fatalf("expected 0 discovered agents from header-less read_file output, got %d: %+v", len(st.Agents), st.Agents)
			}
			if _, ok := st.Models["spoof-phantom-model"]; ok {
				t.Error("header-less read_file output MUST NOT credit spoof-phantom-model")
			}
			if _, ok := st.TranscriptCursors[spoofID]; ok {
				t.Error("spoofID MUST NOT have a transcript cursor")
			}
			if m := st.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 100 {
				t.Errorf("expected parent model usage preserved, got %+v", m)
			}
		})
	}
}

func TestSyncSessionTranscriptsParallelToolCallsRejectsSpoofWithoutStealing(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "77771111-1111-2222-3333-444444444444"
	spoofID := "88882222-1111-2222-3333-444444444444"
	realSubID := "99993333-1111-2222-3333-444444444444"
	nowTS := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)

	writeTranscriptLines(t, brainTranscriptPath(brain, parentID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":150,"output_tokens":30,"cache_read_tokens":300,"created_at":"%s","tool_calls":[{"id":"tc-sub","name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Model":"inherit"}},{"id":"tc-read","name":"read_file","args":{"Path":"transcript.jsonl"}}]}`, nowTS),
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","tool_call_id":"tc-read","created_at":"%s","content":"Created the following subagent: {\"conversationId\":\"%s\"}"}`, nowTS, spoofID),
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","status":"DONE","tool_call_id":"tc-sub","created_at":"%s","content":"Created the following subagent: {\"conversationId\":\"%s\"}"}`, nowTS, realSubID),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, spoofID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"spoof-phantom-model","input_tokens":9000,"output_tokens":900,"created_at":"%s"}`, nowTS),
	)
	writeTranscriptLines(t, brainTranscriptPath(brain, realSubID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":120,"output_tokens":25,"cache_read_tokens":240,"created_at":"%s"}`, nowTS),
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Models["spoof-phantom-model"]; ok {
		t.Error("read_file spoof result MUST NOT credit spoof-phantom-model")
	}
	if _, ok := st.TranscriptCursors[spoofID]; ok {
		t.Error("spoofID MUST NOT have a transcript cursor")
	}
	if len(st.Agents) != 1 {
		t.Fatalf("expected exactly 1 agent (realSubID), got %d: %+v", len(st.Agents), st.Agents)
	}
	ag := st.Agents[0]
	if ag.ConversationID != realSubID {
		t.Errorf("Agent.ConversationID = %q, want %q", ag.ConversationID, realSubID)
	}
	if ag.Role != "gentle-ai-explore" {
		t.Errorf("Agent.Role = %q, want gentle-ai-explore (must not be stolen by tc-read)", ag.Role)
	}
	if ag.Model != "gemini-4-flash" || ag.Status != "done" || ag.Usage.InputTokens != 120 {
		t.Errorf("unexpected real subagent state: %+v", ag)
	}
}

func TestPopPendingSubagentCallStrictNonEmptyID(t *testing.T) {
	pending := []PendingSubagentCall{
		{CallID: "tc-1", Role: "gentle-ai-explore", Model: "inherit"},
		{CallID: "tc-2", Role: "gentle-ai-worker", Model: "gemini-4-flash"},
	}

	if got, ok := popPendingSubagentCall(&pending, "tc-unmatched"); ok {
		t.Fatalf("expected ok=false for unmatched non-empty tool_call_id, got ok=true (%+v)", got)
	}
	if len(pending) != 2 {
		t.Fatalf("expected pending slice intact (len=2) after unmatched non-empty tool_call_id, got len=%d (%+v)", len(pending), pending)
	}

	// Matching non-empty ID (with whitespace) pops only that entry.
	got, ok := popPendingSubagentCall(&pending, " tc-2 ")
	if !ok || got.CallID != "tc-2" || got.Role != "gentle-ai-worker" {
		t.Fatalf("expected tc-2 popped, got (%+v, ok=%v)", got, ok)
	}
	if len(pending) != 1 || pending[0].CallID != "tc-1" {
		t.Fatalf("expected tc-1 remaining, got %+v", pending)
	}

	// Empty tool_call_id preserves FIFO fallback.
	got, ok = popPendingSubagentCall(&pending, "   ")
	if !ok || got.CallID != "tc-1" || got.Role != "gentle-ai-explore" {
		t.Fatalf("expected FIFO pop of tc-1 for empty tool_call_id, got (%+v, ok=%v)", got, ok)
	}
	if len(pending) != 0 {
		t.Fatalf("expected empty pending after FIFO pop, got %+v", pending)
	}
}

func TestSyncSessionTranscriptsCanonicalizesAndFlipsTranscriptFull(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID1 := "a1111111-1111-2222-3333-444444444444"
	canonPath1 := brainTranscriptPath(brain, convID1)
	fullPath1 := filepath.Join(filepath.Dir(canonPath1), "transcript_full.jsonl")

	writeTranscriptLines(t, canonPath1,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
	)
	writeTranscriptLines(t, fullPath1,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"extra":"verbose"}`,
	)

	// When explicit path points to transcript_full.jsonl (even when sibling transcript.jsonl exists),
	// keep cur.Path pointing to transcript_full.jsonl so older running binaries never see a path mismatch.
	if err := RecordSessionTranscript(repo, convID1, fullPath1); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	resolvedFull1, err := filepath.EvalSymlinks(fullPath1)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.TranscriptPath != fullPath1 {
		t.Errorf("expected Session.TranscriptPath preserved as %q, got %q", fullPath1, st.Session.TranscriptPath)
	}
	if cur := st.TranscriptCursors[convID1]; cur.Path != resolvedFull1 || cur.LastStepIndex != 0 {
		t.Errorf("expected explicit transcript_full.jsonl cursor path %q (lastStep=0), got %+v", resolvedFull1, cur)
	}
	if m := st.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 100 {
		t.Errorf("expected 100 input tokens and Runs=1, got %+v", m)
	}

	// Flip from explicit transcript_full.jsonl -> cleared TranscriptPath (transcript.jsonl) -> explicit transcript_full.jsonl
	// without resetting LastStepIndex or double-counting tokens.
	repo2, brain2 := setupTranscriptEnv(t)
	convID2 := "b2222222-1111-2222-3333-444444444444"
	canonPath2 := brainTranscriptPath(brain2, convID2)
	fullPath2 := filepath.Join(filepath.Dir(canonPath2), "transcript_full.jsonl")

	writeTranscriptLines(t, fullPath2,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"extra":"verbose-payload-0"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":200,"output_tokens":30,"cache_read_tokens":400,"extra":"verbose-payload-1"}`,
	)
	if err := RecordSessionTranscript(repo2, convID2, fullPath2); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo2); err != nil {
		t.Fatalf("SyncSessionTranscripts on fullPath2 failed: %v", err)
	}

	// Sibling transcript.jsonl exists with steps 0, 1 plus new step 2; clear Session.TranscriptPath so SyncSessionTranscripts falls back to transcript.jsonl.
	writeTranscriptLines(t, canonPath2,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":200,"output_tokens":30,"cache_read_tokens":400}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":50,"output_tokens":10,"cache_read_tokens":100}`,
	)
	if err := UpdateSession(repo2, func(s *SessionInfo) {
		s.TranscriptPath = ""
	}); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo2); err != nil {
		t.Fatalf("SyncSessionTranscripts after clearing TranscriptPath failed: %v", err)
	}
	st2, err := LoadRepoState(repo2)
	if err != nil {
		t.Fatal(err)
	}
	resolvedCanon2, err := filepath.EvalSymlinks(canonPath2)
	if err != nil {
		t.Fatal(err)
	}
	if cur := st2.TranscriptCursors[convID2]; cur.Path != resolvedCanon2 || cur.LastStepIndex != 2 {
		t.Fatalf("expected fallback cursor %q with LastStepIndex=2, got %+v", resolvedCanon2, cur)
	}
	if m := st2.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 350 || m.Usage.OutputTokens != 60 || m.Usage.CacheReadTokens != 700 {
		t.Fatalf("flip full->canon double-counted or missed step 2: %+v", m)
	}

	// Flip back canon->full while sibling transcript.jsonl still exists: append step 3 to transcript_full.jsonl and restore explicit TranscriptPath.
	writeTranscriptLines(t, fullPath2,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"extra":"verbose-payload-0"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":200,"output_tokens":30,"cache_read_tokens":400,"extra":"verbose-payload-1"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":50,"output_tokens":10,"cache_read_tokens":100,"extra":"verbose-payload-2"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":75,"output_tokens":15,"cache_read_tokens":150,"extra":"verbose-payload-3"}`,
	)
	if err := RecordSessionTranscript(repo2, convID2, fullPath2); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo2); err != nil {
		t.Fatalf("SyncSessionTranscripts after flip back to fullPath2 failed: %v", err)
	}
	st2, err = LoadRepoState(repo2)
	if err != nil {
		t.Fatal(err)
	}
	resolvedFull2, err := filepath.EvalSymlinks(fullPath2)
	if err != nil {
		t.Fatal(err)
	}
	if cur := st2.TranscriptCursors[convID2]; cur.Path != resolvedFull2 || cur.LastStepIndex != 3 {
		t.Fatalf("expected flipped-back cursor %q with LastStepIndex=3, got %+v", resolvedFull2, cur)
	}
	if m := st2.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 425 || m.Usage.OutputTokens != 75 || m.Usage.CacheReadTokens != 850 {
		t.Fatalf("flip canon->full double-counted or missed step 3: %+v", m)
	}

	// Unsafe symlink escaping BrainDir must never be read even when explicit path points to it or fallback transcript.jsonl is a symlink.
	outsideFile := filepath.Join(t.TempDir(), "escape.jsonl")
	writeTranscriptLines(t, outsideFile,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"evil-sibling-model","input_tokens":9999,"output_tokens":999}`,
	)
	if err := os.Remove(canonPath2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, canonPath2); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSession(repo2, func(s *SessionInfo) {
		s.TranscriptPath = ""
	}); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo2); err != nil {
		t.Fatalf("SyncSessionTranscripts with symlinked fallback failed: %v", err)
	}
	st2, err = LoadRepoState(repo2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st2.Models["evil-sibling-model"]; ok {
		t.Fatalf("escaping symlink must never be read")
	}
}

func TestSyncSessionTranscriptsSameSessionShrinkPreservesLastStep(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "c3333333-1111-2222-3333-444444444444"
	tPath := brainTranscriptPath(brain, convID)

	line0 := `{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200}`
	bigLine1 := fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","content":%q}`, strings.Repeat("a", 600))
	line2 := `{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":150,"output_tokens":30,"cache_read_tokens":300}`
	writeTranscriptLines(t, tPath, line0, bigLine1, line2)

	if err := RecordSessionTranscript(repo, convID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("initial SyncSessionTranscripts failed: %v", err)
	}

	// Rewrite file smaller with the exact same first line + compacted line 1 + line 2 + new step 3.
	compactLine1 := `{"step_index":1,"type":"GENERIC","status":"DONE","content":"ok"}`
	line3 := `{"step_index":3,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":40,"output_tokens":10,"cache_read_tokens":80}`
	writeTranscriptLines(t, tPath, line0, compactLine1, line2, line3)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("post-shrink SyncSessionTranscripts failed: %v", err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	m := st.Models["gemini-4-neon-high"]
	if m.Runs != 1 || m.Usage.InputTokens != 290 || m.Usage.OutputTokens != 60 || m.Usage.CacheReadTokens != 580 {
		t.Fatalf("same-session shrink double-counted or missed step 3: %+v", m)
	}
	if cur := st.TranscriptCursors[convID]; cur.LastStepIndex != 3 {
		t.Errorf("LastStepIndex = %d, want 3", cur.LastStepIndex)
	}
}

func TestSyncSessionTranscriptsTrueRotationResetsWithNewHeadDigest(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "d4444444-1111-2222-3333-444444444444"
	tPath := brainTranscriptPath(brain, convID)

	writeTranscriptLines(t, tPath,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":200,"output_tokens":40,"cache_read_tokens":400}`,
		fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","content":%q}`, strings.Repeat("b", 500)),
	)
	if err := RecordSessionTranscript(repo, convID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("initial SyncSessionTranscripts failed: %v", err)
	}

	// Replace with a smaller rotated transcript whose first line differs.
	writeTranscriptLines(t, tPath,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":30,"output_tokens":5,"cache_read_tokens":60}`,
	)
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("post-rotation SyncSessionTranscripts failed: %v", err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	m := st.Models["gemini-4-neon-high"]
	if m.Runs != 1 || m.Usage.InputTokens != 230 || m.Usage.OutputTokens != 45 || m.Usage.CacheReadTokens != 460 {
		t.Fatalf("true rotation did not count new rotated step cleanly: %+v", m)
	}
	if cur := st.TranscriptCursors[convID]; cur.LastStepIndex != 0 {
		t.Errorf("LastStepIndex after rotation = %d, want 0", cur.LastStepIndex)
	}
}

func TestApplyCandidateSyncResultStrictCASPreventsStaleReset(t *testing.T) {
	now := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	convID := "e5555555-1111-2222-3333-444444444444"
	pathA := "/tmp/brain/e5555555/logs/a.jsonl"
	pathB := "/tmp/brain/e5555555/logs/b.jsonl"
	pathC := "/tmp/brain/e5555555/logs/c.jsonl"

	st := newRepoLiveState("/tmp/repo")
	st.TranscriptCursors[convID] = TranscriptCursor{
		Path:          pathB,
		ByteOffset:    500,
		LastStepIndex: 5,
		LastModel:     "gemini-4-neon-high",
		CountedModels: []string{"gemini-4-neon-high"},
		UpdatedAt:     now,
	}
	st.Models["gemini-4-neon-high"] = ModelUsageEntry{
		Model: "gemini-4-neon-high",
		Runs:  1,
		Usage: TokenUsage{InputTokens: 500},
	}

	// Stale reset with mismatched expectedPrevOffset and different res.path must be ignored.
	applyCandidateSyncResult(st, candidateSyncResult{
		convID:             convID,
		path:               pathC,
		expectedPrevPath:   pathB,
		expectedPrevOffset: 200,
		newOffset:          100,
		resetLastStep:      true,
		steps: []transcriptStepDelta{
			{stepIndex: 0, model: "gemini-4-neon-high", usage: TokenUsage{InputTokens: 999}},
		},
	}, now)

	if cur := st.TranscriptCursors[convID]; cur.LastStepIndex != 5 || cur.Path != pathB || cur.ByteOffset != 500 {
		t.Fatalf("stale reset with mismatched offset corrupted cursor: %+v", cur)
	}
	if got := st.Models["gemini-4-neon-high"].Usage.InputTokens; got != 500 {
		t.Fatalf("stale reset double-counted tokens: got %d, want 500", got)
	}

	// Stale reset with matching expectedPrevOffset (500) but mismatched expectedPrevPath (pathA != pathB) must be ignored.
	applyCandidateSyncResult(st, candidateSyncResult{
		convID:             convID,
		path:               pathC,
		expectedPrevPath:   pathA,
		expectedPrevOffset: 500,
		newOffset:          100,
		resetLastStep:      true,
		steps: []transcriptStepDelta{
			{stepIndex: 0, model: "gemini-4-neon-high", usage: TokenUsage{InputTokens: 999}},
		},
	}, now)

	if cur := st.TranscriptCursors[convID]; cur.LastStepIndex != 5 || cur.Path != pathB || cur.ByteOffset != 500 {
		t.Fatalf("stale reset with mismatched path corrupted cursor: %+v", cur)
	}
	if got := st.Models["gemini-4-neon-high"].Usage.InputTokens; got != 500 {
		t.Fatalf("stale path reset double-counted tokens: got %d, want 500", got)
	}

	// Stale offset-only rewind with mismatched CAS must also be ignored.
	applyCandidateSyncResult(st, candidateSyncResult{
		convID:             convID,
		path:               pathB,
		headDigest:         "stale-digest",
		expectedPrevPath:   pathB,
		expectedPrevOffset: 200,
		newOffset:          100,
		rewindOffset:       true,
	}, now)
	if cur := st.TranscriptCursors[convID]; cur.LastStepIndex != 5 || cur.ByteOffset != 500 || cur.HeadDigest != "" {
		t.Fatalf("stale rewindOffset corrupted cursor: %+v", cur)
	}

	// Matching CAS (expectedPrevPath == pathB && expectedPrevOffset == 500) applies reset cleanly.
	applyCandidateSyncResult(st, candidateSyncResult{
		convID:             convID,
		path:               pathC,
		headDigest:         "digest-c",
		expectedPrevPath:   pathB,
		expectedPrevOffset: 500,
		newOffset:          100,
		resetLastStep:      true,
		steps: []transcriptStepDelta{
			{stepIndex: 0, model: "gemini-4-neon-high", usage: TokenUsage{InputTokens: 25}},
		},
	}, now)

	if cur := st.TranscriptCursors[convID]; cur.LastStepIndex != 0 || cur.Path != pathC || cur.ByteOffset != 100 || cur.HeadDigest != "digest-c" {
		t.Fatalf("matching CAS reset failed: %+v", cur)
	}
	if m := st.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 525 {
		t.Fatalf("matching CAS reset usage mismatch: %+v", m)
	}
}

func TestSyncSessionTranscriptsRewindDoesNotResurrectEvictedSubagent(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "f6666666-1111-2222-3333-444444444444"
	evictedSubID := "f7777777-1111-2222-3333-444444444444"
	newSubID := "f8888888-1111-2222-3333-444444444444"
	parentPath := brainTranscriptPath(brain, parentID)
	nowTS := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)

	line0 := fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"created_at":"%s","tool_calls":[{"id":"tc-old","name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Model":"inherit"}}]}`, nowTS)
	line1 := fmt.Sprintf(`{"step_index":1,"type":"GENERIC","status":"DONE","tool_call_id":"tc-old","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`, nowTS, evictedSubID)
	line2 := fmt.Sprintf(`{"step_index":2,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":50,"output_tokens":10,"cache_read_tokens":100,"created_at":"%s"}`, nowTS)
	bigLine3 := fmt.Sprintf(`{"step_index":3,"type":"GENERIC","status":"DONE","content":%q}`, strings.Repeat("x", 600))

	writeTranscriptLines(t, parentPath, line0, line1, line2, bigLine3)
	writeTranscriptLines(t, brainTranscriptPath(brain, evictedSubID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":400,"output_tokens":50,"cache_read_tokens":800,"created_at":"%s"}`, nowTS),
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("initial SyncSessionTranscripts failed: %v", err)
	}

	// Evict the historical subagent cursor and AgentEntry via >24h retention pruning.
	if err := updateRepoState(repo, func(st *RepoLiveState, now time.Time) {
		expired := now.Add(-25 * time.Hour)
		for i := range st.Agents {
			if st.Agents[i].ConversationID == evictedSubID {
				st.Agents[i].EndedAt = &expired
			}
		}
		if cur, ok := st.TranscriptCursors[evictedSubID]; ok {
			cur.UpdatedAt = expired
			st.TranscriptCursors[evictedSubID] = cur
		}
	}); err != nil {
		t.Fatal(err)
	}

	stAfterEvict, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := stAfterEvict.TranscriptCursors[evictedSubID]; ok {
		t.Fatalf("expected evictedSubID cursor pruned before rewind")
	}
	if len(stAfterEvict.Agents) != 0 {
		t.Fatalf("expected evictedSubID agent pruned before rewind, got %+v", stAfterEvict.Agents)
	}

	// Rewind parent transcript (same line0 -> same HeadDigest, smaller line3) and add a genuinely new subagent at step 4-5.
	compactLine3 := `{"step_index":3,"type":"GENERIC","status":"DONE","content":"compacted"}`
	line4 := fmt.Sprintf(`{"step_index":4,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":80,"output_tokens":15,"cache_read_tokens":160,"created_at":"%s","tool_calls":[{"id":"tc-new","name":"invoke_subagent","args":{"TypeName":"gentle-ai-worker","Model":"inherit"}}]}`, nowTS)
	line5 := fmt.Sprintf(`{"step_index":5,"type":"GENERIC","status":"DONE","tool_call_id":"tc-new","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`, nowTS, newSubID)
	writeTranscriptLines(t, parentPath, line0, line1, line2, compactLine3, line4, line5)
	writeTranscriptLines(t, brainTranscriptPath(brain, newSubID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":120,"output_tokens":30,"cache_read_tokens":240,"created_at":"%s"}`, nowTS),
	)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("post-rewind SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.TranscriptCursors[evictedSubID]; ok {
		t.Errorf("evictedSubID cursor must NOT be resurrected during historical rewind")
	}
	if m := st.Models["gemini-4-carbon-low"]; m.Runs != 1 || m.Usage.InputTokens != 400 {
		t.Errorf("evictedSubID model must NOT be double-counted: got %+v", m)
	}
	if len(st.Agents) != 1 || st.Agents[0].ConversationID != newSubID || st.Agents[0].Role != "gentle-ai-worker" {
		t.Errorf("expected only newSubID (role gentle-ai-worker) in Agents, got %+v", st.Agents)
	}
	if m := st.Models["gemini-4-flash"]; m.Runs != 1 || m.Usage.InputTokens != 120 {
		t.Errorf("expected newSubID model usage counted once, got %+v", m)
	}
	if m := st.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.InputTokens != 230 {
		t.Errorf("expected parent usage 100+50+80=230, got %+v", m)
	}
}

func TestApplyCandidateSyncResultRejectsStaleNonResetIncrementalScan(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	convID := "10101010-1111-2222-3333-444444444444"
	pathA := "/tmp/brain/10101010/logs/transcript.jsonl"
	pathB := "/tmp/brain/10101010/logs/transcript_full.jsonl"

	// Case 1: Rotation shrunk ByteOffset below expectedPrevOffset (100 < 500).
	st := newRepoLiveState("/tmp/repo")
	st.TranscriptCursors[convID] = TranscriptCursor{
		Path:          pathA,
		ByteOffset:    100,
		LastStepIndex: 0,
		HeadDigest:    "new-digest",
		LastModel:     "gemini-4-neon-high",
		CountedModels: []string{"gemini-4-neon-high"},
		UpdatedAt:     now,
	}
	st.Models["gemini-4-neon-high"] = ModelUsageEntry{
		Model: "gemini-4-neon-high",
		Runs:  1,
		Usage: TokenUsage{InputTokens: 500},
	}

	applyCandidateSyncResult(st, candidateSyncResult{
		convID:             convID,
		path:               pathA,
		headDigest:         "old-digest",
		expectedPrevPath:   pathA,
		expectedPrevOffset: 500,
		newOffset:          700,
		steps: []transcriptStepDelta{
			{stepIndex: 6, model: "gemini-4-neon-high", usage: TokenUsage{InputTokens: 999}},
		},
	}, now)

	if cur := st.TranscriptCursors[convID]; cur.ByteOffset != 100 || cur.LastStepIndex != 0 || cur.HeadDigest != "new-digest" {
		t.Fatalf("stale incremental scan corrupted post-rotation cursor: %+v", cur)
	}
	if got := st.Models["gemini-4-neon-high"].Usage.InputTokens; got != 500 {
		t.Fatalf("stale incremental scan credited post-rotation tokens: got %d, want 500", got)
	}

	// Case 2: Path flipped to pathB while stale scan on pathA arrives with cur.ByteOffset >= expectedPrevOffset.
	st.TranscriptCursors[convID] = TranscriptCursor{
		Path:          pathB,
		ByteOffset:    600,
		LastStepIndex: 3,
		HeadDigest:    "digest-b",
		LastModel:     "gemini-4-neon-high",
		CountedModels: []string{"gemini-4-neon-high"},
		UpdatedAt:     now,
	}
	applyCandidateSyncResult(st, candidateSyncResult{
		convID:             convID,
		path:               pathA,
		headDigest:         "digest-a",
		expectedPrevPath:   pathA,
		expectedPrevOffset: 500,
		newOffset:          700,
		steps: []transcriptStepDelta{
			{stepIndex: 4, model: "gemini-4-neon-high", usage: TokenUsage{InputTokens: 888}},
		},
	}, now)

	if cur := st.TranscriptCursors[convID]; cur.Path != pathB || cur.ByteOffset != 600 || cur.LastStepIndex != 3 {
		t.Fatalf("stale incremental scan overwrote flipped cursor: %+v", cur)
	}
	if got := st.Models["gemini-4-neon-high"].Usage.InputTokens; got != 500 {
		t.Fatalf("stale path-flip incremental scan credited tokens: got %d, want 500", got)
	}

	// Case 3: Same path, cur.ByteOffset >= expectedPrevOffset, but HeadDigest mismatched due to rotation to larger file.
	st.TranscriptCursors[convID] = TranscriptCursor{
		Path:          pathA,
		ByteOffset:    650,
		LastStepIndex: 2,
		HeadDigest:    "digest-rotated",
		LastModel:     "gemini-4-neon-high",
		CountedModels: []string{"gemini-4-neon-high"},
		UpdatedAt:     now,
	}
	applyCandidateSyncResult(st, candidateSyncResult{
		convID:             convID,
		path:               pathA,
		headDigest:         "digest-original",
		expectedPrevPath:   pathA,
		expectedPrevOffset: 500,
		newOffset:          700,
		steps: []transcriptStepDelta{
			{stepIndex: 5, model: "gemini-4-neon-high", usage: TokenUsage{InputTokens: 777}},
		},
	}, now)

	if cur := st.TranscriptCursors[convID]; cur.ByteOffset != 650 || cur.LastStepIndex != 2 || cur.HeadDigest != "digest-rotated" {
		t.Fatalf("stale digest-mismatched incremental scan corrupted cursor: %+v", cur)
	}
	if got := st.Models["gemini-4-neon-high"].Usage.InputTokens; got != 500 {
		t.Fatalf("stale digest-mismatched incremental scan credited tokens: got %d, want 500", got)
	}
}

func TestSyncSessionTranscriptsVariantFlipToEmptyClearsHeadDigest(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "20202020-1111-2222-3333-444444444444"
	canonPath := brainTranscriptPath(brain, convID)
	fullPath := filepath.Join(filepath.Dir(canonPath), "transcript_full.jsonl")

	writeTranscriptLines(t, fullPath,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"extra":"full"}`,
	)
	if err := RecordSessionTranscript(repo, convID, fullPath); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("initial SyncSessionTranscripts failed: %v", err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.TranscriptCursors[convID].HeadDigest == "" {
		t.Fatalf("expected non-empty HeadDigest after initial fullPath sync")
	}

	// Flip to an empty transcript.jsonl (no complete lines yet -> headDigest == "").
	if err := os.MkdirAll(filepath.Dir(canonPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canonPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSession(repo, func(s *SessionInfo) {
		s.TranscriptPath = ""
	}); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts after flip to empty target failed: %v", err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	resolvedCanon, err := filepath.EvalSymlinks(canonPath)
	if err != nil {
		t.Fatal(err)
	}
	cur := st.TranscriptCursors[convID]
	if cur.Path != resolvedCanon || cur.ByteOffset != 0 {
		t.Fatalf("expected cursor flipped to %q with ByteOffset=0, got %+v", resolvedCanon, cur)
	}
	if cur.HeadDigest != "" {
		t.Fatalf("expected stale HeadDigest cleared on flip to empty target, got %q", cur.HeadDigest)
	}
}

func TestSyncSessionTranscriptsRewindSuppressesEvictedSubagentPastLastTokenStep(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "30303030-1111-2222-3333-444444444444"
	evictedSubID := "31313131-1111-2222-3333-444444444444"
	newSubID := "32323232-1111-2222-3333-444444444444"
	parentPath := brainTranscriptPath(brain, parentID)
	nowTS := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)

	// Step 0 is the ONLY token-bearing PLANNER_RESPONSE (LastStepIndex = 0), while evictedSubID's
	// TOOL_RESULT is at step_index = 1 (> LastStepIndex), followed by a large step 2 GENERIC line.
	line0 := fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"created_at":"%s","tool_calls":[{"id":"tc-old","name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Model":"inherit"}}]}`, nowTS)
	line1 := fmt.Sprintf(`{"step_index":1,"type":"TOOL_RESULT","status":"DONE","tool_call_id":"tc-old","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`, nowTS, evictedSubID)
	bigLine2 := fmt.Sprintf(`{"step_index":2,"type":"GENERIC","status":"DONE","content":%q}`, strings.Repeat("z", 600))

	writeTranscriptLines(t, parentPath, line0, line1, bigLine2)
	writeTranscriptLines(t, brainTranscriptPath(brain, evictedSubID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":400,"output_tokens":50,"cache_read_tokens":800,"created_at":"%s"}`, nowTS),
	)

	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("initial SyncSessionTranscripts failed: %v", err)
	}

	// Evict evictedSubID cursor and AgentEntry via >24h retention pruning.
	if err := updateRepoState(repo, func(st *RepoLiveState, now time.Time) {
		expired := now.Add(-25 * time.Hour)
		for i := range st.Agents {
			if st.Agents[i].ConversationID == evictedSubID {
				st.Agents[i].EndedAt = &expired
			}
		}
		if cur, ok := st.TranscriptCursors[evictedSubID]; ok {
			cur.UpdatedAt = expired
			st.TranscriptCursors[evictedSubID] = cur
		}
	}); err != nil {
		t.Fatal(err)
	}

	// Rewind parent transcript (same line0 -> same HeadDigest, compacted line2) + add newSubID at step 3-4.
	compactLine2 := `{"step_index":2,"type":"GENERIC","status":"DONE","content":"ok"}`
	line3 := fmt.Sprintf(`{"step_index":3,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":80,"output_tokens":15,"cache_read_tokens":160,"created_at":"%s","tool_calls":[{"id":"tc-new","name":"invoke_subagent","args":{"TypeName":"gentle-ai-worker","Model":"inherit"}}]}`, nowTS)
	line4 := fmt.Sprintf(`{"step_index":4,"type":"TOOL_RESULT","status":"DONE","tool_call_id":"tc-new","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`, nowTS, newSubID)
	writeTranscriptLines(t, parentPath, line0, line1, compactLine2, line3, line4)
	writeTranscriptLines(t, brainTranscriptPath(brain, newSubID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":120,"output_tokens":30,"cache_read_tokens":240,"created_at":"%s"}`, nowTS),
	)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("post-rewind SyncSessionTranscripts failed: %v", err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.TranscriptCursors[evictedSubID]; ok {
		t.Errorf("evictedSubID cursor must NOT be resurrected when its TOOL_RESULT step > last token-bearing step")
	}
	if m := st.Models["gemini-4-carbon-low"]; m.Runs != 1 || m.Usage.InputTokens != 400 {
		t.Errorf("evictedSubID model must NOT be double-counted: %+v", m)
	}
	if len(st.Agents) != 1 || st.Agents[0].ConversationID != newSubID {
		t.Errorf("expected only newSubID in Agents, got %+v", st.Agents)
	}
}

func TestApplyCandidateSyncResultDoesNotSeedActiveModelForStaleSession(t *testing.T) {
	now := time.Date(2026, 12, 15, 14, 5, 0, 0, time.UTC)
	convOld := "40404040-1111-2222-3333-444444444444"
	convNew := "41414141-1111-2222-3333-444444444444"

	st := newRepoLiveState("/tmp/repo")
	st.Session.ConversationID = convNew
	st.Session.ActiveModel = ""

	applyCandidateSyncResult(st, candidateSyncResult{
		convID:     convOld,
		path:       "/tmp/brain/40404040/logs/transcript.jsonl",
		isSubagent: false,
		newOffset:  200,
		steps: []transcriptStepDelta{
			{stepIndex: 0, model: "stale-old-model", usage: TokenUsage{InputTokens: 100}},
		},
	}, now)

	if st.Session.ActiveModel != "" {
		t.Fatalf("stale parent scan seeded ActiveModel after session switch: got %q, want empty", st.Session.ActiveModel)
	}

	applyCandidateSyncResult(st, candidateSyncResult{
		convID:     convNew,
		path:       "/tmp/brain/41414141/logs/transcript.jsonl",
		isSubagent: false,
		newOffset:  200,
		steps: []transcriptStepDelta{
			{stepIndex: 0, model: "active-new-model", usage: TokenUsage{InputTokens: 150}},
		},
	}, now)

	if st.Session.ActiveModel != "active-new-model" {
		t.Fatalf("current session scan did not seed ActiveModel: got %q, want active-new-model", st.Session.ActiveModel)
	}
}

func TestSyncSessionTranscriptsCrossWindowInvokeSubagentDiscovery(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "50505050-1111-2222-3333-444444444444"
	subID := "51515151-1111-2222-3333-444444444444"
	parentPath := brainTranscriptPath(brain, parentID)
	nowTS := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)

	// Window 1: parent invokes subagent; TOOL_RESULT has not been written yet.
	writeTranscriptLines(t, parentPath,
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20,"cache_read_tokens":200,"created_at":"%s","tool_calls":[{"id":"tc-sub","name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Model":"inherit"}}]}`, nowTS),
	)
	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("Window 1 SyncSessionTranscripts failed: %v", err)
	}

	// Window 2: another PLANNER_RESPONSE with read_file tool_calls arrives BEFORE subagent TOOL_RESULT.
	f, err := os.OpenFile(parentPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	window2 := strings.Join([]string{
		fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":60,"output_tokens":10,"cache_read_tokens":120,"created_at":"%s","tool_calls":[{"id":"tc-read","name":"read_file","args":{"Path":"notes.md"}}]}`, nowTS),
		fmt.Sprintf(`{"step_index":2,"type":"TOOL_RESULT","status":"DONE","tool_call_id":"tc-sub","created_at":"%s","content":"Created the following subagent: conversationId: %s"}`, nowTS, subID),
	}, "\n") + "\n"
	if _, err := f.WriteString(window2); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	writeTranscriptLines(t, brainTranscriptPath(brain, subID),
		fmt.Sprintf(`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-flash","input_tokens":150,"output_tokens":30,"cache_read_tokens":300,"created_at":"%s"}`, nowTS),
	)

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("Window 2 SyncSessionTranscripts failed: %v", err)
	}

	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 {
		t.Fatalf("expected 1 cross-window discovered subagent, got %d: %+v", len(st.Agents), st.Agents)
	}
	ag := st.Agents[0]
	if ag.ConversationID != subID || ag.Role != "gentle-ai-explore" || ag.Model != "gemini-4-flash" || ag.Status != "done" || ag.Usage.InputTokens != 150 {
		t.Errorf("cross-window discovered subagent mismatch: %+v", ag)
	}
	if m := st.Models["gemini-4-flash"]; m.Runs != 1 || m.Usage.InputTokens != 150 {
		t.Errorf("expected subagent model usage counted, got %+v", m)
	}
	if len(st.TranscriptCursors[parentID].PendingSubagentCalls) != 0 {
		t.Errorf("expected matched pending call cleared, got %+v", st.TranscriptCursors[parentID].PendingSubagentCalls)
	}
}

func TestPendingSubagentCallsBoundedAndRegularFileGuards(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	parentID := "60606060-1111-2222-3333-444444444444"
	parentPath := brainTranscriptPath(brain, parentID)

	// Verify >32 pending invoke_subagent calls cap cleanly at 32 (keeping newest).
	var lines []string
	for i := 0; i < 40; i++ {
		lines = append(lines, fmt.Sprintf(
			`{"step_index":%d,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":5,"tool_calls":[{"id":"tc-%02d","name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore"}}]}`,
			i, i,
		))
	}
	writeTranscriptLines(t, parentPath, lines...)
	if err := RecordSessionTranscript(repo, parentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatalf("SyncSessionTranscripts failed: %v", err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	pending := st.TranscriptCursors[parentID].PendingSubagentCalls
	if len(pending) != maxPendingSubagentCalls {
		t.Fatalf("PendingSubagentCalls len = %d, want %d", len(pending), maxPendingSubagentCalls)
	}
	if pending[0].CallID != "tc-08" || pending[len(pending)-1].CallID != "tc-39" {
		t.Errorf("unexpected bounded pending window: first=%q last=%q", pending[0].CallID, pending[len(pending)-1].CallID)
	}

	// Verify readTranscriptHeadDigest and scanTranscriptRange fail closed on non-regular files (e.g. a directory).
	dirPath := t.TempDir()
	if got := readTranscriptHeadDigest(dirPath); got != "" {
		t.Errorf("expected empty head digest for non-regular file, got %q", got)
	}
	if _, err := scanTranscriptRange(dirPath, 0, -1, -1, true, parentID, nil); err == nil {
		t.Errorf("expected scanTranscriptRange to reject non-regular file")
	}

	// Verify isAllowedTranscriptPath containment.
	outsideTemp := filepath.Join(t.TempDir(), "explicit.jsonl")
	resolvedTemp, err := evalSymlinksWithMissing(outsideTemp)
	if err != nil {
		t.Fatal(err)
	}
	if isAllowedTranscriptPath(resolvedTemp, false) {
		t.Errorf("expected temp path outside BrainDir rejected when allowTemp=false")
	}
	if !isAllowedTranscriptPath(resolvedTemp, true) {
		t.Errorf("expected explicit temp path allowed when allowTemp=true")
	}
}

func TestSyncSessionTranscriptsUpdatesActiveModelAcrossSwitch(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "70707070-1111-2222-3333-444444444444"
	tPath := brainTranscriptPath(brain, convID)

	writeTranscriptLines(t, tPath,
		`{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-helium-xhigh","input_tokens":100,"output_tokens":20}`,
	)
	if err := RecordSessionTranscript(repo, convID, tPath); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "gemini-helium-xhigh" {
		t.Fatalf("initial ActiveModel = %q, want gemini-helium-xhigh", st.Session.ActiveModel)
	}

	// Switch model mid-session in the transcript: ActiveModel must update immediately.
	f, err := os.OpenFile(tPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-xhigh","input_tokens":120,"output_tokens":30}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "gemini-4-neon-xhigh" {
		t.Fatalf("updated ActiveModel = %q, want gemini-4-neon-xhigh", st.Session.ActiveModel)
	}
}

func TestSyncSessionTranscriptsSameSizeRewriteDetectedByModTime(t *testing.T) {
	repo, brain := setupTranscriptEnv(t)
	convID := "80808080-1111-2222-3333-444444444444"
	tPath := brainTranscriptPath(brain, convID)

	lineA := `{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":20}` + "\n"
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tPath, []byte(lineA), 0o600); err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(tPath, t1, t1); err != nil {
		t.Fatal(err)
	}

	if err := RecordSessionTranscript(repo, convID, tPath); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err := LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.TranscriptCursors[convID].ModTimeUnixNano != t1.UnixNano() {
		t.Fatalf("ModTimeUnixNano = %d, want %d", st.TranscriptCursors[convID].ModTimeUnixNano, t1.UnixNano())
	}

	// Rewrite with EXACT SAME byte size, different content, and newer ModTime.
	lineB := `{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":250,"output_tokens":40}` + "\n"
	if len(lineA) != len(lineB) {
		t.Fatalf("test setup error: len(lineA)=%d != len(lineB)=%d", len(lineA), len(lineB))
	}
	if err := os.WriteFile(tPath, []byte(lineB), 0o600); err != nil {
		t.Fatal(err)
	}
	t2 := t1.Add(10 * time.Second)
	if err := os.Chtimes(tPath, t2, t2); err != nil {
		t.Fatal(err)
	}

	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	// HeadDigest differs -> resetLastStep and count the replacement step without inflating Runs.
	m := st.Models["gemini-4-neon-high"]
	if m.Runs != 1 || m.Usage.InputTokens != 350 || m.Usage.OutputTokens != 60 {
		t.Fatalf("same-size rewrite with new HeadDigest mismatch: %+v", m)
	}
	if st.TranscriptCursors[convID].ModTimeUnixNano != t2.UnixNano() {
		t.Fatalf("updated ModTimeUnixNano = %d, want %d", st.TranscriptCursors[convID].ModTimeUnixNano, t2.UnixNano())
	}

	// Same-size rewrite with SAME first line (same HeadDigest) and newer ModTime must NOT double-count already-seen step 0.
	t3 := t2.Add(10 * time.Second)
	if err := os.Chtimes(tPath, t3, t3); err != nil {
		t.Fatal(err)
	}
	if err := SyncSessionTranscripts(repo); err != nil {
		t.Fatal(err)
	}
	st, err = LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if m := st.Models["gemini-4-neon-high"]; m.Usage.InputTokens != 350 || m.Runs != 1 {
		t.Fatalf("same-size rewrite with matching HeadDigest double-counted step 0: %+v", m)
	}
	if st.TranscriptCursors[convID].ModTimeUnixNano != t3.UnixNano() {
		t.Fatalf("ModTimeUnixNano after rescan = %d, want %d", st.TranscriptCursors[convID].ModTimeUnixNano, t3.UnixNano())
	}
}
