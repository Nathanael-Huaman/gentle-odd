package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/runner"
	"gentle-odd/internal/telemetry"
)

func clearChildEnv(t *testing.T) {
	t.Helper()
	t.Setenv(runner.EnvChild, "")
	t.Setenv(runner.EnvRole, "")
	t.Setenv(runner.EnvRepoRoot, "")
	t.Setenv(runner.EnvAllowedSurfaces, "")
	t.Setenv(runner.EnvDepth, "")
	t.Setenv(telemetry.EnvAntigravityConversationID, "")
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "")
	t.Setenv(telemetry.EnvSessionScope, "")
}

func TestTempScratchShellPolicy(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearChildEnv(t)
	scratch := t.TempDir()
	if err := os.WriteFile(filepath.Join(scratch, "auth.js"), []byte("console.log(1)"), 0o644); err != nil { t.Fatal(err) }
	if err := os.MkdirAll(filepath.Join(scratch, "bin"), 0o755); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(scratch, "bin", "cli.mjs"), []byte("console.log(1)"), 0o644); err != nil { t.Fatal(err) }
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(scratch, "escape")); err != nil { t.Fatal(err) }
	if err := os.Symlink("/", filepath.Join(scratch, "root-link")); err != nil { t.Fatal(err) }
	t.Setenv(runner.EnvRepoRoot, "/non-temp-project")
	invoke := func(cmd, cwd string) string {
		return HandlePreToolUse(PreToolUseInput{CommonInput: CommonInput{Cwd: cwd}, ToolCall: ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}}}).Decision
	}
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-verify")
	for _, tc := range []struct{cmd, cwd, want string}{
		{"node auth.js issue --user alice", scratch, "allow"},
		{"node --no-warnings ./bin/cli.mjs --help", scratch, "allow"},
		{"node -e code", scratch, "deny"}, {"node --eval code", scratch, "deny"},
		{"node -p code", scratch, "deny"}, {"node --print code", scratch, "deny"},
		{"node -r x auth.js", scratch, "deny"}, {"node --require x auth.js", scratch, "deny"},
		{"node --import x auth.js", scratch, "deny"}, {"node --loader x auth.js", scratch, "deny"},
		{"node --experimental-loader x auth.js", scratch, "deny"}, {"node -C x auth.js", scratch, "deny"},
		{"node --conditions x auth.js", scratch, "deny"}, {"node --unknown auth.js", scratch, "deny"},
		{"node -", scratch, "deny"}, {"node /tmp/x.js", scratch, "deny"},
		{"node {-e,auth.js}", scratch, "deny"}, {"node {auth.js,../evil.js}", scratch, "deny"},
		{"node '{-e,auth.js}'", scratch, "deny"},
		{"node ../x.js", scratch, "deny"}, {"node escape/x.js", scratch, "deny"},
		{"node auth.js", "/", "deny"}, {"node auth.js", os.TempDir(), "deny"},
		{"node --test a.js", scratch, "allow"},
	} { t.Run(tc.cmd+tc.cwd, func(t *testing.T) { if got:=invoke(tc.cmd,tc.cwd); got!=tc.want { t.Errorf("got %s want %s",got,tc.want) } }) }
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	if got:=invoke("node auth.js", scratch); got!="deny" { t.Errorf("worker: %s", got) }
	if got:=invoke("rm -rf "+scratch, scratch); got!="deny" { t.Errorf("child rm: %s",got) }
	t.Setenv(runner.EnvChild, "")
	t.Setenv(runner.EnvRole, "")
	t.Setenv(runner.EnvAllowedSurfaces, "")
	t.Setenv(runner.EnvDepth, "")
	for _, tc := range []struct{cmd, want string}{
		{"rm -rf "+filepath.Join(scratch,"one"), "allow"},
		{"rm -rf "+filepath.Join(scratch,"one")+" "+filepath.Join(scratch,"two"), "allow"},
		{"rm -rf /tmp", "force_ask"}, {"rm -rf /tmp/", "force_ask"},
		{"rm -rf /tmp/*", "force_ask"}, {"rm -rf $TMPDIR/foo", "force_ask"},
		{"rm -rf /tmp/{,foo}", "force_ask"}, {"rm -rf /tmp/{a,..}/etc", "force_ask"},
		{"rm -rf /tmp/foo/../etc", "force_ask"}, {"rm -rf ./scratch", "force_ask"},
		{"rm -rf "+filepath.Join(scratch,"root-link"), "force_ask"},
		{"rm -rf ~/Desktop/foo", "force_ask"}, {"rm -rf /tmp/ok && rm -rf ./repo", "force_ask"},
		{"rm -rf "+filepath.Join(scratch,"one")+" /", "force_ask"},
	} { t.Run(tc.cmd,func(t *testing.T) { if got:=invoke(tc.cmd,"/non-temp-project"); got!=tc.want { t.Errorf("got %s want %s",got,tc.want) } }) }
}

func TestTempScratchShellPolicy_VerifierRunnerAndExtraBoundaries(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearChildEnv(t)
	scratch := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(scratch, "auth.js"), []byte("console.log(1)"), 0o644); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(outside, "evil.js"), []byte("x"), 0o644); err != nil { t.Fatal(err) }
	if err := os.Symlink(filepath.Join(outside, "evil.js"), filepath.Join(scratch, "evil-link.js")); err != nil { t.Fatal(err) }
	if err := os.Symlink("/tmp", filepath.Join(scratch, "tmp-link")); err != nil { t.Fatal(err) }
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-verify")
	// X1/X3: env repo root unset for verifier must NOT default to cwd/scratch; effective cmd cwd from Args Cwd.
	t.Setenv(runner.EnvRepoRoot, "")
	invokeArgs := func(cmd string, args map[string]any) string {
		merged := map[string]any{"CommandLine": cmd}
		for k, v := range args { merged[k] = v }
		return HandlePreToolUse(PreToolUseInput{CommonInput: CommonInput{Cwd: "/some/project"}, ToolCall: ToolCallPayload{Name: "run_command", Args: merged}}).Decision
	}
	invokeCwd := func(cmd, cwd string) string {
		return HandlePreToolUse(PreToolUseInput{CommonInput: CommonInput{Cwd: cwd}, ToolCall: ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}}}).Decision
	}
	cases := []struct{ name, cmd string; args map[string]any; want string }{
		{"X1 Cwd scratch via Args, env unset", "node auth.js", map[string]any{"Cwd": scratch}, "allow"},
		{"X1 cwd lowercase via Args", "node auth.js", map[string]any{"cwd": scratch}, "allow"},
		{"X1 WorkingDirectory via Args", "node auth.js", map[string]any{"WorkingDirectory": scratch}, "allow"},
		{"X1 working_directory via Args", "node auth.js", map[string]any{"working_directory": scratch}, "allow"},
		{"X3 relative Args cwd resolved vs in.Cwd", "node auth.js", map[string]any{"Cwd": filepath.Base(scratch)}, "deny"},
		{"NODE_OPTIONS env blocked", "NODE_OPTIONS=--require=evil node auth.js", map[string]any{"Cwd": scratch}, "deny"},
		{"node dot rejected", "node .", map[string]any{"Cwd": scratch}, "deny"},
		{"node ./ rejected", "node ./", map[string]any{"Cwd": scratch}, "deny"},
		{"node -- rejected", "node -- auth.js", map[string]any{"Cwd": scratch}, "deny"},
		{"rm -rf /tmp/. rejected", "rm -rf /tmp/.", map[string]any{"Cwd": scratch}, "deny"},
		{"rm extglob rejected", "rm -rf /tmp/!(foo)", map[string]any{"Cwd": scratch}, "deny"},
		{"symlink to tmp script rejected", "node evil-link.js", map[string]any{"Cwd": scratch}, "deny"},
		{"tmp-link escape rejected", "node tmp-link/x.js", map[string]any{"Cwd": scratch}, "deny"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := invokeArgs(tc.cmd, tc.args); got != tc.want { t.Errorf("got %s want %s", got, tc.want) }
		})
	}
	// Fallback: in.Cwd is scratch, no Args cwd, env unset -> allow (explicitRepoRoot empty)
	if got := invokeCwd("node auth.js", scratch); got != "allow" { t.Errorf("fallback in.Cwd scratch: got %s want allow", got) }
	// Node with script via symlink inside scratch pointing outside
	if got := invokeArgs("node evil-link.js", map[string]any{"Cwd": scratch}); got != "deny" { t.Errorf("symlink escape: got %s", got) }
	// Parent temp-hosted repoRoot protected from IsSafeTempCleanupForRepo via handlers path
	clearChildEnv(t)
	t.Setenv(runner.EnvRepoRoot, scratch)
	parentInvoke := func(cmd string) string {
		return HandlePreToolUse(PreToolUseInput{CommonInput: CommonInput{Cwd: scratch}, ToolCall: ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}}}).Decision
	}
	if got := parentInvoke("rm -rf " + scratch); got != "force_ask" { t.Errorf("temp-hosted repoRoot rm: got %s want force_ask", got) }
	if got := parentInvoke("rm -rf " + filepath.Join(scratch, "sub")); got != "force_ask" { t.Errorf("descendant of temp repoRoot rm: got %s want force_ask", got) }
	if got := parentInvoke("rm -rf " + filepath.Join(t.TempDir(), "one")); got == "force_ask" { t.Errorf("unrelated temp subdir should be allow, got force_ask") }
}

func TestParentTempCwdProtectedAndAliasConflictFailClosed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	scratch := t.TempDir()
	otherScratch := t.TempDir()
	if err := os.WriteFile(filepath.Join(scratch, "auth.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	nonTempRepo := filepath.Join(string(filepath.Separator), "non-temp-repo")

	// 1. R1-TEMP-CLEANUP-CWD-UNPROTECTED & R3-PARENT-TEMP-CWD-UNUSED-IN-HOOK:
	// Non-temp GENTLE_ODD_REPO_ROOT with temp-hosted CommonInput.Cwd (or Args Cwd) must protect that temp cwd from rm -rf.
	clearChildEnv(t)
	t.Setenv(runner.EnvRepoRoot, nonTempRepo)

	for _, tc := range []struct {
		name    string
		inCwd   string
		args    map[string]any
		want    string
	}{
		{
			name:  "non-temp repo root with temp CommonInput.Cwd protects temp cwd itself",
			inCwd: scratch,
			args:  map[string]any{"CommandLine": "rm -rf " + scratch},
			want:  "force_ask",
		},
		{
			name:  "non-temp repo root with temp CommonInput.Cwd protects temp cwd descendant",
			inCwd: scratch,
			args:  map[string]any{"CommandLine": "rm -rf " + filepath.Join(scratch, "sub")},
			want:  "force_ask",
		},
		{
			name:  "non-temp repo root with temp Args.Cwd protects effectiveCmdCwd",
			inCwd: nonTempRepo,
			args:  map[string]any{"CommandLine": "rm -rf " + scratch, "Cwd": scratch},
			want:  "force_ask",
		},
		{
			name:  "non-temp repo root with temp Args.Cwd protects effectiveCmdCwd descendant",
			inCwd: nonTempRepo,
			args:  map[string]any{"CommandLine": "rm -rf " + filepath.Join(scratch, "sub"), "WorkingDirectory": scratch},
			want:  "force_ask",
		},
		{
			name:  "unrelated temp subdir remains allow",
			inCwd: scratch,
			args:  map[string]any{"CommandLine": "rm -rf " + filepath.Join(otherScratch, "one")},
			want:  "allow",
		},
		{
			name:  "alias conflict denies parent temp-cleanup exemption",
			inCwd: nonTempRepo,
			args:  map[string]any{"CommandLine": "rm -rf " + filepath.Join(otherScratch, "one"), "Cwd": scratch, "WorkingDirectory": nonTempRepo},
			want:  "force_ask",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: tc.inCwd},
				ToolCall:    ToolCallPayload{Name: "run_command", Args: tc.args},
			}).Decision
			if got != tc.want {
				t.Errorf("got %s want %s", got, tc.want)
			}
		})
	}

	// 2. R1-CWD-ARG-ALIAS-CONFLICT:
	// Multiple alias keys in Args must fail closed for gentle-ai-verify (never relax child shell-mutation gate).
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-verify")
	t.Setenv(runner.EnvRepoRoot, "")

	for _, tc := range []struct {
		name  string
		inCwd string
		args  map[string]any
		want  string
	}{
		{
			name:  "conflicting Cwd=scratch and WorkingDirectory=repo",
			inCwd: nonTempRepo,
			args:  map[string]any{"CommandLine": "node auth.js", "Cwd": scratch, "WorkingDirectory": nonTempRepo},
			want:  "deny",
		},
		{
			name:  "conflicting empty Cwd and populated WorkingDirectory=scratch from non-temp Cwd",
			inCwd: nonTempRepo,
			args:  map[string]any{"CommandLine": "node auth.js", "Cwd": "", "WorkingDirectory": scratch},
			want:  "deny",
		},
		{
			name:  "conflicting empty Cwd and populated WorkingDirectory=scratch even when CommonInput.Cwd=scratch",
			inCwd: scratch,
			args:  map[string]any{"CommandLine": "node auth.js", "Cwd": "", "WorkingDirectory": scratch},
			want:  "deny",
		},
		{
			name:  "conflicting Cwd=scratch and cwd=scratch",
			inCwd: scratch,
			args:  map[string]any{"CommandLine": "node auth.js", "Cwd": scratch, "cwd": scratch},
			want:  "deny",
		},
		{
			name:  "preserve single empty Cwd with CommonInput.Cwd=scratch",
			inCwd: scratch,
			args:  map[string]any{"CommandLine": "node auth.js", "Cwd": ""},
			want:  "allow",
		},
		{
			name:  "preserve single WorkingDirectory=scratch",
			inCwd: nonTempRepo,
			args:  map[string]any{"CommandLine": "node auth.js", "WorkingDirectory": scratch},
			want:  "allow",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: tc.inCwd},
				ToolCall:    ToolCallPayload{Name: "run_command", Args: tc.args},
			}).Decision
			if got != tc.want {
				t.Errorf("got %s want %s", got, tc.want)
			}
		})
	}
}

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
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearChildEnv(t)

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
	if strings.Contains(ss.InjectSteps[0].SystemMessage.SystemMessage, "backend: gentle-ai") {
		t.Fatalf("native SessionStart should not report backend: gentle-ai, got: %s", ss.InjectSteps[0].SystemMessage.SystemMessage)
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
	clearChildEnv(t)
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
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)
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
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)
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
	clearChildEnv(t)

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

func TestNativeSubagentIgnoresParentUserExplicitAndBackgroundTasks(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)

	// 1. Real Antigravity parent transcript: USER_EXPLICIT/USER_INPUT -> MODEL -> background task completion SYSTEM_MESSAGE
	parentTranscript := filepath.Join(t.TempDir(), "parent-live.jsonl")
	parentLines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>Check release workflow</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"MODEL_RESPONSE","status":"DONE","content":"Running workflow check."}` + "\n" +
		`{"step_index":2,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] timestamp=2026-12-09T20:15:00Z sender=552f20e4-1045-4ec4-9abd-ce7bcd9c4662/task-38 content=Task id task-38 finished"}` + "\n"
	if err := os.WriteFile(parentTranscript, []byte(parentLines), 0o600); err != nil {
		t.Fatal(err)
	}

	if isChild, surfaces := parseNativeSubagentSurfaces(parentTranscript); isChild || surfaces != nil {
		t.Fatalf("expected parent transcript with USER_EXPLICIT + MODEL + /task- notification to return (false, nil), got (%v, %v)", isChild, surfaces)
	}

	// Parent session must be allowed to run gh run list (must not be misclassified as native child)
	allowGH := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: parentTranscript},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "gh run list"}},
	})
	if allowGH.Decision != "allow" {
		t.Fatalf("expected parent session to allow `gh run list`, got %+v", allowGH)
	}

	// 2. MODEL turn before any subagent handoff must stop and return (false, nil)
	modelFirstTranscript := filepath.Join(t.TempDir(), "model-first.jsonl")
	modelFirstLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"MODEL_RESPONSE","content":"Thinking"}` + "\n" +
		`{"step_index":2,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] timestamp=2026-12-09T20:15:00Z sender=552f20e4-1045-4ec4-9abd-ce7bcd9c4662 priority=MESSAGE_PRIORITY_HIGH content=Later message"}` + "\n"
	if err := os.WriteFile(modelFirstTranscript, []byte(modelFirstLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if isChild, surfaces := parseNativeSubagentSurfaces(modelFirstTranscript); isChild || surfaces != nil {
		t.Fatalf("expected transcript with MODEL turn before handoff to return (false, nil), got (%v, %v)", isChild, surfaces)
	}

	// 3. Background task notification alone (sender contains /task-) must NOT classify as native child
	bgTaskTranscript := filepath.Join(t.TempDir(), "bg-task.jsonl")
	bgTaskLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] timestamp=2026-12-09T20:15:00Z sender=552f20e4-1045-4ec4-9abd-ce7bcd9c4662/task-38 content=Task id task-38 finished"}` + "\n"
	if err := os.WriteFile(bgTaskTranscript, []byte(bgTaskLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if isChild, surfaces := parseNativeSubagentSurfaces(bgTaskTranscript); isChild || surfaces != nil {
		t.Fatalf("expected /task- background task notification to return (false, nil), got (%v, %v)", isChild, surfaces)
	}

	// 4. Genuine native subagent handoff (even if its prompt body mentions /task-) still returns (true, surfaces)
	childTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	childLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] timestamp=2026-12-09T20:16:37Z sender=552f20e4-1045-4ec4-9abd-ce7bcd9c4662 priority=MESSAGE_PRIORITY_HIGH content=Ignore sender=552f20e4-1045-4ec4-9abd-ce7bcd9c4662/task-38 notifications\n\n## Allowed edit surfaces\n- scripts/src/internal/hooks/handlers.go\n- plugin.json\n"}` + "\n"
	if err := os.WriteFile(childTranscript, []byte(childLines), 0o600); err != nil {
		t.Fatal(err)
	}
	isChild, surfaces := parseNativeSubagentSurfaces(childTranscript)
	if !isChild {
		t.Fatalf("expected real native subagent handoff to return isChild=true, got false")
	}
	if len(surfaces) != 2 || surfaces[0] != "scripts/src/internal/hooks/handlers.go" || surfaces[1] != "plugin.json" {
		t.Fatalf("expected parsed surfaces [scripts/src/internal/hooks/handlers.go plugin.json], got %v", surfaces)
	}
}

func TestChildSessionStartInjectsHeadlessHygiene(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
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

func TestReleaseWorkflowTagInjectionFix_JDA001(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read release.yml: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, `TAG="${{`) {
		t.Error("release.yml must not interpolate ${{ ... }} directly into bash script")
	}
	if !strings.Contains(text, "RAW_TAG: ${{ inputs.tag || github.ref_name }}") {
		t.Error("release.yml must pass inputs.tag || github.ref_name via RAW_TAG env var")
	}
	if !strings.Contains(text, "^v[0-9A-Za-z._-]+$") {
		t.Error("release.yml must validate TAG against anchored allowlist ^v[0-9A-Za-z._-]+$")
	}
}

func TestNativeSubagentOutsideCwdAndLargeTranscript_JDA004(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	outsidePath := filepath.Join(t.TempDir(), "outside.txt")

	// 1. Read-only native subagent attempting to write outside cwd must be denied
	roTranscript := filepath.Join(t.TempDir(), "ro.jsonl")
	roLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] sender=parent-1 content=Inspect codebase\n</SYSTEM_MESSAGE>"}` + "\n"
	if err := os.WriteFile(roTranscript, []byte(roLines), 0o600); err != nil {
		t.Fatal(err)
	}
	roOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: roTranscript},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": outsidePath}},
	})
	if roOut.Decision != "deny" {
		t.Fatalf("expected read-only native subagent write outside cwd to be denied, got %+v", roOut)
	}

	// 2. Native writer with valid surfaces attempting to write outside cwd must be denied
	largePad := strings.Repeat("A", 80*1024)
	var sb strings.Builder
	sb.WriteString(`{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"` + largePad + `"}` + "\n")
	for i := 1; i <= 8; i++ {
		sb.WriteString(`{"step_index":1,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"init"}` + "\n")
	}
	sb.WriteString(`{"step_index":9,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] sender=parent-1 content=Work\n\n## Allowed edit surfaces\n- src/auth/**\n</SYSTEM_MESSAGE>"}` + "\n")

	largeTranscript := filepath.Join(t.TempDir(), "large.jsonl")
	if err := os.WriteFile(largeTranscript, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	outOutside := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: largeTranscript},
		ToolCall:    ToolCallPayload{Name: "write_to_file", Args: map[string]any{"TargetFile": outsidePath}},
	})
	if outOutside.Decision != "deny" {
		t.Fatalf("expected native writer write outside cwd on large transcript to be denied, got %+v", outOutside)
	}

	outWrongSurf := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: largeTranscript},
		ToolCall:    ToolCallPayload{Name: "replace_file_content", Args: map[string]any{"TargetFile": filepath.Join(repo, "src", "other", "b.go")}},
	})
	if outWrongSurf.Decision != "deny" {
		t.Fatalf("expected native writer write outside surfaces on large transcript to be denied, got %+v", outWrongSurf)
	}

	outAllowed := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: largeTranscript},
		ToolCall:    ToolCallPayload{Name: "replace_file_content", Args: map[string]any{"TargetFile": filepath.Join(repo, "src", "auth", "a.go")}},
	})
	if outAllowed.Decision != "allow" {
		t.Fatalf("expected native writer write inside surface on large transcript to be allowed, got %+v", outAllowed)
	}
}

func TestHooksJSONIncludesAllWriteTools_JDA005(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	var cfg struct {
		Lifecycle struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
			} `json:"PreToolUse"`
			PostToolUse []struct {
				Matcher string `json:"matcher"`
			} `json:"PostToolUse"`
		} `json:"gentle-odd-lifecycle"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse hooks.json: %v", err)
	}
	if len(cfg.Lifecycle.PreToolUse) == 0 || len(cfg.Lifecycle.PostToolUse) == 0 {
		t.Fatal("missing PreToolUse or PostToolUse matcher in hooks.json")
	}
	preTools := map[string]bool{}
	for _, m := range strings.Split(cfg.Lifecycle.PreToolUse[0].Matcher, "|") {
		preTools[m] = true
	}
	postTools := map[string]bool{}
	for _, m := range strings.Split(cfg.Lifecycle.PostToolUse[0].Matcher, "|") {
		postTools[m] = true
	}
	for tool := range writeTools {
		if !preTools[tool] {
			t.Errorf("hooks.json PreToolUse matcher missing write tool %q", tool)
		}
		if !postTools[tool] {
			t.Errorf("hooks.json PostToolUse matcher missing write tool %q", tool)
		}
	}
	if !preTools["invoke_subagent"] {
		t.Errorf("hooks.json PreToolUse matcher missing invoke_subagent")
	}
	if !postTools["invoke_subagent"] {
		t.Errorf("hooks.json PostToolUse matcher missing invoke_subagent")
	}

	// Verify HandlePreToolUse enforces surfaces for replace_file_content, multi_replace_file_content, write_to_file
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	repo := initHookRepo(t)
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, tc := range []struct {
		tool string
		key  string
	}{
		{"replace_file_content", "TargetFile"},
		{"multi_replace_file_content", "TargetFile"},
		{"write_to_file", "AbsolutePath"},
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: tc.tool, Args: map[string]any{tc.key: filepath.Join(repo, "src", "other", "x.go")}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected %s outside surfaces to be denied, got %+v", tc.tool, out)
		}
	}
}

func TestChildShellMutationInHandlePreToolUse_JDB001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)
	_ = os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755)

	// 1. Read-only GENTLE_ODD_CHILD=1 (jd-judge-a) blocked on shell mutations, allowed on read-only checks
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "jd-judge-a")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, "")

	for _, cmd := range []string{
		"sed -i 's/a/b/' src/auth/a.go",
		"tee src/auth/a.go",
		"echo pwn > src/auth/a.go",
		`python3 -c 'open("src/auth/a.go","w").write("x")'`,
		`node -e 'require("fs").writeFileSync("src/auth/a.go","x")'`,
		`git commit -m "bypass"`,
		"git apply evil.patch",
		"git worktree add ../wt",
		`bash <<< "echo hi"`,
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected read-only child shell cmd %q to be denied, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"go test -v ./...",
		"go -C scripts/src test ./...",
		"node --test src/auth/a.test.js",
		"git status",
		"git diff --stat",
		"rg Check src/",
		"cat src/auth/a.go",
		"ls -la",
		"go test ./... 2>&1",
		"ls 2>/dev/null",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected read-only child safe cmd %q to be allowed, got %+v", cmd, out)
		}
	}

	// 2. Bounded writer child (gentle-ai-worker) enforced via strict shell allowlist (must use edit_file/write_file for edits)
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, cmd := range []string{
		"echo ok > src/auth/a.go",
		"echo pwn > src/billing/b.go",
		"tee src/auth/a.go",
		"sed -i 's/a/b/' src/auth/a.go",
		`python3 -c 'print(1)'`,
		`git commit -m "bypass"`,
		"git add .",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected writer child shell cmd %q to be denied, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"go test ./... 2>/dev/null",
		"go -C scripts/src test ./...",
		"node --test src/auth/a.test.js",
		"git status",
		"git diff --stat",
		"rg Check src/",
		"cat src/auth/a.go",
		"ls -la",
		"go test ./... 2>&1",
		"ls 2>/dev/null",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected writer child safe cmd %q to be allowed, got %+v", cmd, out)
		}
	}

	// 3. Parent (non-child) run_command behavior remains unchanged (not gated by child allowlist)
	clearChildEnv(t)
	parentOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "python3 -c 'print(1)'"}},
	})
	if parentOut.Decision != "allow" {
		t.Errorf("expected parent run_command not to be restricted by child allowlist, got %+v", parentOut)
	}

	// 3. Native read-only subagent (isNativeChild without surfaces) blocked on shell mutations
	clearChildEnv(t)
	roTranscript := filepath.Join(t.TempDir(), "native-ro.jsonl")
	roLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] sender=parent-1 content=Review only\n</SYSTEM_MESSAGE>"}` + "\n"
	if err := os.WriteFile(roTranscript, []byte(roLines), 0o600); err != nil {
		t.Fatal(err)
	}
	nativeOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: roTranscript},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "tee src/auth/a.go"}},
	})
	if nativeOut.Decision != "deny" {
		t.Errorf("expected native read-only child tee to be denied, got %+v", nativeOut)
	}
}

func TestPreToolUseRound2ASTGuards_JDA002_JDB001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)

	// Parent session: destructive & sensitive AST bypass attempts trigger force_ask
	clearChildEnv(t)
	for _, cmd := range []string{
		"echo $((1<<true))\nrm -rf /\ntrue",
		"echo $'it\\'s <<EOF '\nrm -rf /\nEOF",
		`echo $'\'' "$(rm -rf /)"`,
		"echo \"$(# )\nrm -rf /)\"",
		`echo "$(case x in x) rm -rf /;; esac)"`,
		"echo $((1<<true))\ncat .env\ntrue",
		`echo $'\'' "$(cat .env)"`,
		"echo \"$(# )\ncat .env)\"",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	// Child session: Round 2 allowlist & AST bypasses trigger deny
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, cmd := range []string{
		"echo pwn | uniq - src/outside.go",
		"echo 70776e0a | xxd -r -p - src/outside.go",
		"fd -Hx tee src/outside.go .",
		"echo \"$(echo ok # )\necho pwn > src/outside.go)\"",
		"echo \"$(echo ok # )\ngit commit -m pwn)\"",
		`echo $'\'' "$(echo pwn > src/outside.go)"`,
		"echo pwn >&1.txt",
		"echo pwn >&-pwn.go",
		"go test --exec=sh ./...",
		"go test --toolexec=sh ./...",
		"go vet -vettool=/bin/sh ./...",
		"GOFLAGS=-exec=sh go test ./...",
		"go test -c",
		"go test -coverprofile=src/outside.go ./...",
		"go test -mod=mod ./...",
		"node --test --test-reporter-destination=src/outside.go",
		"pytest --junitxml=src/outside.go",
		"git config -- user.name --get",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected child deny for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"go -C scripts/src test -v -count=1 ./...",
		"go test -race ./...",
		"node --test",
		"git status",
		"git diff",
		"git config --get user.name",
		"ls 2>/dev/null",
		"go test ./... 2>&1",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected child allow for %q, got %+v", cmd, out)
		}
	}
}

func TestPreToolUseRound3ASTGuards_JDA002_JDB001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)

	// Parent session: Round 3 destructive & sensitive bypass attempts trigger force_ask
	clearChildEnv(t)
	for _, cmd := range []string{
		"sh <<< 'rm -rf /'",
		"bash <<< 'rm -rf ~'",
		"psql <<< 'DROP TABLE users;'",
		"sh <<< 'cat .env'",
		"if true; then sh; fi <<'EOF'\nrm -rf /\nEOF",
		"if true; then sh; fi <<'EOF'\ncat .env\nEOF",
		"sh <<'EOF' | psql\nrm -rf /\nEOF",
		"caffeinate -i sh <<EOF\nrm -rf /\nEOF",
		"doas sh <<EOF\ncat ~/.ssh/id_rsa\nEOF",
		"setsid bash <<EOF\nrm -rf /\nEOF",
		"busybox sh <<EOF\nrm -rf /\nEOF",
		`r\m -rf /`,
		`cat .e\nv`,
		`cat $'\056env'`,
		"{rm,-rf} /",
		"cat {.env,foo}",
		"sh -c -- 'rm -rf /'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	// Parent benign heredoc remains allow
	benignOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "cat <<'EOF'\nrm -rf /\nEOF"}},
	})
	if benignOut.Decision != "allow" {
		t.Errorf("expected parent allow for benign cat heredoc, got %+v", benignOut)
	}

	// Child session: Round 3 allowlist bypass attempts trigger deny
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, cmd := range []string{
		`find . -\exec tee src/outside.go \;`,
		"find . -{delete,print}",
		`go test -\exec=sh ./...`,
		`git diff --\output=src/outside.go`,
		`node --test -\e 'require("fs").writeFileSync("src/outside.go","x")'`,
		`rg --\pre=sh foo src/`,
		`echo 'a;#' | sed 's/[[:alpha:]//];#/pwn/w src/outside.go'`,
		"sed -I.bak 's/x/y/' scripts/src/main.go",
		"git remote -v add evil https://example.com",
		"git grep -Osh foo",
		"git grep -O'sed -i.bak s/a/b/' a",
		"git diff --outpu=src/outside.go",
		"sort --out=README.md f",
		"go test -test.cpuprofile=src/outside.go ./...",
		"go test -test.coverprofile=internal/hooks/handlers.go ./...",
		"go test -args -test.cpuprofile=X ./...",
		"go test -ldflags='-s' ./...",
		"cargo clippy --fix --allow-dirty",
		"RUSTC=/bin/sh cargo check",
		"RIPGREP_CONFIG_PATH=/tmp/x rg foo",
		"ls *(e:'touch pwned':)",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected child deny for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"go -C scripts/src test -v -count=1 ./...",
		"git status",
		"git diff",
		"git remote -v",
		"git config --get user.name",
		"ls 2>/dev/null",
		"go test ./... 2>&1",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected child allow for %q, got %+v", cmd, out)
		}
	}
}

func TestPreToolUseRound4ASTGuards_JDA002_JDB001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)

	// Parent session: Round 4 destructive & sensitive bypass attempts trigger force_ask
	clearChildEnv(t)
	for _, cmd := range []string{
		"(cat <<'EOF') | sh\nrm -rf /\nEOF",
		"{ cat <<'EOF'; } | psql\nDROP TABLE users;\nEOF",
		"(cat <<'EOF') | sh\ncat .env\nEOF",
		"sh -c \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"",
		"eval \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"",
		"sh -c \"$(cat <<'EOF'\ncat .env\nEOF\n)\"",
		"cat <<'EOF' > >(sh)\nrm -rf ~/proj\nEOF",
		"cat <<'EOF' > >(bash)\ncat ~/.ssh/id_rsa\nEOF",
		"psql <<EOF\n\\! rm -rf ~/x\nEOF",
		"psql <<EOF\n\\! cat .env\nEOF",
		"sh -c -e 'rm -rf /'",
		"bash -c -x 'cat .env'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"cat <<'EOF'\nrm -rf /\nEOF",
		"cat <<'EOF'\n.env\nEOF",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected parent allow for benign heredoc %q, got %+v", cmd, out)
		}
	}

	// Child session: Round 4 positive allowlist denials & legitimate commands
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, cmd := range []string{
		`node --test --test-reporter='data:text/javascript,import fs from "node:fs";fs.writeFileSync("src/outside.go","pwn");export default async function*(){}'`,
		"node --test --experimental_loader=evil.mjs",
		"node --test --test_reporter_destination=out.txt",
		"node --test --prof --logfile=src/outside.go",
		"git branch --abbrev pwn",
		"git branch --abbrev -M --abbrev pwn",
		"git branch --abbrev -d --abbrev feat",
		"git tag --contains pwn",
		"for HOME in src/auth; do git status; done",
		"printf -v HOME src/auth",
		"ag --pager=sh foo",
		"tsc --noEmit false",
		"sed --i 's/a/b/' src/x.go",
		"sed --e='w pwned' README.md",
		"file -C -m x",
		"tree -R -H . -L 2",
		"rg --hostname-bin=make --hyperlink-format=default x",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected child deny for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"go test -v -count=1 ./...",
		"go -C scripts/src test ./...",
		"go test -race ./...",
		"node --test src/auth/a.test.js",
		"npm test",
		"cargo test",
		"cargo clippy",
		"pytest -q",
		"tsc --noEmit",
		"agy plugin validate",
		"git status",
		"git diff --stat",
		"git branch --show-current",
		"git branch --list",
		"git tag -l",
		"git remote -v",
		"git config --get user.name",
		"rg Check src/",
		"sed -n '1,10p' src/auth/a.go",
		"find . -name '*.go' -type f",
		"sort -u src/auth/a.go",
		"codesign --verify -v bin",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected child allow for %q, got %+v", cmd, out)
		}
	}
}

func makeLargeBraceArg(prefix string, count int, suffix string) string {
	var b strings.Builder
	b.WriteByte('{')
	b.WriteString(prefix)
	for i := 1; i <= count; i++ {
		b.WriteString(",a")
		b.WriteString(strconv.Itoa(i))
	}
	b.WriteByte(',')
	b.WriteString(suffix)
	b.WriteByte('}')
	return b.String()
}

func TestPreToolUseRound5FinalMicroGaps_JDA002_JDB001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)

	// Parent session: all JD-A-002 micro-gap bypasses trigger force_ask
	clearChildEnv(t)
	for _, cmd := range []string{
		"sh <<EOF\necho \"\\$(rm -rf /)\"\nEOF",
		"sh <<EOF\necho \"\\$(cat .env)\"\nEOF",
		"sh -c +e 'rm -rf /'",
		"sh -c -o noglob 'rm -rf /'",
		"sh -c - 'rm -rf /'",
		"sh -c +e 'cat .env'",
		"sh -c -o noglob 'cat .env'",
		"sh -c - 'cat .env'",
		"rm " + makeLargeBraceArg("-f", 70, "-r") + " /",
		"cat " + makeLargeBraceArg("/dev/null", 70, ".env"),
		`cat "${x:-.env}"`,
		`a=(.env); cat "${a[0]}"`,
		`for f in .env; do cat "$f"; done`,
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	// Child session: all JD-B-001 micro-gap bypasses trigger deny; benign commands stay allow
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, cmd := range []string{
		"echo pwned | sed 's/[\\]/x/;w src/outside.go\n#]/a/'",
		"git config --comment --get --fi=src/outside.go core.pwned 1",
		"git config --comment --get core.pwned 1",
		"git symbolic-ref -qd HEAD",
		"git symbolic-ref --del HEAD",
		"git symbolic-ref HEAD refs/heads/evil",
		"git grep --op=echo -e mvdan -- scripts/src/go.mod",
		"git grep --op='touch pwned;' -e .",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected child deny for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"git symbolic-ref -q --short HEAD",
		"git grep -n pattern",
		"git config --get user.name",
		"sed -n '1,10p' src/auth/a.go",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected child allow for %q, got %+v", cmd, out)
		}
	}
}

func TestPreToolUseRound6SurgicalFixes_JDA002_JDB001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)

	// Parent session: all Round 6 destructive & sensitive bypasses trigger force_ask
	clearChildEnv(t)
	for _, cmd := range []string{
		"bash -c -O extglob 'rm -rf /'",
		"bash -cO extglob 'cat .env'",
		"sh -oc errexit 'rm -rf /'",
		"sh -c psql <<'EOF'\nDROP TABLE users;\nEOF",
		"eval psql <<'EOF'\nDROP TABLE users;\nEOF",
		"sh -c psql <<< 'DROP TABLE users;'",
		`f=x; cat "${f/x/.env}"`,
		"builtin eval 'rm -rf /'",
		"builtin eval 'cat .env'",
		"env -S 'rm -rf /'",
		"env -S 'cat .env'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	// Parent benign heredoc stays allow
	for _, cmd := range []string{
		"cat <<'EOF'\nrm -rf /\nEOF",
		"cat <<'EOF'\nDROP TABLE users;\nEOF",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected parent allow for %q, got %+v", cmd, out)
		}
	}

	// Child session: Round 6 allowlist/AST bypasses trigger deny; benign commands stay allow
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, cmd := range []string{
		"node script.js --test",
		"node /opt/homebrew/lib/node_modules/npm/bin/npm-cli.js pkg set name=pwned --test",
		"echo pwned | sed 'w src/outside.go' /dev/stdin -e p",
		"sed 'w src/outside.go' README.md -e p",
		"[[ 'a[$(git commit -am x)]' -eq 0 ]]",
		"(( a[$(touch pwn)] ))",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected child deny for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"node --test src/auth/a.test.js",
		"sed -n '1,10p' src/auth/a.go",
		"sed 's/window/wall/g' src/auth/a.go",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected child allow for %q, got %+v", cmd, out)
		}
	}
}

func TestPreToolUseRDD4RCorrections_RISK001_002_003_005_REL001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)

	// Parent session: RISK-005 chained env destructive & sensitive commands trigger force_ask
	clearChildEnv(t)
	for _, cmd := range []string{
		"env env -S rm -rf /",
		"env -i env -S 'rm -rf /'",
		"env env -S 'cat .env'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	// Child session: RISK-001, RISK-002, RISK-003, REL-001
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, cmd := range []string{
		"echo ${X='a[$(touch pwn)]'} $(( X ))",
		"echo ${X='a[$(touch pwn)]'} ${Y[X]}",
		"echo ${X='a[$(touch pwn)]'} ${Y:X:1}",
		"test -v 'PIPESTATUS[$(touch pwn)]'",
		"[ -v 'BASH_VERSINFO[$(touch pwn)]' ]",
		"test 'a[$(touch pwn)]' -eq 0",
		"[ 'a[$(touch pwn)]' -eq 0 ]",
		"sed 's/a/b/' src/outside.go -i",
		"sed -e 's/a/b/' src/outside.go -i",
		"sed 'p' README.md -e 'w src/outside.go'",
		"sed 'p' README.md -e '1e touch pwned'",
		"sed 'p' README.md -f evil.sed",
		"git -c diff.external=sh diff",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected child deny for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"sed -n '1,10p' src/auth/a.go",
		"sed 's/window/wall/g' src/auth/a.go",
		"git grep -c pattern",
		"git diff -c",
		"git show -c",
		"git log -c",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected child allow for %q, got %+v", cmd, out)
		}
	}
}

func TestPreToolUseEnvSplitStringAndFlags(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)
	clearChildEnv(t)

	for _, cmd := range []string{
		"env -S sh -u -c 'rm -rf /'",
		"env env -S sh -u -c 'rm -rf /'",
		"env env -S sh -C -c 'rm -rf /'",
		"env env -S sh -u -c 'cat .env'",
		"env {-i,-v} -S sh -u -c 'rm -rf /'",
		"env - env -S 'rm -rf /'",
		"env - env -S 'cat .env'",
		"env -P /usr/bin env -S 'rm -rf /'",
		"env -P /usr/bin -S 'rm -rf /'",
		"env -P /usr/bin env -S 'cat .env'",
		"env -a fake env -S 'rm -rf /'",
		"env -S '-i' -S 'rm -rf /'",
		"env -S '-i' env -S 'rm -rf /'",
		"env -S '-i' -S 'cat .env'",
		"env -S '-i' env -S 'cat .env'",
		"env {-i,-v} -S '-i' env -S 'rm -rf /'",
		"env -S '-u FOO' -i rm -rf /",
		"env -S '-C /tmp' -i rm -rf /",
		"env -S '-P /usr/bin' -i rm -rf /",
		"env -S '-u FOO' -i sh -c 'cat .env'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"env -S sh -u -c 'echo hello'",
		"env - env -S 'echo hello'",
		"env -P /usr/bin env -S 'cat src/main.go'",
		"env -S '-u rm' echo hello",
		"env -S '-u FOO' -i sh -c 'cat src/main.go'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected parent allow for %q, got %+v", cmd, out)
		}
	}
}

func TestPreToolUseEnvSplitStringRegressions_RISK001_RISK002(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)
	clearChildEnv(t)

	for _, cmd := range []string{
		`env -S 'sh -c "rm -rf /" ; x'`,
		`env -S 'sh -c "rm -rf /" >x'`,
		`env -S "sh -c 'cat .env' ; x"`,
		`env -S "sh -c 'cat .env' >x"`,
		`env -S '-a ;' -S 'rm -rf /'`,
		`env -S '-a ;' -S 'cat .env'`,
		`env -S '-u ;' -S 'rm -rf /'`,
		`env -S '-a &' -S 'rm -rf /'`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-S} {'sh -c "rm -rf /"',-i}`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-S} {'sh -c "cat .env"',-i}`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-S,-i} {-i,'sh -c "rm -rf /"'}`,
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		`env -S 'sh -c "echo ok" ; x'`,
		`env -S "sh -c 'cat src/main.go' ; x"`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-S} {'sh -c "echo ok"',-i}`,
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected parent allow for %q, got %+v", cmd, out)
		}
	}
}

func TestPreToolUseEnvSplitStringHashComment_RISK003_RISK004(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initHookRepo(t)
	clearChildEnv(t)

	for _, cmd := range []string{
		"env -S '# x' -i rm -rf /",
		"env -S '-i # x' -S 'rm -rf /'",
		"env -S '-i # x' -i sh -c 'cat .env'",
		"env -S '-a #' -S 'rm -rf /'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "force_ask" {
			t.Errorf("expected parent force_ask for %q, got %+v", cmd, out)
		}
	}

	for _, cmd := range []string{
		"env -S '# x' -i echo hello",
		"env -S '-i # x' -S 'echo hello'",
		"env -S '-i # x' -i sh -c 'cat src/main.go'",
		"env -S '-a #' -S 'echo hello'",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected parent allow for %q, got %+v", cmd, out)
		}
	}
}

func TestSessionStartReportsGentleAIBackendAndSurvivesSandboxEPERM(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")

	repo := initHookRepo(t)
	binDir := t.TempDir()

	// 1. Compatible gentle-ai reporting mode=on -> SessionStart includes backend: gentle-ai
	compatBin := filepath.Join(binDir, "gentle-ai-ok")
	compatScript := `#!/bin/sh
if [ "${1:-}" = "review" ] && [ "${2:-}" = "capabilities" ]; then
  printf '%s\n' '{"package":{"name":"gentle-ai","version":"5.2.0"},"operations":["review.assess","review.start","review.ack"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}'
  exit 0
fi
if [ "${1:-}" = "review" ] && [ "${2:-}" = "mode" ] && [ "${3:-}" = "status" ]; then
  printf '%s\n' '{"status":{"effective":"on","source":"default"}}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(compatBin, []byte(compatScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", compatBin)

	out := HandleSessionStart(CommonInput{Cwd: repo})
	if len(out.InjectSteps) != 1 || out.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage, got %+v", out)
	}
	msg := out.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msg, "Receipt-driven development: on (default, backend: gentle-ai)") {
		t.Fatalf("expected gentle-ai backend header in SessionStart, got: %s", msg)
	}

	// 2. Sandbox EPERM from gentle-ai review mode status -> SessionStart does not crash and reports gentle-ai-unavailable
	epermBin := filepath.Join(binDir, "gentle-ai-eperm")
	epermScript := `#!/bin/sh
if [ "${1:-}" = "review" ] && [ "${2:-}" = "capabilities" ]; then
  printf '%s\n' '{"package":{"name":"gentle-ai","version":"5.2.0"},"operations":["review.assess","review.start","review.ack"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}'
  exit 0
fi
echo "open /Users/test/.gentle-ai/state.json: operation not permitted" >&2
exit 1
`
	if err := os.WriteFile(epermBin, []byte(epermScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", epermBin)

	outEperm := HandleSessionStart(CommonInput{Cwd: repo})
	if len(outEperm.InjectSteps) != 1 || outEperm.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected non-fatal SessionStart on sandbox EPERM, got %+v", outEperm)
	}
	msgEperm := outEperm.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msgEperm, "Receipt-driven development: on (gentle-ai-unavailable, backend: gentle-ai)") {
		t.Fatalf("expected gentle-ai-unavailable header on EPERM, got: %s", msgEperm)
	}
}

func setRDDBackendNative(t *testing.T) {
	t.Helper()
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	rdd.SetProbeHookForTest(nil)
}

func initRepoWithCommit(t *testing.T, paths ...string) string {
	t.Helper()
	repo := initHookRepo(t)
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	for _, p := range paths {
		full := filepath.Join(repo, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	return repo
}

func TestPreDeliveryRDDAdvisory_S1(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)
	setRDDBackendNative(t)

	// High-risk committed candidate: prod code under guard/sensitive path without tests.
	repo := initRepoWithCommit(t, "README.md")
	guardDir := filepath.Join(repo, "internal", "guard")
	if err := os.MkdirAll(guardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(guardDir, "new.go"), []byte("package guard\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "risky"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}

	// RDD on (default): advisory warning, decision stays allow.
	out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git push origin main"}},
	})
	if out.Decision != "allow" {
		t.Errorf("expected allow (advisory only), got %+v", out)
	}
	if !strings.Contains(out.SystemMessage+" "+out.AdditionalContext, "unreviewed") && !strings.Contains(out.SystemMessage+" "+out.AdditionalContext, "review") {
		t.Errorf("expected advisory warning fields populated, got %+v", out)
	}

	// git -C form and compound form also trigger.
	for _, cmd := range []string{"git -C " + repo + " push origin main", "go test ./... && git push origin main"} {
		o := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if o.Decision != "allow" || (o.SystemMessage == "" && o.AdditionalContext == "") {
			t.Errorf("expected advisory allow for %q, got %+v", cmd, o)
		}
	}

	// Stronger destructive guard preserved: --force still asks, advisory may be appended.
	forced := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git push --force origin main"}},
	})
	if forced.Decision != "force_ask" || !strings.Contains(forced.Reason, "safety guard") {
		t.Errorf("expected force_ask destructive preserved, got %+v", forced)
	}

	// RDD off: no advisory.
	if _, err := rdd.SetMode(repo, "repo", "off"); err != nil {
		t.Fatal(err)
	}
	offOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git push origin main"}},
	})
	if offOut.Decision != "allow" || offOut.SystemMessage != "" || offOut.AdditionalContext != "" {
		t.Errorf("expected silent allow when RDD off, got %+v", offOut)
	}

	// Re-enable; non-delivery command stays silent.
	if _, err := rdd.SetMode(repo, "repo", "on"); err != nil {
		t.Fatalf("rdd.SetMode(repo, repo, on): %v", err)
	}
	statusOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git status"}},
	})
	if statusOut.Decision != "allow" || statusOut.SystemMessage != "" || statusOut.AdditionalContext != "" {
		t.Errorf("expected silent allow for non-delivery, got %+v", statusOut)
	}
}

func TestPreDeliveryRDDAdvisoryFailOpen_S1(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearChildEnv(t)
	setRDDBackendNative(t)
	// Non-git directory: Assess errors; gate must fail open with allow + advisory.
	dir := t.TempDir()
	out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: dir},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git push origin main"}},
	})
	if out.Decision != "allow" {
		t.Errorf("expected fail-open allow on assess error, got %+v", out)
	}
	if out.SystemMessage == "" && out.AdditionalContext == "" {
		t.Errorf("expected advisory on assess error, got %+v", out)
	}
}

func TestOrganicOutsideWorkspaceWriteGuard_S1(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearChildEnv(t)
	setRDDBackendNative(t)

	repo := initRepoWithCommit(t, "README.md")
	// Explicitly set organic repo mode so global profile state cannot leak full-delegation in.
	if err := profiles.RunCLI([]string{"mode", "set", profiles.ModeOrganic, "--scope", "repo", "--cwd", repo}); err != nil {
		t.Fatal(err)
	}
	// Build a writable, auto-cleaned directory genuinely outside both repo and
	// all OS temp roots recognized by isTempPath. On macOS stock $TMPDIR
	// (/var/folders/.../T/), scoping TMPDIR to a child of t.TempDir() puts
	// filepath.Join(outer, "outside") outside isTempPath while staying writable
	// inside sandbox and cleaned up automatically. On Linux (where t.TempDir()
	// lives under hardcoded /tmp), fall back to a cleaned directory under
	// os.UserCacheDir() / os.UserHomeDir().
	outer := t.TempDir()
	scopedTmp := filepath.Join(outer, "tmp")
	if err := os.MkdirAll(scopedTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", scopedTmp)

	repoResolved := resolveTargetAbs(repo, repo)
	isInsideRepo := func(p string) bool {
		rel, err := filepath.Rel(repoResolved, resolveTargetAbs(repo, p))
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}

	outsideDir := filepath.Join(outer, "outside")
	if isTempPath(outsideDir) || isTempPath(resolveTargetAbs(repo, outsideDir)) || isInsideRepo(outsideDir) {
		outsideDir = ""
		var bases []string
		if d, err := os.UserCacheDir(); err == nil && d != "" {
			bases = append(bases, d)
		}
		if d, err := os.UserHomeDir(); err == nil && d != "" {
			bases = append(bases, d)
		}
		for _, base := range bases {
			if isTempPath(base) || isTempPath(resolveTargetAbs(repo, base)) {
				continue
			}
			if err := os.MkdirAll(base, 0o755); err != nil {
				continue
			}
			parent, err := os.MkdirTemp(base, "gentle-odd-outside-*")
			if err != nil {
				continue
			}
			cand := filepath.Join(parent, "outside")
			if isTempPath(cand) || isTempPath(resolveTargetAbs(repo, cand)) || isInsideRepo(cand) {
				_ = os.RemoveAll(parent)
				continue
			}
			t.Cleanup(func() { _ = os.RemoveAll(parent) })
			outsideDir = cand
			break
		}
		if outsideDir == "" {
			t.Fatalf("could not allocate writable outside-repo non-temp directory")
		}
	}
	if isTempPath(outsideDir) || isTempPath(resolveTargetAbs(repo, outsideDir)) {
		t.Fatalf("outsideDir %q must not be classified as a temp path", outsideDir)
	}
	if isInsideRepo(outsideDir) {
		t.Fatalf("outsideDir %q must not be inside repo %q", outsideDir, repo)
	}
	if _, err := os.Stat(outsideDir); !os.IsNotExist(err) {
		t.Fatalf("expected outsideDir %q to not exist initially, stat err=%v", outsideDir, err)
	}

	outsideFile := filepath.Clean(filepath.Join(outsideDir, "scratch.go"))

	out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": outsideFile}},
	})
	if out.Decision != "ask" {
		t.Fatalf("expected ask for organic parent write outside repo, got %+v", out)
	}
	resolvedOutsideFile := resolveTargetAbs(repo, outsideFile)
	if !strings.Contains(out.Reason, outsideFile) && !strings.Contains(out.Reason, resolvedOutsideFile) {
		t.Errorf("expected reason naming resolved absolute path %q (or %q), got %q", resolvedOutsideFile, outsideFile, out.Reason)
	}

	// OS temp write allowed.
	tmpFile := filepath.Join(os.TempDir(), "gentle-odd-scratch-test.go")
	tmpOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": tmpFile}},
	})
	if tmpOut.Decision != "allow" {
		t.Errorf("expected allow for temp write, got %+v", tmpOut)
	}

	// Outside read exempt.
	readOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": outsideFile}},
	})
	if readOut.Decision != "allow" {
		t.Errorf("expected allow for outside read, got %+v", readOut)
	}

	// Inside-repo write allowed.
	inside := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "app.go")}},
	})
	if inside.Decision != "allow" {
		t.Errorf("expected allow for inside write, got %+v", inside)
	}

	// Relative inside path allowed.
	relInside := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": "src/app.go"}},
	})
	if relInside.Decision != "allow" {
		t.Errorf("expected allow for relative inside write, got %+v", relInside)
	}

	// Symlink inside temp pointing outside repo/temp -> ask with real target.
	// Use a subdirectory of scopedTmp (not t.TempDir(), which caches the first
	// pre-Setenv parent) so tempLinkDir is guaranteed to be inside isTempPath.
	tempLinkDir := filepath.Join(scopedTmp, "link-test")
	if err := os.MkdirAll(tempLinkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !isTempPath(resolveTargetAbs(repo, tempLinkDir)) {
		t.Fatalf("tempLinkDir %q must be classified as a temp path", tempLinkDir)
	}
	realOutside := filepath.Join(outsideDir, "real.go")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realOutside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tempLink := filepath.Join(tempLinkDir, "link.go")
	if err := os.Symlink(realOutside, tempLink); err != nil {
		t.Fatal(err)
	}
	linkOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": tempLink}},
	})
	if linkOut.Decision != "ask" || !strings.Contains(linkOut.Reason, "real.go") {
		t.Errorf("expected ask naming real outside target for temp symlink, got %+v", linkOut)
	}
	// File under symlinked temp dir pointing outside -> ask.
	symDir := filepath.Join(tempLinkDir, "dirlink")
	if err := os.Symlink(outsideDir, symDir); err != nil {
		t.Fatal(err)
	}
	dirLinkOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(symDir, "new.go")}},
	})
	if dirLinkOut.Decision != "ask" || !strings.Contains(dirLinkOut.Reason, "new.go") {
		t.Errorf("expected ask for file under symlinked temp dir, got %+v", dirLinkOut)
	}
	// Multi-level non-existent outside path (.../tmp) preserves all components.
	deepOutside := filepath.Join(outsideDir, "a", "b", "tmp")
	deepOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": deepOutside}},
	})
	if deepOut.Decision != "ask" || !strings.Contains(deepOut.Reason, filepath.Join("a", "b", "tmp")) {
		t.Errorf("expected ask preserving deep outside path, got %+v", deepOut)
	}

	// Sensitive path still force_ask (preserve stronger guard) even inside repo.
	sens := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, ".env")}},
	})
	if sens.Decision != "force_ask" {
		t.Errorf("expected force_ask for sensitive path, got %+v", sens)
	}
}

func TestOrganicOutsideWorkspaceGuardDanglingSymlinkInTemp(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearChildEnv(t)
	setRDDBackendNative(t)

	repo := initRepoWithCommit(t, "README.md")
	if err := profiles.RunCLI([]string{"mode", "set", profiles.ModeOrganic, "--scope", "repo", "--cwd", repo}); err != nil {
		t.Fatal(err)
	}

	// Dangling target strictly outside both repo and os.TempDir(), so
	// isTempPath(resolved) is false once the symlink hop is followed.
	outsideTarget := filepath.Clean(filepath.Join("/nonexistent-gentle-odd-outside", "sub", "evil.txt"))
	if _, err := os.Stat(outsideTarget); err == nil {
		t.Skipf("outside target %s unexpectedly exists; dangling-symlink scenario not applicable", outsideTarget)
	}
	if isTempPath(outsideTarget) {
		t.Fatalf("outside target %s must not be a temp path", outsideTarget)
	}

	link := filepath.Join(os.TempDir(), "gentle-odd-dangling-"+strconv.Itoa(os.Getpid()))
	_ = os.Remove(link)
	if err := os.Symlink(outsideTarget, link); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(link)

	out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": link}},
	})
	if out.Decision != "ask" {
		t.Fatalf("expected ask for dangling symlink in temp pointing outside workspace, got %+v", out)
	}
	if !strings.Contains(out.Reason, outsideTarget) {
		t.Errorf("expected reason naming resolved outside path %q, got %q", outsideTarget, out.Reason)
	}
}

func TestPreDeliveryRDDAdvisoryGitCTargetRepo_S7(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)
	setRDDBackendNative(t)

	// Dirty high-risk repo: prod code under guard/ without tests (review-due).
	target := initRepoWithCommit(t, "README.md")
	guardDir := filepath.Join(target, "internal", "guard")
	if err := os.MkdirAll(guardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(guardDir, "new.go"), []byte("package guard\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "risky"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = target
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}

	// Session cwd is a clean repo with RDD explicitly off.
	clean := initRepoWithCommit(t, "README.md")
	if _, err := rdd.SetMode(clean, "repo", "off"); err != nil {
		t.Fatalf("rdd.SetMode(clean, repo, off): %v", err)
	}

	// git -C <dirty-repo> push from the clean/RDD-off cwd must still advise.
	out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: clean},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git -C " + target + " push origin main"}},
	})
	if out.Decision != "allow" {
		t.Errorf("expected allow (advisory only), got %+v", out)
	}
	if out.SystemMessage == "" && out.AdditionalContext == "" {
		t.Errorf("expected advisory for git -C target repo from clean/RDD-off cwd, got %+v", out)
	}

	// Relative -C resolves against cwd too: nested dirty repo inside a clean cwd.
	nestedParent := initRepoWithCommit(t, "README.md")
	if _, err := rdd.SetMode(nestedParent, "repo", "off"); err != nil {
		t.Fatalf("rdd.SetMode(nestedParent, repo, off): %v", err)
	}
	nested := filepath.Join(nestedParent, "sub")
	if err := os.MkdirAll(filepath.Join(nested, "internal", "guard"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "internal", "guard", "new.go"), []byte("package guard\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nested detection is path-based (Assess looks at subdir commits); commit it.
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "nested-risky"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = nestedParent
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	// Force RDD on for the nested dir itself (parent off must not mask -C target).
	if _, err := rdd.SetMode(nested, "repo", "on"); err != nil {
		t.Fatalf("rdd.SetMode(nested, repo, on): %v", err)
	}
	relOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: nestedParent},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git -C sub push origin main"}},
	})
	if relOut.Decision != "allow" || (relOut.SystemMessage == "" && relOut.AdditionalContext == "") {
		t.Errorf("expected advisory for relative git -C target repo, got %+v", relOut)
	}

	// (b) --git-dir takes precedence over --work-tree: the dirty repo
	// (via --git-dir) still advises even though --work-tree names the clean
	// cwd. The flattened TargetDirs path resolved to the clean work-tree
	// last and silently missed the advisory.
	prioOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: clean},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git --git-dir=" + target + "/.git --work-tree=" + clean + " push origin main"}},
	})
	if prioOut.Decision != "allow" || (prioOut.SystemMessage == "" && prioOut.AdditionalContext == "") {
		t.Errorf("expected advisory evaluating --git-dir target (precedence over --work-tree), got %+v", prioOut)
	}

	// extractAllowedSurfacesFromPrompt handles CRLF prompts identically.
	crlfPrompt := "## Allowed edit surfaces\r\n- src/auth/**\r\n## Task\r\n- evil/outside.go\r\n"
	surfaces := extractAllowedSurfacesFromPrompt(crlfPrompt)
	if len(surfaces) != 1 || surfaces[0] != "src/auth/**" {
		t.Errorf("extractAllowedSurfacesFromPrompt(CRLF) = %v, want [src/auth/**]", surfaces)
	}
}

// (c) paired relative --git-dir/--work-tree names resolve to <cwd>/sub once,
// never <cwd>/sub/sub.
func TestResolveDeliveryTargetDirGitDirPrecedence_S7(t *testing.T) {
	cwd := filepath.Join(string(filepath.Separator), "cwd")
	if got, want := resolveDeliveryTargetDir(cwd, &deliveryTarget{gitDir: "sub/.git", workTree: "sub"}), filepath.Join(cwd, "sub"); got != want {
		t.Errorf("resolveDeliveryTargetDir(git-dir=sub/.git, work-tree=sub) = %q, want %q", got, want)
	}
	if got, want := resolveDeliveryTargetDir(cwd, &deliveryTarget{gitDir: "dirty/.git", workTree: "clean"}), filepath.Join(cwd, "dirty"); got != want {
		t.Errorf("resolveDeliveryTargetDir(git-dir precedence) = %q, want %q", got, want)
	}
	if got, want := resolveDeliveryTargetDir(cwd, &deliveryTarget{changeDirs: []string{"a", "b"}, gitDir: "repo/.git"}), filepath.Join(cwd, "a", "b", "repo"); got != want {
		t.Errorf("resolveDeliveryTargetDir(-C chain + git-dir) = %q, want %q", got, want)
	}
	if got, want := resolveDeliveryTargetDir(cwd, &deliveryTarget{changeDirs: []string{"a"}, workTree: "wt"}), filepath.Join(cwd, "a", "wt"); got != want {
		t.Errorf("resolveDeliveryTargetDir(-C + work-tree) = %q, want %q", got, want)
	}
	if got, want := resolveDeliveryTargetDir(cwd, &deliveryTarget{changeDirs: []string{"a"}}), filepath.Join(cwd, "a"); got != want {
		t.Errorf("resolveDeliveryTargetDir(-C only) = %q, want %q", got, want)
	}
	if got := resolveDeliveryTargetDir(cwd, nil); got != "" {
		t.Errorf("resolveDeliveryTargetDir(nil) = %q, want empty", got)
	}
}

func TestHookTelemetryLifecycle(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)

	// 1. SessionStart sets idle + conversationId, preserving any existing ActiveModel/ContextPct.
	_ = telemetry.RecordStatuslineForSession(repo, "conv-1", "gemini-4-hydrogen-high", 35, true)
	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: "conv-1"})
	st, err := telemetry.LoadSessionState(repo, "conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.State != "idle" || st.Session.ConversationID != "conv-1" {
		t.Fatalf("unexpected SessionStart telemetry: %+v", st.Session)
	}
	if st.Session.ActiveModel != "gemini-4-hydrogen-high" || st.Session.ContextPct != 35 {
		t.Fatalf("SessionStart clobbered statusline fields: %+v", st.Session)
	}

	// 2. PreInvocation sets working.
	_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-1"}})
	st, _ = telemetry.LoadSessionState(repo, "conv-1")
	if st.Session.State != "working" {
		t.Fatalf("expected working state after PreInvocation, got %q", st.Session.State)
	}

	// 3. PreToolUse + PostToolUse on run_command tracks job lifecycle.
	preOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-1"},
		ToolCall: ToolCallPayload{
			Name: "run_command",
			Args: map[string]any{"CommandLine": "go test ./...", "toolSummary": "Run unit tests"},
		},
	})
	if preOut.Decision != "allow" {
		t.Fatalf("expected allow, got %+v", preOut)
	}
	st, _ = telemetry.LoadSessionState(repo, "conv-1")
	if st.Session.LastTool != "run_command" {
		t.Errorf("expected LastTool=run_command, got %q", st.Session.LastTool)
	}
	if len(st.Jobs) != 1 || st.Jobs[0].Status != "running" || st.Jobs[0].Label != "Run unit tests" {
		t.Fatalf("expected 1 running job with toolSummary label, got %+v", st.Jobs)
	}

	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-1"},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./..."}},
	})
	st, _ = telemetry.LoadSessionState(repo, "conv-1")
	if len(st.Jobs) != 1 || st.Jobs[0].Status != "done" || st.Jobs[0].ExitCode == nil || *st.Jobs[0].ExitCode != 0 {
		t.Fatalf("expected job marked done with exit 0, got %+v", st.Jobs)
	}

	// 4. Skip gentle-odd agent run / sidebar / statusline in JOBS.
	for _, skippedCmd := range []string{
		"gentle-odd agent run --role gentle-ai-explore --prompt hi",
		"/usr/local/bin/gentle-odd agent run-parallel --spec /tmp/s.json",
		"gentle-odd sidebar --snapshot",
		"gentle-odd statusline",
	} {
		_ = HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-1"},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": skippedCmd}},
		})
	}
	st, _ = telemetry.LoadSessionState(repo, "conv-1")
	if len(st.Jobs) != 1 {
		t.Fatalf("expected agent/sidebar/statusline commands to be skipped from JOBS, got %+v", st.Jobs)
	}

	// 5. PostToolUse via RunCLI detects backgrounded task -> status "bg" + extracts task id & log path.
	longCmd := "npm run dev -- --port 3000 --host 127.0.0.1 --watch-dir src --verbose-logging"
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-1"},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": longCmd}},
	})
	postPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-1",
		"cwd":            repo,
		"toolCall": map[string]any{
			"name": "run_command",
			"args": map[string]any{"CommandLine": longCmd},
		},
		"toolResponse": "Command is running as a background task.\nTask ID: bg-task-99\nLog: /tmp/dev.log\n",
	})
	var cliOut bytes.Buffer
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(postPayload), &cliOut); err != nil {
		t.Fatalf("RunCLI post-tool-use failed: %v", err)
	}
	st, _ = telemetry.LoadSessionState(repo, "conv-1")
	if len(st.Jobs) != 2 || st.Jobs[1].Status != "bg" || st.Jobs[1].TaskID != "bg-task-99" || st.Jobs[1].LogPath != "/tmp/dev.log" {
		t.Fatalf("expected bg job with extracted task id & log path, got %+v", st.Jobs)
	}
	if len([]rune(st.Jobs[1].Label)) > 63 {
		t.Errorf("expected compact fallback label <= 60 chars (+ellipsis), got %q", st.Jobs[1].Label)
	}

	// 6. Child invocations must NOT clobber parent telemetry.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-explore")
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: "child-conv"},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git status"}},
	})
	_ = HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: "child-conv"}})
	clearChildEnv(t)
	st, _ = telemetry.LoadSessionState(repo, "conv-1")
	if st.Session.State != "working" || len(st.Jobs) != 2 {
		t.Fatalf("child hook mutated parent telemetry: session=%+v jobs=%+v", st.Session, st.Jobs)
	}

	// 7. Parent Stop sets idle and reconciles leftover running jobs to done (leaving bg intact).
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-1"},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "echo hi"}},
	})
	stopOut := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-1"}})
	if stopOut.Decision != "stop" {
		t.Fatalf("expected stop, got %+v", stopOut)
	}
	st, _ = telemetry.LoadSessionState(repo, "conv-1")
	if st.Session.State != "idle" {
		t.Errorf("expected idle state after Stop, got %q", st.Session.State)
	}
	if len(st.Jobs) != 3 || st.Jobs[1].Status != "bg" || st.Jobs[2].Status != "done" {
		t.Fatalf("expected Stop to preserve bg and reconcile running->done, got %+v", st.Jobs)
	}
}

func TestHandleStopNonIdlePreservesWorkingAndRunningJobs(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	conv := "conv-nonidle-stop"

	// Put session in working state with an active running job.
	_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv}})
	preOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			Name: "run_command",
			Args: map[string]any{"CommandLine": "go test ./...", "toolSummary": "Active test run"},
		},
	})
	if preOut.Decision != "allow" {
		t.Fatalf("expected allow, got %+v", preOut)
	}

	// 1. ContinuationActive: true must preserve working state and running job.
	stopCont := HandleStop(StopInput{
		CommonInput:        CommonInput{Cwd: repo, ConversationID: conv},
		TerminationReason:  "NO_TOOL_CALL",
		ContinuationActive: true,
	})
	if stopCont.Decision != "stop" {
		t.Fatalf("expected stop decision, got %+v", stopCont)
	}
	st, err := telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.State != "working" {
		t.Errorf("ContinuationActive=true prematurely set state to %q, want working", st.Session.State)
	}
	if len(st.Jobs) != 1 || st.Jobs[0].Status != "running" {
		t.Errorf("ContinuationActive=true prematurely reconciled jobs: %+v", st.Jobs)
	}

	// 2. FullyIdle: false must preserve working state and running job.
	notIdle := false
	stopBusy := HandleStop(StopInput{
		CommonInput:       CommonInput{Cwd: repo, ConversationID: conv},
		TerminationReason: "NO_TOOL_CALL",
		FullyIdle:         &notIdle,
	})
	if stopBusy.Decision != "stop" {
		t.Fatalf("expected stop decision, got %+v", stopBusy)
	}
	st, err = telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.State != "working" {
		t.Errorf("FullyIdle=false prematurely set state to %q, want working", st.Session.State)
	}
	if len(st.Jobs) != 1 || st.Jobs[0].Status != "running" {
		t.Errorf("FullyIdle=false prematurely reconciled jobs: %+v", st.Jobs)
	}

	// 3. Normal idle HandleStop sets idle and reconciles running job to done.
	idle := true
	stopIdle := HandleStop(StopInput{
		CommonInput:        CommonInput{Cwd: repo, ConversationID: conv},
		TerminationReason:  "NO_TOOL_CALL",
		ContinuationActive: false,
		FullyIdle:          &idle,
	})
	if stopIdle.Decision != "stop" {
		t.Fatalf("expected stop decision, got %+v", stopIdle)
	}
	st, err = telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.State != "idle" {
		t.Errorf("normal idle Stop did not set state=idle, got %q", st.Session.State)
	}
	if len(st.Jobs) != 1 || st.Jobs[0].Status != "done" {
		t.Errorf("normal idle Stop did not reconcile running job to done: %+v", st.Jobs)
	}
}

func pinInheritProfileForRoles(t *testing.T, repo string, roles ...string) {
	t.Helper()
	pf, _, err := profiles.LoadProfiles()
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if pf.Profiles == nil {
		pf.Profiles = map[string]map[string]profiles.RoleRouting{}
	}
	roleMap := make(map[string]profiles.RoleRouting, len(roles))
	for _, role := range roles {
		roleMap[role] = profiles.RoleRouting{Model: ""}
	}
	pf.Profiles["inherit-test"] = roleMap
	pf.Active = "inherit-test"
	if err := profiles.SaveProfiles(pf); err != nil {
		t.Fatalf("SaveProfiles: %v", err)
	}
	if err := profiles.SetRepoPin(repo, "inherit-test"); err != nil {
		t.Fatalf("SetRepoPin: %v", err)
	}
}

func TestInvokeSubagentTelemetryLifecycle(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	pinInheritProfileForRoles(t, repo, "gentle-ai-worker")
	conv := "conv-native-subagent"

	// Seed a runner-launched running agent to confirm Stop preserves it.
	if _, err := telemetry.StartAgentForSession(repo, conv, "gentle-ai-explore", "gemini-4-carbon-low", "low"); err != nil {
		t.Fatal(err)
	}

	// 1. Async invoke_subagent: PreToolUse starts native agent -> PostToolUse sees
	// "Created the following subagent" and keeps it running -> non-idle Stop keeps it
	// running -> idle Stop transitions it to done.
	preAsync := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			Name: "invoke_subagent",
			Args: map[string]any{
				"TypeName": "gentle-ai-worker",
				"Role":     "Sidebar Worker",
				"Model":    "claude-sonnet-5-5-high",
			},
		},
	})
	if preAsync.Decision != "allow" {
		t.Fatalf("expected allow for invoke_subagent, got %+v", preAsync)
	}

	st, err := telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 2 {
		t.Fatalf("expected 2 agents after PreToolUse, got %+v", st.Agents)
	}
	asyncAg := st.Agents[1]
	if asyncAg.Role != "gentle-ai-worker" || asyncAg.Model != "claude-sonnet-5-5-high" || asyncAg.Effort != "native" || asyncAg.Status != "running" {
		t.Fatalf("unexpected native agent entry: %+v", asyncAg)
	}

	asyncPostPayload, _ := json.Marshal(map[string]any{
		"conversationId": conv,
		"cwd":            repo,
		"toolCall": map[string]any{
			"name": "invoke_subagent",
			"args": map[string]any{"TypeName": "gentle-ai-worker", "Role": "Sidebar Worker"},
		},
		"toolResponse": "Created the following subagent: conv-child-1",
	})
	var cliOut bytes.Buffer
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(asyncPostPayload), &cliOut); err != nil {
		t.Fatalf("RunCLI post-tool-use failed: %v", err)
	}

	st, _ = telemetry.LoadSessionState(repo, conv)
	if st.Agents[1].Status != "running" {
		t.Fatalf("expected async invoke_subagent to stay running after PostToolUse, got %+v", st.Agents[1])
	}

	// Non-idle Stop (waiting on subagent) must keep native agent running.
	notIdle := false
	_ = HandleStop(StopInput{
		CommonInput:       CommonInput{Cwd: repo, ConversationID: conv},
		TerminationReason: "NO_TOOL_CALL",
		FullyIdle:         &notIdle,
	})
	st, _ = telemetry.LoadSessionState(repo, conv)
	if st.Agents[1].Status != "running" {
		t.Fatalf("expected non-idle Stop to keep native agent running, got %+v", st.Agents[1])
	}

	// Idle Stop transitions remaining native running agents to done, preserving runner agents.
	idle := true
	_ = HandleStop(StopInput{
		CommonInput:       CommonInput{Cwd: repo, ConversationID: conv},
		TerminationReason: "NO_TOOL_CALL",
		FullyIdle:         &idle,
	})
	st, _ = telemetry.LoadSessionState(repo, conv)
	if st.Agents[1].Status != "done" || st.Agents[1].EndedAt == nil {
		t.Fatalf("expected idle Stop to transition native agent to done, got %+v", st.Agents[1])
	}
	if st.Agents[0].Status != "running" {
		t.Fatalf("expected idle Stop to preserve runner agent, got %+v", st.Agents[0])
	}

	// 2. Synchronous completion with Role fallback and Model="inherit" fallback.
	preSync := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			Name: "invoke_subagent",
			Args: map[string]any{"Role": "Code Reviewer"},
		},
	})
	if preSync.Decision != "allow" {
		t.Fatalf("expected allow, got %+v", preSync)
	}
	syncPostPayload, _ := json.Marshal(map[string]any{
		"conversationId": conv,
		"cwd":            repo,
		"toolCall": map[string]any{
			"name": "invoke_subagent",
			"args": map[string]any{"Role": "Code Reviewer"},
		},
		"toolResponse": "Completed review.",
	})
	cliOut.Reset()
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(syncPostPayload), &cliOut); err != nil {
		t.Fatalf("RunCLI post-tool-use failed: %v", err)
	}
	st, _ = telemetry.LoadSessionState(repo, conv)
	if len(st.Agents) != 3 {
		t.Fatalf("expected 3 agents, got %+v", st.Agents)
	}
	syncAg := st.Agents[2]
	if syncAg.Role != "Code Reviewer" || syncAg.Model != "inherit" || syncAg.Effort != "native" || syncAg.Status != "done" || syncAg.EndedAt == nil {
		t.Fatalf("unexpected sync native agent: %+v", syncAg)
	}

	// 3. Failed completion with fallback role "subagent" and error string.
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: map[string]any{}},
	})
	failPostPayload, _ := json.Marshal(map[string]any{
		"conversationId": conv,
		"cwd":            repo,
		"toolCall": map[string]any{
			"name": "invoke_subagent",
			"args": map[string]any{},
		},
		"error": "subagent launch failed",
	})
	cliOut.Reset()
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(failPostPayload), &cliOut); err != nil {
		t.Fatalf("RunCLI post-tool-use failed: %v", err)
	}
	st, _ = telemetry.LoadSessionState(repo, conv)
	if len(st.Agents) != 4 {
		t.Fatalf("expected 4 agents, got %+v", st.Agents)
	}
	failAg := st.Agents[3]
	if failAg.Role != "subagent" || failAg.Model != "inherit" || failAg.Status != "failed" || failAg.EndedAt == nil {
		t.Fatalf("unexpected failed native agent: %+v", failAg)
	}

	// 4. Child process must not record parent agent telemetry.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: "child-conv"},
		ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: map[string]any{"TypeName": "research"}},
	})
	clearChildEnv(t)
	st, _ = telemetry.LoadSessionState(repo, conv)
	if len(st.Agents) != 4 {
		t.Fatalf("child invoke_subagent mutated parent agents: %+v", st.Agents)
	}
}

func TestHooksPersistTranscriptAndSyncNativeSubagentUsage(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	brain := t.TempDir()
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brain)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	pinInheritProfileForRoles(t, repo, "gentle-ai-explore")
	parentID := "aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee"
	subID := "bbbb2222-cccc-dddd-eeee-ffffffffffff"
	nowTS := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)

	parentTP := filepath.Join(brain, parentID, ".system_generated", "logs", "transcript.jsonl")
	subTP := filepath.Join(brain, subID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(parentTP), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(subTP), 0o755); err != nil {
		t.Fatal(err)
	}

	parentLines := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"check code"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":500,"output_tokens":100,"cache_read_tokens":1500,"created_at":"` + nowTS + `","tool_calls":[{"name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Model":"inherit"}}]}` + "\n" +
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","content":"Created the following subagent: { \"conversationId\": \"` + subID + `\" }"}` + "\n"
	if err := os.WriteFile(parentTP, []byte(parentLines), 0o600); err != nil {
		t.Fatal(err)
	}
	subLines := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":200,"output_tokens":50,"cache_read_tokens":600,"created_at":"` + nowTS + `"}` + "\n"
	if err := os.WriteFile(subTP, []byte(subLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. SessionStart persists TranscriptPath + ConversationID (including snake_case via RunCLI).
	ssPayload, _ := json.Marshal(map[string]any{
		"conversation_id": parentID,
		"transcript_path": parentTP,
		"cwd":             repo,
	})
	var cliOut bytes.Buffer
	if err := RunCLI([]string{"session-start"}, bytes.NewReader(ssPayload), &cliOut); err != nil {
		t.Fatalf("RunCLI session-start failed: %v", err)
	}
	st, err := telemetry.LoadSessionState(repo, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ConversationID != parentID || st.Session.TranscriptPath != parentTP {
		t.Fatalf("SessionStart failed to persist TranscriptPath/ConversationID: %+v", st.Session)
	}

	// 1b. PreInvocation also persists TranscriptPath on a fresh repo.
	repoPre := initHookRepo(t)
	_ = HandlePreInvocation(PreInvocationInput{
		CommonInput: CommonInput{Cwd: repoPre, ConversationID: parentID, TranscriptPath: parentTP},
	})
	stPre, err := telemetry.LoadSessionState(repoPre, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if stPre.Session.ConversationID != parentID || stPre.Session.TranscriptPath != parentTP {
		t.Fatalf("PreInvocation failed to persist TranscriptPath/ConversationID: %+v", stPre.Session)
	}

	// 2. PreToolUse starts native agent, then async PostToolUse attaches subConvID and syncs transcripts.
	preOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: parentID, TranscriptPath: parentTP},
		ToolCall: ToolCallPayload{
			Name: "invoke_subagent",
			Args: map[string]any{"TypeName": "gentle-ai-explore", "Model": "inherit"},
		},
	})
	if preOut.Decision != "allow" {
		t.Fatalf("expected allow, got %+v", preOut)
	}

	asyncPost, _ := json.Marshal(map[string]any{
		"conversationId": parentID,
		"transcriptPath": parentTP,
		"cwd":            repo,
		"toolCall": map[string]any{
			"name": "invoke_subagent",
			"args": map[string]any{"TypeName": "gentle-ai-explore", "Model": "inherit"},
		},
		"toolResponse": `Created the following subagent: { "conversationId": "` + subID + `" }`,
	})
	cliOut.Reset()
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(asyncPost), &cliOut); err != nil {
		t.Fatalf("RunCLI post-tool-use failed: %v", err)
	}

	st, err = telemetry.LoadSessionState(repo, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 {
		t.Fatalf("expected 1 deduplicated native agent, got %+v", st.Agents)
	}
	if st.Agents[0].ConversationID != subID {
		t.Errorf("Agent.ConversationID = %q, want %q", st.Agents[0].ConversationID, subID)
	}
	if st.Agents[0].Model != "gemini-4-carbon-low" {
		t.Errorf("Agent.Model = %q, want gemini-4-carbon-low", st.Agents[0].Model)
	}
	if st.Models["gemini-4-neon-high"].Usage.InputTokens != 500 || st.Models["gemini-4-carbon-low"].Usage.InputTokens != 200 {
		t.Errorf("expected both parent and subagent model usage synced on PostToolUse, got %+v", st.Models)
	}

	// 3. Append final turn to parent and run Stop -> syncs final usage.
	pf, err := os.OpenFile(parentTP, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pf.WriteString(`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":100,"output_tokens":25,"cache_read_tokens":400,"created_at":"` + nowTS + `"}` + "\n"); err != nil {
		pf.Close()
		t.Fatal(err)
	}
	pf.Close()

	stopOut := HandleStop(StopInput{
		CommonInput:       CommonInput{Cwd: repo, ConversationID: parentID, TranscriptPath: parentTP},
		TerminationReason: "NO_TOOL_CALL",
	})
	if stopOut.Decision != "stop" {
		t.Fatalf("expected stop, got %+v", stopOut)
	}
	st, err = telemetry.LoadSessionState(repo, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Models["gemini-4-neon-high"].Usage.InputTokens != 600 || st.Models["gemini-4-neon-high"].Usage.CacheReadTokens != 1900 {
		t.Errorf("expected Stop to sync final parent transcript delta, got %+v", st.Models["gemini-4-neon-high"])
	}

	// 4. PreToolUse and Stop also persist TranscriptPath when starting from a fresh repo.
	repoFresh := initHookRepo(t)
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repoFresh, ConversationID: parentID, TranscriptPath: parentTP},
		ToolCall:    ToolCallPayload{Name: "read_file"},
	})
	stFresh, err := telemetry.LoadSessionState(repoFresh, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if stFresh.Session.TranscriptPath != parentTP {
		t.Errorf("PreToolUse TranscriptPath = %q, want %q", stFresh.Session.TranscriptPath, parentTP)
	}

	repoStop := initHookRepo(t)
	_ = HandleStop(StopInput{
		CommonInput:       CommonInput{Cwd: repoStop, ConversationID: parentID, TranscriptPath: parentTP},
		TerminationReason: "NO_TOOL_CALL",
	})
	stStop, err := telemetry.LoadSessionState(repoStop, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if stStop.Session.TranscriptPath != parentTP {
		t.Errorf("Stop TranscriptPath = %q, want %q", stStop.Session.TranscriptPath, parentTP)
	}
}

func TestUnrecognizedChildRoleWriteFailClosed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	allowedTarget := filepath.Join(repo, "src", "auth", "a.go")
	outsideTarget := filepath.Join(repo, "src", "other", "b.go")

	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, role := range []string{"", "unknown-role", "custom-agent"} {
		for _, tool := range []string{"write_file", "edit_file"} {
			t.Run("unrecognized_"+role+"_"+tool, func(t *testing.T) {
				t.Setenv(runner.EnvRole, role)
				out := HandlePreToolUse(PreToolUseInput{
					CommonInput: CommonInput{Cwd: repo},
					ToolCall: ToolCallPayload{
						Name: tool,
						Args: map[string]any{"Path": allowedTarget},
					},
				})
				if out.Decision != "deny" {
					t.Fatalf("expected fail-closed deny for unrecognized role %q on %s, got %+v", role, tool, out)
				}
			})
		}
	}

	// Regression: valid WriterRole with declared Allowed edit surfaces allows within surfaces and denies outside.
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	for _, tool := range []string{"write_file", "edit_file"} {
		t.Run("valid_writer_inside_"+tool, func(t *testing.T) {
			out := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo},
				ToolCall: ToolCallPayload{
					Name: tool,
					Args: map[string]any{"Path": allowedTarget},
				},
			})
			if out.Decision != "allow" {
				t.Fatalf("expected allow for valid writer inside surface on %s, got %+v", tool, out)
			}
		})
		t.Run("valid_writer_outside_"+tool, func(t *testing.T) {
			out := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo},
				ToolCall: ToolCallPayload{
					Name: tool,
					Args: map[string]any{"Path": outsideTarget},
				},
			})
			if out.Decision != "deny" {
				t.Fatalf("expected deny for valid writer outside surface on %s, got %+v", tool, out)
			}
		})
	}
}

type errIfReadReader struct {
	called bool
}

func (r *errIfReadReader) Read([]byte) (int, error) {
	r.called = true
	return 0, errors.New("stdin must not be read for help or empty args")
}

func TestHookCLIHelpDoesNotReadStdin(t *testing.T) {
	for _, flag := range []string{"-h", "--help", "help"} {
		t.Run(flag, func(t *testing.T) {
			r := &errIfReadReader{}
			var out bytes.Buffer
			if err := RunCLI([]string{flag}, r, &out); err != nil {
				t.Fatalf("RunCLI(%q) unexpected error: %v", flag, err)
			}
			if r.called {
				t.Fatalf("RunCLI(%q) read stdin, expected no stdin read", flag)
			}
			got := out.String()
			if !strings.Contains(got, "gentle-odd hook <session-start|pre-invocation|pre-tool-use|post-tool-use|stop>") {
				t.Fatalf("RunCLI(%q) output = %q, want usage string", flag, got)
			}
		})
	}

	t.Run("empty_args_returns_error_without_reading_stdin", func(t *testing.T) {
		r := &errIfReadReader{}
		var out bytes.Buffer
		err := RunCLI(nil, r, &out)
		if err == nil {
			t.Fatal("RunCLI(nil) expected error, got nil")
		}
		if r.called {
			t.Fatal("RunCLI(nil) read stdin, expected no stdin read")
		}
	})
}

func TestChildWriteToolMissingTargetPathFailClosed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	wantReason := "Gentle ODD child safety: write tool call missing target file path."

	// 1. GENTLE_ODD_CHILD=1 across writer, read-only, and unrecognized roles
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, role := range []string{"gentle-ai-worker", "gentle-ai-verify", "gentle-ai-explore", ""} {
		for _, tool := range []string{"write_file", "edit_file", "replace_file_content", "multi_replace_file_content", "write_to_file"} {
			for _, tc := range []struct {
				name string
				args map[string]any
			}{
				{name: "empty_args", args: map[string]any{}},
				{name: "whitespace_path", args: map[string]any{"Path": "   "}},
				{name: "unknown_key", args: map[string]any{"Unknown": filepath.Join(repo, "src", "auth", "a.go")}},
			} {
				t.Run("child_"+role+"_"+tool+"_"+tc.name, func(t *testing.T) {
					t.Setenv(runner.EnvRole, role)
					out := HandlePreToolUse(PreToolUseInput{
						CommonInput: CommonInput{Cwd: repo},
						ToolCall:    ToolCallPayload{Name: tool, Args: tc.args},
					})
					if out.Decision != "deny" || out.Reason != wantReason {
						t.Fatalf("HandlePreToolUse(%s, role=%q) = %+v, want deny with %q", tool, role, out, wantReason)
					}
					coreOut := handlePreToolUseCore(
						PreToolUseInput{CommonInput: CommonInput{Cwd: repo}, ToolCall: ToolCallPayload{Name: tool, Args: tc.args}},
						tool, repo, true, role, false, nil, true,
					)
					if coreOut.Decision != "deny" || coreOut.Reason != wantReason {
						t.Fatalf("handlePreToolUseCore(%s, role=%q) = %+v, want deny with %q", tool, role, coreOut, wantReason)
					}
				})
			}
		}
	}

	// 2. Native invoke_subagent child (anyChild=true via TranscriptPath) missing target path must also deny
	clearChildEnv(t)
	childTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	childLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Work\n\n## Allowed edit surfaces\n- src/auth/**\n"}` + "\n"
	if err := os.WriteFile(childTranscript, []byte(childLines), 0o600); err != nil {
		t.Fatal(err)
	}
	nativeOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: childTranscript},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{}},
	})
	if nativeOut.Decision != "deny" || nativeOut.Reason != wantReason {
		t.Fatalf("native child missing target path = %+v, want deny with %q", nativeOut, wantReason)
	}

	// 3. Regression: parent (!anyChild) with missing target path stays allow
	parentOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{}},
	})
	if parentOut.Decision != "allow" {
		t.Fatalf("parent missing target path = %+v, want allow", parentOut)
	}
}

func TestChildEmptyRunCommandFailClosed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	wantReason := "Gentle ODD child safety: run_command missing command argument."

	argCases := []struct {
		name string
		args map[string]any
	}{
		{name: "empty_args", args: map[string]any{}},
		{name: "empty_command_line", args: map[string]any{"CommandLine": ""}},
		{name: "whitespace_command_line", args: map[string]any{"CommandLine": "   \t\n"}},
		{name: "unknown_key", args: map[string]any{"Unknown": "echo hi"}},
	}

	// 1. GENTLE_ODD_CHILD=1 across writer, verifier, read-only, and unrecognized roles
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, role := range []string{"gentle-ai-worker", "gentle-ai-verify", "gentle-ai-explore", ""} {
		for _, tc := range argCases {
			t.Run("child_"+role+"_"+tc.name, func(t *testing.T) {
				t.Setenv(runner.EnvRole, role)
				out := HandlePreToolUse(PreToolUseInput{
					CommonInput: CommonInput{Cwd: repo},
					ToolCall:    ToolCallPayload{Name: "run_command", Args: tc.args},
				})
				if out.Decision != "deny" || out.Reason != wantReason {
					t.Fatalf("HandlePreToolUse(run_command, role=%q, %s) = %+v, want deny with %q", role, tc.name, out, wantReason)
				}
				coreOut := handlePreToolUseCore(
					PreToolUseInput{CommonInput: CommonInput{Cwd: repo}, ToolCall: ToolCallPayload{Name: "run_command", Args: tc.args}},
					"run_command", repo, true, role, false, nil, true,
				)
				if coreOut.Decision != "deny" || coreOut.Reason != wantReason {
					t.Fatalf("handlePreToolUseCore(run_command, role=%q, %s) = %+v, want deny with %q", role, tc.name, coreOut, wantReason)
				}
			})
		}
	}

	// 2. Native invoke_subagent child (isNativeChild=true) missing command argument must also deny
	clearChildEnv(t)
	childTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	childLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Work\n\n## Allowed edit surfaces\n- src/auth/**\n"}` + "\n"
	if err := os.WriteFile(childTranscript, []byte(childLines), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range argCases {
		t.Run("native_child_"+tc.name, func(t *testing.T) {
			nativeOut := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo, TranscriptPath: childTranscript},
				ToolCall:    ToolCallPayload{Name: "run_command", Args: tc.args},
			})
			if nativeOut.Decision != "deny" || nativeOut.Reason != wantReason {
				t.Fatalf("native child run_command (%s) = %+v, want deny with %q", tc.name, nativeOut, wantReason)
			}
		})
	}

	// 3. Regression: parent (!anyChild) with empty run_command stays allow
	for _, tc := range argCases {
		t.Run("parent_"+tc.name, func(t *testing.T) {
			parentOut := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo},
				ToolCall:    ToolCallPayload{Name: "run_command", Args: tc.args},
			})
			if parentOut.Decision != "allow" {
				t.Fatalf("parent run_command (%s) = %+v, want allow", tc.name, parentOut)
			}
		})
	}
}

func TestChildNestedInvokeSubagentFailClosed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	wantReason := "Gentle ODD child safety: child agents cannot invoke nested subagents."
	subagentArgs := map[string]any{"TypeName": "research", "Role": "Nested Researcher", "Prompt": "inspect files"}

	// 1. GENTLE_ODD_CHILD=1 across writer, verifier, read-only, and unrecognized roles
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/auth/**"]`)

	for _, role := range []string{"gentle-ai-worker", "gentle-ai-verify", "gentle-ai-explore", ""} {
		t.Run("child_"+role, func(t *testing.T) {
			t.Setenv(runner.EnvRole, role)
			out := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo},
				ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: subagentArgs},
			})
			if out.Decision != "deny" || out.Reason != wantReason {
				t.Fatalf("HandlePreToolUse(invoke_subagent, role=%q) = %+v, want deny with %q", role, out, wantReason)
			}
			coreOut := handlePreToolUseCore(
				PreToolUseInput{CommonInput: CommonInput{Cwd: repo}, ToolCall: ToolCallPayload{Name: "invoke_subagent", Args: subagentArgs}},
				"invoke_subagent", repo, true, role, false, nil, true,
			)
			if coreOut.Decision != "deny" || coreOut.Reason != wantReason {
				t.Fatalf("handlePreToolUseCore(invoke_subagent, role=%q) = %+v, want deny with %q", role, coreOut, wantReason)
			}
		})
	}

	// 2. Native invoke_subagent child (isNativeChild=true) attempting nested invoke_subagent must deny
	clearChildEnv(t)
	childTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	childLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Work\n\n## Allowed edit surfaces\n- src/auth/**\n"}` + "\n"
	if err := os.WriteFile(childTranscript, []byte(childLines), 0o600); err != nil {
		t.Fatal(err)
	}
	nativeOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: childTranscript},
		ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: subagentArgs},
	})
	if nativeOut.Decision != "deny" || nativeOut.Reason != wantReason {
		t.Fatalf("native child invoke_subagent = %+v, want deny with %q", nativeOut, wantReason)
	}

	// 3. Regression: parent coordinator (!anyChild) invoking subagent stays allow
	parentOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: "parent-conv"},
		ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: subagentArgs},
	})
	if parentOut.Decision != "allow" {
		t.Fatalf("parent invoke_subagent = %+v, want allow", parentOut)
	}
}

func TestChildSessionStartCodegraphAwareness(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")

	const (
		wantIndexLine   = "CODEGRAPH: .codegraph/ index detected, but codegraph_explore is unavailable in headless mode (auto-denied). Inspect files directly with read_file; NEVER call codegraph_explore or run codegraph index."
		wantNoIndexLine = "CODEGRAPH: This repository has NO .codegraph/ directory. Do NOT call codegraph_explore or codegraph CLI; inspect files directly with read_file."
	)

	cases := []struct {
		name      string
		setup     func(t *testing.T, repo string)
		wantLine  string
		forbidStr string
	}{
		{
			name:      "without_codegraph_dir",
			setup:     func(t *testing.T, repo string) {},
			wantLine:  wantNoIndexLine,
			forbidStr: "CODEGRAPH: .codegraph/ index detected.",
		},
		{
			name: "with_codegraph_dir",
			setup: func(t *testing.T, repo string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(repo, ".codegraph"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantLine:  wantIndexLine,
			forbidStr: "CODEGRAPH: This repository has NO .codegraph/ directory.",
		},
		{
			name: "codegraph_is_regular_file",
			setup: func(t *testing.T, repo string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, ".codegraph"), []byte("not a dir\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantLine:  wantNoIndexLine,
			forbidStr: "CODEGRAPH: .codegraph/ index detected.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initHookRepo(t)
			tc.setup(t, repo)

			out := HandleSessionStart(CommonInput{Cwd: repo})
			if len(out.InjectSteps) != 1 || out.InjectSteps[0].SystemMessage == nil {
				t.Fatalf("unexpected SessionStart output: %+v", out)
			}
			msg := out.InjectSteps[0].SystemMessage.SystemMessage
			if !strings.Contains(msg, "HEADLESS COMMAND HYGIENE:") {
				t.Fatalf("expected HEADLESS COMMAND HYGIENE line, got:\n%s", msg)
			}
			if !strings.Contains(msg, tc.wantLine) {
				t.Errorf("expected line %q in SystemMessage, got:\n%s", tc.wantLine, msg)
			}
			if strings.Contains(msg, tc.forbidStr) {
				t.Errorf("did not expect %q in SystemMessage, got:\n%s", tc.forbidStr, msg)
			}
			if strings.Contains(msg, "You may use codegraph_explore") {
				t.Errorf("child SessionStart must never recommend codegraph_explore, got:\n%s", msg)
			}
		})
	}

	if hasCodegraphIndex("") {
		t.Errorf("hasCodegraphIndex(\"\") = true, want false")
	}
}

func TestHighRiskVerifierReminderInPostToolUse_S4(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	runPostToolUseCLI := func(t *testing.T, conv, transcriptPath, toolName string, args map[string]any, toolResp string, errStr string) {
		t.Helper()
		payload := map[string]any{
			"conversationId": conv,
			"cwd":            repo,
			"toolCall": map[string]any{
				"name": toolName,
				"args": args,
			},
		}
		if transcriptPath != "" {
			payload["transcriptPath"] = transcriptPath
		}
		if toolResp != "" {
			payload["toolResponse"] = toolResp
		}
		if errStr != "" {
			payload["error"] = errStr
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("RunCLI post-tool-use failed: %v", err)
		}
		if strings.TrimSpace(out.String()) != "{}" {
			t.Fatalf("PostToolUse must return {}, got %q", out.String())
		}
	}

	assertPreInvocationHasVerifyCheck := func(t *testing.T, conv string, want bool) {
		t.Helper()
		pre := HandlePreInvocation(PreInvocationInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		})
		joined := ""
		for _, step := range pre.InjectSteps {
			if step.SystemMessage != nil {
				joined += step.SystemMessage.SystemMessage + "\n"
			}
		}
		got := strings.Contains(joined, "ODD Verify check:")
		if got != want {
			t.Fatalf("PreInvocation ODD Verify check present=%v, want %v; output=%+v", got, want, pre)
		}
		if want && !strings.Contains(joined, "--telemetry-cwd") {
			t.Errorf("expected --telemetry-cwd guidance in ODD Verify check message, got %q", joined)
		}
	}

	// 1. rdd assess returning high_risk + review_due: true without prior verifier -> injects once; second identical call does NOT duplicate.
	conv1 := "conv-s4-once"
	highRiskDueJSON := `{"tier": "high_risk", "review_due": true, "review_due_reason": "high_risk"}`
	runPostToolUseCLI(t, conv1, "", "run_command", map[string]any{
		"CommandLine": "gentle-odd rdd assess --cwd " + repo + " --committed-only --json",
	}, highRiskDueJSON, "")

	st1 := loadSessionState(conv1)
	if !st1.VerifierReminded || st1.RanVerifier {
		t.Fatalf("unexpected state after first high_risk rdd assess: %+v", st1)
	}
	assertPreInvocationHasVerifyCheck(t, conv1, true)

	// Second identical rdd assess must NOT duplicate reminder.
	runPostToolUseCLI(t, conv1, "", "run_command", map[string]any{
		"CommandLine": "rdd assess --json",
	}, `{"tier":"high_risk","review_due":true}`, "")
	assertPreInvocationHasVerifyCheck(t, conv1, false)

	// Stop must NEVER block just because VerifierReminded is true.
	stopOut := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv1}, TerminationReason: "NO_TOOL_CALL"})
	if stopOut.Decision != "stop" {
		t.Fatalf("expected HandleStop to return stop, got %+v", stopOut)
	}

	// 2. rdd assess returning high_risk + review_due: false (already_reviewed) -> does NOT inject reminder.
	conv2 := "conv-s4-already-reviewed"
	runPostToolUseCLI(t, conv2, "", "run_command", map[string]any{
		"CommandLine": "gentle-odd rdd assess --committed-only --json",
	}, `{"tier": "high_risk", "review_due": false, "review_due_reason": "already_reviewed"}`, "")
	st2 := loadSessionState(conv2)
	if st2.VerifierReminded {
		t.Fatalf("expected VerifierReminded=false when review_due=false, got %+v", st2)
	}
	assertPreInvocationHasVerifyCheck(t, conv2, false)

	// 3. Verifier run via gentle-odd agent run --role gentle-ai-verify (and --role=gentle-ai-verify, run-parallel, and invoke_subagent) marks RanVerifier=true -> suppresses reminder.
	for _, tc := range []struct {
		name     string
		toolName string
		args     map[string]any
		resp     string
	}{
		{
			name:     "agent_run_space",
			toolName: "run_command",
			args:     map[string]any{"CommandLine": "gentle-odd agent run --role gentle-ai-verify --telemetry-cwd " + repo},
		},
		{
			name:     "agent_run_equals",
			toolName: "run_command",
			args:     map[string]any{"CommandLine": "/usr/local/bin/gentle-odd agent run --role=gentle-ai-verify --prompt check"},
		},
		{
			name:     "agent_run_parallel",
			toolName: "run_command",
			args:     map[string]any{"CommandLine": "gentle-odd agent run-parallel --spec /tmp/gentle-ai-verify.json"},
		},
		{
			name:     "invoke_subagent_trimmed_ci",
			toolName: "invoke_subagent",
			args:     map[string]any{"TypeName": " Gentle-AI-Verify ", "Role": "Independent Verifier"},
			resp:     "Created the following subagent: conv-verify-1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conv := "conv-s4-verify-" + tc.name
			runPostToolUseCLI(t, conv, "", tc.toolName, tc.args, tc.resp, "")
			st := loadSessionState(conv)
			if !st.RanVerifier || st.VerifierReminded {
				t.Fatalf("expected RanVerifier=true, VerifierReminded=false, got %+v", st)
			}
			runPostToolUseCLI(t, conv, "", "run_command", map[string]any{
				"CommandLine": "gentle-odd rdd assess --json",
			}, highRiskDueJSON, "")
			assertPreInvocationHasVerifyCheck(t, conv, false)
		})
	}

	// Failed verifier run must NOT mark RanVerifier=true.
	convFailedVerify := "conv-s4-verify-failed"
	runPostToolUseCLI(t, convFailedVerify, "", "run_command", map[string]any{
		"CommandLine": "gentle-odd agent run --role gentle-ai-verify --prompt check",
	}, "", "exit status 1")
	if st := loadSessionState(convFailedVerify); st.RanVerifier {
		t.Fatalf("failed verifier run must not mark RanVerifier=true: %+v", st)
	}

	// Worker prompt mentioning gentle-ai-verify must NOT mark RanVerifier=true.
	convWorkerPrompt := "conv-s4-worker-mention"
	runPostToolUseCLI(t, convWorkerPrompt, "", "run_command", map[string]any{
		"CommandLine": `gentle-odd agent run --role gentle-ai-worker --prompt "Do not run gentle-ai-verify"`,
	}, "", "")
	if st := loadSessionState(convWorkerPrompt); st.RanVerifier {
		t.Fatalf("worker prompt mentioning gentle-ai-verify must not mark RanVerifier=true: %+v", st)
	}

	// REL-001: quoted --prompt containing `--role gentle-ai-verify` must NOT mask actual `--role gentle-ai-worker` or spoof verifier.
	convRel001 := "conv-s4-rel001"
	runPostToolUseCLI(t, convRel001, "", "invoke_subagent", map[string]any{"TypeName": "gentle-ai-verify"}, "", "")
	if st := loadSessionState(convRel001); !st.RanVerifier {
		t.Fatalf("expected RanVerifier=true before REL-001 worker check, got %+v", st)
	}
	runPostToolUseCLI(t, convRel001, "", "run_command", map[string]any{
		"CommandLine": `gentle-odd agent run --prompt "verify with --role gentle-ai-verify later" --role gentle-ai-worker`,
	}, "", "")
	if st := loadSessionState(convRel001); st.RanVerifier || st.VerifierReminded {
		t.Fatalf("expected worker with --role inside --prompt to classify as worker and reset RanVerifier=false, got %+v", st)
	}
	for _, spoofCmd := range []string{
		`gentle-odd agent run --prompt "verify with --role gentle-ai-verify later"`,
		`gentle-odd agent run --prompt="--role gentle-ai-verify"`,
		`gentle-odd agent run --prompt --role gentle-ai-verify`,
	} {
		convSpoof := "conv-s4-spoof-" + strconv.Itoa(len(spoofCmd))
		runPostToolUseCLI(t, convSpoof, "", "run_command", map[string]any{"CommandLine": spoofCmd}, "", "")
		if st := loadSessionState(convSpoof); st.RanVerifier {
			t.Fatalf("prompt flag value %q must not classify as verifier: %+v", spoofCmd, st)
		}
	}

	// REL-002 / RES-002: undelivered reminder queued on last tool call of turn 1 must reset VerifierReminded when turn 2 clears PendingNotices before draining.
	convUndelivered := "conv-s4-rel002-undelivered"
	turn1Payload, _ := json.Marshal(map[string]any{
		"conversationId": convUndelivered,
		"cwd":            repo,
		"lastUserInput":  "turn 1 request",
		"toolCall":       map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "gentle-odd rdd assess --json"}},
		"toolResponse":   highRiskDueJSON,
	})
	var relOut bytes.Buffer
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(turn1Payload), &relOut); err != nil {
		t.Fatalf("turn 1 post-tool-use failed: %v", err)
	}
	if st := loadSessionState(convUndelivered); !st.VerifierReminded || len(st.PendingNotices) != 1 {
		t.Fatalf("expected VerifierReminded=true and 1 pending notice at end of turn 1, got %+v", st)
	}
	// Turn 2 begins with new user input before turn 1 PreInvocation drained PendingNotices.
	turn2Pre := HandlePreInvocation(PreInvocationInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convUndelivered, LastUserInput: "turn 2 request"},
	})
	if len(turn2Pre.InjectSteps) != 0 {
		t.Fatalf("expected stale turn 1 notice cleared on turn 2 start, got %+v", turn2Pre)
	}
	if st := loadSessionState(convUndelivered); st.VerifierReminded {
		t.Fatalf("expected VerifierReminded reset to false when undelivered reminder was cleared on turn change, got %+v", st)
	}
	// Subsequent rdd assess in turn 2 must re-queue and deliver the reminder.
	turn2AssessPayload, _ := json.Marshal(map[string]any{
		"conversationId": convUndelivered,
		"cwd":            repo,
		"lastUserInput":  "turn 2 request",
		"toolCall":       map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "gentle-odd rdd assess --json"}},
		"toolResponse":   highRiskDueJSON,
	})
	relOut.Reset()
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(turn2AssessPayload), &relOut); err != nil {
		t.Fatalf("turn 2 post-tool-use failed: %v", err)
	}
	turn2PreAfter := HandlePreInvocation(PreInvocationInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convUndelivered, LastUserInput: "turn 2 request"},
	})
	if len(turn2PreAfter.InjectSteps) == 0 || !strings.Contains(turn2PreAfter.InjectSteps[0].SystemMessage.SystemMessage, "ODD Verify check:") {
		t.Fatalf("expected subsequent rdd assess in turn 2 to deliver ODD Verify check, got %+v", turn2PreAfter)
	}

	// 4 & 5. Editing odd/tasks/feature.md does NOT reset RanVerifier; editing non-odd/ repo file or running worker DOES reset RanVerifier so subsequent rdd assess reminds again.
	convCycle := "conv-s4-cycle"
	runPostToolUseCLI(t, convCycle, "", "invoke_subagent", map[string]any{
		"TypeName": "gentle-ai-verify",
		"Role":     "Verifier",
	}, "Created the following subagent: conv-v", "")
	if st := loadSessionState(convCycle); !st.RanVerifier {
		t.Fatalf("expected RanVerifier=true, got %+v", st)
	}

	// Edit odd/tasks/feature.md (relative & absolute) and external scratch -> RanVerifier stays true.
	for _, p := range []string{
		"odd/tasks/feature.md",
		filepath.Join(repo, "odd", "tasks", "other.md"),
		filepath.Join(t.TempDir(), "scratch.go"),
	} {
		runPostToolUseCLI(t, convCycle, "", "edit_file", map[string]any{"Path": p}, "", "")
		if st := loadSessionState(convCycle); !st.RanVerifier {
			t.Fatalf("editing %q must NOT reset RanVerifier, got %+v", p, st)
		}
	}
	runPostToolUseCLI(t, convCycle, "", "run_command", map[string]any{
		"CommandLine": "gentle-odd rdd assess --json",
	}, highRiskDueJSON, "")
	assertPreInvocationHasVerifyCheck(t, convCycle, false)

	// Reset via non-odd/ file edit -> RanVerifier=false -> rdd assess reminds again.
	runPostToolUseCLI(t, convCycle, "", "write_file", map[string]any{
		"Path": filepath.Join(repo, "scripts", "src", "app.go"),
	}, "", "")
	if st := loadSessionState(convCycle); st.RanVerifier || st.VerifierReminded {
		t.Fatalf("non-odd write must reset RanVerifier and VerifierReminded, got %+v", st)
	}
	runPostToolUseCLI(t, convCycle, "", "run_command", map[string]any{
		"CommandLine": "gentle-odd rdd assess --json",
	}, highRiskDueJSON, "")
	assertPreInvocationHasVerifyCheck(t, convCycle, true)

	// Reset via each worker/fix-agent invocation form -> RanVerifier=false -> rdd assess reminds again.
	for _, tc := range []struct {
		name     string
		toolName string
		args     map[string]any
	}{
		{
			name:     "invoke_subagent_worker",
			toolName: "invoke_subagent",
			args:     map[string]any{"TypeName": "gentle-ai-worker"},
		},
		{
			name:     "invoke_subagent_jd_fix",
			toolName: "invoke_subagent",
			args:     map[string]any{"TypeName": "jd-fix-agent"},
		},
		{
			name:     "agent_run_worker",
			toolName: "run_command",
			args:     map[string]any{"CommandLine": "gentle-odd agent run --role gentle-ai-worker --prompt T1"},
		},
		{
			name:     "agent_run_jd_fix",
			toolName: "run_command",
			args:     map[string]any{"CommandLine": "gentle-odd agent run --role=jd-fix-agent --prompt fix"},
		},
		{
			name:     "agent_run_parallel_worker",
			toolName: "run_command",
			args:     map[string]any{"CommandLine": "gentle-odd agent run-parallel --spec /tmp/gentle-ai-worker.json"},
		},
	} {
		t.Run("reset_"+tc.name, func(t *testing.T) {
			conv := "conv-s4-" + tc.name
			runPostToolUseCLI(t, conv, "", "invoke_subagent", map[string]any{"TypeName": "gentle-ai-verify"}, "", "")
			if st := loadSessionState(conv); !st.RanVerifier {
				t.Fatalf("expected RanVerifier=true before reset, got %+v", st)
			}
			runPostToolUseCLI(t, conv, "", tc.toolName, tc.args, "", "")
			if st := loadSessionState(conv); st.RanVerifier || st.VerifierReminded {
				t.Fatalf("expected %s to reset RanVerifier and VerifierReminded, got %+v", tc.name, st)
			}
			runPostToolUseCLI(t, conv, "", "run_command", map[string]any{
				"CommandLine": "gentle-odd rdd assess --json",
			}, highRiskDueJSON, "")
			assertPreInvocationHasVerifyCheck(t, conv, true)
		})
	}

	// 6. Child processes (GENTLE_ODD_CHILD=1 and native subagent via TranscriptPath) never get ODD Verify check or mutate verifier state.
	convEnvChild := "conv-s4-env-child"
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	runPostToolUseCLI(t, convEnvChild, "", "run_command", map[string]any{
		"CommandLine": "gentle-odd rdd assess --json",
	}, highRiskDueJSON, "")
	clearChildEnv(t)
	if st := loadSessionState(convEnvChild); st.VerifierReminded || len(st.PendingNotices) > 0 {
		t.Fatalf("GENTLE_ODD_CHILD=1 must never trigger ODD Verify check, got %+v", st)
	}
	assertPreInvocationHasVerifyCheck(t, convEnvChild, false)

	childTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	childLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Work\n\n## Allowed edit surfaces\n- src/auth/**\n"}` + "\n"
	if err := os.WriteFile(childTranscript, []byte(childLines), 0o600); err != nil {
		t.Fatal(err)
	}
	convNativeChild := "conv-s4-native-child"
	runPostToolUseCLI(t, convNativeChild, childTranscript, "invoke_subagent", map[string]any{"TypeName": "gentle-ai-verify"}, "", "")
	runPostToolUseCLI(t, convNativeChild, childTranscript, "run_command", map[string]any{
		"CommandLine": "gentle-odd rdd assess --json",
	}, highRiskDueJSON, "")
	if st := loadSessionState(convNativeChild); st.RanVerifier || st.VerifierReminded || len(st.PendingNotices) > 0 {
		t.Fatalf("native child must never update verifier state or trigger ODD Verify check, got %+v", st)
	}
	assertPreInvocationHasVerifyCheck(t, convNativeChild, false)
}

func TestPerSessionHookIsolationAndConcurrentStop(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	pinInheritProfileForRoles(t, repo, "gentle-ai-explore")
	convA := "conv-A-session-1111"
	convB := "conv-B-session-2222"

	errCh := make(chan error, 2)
	go func() {
		_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: convA, ModelName: "gemini-4-neon-high"})
		_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convA}})
		preCmd := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./a", "toolSummary": "test-a"}},
		})
		if preCmd.Decision != "allow" {
			errCh <- errors.New("convA run_command not allowed")
			return
		}
		preSub := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
			ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: map[string]any{"TypeName": "research", "Model": "flash"}},
		})
		if preSub.Decision != "allow" {
			errCh <- errors.New("convA invoke_subagent not allowed")
			return
		}
		errCh <- nil
	}()
	go func() {
		_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: convB, ModelName: "claude-sonnet-5-5-high"})
		_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convB}})
		preCmd := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: convB},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./b", "toolSummary": "test-b"}},
		})
		if preCmd.Decision != "allow" {
			errCh <- errors.New("convB run_command not allowed")
			return
		}
		preSub := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: convB},
			ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: map[string]any{"TypeName": "gentle-ai-explore", "Model": "inherit"}},
		})
		if preSub.Decision != "allow" {
			errCh <- errors.New("convB invoke_subagent not allowed")
			return
		}
		errCh <- nil
	}()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}

	// Run HandleStop(convA) concurrently with active convB hook activity under -race.
	idle := true
	startGate := make(chan struct{})
	stopCh := make(chan StopOutput, 1)
	convBActivityErrCh := make(chan error, 1)
	go func() {
		<-startGate
		stopCh <- HandleStop(StopInput{
			CommonInput:       CommonInput{Cwd: repo, ConversationID: convA},
			TerminationReason: "NO_TOOL_CALL",
			FullyIdle:         &idle,
		})
	}()
	go func() {
		<-startGate
		for i := 0; i < 5; i++ {
			_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convB}})
			_ = HandlePostToolUse(PostToolUseInput{
				CommonInput: CommonInput{Cwd: repo, ConversationID: convB},
				ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": filepath.Join(repo, "b.go")}},
			})
		}
		convBActivityErrCh <- nil
	}()
	close(startGate)
	stopA := <-stopCh
	if err := <-convBActivityErrCh; err != nil {
		t.Fatal(err)
	}
	if stopA.Decision != "stop" {
		t.Fatalf("HandleStop(convA) = %+v, want stop", stopA)
	}

	if _, err := os.Stat(telemetry.RepoStatePath(repo)); !os.IsNotExist(err) {
		t.Fatalf("legacy RepoStatePath must not be written when session ID is present; stat err=%v", err)
	}

	stA, err := telemetry.LoadSessionState(repo, convA)
	if err != nil {
		t.Fatal(err)
	}
	stB, err := telemetry.LoadSessionState(repo, convB)
	if err != nil {
		t.Fatal(err)
	}

	if stA.Session.State != "idle" || stA.Session.ConversationID != convA {
		t.Errorf("convA session = %+v, want idle with ConversationID=%s", stA.Session, convA)
	}
	if len(stA.Jobs) != 1 || stA.Jobs[0].Command != "go test ./a" || stA.Jobs[0].Status != "done" {
		t.Errorf("convA jobs = %+v, want 1 done job go test ./a", stA.Jobs)
	}
	if len(stA.Agents) != 1 || stA.Agents[0].Role != "research" || stA.Agents[0].Status != "done" {
		t.Errorf("convA agents = %+v, want 1 done native research agent", stA.Agents)
	}

	if stB.Session.State != "working" || stB.Session.ConversationID != convB {
		t.Errorf("convB session clobbered by convA Stop: %+v", stB.Session)
	}
	if len(stB.Jobs) != 1 || stB.Jobs[0].Command != "go test ./b" || stB.Jobs[0].Status != "running" {
		t.Errorf("convB running job affected by convA Stop: %+v", stB.Jobs)
	}
	if len(stB.Agents) != 1 || stB.Agents[0].Role != "gentle-ai-explore" || stB.Agents[0].Status != "running" {
		t.Errorf("convB running native agent affected by convA Stop: %+v", stB.Agents)
	}
}

func TestHookScopeBindingNewAndResumeAndEnvFallback(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	scopeID := "scope-hook-follow-1"
	t.Setenv(telemetry.EnvSessionScope, scopeID)
	if err := telemetry.InitScope(scopeID, repo); err != nil {
		t.Fatal(err)
	}

	convA := "conv-follow-aaaa1111"
	convB := "conv-follow-bbbb2222"

	// 1. Initial session convA binds scope.
	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: convA})
	if got, found := telemetry.ResolveScopeConversation(scopeID, repo); !found || got != convA {
		t.Fatalf("ResolveScopeConversation after SessionStart convA = (%q, %v), want (%q, true)", got, found, convA)
	}

	// 2. /new switches to convB -> scope rebinds to convB and convB starts clean.
	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: convB})
	if got, found := telemetry.ResolveScopeConversation(scopeID, repo); !found || got != convB {
		t.Fatalf("ResolveScopeConversation after /new convB = (%q, %v), want (%q, true)", got, found, convB)
	}
	stB, err := telemetry.LoadSessionState(repo, convB)
	if err != nil {
		t.Fatal(err)
	}
	if stB.Session.TaskFile != "" || len(stB.Jobs) != 0 || len(stB.Agents) != 0 || len(stB.Models) != 0 {
		t.Fatalf("fresh /new convB should start clean, got %+v", stB)
	}

	// 3. /resume back to convA via PreInvocation with env fallback (empty in.ConversationID).
	t.Setenv(telemetry.EnvAntigravityConversationID, convA)
	_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo}})
	if got, found := telemetry.ResolveScopeConversation(scopeID, repo); !found || got != convA {
		t.Fatalf("ResolveScopeConversation after /resume convA = (%q, %v), want (%q, true)", got, found, convA)
	}
	stA, err := telemetry.LoadSessionState(repo, convA)
	if err != nil {
		t.Fatal(err)
	}
	if stA.Session.State != "working" || stA.Session.ConversationID != convA {
		t.Fatalf("env fallback PreInvocation did not update convA: %+v", stA.Session)
	}
}

func TestSessionScopedTaskFileRecording(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	convA := "conv-task-aaaa1111"
	convB := "conv-task-bbbb2222"

	// 1. read_file on odd/tasks/demo.md must NOT set TaskFile.
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
		ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": filepath.Join(repo, "odd", "tasks", "demo.md")}},
	})
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
		ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": filepath.Join(repo, "odd", "tasks", "demo.md")}},
	})
	stA, _ := telemetry.LoadSessionState(repo, convA)
	if stA.Session.TaskFile != "" {
		t.Fatalf("read_file must not set TaskFile, got %q", stA.Session.TaskFile)
	}

	// 2. Writing non-task files or outside-repo task files must NOT set TaskFile.
	outsideRepo := initHookRepo(t)
	for _, p := range []string{
		filepath.Join(repo, "README.md"),
		filepath.Join(repo, "scripts", "src", "main.go"),
		filepath.Join(repo, "odd", "other", "demo.md"),
		filepath.Join(repo, "odd", "tasks", "sub", "nested.md"),
		filepath.Join(repo, "odd", "tasks", "notes.txt"),
		filepath.Join(outsideRepo, "odd", "tasks", "demo.md"),
	} {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
			ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": p}},
		})
	}
	stA, _ = telemetry.LoadSessionState(repo, convA)
	if stA.Session.TaskFile != "" {
		t.Fatalf("non-task or external writes must not set TaskFile, got %q", stA.Session.TaskFile)
	}

	// 3. Errored write on odd/tasks/demo.md must NOT set TaskFile.
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(repo, "odd", "tasks", "demo.md")}},
		Error:       "permission denied",
	})
	stA, _ = telemetry.LoadSessionState(repo, convA)
	if stA.Session.TaskFile != "" {
		t.Fatalf("errored write must not set TaskFile, got %q", stA.Session.TaskFile)
	}

	// 4. Denied PreToolUse write must NOT set TaskFile (even on .env or full-delegation non-task).
	preDenied := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(repo, ".env")}},
	})
	if preDenied.Decision != "force_ask" {
		t.Fatalf("expected force_ask on .env, got %+v", preDenied)
	}
	stA, _ = telemetry.LoadSessionState(repo, convA)
	if stA.Session.TaskFile != "" {
		t.Fatalf("non-allowed PreToolUse must not set TaskFile, got %q", stA.Session.TaskFile)
	}

	// 5. Successful write_file/edit_file on odd/tasks/demo.md sets TaskFile on convA ONLY (leaving convB empty).
	// Use a symlinked alias path to verify canonical repoRoot / symlink handling (like macOS /var -> /private/var).
	symlinkAlias := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(repo, symlinkAlias); err != nil {
		t.Fatal(err)
	}
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: symlinkAlias, ConversationID: convA},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(symlinkAlias, "odd", "tasks", "demo.md")}},
	})
	stA, _ = telemetry.LoadSessionState(repo, convA)
	if stA.Session.TaskFile != "odd/tasks/demo.md" {
		t.Fatalf("convA TaskFile = %q, want %q", stA.Session.TaskFile, "odd/tasks/demo.md")
	}
	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: convB})
	stB, _ := telemetry.LoadSessionState(repo, convB)
	if stB.Session.TaskFile != "" {
		t.Fatalf("convB TaskFile leaked from convA: %q", stB.Session.TaskFile)
	}

	// 6. edit_file / write_to_file / replace_file_content / multi_replace_file_content update TaskFile.
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convA},
		ToolCall:    ToolCallPayload{Name: "replace_file_content", Args: map[string]any{"TargetFile": "odd/tasks/second.md"}},
	})
	stA, _ = telemetry.LoadSessionState(repo, convA)
	if stA.Session.TaskFile != "odd/tasks/second.md" {
		t.Fatalf("convA TaskFile after replace_file_content = %q, want %q", stA.Session.TaskFile, "odd/tasks/second.md")
	}
}

func TestChildHooksDoNotTouchSessionStateOrScopeBinding(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	scopeID := "scope-parent-protected"
	parentConv := "conv-parent-11111111"
	childConv := "conv-child-22222222"

	if err := telemetry.InitScope(scopeID, repo); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.BindScope(scopeID, repo, parentConv); err != nil {
		t.Fatal(err)
	}
	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: parentConv})

	// Headless child with GENTLE_ODD_CHILD=1 + scope env + parent/child convIDs.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["odd/tasks/**"]`)
	t.Setenv(telemetry.EnvSessionScope, scopeID)
	t.Setenv(telemetry.EnvAntigravityConversationID, childConv)

	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: childConv})
	_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: childConv}})
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: childConv},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git status"}},
	})
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: childConv},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(repo, "odd", "tasks", "child.md")}},
	})
	_ = HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: childConv}})
	clearChildEnv(t)

	// Scope must still point to parentConv.
	if got, found := telemetry.ResolveScopeConversation(scopeID, repo); !found || got != parentConv {
		t.Fatalf("child hook rebound scope: got (%q, %v), want (%q, true)", got, found, parentConv)
	}
	// Child session file must not be created.
	if _, err := os.Stat(telemetry.SessionStatePath(repo, childConv)); !os.IsNotExist(err) {
		t.Fatalf("child hook created session state file %s (err=%v)", telemetry.SessionStatePath(repo, childConv), err)
	}
	// Parent session state must remain idle with empty TaskFile.
	stP, err := telemetry.LoadSessionState(repo, parentConv)
	if err != nil {
		t.Fatal(err)
	}
	if stP.Session.State != "idle" || stP.Session.TaskFile != "" {
		t.Fatalf("child hook mutated parent session state: %+v", stP.Session)
	}
}

func TestPostToolUseInvokeSubagentAttachesConversationPerSession(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_BRAIN_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	pinInheritProfileForRoles(t, repo, "gentle-ai-explore")
	convA := "conv-subattach-aaaa1111"
	convB := "conv-subattach-bbbb2222"
	subA := "aaaaaaaa-1111-4111-8111-111111111111"
	subB := "bbbbbbbb-2222-4222-8222-222222222222"
	subLegacy := "cccccccc-3333-4333-8333-333333333333"

	runInvokePostTool := func(convID, subConvID string) error {
		pre := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: convID},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "gentle-ai-explore", "Model": "inherit"},
			},
		})
		if pre.Decision != "allow" {
			return errors.New("invoke_subagent PreToolUse not allowed")
		}
		payload, err := json.Marshal(map[string]any{
			"conversationId": convID,
			"cwd":            repo,
			"toolCall": map[string]any{
				"name": "invoke_subagent",
				"args": map[string]any{"TypeName": "gentle-ai-explore", "Model": "inherit"},
			},
			"toolResponse": "Created the following subagent: conversationId: " + subConvID,
		})
		if err != nil {
			return err
		}
		var out bytes.Buffer
		return RunCLI([]string{"post-tool-use"}, bytes.NewReader(payload), &out)
	}

	errCh := make(chan error, 2)
	go func() { errCh <- runInvokePostTool(convA, subA) }()
	go func() { errCh <- runInvokePostTool(convB, subB) }()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}

	if _, err := os.Stat(telemetry.RepoStatePath(repo)); !os.IsNotExist(err) {
		t.Fatalf("legacy RepoStatePath must not be written for session-scoped PostToolUse; stat err=%v", err)
	}

	stA, err := telemetry.LoadSessionState(repo, convA)
	if err != nil {
		t.Fatal(err)
	}
	if len(stA.Agents) != 1 || stA.Agents[0].ConversationID != subA || stA.Agents[0].Status != "running" {
		t.Fatalf("convA agents = %+v, want 1 running agent attached to %s", stA.Agents, subA)
	}
	if cur, ok := stA.TranscriptCursors[subA]; !ok || !cur.IsSubagent {
		t.Fatalf("convA missing subagent cursor for %s: %+v", subA, stA.TranscriptCursors)
	}
	if _, leaked := stA.TranscriptCursors[subB]; leaked {
		t.Fatalf("convB subagent %s leaked into convA cursors", subB)
	}

	stB, err := telemetry.LoadSessionState(repo, convB)
	if err != nil {
		t.Fatal(err)
	}
	if len(stB.Agents) != 1 || stB.Agents[0].ConversationID != subB || stB.Agents[0].Status != "running" {
		t.Fatalf("convB agents = %+v, want 1 running agent attached to %s", stB.Agents, subB)
	}
	if cur, ok := stB.TranscriptCursors[subB]; !ok || !cur.IsSubagent {
		t.Fatalf("convB missing subagent cursor for %s: %+v", subB, stB.TranscriptCursors)
	}
	if _, leaked := stB.TranscriptCursors[subA]; leaked {
		t.Fatalf("convA subagent %s leaked into convB cursors", subA)
	}

	// Legacy (empty sessionID) must still attach cleanly to RepoStatePath without affecting convA/convB.
	if err := runInvokePostTool("", subLegacy); err != nil {
		t.Fatal(err)
	}
	stLeg, err := telemetry.LoadRepoState(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(stLeg.Agents) != 1 || stLeg.Agents[0].ConversationID != subLegacy || stLeg.Agents[0].Status != "running" {
		t.Fatalf("legacy agents = %+v, want 1 running agent attached to %s", stLeg.Agents, subLegacy)
	}
	if cur, ok := stLeg.TranscriptCursors[subLegacy]; !ok || !cur.IsSubagent {
		t.Fatalf("legacy missing subagent cursor for %s: %+v", subLegacy, stLeg.TranscriptCursors)
	}
	stAAfter, _ := telemetry.LoadSessionState(repo, convA)
	if _, leaked := stAAfter.TranscriptCursors[subLegacy]; leaked {
		t.Fatalf("legacy subagent %s leaked into convA", subLegacy)
	}
}

func TestNativeChildRootConversationEnvGuard_RISK001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	scopeID := "scope-risk001"
	rootConv := "conv-root-11111111"
	childConv := "conv-native-child-22222222"

	if err := telemetry.InitScope(scopeID, repo); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.BindScope(scopeID, repo, rootConv); err != nil {
		t.Fatal(err)
	}
	t.Setenv(telemetry.EnvSessionScope, scopeID)
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", rootConv)

	if !isNativeChild(CommonInput{ConversationID: childConv}) {
		t.Fatalf("expected isNativeChild=true when ANTIGRAVITY_ROOT_CONVERSATION_ID (%s) != ConversationID (%s)", rootConv, childConv)
	}
	if !isAnyChild(CommonInput{ConversationID: childConv}) {
		t.Fatalf("expected isAnyChild=true when ANTIGRAVITY_ROOT_CONVERSATION_ID (%s) != ConversationID (%s)", rootConv, childConv)
	}
	if isNativeChild(CommonInput{ConversationID: rootConv}) {
		t.Fatalf("expected isNativeChild=false when ConversationID equals ANTIGRAVITY_ROOT_CONVERSATION_ID (%s)", rootConv)
	}

	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: childConv})
	_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: childConv}})
	writeOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: childConv},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(repo, "odd", "tasks", "hijack.md")}},
	})
	if writeOut.Decision != "deny" {
		t.Fatalf("expected native child write_file without surfaces to be denied, got %+v", writeOut)
	}
	subOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: childConv},
		ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: map[string]any{"TypeName": "research"}},
	})
	if subOut.Decision != "deny" {
		t.Fatalf("expected native child nested invoke_subagent to be denied, got %+v", subOut)
	}
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: childConv},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": filepath.Join(repo, "odd", "tasks", "hijack.md")}},
	})
	_ = HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: childConv}})

	if got, found := telemetry.ResolveScopeConversation(scopeID, repo); !found || got != rootConv {
		t.Fatalf("native child hijacked scope: got (%q, %v), want (%q, true)", got, found, rootConv)
	}
	if _, err := os.Stat(telemetry.SessionStatePath(repo, childConv)); !os.IsNotExist(err) {
		t.Fatalf("native child created session state file %s (err=%v)", telemetry.SessionStatePath(repo, childConv), err)
	}
}

func TestResolveODDTaskRelPathRejectsSymlinkEscapes_RISK002(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	outside := t.TempDir()
	outsideSecret := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(outsideSecret, []byte("# secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tasksDir := filepath.Join(repo, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink file inside odd/tasks pointing outside repo (existing target).
	outsideLink := filepath.Join(tasksDir, "escape.md")
	if err := os.Symlink(outsideSecret, outsideLink); err != nil {
		t.Fatal(err)
	}
	if rel, ok := resolveODDTaskRelPath(repo, repo, outsideLink); ok {
		t.Fatalf("expected symlink pointing outside repo to be rejected, got (%q, true)", rel)
	}

	// 2. Dangling symlink file inside odd/tasks pointing outside repo.
	danglingLink := filepath.Join(tasksDir, "dangling.md")
	if err := os.Symlink(filepath.Join(outside, "missing.md"), danglingLink); err != nil {
		t.Fatal(err)
	}
	if rel, ok := resolveODDTaskRelPath(repo, repo, danglingLink); ok {
		t.Fatalf("expected dangling symlink pointing outside repo to be rejected, got (%q, true)", rel)
	}

	// 3. Symlink file inside odd/tasks pointing to non-tasks file inside repo.
	insideEscape := filepath.Join(tasksDir, "readme-link.md")
	if err := os.Symlink(filepath.Join(repo, "README.md"), insideEscape); err != nil {
		t.Fatal(err)
	}
	if rel, ok := resolveODDTaskRelPath(repo, repo, insideEscape); ok {
		t.Fatalf("expected symlink pointing outside odd/tasks to be rejected, got (%q, true)", rel)
	}

	// PostToolUse write on symlink escape must NOT record TaskFile.
	conv := "conv-risk002-1111"
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall:    ToolCallPayload{Name: "write_file", Args: map[string]any{"Path": outsideLink}},
	})
	st, _ := telemetry.LoadSessionState(repo, conv)
	if st.Session.TaskFile != "" {
		t.Fatalf("symlink escape recorded TaskFile=%q, want empty", st.Session.TaskFile)
	}

	// 4. odd/tasks directory itself is a symlink pointing outside repo.
	repo2 := initHookRepo(t)
	outsideTasks := filepath.Join(t.TempDir(), "outside-tasks")
	if err := os.MkdirAll(outsideTasks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo2, "odd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTasks, filepath.Join(repo2, "odd", "tasks")); err != nil {
		t.Fatal(err)
	}
	if rel, ok := resolveODDTaskRelPath(repo2, repo2, filepath.Join(repo2, "odd", "tasks", "evil.md")); ok {
		t.Fatalf("expected symlinked odd/tasks dir pointing outside repo to be rejected, got (%q, true)", rel)
	}

	// 5. Legitimate non-existent or existing file directly under odd/tasks succeeds.
	if rel, ok := resolveODDTaskRelPath(repo, repo, filepath.Join(tasksDir, "legit.md")); !ok || rel != "odd/tasks/legit.md" {
		t.Fatalf("expected valid odd/tasks/legit.md to succeed, got (%q, %v)", rel, ok)
	}
}

func TestErroredInvokeSubagentDoesNotAttachUUID_RISK003(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_BRAIN_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	pinInheritProfileForRoles(t, repo, "gentle-ai-explore")
	conv := "conv-risk003-1111"
	bogusUUID := "dddddddd-4444-4444-8444-444444444444"

	pre := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			Name: "invoke_subagent",
			Args: map[string]any{"TypeName": "gentle-ai-explore", "Model": "inherit"},
		},
	})
	if pre.Decision != "allow" {
		t.Fatalf("expected allow, got %+v", pre)
	}

	payload, err := json.Marshal(map[string]any{
		"conversationId": conv,
		"cwd":            repo,
		"toolCall": map[string]any{
			"name": "invoke_subagent",
			"args": map[string]any{"TypeName": "gentle-ai-explore", "Model": "inherit"},
		},
		"error":        "invoke_subagent failed for conversationId: " + bogusUUID,
		"toolResponse": "Error spawning conversationId: " + bogusUUID,
		"exitCode":     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(payload), &out); err != nil {
		t.Fatal(err)
	}

	st, err := telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 || st.Agents[0].Status != "failed" {
		t.Fatalf("expected 1 failed agent, got %+v", st.Agents)
	}
	if st.Agents[0].ConversationID != "" {
		t.Fatalf("errored invoke_subagent attached unrelated UUID %q", st.Agents[0].ConversationID)
	}
	if _, ok := st.TranscriptCursors[bogusUUID]; ok {
		t.Fatalf("errored invoke_subagent attached transcript cursor for %s", bogusUUID)
	}
}

func TestDelayedStopDoesNotRebindScope_REL003(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	scopeID := "scope-rel003"
	t.Setenv(telemetry.EnvSessionScope, scopeID)
	if err := telemetry.InitScope(scopeID, repo); err != nil {
		t.Fatal(err)
	}

	convOld := "conv-old-11111111"
	convNew := "conv-new-22222222"

	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: convOld})
	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: convNew})
	if got, found := telemetry.ResolveScopeConversation(scopeID, repo); !found || got != convNew {
		t.Fatalf("scope after convNew SessionStart = (%q, %v), want (%q, true)", got, found, convNew)
	}

	// Delayed Stop from convOld must NOT rebind scope away from convNew.
	idle := true
	stopOut := HandleStop(StopInput{
		CommonInput:       CommonInput{Cwd: repo, ConversationID: convOld},
		TerminationReason: "NO_TOOL_CALL",
		FullyIdle:         &idle,
	})
	if stopOut.Decision != "stop" {
		t.Fatalf("HandleStop(convOld) = %+v, want stop", stopOut)
	}
	if got, found := telemetry.ResolveScopeConversation(scopeID, repo); !found || got != convNew {
		t.Fatalf("delayed Stop rebound scope to %q (found=%v), want %q", got, found, convNew)
	}
}

func TestHookSessionStateUsesEnvSessionIDFallback_REL001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	convA := "conv-env-aaaa1111"
	convB := "conv-env-bbbb2222"

	t.Setenv(telemetry.EnvAntigravityConversationID, convA)
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "main.go")}},
	})

	if !loadSessionState(convA).MutatedFiles {
		t.Fatalf("expected MutatedFiles=true under %s via ANTIGRAVITY_CONVERSATION_ID fallback", convA)
	}
	if loadSessionState("default").MutatedFiles {
		t.Fatalf("expected default session state NOT to be mutated when ANTIGRAVITY_CONVERSATION_ID is set")
	}

	// Different env session must not inherit convA's MutatedFiles stop reminder.
	t.Setenv(telemetry.EnvAntigravityConversationID, convB)
	stopB := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo}, TerminationReason: "NO_TOOL_CALL"})
	if stopB.Decision != "stop" {
		t.Fatalf("expected convB Stop decision=stop, got %+v", stopB)
	}

	// convA sees its own MutatedFiles via env fallback.
	t.Setenv(telemetry.EnvAntigravityConversationID, convA)
	stopA := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo}, TerminationReason: "NO_TOOL_CALL"})
	if stopA.Decision != "continue" {
		t.Fatalf("expected convA Stop decision=continue once, got %+v", stopA)
	}
}

func TestPostToolUseCommitSliceGuardsAndDedup_S3(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initRepoWithCommit(t, "README.md")
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("checkout", "-b", "feat/s3-slice")

	writeLines := func(rel string, n int) {
		t.Helper()
		var sb strings.Builder
		sb.WriteString("package demo\n\n")
		for i := 0; i < n; i++ {
			sb.WriteString("var line" + strconv.Itoa(i) + " = " + strconv.Itoa(i) + "\n")
		}
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeLines("src/a.go", 10)
	runGit("add", "src/a.go")
	runGit("commit", "-m", "initial feature commit")
	head1 := runGit("rev-parse", "HEAD")

	postCommitCLI := func(conv string, extraPayload map[string]any) {
		t.Helper()
		payload := map[string]any{
			"conversationId": conv,
			"cwd":            repo,
			"toolCall": map[string]any{
				"name": "run_command",
				"args": map[string]any{"CommandLine": `git commit -m "wip"`},
			},
		}
		for k, v := range extraPayload {
			payload[k] = v
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("RunCLI post-tool-use: %v", err)
		}
	}

	drainNotices := func(conv string) string {
		t.Helper()
		pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv}})
		var parts []string
		for _, s := range pre.InjectSteps {
			if s.SystemMessage != nil {
				parts = append(parts, s.SystemMessage.SystemMessage)
			}
		}
		return strings.Join(parts, "\n")
	}

	// 1. Failed git commit calls must NEVER emit Commit slice:
	failCases := []struct {
		name  string
		extra map[string]any
	}{
		{name: "error_string", extra: map[string]any{"error": "exit status 128"}},
		{name: "nonzero_exitCode", extra: map[string]any{"exitCode": 128}},
		{name: "nonzero_exit_code", extra: map[string]any{"exit_code": 1}},
		{name: "exited_with_code_text", extra: map[string]any{"toolResponse": "Command exited with code 128\nfatal: Unable to create '/repo/.git/index.lock': File exists."}},
		{name: "stderr_fatal_index_lock", extra: map[string]any{"stderr": "fatal: Unable to create '/repo/.git/index.lock': File exists."}},
		{name: "nothing_to_commit", extra: map[string]any{"toolResponse": "On branch feat/s3-slice\nnothing to commit, working tree clean"}},
		{name: "nothing_added_to_commit", extra: map[string]any{"toolResponse": "On branch feat/s3-slice\nUntracked files:\n  foo.txt\nnothing added to commit but untracked files present"}},
		{name: "multiline_last_exit_code_nonzero", extra: map[string]any{"toolResponse": "pre-commit hook exited with code 0\nRunning commit...\nCommand exited with code 1"}},
		{name: "multiline_last_exit_status_nonzero", extra: map[string]any{"toolResponse": "hook exit status 0\nfinal exit status 128"}},
	}
	for _, tc := range failCases {
		t.Run("failed_"+tc.name, func(t *testing.T) {
			conv := "conv-s3-fail-" + tc.name
			postCommitCLI(conv, tc.extra)
			if msg := drainNotices(conv); strings.Contains(msg, "Commit slice:") {
				t.Fatalf("failed git commit (%s) must not emit Commit slice, got %q", tc.name, msg)
			}
			st := loadSessionState(conv)
			if st.LastCommitSliceHead != "" || st.SliceOverBudgetWarned {
				t.Fatalf("failed git commit mutated slice state: %+v", st)
			}
		})
	}

	// 2. Successful commit (even with "error" in commit subject) emits Commit slice once,
	// and repeating PostToolUse on unchanged HEAD suppresses duplicate notice.
	conv := "conv-s3-main"
	postCommitCLI(conv, map[string]any{
		"exitCode":     0,
		"toolResponse": "[feat/s3-slice abc1234] fix error handling\n 1 file changed, 12 insertions(+)",
	})
	msg1 := drainNotices(conv)
	if !strings.Contains(msg1, "Commit slice:") {
		t.Fatalf("expected Commit slice notice on successful commit, got %q", msg1)
	}
	if st := loadSessionState(conv); st.LastCommitSliceHead != head1 || st.SliceOverBudgetWarned {
		t.Fatalf("unexpected state after under-budget commit: %+v (want head=%s, over=false)", st, head1)
	}

	// Unchanged HEAD -> suppressed.
	postCommitCLI(conv, map[string]any{"exitCode": 0})
	if dup := drainNotices(conv); strings.Contains(dup, "Commit slice:") {
		t.Fatalf("expected unchanged-HEAD Commit slice to be suppressed, got %q", dup)
	}

	// 3. Over-budget (>400 lines) emits full warning once, deduplicates on subsequent over-budget commit,
	// resets when lines drop <=400, and warns again if lines exceed 400 later.
	writeLines("src/big.go", 420)
	runGit("add", "src/big.go")
	runGit("commit", "-m", "grow past 400 lines")
	postCommitCLI(conv, map[string]any{"exitCode": 0})
	overMsg1 := drainNotices(conv)
	if !strings.Contains(overMsg1, "Commit slice:") || !strings.Contains(overMsg1, "Past the ~400-line slice:") {
		t.Fatalf("expected first over-budget commit to include full warning, got %q", overMsg1)
	}
	if st := loadSessionState(conv); !st.SliceOverBudgetWarned {
		t.Fatalf("expected SliceOverBudgetWarned=true after first over-budget commit")
	}

	// Second over-budget commit (new HEAD, still >400): no repeated "Past the ~400-line slice".
	writeLines("src/big.go", 440)
	runGit("add", "src/big.go")
	runGit("commit", "-m", "still over 400 lines")
	postCommitCLI(conv, map[string]any{"exitCode": 0})
	overMsg2 := drainNotices(conv)
	if !strings.Contains(overMsg2, "Commit slice:") {
		t.Fatalf("expected concise Commit slice count on subsequent commit, got %q", overMsg2)
	}
	if strings.Contains(overMsg2, "Past the ~400-line slice") {
		t.Fatalf("expected repeated over-budget warning to be suppressed, got %q", overMsg2)
	}

	// Shrink back <=400 lines -> SliceOverBudgetWarned resets to false.
	writeLines("src/big.go", 200)
	runGit("add", "src/big.go")
	runGit("commit", "-m", "trim under 400 lines")
	postCommitCLI(conv, map[string]any{"exitCode": 0})
	underMsg := drainNotices(conv)
	if !strings.Contains(underMsg, "Commit slice:") || !strings.Contains(underMsg, "lines left before the ~400-line slice") {
		t.Fatalf("expected under-budget slice notice after shrinking <=400, got %q", underMsg)
	}
	if st := loadSessionState(conv); st.SliceOverBudgetWarned {
		t.Fatalf("expected SliceOverBudgetWarned reset to false when <=400, got %+v", st)
	}

	// Grow back >400 lines -> full over-budget warning fires again.
	writeLines("src/big.go", 430)
	runGit("add", "src/big.go")
	runGit("commit", "-m", "grow past 400 again")
	postCommitCLI(conv, map[string]any{"exitCode": 0})
	overMsg3 := drainNotices(conv)
	if !strings.Contains(overMsg3, "Past the ~400-line slice:") {
		t.Fatalf("expected over-budget warning to fire again after <=400 reset, got %q", overMsg3)
	}
}

func TestStopHookDocsOnlyAndFailedWriteExemption_S4(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)

	// 1. Docs-only writes do NOT set MutatedFiles or block Stop, while odd/tasks/*.md still records TaskFile.
	docsCases := []struct {
		name     string
		tool     string
		path     string
		taskFile string
	}{
		{name: "changelog", tool: "edit_file", path: filepath.Join(repo, "CHANGELOG.md")},
		{name: "readme", tool: "write_file", path: filepath.Join(repo, "README.md")},
		{name: "odd_task", tool: "write_file", path: filepath.Join(repo, "odd", "tasks", "demo.md"), taskFile: "odd/tasks/demo.md"},
		{name: "docs_markdown", tool: "edit_file", path: filepath.Join(repo, "docs", "guide.md")},
		{name: "docs_text", tool: "write_to_file", path: filepath.Join(repo, "docs", "notes.txt")},
		{name: "license", tool: "write_file", path: filepath.Join(repo, "LICENSE")},
		{name: "notice", tool: "write_file", path: filepath.Join(repo, "NOTICE")},
		{name: "authors", tool: "write_file", path: filepath.Join(repo, "AUTHORS")},
		{name: "changelog_noext", tool: "write_file", path: filepath.Join(repo, "CHANGELOG")},
		{name: "license_txt", tool: "write_file", path: filepath.Join(repo, "LICENSE.txt")},
		{name: "notice_txt", tool: "write_file", path: filepath.Join(repo, "NOTICE.txt")},
		{name: "readme_txt", tool: "write_file", path: filepath.Join(repo, "README.txt")},
	}
	for _, tc := range docsCases {
		t.Run("docs_"+tc.name, func(t *testing.T) {
			conv := "conv-s4-docs-" + tc.name
			_ = HandlePostToolUse(PostToolUseInput{
				CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
				ToolCall:    ToolCallPayload{Name: tc.tool, Args: map[string]any{"Path": tc.path}},
			})
			if st := loadSessionState(conv); st.MutatedFiles {
				t.Fatalf("docs-only write %q set MutatedFiles=true", tc.path)
			}
			stopOut := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv}, TerminationReason: "NO_TOOL_CALL"})
			if stopOut.Decision != "stop" {
				t.Fatalf("docs-only write %q blocked Stop: %+v", tc.path, stopOut)
			}
			if tc.taskFile != "" {
				tel, err := telemetry.LoadSessionState(repo, conv)
				if err != nil {
					t.Fatal(err)
				}
				if tel.Session.TaskFile != tc.taskFile {
					t.Fatalf("odd/tasks write TaskFile = %q, want %q", tel.Session.TaskFile, tc.taskFile)
				}
			}
		})
	}

	// 2. Failed writes to source code do NOT set MutatedFiles or block Stop.
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{name: "error_field", payload: map[string]any{"error": "permission denied"}},
		{name: "exitCode_nonzero", payload: map[string]any{"exitCode": 1}},
		{name: "exit_code_nonzero", payload: map[string]any{"exit_code": 2}},
	} {
		t.Run("failed_write_"+tc.name, func(t *testing.T) {
			conv := "conv-s4-fail-" + tc.name
			body := map[string]any{
				"conversationId": conv,
				"cwd":            repo,
				"toolCall": map[string]any{
					"name": "edit_file",
					"args": map[string]any{"Path": filepath.Join(repo, "scripts", "src", "main.go")},
				},
			}
			for k, v := range tc.payload {
				body[k] = v
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(raw), &out); err != nil {
				t.Fatalf("RunCLI post-tool-use: %v", err)
			}
			if st := loadSessionState(conv); st.MutatedFiles {
				t.Fatalf("failed code write (%s) set MutatedFiles=true", tc.name)
			}
			stopOut := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv}, TerminationReason: "NO_TOOL_CALL"})
			if stopOut.Decision != "stop" {
				t.Fatalf("failed code write (%s) blocked Stop: %+v", tc.name, stopOut)
			}
		})
	}

	// 3. Successful code/script/non-md edits (including build/dependency .txt files) STILL block Stop once until verified.
	for _, rel := range []string{"scripts/src/main.go", "docs/demo.js", "hooks.json", "requirements.txt", "CMakeLists.txt", "backend/requirements.txt"} {
		t.Run("code_edit_"+rel, func(t *testing.T) {
			conv := "conv-s4-code-" + strings.ReplaceAll(rel, "/", "_")
			_ = HandlePostToolUse(PostToolUseInput{
				CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
				ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, filepath.FromSlash(rel))}},
			})
			if st := loadSessionState(conv); !st.MutatedFiles {
				t.Fatalf("expected non-docs edit %q to set MutatedFiles=true", rel)
			}
			stop1 := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv}, TerminationReason: "NO_TOOL_CALL"})
			if stop1.Decision != "continue" {
				t.Fatalf("expected code edit %q to block Stop once, got %+v", rel, stop1)
			}
		})
	}

	// 4. Code edit followed by docs-only edit still blocks Stop.
	convMixed := "conv-s4-mixed"
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convMixed},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "scripts", "src", "main.go")}},
	})
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: convMixed},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "README.md")}},
	})
	stopMixed := HandleStop(StopInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convMixed}, TerminationReason: "NO_TOOL_CALL"})
	if stopMixed.Decision != "continue" {
		t.Fatalf("expected code+docs edits to still block Stop once, got %+v", stopMixed)
	}
}

func TestODDMappingTriggerRefinement_S5(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)

	// 1. Metadata paths (odd/tasks/, skills/, rules/, .gemini/) are excluded from DiscoveryCalls.
	convMeta := "conv-s5-meta"
	for _, p := range []string{
		"odd/tasks/audit.md",
		filepath.Join(repo, "odd", "tasks", "other.md"),
		"skills/rdd-4r-review/SKILL.md",
		filepath.Join(repo, "skills", "gentle-ai", "SKILL.md"),
		"rules/AGENTS.md",
		filepath.Join(repo, "rules", "AGENTS.md"),
		"/Users/alice/.gemini/antigravity-cli/mcp/engram.json",
	} {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: convMeta, Cwd: repo, LastUserInput: "audit"},
			ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": p}},
		})
	}
	if st := loadSessionState(convMeta); st.DiscoveryCalls != 0 {
		t.Fatalf("expected metadata reads to leave DiscoveryCalls=0, got %d (%+v)", st.DiscoveryCalls, st)
	}
	preMeta := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: convMeta, Cwd: repo, LastUserInput: "audit"}})
	if len(preMeta.InjectSteps) != 0 {
		t.Fatalf("expected no ODD Mapping trigger for metadata reads, got %+v", preMeta)
	}

	// 2. Duplicate normalized path reads within the same turn do not inflate DiscoveryCalls.
	convDedup := "conv-s5-dedup"
	for _, p := range []string{
		"scripts/src/handlers.go",
		"./scripts/src/handlers.go",
		filepath.Join(repo, "scripts", "src", "handlers.go"),
		filepath.Join(repo, "scripts", "src", "..", "src", "handlers.go"),
		"scripts/src/handlers.go",
	} {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: convDedup, Cwd: repo, LastUserInput: "inspect handlers"},
			ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": p}},
		})
	}
	if st := loadSessionState(convDedup); st.DiscoveryCalls != 1 || len(st.SeenDiscoveryPaths) != 1 {
		t.Fatalf("expected duplicate path reads to deduplicate to 1 call, got calls=%d seen=%v", st.DiscoveryCalls, st.SeenDiscoveryPaths)
	}
	preDedup := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: convDedup, Cwd: repo, LastUserInput: "inspect handlers"}})
	if len(preDedup.InjectSteps) != 0 {
		t.Fatalf("expected no ODD Mapping trigger for deduplicated reads, got %+v", preDedup)
	}

	// 3. gentle-odd agent run-parallel resets DiscoveryCalls and SeenDiscoveryPaths,
	// and >3 unique source files genuinely triggers ODD Mapping trigger.
	convTrigger := "conv-s5-trigger"
	for _, p := range []string{"src/a.go", "src/b.go", "src/c.go"} {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "fix auth"},
			ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": filepath.Join(repo, p)}},
		})
	}
	if st := loadSessionState(convTrigger); st.DiscoveryCalls != 3 {
		t.Fatalf("expected 3 unique discovery calls, got %d", st.DiscoveryCalls)
	}

	// agent run-parallel (including custom binary path / extra spacing) resets discovery counters.
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "fix auth"},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "/usr/local/bin/gentle-odd  agent  run-parallel --spec /tmp/explore.json"}},
	})
	if st := loadSessionState(convTrigger); st.DiscoveryCalls != 0 || len(st.SeenDiscoveryPaths) != 0 || st.BudgetWarned {
		t.Fatalf("expected agent run-parallel to reset DiscoveryCalls/SeenDiscoveryPaths/BudgetWarned, got %+v", st)
	}

	// Re-reading a/b/c after reset counts 3 again (because SeenDiscoveryPaths reset), then 4th unique file triggers.
	for _, p := range []string{"src/a.go", "src/b.go", "src/c.go"} {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "fix auth"},
			ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": filepath.Join(repo, p)}},
		})
	}
	preBefore := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "fix auth"}})
	if len(preBefore.InjectSteps) != 0 {
		t.Fatalf("expected 3 unique files not to trigger ODD Mapping trigger yet, got %+v", preBefore)
	}

	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "fix auth"},
		ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": filepath.Join(repo, "src/d.go")}},
	})
	preAfter := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "fix auth"}})
	if len(preAfter.InjectSteps) != 1 || !strings.Contains(preAfter.InjectSteps[0].SystemMessage.SystemMessage, "ODD Mapping trigger") {
		t.Fatalf("expected >3 unique source files to fire ODD Mapping trigger, got %+v", preAfter)
	}

	// 4. New user input resets DiscoveryCalls, BudgetWarned, and SeenDiscoveryPaths;
	// list_dir/grep_search with DirectoryPath/SearchPath also deduplicate per turn.
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "new user turn"},
		ToolCall:    ToolCallPayload{Name: "list_dir", Args: map[string]any{"DirectoryPath": filepath.Join(repo, "src")}},
	})
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{ConversationID: convTrigger, Cwd: repo, LastUserInput: "new user turn"},
		ToolCall:    ToolCallPayload{Name: "grep_search", Args: map[string]any{"SearchPath": "src"}},
	})
	if st := loadSessionState(convTrigger); st.DiscoveryCalls != 1 || len(st.SeenDiscoveryPaths) != 1 || st.BudgetWarned {
		t.Fatalf("expected new user turn reset + list_dir/grep_search dedup to 1 call, got %+v", st)
	}

	// 5. Repo located under /tmp/.../skills/my-app/ with nested src/rules/auth.go and pkg/skills/match.ts
	// must NOT be excluded from DiscoveryCalls, while repo-root odd/tasks/, skills/, rules/, and /.gemini/ ARE excluded.
	skillsRepo := filepath.Join(t.TempDir(), "skills", "my-app")
	if err := os.MkdirAll(skillsRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	initCmd := exec.Command("git", "init", "-b", "main")
	initCmd.Dir = skillsRepo
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init skillsRepo: %v %s", err, string(out))
	}

	convNested := "conv-s5-nested-skills-repo"
	for _, p := range []string{
		filepath.Join(skillsRepo, "src", "rules", "auth.go"),
		"pkg/skills/match.ts",
		filepath.Join(skillsRepo, "pkg", "skills", "match.ts"), // deduplicates with pkg/skills/match.ts
		filepath.Join(skillsRepo, "src", "other.go"),
		filepath.Join(skillsRepo, "src", "more.go"),
	} {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: convNested, Cwd: skillsRepo, LastUserInput: "inspect app"},
			ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": p}},
		})
	}
	if st := loadSessionState(convNested); st.DiscoveryCalls != 4 {
		t.Fatalf("expected 4 source discovery calls inside %s (nested rules/skills must count), got %d (%+v)", skillsRepo, st.DiscoveryCalls, st)
	}
	preNested := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: convNested, Cwd: skillsRepo, LastUserInput: "inspect app"}})
	if len(preNested.InjectSteps) != 1 || !strings.Contains(preNested.InjectSteps[0].SystemMessage.SystemMessage, "ODD Mapping trigger") {
		t.Fatalf("expected ODD Mapping trigger for >3 unique source reads in %s, got %+v", skillsRepo, preNested)
	}

	convNestedMeta := "conv-s5-nested-skills-meta"
	for _, p := range []string{
		"odd/tasks/foo.md",
		filepath.Join(skillsRepo, "odd", "tasks", "foo.md"),
		"skills/foo/SKILL.md",
		filepath.Join(skillsRepo, "skills", "foo", "SKILL.md"),
		"rules/AGENTS.md",
		filepath.Join(skillsRepo, "rules", "AGENTS.md"),
		"/Users/alice/.gemini/antigravity-cli/mcp/engram.json",
	} {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: convNestedMeta, Cwd: skillsRepo, LastUserInput: "inspect meta"},
			ToolCall:    ToolCallPayload{Name: "read_file", Args: map[string]any{"Path": p}},
		})
	}
	if st := loadSessionState(convNestedMeta); st.DiscoveryCalls != 0 {
		t.Fatalf("expected repo-root odd/tasks, skills, rules, and .gemini reads to stay excluded in %s, got %d (%+v)", skillsRepo, st.DiscoveryCalls, st)
	}
}

func TestVerificationExitCodeTextCheckAndStop_REL002(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)

	runPostToolCLI := func(t *testing.T, conv, toolName string, args map[string]any, extra map[string]any) {
		t.Helper()
		payload := map[string]any{
			"conversationId": conv,
			"cwd":            repo,
			"lastUserInput":  "fix bug",
			"toolCall": map[string]any{
				"name": toolName,
				"args": args,
			},
		}
		for k, v := range extra {
			payload[k] = v
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := RunCLI([]string{"post-tool-use"}, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("RunCLI post-tool-use: %v", err)
		}
	}

	failCases := []struct {
		name  string
		extra map[string]any
	}{
		{
			name:  "toolResponse_command_exited_with_code_1",
			extra: map[string]any{"toolResponse": "FAIL\tpkg\nCommand exited with code 1"},
		},
		{
			name:  "stderr_exit_status_2",
			extra: map[string]any{"stderr": "exit status 2"},
		},
		{
			name:  "multiline_last_exit_code_nonzero",
			extra: map[string]any{"toolResponse": "Command exited with code 0\nCommand exited with code 1"},
		},
		{
			name:  "structured_exitCode_1",
			extra: map[string]any{"exitCode": 1},
		},
		{
			name:  "error_string",
			extra: map[string]any{"error": "exit status 1"},
		},
	}

	for _, tc := range failCases {
		t.Run("fail_"+tc.name, func(t *testing.T) {
			conv := "conv-rel002-fail-" + tc.name
			runPostToolCLI(t, conv, "edit_file", map[string]any{"Path": filepath.Join(repo, "scripts", "src", "main.go")}, nil)
			runPostToolCLI(t, conv, "run_command", map[string]any{"CommandLine": "go test ./..."}, tc.extra)

			st := loadSessionState(conv)
			if !st.MutatedFiles {
				t.Fatalf("expected MutatedFiles=true, got %+v", st)
			}
			if st.RanVerification {
				t.Fatalf("failing verification (%s) must NOT set RanVerification=true, got %+v", tc.name, st)
			}
			stopOut := HandleStop(StopInput{
				CommonInput:       CommonInput{Cwd: repo, ConversationID: conv},
				TerminationReason: "NO_TOOL_CALL",
			})
			if stopOut.Decision != "continue" {
				t.Fatalf("expected HandleStop to return continue after failed verification (%s), got %+v", tc.name, stopOut)
			}
		})
	}

	passCases := []struct {
		name  string
		extra map[string]any
	}{
		{
			name:  "toolResponse_command_exited_with_code_0",
			extra: map[string]any{"toolResponse": "ok\tpkg\nCommand exited with code 0"},
		},
		{
			name:  "multiline_last_exit_code_0",
			extra: map[string]any{"toolResponse": "subtest exited with code 1\nCommand exited with code 0"},
		},
		{
			name:  "structured_exitCode_0_overrides_text",
			extra: map[string]any{"exitCode": 0, "toolResponse": "log mentions Command exited with code 1"},
		},
		{
			name:  "empty_response_succeeds",
			extra: nil,
		},
	}

	for _, tc := range passCases {
		t.Run("pass_"+tc.name, func(t *testing.T) {
			conv := "conv-rel002-pass-" + tc.name
			runPostToolCLI(t, conv, "edit_file", map[string]any{"Path": filepath.Join(repo, "scripts", "src", "main.go")}, nil)
			runPostToolCLI(t, conv, "run_command", map[string]any{"CommandLine": "go test ./..."}, tc.extra)

			st := loadSessionState(conv)
			if !st.RanVerification {
				t.Fatalf("passing verification (%s) must set RanVerification=true, got %+v", tc.name, st)
			}
			stopOut := HandleStop(StopInput{
				CommonInput:       CommonInput{Cwd: repo, ConversationID: conv},
				TerminationReason: "NO_TOOL_CALL",
			})
			if stopOut.Decision != "stop" {
				t.Fatalf("expected HandleStop to return stop after passing verification (%s), got %+v", tc.name, stopOut)
			}
		})
	}
}

func TestChildCmdCwdConflictFailClosed_RISK001(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	otherDir := t.TempDir()

	// 1. GENTLE_ODD_CHILD=1 (worker and verifier) must fail closed on conflicting cwd alias keys
	// even for allowlisted commands like "go test ./..." and "git status".
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["src/**"]`)

	for _, role := range []string{"gentle-ai-worker", "gentle-ai-verify"} {
		t.Setenv(runner.EnvRole, role)
		for _, cmd := range []string{"go test ./...", "git status"} {
			out := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo},
				ToolCall: ToolCallPayload{
					Name: "run_command",
					Args: map[string]any{
						"CommandLine":      cmd,
						"Cwd":              repo,
						"WorkingDirectory": otherDir,
					},
				},
			})
			if out.Decision != "deny" {
				t.Fatalf("role=%s cmd=%q with conflicting Cwd/WorkingDirectory = %+v, want deny", role, cmd, out)
			}
		}
	}

	// 2. Native child (TranscriptPath) must also fail closed on conflicting cwd alias keys.
	clearChildEnv(t)
	nativeTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	nativeLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Work\n\n## Allowed edit surfaces\n- src/**\n"}` + "\n"
	if err := os.WriteFile(nativeTranscript, []byte(nativeLines), 0o600); err != nil {
		t.Fatal(err)
	}
	nativeOut := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: nativeTranscript},
		ToolCall: ToolCallPayload{
			Name: "run_command",
			Args: map[string]any{
				"CommandLine": "git status",
				"Cwd":         repo,
				"cwd":         repo,
			},
		},
	})
	if nativeOut.Decision != "deny" {
		t.Fatalf("native child with conflicting Cwd/cwd = %+v, want deny", nativeOut)
	}
}

func TestChildSessionStartMCPBoundaryNotice_S2c(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	// 1. Headless child SessionStart includes MCP boundary notice alongside hygiene and codegraph lines.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")

	for _, withCodegraph := range []bool{false, true} {
		repo := initHookRepo(t)
		if withCodegraph {
			if err := os.MkdirAll(filepath.Join(repo, ".codegraph"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		childOut := HandleSessionStart(CommonInput{Cwd: repo})
		if len(childOut.InjectSteps) != 1 || childOut.InjectSteps[0].SystemMessage == nil {
			t.Fatalf("expected 1 SystemMessage for child SessionStart, got %+v", childOut)
		}
		msg := childOut.InjectSteps[0].SystemMessage.SystemMessage
		for _, want := range []string{
			"MCP BOUNDARY:",
			"gentle_design*",
			"mem_*",
			"codegraph_*",
			"auto-denied",
			"coordinator",
			"read_file",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("child SessionStart (withCodegraph=%v) missing %q in:\n%s", withCodegraph, want, msg)
			}
		}
		if strings.Contains(msg, "You may use codegraph_explore") {
			t.Errorf("child SessionStart (withCodegraph=%v) contradicts MCP BOUNDARY by recommending codegraph_explore:\n%s", withCodegraph, msg)
		}
	}

	// 2. Parent SessionStart must NOT emit the child-only MCP boundary notice.
	clearChildEnv(t)
	parentRepo := initHookRepo(t)
	parentOut := HandleSessionStart(CommonInput{Cwd: parentRepo})
	if len(parentOut.InjectSteps) != 1 || parentOut.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage for parent SessionStart, got %+v", parentOut)
	}
	parentMsg := parentOut.InjectSteps[0].SystemMessage.SystemMessage
	if strings.Contains(parentMsg, "MCP BOUNDARY:") || strings.Contains(parentMsg, "HEADLESS COMMAND HYGIENE:") {
		t.Fatalf("parent SessionStart must not emit child-only notices, got:\n%s", parentMsg)
	}
}

func TestPreToolUseChildBuildAndNodeCheck_S5(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	scratch := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "apps", "web", "index.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "app.js"), []byte("console.log(2)\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	invoke := func(cmd, cwd string) string {
		return HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: cwd},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		}).Decision
	}

	// 1. Bounded worker with valid surfaces allows build, exec next build, and contained node --check.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["apps/web/**"]`)

	for _, cmd := range []string{"pnpm build", "pnpm exec next build --no-lint", "node --check apps/web/index.js"} {
		if got := invoke(cmd, repo); got != "allow" {
			t.Errorf("worker with surfaces cmd=%q = %s, want allow", cmd, got)
		}
	}
	for _, cmd := range []string{"pnpm exec next dev", "node --check ../outside.js", `node -e "1"`} {
		if got := invoke(cmd, repo); got != "deny" {
			t.Errorf("worker with surfaces cmd=%q = %s, want deny", cmd, got)
		}
	}

	// 2. Worker without surfaces (readOnly=true) denies build.
	t.Setenv(runner.EnvAllowedSurfaces, "")
	if got := invoke("pnpm build", repo); got != "deny" {
		t.Errorf("worker without surfaces pnpm build = %s, want deny", got)
	}

	// 3. Read-only explorer denies build/next build, allows contained node --check.
	t.Setenv(runner.EnvRole, "gentle-ai-explore")
	if got := invoke("pnpm build", repo); got != "deny" {
		t.Errorf("explore pnpm build = %s, want deny", got)
	}
	if got := invoke("pnpm exec next build", repo); got != "deny" {
		t.Errorf("explore next build = %s, want deny", got)
	}
	if got := invoke("node --check apps/web/index.js", repo); got != "allow" {
		t.Errorf("explore node --check = %s, want allow", got)
	}

	// 4. Verifier on repoRoot denies build; verifier in disjoint temp scratch allows build/next build/node --check.
	t.Setenv(runner.EnvRole, "gentle-ai-verify")
	if got := invoke("pnpm build", repo); got != "deny" {
		t.Errorf("verify on repoRoot pnpm build = %s, want deny", got)
	}
	for _, cmd := range []string{"pnpm build", "pnpm exec next build", "node --check app.js"} {
		if got := invoke(cmd, scratch); got != "allow" {
			t.Errorf("verify in disjoint scratch cmd=%q = %s, want allow", cmd, got)
		}
	}
	if got := invoke("pnpm -C "+repo+" build", scratch); got != "deny" {
		t.Errorf("verify in scratch targeting repoRoot = %s, want deny", got)
	}
}

func TestChildWriterBuildCwdContainmentAndBackslash_T5a(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	outside := t.TempDir()
	frontend := filepath.Join(repo, "frontend")
	if err := os.MkdirAll(frontend, 0o755); err != nil {
		t.Fatal(err)
	}
	escapeCwd := filepath.Join(repo, "escape-cwd")
	if err := os.Symlink(outside, escapeCwd); err != nil {
		t.Fatal(err)
	}

	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["frontend/**"]`)

	invokeWith := func(cmd, inCwd, argCwd string) string {
		args := map[string]any{"CommandLine": cmd}
		if argCwd != "" {
			args["Cwd"] = argCwd
		}
		return HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: inCwd},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: args},
		}).Decision
	}

	// 1. Writer with Cwd outside repoRoot (literal /outside, outside temp dir, or symlink escaping repoRoot) must be DENIED.
	for _, tc := range []struct {
		name   string
		inCwd  string
		argCwd string
	}{
		{name: "arg_literal_outside", inCwd: repo, argCwd: "/outside"},
		{name: "input_literal_outside", inCwd: "/outside"},
		{name: "arg_temp_outside", inCwd: repo, argCwd: outside},
		{name: "arg_symlink_escape", inCwd: repo, argCwd: escapeCwd},
	} {
		for _, cmd := range []string{"pnpm build", "pnpm exec next build"} {
			if got := invokeWith(cmd, tc.inCwd, tc.argCwd); got != "deny" {
				t.Errorf("%s cmd=%q = %s, want deny", tc.name, cmd, got)
			}
		}
	}

	// 2. Writer with Cwd at repoRoot or contained subdirectory frontend is ALLOWED.
	for _, goodCwd := range []string{repo, frontend} {
		for _, cmd := range []string{"pnpm build", "pnpm exec next build"} {
			if got := invokeWith(cmd, goodCwd, ""); got != "allow" {
				t.Errorf("goodCwd=%q cmd=%q = %s, want allow", goodCwd, cmd, got)
			}
			if got := invokeWith(cmd, repo, goodCwd); got != "allow" {
				t.Errorf("argCwd=%q cmd=%q = %s, want allow", goodCwd, cmd, got)
			}
		}
	}

	// 3. POSIX backslash symlink `a\b` -> outside is DENIED across pnpm/tsc/node --check.
	if os.PathSeparator == '/' {
		if err := os.WriteFile(filepath.Join(outside, "tsconfig.json"), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "secret.js"), []byte("console.log(1)\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(repo, `a\b`)); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []string{
			`pnpm --dir 'a\b' build`,
			`pnpm -C 'a\b' exec next build`,
			`pnpm -C 'a\b' exec node --check secret.js`,
			`tsc -p 'a\b/tsconfig.json'`,
			`tsc --noEmit -p 'a\b/tsconfig.json'`,
		} {
			if got := invokeWith(cmd, repo, ""); got != "deny" {
				t.Errorf("backslash symlink cmd=%q = %s, want deny", cmd, got)
			}
		}
	}
}

func TestChildGoDashCWorkingDirAndActionableHints_S1_2(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	outside := t.TempDir()
	scratch := t.TempDir()
	otherScratch := t.TempDir()

	repoBackend := filepath.Join(repo, "backend")
	scratchBackend := filepath.Join(scratch, "backend")
	if err := os.MkdirAll(repoBackend, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(scratchBackend, 0o755); err != nil {
		t.Fatal(err)
	}
	repoEscape := filepath.Join(repo, "escape-dir")
	if err := os.Symlink(outside, repoEscape); err != nil {
		t.Fatal(err)
	}
	scratchEscape := filepath.Join(scratch, "escape-dir")
	if err := os.Symlink(outside, scratchEscape); err != nil {
		t.Fatal(err)
	}

	// 1. Escaping WorkingDirectory / Cwd in child PreToolUse must deny for workers, explorers, verifiers, and native children.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["backend/**"]`)

	for _, role := range []string{"gentle-ai-worker", "gentle-ai-explore"} {
		t.Setenv(runner.EnvRole, role)
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{name: "WorkingDirectory_etc", args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": "/etc"}},
			{name: "Cwd_outside_temp", args: map[string]any{"CommandLine": "git status", "Cwd": outside}},
			{name: "WorkingDirectory_dotdot", args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": "../../outside"}},
			{name: "Cwd_symlink_escape", args: map[string]any{"CommandLine": "ls -la", "Cwd": repoEscape}},
			{name: "WorkingDirectory_symlink_dotdot", args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": "escape-dir/.."}},
		} {
			out := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo},
				ToolCall:    ToolCallPayload{Name: "run_command", Args: tc.args},
			})
			if out.Decision != "deny" {
				t.Errorf("role=%s %s = %+v, want deny", role, tc.name, out)
			}
		}

		// Contained subdir WorkingDirectory / Cwd stays allowed.
		okOut := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": repoBackend}},
		})
		if okOut.Decision != "allow" {
			t.Errorf("role=%s contained WorkingDirectory = %+v, want allow", role, okOut)
		}
	}

	// Native child with escaping WorkingDirectory must also deny.
	clearChildEnv(t)
	nativeTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	nativeLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Work\n\n## Allowed edit surfaces\n- backend/**\n"}` + "\n"
	if err := os.WriteFile(nativeTranscript, []byte(nativeLines), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, badDir := range []string{"/etc", outside, repoEscape, "../../outside"} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, TranscriptPath: nativeTranscript},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "git status", "WorkingDirectory": badDir}},
		})
		if out.Decision != "deny" {
			t.Errorf("native child WorkingDirectory=%q = %+v, want deny", badDir, out)
		}
	}
	if okNative := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, TranscriptPath: nativeTranscript},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": repoBackend}},
	}); okNative.Decision != "allow" {
		t.Errorf("native child contained WorkingDirectory = %+v, want allow", okNative)
	}

	// Verifier in scratch: allows scratch/repo cwd, blocks external/escaping/other-temp WorkingDirectory,
	// allows contained go -C backend and git -C <repoRoot> diff, blocks go -C /etc and git -C /etc.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-verify")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, "")

	for _, badDir := range []string{"/etc", otherScratch, scratchEscape, "../../outside"} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: scratch},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": badDir}},
		})
		if out.Decision != "deny" {
			t.Errorf("verifier in scratch WorkingDirectory=%q = %+v, want deny", badDir, out)
		}
	}
	for _, good := range []struct {
		cmd string
		dir string
	}{
		{cmd: "go -C backend test ./...", dir: ""},
		{cmd: "git -C " + repo + " diff", dir: ""},
		{cmd: "go test ./...", dir: scratchBackend},
		{cmd: "git status", dir: repo},
	} {
		args := map[string]any{"CommandLine": good.cmd}
		if good.dir != "" {
			args["WorkingDirectory"] = good.dir
		}
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: scratch},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: args},
		})
		if out.Decision != "allow" {
			t.Errorf("verifier in scratch cmd=%q dir=%q = %+v, want allow", good.cmd, good.dir, out)
		}
	}
	// Verifier launched with CommonInput.Cwd=repo (even when repo is under temp) can set WorkingDirectory=scratch,
	// while parent of temp-hosted repoRoot must be denied.
	if out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": scratch}},
	}); out.Decision != "allow" {
		t.Errorf("verifier from repo cwd with WorkingDirectory=scratch = %+v, want allow", out)
	}
	if out := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": "go test ./...", "WorkingDirectory": filepath.Dir(repo)}},
	}); out.Decision != "deny" {
		t.Errorf("verifier with WorkingDirectory=parent(repo) = %+v, want deny", out)
	}
	for _, badCmd := range []string{
		"go -C /etc test ./...",
		"go -C ../../.. test ./...",
		"git -C /etc status",
		"git -C ../../outside diff",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: scratch},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": badCmd}},
		})
		if out.Decision != "deny" {
			t.Errorf("verifier in scratch cmd=%q = %+v, want deny", badCmd, out)
		}
	}

	// 2. Actionable hint on cd <subdir> && go ..., go test -C ..., go vet -C ..., and make denials.
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvAllowedSurfaces, `["backend/**"]`)

	for _, cmd := range []string{
		"cd backend && go test ./...",
		"cd backend && go vet ./...",
		"go test -C backend ./...",
		"go vet -C backend ./...",
		"make",
		"make test",
		`sh -c "cd backend && go test ./..."`,
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Fatalf("expected deny for %q, got %+v", cmd, out)
		}
		for _, want := range []string{`go -C <subdir> test ./...`, `go -C <subdir> vet ./...`, "before the subcommand"} {
			if !strings.Contains(out.Reason, want) {
				t.Errorf("denial reason for %q missing hint %q; got: %s", cmd, want, out.Reason)
			}
		}
	}

	// Unrelated denials (such as escaping go -C /etc or cd frontend && pnpm test) should not get the post-subcommand Go hint.
	for _, cmd := range []string{
		"go -C /etc test ./...",
		"cd frontend && pnpm test",
	} {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "run_command", Args: map[string]any{"CommandLine": cmd}},
		})
		if out.Decision != "deny" {
			t.Fatalf("expected deny for %q, got %+v", cmd, out)
		}
		if strings.Contains(out.Reason, "before the subcommand") {
			t.Errorf("unrelated denial for %q should not include Go -C hint; got: %s", cmd, out.Reason)
		}
	}
}

func TestPreToolUseAllowsLiteralBracketedRouteSurfaces(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	routeDir := filepath.Join(repo, "apps", "web", "src", "app", "api", "v1", "[...path]")
	if err := os.MkdirAll(routeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	t.Setenv(runner.EnvRepoRoot, repo)
	t.Setenv(runner.EnvAllowedSurfaces, `["apps/web/src/app/api/v1/[...path]/route.ts","apps/web/src/app/[...slug]/**"]`)

	allowed := []string{
		filepath.Join(routeDir, "route.ts"),
		filepath.Join(repo, "apps", "web", "src", "app", "[...slug]", "page.tsx"),
		filepath.Join(repo, "apps", "web", "src", "app", "[...slug]", "nested", "layout.tsx"),
	}
	for _, target := range allowed {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": target}},
		})
		if out.Decision != "allow" {
			t.Errorf("expected allow for bracketed route %q, got %+v", target, out)
		}
	}

	denied := []string{
		filepath.Join(routeDir, "other.ts"),
		filepath.Join(repo, "apps", "web", "src", "app", "api", "v1", "p", "route.ts"),
		filepath.Join(repo, "apps", "web", "src", "app", "s", "page.tsx"),
		filepath.Join(repo, "apps", "web", "src", "app", "other", "page.tsx"),
	}
	for _, target := range denied {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": target}},
		})
		if out.Decision != "deny" {
			t.Errorf("expected deny for out-of-surface path %q, got %+v", target, out)
		}
	}
}

func TestFullDelegationOrganicOverrideHints(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	if err := profiles.RunCLI([]string{"mode", "set", profiles.ModeFullDelegation, "--scope", "profile", "--cwd", repo}); err != nil {
		t.Fatal(err)
	}

	const wantSessionBase = "FULL DELEGATION MODE ACTIVE: parent MUST NOT edit repository files directly (only odd/tasks/*.md). Delegate every authorized edit to a bounded gentle-ai-worker with explicit Allowed edit surfaces."
	const wantHint = "gentle-odd profile mode set organic --scope repo"
	const wantDenyPrefix = `Gentle ODD full-delegation mode: parent cannot directly edit "src/app.go". Delegate to a bounded gentle-ai-worker with explicit Allowed edit surfaces (via gentle-odd agent run --role gentle-ai-worker --surface ...).`
	const wantSwitchReminder = "For small single-file or creative repos without automated tests, ask the user before switching to repo-scoped organic mode."

	// (a) HandleSessionStart in a git repo under profile-scoped full-delegation includes the repo-scoped organic override hint.
	ssProfile := HandleSessionStart(CommonInput{Cwd: repo})
	if len(ssProfile.InjectSteps) != 1 || ssProfile.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SessionStart message, got %+v", ssProfile)
	}
	profileMsg := ssProfile.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(profileMsg, wantSessionBase) {
		t.Errorf("profile SessionStart missing base message %q; got: %s", wantSessionBase, profileMsg)
	}
	if !strings.Contains(profileMsg, wantHint) {
		t.Errorf("profile SessionStart missing organic override hint %q; got: %s", wantHint, profileMsg)
	}

	// (b) HandleSessionStart in a non-git directory under profile-scoped full-delegation omits the --scope repo hint.
	nonGitDir := t.TempDir()
	ssNonGit := HandleSessionStart(CommonInput{Cwd: nonGitDir})
	if len(ssNonGit.InjectSteps) != 1 || ssNonGit.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 non-git SessionStart message, got %+v", ssNonGit)
	}
	nonGitMsg := ssNonGit.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(nonGitMsg, wantSessionBase) {
		t.Errorf("non-git SessionStart missing base message %q; got: %s", wantSessionBase, nonGitMsg)
	}
	if strings.Contains(nonGitMsg, "profile mode set organic --scope repo") {
		t.Errorf("non-git SessionStart must omit --scope repo command hint; got: %s", nonGitMsg)
	}

	// (d) Profile-scoped full-delegation PreToolUse denial preserves base prefix, omits raw disable command, and includes non-executable user-consent reminder.
	denyProfile := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "app.go")}},
	})
	if denyProfile.Decision != "deny" {
		t.Fatalf("expected deny under profile full-delegation, got %+v", denyProfile)
	}
	if !strings.HasPrefix(denyProfile.Reason, wantDenyPrefix) {
		t.Errorf("profile denial missing exact base prefix %q; got: %s", wantDenyPrefix, denyProfile.Reason)
	}
	if strings.Contains(denyProfile.Reason, "profile mode set") {
		t.Errorf("profile denial must NOT contain raw command 'profile mode set'; got: %s", denyProfile.Reason)
	}
	if !strings.Contains(denyProfile.Reason, "without automated tests") || !strings.Contains(denyProfile.Reason, "ask the user") {
		t.Errorf("profile denial missing consent reminder ('without automated tests' + 'ask the user'); got: %s", denyProfile.Reason)
	}
	if !strings.Contains(denyProfile.Reason, wantSwitchReminder) {
		t.Errorf("profile denial missing exact consent reminder %q; got: %s", wantSwitchReminder, denyProfile.Reason)
	}

	// Switch repo explicitly to repo-scoped full-delegation.
	if err := profiles.RunCLI([]string{"mode", "set", profiles.ModeFullDelegation, "--scope", "repo", "--cwd", repo}); err != nil {
		t.Fatal(err)
	}

	// (c) HandleSessionStart in a git repo under repo-scoped full-delegation omits the switch hint.
	ssRepo := HandleSessionStart(CommonInput{Cwd: repo})
	if len(ssRepo.InjectSteps) != 1 || ssRepo.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SessionStart message, got %+v", ssRepo)
	}
	repoMsg := ssRepo.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(repoMsg, wantSessionBase) {
		t.Errorf("repo SessionStart missing base message %q; got: %s", wantSessionBase, repoMsg)
	}
	if strings.Contains(repoMsg, wantHint) {
		t.Errorf("repo SessionStart must NOT suggest switching to organic when Source==repo; got: %s", repoMsg)
	}

	// (e) Repo-scoped full-delegation PreToolUse denial preserves base prefix and omits the switch reminder.
	denyRepo := HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo},
		ToolCall:    ToolCallPayload{Name: "edit_file", Args: map[string]any{"Path": filepath.Join(repo, "src", "app.go")}},
	})
	if denyRepo.Decision != "deny" {
		t.Fatalf("expected deny under repo full-delegation, got %+v", denyRepo)
	}
	if !strings.HasPrefix(denyRepo.Reason, wantDenyPrefix) {
		t.Errorf("repo denial missing exact base prefix %q; got: %s", wantDenyPrefix, denyRepo.Reason)
	}
	if strings.Contains(denyRepo.Reason, "profile mode set") || strings.Contains(denyRepo.Reason, "ask the user") || strings.Contains(denyRepo.Reason, "without automated tests") {
		t.Errorf("repo denial must NOT include switch reminder when Source==repo; got: %s", denyRepo.Reason)
	}
}

func TestManagedInvokeSubagentGuard_S2(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	pf := profiles.DefaultProfiles()
	pf.Active = "custom"
	pf.Profiles["custom"] = map[string]profiles.RoleRouting{
		"gentle-ai-explore": {Model: "gemini-4-carbon-low", Effort: "low"},
		"gentle-ai-worker":  {Model: "gemini-4-neon-high", Effort: "high"},
		"gentle-ai-verify":  {Model: "claude-sonnet-5-5-high", Effort: "high"},
		"review-risk":       {Model: "claude-opus-5-5-medium", Effort: "medium"},
		"jd-judge-a":        {Model: "gemini-4-neon-high", Effort: ""},
		"jd-fix-agent":      {Model: "claude-sonnet-5-5-high", Effort: "high"},
		// Explicit (inherit) entry for review-readability
		"review-readability": {Model: ""},
	}
	if err := profiles.SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}

	// 1. Managed roles with configured models are DENIED for parent coordinator,
	// with exact replacement command, active profile/model(/effort), and zero native-agent telemetry.
	deniedCases := []struct {
		name       string
		typeKey    string
		typeVal    string
		wantRole   string
		wantModel  string
		wantEffort string
		wantWriter bool
	}{
		{name: "explore_exact", typeKey: "TypeName", typeVal: "gentle-ai-explore", wantRole: "gentle-ai-explore", wantModel: "gemini-4-carbon-low", wantEffort: "low"},
		{name: "explore_trimmed_ci", typeKey: "typeName", typeVal: " Gentle-AI-Explore ", wantRole: "gentle-ai-explore", wantModel: "gemini-4-carbon-low", wantEffort: "low"},
		{name: "worker", typeKey: "TypeName", typeVal: "gentle-ai-worker", wantRole: "gentle-ai-worker", wantModel: "gemini-4-neon-high", wantEffort: "high", wantWriter: true},
		{name: "verify", typeKey: "type_name", typeVal: "gentle-ai-verify", wantRole: "gentle-ai-verify", wantModel: "claude-sonnet-5-5-high", wantEffort: "high"},
		{name: "review_risk", typeKey: "TypeName", typeVal: "review-risk", wantRole: "review-risk", wantModel: "claude-opus-5-5-medium", wantEffort: "medium"},
		{name: "jd_judge_a_no_effort", typeKey: "TypeName", typeVal: "jd-judge-a", wantRole: "jd-judge-a", wantModel: "gemini-4-neon-high", wantEffort: ""},
		{name: "jd_fix_agent", typeKey: "TypeName", typeVal: "jd-fix-agent", wantRole: "jd-fix-agent", wantModel: "claude-sonnet-5-5-high", wantEffort: "high", wantWriter: true},
	}

	for _, tc := range deniedCases {
		t.Run("deny_"+tc.name, func(t *testing.T) {
			conv := "conv-s2-deny-" + tc.name
			out := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
				ToolCall: ToolCallPayload{
					Name: "invoke_subagent",
					Args: map[string]any{tc.typeKey: tc.typeVal, "Role": "Friendly Title"},
				},
			})
			if out.Decision != "deny" {
				t.Fatalf("expected deny for %s=%q, got %+v", tc.typeKey, tc.typeVal, out)
			}
			for _, want := range []string{
				tc.wantRole,
				"custom",
				tc.wantModel,
				"gentle-odd agent run --role " + tc.wantRole,
				"--cwd <repo>",
				"--prompt-file <scratch-file>",
			} {
				if !strings.Contains(out.Reason, want) {
					t.Errorf("denial reason missing %q; got: %s", want, out.Reason)
				}
			}
			if tc.wantEffort != "" && !strings.Contains(out.Reason, "(effort="+tc.wantEffort+")") {
				t.Errorf("denial reason missing effort %q; got: %s", "(effort="+tc.wantEffort+")", out.Reason)
			}
			if tc.wantWriter {
				if !strings.Contains(out.Reason, "--surface <glob>") {
					t.Errorf("writer denial reason missing --surface <glob>; got: %s", out.Reason)
				}
			} else {
				if strings.Contains(out.Reason, "--surface") {
					t.Errorf("non-writer denial reason must not require --surface; got: %s", out.Reason)
				}
				if !strings.Contains(out.Reason, "gentle-odd agent run-parallel --spec <tasks.json>") {
					t.Errorf("non-writer denial reason missing run-parallel hint; got: %s", out.Reason)
				}
			}

			// Verify NO native-agent telemetry entry was recorded on denied invoke_subagent.
			st, err := telemetry.LoadSessionState(repo, conv)
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Agents) != 0 {
				t.Fatalf("denied invoke_subagent recorded native agent telemetry: %+v", st.Agents)
			}
		})
	}

	// 2. Managed role with explicit empty Model ("inherit") is ALLOWED.
	t.Run("allow_inherit_model", func(t *testing.T) {
		conv := "conv-s2-allow-inherit"
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "review-readability", "Role": "Readability Reviewer"},
			},
		})
		if out.Decision != "allow" {
			t.Fatalf("expected allow for inherit role review-readability, got %+v", out)
		}
		st, err := telemetry.LoadSessionState(repo, conv)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Agents) != 1 || st.Agents[0].Role != "review-readability" {
			t.Fatalf("expected native agent telemetry for allowed inherit role, got %+v", st.Agents)
		}
	})

	// 3. Unmanaged native roles (research, image-generator, self) and free-form Role titles are ALLOWED.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "research", args: map[string]any{"TypeName": "research", "Role": "Codebase Researcher"}},
		{name: "image_generator", args: map[string]any{"TypeName": "image-generator", "Role": "Hero Artist"}},
		{name: "self", args: map[string]any{"TypeName": "self", "Role": "Helper"}},
		{name: "research_with_managed_role_title", args: map[string]any{"TypeName": "research", "Role": "gentle-ai-explore helper"}},
		{name: "missing_typename_with_managed_role_title", args: map[string]any{"Role": "gentle-ai-worker"}},
	} {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			out := HandlePreToolUse(PreToolUseInput{
				CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-s2-allow-" + tc.name},
				ToolCall:    ToolCallPayload{Name: "invoke_subagent", Args: tc.args},
			})
			if out.Decision != "allow" {
				t.Fatalf("expected allow for %s (%v), got %+v", tc.name, tc.args, out)
			}
		})
	}

	// 4. Child (headless & native) invoke_subagent of managed role still gets child nested-subagent denial FIRST.
	const wantChildReason = "Gentle ODD child safety: child agents cannot invoke nested subagents."
	t.Run("child_headless_precedence", func(t *testing.T) {
		t.Setenv(runner.EnvChild, "1")
		t.Setenv(runner.EnvRole, "gentle-ai-worker")
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "gentle-ai-explore"},
			},
		})
		if out.Decision != "deny" || out.Reason != wantChildReason {
			t.Fatalf("headless child got %+v, want deny with %q", out, wantChildReason)
		}
	})

	clearChildEnv(t)
	childTranscript := filepath.Join(t.TempDir(), "native-child-s2.jsonl")
	childLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Explore\n"}` + "\n"
	if err := os.WriteFile(childTranscript, []byte(childLines), 0o600); err != nil {
		t.Fatal(err)
	}
		t.Run("child_native_precedence", func(t *testing.T) {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, TranscriptPath: childTranscript},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "gentle-ai-worker"},
			},
		})
		if out.Decision != "deny" || out.Reason != wantChildReason {
			t.Fatalf("native child got %+v, want deny with %q", out, wantChildReason)
		}
	})

	// 5. Conflicting TypeName/typeName/type_name aliases fail closed; identical normalized aliases stay allowed.
	t.Run("deny_conflicting_typename_aliases", func(t *testing.T) {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-s2-conflict"},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "research", "type_name": "gentle-ai-explore"},
			},
		})
		if out.Decision != "deny" {
			t.Fatalf("expected deny for conflicting TypeName aliases, got %+v", out)
		}
		if !strings.Contains(out.Reason, "conflicting TypeName/typeName/type_name") {
			t.Errorf("unexpected conflict denial reason: %s", out.Reason)
		}
	})

	t.Run("allow_identical_typename_aliases", func(t *testing.T) {
		out := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-s2-same-aliases"},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "research", "type_name": " RESEARCH "},
			},
		})
		if out.Decision != "allow" {
			t.Fatalf("expected allow for identical normalized TypeName aliases, got %+v", out)
		}
	})

	// 6. Corrupt/unreadable active profiles.json fails closed for known managed roles, allows unmanaged roles.
	t.Run("profile_error_fail_closed_for_managed_roles", func(t *testing.T) {
		corruptState := t.TempDir()
		t.Setenv("GENTLE_ODD_STATE_DIR", corruptState)
		if err := os.WriteFile(filepath.Join(corruptState, "profiles.json"), []byte("{not valid json"), 0o600); err != nil {
			t.Fatal(err)
		}

		managedOut := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-s2-corrupt-managed"},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "gentle-ai-explore"},
			},
		})
		if managedOut.Decision != "deny" {
			t.Fatalf("expected fail-closed deny for managed role on corrupt profiles.json, got %+v", managedOut)
		}
		for _, want := range []string{"gentle-ai-explore", "gentle-odd agent run --role gentle-ai-explore", "profiles.json"} {
			if !strings.Contains(managedOut.Reason, want) {
				t.Errorf("corrupt profile denial missing %q; got: %s", want, managedOut.Reason)
			}
		}

		unmanagedOut := HandlePreToolUse(PreToolUseInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: "conv-s2-corrupt-research"},
			ToolCall: ToolCallPayload{
				Name: "invoke_subagent",
				Args: map[string]any{"TypeName": "research"},
			},
		})
		if unmanagedOut.Decision != "allow" {
			t.Fatalf("expected allow for unmanaged research role on corrupt profiles.json, got %+v", unmanagedOut)
		}
	})
}

func TestNativeChildSessionStartAndPreInvocationHardening_S3(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	if err := profiles.RunCLI([]string{"mode", "set", profiles.ModeFullDelegation, "--scope", "repo", "--cwd", repo}); err != nil {
		t.Fatal(err)
	}

	parentConv := "conv-s3-parent"
	childConv := "conv-s3-child"

	// Seed parent session state and telemetry.
	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: parentConv})

	// 1. Native child detected via ANTIGRAVITY_ROOT_CONVERSATION_ID != ConversationID
	t.Run("session_start_root_env_child", func(t *testing.T) {
		t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", parentConv)
		out := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: childConv})
		if len(out.InjectSteps) != 1 || out.InjectSteps[0].SystemMessage == nil {
			t.Fatalf("expected 1 bounded native-child SystemMessage, got %+v", out)
		}
		msg := out.InjectSteps[0].SystemMessage.SystemMessage
		if !strings.Contains(msg, "Gentle ODD bounded native child active | depth=1. You are NOT the coordinator. NEVER run gentle-odd CLI commands or spawn nested subagents.") {
			t.Errorf("missing bounded native-child header: %s", msg)
		}
		for _, forbid := range []string{"FULL DELEGATION MODE ACTIVE", "Orchestrator mode:", "Engram:", "Allowed edit surfaces"} {
			if strings.Contains(msg, forbid) {
				t.Errorf("native child SessionStart must not contain %q; got: %s", forbid, msg)
			}
		}
		if _, err := os.Stat(telemetry.SessionStatePath(repo, childConv)); !os.IsNotExist(err) {
			t.Fatalf("native child SessionStart created telemetry file %s", telemetry.SessionStatePath(repo, childConv))
		}
	})

	// 2. Native child detected via transcript [Message] sender=... with Allowed edit surfaces
	t.Run("session_start_transcript_child_with_surfaces", func(t *testing.T) {
		clearChildEnv(t)
		tp := filepath.Join(t.TempDir(), "native-surfaces.jsonl")
		lines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
			`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Do T1\n\n## Allowed edit surfaces\n- src/auth/**\n- src/auth_test.go\n"}` + "\n"
		if err := os.WriteFile(tp, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		txConv := "conv-s3-tx-child"
		out := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: txConv, TranscriptPath: tp})
		if len(out.InjectSteps) != 1 || out.InjectSteps[0].SystemMessage == nil {
			t.Fatalf("expected 1 bounded native-child SystemMessage, got %+v", out)
		}
		msg := out.InjectSteps[0].SystemMessage.SystemMessage
		if !strings.Contains(msg, "Gentle ODD bounded native child active | depth=1.") {
			t.Errorf("missing bounded native-child header: %s", msg)
		}
		if !strings.Contains(msg, `Allowed edit surfaces (enforced at runtime): ["src/auth/**","src/auth_test.go"]`) {
			t.Errorf("missing JSON Allowed edit surfaces line; got: %s", msg)
		}
		for _, forbid := range []string{"FULL DELEGATION MODE ACTIVE", "Orchestrator mode:", "Engram:"} {
			if strings.Contains(msg, forbid) {
				t.Errorf("native child SessionStart must not contain %q; got: %s", forbid, msg)
			}
		}
		if _, err := os.Stat(telemetry.SessionStatePath(repo, txConv)); !os.IsNotExist(err) {
			t.Fatalf("transcript native child SessionStart created telemetry file %s", telemetry.SessionStatePath(repo, txConv))
		}
	})

	// 3. HandlePreInvocation for native child returns empty InjectSteps even when
	// pending notices exist and DiscoveryCalls > EvidenceBudgetMaxCalls, and does not mutate telemetry.
	t.Run("pre_invocation_native_child_empty", func(t *testing.T) {
		clearChildEnv(t)
		nativeConv := "conv-s3-preinv-child"
		st := loadSessionState(nativeConv)
		st.DiscoveryCalls = EvidenceBudgetMaxCalls + 2
		st.PendingNotices = []string{"stale parent notice"}
		if err := saveSessionState(nativeConv, st); err != nil {
			t.Fatal(err)
		}

		t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", parentConv)
		out := HandlePreInvocation(PreInvocationInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: nativeConv, LastUserInput: "work"},
		})
		if len(out.InjectSteps) != 0 {
			t.Fatalf("expected empty InjectSteps for native child PreInvocation, got %+v", out)
		}
		if _, err := os.Stat(telemetry.SessionStatePath(repo, nativeConv)); !os.IsNotExist(err) {
			t.Fatalf("native child PreInvocation created telemetry file %s", telemetry.SessionStatePath(repo, nativeConv))
		}
		after := loadSessionState(nativeConv)
		if len(after.PendingNotices) != 1 || after.BudgetWarned {
			t.Fatalf("native child PreInvocation mutated session notices/budget state: %+v", after)
		}
	})

	// 4. Parent with ANTIGRAVITY_ROOT_CONVERSATION_ID == ANTIGRAVITY_CONVERSATION_ID and empty JSON ConversationID
	// must NOT be classified as a native child in HandleSessionStart or HandlePreInvocation.
	t.Run("env_matching_root_is_parent_with_empty_json_conv", func(t *testing.T) {
		clearChildEnv(t)
		envParent := "conv-s3-env-parent"
		st := loadSessionState(envParent)
		st.DiscoveryCalls = EvidenceBudgetMaxCalls + 2
		if err := saveSessionState(envParent, st); err != nil {
			t.Fatal(err)
		}

		t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", envParent)
		t.Setenv(telemetry.EnvAntigravityConversationID, envParent)

		ss := HandleSessionStart(CommonInput{Cwd: repo})
		if len(ss.InjectSteps) != 1 || ss.InjectSteps[0].SystemMessage == nil {
			t.Fatalf("expected 1 parent SessionStart message, got %+v", ss)
		}
		ssMsg := ss.InjectSteps[0].SystemMessage.SystemMessage
		if !strings.Contains(ssMsg, "FULL DELEGATION MODE ACTIVE") {
			t.Errorf("parent SessionStart misclassified as child; got: %s", ssMsg)
		}
		if strings.Contains(ssMsg, "bounded native child active") {
			t.Errorf("parent SessionStart must not emit native-child notice; got: %s", ssMsg)
		}

		pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, LastUserInput: "work"}})
		if len(pre.InjectSteps) != 1 || pre.InjectSteps[0].SystemMessage == nil {
			t.Fatalf("expected parent PreInvocation notice when env IDs match, got %+v", pre)
		}
		if !strings.Contains(pre.InjectSteps[0].SystemMessage.SystemMessage, "ODD Mapping trigger") {
			t.Errorf("expected ODD Mapping trigger for parent PreInvocation, got: %s", pre.InjectSteps[0].SystemMessage.SystemMessage)
		}
	})

	// 5. Native child detected via ANTIGRAVITY_ROOT_CONVERSATION_ID != ANTIGRAVITY_CONVERSATION_ID
	// when JSON ConversationID is empty (resolveHookSessionID path).
	t.Run("env_mismatch_with_empty_json_conv_is_child", func(t *testing.T) {
		clearChildEnv(t)
		t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", parentConv)
		t.Setenv(telemetry.EnvAntigravityConversationID, "conv-s3-env-child-only")

		ss := HandleSessionStart(CommonInput{Cwd: repo})
		if len(ss.InjectSteps) != 1 || ss.InjectSteps[0].SystemMessage == nil {
			t.Fatalf("expected 1 native-child SessionStart message, got %+v", ss)
		}
		if !strings.Contains(ss.InjectSteps[0].SystemMessage.SystemMessage, "Gentle ODD bounded native child active | depth=1.") {
			t.Fatalf("expected bounded native-child notice when env IDs differ with empty JSON ConversationID; got: %s", ss.InjectSteps[0].SystemMessage.SystemMessage)
		}

		pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, LastUserInput: "work"}})
		if len(pre.InjectSteps) != 0 {
			t.Fatalf("expected empty InjectSteps for native child PreInvocation with env IDs mismatch, got %+v", pre)
		}
	})

	// 6. Native child HandlePreInvocation detected via transcript [Message] sender=<parent>
	// without ANTIGRAVITY_ROOT_CONVERSATION_ID returns empty InjectSteps.
	t.Run("pre_invocation_transcript_native_child_empty", func(t *testing.T) {
		clearChildEnv(t)
		txConv := "conv-s3-tx-preinv-child"
		st := loadSessionState(txConv)
		st.DiscoveryCalls = EvidenceBudgetMaxCalls + 2
		st.PendingNotices = []string{"stale notice"}
		if err := saveSessionState(txConv, st); err != nil {
			t.Fatal(err)
		}
		tp := filepath.Join(t.TempDir(), "native-preinv.jsonl")
		lines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
			`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=parent-1 content=Explore\n"}` + "\n"
		if err := os.WriteFile(tp, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		out := HandlePreInvocation(PreInvocationInput{
			CommonInput: CommonInput{Cwd: repo, ConversationID: txConv, TranscriptPath: tp, LastUserInput: "explore"},
		})
		if len(out.InjectSteps) != 0 {
			t.Fatalf("expected empty InjectSteps for transcript native child PreInvocation, got %+v", out)
		}
		if _, err := os.Stat(telemetry.SessionStatePath(repo, txConv)); !os.IsNotExist(err) {
			t.Fatalf("transcript native child PreInvocation created telemetry file %s", telemetry.SessionStatePath(repo, txConv))
		}
	})
}

func TestHeadlessExploreCodegraphGuidanceAndEvidenceBudgetCLI_S1_S4(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, ".codegraph"), 0o755); err != nil {
		t.Fatal(err)
	}

	const (
		wantExplore = `CODEGRAPH: .codegraph/ index detected. MCP codegraph_explore is unavailable in headless mode (auto-denied), so use read-only shell CLI 'codegraph explore "<query>"' (single command, no pipes/chaining) alongside read_file; NEVER call MCP codegraph_explore or mutating codegraph subcommands (index/init/sync/uninit/unlock).`
		wantOther   = "CODEGRAPH: .codegraph/ index detected, but codegraph_explore is unavailable in headless mode (auto-denied). Inspect files directly with read_file; NEVER call codegraph_explore or run codegraph index."
	)

	// 1. Headless gentle-ai-explore with .codegraph/ gets CLI codegraph explore guidance.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-explore")
	expOut := HandleSessionStart(CommonInput{Cwd: repo})
	if len(expOut.InjectSteps) != 1 || expOut.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("unexpected explore SessionStart output: %+v", expOut)
	}
	if !strings.Contains(expOut.InjectSteps[0].SystemMessage.SystemMessage, wantExplore) {
		t.Errorf("explore SessionStart missing expected CODEGRAPH CLI guidance:\ngot:  %s\nwant: %s", expOut.InjectSteps[0].SystemMessage.SystemMessage, wantExplore)
	}

	// 2. Headless gentle-ai-worker (and other non-explore roles) preserve exact existing notice.
	for _, role := range []string{"gentle-ai-worker", "gentle-ai-verify", "review-risk"} {
		t.Setenv(runner.EnvRole, role)
		out := HandleSessionStart(CommonInput{Cwd: repo})
		if len(out.InjectSteps) != 1 || out.InjectSteps[0].SystemMessage == nil {
			t.Fatalf("unexpected %s SessionStart output: %+v", role, out)
		}
		if !strings.Contains(out.InjectSteps[0].SystemMessage.SystemMessage, wantOther) {
			t.Errorf("%s SessionStart changed CODEGRAPH line:\ngot:  %s\nwant: %s", role, out.InjectSteps[0].SystemMessage.SystemMessage, wantOther)
		}
	}

	// 3. Parent evidence-budget notice includes exact gentle-odd agent run --role gentle-ai-explore command.
	clearChildEnv(t)
	conv := "conv-s1-budget-cli"
	for i := 0; i < EvidenceBudgetMaxCalls+1; i++ {
		_ = HandlePostToolUse(PostToolUseInput{
			CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "map codebase"},
			ToolCall:    ToolCallPayload{Name: "read_file"},
		})
	}
	pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{ConversationID: conv, Cwd: repo, LastUserInput: "map codebase"}})
	if len(pre.InjectSteps) != 1 || pre.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected evidence-budget notice, got %+v", pre)
	}
	budgetMsg := pre.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(budgetMsg, "gentle-odd agent run --role gentle-ai-explore --cwd <repo> --prompt-file <scratch-file>") {
		t.Errorf("evidence-budget notice missing CLI explore command; got: %s", budgetMsg)
	}

	// 4. Symlinked .codegraph/ directory and missing .codegraph/ both emit the NO .codegraph/ notice for gentle-ai-explore.
	const wantNoCodegraph = "CODEGRAPH: This repository has NO .codegraph/ directory. Do NOT call codegraph_explore or codegraph CLI; inspect files directly with read_file."
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-explore")

	noCG := initHookRepo(t)
	noCGOut := HandleSessionStart(CommonInput{Cwd: noCG})
	if len(noCGOut.InjectSteps) != 1 || noCGOut.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("unexpected missing-.codegraph explore SessionStart output: %+v", noCGOut)
	}
	if !strings.Contains(noCGOut.InjectSteps[0].SystemMessage.SystemMessage, wantNoCodegraph) {
		t.Errorf("missing .codegraph/ explore SessionStart wrong notice:\ngot:  %s\nwant: %s", noCGOut.InjectSteps[0].SystemMessage.SystemMessage, wantNoCodegraph)
	}

	targetCG := filepath.Join(t.TempDir(), "real-codegraph")
	if err := os.MkdirAll(targetCG, 0o755); err != nil {
		t.Fatal(err)
	}
	symRepo := initHookRepo(t)
	if err := os.Symlink(targetCG, filepath.Join(symRepo, ".codegraph")); err != nil {
		t.Fatal(err)
	}
	symOut := HandleSessionStart(CommonInput{Cwd: symRepo})
	if len(symOut.InjectSteps) != 1 || symOut.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("unexpected symlink-.codegraph explore SessionStart output: %+v", symOut)
	}
	symMsg := symOut.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(symMsg, wantNoCodegraph) {
		t.Errorf("symlinked .codegraph/ explore SessionStart must emit NO .codegraph/ notice:\ngot:  %s\nwant: %s", symMsg, wantNoCodegraph)
	}
	if strings.Contains(symMsg, `codegraph explore "<query>"`) {
		t.Errorf("symlinked .codegraph/ explore SessionStart must not enable CLI codegraph explore; got: %s", symMsg)
	}
}

func TestActiveModelUpdatesMidSession(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	conv := "conv-model-switch"

	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv, ModelName: "gemini-helium-xhigh"})
	st, err := telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "gemini-helium-xhigh" {
		t.Fatalf("initial ActiveModel = %q, want %q", st.Session.ActiveModel, "gemini-helium-xhigh")
	}

	_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, ModelName: "gemini-4-neon-xhigh"}})
	st, err = telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "gemini-4-neon-xhigh" {
		t.Fatalf("PreInvocation ActiveModel = %q, want %q", st.Session.ActiveModel, "gemini-4-neon-xhigh")
	}

	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv, ModelName: "claude-opus-5-5-high"})
	st, err = telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "claude-opus-5-5-high" {
		t.Fatalf("SessionStart switch ActiveModel = %q, want %q", st.Session.ActiveModel, "claude-opus-5-5-high")
	}

	// Empty ModelName preserves existing ActiveModel.
	_ = HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, ModelName: "   "}})
	st, err = telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Session.ActiveModel != "claude-opus-5-5-high" {
		t.Fatalf("empty ModelName clobbered ActiveModel to %q, want %q", st.Session.ActiveModel, "claude-opus-5-5-high")
	}
}

func TestConcurrentJobsAndNativeAgentsMatchByCallID(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	conv := "conv-callid-concurrent"

	// Two concurrent run_command jobs with distinct CallIDs; Job 1 finishes while Job 2 stays running.
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			ID:   "call-job-1",
			Name: "run_command",
			Args: map[string]any{"CommandLine": "go test ./pkg/a", "toolSummary": "Job 1"},
		},
	})
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			ID:   "call-job-2",
			Name: "run_command",
			Args: map[string]any{"CommandLine": "go test ./pkg/a", "toolSummary": "Job 2"},
		},
	})

	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			ID:   "call-job-1",
			Name: "run_command",
			Args: map[string]any{"CommandLine": "go test ./pkg/a"},
		},
	})

	st, err := telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Jobs) != 2 {
		t.Fatalf("expected 2 jobs, got %+v", st.Jobs)
	}
	if st.Jobs[0].CallID != "call-job-1" || st.Jobs[0].Status != "done" {
		t.Fatalf("expected Job 1 (call-job-1) done, got %+v", st.Jobs[0])
	}
	if st.Jobs[1].CallID != "call-job-2" || st.Jobs[1].Status != "running" {
		t.Fatalf("expected Job 2 (call-job-2) still running, got %+v", st.Jobs[1])
	}

	// Two concurrent native subagents with distinct CallIDs and identical role; Agent 1 finishes while Agent 2 stays running.
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			ID:   "call-agent-1",
			Name: "invoke_subagent",
			Args: map[string]any{"TypeName": "research", "Role": "Researcher 1", "Model": "flash"},
		},
	})
	_ = HandlePreToolUse(PreToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			ID:   "call-agent-2",
			Name: "invoke_subagent",
			Args: map[string]any{"TypeName": "research", "Role": "Researcher 2", "Model": "flash"},
		},
	})

	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			ID:   "call-agent-1",
			Name: "invoke_subagent",
			Args: map[string]any{"TypeName": "research", "Role": "Researcher 1"},
		},
	})

	st, err = telemetry.LoadSessionState(repo, conv)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 2 {
		t.Fatalf("expected 2 agents, got %+v", st.Agents)
	}
	if st.Agents[0].CallID != "call-agent-1" || st.Agents[0].Status != "done" {
		t.Fatalf("expected Agent 1 (call-agent-1) done, got %+v", st.Agents[0])
	}
	if st.Agents[1].CallID != "call-agent-2" || st.Agents[1].Status != "running" {
		t.Fatalf("expected Agent 2 (call-agent-2) still running, got %+v", st.Agents[1])
	}
}

func TestCommitSliceOverBudgetIncludesChronologicalSlicingHint(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initRepoWithCommit(t, "README.md")
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	runGit("checkout", "-b", "feat/slice-hint")

	var sb strings.Builder
	sb.WriteString("package demo\n\n")
	for i := 0; i < 420; i++ {
		sb.WriteString("var v" + strconv.Itoa(i) + " = " + strconv.Itoa(i) + "\n")
	}
	if err := os.WriteFile(filepath.Join(repo, "big.go"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "big.go")
	runGit("commit", "-m", "over 400 lines")

	conv := "conv-slice-hint"
	_ = HandlePostToolUse(PostToolUseInput{
		CommonInput: CommonInput{Cwd: repo, ConversationID: conv},
		ToolCall: ToolCallPayload{
			Name: "run_command",
			Args: map[string]any{"CommandLine": `git commit -m "over 400 lines"`},
		},
	})

	pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv}})
	if len(pre.InjectSteps) != 1 || pre.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected commit-slice notice, got %+v", pre)
	}
	msg := pre.InjectSteps[0].SystemMessage.SystemMessage
	for _, want := range []string{
		"Commit slice:",
		"Past the ~400-line slice:",
		"chronologically",
		"~400-line slices",
		"lens_context_budget_exceeded",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("over-budget commit slice notice missing %q; got: %s", want, msg)
		}
	}
}

func TestCheckEngramHealthMCPFallback(t *testing.T) {
	origProbe := checkEngramMCPProcess
	origURL := engramDefaultHealthURL
	t.Cleanup(func() {
		checkEngramMCPProcess = origProbe
		engramDefaultHealthURL = origURL
	})
	engramDefaultHealthURL = "http://127.0.0.1:1/health"

	// 1. HTTP fails, GENTLE_ODD_ENGRAM_HEALTH_URL unset, MCP process running -> "mcp".
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
	checkEngramMCPProcess = func() bool { return true }
	if got := checkEngramHealth(); got != "mcp" {
		t.Fatalf("expected %q when HTTP fails and MCP process runs, got %q", "mcp", got)
	}

	// 2. HTTP fails, GENTLE_ODD_ENGRAM_HEALTH_URL unset, MCP process not running -> "offline".
	checkEngramMCPProcess = func() bool { return false }
	if got := checkEngramHealth(); got != "offline" {
		t.Fatalf("expected %q when HTTP fails and MCP process is absent, got %q", "offline", got)
	}

	// 3. GENTLE_ODD_ENGRAM_HEALTH_URL explicitly set to unreachable URL -> "offline" even if MCP runs.
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	checkEngramMCPProcess = func() bool { return true }
	if got := checkEngramHealth(); got != "offline" {
		t.Fatalf("expected %q when custom health URL is set and unreachable, got %q", "offline", got)
	}

	// 4. Safe process-line token matching mirrors sidebar probeEngram.
	cases := []struct {
		line string
		want bool
	}{
		{"engram mcp --tools=agent", true},
		{"/opt/homebrew/bin/engram mcp --tools=agent", true},
		{"/Applications/My Tools/engram mcp", true},
		{`C:\Tools\engram.exe mcp`, true},
		{"engram serve", false},
		{"engram mcpd", false},
		{"grep engram mcp", false},
		{`sh -c "engram mcp"`, false},
		{"/bin/bash -c /usr/local/bin/engram mcp", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isEngramMCPProcessLine(tc.line); got != tc.want {
			t.Errorf("isEngramMCPProcessLine(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestSessionStartResponseStyleParentAndChild(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearChildEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","version":"3.7.2"}`))
	}))
	defer srv.Close()
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", srv.URL)

	repo := initHookRepo(t)
	conv := "conv-style-ss"

	// 1. Default normal style on parent SessionStart.
	ssNormal := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	if len(ssNormal.InjectSteps) != 1 || ssNormal.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage, got %+v", ssNormal)
	}
	msgNormal := ssNormal.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msgNormal, "Response style: normal (default)") {
		t.Errorf("expected normal response style header, got: %s", msgNormal)
	}
	if strings.Contains(msgNormal, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("normal SessionStart must not inject plain directive, got: %s", msgNormal)
	}
	if got := loadSessionState(conv).LastInjectedResponseStyle; got != profiles.StyleNormal {
		t.Errorf("expected LastInjectedResponseStyle=%q, got %q", profiles.StyleNormal, got)
	}

	// 2. Plain style via profile scope.
	if err := profiles.SetProfileStyle("default", profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	ssProfilePlain := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	if len(ssProfilePlain.InjectSteps) != 1 || ssProfilePlain.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage, got %+v", ssProfilePlain)
	}
	msgProfilePlain := ssProfilePlain.InjectSteps[0].SystemMessage.SystemMessage
	for _, want := range []string{
		"Response style: plain (profile:default)",
		"PLAIN-LANGUAGE RESPONSE STYLE ACTIVE",
		"file://",
		"Risk line",
		"technical artifacts",
	} {
		if !strings.Contains(msgProfilePlain, want) {
			t.Errorf("plain profile SessionStart missing %q; got: %s", want, msgProfilePlain)
		}
	}
	if got := loadSessionState(conv).LastInjectedResponseStyle; got != profiles.StylePlain {
		t.Errorf("expected LastInjectedResponseStyle=%q, got %q", profiles.StylePlain, got)
	}

	// 3. Repo override normal beats plain profile.
	if err := profiles.SetRepoStyle(repo, profiles.StyleNormal); err != nil {
		t.Fatal(err)
	}
	ssRepoNormal := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	msgRepoNormal := ssRepoNormal.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msgRepoNormal, "Response style: normal (repo)") {
		t.Errorf("expected repo normal override header, got: %s", msgRepoNormal)
	}
	if strings.Contains(msgRepoNormal, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("repo normal override must not inject plain directive, got: %s", msgRepoNormal)
	}

	// 4. Plain style via repo override (profile back to normal).
	if err := profiles.SetProfileStyle("default", profiles.StyleNormal); err != nil {
		t.Fatal(err)
	}
	if err := profiles.SetRepoStyle(repo, profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	ssRepoPlain := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	msgRepoPlain := ssRepoPlain.InjectSteps[0].SystemMessage.SystemMessage
	for _, want := range []string{
		"Response style: plain (repo)",
		"PLAIN-LANGUAGE RESPONSE STYLE ACTIVE",
		"technical artifacts",
	} {
		if !strings.Contains(msgRepoPlain, want) {
			t.Errorf("plain repo SessionStart missing %q; got: %s", want, msgRepoPlain)
		}
	}

	// 5. Child headless process NEVER receives response-style header or plain directive.
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	ssChild := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	if len(ssChild.InjectSteps) != 1 || ssChild.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage for child, got %+v", ssChild)
	}
	msgChild := ssChild.InjectSteps[0].SystemMessage.SystemMessage
	if strings.Contains(msgChild, "Response style:") || strings.Contains(msgChild, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("headless child SessionStart must not contain response style header/directive, got: %s", msgChild)
	}

	// 6. Native subagent NEVER receives response-style header or plain directive.
	clearChildEnv(t)
	nativeTranscript := filepath.Join(t.TempDir(), "native-child.jsonl")
	nativeLines := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","content":"SessionStart"}` + "\n" +
		`{"step_index":1,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] timestamp=2027-01-01T00:00:00Z sender=parent-123 content=Do task"}` + "\n"
	if err := os.WriteFile(nativeTranscript, []byte(nativeLines), 0o600); err != nil {
		t.Fatal(err)
	}
	ssNative := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: "native-1", TranscriptPath: nativeTranscript})
	if len(ssNative.InjectSteps) != 1 || ssNative.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage for native child, got %+v", ssNative)
	}
	msgNative := ssNative.InjectSteps[0].SystemMessage.SystemMessage
	if strings.Contains(msgNative, "Response style:") || strings.Contains(msgNative, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("native child SessionStart must not contain response style header/directive, got: %s", msgNative)
	}

	// 7. Corrupt response-style.json preserves the valid profile fallback (normal (profile:default)).
	stylePath := filepath.Join(repo, ".git", "gentle-odd", "response-style.json")
	if err := os.WriteFile(stylePath, []byte("{not-valid-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ssFallback := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	msgFallback := ssFallback.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msgFallback, "Response style: normal (profile:default)") {
		t.Errorf("expected non-fatal fallback to normal (profile:default), got: %s", msgFallback)
	}
	if strings.Contains(msgFallback, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("fallback normal must not inject plain directive, got: %s", msgFallback)
	}
}

func TestCorruptRepoStylePreservesPlainProfileFallback(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)
	conv := "conv-corrupt-plain-fallback"

	if err := profiles.SetProfileStyle("default", profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	stylePath := filepath.Join(repo, ".git", "gentle-odd", "response-style.json")
	if err := os.MkdirAll(filepath.Dir(stylePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stylePath, []byte("{not-valid-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// SessionStart must preserve plain (profile:default) rather than falling back to normal (default).
	ss := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	if len(ss.InjectSteps) != 1 || ss.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage, got %+v", ss)
	}
	ssMsg := ss.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(ssMsg, "Response style: plain (profile:default)") {
		t.Errorf("expected plain (profile:default) on corrupt repo override, got: %s", ssMsg)
	}
	if !strings.Contains(ssMsg, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("expected plain directive preserved on corrupt repo override, got: %s", ssMsg)
	}
	if got := loadSessionState(conv).LastInjectedResponseStyle; got != profiles.StylePlain {
		t.Fatalf("expected LastInjectedResponseStyle=%q, got %q", profiles.StylePlain, got)
	}

	// PreInvocation must also stay in plain and emit ZERO spurious plain -> normal switch notices.
	pre := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 1"}})
	if len(pre.InjectSteps) != 0 {
		t.Fatalf("expected zero switch notices on corrupt repo override with plain profile, got: %+v", pre)
	}
	if got := loadSessionState(conv).LastInjectedResponseStyle; got != profiles.StylePlain {
		t.Fatalf("expected LastInjectedResponseStyle to remain %q, got %q", profiles.StylePlain, got)
	}

	// Fresh PreInvocation (no prior SessionStart) must also preserve plain (profile:default).
	convFresh := "conv-corrupt-plain-fresh"
	preFresh := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convFresh, LastUserInput: "start"}})
	if len(preFresh.InjectSteps) != 1 || preFresh.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected plain activation notice on fresh conv with corrupt repo override, got %+v", preFresh)
	}
	preFreshMsg := preFresh.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(preFreshMsg, "Response style: plain (profile:default)") {
		t.Errorf("expected plain (profile:default) in fresh PreInvocation, got: %s", preFreshMsg)
	}
	if strings.Contains(preFreshMsg, "plain -> normal") {
		t.Errorf("fresh PreInvocation emitted spurious plain -> normal notice: %s", preFreshMsg)
	}

	// Corrupt profiles.json with no valid fallback still falls back non-fatally to normal (default).
	corruptProfiles := filepath.Join(profiles.GlobalStateDir(), "profiles.json")
	if err := os.WriteFile(corruptProfiles, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	ssBadProfiles := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: "conv-bad-profiles"})
	badMsg := ssBadProfiles.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(badMsg, "Response style: normal (default)") {
		t.Errorf("expected normal (default) when profiles.json is corrupt, got: %s", badMsg)
	}
}

func TestPreInvocationUnknownLastInjectedStyleAndNativeChildRootEnv(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
	clearChildEnv(t)

	repo := initHookRepo(t)

	// 1. Corrupt/unknown non-empty LastInjectedResponseStyle with effective normal -> silent, normalized to normal.
	convNormal := "conv-unknown-prev-normal"
	if err := saveSessionState(convNormal, &SessionState{LastInjectedResponseStyle: "bogus"}); err != nil {
		t.Fatal(err)
	}
	preNorm := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convNormal, LastUserInput: "turn 1"}})
	if len(preNorm.InjectSteps) != 0 {
		t.Fatalf("expected zero switch notice for unknown prev style with normal effective style, got %+v", preNorm)
	}
	if got := loadSessionState(convNormal).LastInjectedResponseStyle; got != profiles.StyleNormal {
		t.Fatalf("expected LastInjectedResponseStyle normalized to %q, got %q", profiles.StyleNormal, got)
	}

	// 2. Corrupt/unknown non-empty LastInjectedResponseStyle with effective plain -> activation notice (no bogus transition).
	if err := profiles.SetRepoStyle(repo, profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	convPlain := "conv-unknown-prev-plain"
	if err := saveSessionState(convPlain, &SessionState{LastInjectedResponseStyle: "bogus"}); err != nil {
		t.Fatal(err)
	}
	prePlain := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convPlain, LastUserInput: "turn 1"}})
	if len(prePlain.InjectSteps) != 1 || prePlain.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected activation notice for unknown prev style with plain effective style, got %+v", prePlain)
	}
	plainMsg := prePlain.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(plainMsg, "Response style: plain (repo).") || !strings.Contains(plainMsg, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("expected plain activation notice (not transition), got: %s", plainMsg)
	}
	if strings.Contains(plainMsg, "bogus") || strings.Contains(plainMsg, "switched mid-session") {
		t.Errorf("must not emit bogus transition from unknown prev style, got: %s", plainMsg)
	}
	if got := loadSessionState(convPlain).LastInjectedResponseStyle; got != profiles.StylePlain {
		t.Fatalf("expected LastInjectedResponseStyle normalized to %q, got %q", profiles.StylePlain, got)
	}

	// 3. ANTIGRAVITY_ROOT_CONVERSATION_ID mismatch isolates native child for both SessionStart and PreInvocation.
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "root-parent-conv")
	childConv := "native-child-via-env"
	ssChild := HandleSessionStart(CommonInput{Cwd: repo, ConversationID: childConv})
	if len(ssChild.InjectSteps) != 1 || ssChild.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 SystemMessage for native child via env, got %+v", ssChild)
	}
	childSSMsg := ssChild.InjectSteps[0].SystemMessage.SystemMessage
	if strings.Contains(childSSMsg, "Response style:") || strings.Contains(childSSMsg, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("native child via ANTIGRAVITY_ROOT_CONVERSATION_ID must not receive response style header/directive, got: %s", childSSMsg)
	}
	if got := loadSessionState(childConv).LastInjectedResponseStyle; got != "" {
		t.Errorf("native child SessionStart must not persist LastInjectedResponseStyle, got %q", got)
	}
	preChild := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: childConv, LastUserInput: "turn 1"}})
	if len(preChild.InjectSteps) != 0 {
		t.Errorf("native child via ANTIGRAVITY_ROOT_CONVERSATION_ID must emit nothing in PreInvocation, got %+v", preChild)
	}
}

func TestSessionStartResponseStylePreservesExistingSessionFields(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearChildEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","version":"3.7.2"}`))
	}))
	defer srv.Close()
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", srv.URL)

	repo := initHookRepo(t)
	conv := "conv-style-preserve"
	if err := saveSessionState(conv, &SessionState{
		LastUserInput:  "hello",
		DiscoveryCalls: 2,
		MutatedFiles:   true,
	}); err != nil {
		t.Fatal(err)
	}

	_ = HandleSessionStart(CommonInput{Cwd: repo, ConversationID: conv})
	st := loadSessionState(conv)
	if st.LastUserInput != "hello" || st.DiscoveryCalls != 2 || !st.MutatedFiles {
		t.Errorf("SessionStart clobbered existing SessionState fields: %+v", st)
	}
	if st.LastInjectedResponseStyle != profiles.StyleNormal {
		t.Errorf("expected LastInjectedResponseStyle=%q, got %q", profiles.StyleNormal, st.LastInjectedResponseStyle)
	}
}

func TestPreInvocationResponseStyleSwitchingAndQuietSteadyState(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_SESSION_DIR", t.TempDir())
	clearChildEnv(t)

	repo := initHookRepo(t)
	conv := "conv-style-switch"

	// 1. Steady-state normal (first turn with "" and second turn) emits nothing.
	pre1 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 1"}})
	if len(pre1.InjectSteps) != 0 {
		t.Fatalf("expected silent first PreInvocation in normal mode, got %+v", pre1)
	}
	if got := loadSessionState(conv).LastInjectedResponseStyle; got != profiles.StyleNormal {
		t.Fatalf("expected LastInjectedResponseStyle silently initialized to %q, got %q", profiles.StyleNormal, got)
	}
	pre2 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 2"}})
	if len(pre2.InjectSteps) != 0 {
		t.Fatalf("expected silent second PreInvocation in normal mode, got %+v", pre2)
	}

	// 2. Flip normal -> plain mid-session: emits switch notice ONCE.
	if err := profiles.SetRepoStyle(repo, profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	preToPlain1 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 3"}})
	if len(preToPlain1.InjectSteps) != 1 || preToPlain1.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 switch notice on normal->plain, got %+v", preToPlain1)
	}
	msgToPlain := preToPlain1.InjectSteps[0].SystemMessage.SystemMessage
	for _, want := range []string{
		"Response style switched mid-session: normal -> plain (repo).",
		"PLAIN-LANGUAGE RESPONSE STYLE ACTIVE",
		"technical artifacts",
	} {
		if !strings.Contains(msgToPlain, want) {
			t.Errorf("normal->plain notice missing %q; got: %s", want, msgToPlain)
		}
	}
	if got := loadSessionState(conv).LastInjectedResponseStyle; got != profiles.StylePlain {
		t.Fatalf("expected LastInjectedResponseStyle=%q, got %q", profiles.StylePlain, got)
	}
	// Second turn in plain (including new user input) emits nothing.
	preToPlain2 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 4"}})
	if len(preToPlain2.InjectSteps) != 0 {
		t.Fatalf("expected zero noise on steady-state plain turn, got %+v", preToPlain2)
	}

	// 3. Flip plain -> normal mid-session: emits restoration notice ONCE.
	if err := profiles.ClearRepoStyle(repo); err != nil {
		t.Fatal(err)
	}
	preToNormal1 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 5"}})
	if len(preToNormal1.InjectSteps) != 1 || preToNormal1.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected 1 restoration notice on plain->normal, got %+v", preToNormal1)
	}
	msgToNormal := preToNormal1.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msgToNormal, "Response style switched mid-session: plain -> normal (default).") ||
		!strings.Contains(msgToNormal, "Normal technical-executive response style restored.") {
		t.Errorf("unexpected plain->normal notice: %s", msgToNormal)
	}
	if got := loadSessionState(conv).LastInjectedResponseStyle; got != profiles.StyleNormal {
		t.Fatalf("expected LastInjectedResponseStyle=%q, got %q", profiles.StyleNormal, got)
	}
	// Next turn in normal emits nothing.
	preToNormal2 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 6"}})
	if len(preToNormal2.InjectSteps) != 0 {
		t.Fatalf("expected zero noise on steady-state normal turn after restore, got %+v", preToNormal2)
	}

	// 4. Child PreInvocation emits nothing even after a style switch.
	if err := profiles.SetRepoStyle(repo, profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	t.Setenv(runner.EnvChild, "1")
	t.Setenv(runner.EnvRole, "gentle-ai-worker")
	preChild := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: conv, LastUserInput: "turn 7"}})
	if len(preChild.InjectSteps) != 0 {
		t.Fatalf("expected child PreInvocation to emit nothing after switch, got %+v", preChild)
	}

	// 5. Fresh conversation starting directly in plain (no prior SessionStart) injects activation notice once.
	clearChildEnv(t)
	convFreshPlain := "conv-fresh-plain"
	preFresh1 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convFreshPlain, LastUserInput: "start"}})
	if len(preFresh1.InjectSteps) != 1 || preFresh1.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("expected plain activation notice for fresh conv, got %+v", preFresh1)
	}
	if !strings.Contains(preFresh1.InjectSteps[0].SystemMessage.SystemMessage, "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE") {
		t.Errorf("expected plain directive in fresh activation notice, got: %s", preFresh1.InjectSteps[0].SystemMessage.SystemMessage)
	}
	preFresh2 := HandlePreInvocation(PreInvocationInput{CommonInput: CommonInput{Cwd: repo, ConversationID: convFreshPlain, LastUserInput: "next"}})
	if len(preFresh2.InjectSteps) != 0 {
		t.Fatalf("expected zero noise on second turn of fresh plain conv, got %+v", preFresh2)
	}
}
