package hooks

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gentle-odd/internal/profiles"
	"gentle-odd/internal/runner"
)

func initHookRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v %s", err, string(out))
	}
	return dir
}

func TestSessionStartAndFullDelegationEnforcement(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv(runner.EnvChild, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","version":"3.7.2"}`))
	}))
	defer srv.Close()
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", srv.URL)

	repo := initHookRepo(t)
	_ = os.MkdirAll(filepath.Join(repo, "odd", "tasks"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "odd", "tasks", "demo.md"), []byte("# demo\n"), 0o644)

	// Switch repo to full-delegation
	if err := profiles.RunCLI([]string{"mode", "set", profiles.ModeFullDelegation, "--scope", "repo", "--cwd", repo}); err != nil {
		t.Fatal(err)
	}

	ss := HandleSessionStart(CommonInput{Cwd: repo})
	if len(ss.InjectSteps) != 1 || !strings.Contains(ss.InjectSteps[0].SystemMessage.SystemMessage, "FULL DELEGATION MODE ACTIVE") || !strings.Contains(ss.InjectSteps[0].SystemMessage.SystemMessage, "Engram: ok v3.7.2") {
		t.Fatalf("unexpected SessionStart output: %+v", ss)
	}

	// Parent editing src/app.go in full-delegation must be denied
	denyOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "app.go")}},
	})
	if denyOut.Decision != "deny" {
		t.Errorf("expected deny for parent edit in full-delegation, got %+v", denyOut)
	}

	// Parent editing odd/tasks/demo.md in full-delegation stays allowed
	okOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "odd", "tasks", "demo.md")}},
	})
	if okOut.Decision != "allow" {
		t.Errorf("expected allow for odd/tasks/*.md, got %+v", okOut)
	}
}

func TestPreToolUseParentVsChildGuards(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)

	// Parent destructive command -> force_ask
	t.Setenv(runner.EnvChild, "")
	out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git push --force origin main"}},
	})
	if out.Decision != "force_ask" {
		t.Errorf("expected parent force_ask, got %+v", out)
	}

	// Parent safe sandboxed command -> allow
	safe := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git status"}},
	})
	if safe.Decision != "allow" {
		t.Errorf("expected allow for safe sandboxed git status, got %+v", safe)
	}

	// Parent unsandboxed command (BypassSandbox: true) -> ask
	unsandboxed := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "curl https://example.com", "BypassSandbox": true}},
	})
	if unsandboxed.Decision != "ask" {
		t.Errorf("expected ask for BypassSandbox command, got %+v", unsandboxed)
	}

	// Child destructive command -> hard deny
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	cOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "rm -rf /tmp/x"}},
	})
	if cOut.Decision != "deny" {
		t.Errorf("expected child deny on destructive cmd, got %+v", cOut)
	}

	// Child writer inside allowed surface -> allow
	inSurf := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "auth", "a.go")}},
	})
	if inSurf.Decision != "allow" {
		t.Errorf("expected child edit inside surface to allow, got %+v", inSurf)
	}

	// Child writer outside allowed surface -> deny
	outSurf := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "other", "b.go")}},
	})
	if outSurf.Decision != "deny" {
		t.Errorf("expected child edit outside surface to be denied, got %+v", outSurf)
	}

	// Read-only child role attempting write -> deny
	t.Setenv(runner.EnvRole, "gentle-ai-explore")
	roOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "auth", "a.go")}},
	})
	if roOut.Decision != "deny" {
		t.Errorf("expected read-only child write to be denied, got %+v", roOut)
	}
}

func TestEvidenceBudgetAndStopAntiLoop(t *testing.T) {
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv(runner.EnvChild, "")
	conv := "conv-budget-1"
	repo := t.TempDir()

	// 4 discovery calls exceed threshold (>3)
	for i := 0; i < 4; i++ {
		HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "fix bug"},
			ToolCall:    ToolCallPayload{Name: "read_file"},
		})
	}
	pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "fix bug"}})
	if len(pre.InjectSteps) != 1 || !strings.Contains(pre.InjectSteps[0].SystemMessage.SystemMessage, "ODD Mapping trigger") {
		t.Fatalf("expected evidence budget warning, got %+v", pre)
	}
	// Second PreInvocation does not repeat warning
	pre2 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "fix bug"}})
	if len(pre2.InjectSteps) != 0 {
		t.Errorf("expected no repeated warning, got %+v", pre2)
	}

	// Edit file without running verification -> Stop asks once to continue
	HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "fix bug"},
		ToolCall:    ToolCallPayload{Name: "edit_file"},
	})
	stop1 := HandleStop(StopInput{CommonInput: CommonInput{ConversationID: conv}, TerminationReason: "NO_TOOL_CALL", ContinuationActive: false})
	if stop1.Decision != "continue" {
		t.Errorf("expected stop continue once on unverified edit, got %+v", stop1)
	}
	// With continuationActive=true -> must stop (no infinite loop)
	stop2 := HandleStop(StopInput{CommonInput: CommonInput{ConversationID: conv}, TerminationReason: "NO_TOOL_CALL", ContinuationActive: true})
	if stop2.Decision == "continue" {
		t.Errorf("expected stop when continuationActive=true, got %+v", stop2)
	}
}

func TestMetadataReadsScratchWritesAndSubagentWait(t *testing.T) {
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv(runner.EnvChild, "")
	conv := "conv-regressions-1"
	repo := t.TempDir()

	// 1. Reading 5 internal ~/.gemini/ MCP schemas and skills must NOT trigger Evidence Budget
	for i := 0; i < 5; i++ {
		HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "resume calculator"},
			ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": "/Users/alice/.gemini/antigravity-cli/mcp/gentle-odd_engram/mem_context.json"}},
		})
	}
	pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "resume calculator"}})
	if len(pre.InjectSteps) != 0 {
		t.Fatalf("expected ~/.gemini/ metadata reads not to fire Evidence Budget, got %+v", pre)
	}

	// 2. Writing external scratch files outside repo must NOT trigger Stop verification reminder
	HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "resume calculator"},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": "/Users/alice/.gemini/antigravity-cli/brain/123/scratch/review-risk.json"}},
	})
	stopScratch := HandleStop(StopInput{CommonInput: CommonInput{ConversationID: conv}, TerminationReason: "NO_TOOL_CALL"})
	if stopScratch.Decision == "continue" {
		t.Errorf("expected external scratch write not to trigger Stop continue, got %+v", stopScratch)
	}

	// 3. Even after a real repo edit, Stop must NOT block when fullyIdle=false (subagent running)
	HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "resume calculator"},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "calc.js")}},
	})
	notIdle := false
	stopBusy := HandleStop(StopInput{CommonInput: CommonInput{ConversationID: conv}, TerminationReason: "NO_TOOL_CALL", FullyIdle: &notIdle})
	if stopBusy.Decision == "continue" {
		t.Errorf("expected Stop not to interrupt when fullyIdle=false, got %+v", stopBusy)
	}
}

func TestNativeSubagentAllowedSurfacesInFullDelegation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv(runner.EnvChild, "")

	repo := initHookRepo(t)
	if err := profiles.RunCLI([]string{"mode", "set", profiles.ModeFullDelegation, "--scope", "repo", "--cwd", repo}); err != nil {
		t.Fatal(err)
	}

	// Simulate native invoke_subagent transcript with Allowed edit surfaces
	workerTranscript := filepath.Join(t.TempDir(), "worker.jsonl")
	workerLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-08T15:50:39Z sender=parent-123 priority=MESSAGE_PRIORITY_HIGH content=Do T1\n\n## Allowed edit surfaces\n- src/auth/**\n- tests/auth.test.js\n\n## Task\nImplement sign.\n</SYSTEM_MESSAGE>"}` + "\n"
	if err := os.WriteFile(workerTranscript, []byte(workerLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// Allowed path succeeds in full-delegation mode
	allowOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: workerTranscript},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "auth", "sign.js")}},
	})
	if allowOut.Decision != "allow" {
		t.Fatalf("expected native worker edit inside Allowed edit surfaces to be allowed, got %+v", allowOut)
	}

	// Path outside declared surfaces is denied
	denyOutside := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: workerTranscript},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "billing", "charge.js")}},
	})
	if denyOutside.Decision != "deny" {
		t.Fatalf("expected native worker edit outside Allowed edit surfaces to be denied, got %+v", denyOutside)
	}

	// Native subagent WITHOUT Allowed edit surfaces (e.g. explorer/verifier) is denied repo edits
	roTranscript := filepath.Join(t.TempDir(), "verifier.jsonl")
	roLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-08T15:50:39Z sender=parent-123 priority=MESSAGE_PRIORITY_HIGH content=Verify sign.js in mktemp -d\n</SYSTEM_MESSAGE>"}` + "\n"
	if err := os.WriteFile(roTranscript, []byte(roLines), 0o600); err != nil {
		t.Fatal(err)
	}
	denyRO := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: roTranscript},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "auth", "sign.js")}},
	})
	if denyRO.Decision != "deny" {
		t.Fatalf("expected native subagent without Allowed edit surfaces to be denied repo edit, got %+v", denyRO)
	}

	// Top-level parent transcript (source=USER) claiming Allowed edit surfaces in user prompt must STILL be denied
	parentTranscript := filepath.Join(t.TempDir(), "parent.jsonl")
	parentLines := `{"step_index":0,"source":"USER","type":"USER_INPUT","content":"## Allowed edit surfaces\n- src/auth/**"}` + "\n"
	if err := os.WriteFile(parentTranscript, []byte(parentLines), 0o600); err != nil {
		t.Fatal(err)
	}
	denyParent := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: parentTranscript},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "auth", "sign.js")}},
	})
	if denyParent.Decision != "deny" {
		t.Fatalf("expected parent session in full-delegation to remain denied even with Allowed edit surfaces in user prompt, got %+v", denyParent)
	}
}

func TestChildSessionStartInjectsHeadlessHygiene(t *testing.T) {
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/rate-limit.js","src/auth/rate-limit.test.js"]`)

	out := HandleSessionStart(CommonInput{Cwd: t.TempDir()})
	if len(out.InjectSteps) != 1 || out.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected child SessionStart to inject 1 system message, got %+v", out)
	}
	msg := out.InjectSteps[0].SystemMessage.SystemMessage
	for _, want := range []string{"gentle-ai-worker", "HEADLESS COMMAND HYGIENE", "Allowed edit surfaces", "src/auth/rate-limit.js"} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected %q in child SessionStart message: %s", want, msg)
		}
	}
}
