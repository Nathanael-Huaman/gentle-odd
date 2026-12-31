package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gentle-odd/internal/guard"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/telemetry"
)

func clearRunnerChildAndOutputEnv(t *testing.T) {
	t.Helper()
	t.Setenv(EnvChild, "")
	t.Setenv(EnvRole, "")
	t.Setenv(EnvRepoRoot, "")
	t.Setenv(EnvTelemetryCwd, "")
	t.Setenv(EnvAllowedSurfaces, "")
	t.Setenv(EnvDepth, "")
	t.Setenv(telemetry.EnvAntigravityConversationID, "")
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "")
	t.Setenv(telemetry.EnvSessionScope, "")
	t.Setenv("GENTLE_ODD_OUTPUT", "")
	t.Setenv("GENTLE_ODD_COLOR", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR", "")
	t.Setenv("TERM", "")
}

func TestBuildAgyArgsAndValidation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	args := BuildAgyArgs(TaskSpec{Role: "review-risk", Prompt: "audit", JSONSchema: `{"type":"object"}`}, "claude-opus-5-5-medium", "medium")
	joined := strings.Join(args, " ")
	for _, want := range []string{"-p audit", "--output-format json", "--disable-slash-commands", "--model claude-opus-5-5-medium", "--effort medium", "--json-schema", "--sandbox"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in args: %s", want, joined)
		}
	}
	if slices.Contains(args, "--mode") || slices.Contains(args, "--settings") {
		t.Errorf("read-only args must omit --mode and --settings: %v", args)
	}

	// Contract: every read-only role includes --sandbox and excludes --mode and --settings
	for role := range ReadOnlyRoles {
		roArgs := BuildAgyArgs(TaskSpec{Role: role, Prompt: "inspect"}, "gemini-4-carbon-low", "low")
		if !slices.Contains(roArgs, "--sandbox") {
			t.Errorf("read-only role %s must include --sandbox: %v", role, roArgs)
		}
		if slices.Contains(roArgs, "--mode") || slices.Contains(roArgs, "--settings") {
			t.Errorf("read-only role %s must omit --mode and --settings: %v", role, roArgs)
		}
	}

	// Contract: every writer and verify role ALWAYS passes --mode auto, --sandbox, and --settings <json>
	for _, role := range []string{"gentle-ai-worker", "gentle-ai-verify", "jd-fix-agent"} {
		wArgs := BuildAgyArgs(TaskSpec{Role: role, Prompt: "run tests"}, "claude-sonnet-5-5-high", "high")
		wJoined := strings.Join(wArgs, " ")
		wantSettings := ChildHeadlessSettingsJSON(role)
		if wantSettings == "" {
			t.Fatalf("expected non-empty ChildHeadlessSettingsJSON for %s", role)
		}
		for _, want := range []string{"--mode auto", "--sandbox", "--settings " + wantSettings, "--model claude-sonnet-5-5-high", "--effort high"} {
			if !strings.Contains(wJoined, want) {
				t.Errorf("role %s expected %q in args: %s", role, want, wJoined)
			}
		}
		for _, forbidden := range []string{"--dangerously-skip-permissions", "--mode accept-edits"} {
			if strings.Contains(wJoined, forbidden) {
				t.Errorf("role %s must not use %q: %s", role, forbidden, wJoined)
			}
		}
	}

	// Parallel writers with overlapping surfaces must fail preflight
	workDir := t.TempDir()
	err := ValidateParallelSpecs([]TaskSpec{
		{ID: "w1", Role: "gentle-ai-worker", Cwd: workDir, Surfaces: []string{"src/auth/**"}},
		{ID: "w2", Role: "gentle-ai-worker", Cwd: workDir, Surfaces: []string{"src/auth/login.go"}},
	})
	if err == nil {
		t.Error("expected overlapping parallel writers to fail preflight")
	}

	// Disjoint parallel writers pass preflight
	err = ValidateParallelSpecs([]TaskSpec{
		{ID: "w1", Role: "gentle-ai-worker", Cwd: workDir, Surfaces: []string{"src/auth/**"}},
		{ID: "w2", Role: "gentle-ai-worker", Cwd: workDir, Surfaces: []string{"src/billing/**"}},
	})
	if err != nil {
		t.Errorf("expected disjoint parallel writers to pass, got %v", err)
	}
}

func TestValidateParallelSpecsUnreadablePromptFile(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	missing := filepath.Join(t.TempDir(), "does-not-exist-prompt.md")
	err := ValidateParallelSpecs([]TaskSpec{
		{ID: "v1", Role: "gentle-ai-verify", PromptFile: missing},
	})
	if err == nil {
		t.Fatal("expected error for nonexistent PromptFile, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "does-not-exist-prompt.md") {
		t.Errorf("error must reference the unreadable prompt file, got: %v", err)
	}
	if strings.Contains(msg, "no supported `Spec:") || strings.Contains(msg, "Spec: odd/tasks/<existing>") || strings.Contains(msg, "Risk: item") {
		t.Errorf("error must not be the misleading missing Spec/Risk error, got: %v", err)
	}
}

func TestRunTaskFallbackAndChildEnv(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	// Create stub agy script: fails with 429 on first model, succeeds on fallback and echoes env
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-stub.sh")
	script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
if [ "$MODEL" = "gemini-4-carbon-low" ]; then
  echo "429 quota exceeded" >&2
  exit 1
fi
printf '{"child":"%s","role":"%s","depth":"%s","model":"%s"}\n' "$GENTLE_ODD_CHILD" "$GENTLE_ODD_ROLE" "$GENTLE_ODD_DEPTH" "$MODEL"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-1",
		Role:   "gentle-ai-explore",
		Cwd:    stubDir,
		Prompt: "map files",
	})
	if err != nil {
		t.Fatalf("expected fallback to succeed, got err=%v res=%+v", err, res)
	}
	if !res.FallbackUsed || res.Model != "gemini-4-hydrogen-low" {
		t.Fatalf("expected fallback model gemini-4-hydrogen-low, got %+v", res)
	}
	if !strings.Contains(res.Output, `"child":"1"`) || !strings.Contains(res.Output, `"role":"gentle-ai-explore"`) || !strings.Contains(res.Output, `"depth":"1"`) {
		t.Fatalf("unexpected child env echo: %s", res.Output)
	}

	// Parallel execution of 2 read-only judges
	results, err := RunParallel(context.Background(), []TaskSpec{
		{ID: "judge-a", Role: "jd-judge-a", Cwd: stubDir, Prompt: "judge A", Model: "gemini-4-neon-high"},
		{ID: "judge-b", Role: "jd-judge-b", Cwd: stubDir, Prompt: "judge B", Model: "claude-opus-5-5-high"},
	}, 2)
	if err != nil || len(results) != 2 {
		t.Fatalf("RunParallel failed: err=%v results=%+v", err, results)
	}

	// Nested child spawn must be blocked
	t.Setenv(EnvChild, "1")
	t.Setenv(EnvDepth, "1")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: stubDir, Prompt: "nested"}); err == nil {
		t.Error("expected nested child spawn to be rejected")
	}
}

func TestTaskSpecSnakeCaseAndHelpSubcommand(t *testing.T) {
	raw := []byte(`{"id":"r1","role":"review-risk","prompt_file":"~/p.md","json_schema":"~/schema.json","timeout_seconds":90}`)
	var spec TaskSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("unmarshal snake_case TaskSpec failed: %v", err)
	}
	home, _ := os.UserHomeDir()
	wantPrompt := filepath.Join(home, "p.md")
	wantSchema := filepath.Join(home, "schema.json")
	if spec.PromptFile != wantPrompt {
		t.Errorf("PromptFile = %q, want %q", spec.PromptFile, wantPrompt)
	}
	if spec.JSONSchema != wantSchema {
		t.Errorf("JSONSchema = %q, want %q", spec.JSONSchema, wantSchema)
	}
	if spec.TimeoutSec != 90 {
		t.Errorf("TimeoutSec = %d, want 90", spec.TimeoutSec)
	}

	if err := RunCLI([]string{"--help"}); err != nil {
		t.Errorf("RunCLI(--help) should return nil, got %v", err)
	}
}

func TestVerifierTempCwdDoesNotSetRepoRootToScratch(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-stub.sh")
	script := "#!/bin/sh\nprintf 'repo_root=%s\\n' \"$GENTLE_ODD_REPO_ROOT\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil { t.Fatal(err) }
	t.Setenv(EnvAgyBin, stub)
	scratch := t.TempDir()
	if err := os.MkdirAll(filepath.Join(scratch, "odd", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "odd", "tasks", "feature.md"), []byte("# Feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Verifier in organic mode needs Risk/Spec; use full-delegation exempt via prompt Risk line.
	res, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-verify", Cwd: scratch, Prompt: "Risk: item 2 (verify)\nprobe"})
	if err != nil { t.Fatalf("verifier run: %v res=%+v", err, res) }
	if strings.Contains(res.Output, "repo_root="+scratch) {
		t.Errorf("X2: GENTLE_ODD_REPO_ROOT must not be temp scratch %q, output=%q", scratch, res.Output)
	}
	if !strings.Contains(res.Output, "repo_root=") { t.Errorf("expected repo_root echo, got %q", res.Output) }
	// Writer in same scratch DOES get repo root = cwd (preserve)
	res2, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-worker", Cwd: scratch, Surfaces: []string{"src/**"}, Prompt: "Spec: odd/tasks/feature.md, T1\nimplement"})
	if err != nil {
		t.Fatalf("worker run: %v res=%+v", err, res2)
	}
	if !strings.Contains(res2.Output, "repo_root="+scratch) {
		t.Errorf("worker GENTLE_ODD_REPO_ROOT must equal scratch %q, output=%q", scratch, res2.Output)
	}
	// explicit env preserved
	t.Setenv(EnvRepoRoot, "/real/project")
	res3, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-verify", Cwd: scratch, Prompt: "Risk: item 2 (verify)\nprobe"})
	if err != nil { t.Fatalf("verifier explicit env: %v", err) }
	if !strings.Contains(res3.Output, "repo_root=/real/project") { t.Errorf("explicit repo root must be preserved, got %q", res3.Output) }
}

func TestVerifierTempRepoRootWipeCorrection(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-stub.sh")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf 'repo_root=%s\\n' \"$GENTLE_ODD_REPO_ROOT\"\n"), 0o755); err != nil { t.Fatal(err) }
	t.Setenv(EnvAgyBin, stub)
	eval := func(p string) string { r, err := filepath.EvalSymlinks(p); if err != nil { return filepath.Clean(p) }; return r }
	scratch := eval(t.TempDir())
	sub := filepath.Join(scratch, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil { t.Fatal(err) }
	outside := eval(t.TempDir())
	orig, _ := os.Getwd()
	defer func() { _ = os.Chdir(orig) }()
	cases := []struct{ name, envRoot, chdir, want string }{
		{"explicit repo root == cwd preserved", scratch, outside, scratch},
		{"unset + getwd == cwd keeps cwd", "", scratch, scratch},
		{"unset + getwd subdir of cwd keeps cwd", "", sub, scratch},
		{"unset + getwd outside cwd uses getwd", "", outside, outside},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvRepoRoot, tc.envRoot)
			if err := os.Chdir(tc.chdir); err != nil { t.Fatal(err) }
			defer func() { _ = os.Chdir(orig) }()
			res, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-verify", Cwd: scratch, Prompt: "Risk: item 2 (verify)\nprobe"})
			if err != nil { t.Fatalf("%v res=%+v", err, res) }
			if !strings.Contains(res.Output, "repo_root="+tc.want) { t.Errorf("got %q want repo_root=%q", res.Output, tc.want) }
		})
	}
}

// writeStubAgy installs an always-success agy stub and returns its dir.
func writeStubAgy(t *testing.T) string {
	t.Helper()
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-stub.sh")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho stub-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)
	return stubDir
}

// organicWorkspace creates a git workspace with odd/tasks/feature.md and the given
// default-profile mode, returning the workspace dir.
func organicWorkspace(t *testing.T, mode string) string {
	t.Helper()
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(dir, "odd", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "odd", "tasks", "feature.md"), []byte("# Feature\n\n## Tasks\n- [ ] T1 | S1 | x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if mode != "" {
		if err := profiles.SetRepoMode(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestOrganicAdmissionWriterSpecGate(t *testing.T) {
	writeStubAgy(t)
	dir := organicWorkspace(t, "") // default profile mode: organic
	writer := TaskSpec{Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/auth/**"}}

	cases := []struct {
		name    string
		prompt  string
		wantErr string // substring; empty means success
	}{
		{"no spec line", "implement the thing", "Spec: odd/tasks/"},
		{"spec naming missing file", "Spec: odd/tasks/nope.md, T1\nimplement", "does not exist"},
		{"spec with dotdot escape", "Spec: odd/tasks/../feature.md, T1\nimplement", "Spec: odd/tasks/"},
		{"spec mention mid-sentence", "please read the Spec: odd/tasks/feature.md, T1 note and implement", "Spec: odd/tasks/"},
		{"valid spec line", "Spec: odd/tasks/feature.md, T1\nimplement", ""},
		{"valid spec list item", "- Spec: odd/tasks/feature.md, T2, S1\nimplement", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := writer
			spec.Prompt = tc.prompt
			_, err := RunTask(context.Background(), spec)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected admission, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	// jd-fix-agent is a writer too
	fix := writer
	fix.Role = "jd-fix-agent"
	fix.Prompt = "fix it"
	if _, err := RunTask(context.Background(), fix); err == nil || !strings.Contains(err.Error(), "Spec: odd/tasks/") {
		t.Errorf("jd-fix-agent without Spec must be rejected, got %v", err)
	}
}

func TestOrganicAdmissionVerifierGate(t *testing.T) {
	writeStubAgy(t)
	dir := organicWorkspace(t, "")
	verifier := TaskSpec{Role: "gentle-ai-verify", Cwd: dir}

	cases := []struct {
		name    string
		prompt  string
		wantErr string
	}{
		{"no spec no risk", "verify the change", "Risk: item"},
		{"risk none", "Risk: none\nverify", "Risk: item"},
		{"risk item 7 out of range", "Risk: item 7 (bogus)\nverify", "Risk: item"},
		{"risk mid-sentence prose", "Do not write Risk: item 3 in the prompt", "Risk: item"},
		{"risk item 3 line", "Risk: item 3 (shared parser)\nverify", ""},
		{"risk item list marker", "- Risk: item 2, item 3 (reason)\nverify", ""},
		{"risk after sentence", "Change is on top of abc1234. Risk: item 1 (migration)\nverify", ""},
		{"valid spec line", "Spec: odd/tasks/feature.md, T3\nverify", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := verifier
			spec.Prompt = tc.prompt
			_, err := RunTask(context.Background(), spec)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected admission, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestOrganicVerifierAdmitsMultilineRiskItem(t *testing.T) {
	writeStubAgy(t)
	dir := organicWorkspace(t, "")
	verifier := TaskSpec{Role: "gentle-ai-verify", Cwd: dir}

	admitted := map[string]string{
		"risk on new line after prose":     "Verify auth changes\nRisk: item 2",
		"risk on new line after sentence":  "Verify auth changes.\nRisk: item 2",
		"indented bullet risk on new line": "Verify changes.\n  - Risk: item 6",
		"risk after sentence on same line": "Verify changes. Risk: item 1 (migration)\nverify",
		"bullet risk at start of prompt":   "- Risk: item 3 (reason)\nverify",
	}
	for name, prompt := range admitted {
		t.Run("admitted/"+name, func(t *testing.T) {
			spec := verifier
			spec.Prompt = prompt
			if _, err := RunTask(context.Background(), spec); err != nil {
				t.Fatalf("expected admission for %q, got %v", prompt, err)
			}
		})
	}

	rejected := map[string]string{
		"risk item 7 out of range":  "Verify auth changes\nRisk: item 7",
		"risk item 12 out of range": "Verify auth changes\nRisk: item 12",
		"risk none on new line":     "Verify auth changes\nRisk: none",
		"mid-sentence prose":        "Do not write Risk: item 3 in the prompt",
		"prose mention before risk": "Consider the Risk: item 2 note while verifying",
	}
	for name, prompt := range rejected {
		t.Run("rejected/"+name, func(t *testing.T) {
			spec := verifier
			spec.Prompt = prompt
			_, err := RunTask(context.Background(), spec)
			if err == nil || !strings.Contains(err.Error(), "Risk: item") {
				t.Fatalf("expected rejection for %q, got %v", prompt, err)
			}
		})
	}
}

func TestOrganicAdmissionFullDelegationExempt(t *testing.T) {
	writeStubAgy(t)
	dir := organicWorkspace(t, profiles.ModeFullDelegation)

	writer := TaskSpec{Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/auth/**"}, Prompt: "implement without any spec line"}
	if _, err := RunTask(context.Background(), writer); err != nil {
		t.Errorf("full-delegation writer must be exempt from the Spec gate, got %v", err)
	}
	verifier := TaskSpec{Role: "gentle-ai-verify", Cwd: dir, Prompt: "verify without spec or risk"}
	if _, err := RunTask(context.Background(), verifier); err != nil {
		t.Errorf("full-delegation verifier must be exempt from the organic gates, got %v", err)
	}
	// Surfaces are still enforced in full-delegation: a writer with no surfaces fails.
	bare := TaskSpec{Role: "gentle-ai-worker", Cwd: dir, Prompt: "Spec: odd/tasks/feature.md, T1"}
	if _, err := RunTask(context.Background(), bare); err == nil {
		t.Error("writer without surfaces must still fail in full-delegation")
	}
}

func TestOrganicAdmissionParallelBatch(t *testing.T) {
	writeStubAgy(t)
	dir := organicWorkspace(t, "") // organic

	// >=2 disjoint writers without Spec: admitted
	two := []TaskSpec{
		{ID: "w1", Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/auth/**"}, Prompt: "implement A"},
		{ID: "w2", Role: "jd-fix-agent", Cwd: dir, Surfaces: []string{"src/billing/**"}, Prompt: "implement B"},
	}
	if err := ValidateParallelSpecs(two); err != nil {
		t.Fatalf("two disjoint writers without Spec must pass preflight, got %v", err)
	}
	if _, err := RunParallel(context.Background(), two, 2); err != nil {
		t.Fatalf("two disjoint writers without Spec must run, got %v", err)
	}

	// single writer in run-parallel still requires Spec
	single := []TaskSpec{{ID: "w1", Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/auth/**"}, Prompt: "implement A"}}
	if err := ValidateParallelSpecs(single); err == nil || !strings.Contains(err.Error(), "Spec: odd/tasks/") {
		t.Errorf("single writer in run-parallel without Spec must be rejected, got %v", err)
	}
	good := []TaskSpec{{ID: "w1", Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/auth/**"}, Prompt: "Spec: odd/tasks/feature.md, T1\nimplement"}}
	if err := ValidateParallelSpecs(good); err != nil {
		t.Errorf("single writer with valid Spec must pass, got %v", err)
	}

	// a verifier inside a batch still needs Spec or Risk
	withVerifier := []TaskSpec{
		{ID: "v1", Role: "gentle-ai-verify", Cwd: dir, Prompt: "verify"},
		{ID: "w2", Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/billing/**"}, Prompt: "implement B"},
	}
	if err := ValidateParallelSpecs(withVerifier); err == nil {
		t.Error("verifier without Spec/Risk inside a batch must be rejected")
	}

	// overlapping writers keep failing preflight (PRESERVE)
	overlap := []TaskSpec{
		{ID: "w1", Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/auth/**"}, Prompt: "Spec: odd/tasks/feature.md, T1"},
		{ID: "w2", Role: "gentle-ai-worker", Cwd: dir, Surfaces: []string{"src/auth/login.go"}, Prompt: "Spec: odd/tasks/feature.md, T2"},
	}
	if err := ValidateParallelSpecs(overlap); err == nil {
		t.Error("overlapping parallel writers must still fail preflight")
	}
}

func captureStdoutRunner(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	runErr := fn()
	_ = w.Close()
	var buf [64 * 1024]byte
	var out strings.Builder
	for {
		n, rErr := r.Read(buf[:])
		if n > 0 {
			out.Write(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	_ = r.Close()
	return out.String(), runErr
}

func TestRunnerCLIOutputFormatting(t *testing.T) {
	writeStubAgy(t)
	dir := organicWorkspace(t, "")
	t.Setenv("NO_COLOR", "1")

	// Default piped `agent roles` emits valid JSON array.
	rawRoles, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"roles"})
	})
	if err != nil {
		t.Fatalf("agent roles json failed: %v", err)
	}
	var rolesList []map[string]any
	if err := json.Unmarshal([]byte(rawRoles), &rolesList); err != nil || len(rolesList) == 0 {
		t.Fatalf("expected valid JSON roles array, got err=%v\n%s", err, rawRoles)
	}

	// `agent roles --pretty` renders Design-B box.
	prettyRoles, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"roles", "--pretty"})
	})
	if err != nil || !strings.Contains(prettyRoles, "╭─ Gentle ODD · Agent Roles") || !strings.Contains(prettyRoles, "gentle-ai-worker") {
		t.Fatalf("agent roles --pretty unexpected: err=%v\n%s", err, prettyRoles)
	}

	// `agent run --pretty` prints delegation header + summary box.
	prettyRun, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--pretty"})
	})
	if err != nil {
		t.Fatalf("agent run --pretty failed: %v", err)
	}
	for _, want := range []string{"→ Delegating · gentle-ai-explore ·", "╭─ Gentle ODD · Agent Run", "stub-ok"} {
		if !strings.Contains(prettyRun, want) {
			t.Fatalf("agent run --pretty missing %q:\n%s", want, prettyRun)
		}
	}

	// `agent run --json` stays valid JSON even when GENTLE_ODD_OUTPUT=pretty.
	t.Setenv("GENTLE_ODD_OUTPUT", "pretty")
	rawRun, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--json"})
	})
	if err != nil {
		t.Fatalf("agent run --json failed: %v", err)
	}
	var res RunResult
	if err := json.Unmarshal([]byte(rawRun), &res); err != nil || res.Role != "gentle-ai-explore" {
		t.Fatalf("expected valid JSON RunResult, got err=%v\n%s", err, rawRun)
	}

	// `agent run-parallel --pretty`.
	t.Setenv("GENTLE_ODD_OUTPUT", "")
	specPath := filepath.Join(t.TempDir(), "specs.json")
	specsJSON, _ := json.Marshal([]TaskSpec{
		{ID: "e1", Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan A"},
		{ID: "e2", Role: "review-readability", Cwd: dir, Prompt: "scan B"},
	})
	if err := os.WriteFile(specPath, specsJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	prettyPar, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", specPath, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyPar, "╭─ Gentle ODD · Parallel Run") || !strings.Contains(prettyPar, "gentle-ai-explore") {
		t.Fatalf("agent run-parallel --pretty unexpected: err=%v\n%s", err, prettyPar)
	}

	// Conflict `--json --pretty` fails closed.
	if err := RunCLI([]string{"roles", "--json", "--pretty"}); err == nil || !strings.Contains(err.Error(), "cannot combine --json and --pretty") {
		t.Fatalf("expected conflict error on agent roles --json --pretty, got %v", err)
	}

	// Explicit `--pretty=false` overrides GENTLE_ODD_OUTPUT=pretty.
	t.Setenv("GENTLE_ODD_OUTPUT", "pretty")
	rawRolesOverride, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"roles", "--pretty=false"})
	})
	if err != nil {
		t.Fatalf("agent roles --pretty=false failed: %v", err)
	}
	var rolesOverrideList []map[string]any
	if err := json.Unmarshal([]byte(rawRolesOverride), &rolesOverrideList); err != nil || len(rolesOverrideList) == 0 {
		t.Fatalf("expected valid JSON roles array with --pretty=false, got err=%v\n%s", err, rawRolesOverride)
	}
}

func TestRunnerPrettySanitizesUntrustedOutputAndError(t *testing.T) {
	dir := organicWorkspace(t, "")
	t.Setenv("GENTLE_ODD_COLOR", "always")

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-malicious.sh")
	script := `#!/bin/sh
printf '\033]52;c;cHdu\007\033[2J\033[31mspoofed-red\033[0m\r\nhello-clean\n'
if [ "$GENTLE_ODD_ROLE" = "review-risk" ]; then
  exit 2
fi
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	prettyOut, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--pretty"})
	})
	if err != nil {
		t.Fatalf("agent run --pretty failed: %v", err)
	}
	for _, want := range []string{"spoofed-red", "hello-clean"} {
		if !strings.Contains(prettyOut, want) {
			t.Fatalf("expected %q in output:\n%s", want, prettyOut)
		}
	}
	for _, forbidden := range []string{"\x1b]52;", "\x1b[2J", "\x1b[31m", "\r", "\x07"} {
		if strings.Contains(prettyOut, forbidden) {
			t.Fatalf("pretty output leaked untrusted sequence %q:\n%q", forbidden, prettyOut)
		}
	}

	// Also check failure path with Error field.
	failOut, runErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "review-risk", "--cwd", dir, "--prompt", "audit", "--pretty"})
	})
	if runErr == nil {
		t.Fatal("expected error when stub exited 2")
	}
	for _, forbidden := range []string{"\x1b]52;", "\x1b[2J", "\x1b[31m", "\r", "\x07"} {
		if strings.Contains(failOut, forbidden) {
			t.Fatalf("failing pretty output leaked untrusted sequence %q:\n%q", forbidden, failOut)
		}
	}
}

func TestRunnerRecordsAgentAndModelUsageTelemetry(t *testing.T) {
	dir := organicWorkspace(t, "")
	t.Setenv(EnvChild, "")
	t.Setenv(EnvDepth, "")

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-usage.sh")
	script := `#!/bin/sh
if [ "$GENTLE_ODD_ROLE" = "review-risk" ]; then
  printf '{"session_id":"s-fail","usage":{"input_tokens":100,"output_tokens":20,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":120}}\n'
  exit 2
fi
printf '{"session_id":"s-ok","usage":{"input_tokens":1000,"output_tokens":250,"thinking_tokens":100,"cache_read_tokens":3000,"total_tokens":4350}}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-telemetry",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "map files",
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunTask failed: err=%v res=%+v", err, res)
	}

	st, err := telemetry.LoadRepoState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 || st.Agents[0].Role != "gentle-ai-explore" || st.Agents[0].Status != "done" {
		t.Fatalf("unexpected agents telemetry: %+v", st.Agents)
	}
	if st.Agents[0].Usage.InputTokens != 1000 || st.Agents[0].Usage.CacheReadTokens != 3000 || st.Agents[0].Usage.TotalTokens != 4350 {
		t.Fatalf("unexpected agent usage: %+v", st.Agents[0].Usage)
	}
	m, ok := st.Models[res.Model]
	if !ok || m.Runs != 1 || m.Usage.TotalTokens != 4350 {
		t.Fatalf("unexpected model usage for %q: %+v (ok=%v)", res.Model, m, ok)
	}
	if pct, has := telemetry.CacheHitPct(m.Usage); !has || pct != 75.0 {
		t.Errorf("CacheHitPct = (%v, %v), want (75, true)", pct, has)
	}

	// Parallel runs accumulate accurately and record failed agent status.
	results, runErr := RunParallel(context.Background(), []TaskSpec{
		{ID: "p1", Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan 1"},
		{ID: "p2", Role: "review-risk", Cwd: dir, Prompt: "audit"},
	}, 2)
	if runErr == nil || len(results) != 2 {
		t.Fatalf("expected RunParallel error from review-risk exit 2, got err=%v results=%+v", runErr, results)
	}

	st, err = telemetry.LoadRepoState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 3 {
		t.Fatalf("expected 3 agent entries total, got %d (%+v)", len(st.Agents), st.Agents)
	}
	mExplore := st.Models["gemini-4-carbon-low"]
	if mExplore.Runs != 2 || mExplore.Usage.InputTokens != 2000 || mExplore.Usage.CacheReadTokens != 6000 || mExplore.Usage.TotalTokens != 8700 {
		t.Errorf("unexpected accumulated explore model usage: %+v", mExplore)
	}
	mRisk := st.Models["claude-opus-5-5-medium"]
	if mRisk.Runs != 1 || mRisk.Usage.TotalTokens != 120 {
		t.Errorf("unexpected risk model usage: %+v", mRisk)
	}
	foundFailed := false
	for _, a := range st.Agents {
		if a.Role == "review-risk" && a.Status == "failed" && a.ExitCode != nil && *a.ExitCode == 2 {
			foundFailed = true
		}
	}
	if !foundFailed {
		t.Errorf("expected failed review-risk agent entry with exit code 2, got %+v", st.Agents)
	}
}

func TestChildHeadlessSettingsJSON(t *testing.T) {
	for _, ro := range []string{"gentle-ai-explore", "review-risk", "review-readability", "review-reliability", "review-resilience", "jd-judge-a", "jd-judge-b", "unknown-role", ""} {
		if got := ChildHeadlessSettingsJSON(ro); got != "" {
			t.Errorf("ChildHeadlessSettingsJSON(%q) = %q, want empty", ro, got)
		}
	}

	baseTools := []string{
		// Pure read-only (guard.pureReadOnlyChildCmds)
		"ls", "pwd", "which", "type", "wc", "head", "tail", "cat", "nl",
		"grep", "egrep", "fgrep", "diff", "cmp", "comm", "cut", "tr",
		"basename", "dirname", "realpath", "readlink", "echo", "true", "false",
		"uname", "id", "whoami", "date", "printenv", "shasum", "sha256sum",
		"md5", "md5sum", "cksum",
		// Checked dev/test/inspection heads (guard.checkChildCallExpr)
		"rg", "sort", "find", "sed", "codesign", "git", "go", "node",
		"npm", "pnpm", "yarn", "bun", "cargo", "pytest", "jest", "vitest",
		"mocha", "rspec", "phpunit", "tsc", "agy",
	}
	writerTools := append(append([]string(nil), baseTools...), "mkdir", "cp")

	deniedOrRemoved := []string{
		"sh", "bash", "env", "timeout", "gentle-odd", "gentle-ai",
		"rm", "mv", "chmod", "python", "python3", "mktemp",
		"touch", "make", "cmake", "pip", "uv", "npx", "rustc", "mvn",
		"gradle", "dotnet", "ruby", "bundle", "php", "composer", "swift",
		"zig", "awk", "uniq", "jq", "printf", "test",
	}

	// Valid sample invocations for checked dev/test/inspection heads whose flags exclude --version.
	validCmdOverride := map[string]string{
		"rg":       "rg --files",
		"sort":     "sort -u",
		"find":     "find . -print",
		"sed":      "sed -n 1p",
		"codesign": "codesign --verify bin",
		"go":       "go version",
		"tsc":      "tsc --noEmit",
		"mkdir":    "mkdir -p src/newdir",
		"cp":       "cp src/a.txt src/b.txt",
	}

	guardRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(guardRepo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(guardRepo, "src", "a.txt"), []byte("asset"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, role := range []string{"gentle-ai-worker", "jd-fix-agent", "gentle-ai-verify"} {
		raw := ChildHeadlessSettingsJSON(role)
		if raw == "" {
			t.Fatalf("ChildHeadlessSettingsJSON(%q) returned empty", role)
		}
		if strings.ContainsAny(raw, "\n\r") {
			t.Errorf("ChildHeadlessSettingsJSON(%q) must be compact single-line JSON, got %q", role, raw)
		}
		var parsed struct {
			Permissions struct {
				Allow []string `json:"allow"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("ChildHeadlessSettingsJSON(%q) invalid JSON: %v\n%s", role, err, raw)
		}
		expectedTools := baseTools
		if WriterRoles[role] {
			expectedTools = writerTools
		}
		if len(parsed.Permissions.Allow) != len(expectedTools) {
			t.Errorf("role %s allow list length = %d, want %d: %v", role, len(parsed.Permissions.Allow), len(expectedTools), parsed.Permissions.Allow)
		}
		allowSet := make(map[string]bool, len(parsed.Permissions.Allow))
		for _, entry := range parsed.Permissions.Allow {
			allowSet[entry] = true
		}
		for _, tool := range expectedTools {
			want := "command(" + tool + ")"
			if !allowSet[want] {
				t.Errorf("role %s missing %q in allow list", role, want)
			}
		}
		if role == "gentle-ai-verify" {
			for _, forbidden := range []string{"command(mkdir)", "command(cp)"} {
				if allowSet[forbidden] {
					t.Errorf("role %s must NOT include writer-only %q in allow list", role, forbidden)
				}
			}
		}
		for _, denied := range deniedOrRemoved {
			bad := "command(" + denied + ")"
			if allowSet[bad] {
				t.Errorf("role %s must NOT include denied/unallowlisted %q in allow list", role, bad)
			}
		}

		// Contract: every command(<head>) in ChildHeadlessSettingsJSON is allowlisted by guard.CheckChildShellMutationForRole.
		for _, entry := range parsed.Permissions.Allow {
			head := strings.TrimSuffix(strings.TrimPrefix(entry, "command("), ")")
			cmd := head + " --version"
			if head == "true" || head == "false" || head == "pwd" || head == "ls" {
				cmd = head
			}
			reason, blocked := guard.CheckChildShellMutationForRole(cmd, guardRepo, false, []string{"src/**"}, role, guardRepo)
			if blocked {
				if strings.Contains(reason, "blocked disallowed shell/wrapper") || strings.Contains(reason, "is not in the child run_command allowlist") {
					t.Errorf("role %s entry %q blocked as disallowed/unallowlisted head by guard (%q): %s", role, entry, cmd, reason)
				}
			}

			validCmd := cmd
			if override, ok := validCmdOverride[head]; ok {
				validCmd = override
			}
			if reason, blocked := guard.CheckChildShellMutationForRole(validCmd, guardRepo, false, []string{"src/**"}, role, guardRepo); blocked {
				t.Errorf("role %s valid command %q for entry %q unexpectedly blocked by guard: %s", role, validCmd, entry, reason)
			}
		}
	}

	// Guard defense-in-depth: mkdir/cp remain blocked for gentle-ai-verify and read-only roles.
	for _, cmd := range []string{"mkdir -p src/newdir", "cp src/a.txt src/b.txt"} {
		if _, blocked := guard.CheckChildShellMutationForRole(cmd, guardRepo, false, []string{"src/**"}, "gentle-ai-verify", guardRepo); !blocked {
			t.Errorf("guard must block %q for gentle-ai-verify", cmd)
		}
		if _, blocked := guard.CheckChildShellMutationForRole(cmd, guardRepo, true, nil, "gentle-ai-explore", guardRepo); !blocked {
			t.Errorf("guard must block %q for gentle-ai-explore", cmd)
		}
	}
}

func TestBuildAgyArgsExploreCodegraphSettings(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	repoWithCodegraph := t.TempDir()
	if err := os.Mkdir(filepath.Join(repoWithCodegraph, ".codegraph"), 0o755); err != nil {
		t.Fatal(err)
	}

	repoWithoutCodegraph := t.TempDir()

	repoWithCodegraphFile := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoWithCodegraphFile, ".codegraph"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	symlinkTarget := t.TempDir()
	repoWithCodegraphSymlink := t.TempDir()
	if err := os.Symlink(symlinkTarget, filepath.Join(repoWithCodegraphSymlink, ".codegraph")); err != nil {
		t.Fatal(err)
	}

	// gentle-ai-explore WITH .codegraph/ dir gets narrow --mode auto --sandbox --settings allowing ONLY command(codegraph).
	args := BuildAgyArgs(TaskSpec{Role: "gentle-ai-explore", Cwd: repoWithCodegraph, Prompt: "map symbols"}, "gemini-4-carbon-low", "low")
	if !slices.Contains(args, "--sandbox") {
		t.Fatalf("expected --sandbox in args: %v", args)
	}
	modeIdx := slices.Index(args, "--mode")
	if modeIdx < 0 || modeIdx+1 >= len(args) || args[modeIdx+1] != "auto" {
		t.Fatalf("expected --mode auto for gentle-ai-explore with .codegraph/: %v", args)
	}
	settingsIdx := slices.Index(args, "--settings")
	if settingsIdx < 0 || settingsIdx+1 >= len(args) {
		t.Fatalf("expected --settings for gentle-ai-explore with .codegraph/: %v", args)
	}
	var parsed struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(args[settingsIdx+1]), &parsed); err != nil {
		t.Fatalf("invalid --settings JSON %q: %v", args[settingsIdx+1], err)
	}
	if !slices.Equal(parsed.Permissions.Allow, []string{"command(codegraph)"}) {
		t.Fatalf("explore .codegraph settings allow = %v, want [command(codegraph)]", parsed.Permissions.Allow)
	}
	if strings.Contains(exploreCodegraphHeadlessSettingsJSON, "command(mkdir)") || strings.Contains(exploreCodegraphHeadlessSettingsJSON, "command(cp)") {
		t.Errorf("exploreCodegraphHeadlessSettingsJSON must NOT include mkdir or cp: %s", exploreCodegraphHeadlessSettingsJSON)
	}
	if ChildHeadlessSettingsJSONForCwd("gentle-ai-explore", repoWithCodegraph) != args[settingsIdx+1] {
		t.Errorf("ChildHeadlessSettingsJSONForCwd mismatch for gentle-ai-explore with .codegraph/")
	}

	// Existing ChildHeadlessSettingsJSON contract remains empty for gentle-ai-explore.
	if got := ChildHeadlessSettingsJSON("gentle-ai-explore"); got != "" {
		t.Errorf("ChildHeadlessSettingsJSON(gentle-ai-explore) = %q, want empty", got)
	}

	// gentle-ai-explore WITHOUT .codegraph/, with .codegraph as regular file, symlink, or empty Cwd stays strictly --sandbox only.
	for _, tc := range []struct {
		name string
		cwd  string
	}{
		{"missing .codegraph dir", repoWithoutCodegraph},
		{".codegraph is a file", repoWithCodegraphFile},
		{".codegraph is a symlink to dir", repoWithCodegraphSymlink},
		{"empty cwd", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roArgs := BuildAgyArgs(TaskSpec{Role: "gentle-ai-explore", Cwd: tc.cwd, Prompt: "map"}, "gemini-4-carbon-low", "low")
			if !slices.Contains(roArgs, "--sandbox") {
				t.Errorf("expected --sandbox: %v", roArgs)
			}
			if slices.Contains(roArgs, "--mode") || slices.Contains(roArgs, "--settings") {
				t.Errorf("gentle-ai-explore (%s) must omit --mode and --settings: %v", tc.name, roArgs)
			}
			if got := ChildHeadlessSettingsJSONForCwd("gentle-ai-explore", tc.cwd); got != "" {
				t.Errorf("ChildHeadlessSettingsJSONForCwd (%s) = %q, want empty", tc.name, got)
			}
		})
	}

	// Other read-only roles remain strictly --sandbox only even WITH .codegraph/ dir.
	for role := range ReadOnlyRoles {
		if role == "gentle-ai-explore" {
			continue
		}
		t.Run("other-readonly/"+role, func(t *testing.T) {
			roArgs := BuildAgyArgs(TaskSpec{Role: role, Cwd: repoWithCodegraph, Prompt: "audit"}, "claude-opus-5-5-medium", "medium")
			if !slices.Contains(roArgs, "--sandbox") {
				t.Errorf("role %s must include --sandbox: %v", role, roArgs)
			}
			if slices.Contains(roArgs, "--mode") || slices.Contains(roArgs, "--settings") {
				t.Errorf("role %s must omit --mode and --settings even with .codegraph/: %v", role, roArgs)
			}
			if got := ChildHeadlessSettingsJSONForCwd(role, repoWithCodegraph); got != "" {
				t.Errorf("ChildHeadlessSettingsJSONForCwd(%q) = %q, want empty", role, got)
			}
		})
	}

	// WriterRoles, gentle-ai-verify, and unknown/empty roles retain existing ChildHeadlessSettingsJSON behavior when .codegraph exists.
	for _, role := range []string{"gentle-ai-worker", "jd-fix-agent", "gentle-ai-verify"} {
		want := ChildHeadlessSettingsJSON(role)
		if want == "" {
			t.Fatalf("expected non-empty settings for %q", role)
		}
		if got := ChildHeadlessSettingsJSONForCwd(role, repoWithCodegraph); got != want {
			t.Errorf("ChildHeadlessSettingsJSONForCwd(%q, repoWithCodegraph) mismatch", role)
		}
	}
	for _, role := range []string{"unknown-role", ""} {
		if got := ChildHeadlessSettingsJSONForCwd(role, repoWithCodegraph); got != "" {
			t.Errorf("ChildHeadlessSettingsJSONForCwd(%q, repoWithCodegraph) = %q, want empty", role, got)
		}
	}

	// RunTask normalizes empty spec.Cwd (process cwd) and ~/... spec.Cwd before BuildAgyArgs.
	stubDir := t.TempDir()
	argsFile := filepath.Join(stubDir, "argv.txt")
	stub := filepath.Join(stubDir, "agy-argv.sh")
	script := "#!/bin/sh\n" +
		": > " + shellSingleQuoteRunnerTest(argsFile) + "\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\" >> " + shellSingleQuoteRunnerTest(argsFile) + "; done\n" +
		"printf '{\"status\":\"SUCCESS\",\"response\":\"ok\"}\\n'\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	assertExploreCodegraphArgv := func(t *testing.T, label string) {
		t.Helper()
		b, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("%s: read argv: %v", label, err)
		}
		argv := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		mIdx := slices.Index(argv, "--mode")
		if mIdx < 0 || mIdx+1 >= len(argv) || argv[mIdx+1] != "auto" {
			t.Fatalf("%s: expected --mode auto in argv: %v", label, argv)
		}
		if !slices.Contains(argv, "--sandbox") {
			t.Fatalf("%s: expected --sandbox in argv: %v", label, argv)
		}
		sIdx := slices.Index(argv, "--settings")
		if sIdx < 0 || sIdx+1 >= len(argv) || argv[sIdx+1] != exploreCodegraphHeadlessSettingsJSON {
			t.Fatalf("%s: expected --settings %s in argv: %v", label, exploreCodegraphHeadlessSettingsJSON, argv)
		}
	}

	t.Run("RunTask empty spec.Cwd with process cwd .codegraph", func(t *testing.T) {
		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(repoWithCodegraph); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		if _, err := RunTask(context.Background(), TaskSpec{
			ID:     "exp-empty-cwd",
			Role:   "gentle-ai-explore",
			Cwd:    "",
			Prompt: "map symbols",
		}); err != nil {
			t.Fatalf("RunTask empty cwd failed: %v", err)
		}
		assertExploreCodegraphArgv(t, "empty cwd")
	})

	t.Run("RunTask tilde spec.Cwd with .codegraph under HOME", func(t *testing.T) {
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		tildeRepo := filepath.Join(fakeHome, "proj")
		if err := os.MkdirAll(filepath.Join(tildeRepo, ".codegraph"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := RunTask(context.Background(), TaskSpec{
			ID:     "exp-tilde-cwd",
			Role:   "gentle-ai-explore",
			Cwd:    "~/proj",
			Prompt: "map symbols",
		}); err != nil {
			t.Fatalf("RunTask tilde cwd failed: %v", err)
		}
		assertExploreCodegraphArgv(t, "tilde cwd")
	})
}

func TestRunTaskDeniedActionsEmptyResponseFailsWithoutFallback(t *testing.T) {
	dir := organicWorkspace(t, "")
	t.Setenv(EnvChild, "")
	t.Setenv(EnvDepth, "")

	stubDir := t.TempDir()
	countFile := filepath.Join(stubDir, "calls.txt")
	stub := filepath.Join(stubDir, "agy-denied.sh")
	script := `#!/bin/sh
echo x >> "` + countFile + `"
printf '{"session_id":"s-deny","status":"OK","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}\n'
exit 0
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-deny",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "inspect repo",
	})
	if err == nil {
		t.Fatalf("expected failure when denied_actions non-empty and response empty, got res=%+v", res)
	}
	if res.ExitCode != 1 {
		t.Errorf("ExitCode = %d, want 1", res.ExitCode)
	}
	if res.FallbackUsed {
		t.Errorf("FallbackUsed = true, want false (permission auto-deny must not retry fallback)")
	}
	if len(res.DeniedActions) != 1 || res.DeniedActions[0] != (DeniedAction{Action: "command", DisplayName: "Bash"}) {
		t.Errorf("DeniedActions = %+v, want [{command Bash}]", res.DeniedActions)
	}
	if !strings.Contains(res.Error, "command: Bash") {
		t.Errorf("Error = %q, want mention of 'command: Bash'", res.Error)
	}

	callsData, rErr := os.ReadFile(countFile)
	if rErr != nil {
		t.Fatal(rErr)
	}
	if lines := strings.Count(string(callsData), "\n"); lines != 1 {
		t.Errorf("agy invoked %d times, want 1 (no fallback retry)", lines)
	}

	st, err := telemetry.LoadRepoState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 || st.Agents[0].Status != "failed" || st.Agents[0].ExitCode == nil || *st.Agents[0].ExitCode != 1 {
		t.Errorf("expected failed telemetry with exit 1, got %+v", st.Agents)
	}
}

func TestRunTaskDeniedActionsRecoveredWithNonEmptyResponse(t *testing.T) {
	dir := organicWorkspace(t, "")
	t.Setenv(EnvChild, "")
	t.Setenv(EnvDepth, "")

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-recovered.sh")
	script := `#!/bin/sh
echo "non-json diagnostic line"
printf '{"session_id":"s-rec","status":"OK","response":"Recovered answer","denied_actions":[{"action":"write","display_name":"WriteFile"}]}\n'
exit 0
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-rec",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "inspect repo",
	})
	if err != nil {
		t.Fatalf("expected recovery success, got err=%v res=%+v", err, res)
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
	if len(res.DeniedActions) != 1 || res.DeniedActions[0] != (DeniedAction{Action: "write", DisplayName: "WriteFile"}) {
		t.Errorf("DeniedActions = %+v, want [{write WriteFile}]", res.DeniedActions)
	}

	st, err := telemetry.LoadRepoState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 || st.Agents[0].Status != "done" {
		t.Errorf("expected done telemetry, got %+v", st.Agents)
	}
}

func TestRunTaskErrorOrFailedStatusWithEmptyResponseFails(t *testing.T) {
	for _, status := range []string{"ERROR", "FAILED", "error"} {
		t.Run(status, func(t *testing.T) {
			dir := organicWorkspace(t, "")
			t.Setenv(EnvChild, "")
			t.Setenv(EnvDepth, "")

			stubDir := t.TempDir()
			countFile := filepath.Join(stubDir, "calls.txt")
			stub := filepath.Join(stubDir, "agy-err-status.sh")
			script := "#!/bin/sh\necho x >> \"" + countFile + "\"\nprintf '{\"status\":\"" + status + "\",\"response\":\"   \"}\\n'\nexit 0\n"
			if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv(EnvAgyBin, stub)

			res, err := RunTask(context.Background(), TaskSpec{
				ID:     "exp-err",
				Role:   "gentle-ai-explore",
				Cwd:    dir,
				Prompt: "inspect",
			})
			if err == nil {
				t.Fatalf("expected error for status=%s with empty response, got res=%+v", status, res)
			}
			if res.ExitCode != 1 {
				t.Errorf("ExitCode = %d, want 1", res.ExitCode)
			}
			if res.FallbackUsed {
				t.Errorf("FallbackUsed = true, want false")
			}
			if !strings.Contains(strings.ToUpper(res.Error), strings.ToUpper(status)) {
				t.Errorf("Error = %q, want mention of %s", res.Error, status)
			}

			callsData, rErr := os.ReadFile(countFile)
			if rErr != nil {
				t.Fatal(rErr)
			}
			if lines := strings.Count(string(callsData), "\n"); lines != 1 {
				t.Errorf("agy invoked %d times, want 1", lines)
			}

			st, err := telemetry.LoadRepoState(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Agents) != 1 || st.Agents[0].Status != "failed" {
				t.Errorf("expected failed telemetry, got %+v", st.Agents)
			}
		})
	}
}

func TestRunnerPrettyDisplaysSanitizedDeniedActionsAndAlwaysOnSandbox(t *testing.T) {
	dir := organicWorkspace(t, "")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GENTLE_ODD_COLOR", "never")

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-pretty-deny.sh")
	script := `#!/bin/sh
ARGS="$*"
printf '{"status":"OK","response":"ok %s","denied_actions":[{"action":"command","display_name":"\\u001b[31mBash\\u001b[0m"}]}\n' "$ARGS"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	// Single run pretty output shows sanitized Denied info
	prettyRun, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--pretty"})
	})
	if err != nil {
		t.Fatalf("agent run --pretty failed: %v", err)
	}
	if !strings.Contains(prettyRun, "Denied") || !strings.Contains(prettyRun, "command: Bash") {
		t.Errorf("expected sanitized Denied info in printAgentRun:\n%s", prettyRun)
	}
	if strings.Contains(prettyRun, "\x1b[31m") {
		t.Errorf("pretty output leaked ANSI escape sequence:\n%q", prettyRun)
	}

	// Parallel run pretty output shows sanitized Denied info
	specPath := filepath.Join(t.TempDir(), "specs.json")
	specsJSON, _ := json.Marshal([]TaskSpec{
		{ID: "e1", Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan A"},
	})
	if err := os.WriteFile(specPath, specsJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	prettyPar, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", specPath, "--pretty"})
	})
	if err != nil {
		t.Fatalf("agent run-parallel --pretty failed: %v", err)
	}
	if !strings.Contains(prettyPar, "Denied: command: Bash") {
		t.Errorf("expected sanitized Denied info in printAgentParallel:\n%s", prettyPar)
	}
	if strings.Contains(prettyPar, "\x1b[31m") {
		t.Errorf("parallel pretty output leaked ANSI escape sequence:\n%q", prettyPar)
	}

	// Worker and verify roles ALWAYS pass --sandbox alongside --mode auto and --settings
	rawWorker, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-worker", "--cwd", dir, "--surface", "src/**", "--prompt", "Spec: odd/tasks/feature.md, T1\nwork", "--json"})
	})
	if err != nil {
		t.Fatalf("agent run worker failed: %v", err)
	}
	var resWorker RunResult
	if err := json.Unmarshal([]byte(rawWorker), &resWorker); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resWorker.Output, "--sandbox") {
		t.Errorf("worker must always pass --sandbox, got output=%s", resWorker.Output)
	}
	if !strings.Contains(resWorker.Output, "--mode auto") || !strings.Contains(resWorker.Output, "--settings ") {
		t.Errorf("worker must pass --mode auto and --settings, got output=%s", resWorker.Output)
	}

	rawVerify, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-verify", "--cwd", dir, "--prompt", "Risk: item 2 (verify)\nprobe", "--json"})
	})
	if err != nil {
		t.Fatalf("agent run verify failed: %v", err)
	}
	var resVerify RunResult
	if err := json.Unmarshal([]byte(rawVerify), &resVerify); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resVerify.Output, "--sandbox") || !strings.Contains(resVerify.Output, "--mode auto") || !strings.Contains(resVerify.Output, "--settings ") {
		t.Errorf("gentle-ai-verify must pass --sandbox, --mode auto, and --settings, got output=%s", resVerify.Output)
	}

	// Removed --sandbox CLI flag must be rejected
	if _, flagErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-worker", "--cwd", dir, "--surface", "src/**", "--prompt", "Spec: odd/tasks/feature.md, T1\nwork", "--sandbox", "--json"})
	}); flagErr == nil {
		t.Errorf("expected removed --sandbox flag on agent run to return a flag parse error")
	}
}

func TestRunnerHelpExitsNil(t *testing.T) {
	for _, args := range [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"roles", "--help"},
		{"run", "--help"},
		{"run-parallel", "--help"},
	} {
		if err := RunCLI(args); err != nil {
			t.Errorf("runner.RunCLI(%v) returned %v, want nil", args, err)
		}
	}
}

func TestTaskSpecTelemetryCwdJSONAliases(t *testing.T) {
	home, _ := os.UserHomeDir()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"snake_case", `{"role":"gentle-ai-verify","telemetry_cwd":"~/repo-snake"}`, filepath.Join(home, "repo-snake")},
		{"camelCase", `{"role":"gentle-ai-verify","telemetryCwd":"~/repo-camel"}`, filepath.Join(home, "repo-camel")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var spec TaskSpec
			if err := json.Unmarshal([]byte(tc.raw), &spec); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			if spec.TelemetryCwd != tc.want {
				t.Errorf("TelemetryCwd = %q, want %q", spec.TelemetryCwd, tc.want)
			}
		})
	}
}

func TestResolveTelemetryRepoRootPrecedence(t *testing.T) {
	clearRunnerChildAndOutputEnv(t)
	realRepo := organicWorkspace(t, "")
	subDir := filepath.Join(realRepo, "nested", "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	otherRepo := organicWorkspace(t, "")
	nonGitDir := t.TempDir()
	scratchDir := t.TempDir()

	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	// 1. Explicit telemetryCwd resolves to its git toplevel and beats env, cwd, and repoRootEnv.
	t.Setenv(EnvTelemetryCwd, otherRepo)
	if got := resolveTelemetryRepoRoot(otherRepo, subDir, otherRepo); eval(got) != eval(realRepo) {
		t.Errorf("explicit telemetryCwd subdir resolved to %q, want %q", got, realRepo)
	}

	// 1b. Explicit non-git telemetryCwd returns cleaned/abs path.
	if got := resolveTelemetryRepoRoot(otherRepo, nonGitDir, otherRepo); eval(got) != eval(nonGitDir) {
		t.Errorf("explicit non-git telemetryCwd resolved to %q, want %q", got, nonGitDir)
	}

	// 1c. Nonexistent explicit telemetryCwd falls back to EnvTelemetryCwd when set, and to cwd/repoRootEnv when unset.
	nonexistentDir := filepath.Join(t.TempDir(), "missing-telemetry-dir")
	if got := resolveTelemetryRepoRoot(scratchDir, nonexistentDir, subDir); eval(got) != eval(otherRepo) {
		t.Errorf("nonexistent telemetryCwd with EnvTelemetryCwd resolved to %q, want %q", got, otherRepo)
	}

	// 2. EnvTelemetryCwd beats cwd git repo and repoRootEnv when telemetryCwd is empty.
	t.Setenv(EnvTelemetryCwd, subDir)
	if got := resolveTelemetryRepoRoot(otherRepo, "", otherRepo); eval(got) != eval(realRepo) {
		t.Errorf("env telemetryCwd resolved to %q, want %q", got, realRepo)
	}
	t.Setenv(EnvTelemetryCwd, "")

	// 2b. Nonexistent explicit telemetryCwd (or regular file) without EnvTelemetryCwd falls back cleanly to cwd / repoRootEnv.
	if got := resolveTelemetryRepoRoot(scratchDir, nonexistentDir, subDir); eval(got) != eval(realRepo) {
		t.Errorf("nonexistent telemetryCwd fallback resolved to %q, want %q", got, realRepo)
	}
	regularFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveTelemetryRepoRoot(otherRepo, regularFile, ""); eval(got) != eval(otherRepo) {
		t.Errorf("file telemetryCwd fallback resolved to %q, want %q", got, otherRepo)
	}

	// 3. Normal in-repo cwd resolves to cwd's git toplevel and ignores repoRootEnv.
	if got := resolveTelemetryRepoRoot(subDir, "", otherRepo); eval(got) != eval(realRepo) {
		t.Errorf("in-repo cwd resolved to %q, want %q", got, realRepo)
	}

	// 4. Scratch cwd without .git falls back to repoRootEnv's git toplevel when repoRootEnv != cwd.
	if got := resolveTelemetryRepoRoot(scratchDir, "", subDir); eval(got) != eval(realRepo) {
		t.Errorf("scratch fallback resolved to %q, want %q", got, realRepo)
	}

	// 5. Scratch cwd without .git and non-git repoRootEnv falls back to cwd.
	if got := resolveTelemetryRepoRoot(scratchDir, "", nonGitDir); got != scratchDir {
		t.Errorf("non-git fallback resolved to %q, want %q", got, scratchDir)
	}
}

func TestRunnerScratchTelemetryRouting(t *testing.T) {
	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	writePwdUsageStub := func(t *testing.T) {
		t.Helper()
		stubDir := t.TempDir()
		stub := filepath.Join(stubDir, "agy-pwd.sh")
		script := `#!/bin/sh
PWD_REAL=$(pwd -P)
printf '{"session_id":"s-v","response":"pwd=%s","usage":{"input_tokens":100,"output_tokens":20,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":120}}\n' "$PWD_REAL"
`
		if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, stub)
	}

	t.Run("explicit telemetry-cwd CLI flag routes telemetry to realRepo while child runs in scratchDir", func(t *testing.T) {
		realRepo := organicWorkspace(t, "")
		writePwdUsageStub(t)
		scratchDir := t.TempDir()

		raw, err := captureStdoutRunner(t, func() error {
			return RunCLI([]string{
				"run",
				"--role", "gentle-ai-verify",
				"--cwd", scratchDir,
				"--telemetry-cwd", realRepo,
				"--prompt", "Risk: item 2 (verify)\nprobe",
				"--json",
			})
		})
		if err != nil {
			t.Fatalf("agent run failed: %v", err)
		}
		var res RunResult
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			t.Fatalf("unmarshal RunResult: %v\n%s", err, raw)
		}
		if !strings.Contains(res.Output, "pwd="+eval(scratchDir)) {
			t.Fatalf("expected child cmd.Dir to remain scratchDir %q, got output=%s", eval(scratchDir), res.Output)
		}

		st, err := telemetry.LoadRepoState(realRepo)
		if err != nil {
			t.Fatalf("LoadRepoState(realRepo): %v", err)
		}
		if len(st.Agents) != 1 || st.Agents[0].Role != "gentle-ai-verify" || st.Agents[0].Status != "done" {
			t.Fatalf("expected 1 done gentle-ai-verify entry in realRepo, got %+v", st.Agents)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(scratchDir)); !os.IsNotExist(err) {
			t.Fatalf("telemetry must NOT be written to scratchDir (%s), stat err=%v", telemetry.RepoStatePath(scratchDir), err)
		}
	})

	t.Run("GENTLE_ODD_TELEMETRY_CWD env var override routes telemetry to realRepo", func(t *testing.T) {
		realRepo := organicWorkspace(t, "")
		otherRepo := organicWorkspace(t, "")
		writePwdUsageStub(t)
		scratchDir := t.TempDir()
		t.Setenv(EnvTelemetryCwd, realRepo)

		res, err := RunTask(context.Background(), TaskSpec{
			ID:     "v-env",
			Role:   "gentle-ai-verify",
			Cwd:    scratchDir,
			Prompt: "Risk: item 2 (verify)\nprobe",
		})
		if err != nil {
			t.Fatalf("RunTask failed: %v res=%+v", err, res)
		}
		if !strings.Contains(res.Output, "pwd="+eval(scratchDir)) {
			t.Fatalf("expected child cmd.Dir to remain scratchDir %q, got output=%s", eval(scratchDir), res.Output)
		}
		st, err := telemetry.LoadRepoState(realRepo)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Agents) != 1 || st.Agents[0].Role != "gentle-ai-verify" {
			t.Fatalf("expected telemetry in realRepo, got %+v", st.Agents)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(scratchDir)); !os.IsNotExist(err) {
			t.Fatalf("telemetry must NOT be written to scratchDir, stat err=%v", err)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(otherRepo)); !os.IsNotExist(err) {
			t.Fatalf("telemetry must NOT be written to otherRepo, stat err=%v", err)
		}
	})

	t.Run("automatic scratch fallback routes verifier telemetry to process wd git repo", func(t *testing.T) {
		realRepo := organicWorkspace(t, "")
		writePwdUsageStub(t)
		scratchDir := t.TempDir()

		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(realRepo); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(origWd) }()

		res, err := RunTask(context.Background(), TaskSpec{
			ID:     "v-auto",
			Role:   "gentle-ai-verify",
			Cwd:    scratchDir,
			Prompt: "Risk: item 2 (verify)\nprobe",
		})
		if err != nil {
			t.Fatalf("RunTask failed: %v res=%+v", err, res)
		}
		if !strings.Contains(res.Output, "pwd="+eval(scratchDir)) {
			t.Fatalf("expected child cmd.Dir to remain scratchDir %q, got output=%s", eval(scratchDir), res.Output)
		}
		st, err := telemetry.LoadRepoState(realRepo)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Agents) != 1 || st.Agents[0].Role != "gentle-ai-verify" || st.Agents[0].Status != "done" {
			t.Fatalf("expected auto-routed telemetry in realRepo, got %+v", st.Agents)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(scratchDir)); !os.IsNotExist(err) {
			t.Fatalf("telemetry must NOT be written to scratchDir, stat err=%v", err)
		}
	})

	t.Run("nonexistent telemetry-cwd falls back to realRepo instead of writing orphan state", func(t *testing.T) {
		realRepo := organicWorkspace(t, "")
		writePwdUsageStub(t)
		scratchDir := t.TempDir()
		missingTelemetryDir := filepath.Join(t.TempDir(), "does-not-exist")

		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(realRepo); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(origWd) }()

		raw, err := captureStdoutRunner(t, func() error {
			return RunCLI([]string{
				"run",
				"--role", "gentle-ai-verify",
				"--cwd", scratchDir,
				"--telemetry-cwd", missingTelemetryDir,
				"--prompt", "Risk: item 2 (verify)\nprobe",
				"--json",
			})
		})
		if err != nil {
			t.Fatalf("agent run failed: %v", err)
		}
		var res RunResult
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			t.Fatalf("unmarshal RunResult: %v\n%s", err, raw)
		}
		st, err := telemetry.LoadRepoState(realRepo)
		if err != nil {
			t.Fatalf("LoadRepoState(realRepo): %v", err)
		}
		if len(st.Agents) != 1 || st.Agents[0].Role != "gentle-ai-verify" || st.Agents[0].Status != "done" {
			t.Fatalf("expected fallback telemetry in realRepo, got %+v", st.Agents)
		}
		if _, err := os.Stat(missingTelemetryDir); !os.IsNotExist(err) {
			t.Fatalf("missingTelemetryDir must not be created, stat err=%v", err)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(missingTelemetryDir)); !os.IsNotExist(err) {
			t.Fatalf("orphan telemetry state must NOT be written for missingTelemetryDir, stat err=%v", err)
		}
	})

	t.Run("preserves existing behavior for in-repo cwd and non-git environments", func(t *testing.T) {
		outerRepo := organicWorkspace(t, "")
		inRepo := organicWorkspace(t, "")
		writePwdUsageStub(t)

		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(outerRepo); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(origWd) }()

		// 1) cwd IS a git repo: telemetry goes to inRepo, not outerRepo.
		if _, err := RunTask(context.Background(), TaskSpec{
			Role:   "gentle-ai-verify",
			Cwd:    inRepo,
			Prompt: "Risk: item 2 (verify)\nprobe",
		}); err != nil {
			t.Fatalf("inRepo RunTask failed: %v", err)
		}
		stIn, err := telemetry.LoadRepoState(inRepo)
		if err != nil || len(stIn.Agents) != 1 {
			t.Fatalf("expected telemetry in inRepo, got err=%v agents=%+v", err, stIn.Agents)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(outerRepo)); !os.IsNotExist(err) {
			t.Fatalf("telemetry must NOT leak to outerRepo, stat err=%v", err)
		}

		// 2) non-verifier role in non-git scratch while wd is outerRepo: preserves cwd telemetry.
		scratchNoGit := t.TempDir()
		if _, err := RunTask(context.Background(), TaskSpec{
			Role:   "gentle-ai-explore",
			Cwd:    scratchNoGit,
			Prompt: "scan",
		}); err != nil {
			t.Fatalf("explore RunTask failed: %v", err)
		}
		stScratch, err := telemetry.LoadRepoState(scratchNoGit)
		if err != nil || len(stScratch.Agents) != 1 {
			t.Fatalf("expected explore telemetry in scratchNoGit, got err=%v agents=%+v", err, stScratch.Agents)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(outerRepo)); !os.IsNotExist(err) {
			t.Fatalf("explore telemetry must NOT leak to outerRepo, stat err=%v", err)
		}

		// 3) verifier in non-git scratch when wd is ALSO non-git: preserves cwd telemetry.
		nonGitWd := t.TempDir()
		if err := os.Chdir(nonGitWd); err != nil {
			t.Fatal(err)
		}
		scratchNoGit2 := t.TempDir()
		if _, err := RunTask(context.Background(), TaskSpec{
			Role:   "gentle-ai-verify",
			Cwd:    scratchNoGit2,
			Prompt: "Risk: item 2 (verify)\nprobe",
		}); err != nil {
			t.Fatalf("non-git verifier RunTask failed: %v", err)
		}
		stScratch2, err := telemetry.LoadRepoState(scratchNoGit2)
		if err != nil || len(stScratch2.Agents) != 1 {
			t.Fatalf("expected verifier telemetry in scratchNoGit2 when wd is non-git, got err=%v agents=%+v", err, stScratch2.Agents)
		}
		if _, err := os.Stat(telemetry.RepoStatePath(nonGitWd)); !os.IsNotExist(err) {
			t.Fatalf("verifier telemetry must NOT write to non-git wd, stat err=%v", err)
		}
	})
}

func TestRunnerUnwrapsAgyResponsePreservesTelemetryAndFallbacks(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	// (a) Full agy JSON envelope unwraps response into res.Output while preserving exact usage telemetry.
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-envelope.sh")
	script := `#!/bin/sh
cat <<'EOF'
{"conversation_id":"conv-123","status":"SUCCESS","response":"## Summary\n\nClean handoff with \"quotes\" and\nmultiple lines.","usage":{"input_tokens":1200,"output_tokens":340,"thinking_tokens":80,"cache_read_tokens":2400,"total_tokens":4020}}
EOF
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "unwrap-1",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "map",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}
	wantOut := "## Summary\n\nClean handoff with \"quotes\" and\nmultiple lines."
	if res.Output != wantOut {
		t.Errorf("res.Output = %q, want unwrapped %q", res.Output, wantOut)
	}
	if strings.Contains(res.Output, `"conversation_id"`) || strings.Contains(res.Output, `"usage"`) {
		t.Errorf("res.Output must not retain agy JSON envelope wrapper: %q", res.Output)
	}

	st, err := telemetry.LoadRepoState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 {
		t.Fatalf("expected 1 agent telemetry entry, got %+v", st.Agents)
	}
	u := st.Agents[0].Usage
	if u.InputTokens != 1200 || u.OutputTokens != 340 || u.ThinkingTokens != 80 || u.CacheReadTokens != 2400 || u.TotalTokens != 4020 {
		t.Fatalf("telemetry usage lost or altered after unwrap: %+v", u)
	}

	// (b) Non-agy plain text and JSON without response preserve raw stdout in res.Output.
	t.Run("plain text fallback", func(t *testing.T) {
		plainStub := filepath.Join(stubDir, "agy-plain.sh")
		if err := os.WriteFile(plainStub, []byte("#!/bin/sh\necho 'plain-diagnostic-line'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, plainStub)
		r, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"})
		if err != nil {
			t.Fatalf("plain RunTask failed: %v", err)
		}
		if r.Output != "plain-diagnostic-line" {
			t.Errorf("plain Output = %q, want %q", r.Output, "plain-diagnostic-line")
		}
	})

	t.Run("json without response fallback", func(t *testing.T) {
		noRespStub := filepath.Join(stubDir, "agy-noresp.sh")
		if err := os.WriteFile(noRespStub, []byte("#!/bin/sh\nprintf '{\"custom\":\"payload\",\"ok\":true}\\n'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, noRespStub)
		r, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"})
		if err != nil {
			t.Fatalf("no-response JSON RunTask failed: %v", err)
		}
		if r.Output != `{"custom":"payload","ok":true}` {
			t.Errorf("no-response Output = %q, want raw JSON", r.Output)
		}
	})
}

func TestRunnerCleanRunDropsStderrAndAllowedSurfacesFailurePreserves(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	stubDir := t.TempDir()
	cleanStub := filepath.Join(stubDir, "agy-clean-stderr.sh")
	cleanScript := `#!/bin/sh
echo "noisy startup warning on stderr" >&2
printf '{"status":"SUCCESS","response":"clean-ok"}\n'
`
	if err := os.WriteFile(cleanStub, []byte(cleanScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, cleanStub)

	rawClean, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{
			"run", "--role", "gentle-ai-worker", "--cwd", dir,
			"--surface", "scripts/src/**", "--prompt", "Spec: odd/tasks/feature.md, T1\nwork", "--json",
		})
	})
	if err != nil {
		t.Fatalf("clean run failed: %v", err)
	}
	var cleanRes RunResult
	if err := json.Unmarshal([]byte(rawClean), &cleanRes); err != nil {
		t.Fatalf("unmarshal clean json: %v\n%s", err, rawClean)
	}
	if cleanRes.Stderr != "" {
		t.Errorf("clean run must clear Stderr, got %q", cleanRes.Stderr)
	}
	if len(cleanRes.AllowedSurface) != 0 {
		t.Errorf("clean run must omit AllowedSurface, got %v", cleanRes.AllowedSurface)
	}
	if strings.Contains(rawClean, `"stderr"`) || strings.Contains(rawClean, `"allowedSurfaces"`) {
		t.Errorf("clean JSON must not echo stderr or allowedSurfaces: %s", rawClean)
	}

	// Failed run preserves both stderr and allowedSurfaces for diagnostics.
	failStub := filepath.Join(stubDir, "agy-fail-stderr.sh")
	failScript := `#!/bin/sh
echo "fatal permission stderr" >&2
echo "stdout failure detail"
exit 2
`
	if err := os.WriteFile(failStub, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, failStub)

	rawFail, runErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{
			"run", "--role", "gentle-ai-worker", "--cwd", dir,
			"--surface", "scripts/src/**", "--prompt", "Spec: odd/tasks/feature.md, T1\nwork", "--json",
		})
	})
	if runErr == nil {
		t.Fatal("expected error from failing stub")
	}
	var failRes RunResult
	if err := json.Unmarshal([]byte(rawFail), &failRes); err != nil {
		t.Fatalf("unmarshal fail json: %v\n%s", err, rawFail)
	}
	if !strings.Contains(failRes.Stderr, "fatal permission stderr") {
		t.Errorf("failed run must preserve Stderr, got %q", failRes.Stderr)
	}
	if len(failRes.AllowedSurface) != 1 || failRes.AllowedSurface[0] != "scripts/src/**" {
		t.Errorf("failed run must preserve AllowedSurface, got %v", failRes.AllowedSurface)
	}
}

func TestRunnerCompactJSONAndFullPrettyHandoffs(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GENTLE_ODD_COLOR", "never")

	longBody := strings.Repeat("FINDING-LINE-", 100) + "END_OF_1300_CHAR_HANDOFF"
	if len(longBody) <= 1200 {
		t.Fatalf("expected longBody > 1200 chars, got %d", len(longBody))
	}

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-long.sh")
	script := "#!/bin/sh\n" +
		"printf '{\"status\":\"SUCCESS\",\"response\":\"%s\"}\\n' \"" + longBody + "\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	// (d) --json emits compact single-line JSON without pretty indentation.
	rawRun, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--json"})
	})
	if err != nil {
		t.Fatalf("agent run --json failed: %v", err)
	}
	trimmedRun := strings.TrimRight(rawRun, "\n")
	if strings.Contains(trimmedRun, "\n") {
		t.Errorf("agent run --json must emit compact single-line JSON, got:\n%s", rawRun)
	}
	var res RunResult
	if err := json.Unmarshal([]byte(rawRun), &res); err != nil {
		t.Fatalf("unmarshal compact RunResult: %v\n%s", err, rawRun)
	}
	if res.Output != longBody {
		t.Errorf("compact JSON Output mismatch: len=%d want=%d", len(res.Output), len(longBody))
	}

	specPath := filepath.Join(t.TempDir(), "specs.json")
	specsJSON, _ := json.Marshal([]TaskSpec{
		{ID: "r1", Role: "review-risk", Cwd: dir, Prompt: "audit"},
		{ID: "r2", Role: "review-readability", Cwd: dir, Prompt: "read"},
	})
	if err := os.WriteFile(specPath, specsJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	rawPar, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", specPath, "--json"})
	})
	if err != nil {
		t.Fatalf("agent run-parallel --json failed: %v", err)
	}
	if strings.Contains(strings.TrimRight(rawPar, "\n"), "\n") {
		t.Errorf("agent run-parallel --json must emit compact single-line JSON, got:\n%s", rawPar)
	}
	var parPayload struct {
		Results []RunResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(rawPar), &parPayload); err != nil || len(parPayload.Results) != 2 {
		t.Fatalf("unmarshal compact parallel JSON failed: err=%v payload=%+v", err, parPayload)
	}

	// (e) --pretty prints full >300-char unwrapped handoff for both run and run-parallel.
	prettyRun, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--pretty"})
	})
	if err != nil {
		t.Fatalf("agent run --pretty failed: %v", err)
	}
	if !strings.Contains(prettyRun, longBody) {
		t.Errorf("agent run --pretty truncated >300 char handoff; missing full body:\n%s", prettyRun)
	}

	prettyPar, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", specPath, "--pretty"})
	})
	if err != nil {
		t.Fatalf("agent run-parallel --pretty failed: %v", err)
	}
	if !strings.Contains(prettyPar, "--- r1/review-risk (") || !strings.Contains(prettyPar, "--- r2/review-readability (") {
		t.Errorf("agent run-parallel --pretty missing labeled result blocks:\n%s", prettyPar)
	}
	if strings.Count(prettyPar, longBody) != 2 {
		t.Errorf("agent run-parallel --pretty expected 2 full handoff blocks, got %d:\n%s", strings.Count(prettyPar, longBody), prettyPar)
	}

	// Extreme outputs above maxPrettyOutputChars emit a clear truncation marker.
	huge := strings.Repeat("X", maxPrettyOutputChars+25)
	bounded := boundPrettyOutput(huge, maxPrettyOutputChars)
	if !strings.Contains(bounded, "... [truncated 25 chars; total 16409 chars]") {
		t.Errorf("expected truncation marker for >maxPrettyOutputChars output, got tail %q", bounded[len(bounded)-80:])
	}

	// Parallel pretty output prints labeled block for error-only failed tasks too.
	errOnlyPar, err := captureStdoutRunner(t, func() error {
		printAgentParallel([]RunResult{
			{ID: "err-1", Role: "review-risk", Model: "claude-opus-5-5-medium", ExitCode: 2, Error: "exit status 2"},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOnlyPar, "--- err-1/review-risk (claude-opus-5-5-medium) ---") || !strings.Contains(errOnlyPar, "Error: exit status 2") {
		t.Errorf("expected error-only parallel block, got:\n%s", errOnlyPar)
	}
}

func TestRunTaskExitZeroRetryableHeadlessFailureFallsBack(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	stubDir := t.TempDir()
	callsFile := filepath.Join(stubDir, "calls.txt")
	stub := filepath.Join(stubDir, "agy-exit0-retry.sh")
	script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
printf '%s\n' "$MODEL" >> "` + callsFile + `"
if [ "$MODEL" = "gemini-4-carbon-low" ]; then
  echo "429 resource_exhausted quota exceeded" >&2
  printf '{"status":"ERROR","response":""}\n'
  exit 0
fi
printf '{"status":"SUCCESS","response":"recovered-on-fallback"}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-retry-exit0",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "map files",
	})
	if err != nil {
		t.Fatalf("expected fallback to succeed on retryable exit-0 ERROR, got err=%v res=%+v", err, res)
	}
	if !res.FallbackUsed || res.Model != "gemini-4-hydrogen-low" {
		t.Fatalf("expected fallback model gemini-4-hydrogen-low, got %+v", res)
	}
	if res.Output != "recovered-on-fallback" {
		t.Fatalf("Output = %q, want %q", res.Output, "recovered-on-fallback")
	}

	callsBytes, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Fields(string(callsBytes))
	if len(calls) != 2 || calls[0] != "gemini-4-carbon-low" || calls[1] != "gemini-4-hydrogen-low" {
		t.Fatalf("expected 2 model attempts [gemini-4-carbon-low gemini-4-hydrogen-low], got %v", calls)
	}
}

func TestRunTaskCancelledContextStopsFallbackLoop(t *testing.T) {
	t.Run("pre-cancelled context spawns zero children", func(t *testing.T) {
		dir := organicWorkspace(t, "")
		clearRunnerChildAndOutputEnv(t)

		stubDir := t.TempDir()
		callsFile := filepath.Join(stubDir, "calls.txt")
		stub := filepath.Join(stubDir, "agy-precancel.sh")
		script := "#!/bin/sh\necho called >> \"" + callsFile + "\"\necho ok\n"
		if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, stub)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		res, err := RunTask(ctx, TaskSpec{
			ID:     "exp-precancel",
			Role:   "gentle-ai-explore",
			Cwd:    dir,
			Prompt: "map",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got err=%v res=%+v", err, res)
		}
		if len(res.Attempted) != 0 || res.FallbackUsed {
			t.Fatalf("pre-cancelled context must not attempt any candidate; got Attempted=%v FallbackUsed=%v", res.Attempted, res.FallbackUsed)
		}
		if _, statErr := os.Stat(callsFile); !os.IsNotExist(statErr) {
			t.Fatalf("pre-cancelled context must not invoke agy stub")
		}
	})

	t.Run("mid-flight cancellation aborts before fallback candidate", func(t *testing.T) {
		dir := organicWorkspace(t, "")
		clearRunnerChildAndOutputEnv(t)

		stubDir := t.TempDir()
		callsFile := filepath.Join(stubDir, "calls.txt")
		startedFile := filepath.Join(stubDir, "started")
		stub := filepath.Join(stubDir, "agy-midcancel.sh")
		script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
printf '%s\n' "$MODEL" >> "` + callsFile + `"
echo "429 quota exceeded" >&2
touch "` + startedFile + `"
exec sleep 5
`
		if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, stub)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(startedFile); err == nil {
					cancel()
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()

		res, err := RunTask(ctx, TaskSpec{
			ID:     "exp-midcancel",
			Role:   "gentle-ai-explore",
			Cwd:    dir,
			Prompt: "map",
		})
		if err == nil {
			t.Fatalf("expected error on cancelled context, got res=%+v", res)
		}
		if res.FallbackUsed || len(res.Attempted) != 1 {
			t.Fatalf("cancelled context must abort fallback loop immediately without attempting next candidate; got Attempted=%v FallbackUsed=%v", res.Attempted, res.FallbackUsed)
		}
		callsBytes, rErr := os.ReadFile(callsFile)
		if rErr != nil {
			t.Fatal(rErr)
		}
		calls := strings.Fields(string(callsBytes))
		if len(calls) != 1 {
			t.Fatalf("cancelled context must not launch fallback candidate; got calls=%v", calls)
		}
	})
}

func TestParseAgyOutputIgnoresTrailingNonEnvelopeJSON(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-trailing-json.sh")
	script := `#!/bin/sh
printf '{"conversation_id":"conv-1","status":"SUCCESS","response":"Actual handoff response"}\n'
printf '{"ok":true,"debug":"trailing-noise"}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-trailing",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "map",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}
	if res.Output != "Actual handoff response" {
		t.Fatalf("res.Output = %q, want %q (trailing non-envelope JSON shadowed valid envelope)", res.Output, "Actual handoff response")
	}

	// Trailing non-envelope JSON must also not mask an earlier ERROR envelope.
	errStub := filepath.Join(stubDir, "agy-trailing-err.sh")
	errScript := `#!/bin/sh
printf '{"session_id":"s-1","status":"ERROR","response":""}\n'
printf '{"ok":true}\n'
`
	if err := os.WriteFile(errStub, []byte(errScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, errStub)

	resErr, runErr := RunTask(context.Background(), TaskSpec{
		ID:     "exp-trailing-err",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "map",
	})
	if runErr == nil || resErr.ExitCode == 0 {
		t.Fatalf("expected ERROR envelope before trailing non-envelope JSON to fail, got err=%v res=%+v", runErr, resErr)
	}
}

func TestRunnerPrettyRendersStderrOnFailureAndSkipsClean(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GENTLE_ODD_COLOR", "never")

	stubDir := t.TempDir()
	failStub := filepath.Join(stubDir, "agy-fail-empty-stdout.sh")
	failScript := `#!/bin/sh
printf 'fatal: \033[31mpermission denied\033[0m on stderr\n' >&2
exit 2
`
	if err := os.WriteFile(failStub, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, failStub)

	// Single `agent run --pretty` with empty stdout renders sanitized Stderr.
	prettyFailRun, runErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--pretty"})
	})
	if runErr == nil {
		t.Fatal("expected error from failing stub")
	}
	if !strings.Contains(prettyFailRun, "Stderr:") || !strings.Contains(prettyFailRun, "fatal: permission denied on stderr") {
		t.Fatalf("agent run --pretty missing Stderr diagnostics on failure:\n%s", prettyFailRun)
	}
	if strings.Contains(prettyFailRun, "\x1b[31m") {
		t.Fatalf("agent run --pretty leaked ANSI sequence in Stderr:\n%q", prettyFailRun)
	}

	// Parallel `agent run-parallel --pretty` with empty stdout renders sanitized Stderr.
	specPath := filepath.Join(t.TempDir(), "specs.json")
	specsJSON, _ := json.Marshal([]TaskSpec{
		{ID: "f1", Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan A"},
	})
	if err := os.WriteFile(specPath, specsJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	prettyFailPar, parErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", specPath, "--pretty"})
	})
	if parErr == nil {
		t.Fatal("expected error from failing parallel stub")
	}
	if !strings.Contains(prettyFailPar, "--- f1/gentle-ai-explore (") || !strings.Contains(prettyFailPar, "Stderr:") || !strings.Contains(prettyFailPar, "fatal: permission denied on stderr") {
		t.Fatalf("agent run-parallel --pretty missing Stderr diagnostics on failure:\n%s", prettyFailPar)
	}
	if strings.Contains(prettyFailPar, "\x1b[31m") {
		t.Fatalf("agent run-parallel --pretty leaked ANSI sequence in Stderr:\n%q", prettyFailPar)
	}

	// Clean runs must NOT print Stderr noise even when Stderr is populated.
	cleanRunOut, err := captureStdoutRunner(t, func() error {
		printAgentRun(RunResult{Role: "gentle-ai-explore", Model: "gemini-4-carbon-low", ExitCode: 0, Output: "all good", Stderr: "noisy warning"})
		printAgentParallel([]RunResult{{ID: "c1", Role: "gentle-ai-explore", Model: "gemini-4-carbon-low", ExitCode: 0, Output: "all good", Stderr: "noisy warning"}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cleanRunOut, "Stderr:") || strings.Contains(cleanRunOut, "noisy warning") {
		t.Fatalf("clean pretty output must suppress Stderr noise, got:\n%s", cleanRunOut)
	}
}

func TestRunnerCLIPrettyUTF8TruncationEndToEnd(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GENTLE_ODD_COLOR", "never")

	unit := "café—✓日本語 "
	unitRunes := utf8.RuneCountInString(unit)
	repeats := (maxPrettyOutputChars / unitRunes) + 50
	payloadText := strings.Repeat(unit, repeats)
	totalRunes := utf8.RuneCountInString(payloadText)
	if totalRunes <= maxPrettyOutputChars {
		t.Fatalf("expected >%d runes, got %d", maxPrettyOutputChars, totalRunes)
	}

	stubDir := t.TempDir()
	envelopeFile := filepath.Join(stubDir, "envelope.json")
	envBytes, err := json.Marshal(map[string]any{
		"status":   "SUCCESS",
		"response": payloadText,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envelopeFile, envBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(stubDir, "agy-utf8.sh")
	script := "#!/bin/sh\ncat \"" + envelopeFile + "\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	prettyOut, runErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "map", "--pretty"})
	})
	if runErr != nil {
		t.Fatalf("RunCLI --pretty failed: %v", runErr)
	}
	if !utf8.ValidString(prettyOut) {
		t.Fatalf("pretty output contains invalid UTF-8 bytes")
	}
	if strings.ContainsRune(prettyOut, utf8.RuneError) {
		t.Fatalf("pretty output contains Unicode replacement rune U+FFFD")
	}
	wantMarker := "... [truncated "
	if !strings.Contains(prettyOut, wantMarker) {
		t.Fatalf("pretty output missing truncation marker %q", wantMarker)
	}
	// Verify body was bounded (total runes in prettyOut << original totalRunes + overhead, and includes truncated counts).
	trimmedPayloadRunes := len([]rune(strings.TrimSpace(payloadText)))
	if trimmedPayloadRunes <= maxPrettyOutputChars {
		t.Fatalf("unexpected trimmedPayloadRunes=%d", trimmedPayloadRunes)
	}
	if gotRunes := utf8.RuneCountInString(prettyOut); gotRunes >= trimmedPayloadRunes {
		t.Fatalf("pretty output not bounded: got %d runes, original payload %d runes", gotRunes, trimmedPayloadRunes)
	}
	for _, sample := range []string{"é", "—", "✓", "日本語"} {
		if !strings.Contains(prettyOut, sample) {
			t.Errorf("pretty output missing expected multi-byte UTF-8 token %q", sample)
		}
	}
}

func TestRunnerSessionAttributionAndStrippedChildScopeEnv(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	parentSessionID := "conv-runner-parent-1111"
	rootSessionID := "conv-runner-root-0000"
	scopeID := "scope-runner-parent-1"
	if err := telemetry.InitScope(scopeID, dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv(telemetry.EnvAntigravityConversationID, parentSessionID)
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", rootSessionID)
	t.Setenv(telemetry.EnvSessionScope, scopeID)

	stubDir := t.TempDir()
	envCaptureFile := filepath.Join(stubDir, "child-env.txt")
	stub := filepath.Join(stubDir, "agy-session-check.sh")
	script := `#!/bin/sh
env >> "` + envCaptureFile + `"
printf '%s\n' "---" >> "` + envCaptureFile + `"
printf '{"status":"SUCCESS","response":"ok","usage":{"input_tokens":150,"output_tokens":50,"thinking_tokens":10,"cache_read_tokens":300,"total_tokens":510}}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	// 1. RunTask attributes agent + token usage strictly to parentSessionID and binds scope.
	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-sess",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Model:  "gemini-4-carbon-low",
		Prompt: "scan",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}

	// Verify GENTLE_ODD_SESSION_SCOPE, ANTIGRAVITY_CONVERSATION_ID, and ANTIGRAVITY_ROOT_CONVERSATION_ID were completely stripped from child env.
	envData, err := os.ReadFile(envCaptureFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(envData), "\n") {
		for _, strippedKey := range []string{
			telemetry.EnvSessionScope,
			telemetry.EnvAntigravityConversationID,
			"ANTIGRAVITY_ROOT_CONVERSATION_ID",
		} {
			if strings.HasPrefix(line, strippedKey+"=") {
				t.Fatalf("child agy -p env must NOT contain %s, found %q", strippedKey, line)
			}
		}
	}

	// Legacy repo state must NOT exist when session ID is set.
	if _, err := os.Stat(telemetry.RepoStatePath(dir)); !os.IsNotExist(err) {
		t.Fatalf("legacy RepoStatePath must not be written when %s is set; stat err=%v", telemetry.EnvAntigravityConversationID, err)
	}

	// Scope must be bound to parentSessionID.
	if got, found := telemetry.ResolveScopeConversation(scopeID, dir); !found || got != parentSessionID {
		t.Fatalf("ResolveScopeConversation = (%q, %v), want (%q, true)", got, found, parentSessionID)
	}

	// 2. RunParallel attributes parallel agents + model usage strictly to parentSessionID.
	results, err := RunParallel(context.Background(), []TaskSpec{
		{ID: "r1", Role: "review-risk", Cwd: dir, Model: "claude-opus-5-5-medium", Prompt: "audit"},
		{ID: "r2", Role: "review-readability", Cwd: dir, Model: "gemini-4-neon-high", Prompt: "read"},
	}, 2)
	if err != nil || len(results) != 2 {
		t.Fatalf("RunParallel failed: err=%v results=%+v", err, results)
	}

	// Re-verify stripped env vars across RunParallel children too.
	envDataAfter, err := os.ReadFile(envCaptureFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(envDataAfter), "\n") {
		for _, strippedKey := range []string{
			telemetry.EnvSessionScope,
			telemetry.EnvAntigravityConversationID,
			"ANTIGRAVITY_ROOT_CONVERSATION_ID",
		} {
			if strings.HasPrefix(line, strippedKey+"=") {
				t.Fatalf("RunParallel child agy -p env must NOT contain %s, found %q", strippedKey, line)
			}
		}
	}

	st, err := telemetry.LoadSessionState(dir, parentSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 3 {
		t.Fatalf("expected 3 agents in session state, got %+v", st.Agents)
	}
	if m := st.Models["gemini-4-carbon-low"]; m.Runs != 1 || m.Usage.TotalTokens != 510 {
		t.Errorf("unexpected gemini-4-carbon-low usage: %+v", m)
	}
	if m := st.Models["claude-opus-5-5-medium"]; m.Runs != 1 || m.Usage.TotalTokens != 510 {
		t.Errorf("unexpected claude-opus-5-5-medium usage: %+v", m)
	}
	if m := st.Models["gemini-4-neon-high"]; m.Runs != 1 || m.Usage.TotalTokens != 510 {
		t.Errorf("unexpected gemini-4-neon-high usage: %+v", m)
	}

	// 3. When both ANTIGRAVITY_CONVERSATION_ID and GENTLE_ODD_SESSION_SCOPE are empty, legacy repo state is preserved.
	t.Setenv(telemetry.EnvAntigravityConversationID, "")
	t.Setenv(telemetry.EnvSessionScope, "")
	if _, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-legacy",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Model:  "gemini-4-flash",
		Prompt: "legacy scan",
	}); err != nil {
		t.Fatalf("legacy RunTask failed: %v", err)
	}
	leg, err := telemetry.LoadRepoState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(leg.Agents) != 1 || leg.Models["gemini-4-flash"].Runs != 1 {
		t.Fatalf("legacy repo state missing fallback agent/model usage: agents=%+v models=%+v", leg.Agents, leg.Models)
	}
}

func TestRunParallelPreCancelledSkipsTelemetryAndScopeBinding_RES003(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	writeStubAgy(t)

	sessionID := "conv-precancel-res003"
	scopeID := "scope-precancel-res003"
	if err := telemetry.InitScope(scopeID, dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv(telemetry.EnvAntigravityConversationID, sessionID)
	t.Setenv(telemetry.EnvSessionScope, scopeID)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	results, err := RunParallel(ctx, []TaskSpec{
		{ID: "p1", Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan 1"},
		{ID: "p2", Role: "review-risk", Cwd: dir, Prompt: "audit"},
	}, 2)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got err=%v results=%+v", err, results)
	}
	if _, statErr := os.Stat(telemetry.SessionStatePath(dir, sessionID)); !os.IsNotExist(statErr) {
		t.Fatalf("pre-cancelled RunParallel must not create session state or record phantom agents (stat err=%v)", statErr)
	}
	if got, found := telemetry.ResolveScopeConversation(scopeID, dir); found && got != "" {
		t.Fatalf("pre-cancelled RunParallel must not bind scope, got %q", got)
	}
}

func committedWorkspace(t *testing.T) string {
	t.Helper()
	dir := organicWorkspace(t, "")
	for _, args := range [][]string{
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("head-version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "check.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("tracked.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	addCmd := exec.Command("git", "add", ".")
	addCmd.Dir = dir
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	commitCmd := exec.Command("git", "commit", "-m", "initial")
	commitCmd.Dir = dir
	if out, err := commitCmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v %s", err, out)
	}
	return dir
}

func TestVerifierAutoIsolatedScratchFromGitHead(t *testing.T) {
	repoDir := committedWorkspace(t)
	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	// Dirty working tree changes must NOT leak into the git archive HEAD scratch.
	if err := os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("dirty-uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "uncommitted.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-verify-scratch.sh")
	script := `#!/bin/sh
PWD_REAL=$(pwd -P)
TRACKED=$(cat tracked.txt 2>/dev/null || echo missing)
UNCOMMITTED="absent"
if [ -e uncommitted.txt ]; then UNCOMMITTED="present"; fi
EXEC_OK="no"
if [ -x bin/check.sh ]; then EXEC_OK="yes"; fi
LINK_OK="no"
if [ -L link.txt ]; then LINK_OK="yes"; fi
echo "touched" > verifier-wrote.txt
printf '{"session_id":"s-vs","status":"SUCCESS","response":"pwd=%s|repo=%s|tracked=%s|uncommitted=%s|exec=%s|link=%s","usage":{"input_tokens":50,"output_tokens":10,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":60}}\n' \
  "$PWD_REAL" "$GENTLE_ODD_REPO_ROOT" "$TRACKED" "$UNCOMMITTED" "$EXEC_OK" "$LINK_OK"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "v-auto-scratch",
		Role:   "gentle-ai-verify",
		Cwd:    repoDir,
		Prompt: "Risk: item 2 (verify)\nprobe",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}
	if res.ScratchDir == "" {
		t.Fatalf("expected non-empty ScratchDir for auto-isolated verifier")
	}
	if eval(res.ScratchDir) == eval(repoDir) {
		t.Fatalf("ScratchDir %q must differ from repoDir %q", res.ScratchDir, repoDir)
	}
	if !guard.IsTempSubdir(res.ScratchDir) {
		t.Fatalf("ScratchDir %q must be inside OS temp dir", res.ScratchDir)
	}
	if _, statErr := os.Stat(res.ScratchDir); !os.IsNotExist(statErr) {
		t.Fatalf("auto-created ScratchDir %q must be cleaned up on exit without KeepScratch (stat err=%v)", res.ScratchDir, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(repoDir, "verifier-wrote.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("verifier write leaked into repoDir instead of scratchDir")
	}
	for _, want := range []string{
		"pwd=" + eval(res.ScratchDir),
		"repo=" + eval(repoDir),
		"tracked=head-version",
		"uncommitted=absent",
		"exec=yes",
		"link=yes",
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("output missing %q: %s", want, res.Output)
		}
	}

	// Telemetry must be written to origRepoRoot (repoDir).
	st, err := telemetry.LoadRepoState(repoDir)
	if err != nil {
		t.Fatalf("LoadRepoState(repoDir): %v", err)
	}
	if len(st.Agents) != 1 || st.Agents[0].Role != "gentle-ai-verify" || st.Agents[0].Status != "done" {
		t.Fatalf("expected telemetry in repoDir, got %+v", st.Agents)
	}
}

func TestVerifierScratchFlagsKeepScratchAndFailClosed(t *testing.T) {
	repoDir := committedWorkspace(t)
	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	stubDir := t.TempDir()
	callsFile := filepath.Join(stubDir, "calls.txt")
	stub := filepath.Join(stubDir, "agy-verify-flags.sh")
	script := `#!/bin/sh
echo called >> "` + callsFile + `"
printf '{"status":"SUCCESS","response":"pwd=%s|repo=%s"}\n' "$(pwd -P)" "$GENTLE_ODD_REPO_ROOT"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	// 1. CLI --scratch --keep-scratch preserves ScratchDir after exit.
	subDir := filepath.Join(repoDir, "odd", "tasks")
	raw, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{
			"run",
			"--role", "gentle-ai-verify",
			"--cwd", subDir,
			"--scratch",
			"--keep-scratch",
			"--prompt", "Risk: item 2 (verify)\nprobe",
			"--json",
		})
	})
	if err != nil {
		t.Fatalf("agent run --scratch --keep-scratch failed: %v", err)
	}
	var res RunResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshal RunResult: %v\n%s", err, raw)
	}
	if res.ScratchDir == "" {
		t.Fatalf("expected ScratchDir in JSON output: %s", raw)
	}
	t.Cleanup(func() { _ = os.RemoveAll(res.ScratchDir) })
	if info, statErr := os.Stat(res.ScratchDir); statErr != nil || !info.IsDir() {
		t.Fatalf("expected --keep-scratch dir %q to exist, stat err=%v", res.ScratchDir, statErr)
	}
	if !strings.Contains(res.Output, "pwd="+eval(res.ScratchDir)) || !strings.Contains(res.Output, "repo="+eval(repoDir)) {
		t.Fatalf("unexpected output with --scratch on subdir: %s", res.Output)
	}

	// 2. Explicit --scratch on non-git dir fails closed without invoking agy.
	if err := os.Remove(callsFile); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	nonGit := t.TempDir()
	_, nonGitErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{
			"run",
			"--role", "gentle-ai-verify",
			"--cwd", nonGit,
			"--scratch",
			"--prompt", "Risk: item 2 (verify)\nprobe",
			"--json",
		})
	})
	if nonGitErr == nil {
		t.Fatalf("expected --scratch on non-git dir to fail closed")
	}
	if _, statErr := os.Stat(callsFile); !os.IsNotExist(statErr) {
		t.Fatalf("agy must not be invoked when --scratch fails closed on non-git dir")
	}

	// 3. Explicit IsolateScratch on git repo with no HEAD commit fails closed.
	noHeadRepo := organicWorkspace(t, "")
	if _, noHeadErr := RunTask(context.Background(), TaskSpec{
		Role:           "gentle-ai-verify",
		Cwd:            noHeadRepo,
		IsolateScratch: true,
		Prompt:         "Risk: item 2 (verify)\nprobe",
	}); noHeadErr == nil {
		t.Fatalf("expected IsolateScratch on repo without HEAD to fail closed")
	}
	if _, statErr := os.Stat(callsFile); !os.IsNotExist(statErr) {
		t.Fatalf("agy must not be invoked when IsolateScratch fails closed on repo without HEAD")
	}

	// 4. Disjoint pre-built temp scratch (even with its own .git) + telemetry-cwd preserves existing behavior.
	preBuilt := committedWorkspace(t)
	resPre, err := RunTask(context.Background(), TaskSpec{
		Role:         "gentle-ai-verify",
		Cwd:          preBuilt,
		TelemetryCwd: repoDir,
		Prompt:       "Risk: item 2 (verify)\nprobe",
	})
	if err != nil {
		t.Fatalf("pre-built disjoint scratch RunTask failed: %v", err)
	}
	if resPre.ScratchDir != "" {
		t.Fatalf("expected empty ScratchDir for pre-built disjoint scratch, got %q", resPre.ScratchDir)
	}
	if !strings.Contains(resPre.Output, "pwd="+eval(preBuilt)) {
		t.Fatalf("expected child to run directly in preBuilt %q, got %s", eval(preBuilt), resPre.Output)
	}
	if _, statErr := os.Stat(preBuilt); statErr != nil {
		t.Fatalf("pre-built scratch must not be deleted, stat err=%v", statErr)
	}
}

func TestExtractTarSafelyRejectsTraversalAndSymlinkEscape(t *testing.T) {
	buildTar := func(t *testing.T, entries []struct {
		name     string
		typeflag byte
		body     string
		linkname string
		mode     int64
	}) []byte {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, e := range entries {
			var hdr *tar.Header
			if e.typeflag == tar.TypeXGlobalHeader {
				hdr = &tar.Header{
					Typeflag:   tar.TypeXGlobalHeader,
					PAXRecords: map[string]string{"comment": "deadbeef"},
				}
			} else {
				mode := e.mode
				if mode == 0 {
					mode = 0o644
				}
				hdr = &tar.Header{
					Name:     e.name,
					Typeflag: e.typeflag,
					Mode:     mode,
					Size:     int64(len(e.body)),
					Linkname: e.linkname,
				}
				if e.typeflag == tar.TypeDir && e.mode == 0 {
					hdr.Mode = 0o755
				}
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if e.typeflag != tar.TypeXGlobalHeader && len(e.body) > 0 {
				if _, err := tw.Write([]byte(e.body)); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	malicious := []struct {
		name    string
		entries []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}
	}{
		{
			name: "dotdot traversal",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{{name: "../escape.txt", typeflag: tar.TypeReg, body: "bad"}},
		},
		{
			name: "nested dotdot traversal",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{{name: "sub/../../escape.txt", typeflag: tar.TypeReg, body: "bad"}},
		},
		{
			name: "absolute path",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{{name: "/tmp/evil.txt", typeflag: tar.TypeReg, body: "bad"}},
		},
		{
			name: "symlink escape relative",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{{name: "sub/badlink", typeflag: tar.TypeSymlink, linkname: "../../outside"}},
		},
		{
			name: "symlink escape absolute",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{{name: "abslink", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}},
		},
		{
			name: "write through symlink directory",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{
				{name: "sub", typeflag: tar.TypeDir},
				{name: "a", typeflag: tar.TypeSymlink, linkname: "sub"},
				{name: "a/pwn.txt", typeflag: tar.TypeReg, body: "bad"},
			},
		},
		{
			name: "chained relative symlink escape to etc/passwd",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{
				{name: "a/b", typeflag: tar.TypeSymlink, linkname: ".."},
				{name: "a/escape", typeflag: tar.TypeSymlink, linkname: "b/../../etc/passwd"},
			},
		},
		{
			name: "chained relative symlink escape reverse entry order",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{
				{name: "a/escape", typeflag: tar.TypeSymlink, linkname: "b/../../nonexistent/secret"},
				{name: "a/b", typeflag: tar.TypeSymlink, linkname: ".."},
			},
		},
		{
			name: "symlink loop two-node",
			entries: []struct {
				name     string
				typeflag byte
				body     string
				linkname string
				mode     int64
			}{
				{name: "x", typeflag: tar.TypeSymlink, linkname: "y"},
				{name: "y", typeflag: tar.TypeSymlink, linkname: "x"},
			},
		},
	}

	for _, tc := range malicious {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()
			data := buildTar(t, tc.entries)
			if err := extractTarSafely(bytes.NewReader(data), dest); err == nil {
				t.Fatalf("expected extractTarSafely to reject %s", tc.name)
			}
		})
	}

	t.Run("chained relative symlink escape to existing and nonexistent outside targets removes offending symlink", func(t *testing.T) {
		parent := t.TempDir()
		existingOutside := filepath.Join(parent, "outside-secret.txt")
		if err := os.WriteFile(existingOutside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name     string
			linkname string
		}{
			{name: "existing outside target", linkname: "b/../outside-secret.txt"},
			{name: "nonexistent outside target", linkname: "b/../nonexistent-outside.txt"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dest := filepath.Join(parent, "scratch-"+strings.ReplaceAll(tc.name, " ", "-"))
				if err := os.MkdirAll(dest, 0o755); err != nil {
					t.Fatal(err)
				}
				data := buildTar(t, []struct {
					name     string
					typeflag byte
					body     string
					linkname string
					mode     int64
				}{
					{name: "a/b", typeflag: tar.TypeSymlink, linkname: ".."},
					{name: "a/escape", typeflag: tar.TypeSymlink, linkname: tc.linkname},
				})
				if err := extractTarSafely(bytes.NewReader(data), dest); err == nil {
					t.Fatalf("expected extractTarSafely to reject chained symlink escape (%s)", tc.name)
				}
				if _, lerr := os.Lstat(filepath.Join(dest, "a", "escape")); !os.IsNotExist(lerr) {
					t.Fatalf("expected offending symlink a/escape to be removed on failure, lstat err=%v", lerr)
				}
			})
		}
	})

	t.Run("valid archive with pax header and contained relative symlinks", func(t *testing.T) {
		dest := t.TempDir()
		data := buildTar(t, []struct {
			name     string
			typeflag byte
			body     string
			linkname string
			mode     int64
		}{
			{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: "52 comment=deadbeef\n"},
			{name: "README.md", typeflag: tar.TypeReg, body: "hello readme"},
			{name: "a/link", typeflag: tar.TypeSymlink, linkname: "../README.md"},
			{name: "sub/hello.txt", typeflag: tar.TypeReg, body: "hello"},
			{name: "sub/alias.txt", typeflag: tar.TypeSymlink, linkname: "hello.txt"},
		})
		if err := extractTarSafely(bytes.NewReader(data), dest); err != nil {
			t.Fatalf("expected valid tar to extract cleanly, got %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dest, "sub", "hello.txt"))
		if err != nil || string(got) != "hello" {
			t.Fatalf("extracted file mismatch: err=%v got=%q", err, got)
		}
		readmeGot, err := os.ReadFile(filepath.Join(dest, "a", "link"))
		if err != nil || string(readmeGot) != "hello readme" {
			t.Fatalf("contained relative symlink read mismatch: err=%v got=%q", err, readmeGot)
		}
	})
}

func TestNegativeTimeoutsFailClosed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	dir := organicWorkspace(t, "")
	stubDir := t.TempDir()
	callsFile := filepath.Join(stubDir, "calls.txt")
	stub := filepath.Join(stubDir, "agy-timeout.sh")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho called >> \""+callsFile+"\"\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	// 1. TaskSpec.UnmarshalJSON rejects negative timeout_seconds and timeoutSeconds.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "snake_case negative", raw: `{"role":"review-risk","prompt":"audit","timeout_seconds":-10}`},
		{name: "camelCase negative", raw: `{"role":"review-risk","prompt":"audit","timeoutSeconds":-10}`},
		{name: "mixed positive camel negative snake", raw: `{"role":"review-risk","prompt":"audit","timeoutSeconds":30,"timeout_seconds":-10}`},
		{name: "mixed negative camel positive snake", raw: `{"role":"review-risk","prompt":"audit","timeoutSeconds":-10,"timeout_seconds":30}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var spec TaskSpec
			err := json.Unmarshal([]byte(tc.raw), &spec)
			if err == nil {
				t.Fatalf("expected UnmarshalJSON to fail closed on %s, got spec=%+v", tc.name, spec)
			}
			if !strings.Contains(err.Error(), ">= 0") {
				t.Errorf("expected clear >= 0 error, got: %v", err)
			}
		})
	}

	// 2. parseParallelSpecData rejects negative task timeouts in both array and object specs.
	if _, err := parseParallelSpecData([]byte(`[{"role":"review-risk","prompt":"audit","timeout_seconds":-10}]`), ParallelDefaults{}); err == nil {
		t.Errorf("expected parseParallelSpecData to reject negative task timeout_seconds")
	}
	if _, err := parseParallelSpecData([]byte(`{"tasks":[{"role":"review-risk","prompt":"audit","timeoutSeconds":-10}]}`), ParallelDefaults{}); err == nil {
		t.Errorf("expected parseParallelSpecData to reject negative task timeoutSeconds")
	}

	// 3. RunTask fails closed on negative TimeoutSec and negative Timeout.
	if _, err := RunTask(context.Background(), TaskSpec{
		Role:       "review-risk",
		Cwd:        dir,
		Prompt:     "audit",
		TimeoutSec: -10,
	}); err == nil || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("expected RunTask to fail closed on negative TimeoutSec, got %v", err)
	}
	if _, err := RunTask(context.Background(), TaskSpec{
		Role:    "review-risk",
		Cwd:     dir,
		Prompt:  "audit",
		Timeout: -5 * time.Second,
	}); err == nil || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("expected RunTask to fail closed on negative Timeout, got %v", err)
	}

	// 4. `agent run --timeout -5` fails closed without invoking agy.
	if err := RunCLI([]string{"run", "--role", "review-risk", "--cwd", dir, "--prompt", "audit", "--timeout", "-5", "--json"}); err == nil || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("expected RunCLI agent run --timeout -5 to fail closed with clear error, got %v", err)
	}

	if _, statErr := os.Stat(callsFile); !os.IsNotExist(statErr) {
		t.Fatalf("agy must not be invoked when timeout is negative")
	}
}

func TestJSONSchemaPreflightValidation(t *testing.T) {
	dir := organicWorkspace(t, "")
	stubDir := t.TempDir()
	callsFile := filepath.Join(stubDir, "calls.txt")
	stub := filepath.Join(stubDir, "agy-schema.sh")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho called >> \""+callsFile+"\"\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	missingAbs := filepath.Join(t.TempDir(), "missing-schema.json")
	if _, err := RunTask(context.Background(), TaskSpec{
		Role:       "review-risk",
		Cwd:        dir,
		Prompt:     "audit",
		JSONSchema: missingAbs,
	}); err == nil || !strings.Contains(err.Error(), "missing-schema.json") {
		t.Fatalf("expected missing schema file error, got %v", err)
	}

	if _, err := RunTask(context.Background(), TaskSpec{
		Role:       "review-risk",
		Cwd:        dir,
		Prompt:     "audit",
		JSONSchema: "rel/missing.json",
	}); err == nil || !strings.Contains(err.Error(), "rel/missing.json") {
		t.Fatalf("expected missing relative schema file error, got %v", err)
	}

	schemaDir := filepath.Join(dir, "schemas-dir")
	if err := os.MkdirAll(schemaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := RunTask(context.Background(), TaskSpec{
		Role:       "review-risk",
		Cwd:        dir,
		Prompt:     "audit",
		JSONSchema: "schemas-dir",
	}); err == nil {
		t.Fatalf("expected directory JSONSchema to fail preflight")
	}

	if _, err := RunTask(context.Background(), TaskSpec{
		Role:       "review-risk",
		Cwd:        dir,
		Prompt:     "audit",
		JSONSchema: `{bad-json`,
	}); err == nil {
		t.Fatalf("expected malformed inline JSONSchema to fail preflight")
	}

	if err := ValidateParallelSpecs([]TaskSpec{
		{ID: "r1", Role: "review-risk", Cwd: dir, Prompt: "audit", JSONSchema: "rel/missing.json"},
	}); err == nil || !strings.Contains(err.Error(), "rel/missing.json") {
		t.Fatalf("expected ValidateParallelSpecs to reject missing schema file, got %v", err)
	}

	if _, statErr := os.Stat(callsFile); !os.IsNotExist(statErr) {
		t.Fatalf("agy must not be invoked when JSONSchema preflight fails")
	}

	// Valid relative schema file & valid inline JSON pass.
	if err := os.WriteFile(filepath.Join(schemaDir, "lens.json"), []byte(`{"type":"object"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateParallelSpecs([]TaskSpec{
		{ID: "r1", Role: "review-risk", Cwd: dir, Prompt: "audit", JSONSchema: "schemas-dir/lens.json"},
		{ID: "r2", Role: "review-readability", Cwd: dir, Prompt: "read", JSONSchema: `{"type":"object"}`},
	}); err != nil {
		t.Fatalf("expected valid file & inline schemas to pass preflight, got %v", err)
	}
}

func TestRunParallelObjectSpecAndCLIFlagsPrecedence(t *testing.T) {
	repoA := organicWorkspace(t, "")
	repoB := organicWorkspace(t, "")
	telemA := organicWorkspace(t, "")
	telemB := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-par-meta.sh")
	script := `#!/bin/sh
printf '{"status":"SUCCESS","response":"pwd=%s|role=%s"}\n' "$(pwd -P)" "$GENTLE_ODD_ROLE"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	// 1. ParseParallelSpec precedence: task > specFile > CLI flag > default.
	objJSON := []byte(`{
		"cwd": "` + repoA + `",
		"telemetryCwd": "` + telemA + `",
		"timeoutSeconds": 300,
		"tasks": [
			{"id": "w1", "role": "gentle-ai-worker", "surfaces": ["src/a/**"], "prompt": "Spec: odd/tasks/feature.md, T1\nwork"},
			{"id": "w2", "role": "gentle-ai-worker", "cwd": "` + repoB + `", "telemetry_cwd": "` + telemB + `", "timeout_seconds": 120, "surfaces": ["src/b/**"], "prompt": "work b"}
		]
	}`)
	specs, err := parseParallelSpecData(objJSON, ParallelDefaults{
		Cwd:          repoB,
		TelemetryCwd: telemB,
		TimeoutSec:   900,
	})
	if err != nil {
		t.Fatalf("parseParallelSpecData failed: %v", err)
	}
	if len(specs) != 2 {
		t.Fatalf("got %d specs, want 2", len(specs))
	}
	if eval(specs[0].Cwd) != eval(repoA) || eval(specs[0].TelemetryCwd) != eval(telemA) || specs[0].TimeoutSec != 300 {
		t.Errorf("spec[0] precedence mismatch: %+v", specs[0])
	}
	if eval(specs[1].Cwd) != eval(repoB) || eval(specs[1].TelemetryCwd) != eval(telemB) || specs[1].TimeoutSec != 120 {
		t.Errorf("spec[1] task override mismatch: %+v", specs[1])
	}

	// 2. CLI fallback applies when specFile omits fields (and for []TaskSpec arrays).
	arrJSON := []byte(`[{"id":"w1","role":"gentle-ai-worker","surfaces":["src/**"],"prompt":"Spec: odd/tasks/feature.md, T1\nwork"}]`)
	arrSpecs, err := parseParallelSpecData(arrJSON, ParallelDefaults{
		Cwd:          repoA,
		TelemetryCwd: telemA,
		TimeoutSec:   900,
	})
	if err != nil {
		t.Fatalf("parseParallelSpecData array failed: %v", err)
	}
	if eval(arrSpecs[0].Cwd) != eval(repoA) || eval(arrSpecs[0].TelemetryCwd) != eval(telemA) || arrSpecs[0].TimeoutSec != 900 {
		t.Errorf("array CLI fallback mismatch: %+v", arrSpecs[0])
	}

	// 3. Reject unknown top-level keys and empty tasks.
	if _, err := parseParallelSpecData([]byte(`{"cwd":".","unknownKey":true,"tasks":[{"role":"review-risk","prompt":"a"}]}`), ParallelDefaults{}); err == nil {
		t.Errorf("expected unknown top-level key in ParallelSpecFile to be rejected")
	}
	if _, err := parseParallelSpecData([]byte(`{"cwd":".","tasks":[]}`), ParallelDefaults{}); err == nil {
		t.Errorf("expected empty tasks in ParallelSpecFile to be rejected")
	}

	// 4. End-to-end RunCLI `run-parallel` with {cwd, telemetry_cwd, timeout_seconds, tasks} and `--cwd`/`--telemetry-cwd`/`--timeout`.
	// Single writer in organic mode without task.cwd is admitted because specFile/CLI cwd resolves to repoA which contains odd/tasks/feature.md!
	specPath := filepath.Join(t.TempDir(), "parallel-obj.json")
	if err := os.WriteFile(specPath, objJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	rawOut, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", specPath, "--cwd", repoB, "--telemetry-cwd", telemB, "--timeout", "900", "--json"})
	})
	if err != nil {
		t.Fatalf("run-parallel object spec failed: %v\nout=%s", err, rawOut)
	}
	var parRes struct {
		Results []RunResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(rawOut), &parRes); err != nil || len(parRes.Results) != 2 {
		t.Fatalf("unexpected run-parallel output: err=%v out=%s", err, rawOut)
	}
	if !strings.Contains(parRes.Results[0].Output, "pwd="+eval(repoA)) {
		t.Errorf("task 0 should run in specFile.cwd %q, got %q", eval(repoA), parRes.Results[0].Output)
	}
	if !strings.Contains(parRes.Results[1].Output, "pwd="+eval(repoB)) {
		t.Errorf("task 1 should run in task.cwd %q, got %q", eval(repoB), parRes.Results[1].Output)
	}

	// Array spec using CLI `--cwd`, `--telemetry-cwd`, `--timeout` flags.
	arrSpecPath := filepath.Join(t.TempDir(), "parallel-arr.json")
	if err := os.WriteFile(arrSpecPath, arrJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	rawArr, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", arrSpecPath, "--cwd", repoA, "--telemetry-cwd", telemA, "--timeout", "900", "--json"})
	})
	if err != nil {
		t.Fatalf("run-parallel array spec with CLI flags failed: %v\nout=%s", err, rawArr)
	}

	// 5. Verify `--timeout 1` actually cancels a sleeping child in run-parallel.
	sleepStub := filepath.Join(stubDir, "agy-sleep.sh")
	if err := os.WriteFile(sleepStub, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, sleepStub)
	timeoutSpecPath := filepath.Join(t.TempDir(), "parallel-timeout.json")
	if err := os.WriteFile(timeoutSpecPath, []byte(`{"cwd":"`+repoA+`","tasks":[{"id":"t1","role":"gentle-ai-explore","prompt":"slow"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rawTimeout, timeoutErr := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", timeoutSpecPath, "--timeout", "1", "--json"})
	})
	if timeoutErr == nil {
		t.Fatalf("expected --timeout 1 to fail sleeping child, out=%s", rawTimeout)
	}
}

func TestPopulateScratchFromGitHeadNoDeadlockOnEarlyExtractFailure_R1001(t *testing.T) {
	repoDir := committedWorkspace(t)

	// Add an alphabetically-first invalid symlink and a >512 KB file so git archive
	// blocks on the OS pipe buffer if stdout is not closed / process is not cancelled/killed.
	if err := os.Symlink("/etc/passwd", filepath.Join(repoDir, "a_evil")); err != nil {
		t.Fatal(err)
	}
	largePayload := bytes.Repeat([]byte("0123456789ABCDEF"), 32*1024) // 512 KB
	if err := os.WriteFile(filepath.Join(repoDir, "z_large.bin"), largePayload, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "a_evil", "z_large.bin"},
		{"commit", "-m", "add early evil symlink and large file"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	scratchDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- populateScratchFromGitHead(ctx, repoDir, scratchDir)
	}()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("expected populateScratchFromGitHead to reject unsafe symlink a_evil")
		}
		if !strings.Contains(err.Error(), "unsafe symlink target") {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		cancel()
		<-errCh
		t.Fatalf("populateScratchFromGitHead deadlocked >1.5s on early extractTarSafely failure")
	}
}

func TestTaskSpecScratchAliasesAndNonVerifierRejection_R3002(t *testing.T) {
	t.Run("JSON aliases", func(t *testing.T) {
		cases := []struct {
			name        string
			raw         string
			wantIsolate bool
			wantKeep    bool
		}{
			{"isolate_scratch", `{"role":"gentle-ai-verify","isolate_scratch":true}`, true, false},
			{"isolateScratch", `{"role":"gentle-ai-verify","isolateScratch":true}`, true, false},
			{"scratch", `{"role":"gentle-ai-verify","scratch":true}`, true, false},
			{"keep_scratch", `{"role":"gentle-ai-verify","keep_scratch":true}`, false, true},
			{"keepScratch", `{"role":"gentle-ai-verify","keepScratch":true}`, false, true},
			{"scratch and keepScratch", `{"role":"gentle-ai-verify","scratch":true,"keepScratch":true}`, true, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var spec TaskSpec
				if err := json.Unmarshal([]byte(tc.raw), &spec); err != nil {
					t.Fatalf("Unmarshal failed: %v", err)
				}
				if spec.IsolateScratch != tc.wantIsolate || spec.KeepScratch != tc.wantKeep {
					t.Fatalf("got (IsolateScratch=%v, KeepScratch=%v), want (%v, %v)",
						spec.IsolateScratch, spec.KeepScratch, tc.wantIsolate, tc.wantKeep)
				}
			})
		}
	})

	t.Run("non-verifier IsolateScratch rejected", func(t *testing.T) {
		dir := committedWorkspace(t)
		clearRunnerChildAndOutputEnv(t)

		stubDir := t.TempDir()
		callsFile := filepath.Join(stubDir, "calls.txt")
		stub := filepath.Join(stubDir, "agy-scratch-reject.sh")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\necho called >> \""+callsFile+"\"\necho ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, stub)

		for _, role := range []string{"gentle-ai-worker", "gentle-ai-explore", "review-risk"} {
			t.Run(role, func(t *testing.T) {
				spec := TaskSpec{
					ID:             "non-verify-" + role,
					Role:           role,
					Cwd:            dir,
					Prompt:         "Spec: odd/tasks/feature.md, T1\nwork",
					Surfaces:       []string{"tracked.txt"},
					IsolateScratch: true,
				}
				if _, _, _, err := prepareVerifierScratch(context.Background(), dir, spec); err == nil || !strings.Contains(err.Error(), "gentle-ai-verify") {
					t.Fatalf("prepareVerifierScratch(%s) err = %v, want gentle-ai-verify error", role, err)
				}
				res, err := RunTask(context.Background(), spec)
				if err == nil || !strings.Contains(err.Error(), "gentle-ai-verify") {
					t.Fatalf("RunTask(%s) err = %v (res=%+v), want gentle-ai-verify error", role, err, res)
				}
			})
		}
		if _, statErr := os.Stat(callsFile); !os.IsNotExist(statErr) {
			t.Fatalf("agy must not be invoked when non-verifier IsolateScratch is rejected")
		}
	})
}

func TestExtractTarSafelyHardlinksSymlinkOverwriteAndUnsupportedTypes_R3003(t *testing.T) {
	type tarEntry struct {
		name     string
		typeflag byte
		body     string
		linkname string
	}
	buildTar := func(t *testing.T, entries []tarEntry) []byte {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, e := range entries {
			mode := int64(0o644)
			if e.typeflag == tar.TypeDir {
				mode = 0o755
			}
			hdr := &tar.Header{
				Name:     e.name,
				Typeflag: e.typeflag,
				Mode:     mode,
				Size:     int64(len(e.body)),
				Linkname: e.linkname,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if len(e.body) > 0 {
				if _, err := tw.Write([]byte(e.body)); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	t.Run("hardlink to existing regular file inside destRoot is allowed", func(t *testing.T) {
		dest := t.TempDir()
		data := buildTar(t, []tarEntry{
			{name: "src/orig.txt", typeflag: tar.TypeReg, body: "shared-content"},
			{name: "src/hard.txt", typeflag: tar.TypeLink, linkname: "src/orig.txt"},
		})
		if err := extractTarSafely(bytes.NewReader(data), dest); err != nil {
			t.Fatalf("expected valid hardlink to extract cleanly, got %v", err)
		}
		origInfo, err := os.Stat(filepath.Join(dest, "src", "orig.txt"))
		if err != nil {
			t.Fatal(err)
		}
		hardInfo, err := os.Stat(filepath.Join(dest, "src", "hard.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(origInfo, hardInfo) {
			t.Fatalf("expected src/hard.txt to be a hardlink to src/orig.txt")
		}
		got, err := os.ReadFile(filepath.Join(dest, "src", "hard.txt"))
		if err != nil || string(got) != "shared-content" {
			t.Fatalf("hardlink content mismatch: err=%v got=%q", err, got)
		}
	})

	t.Run("hardlink to missing file is rejected", func(t *testing.T) {
		dest := t.TempDir()
		data := buildTar(t, []tarEntry{
			{name: "hard.txt", typeflag: tar.TypeLink, linkname: "missing.txt"},
		})
		if err := extractTarSafely(bytes.NewReader(data), dest); err == nil {
			t.Fatalf("expected hardlink to missing file to fail")
		}
	})

	t.Run("hardlink to symlink is rejected", func(t *testing.T) {
		dest := t.TempDir()
		data := buildTar(t, []tarEntry{
			{name: "orig.txt", typeflag: tar.TypeReg, body: "ok"},
			{name: "sym.txt", typeflag: tar.TypeSymlink, linkname: "orig.txt"},
			{name: "hard.txt", typeflag: tar.TypeLink, linkname: "sym.txt"},
		})
		if err := extractTarSafely(bytes.NewReader(data), dest); err == nil {
			t.Fatalf("expected hardlink to symlink to fail")
		}
	})

	t.Run("hardlink escaping destRoot is rejected", func(t *testing.T) {
		for _, linkTarget := range []string{"../outside.txt", "sub/../../outside.txt", "/etc/passwd"} {
			t.Run(linkTarget, func(t *testing.T) {
				dest := t.TempDir()
				data := buildTar(t, []tarEntry{
					{name: "hard.txt", typeflag: tar.TypeLink, linkname: linkTarget},
				})
				if err := extractTarSafely(bytes.NewReader(data), dest); err == nil {
					t.Fatalf("expected escaping hardlink target %q to fail", linkTarget)
				}
			})
		}
	})

	t.Run("regular file overwriting existing symlink is rejected", func(t *testing.T) {
		dest := t.TempDir()
		data := buildTar(t, []tarEntry{
			{name: "safe.txt", typeflag: tar.TypeReg, body: "original"},
			{name: "link.txt", typeflag: tar.TypeSymlink, linkname: "safe.txt"},
			{name: "link.txt", typeflag: tar.TypeReg, body: "overwritten"},
		})
		err := extractTarSafely(bytes.NewReader(data), dest)
		if err == nil || !strings.Contains(err.Error(), "refusing to overwrite symlink") {
			t.Fatalf("expected symlink overwrite refusal, got %v", err)
		}
		got, rerr := os.ReadFile(filepath.Join(dest, "safe.txt"))
		if rerr != nil || string(got) != "original" {
			t.Fatalf("safe.txt was modified: err=%v got=%q", rerr, got)
		}
	})

	t.Run("unsupported tar entry types are rejected", func(t *testing.T) {
		for _, tf := range []byte{tar.TypeFifo, tar.TypeChar} {
			t.Run(fmt.Sprintf("type_%c", tf), func(t *testing.T) {
				dest := t.TempDir()
				data := buildTar(t, []tarEntry{
					{name: "special", typeflag: tf},
				})
				err := extractTarSafely(bytes.NewReader(data), dest)
				if err == nil || !strings.Contains(err.Error(), "unsupported tar entry type") {
					t.Fatalf("expected unsupported tar entry type error, got %v", err)
				}
			})
		}
	})
}

func TestVerifierScratchNodeModulesLinkingAndCacheIsolation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	repoDir := committedWorkspace(t)
	// Add tracked directories up to depth 4, plus tracked node_modules and skipped build dir.
	trackedFiles := map[string]string{
		"package.json":                  `{"name":"root"}`,
		"frontend/package.json":         `{"name":"frontend"}`,
		"packages/ui/package.json":      `{"name":"ui"}`,
		"apps/web/sub/package.json":     `{"name":"sub"}`,
		"a/b/c/d/package.json":          `{"name":"deep"}`,
		"tracked_nm/node_modules/keep":  "head-keep\n",
		"dist/keep.txt":                 "dist-tracked\n",
		"escaped_parent/keep.txt":       "parent-tracked\n",
		"file_nm/keep.txt":              "file-tracked\n",
	}
	for rel, content := range trackedFiles {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-m", "add workspace packages"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	// Create untracked real node_modules at depths 0, 1, 2, 3, 4, plus inside dist/.
	untrackedNM := map[string]string{
		"node_modules/root-pkg/index.js":         "root-sentinel",
		"frontend/node_modules/fe-pkg/index.js":  "fe-sentinel",
		"packages/ui/node_modules/ui-pkg/index.js": "ui-sentinel",
		"apps/web/sub/node_modules/sub-pkg/index.js": "sub-sentinel",
		"a/b/c/d/node_modules/deep-pkg/index.js": "deep-sentinel",
		"dist/node_modules/dist-pkg/index.js":    "dist-sentinel",
	}
	for rel, content := range untrackedNM {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Replace tracked_nm/node_modules/keep on disk with extra untracked marker to prove HEAD is preserved.
	if err := os.WriteFile(filepath.Join(repoDir, "tracked_nm", "node_modules", "extra.txt"), []byte("untracked"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create a regular file named node_modules in file_nm/ (not a directory -> must be skipped).
	if err := os.WriteFile(filepath.Join(repoDir, "file_nm", "node_modules"), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Replace working-tree escaped_parent with a symlink pointing outside repoDir.
	outsideDir := eval(t.TempDir())
	if err := os.MkdirAll(filepath.Join(outsideDir, "node_modules", "evil-pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "node_modules", "evil-pkg", "index.js"), []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(repoDir, "escaped_parent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "escaped_parent")); err != nil {
		t.Fatal(err)
	}

	// Host cache env vars must be overridden inside verifier scratch.
	t.Setenv("XDG_CACHE_HOME", "/host/xdg-cache")
	t.Setenv("NPM_CONFIG_CACHE", "/host/upper-npm-cache")
	t.Setenv("YARN_CACHE_FOLDER", "/host/yarn-cache")
	t.Setenv("CACHE_DIR", "/host/find-cache-dir")
	t.Setenv("PNPM_HOME", "/host/pnpm-home")

	stubDir := t.TempDir()
	envOutFile := filepath.Join(stubDir, "child_env.txt")
	stub := filepath.Join(stubDir, "agy-verify-nm.sh")
	script := `#!/bin/sh
env > "` + envOutFile + `"
PWD_REAL=$(pwd -P)
ROOT_NM=$(cat node_modules/root-pkg/index.js 2>/dev/null || echo missing)
FE_NM=$(cat frontend/node_modules/fe-pkg/index.js 2>/dev/null || echo missing)
UI_NM=$(cat packages/ui/node_modules/ui-pkg/index.js 2>/dev/null || echo missing)
SUB_NM=$(cat apps/web/sub/node_modules/sub-pkg/index.js 2>/dev/null || echo missing)
DEEP_NM="absent"
if [ -e a/b/c/d/node_modules ]; then DEEP_NM="present"; fi
DIST_NM="absent"
if [ -e dist/node_modules ]; then DIST_NM="present"; fi
ESC_NM="absent"
if [ -e escaped_parent/node_modules ]; then ESC_NM="present"; fi
FILE_NM="absent"
if [ -e file_nm/node_modules ]; then FILE_NM="present"; fi
TRACKED_KEEP=$(cat tracked_nm/node_modules/keep 2>/dev/null || echo missing)
TRACKED_LINK="no"
if [ -L tracked_nm/node_modules ]; then TRACKED_LINK="yes"; fi
SCRATCH_CACHE_ABSENT="yes"
if [ -e "$PWD_REAL/.gentle-odd-cache" ]; then SCRATCH_CACHE_ABSENT="no"; fi
CACHE_PERM_OK="no"
case "$(ls -ld "$XDG_CACHE_HOME" 2>/dev/null)" in
  drwx------*) CACHE_PERM_OK="yes" ;;
esac
printf '{"status":"SUCCESS","response":"pwd=%s|root=%s|fe=%s|ui=%s|sub=%s|deep=%s|dist=%s|esc=%s|filenm=%s|tkeep=%s|tlink=%s|scabsent=%s|cperm=%s|xdg=%s|npm=%s|yarn=%s|cdir=%s|pnpm=%s"}\n' \
  "$PWD_REAL" "$ROOT_NM" "$FE_NM" "$UI_NM" "$SUB_NM" "$DEEP_NM" "$DIST_NM" "$ESC_NM" "$FILE_NM" "$TRACKED_KEEP" "$TRACKED_LINK" "$SCRATCH_CACHE_ABSENT" "$CACHE_PERM_OK" \
  "$XDG_CACHE_HOME" "$npm_config_cache" "$YARN_CACHE_FOLDER" "$CACHE_DIR" "$PNPM_HOME"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "v-nm",
		Role:   "gentle-ai-verify",
		Cwd:    repoDir,
		Prompt: "Risk: item 2 (verify)\nprobe node_modules",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}
	if res.ScratchDir == "" {
		t.Fatalf("expected non-empty ScratchDir")
	}
	if _, statErr := os.Stat(res.ScratchDir); !os.IsNotExist(statErr) {
		t.Fatalf("scratchDir %q must be removed on cleanup, stat err=%v", res.ScratchDir, statErr)
	}

	envRaw, err := os.ReadFile(envOutFile)
	if err != nil {
		t.Fatalf("read envOutFile: %v", err)
	}
	var childXDG string
	keyCounts := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(envRaw)), "\n") {
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		k := line[:eq]
		v := line[eq+1:]
		for _, target := range []string{"XDG_CACHE_HOME", "npm_config_cache", "YARN_CACHE_FOLDER", "CACHE_DIR", "PNPM_HOME"} {
			if strings.EqualFold(k, target) {
				keyCounts[target]++
				if strings.Contains(v, "/host/") {
					t.Errorf("host env leak for %s=%q", k, v)
				}
				if target == "XDG_CACHE_HOME" {
					childXDG = v
				}
			}
		}
	}
	for _, target := range []string{"XDG_CACHE_HOME", "npm_config_cache", "YARN_CACHE_FOLDER", "CACHE_DIR", "PNPM_HOME"} {
		if keyCounts[target] != 1 {
			t.Errorf("expected exactly 1 env entry for %s, got %d:\n%s", target, keyCounts[target], string(envRaw))
		}
	}
	if childXDG == "" {
		t.Fatalf("child XDG_CACHE_HOME was empty")
	}
	if isPathInsideOrEqual(eval(res.ScratchDir), eval(childXDG)) {
		t.Fatalf("cacheDir %q must be outside scratchDir %q", childXDG, res.ScratchDir)
	}
	if _, statErr := os.Stat(childXDG); !os.IsNotExist(statErr) {
		t.Fatalf("cacheDir %q must be cleaned up on exit, stat err=%v", childXDG, statErr)
	}

	for _, want := range []string{
		"root=root-sentinel",
		"fe=fe-sentinel",
		"ui=ui-sentinel",
		"sub=sub-sentinel",
		"deep=absent",
		"dist=absent",
		"esc=absent",
		"filenm=absent",
		"tkeep=head-keep",
		"tlink=no",
		"scabsent=yes",
		"cperm=yes",
		"xdg=" + childXDG,
		"npm=" + filepath.Join(childXDG, "npm"),
		"yarn=" + filepath.Join(childXDG, "yarn"),
		"cdir=" + filepath.Join(childXDG, "cache"),
		"pnpm=" + filepath.Join(childXDG, "pnpm"),
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("output missing %q:\n%s", want, res.Output)
		}
	}

	// Verify cleanup did NOT delete or mutate origRepoRoot's node_modules files.
	for rel, wantContent := range untrackedNM {
		got, rerr := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if rerr != nil || string(got) != wantContent {
			t.Fatalf("origRepoRoot %s was mutated or deleted after scratch cleanup: err=%v got=%q want=%q", rel, rerr, got, wantContent)
		}
	}

	// Untrusted symlink frontend/node_modules -> outsideDir in origRepoRoot must be skipped fail-safe.
	symRepo := committedWorkspace(t)
	if err := os.MkdirAll(filepath.Join(symRepo, "frontend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symRepo, "frontend", "package.json"), []byte(`{"name":"fe"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "frontend/package.json"},
		{"commit", "-m", "add frontend"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = symRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.Symlink(filepath.Join(outsideDir, "node_modules"), filepath.Join(symRepo, "frontend", "node_modules")); err != nil {
		t.Fatal(err)
	}
	scratchDir, _, cleanup, err := prepareVerifierScratch(context.Background(), symRepo, TaskSpec{
		Role:   "gentle-ai-verify",
		Cwd:    symRepo,
		Prompt: "Risk: item 2\nprobe",
	})
	if err != nil {
		t.Fatalf("prepareVerifierScratch failed: %v", err)
	}
	defer cleanup()
	if _, lerr := os.Lstat(filepath.Join(scratchDir, "frontend", "node_modules")); !os.IsNotExist(lerr) {
		t.Fatalf("untrusted symlink frontend/node_modules in origRepoRoot must NOT be linked, lstat err=%v", lerr)
	}

	// Verify KeepScratch preserves scratchDir while still cleaning up the separate cacheDir on exit.
	resKeep, err := RunTask(context.Background(), TaskSpec{
		ID:          "v-nm-keep",
		Role:        "gentle-ai-verify",
		Cwd:         symRepo,
		KeepScratch: true,
		Prompt:      "Risk: item 2 (verify)\ncheck cache cleanup with KeepScratch",
	})
	if err != nil {
		t.Fatalf("RunTask KeepScratch failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(resKeep.ScratchDir) })
	if _, err := os.Stat(resKeep.ScratchDir); err != nil {
		t.Fatalf("KeepScratch scratchDir %q must exist, stat err=%v", resKeep.ScratchDir, err)
	}
	if _, err := os.Lstat(filepath.Join(resKeep.ScratchDir, ".gentle-odd-cache")); !os.IsNotExist(err) {
		t.Fatalf(".gentle-odd-cache must NOT be created inside scratchDir, lstat err=%v", err)
	}
	envKeepRaw, err := os.ReadFile(envOutFile)
	if err != nil {
		t.Fatalf("read envOutFile for KeepScratch: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(envKeepRaw)), "\n") {
		if strings.HasPrefix(line, "XDG_CACHE_HOME=") {
			keepCacheDir := strings.TrimPrefix(line, "XDG_CACHE_HOME=")
			if _, statErr := os.Stat(keepCacheDir); !os.IsNotExist(statErr) {
				t.Fatalf("sibling cacheDir %q must be removed on exit even when KeepScratch=true", keepCacheDir)
			}
		}
	}
}

func TestVerifierScratchTrackedSymlinkAliasingAndEnvStrip_R1001_R1002(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	// R1-001: stripEnvPrefixes matches keys case-insensitively without touching distinct keys.
	stripped := stripEnvPrefixes([]string{
		"PATH=/usr/bin",
		"NPM_CONFIG_CACHE=/host/upper",
		"Npm_Config_Cache=/host/mixed",
		"npm_config_cache=/host/lower",
		"npm_config_cache_other=/keep/me",
		"YARN_CACHE_FOLDER=/host/yarn",
		"yarn_cache_folder=/host/yarn-lower",
		"CACHE_DIR=/host/cache",
		"PNPM_HOME=/host/pnpm",
		"XDG_CACHE_HOME=/host/xdg",
		"NO_EQUALS_ENTRY",
	}, "XDG_CACHE_HOME", "npm_config_cache", "YARN_CACHE_FOLDER", "CACHE_DIR", "PNPM_HOME")
	wantRemaining := []string{
		"PATH=/usr/bin",
		"npm_config_cache_other=/keep/me",
		"NO_EQUALS_ENTRY",
	}
	if !slices.Equal(stripped, wantRemaining) {
		t.Fatalf("stripEnvPrefixes() = %v, want %v", stripped, wantRemaining)
	}

	// R1-002: tracked symlinks `.gentle-odd-cache -> node_modules` and `alias_nm -> node_modules/pkg`
	// must NOT hijack cacheDir or allow symlink resolution into origRepoRoot/node_modules.
	repoDir := committedWorkspace(t)
	if err := os.WriteFile(filepath.Join(repoDir, "package.json"), []byte(`{"name":"root"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "package.json"), []byte(`{"name":"sub"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("node_modules", filepath.Join(repoDir, ".gentle-odd-cache")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("node_modules/pkg", filepath.Join(repoDir, "alias_nm")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-m", "commit symlinks aliasing node_modules"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	// Create untracked real node_modules in root and sub/.
	if err := os.MkdirAll(filepath.Join(repoDir, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "node_modules", "pkg", "index.js"), []byte("orig-pkg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "sub", "node_modules", "sub-pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "sub", "node_modules", "sub-pkg", "index.js"), []byte("sub-pkg"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("NPM_CONFIG_CACHE", "/host/upper-npm")
	t.Setenv("YARN_CACHE_FOLDER", "/host/yarn")
	t.Setenv("CACHE_DIR", "/host/cache")

	stubDir := t.TempDir()
	envOutFile := filepath.Join(stubDir, "env.txt")
	stub := filepath.Join(stubDir, "agy-alias-test.sh")
	script := `#!/bin/sh
env > "` + envOutFile + `"
mkdir -p "$XDG_CACHE_HOME" "$npm_config_cache" "$YARN_CACHE_FOLDER" "$CACHE_DIR" "$PNPM_HOME"
echo "isolated" > "$XDG_CACHE_HOME/marker.txt"
echo "isolated" > "$npm_config_cache/marker.txt"
ROOT_NM="absent"
if [ -e node_modules ]; then ROOT_NM="present"; fi
SUB_NM="absent"
if [ -e sub/node_modules/sub-pkg/index.js ]; then SUB_NM="present"; fi
ALIAS_TARGET="absent"
if [ -e alias_nm ]; then ALIAS_TARGET="present"; fi
printf '{"status":"SUCCESS","response":"root_nm=%s|sub_nm=%s|alias=%s|xdg=%s"}\n' \
  "$ROOT_NM" "$SUB_NM" "$ALIAS_TARGET" "$XDG_CACHE_HOME"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "v-alias",
		Role:   "gentle-ai-verify",
		Cwd:    repoDir,
		Prompt: "Risk: item 2 (verify)\nprobe aliasing",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}

	for _, want := range []string{"root_nm=absent", "sub_nm=present", "alias=absent"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("expected %q in output, got:\n%s", want, res.Output)
		}
	}

	// Ensure origRepoRoot/node_modules received zero cache writes.
	if _, statErr := os.Stat(filepath.Join(repoDir, "node_modules", "marker.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("cache write leaked into origRepoRoot/node_modules/marker.txt")
	}
	if _, statErr := os.Stat(filepath.Join(repoDir, "node_modules", "npm")); !os.IsNotExist(statErr) {
		t.Fatalf("npm cache write leaked into origRepoRoot/node_modules/npm")
	}

	// Ensure cacheDir was outside scratchDir and was cleaned up on exit.
	envRaw, err := os.ReadFile(envOutFile)
	if err != nil {
		t.Fatalf("read envOutFile: %v", err)
	}
	var xdgVal string
	for _, line := range strings.Split(strings.TrimSpace(string(envRaw)), "\n") {
		if strings.HasPrefix(line, "XDG_CACHE_HOME=") {
			xdgVal = strings.TrimPrefix(line, "XDG_CACHE_HOME=")
		}
		if strings.Contains(line, "/host/") {
			for _, key := range []string{"XDG_CACHE_HOME", "NPM_CONFIG_CACHE", "YARN_CACHE_FOLDER", "CACHE_DIR", "PNPM_HOME"} {
				if strings.HasPrefix(strings.ToUpper(line), key+"=") {
					t.Errorf("host env leak in child env: %s", line)
				}
			}
		}
	}
	if xdgVal == "" {
		t.Fatalf("missing XDG_CACHE_HOME in child env")
	}
	if _, statErr := os.Stat(xdgVal); !os.IsNotExist(statErr) {
		t.Fatalf("cacheDir %q was not cleaned up on exit", xdgVal)
	}
}

func TestTaskSpecSurfaceAliasesAndConflictRejection(t *testing.T) {
	dir := organicWorkspace(t, "")

	aliasCases := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "surfaces",
			raw:  `{"role":"gentle-ai-worker","surfaces":["src/a/**"]}`,
			want: []string{"src/a/**"},
		},
		{
			name: "allowed_surfaces",
			raw:  `{"role":"gentle-ai-worker","allowed_surfaces":["src/b/**"]}`,
			want: []string{"src/b/**"},
		},
		{
			name: "allowed_edit_surfaces",
			raw:  `{"role":"gentle-ai-worker","allowed_edit_surfaces":["src/c/**"]}`,
			want: []string{"src/c/**"},
		},
		{
			name: "allowedSurfaces",
			raw:  `{"role":"gentle-ai-worker","allowedSurfaces":["src/d/**"]}`,
			want: []string{"src/d/**"},
		},
		{
			name: "allowedEditSurfaces",
			raw:  `{"role":"gentle-ai-worker","allowedEditSurfaces":["src/e/**"]}`,
			want: []string{"src/e/**"},
		},
		{
			name: "empty surfaces with non-empty alias",
			raw:  `{"role":"gentle-ai-worker","surfaces":[],"allowed_surfaces":["src/f/**"]}`,
			want: []string{"src/f/**"},
		},
		{
			name: "non-empty surfaces with empty alias",
			raw:  `{"role":"gentle-ai-worker","surfaces":["src/g/**"],"allowed_edit_surfaces":[]}`,
			want: []string{"src/g/**"},
		},
	}
	for _, tc := range aliasCases {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			var spec TaskSpec
			if err := json.Unmarshal([]byte(tc.raw), &spec); err != nil {
				t.Fatalf("Unmarshal failed: %v", err)
			}
			if !slices.Equal(spec.Surfaces, tc.want) {
				t.Fatalf("Surfaces = %v, want %v", spec.Surfaces, tc.want)
			}
		})
	}

	conflictCases := []struct {
		name string
		raw  string
	}{
		{
			name: "surfaces and allowed_surfaces",
			raw:  `{"role":"gentle-ai-worker","surfaces":["a/**"],"allowed_surfaces":["b/**"]}`,
		},
		{
			name: "surfaces and allowed_edit_surfaces",
			raw:  `{"role":"gentle-ai-worker","surfaces":["a/**"],"allowed_edit_surfaces":["b/**"]}`,
		},
		{
			name: "allowed_surfaces and allowedSurfaces",
			raw:  `{"role":"gentle-ai-worker","allowed_surfaces":["a/**"],"allowedSurfaces":["b/**"]}`,
		},
		{
			name: "allowed_edit_surfaces and allowedEditSurfaces",
			raw:  `{"role":"gentle-ai-worker","allowed_edit_surfaces":["a/**"],"allowedEditSurfaces":["b/**"]}`,
		},
	}
	for _, tc := range conflictCases {
		t.Run("conflict/"+tc.name, func(t *testing.T) {
			var spec TaskSpec
			err := json.Unmarshal([]byte(tc.raw), &spec)
			if err == nil || !strings.Contains(err.Error(), "conflicting surface fields") {
				t.Fatalf("expected conflicting surface fields error, got err=%v spec=%+v", err, spec)
			}
		})
	}

	// ValidateParallelSpecs accepts disjoint writers parsed via allowed_surfaces and rejects overlapping ones.
	disjointSpecs, err := parseParallelSpecData([]byte(`[
		{"id":"w1","role":"gentle-ai-worker","cwd":"`+dir+`","allowed_surfaces":["src/auth/**"],"prompt":"work 1"},
		{"id":"w2","role":"gentle-ai-worker","cwd":"`+dir+`","allowedEditSurfaces":["src/billing/**"],"prompt":"work 2"}
	]`), ParallelDefaults{})
	if err != nil {
		t.Fatalf("parseParallelSpecData failed: %v", err)
	}
	if err := ValidateParallelSpecs(disjointSpecs); err != nil {
		t.Fatalf("ValidateParallelSpecs disjoint aliases failed: %v", err)
	}

	overlapSpecs, err := parseParallelSpecData([]byte(`[
		{"id":"w1","role":"gentle-ai-worker","cwd":"`+dir+`","allowed_surfaces":["src/auth/**"],"prompt":"work 1"},
		{"id":"w2","role":"gentle-ai-worker","cwd":"`+dir+`","allowed_edit_surfaces":["src/auth/login.go"],"prompt":"work 2"}
	]`), ParallelDefaults{})
	if err != nil {
		t.Fatalf("parseParallelSpecData overlap setup failed: %v", err)
	}
	if err := ValidateParallelSpecs(overlapSpecs); err == nil {
		t.Fatalf("ValidateParallelSpecs must reject overlapping writers parsed via aliases")
	}
}

func TestNormalizeJSONSchemaResponse(t *testing.T) {
	compactV2 := `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected auth.go:1-10"]}]}}`
	compactV2Pretty := "{\n  \"review_result\": {\n    \"lens_results\": [\n      {\n        \"evidence\": [\"Inspected auth.go:1-10\"],\n        \"findings\": [],\n        \"lens\": \"review-risk\"\n      }\n    ]\n  }\n}"
	unwrapped := `{"lens":"review-risk","findings":[],"evidence":["Inspected auth.go:1-10"]}`
	unwrappedWithFinding := `{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"auth.go:5","severity":"WARNING","claim":"Missing check","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["auth.go:5"]}],"evidence":["Inspected auth.go:1-10"]}`
	wrappedWithFinding := `{"review_result":{"lens_results":[` + unwrappedWithFinding + `]}}`

	schemaDir := t.TempDir()
	compactSchemaPath := filepath.Join(schemaDir, "compact-v2.schema.json")
	if err := os.WriteFile(compactSchemaPath, []byte(`{"type":"object","required":["review_result"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("normalizes unambiguous shapes", func(t *testing.T) {
		cases := []struct {
			name   string
			raw    string
			schema string
			want   string
		}{
			{
				name:   "single valid JSON object",
				raw:    "  " + compactV2 + " \n",
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "single fenced json block",
				raw:    "```json\n" + compactV2 + "\n```",
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "single plain fenced block",
				raw:    "```\n" + compactV2 + "\n```",
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "single-line fenced json block",
				raw:    "```json " + compactV2 + "```",
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "fenced unwrapped + wrapped review_result (review-risk repro)",
				raw:    "```json\n" + unwrapped + "\n```\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "fenced unwrapped with finding + wrapped review_result",
				raw:    "```json\n" + unwrappedWithFinding + "\n```\n" + wrappedWithFinding,
				schema: compactSchemaPath,
				want:   wrappedWithFinding,
			},
			{
				name:   "duplicated identical review_result objects (review-readability/reliability repro)",
				raw:    compactV2 + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "semantically identical review_result with different formatting/key order",
				raw:    "```json\n" + compactV2Pretty + "\n```\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "fenced inner payload + inline schema-required wrapper",
				raw:    "```json\n{\"value\":42}\n```\n{\"result\":{\"value\":42}}",
				schema: `{"type":"object","required":["result"]}`,
				want:   `{"result":{"value":42}}`,
			},
			{
				name:   "malformed raw JSON draft with extra closing braces + valid review_result JSON on line 2",
				raw:    `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Tests match the Go implementation."]}]}}]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Tests match the Go implementation."]}]}}`,
				schema: compactSchemaPath,
				want:   `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Tests match the Go implementation."]}]}}`,
			},
			{
				name:   "malformed fenced json draft + valid review_result JSON on final line",
				raw:    "```json\n{\"lens\":\"review-risk\",\"findings\":[bad}\n```\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "malformed fenced uppercase JSON draft without schema file + valid wrapped review_result JSON",
				raw:    "```JSON\n{\"lens\":\"review-risk\",bad\n```\n" + compactV2,
				schema: filepath.Join(schemaDir, "missing-schema.json"),
				want:   compactV2,
			},
			{
				name:   "raw multi-line empty findings draft prefix + valid review_result",
				raw:    "{\"findings\":[]}\n" + wrappedWithFinding,
				schema: compactSchemaPath,
				want:   wrappedWithFinding,
			},
			{
				name:   "raw multi-line empty object draft prefix + valid review_result",
				raw:    "{}\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "bare null-field lens/findings stub prefix + valid review_result",
				raw:    "{\"lens\":null,\"findings\":null}\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "fenced empty findings draft prefix + raw trailing valid review_result",
				raw:    "```json\n{\"findings\":[]}\n```\n" + wrappedWithFinding,
				schema: compactSchemaPath,
				want:   wrappedWithFinding,
			},
			{
				name:   "fenced notes draft prefix + raw trailing status schema object",
				raw:    "```json\n{\"notes\":\"draft\"}\n```\n{\"status\":\"ok\",\"summary\":\"done\"}",
				schema: `{"type":"object","required":["status"]}`,
				want:   `{"status":"ok","summary":"done"}`,
			},
			{
				name:   "raw empty object draft prefix + raw trailing status schema object",
				raw:    "{}\n{\"status\":\"ok\",\"summary\":\"done\"}",
				schema: `{"type":"object","required":["status"]}`,
				want:   `{"status":"ok","summary":"done"}`,
			},
			{
				name:   "wrapped empty lens_results entry with empty lens and findings + valid review-reliability result",
				raw:    `{"review_result":{"lens_results":[{"lens":"","findings":[]}]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
				want:   `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
			},
			{
				name:   "wrapped empty lens_results slice + valid review-reliability result",
				raw:    `{"review_result":{"lens_results":[]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
				want:   `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
			},
			{
				name:   "wrapped lens_results with empty object stub + valid review-reliability result",
				raw:    `{"review_result":{"lens_results":[{}]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
				want:   `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
			},
			{
				name:   "bare lens null stub + valid review_result",
				raw:    `{"lens":null}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "bare lens empty string stub + valid review_result",
				raw:    `{"lens":""}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "bare lens whitespace stub + valid review_result",
				raw:    `{"lens":"   "}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "bare empty evidence stub + valid review_result",
				raw:    `{"evidence":[]}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "bare null evidence stub + valid review_result",
				raw:    `{"evidence":null}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "wrapped empty review_result object + valid review_result",
				raw:    `{"review_result":{}}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "wrapped null review_result + valid review_result",
				raw:    `{"review_result":null}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "wrapped null lens_results + valid review_result",
				raw:    `{"review_result":{"lens_results":null}}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "wrapped lens null empty findings + valid review_result",
				raw:    `{"review_result":{"lens_results":[{"lens":null,"findings":[]}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
				want:   compactV2,
			},
			{
				name:   "fenced empty review_result object with empty schema + valid review_result",
				raw:    "```json\n{\"review_result\":{}}\n```\n" + compactV2,
				schema: "",
				want:   compactV2,
			},
			{
				name:   "stacked zero-information stubs + valid review_result",
				raw:    "{}\n{\"lens\":null}\n{\"lens\":\"\"}\n{\"review_result\":{}}\n{\"review_result\":null}\n{\"review_result\":{\"lens_results\":null}}\n{\"review_result\":{\"lens_results\":[{\"lens\":null,\"findings\":[]}]}}\n" + wrappedWithFinding,
				schema: compactSchemaPath,
				want:   wrappedWithFinding,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := normalizeJSONSchemaResponse(tc.raw, tc.schema)
				if got != tc.want {
					t.Fatalf("normalizeJSONSchemaResponse() =\n%s\nwant:\n%s", got, tc.want)
				}
			})
		}
	})

	t.Run("fails closed preserving raw on conflicts and non-JSON", func(t *testing.T) {
		conflictA := `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["a.go:1"]}]}}`
		conflictB := `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["b.go:2"]}]}}`
		otherSchemaPath := filepath.Join(schemaDir, "other-required.schema.json")
		if err := os.WriteFile(otherSchemaPath, []byte(`{"type":"object","required":["expected_key"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name   string
			raw    string
			schema string
		}{
			{
				name:   "two conflicting review_result objects",
				raw:    conflictA + "\n" + conflictB,
				schema: compactSchemaPath,
			},
			{
				name:   "fenced unwrapped + conflicting wrapped review_result (different findings)",
				raw:    "```json\n" + unwrappedWithFinding + "\n```\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "fenced unwrapped + conflicting wrapped review_result (different lens)",
				raw:    "```json\n" + strings.ReplaceAll(unwrapped, "review-risk", "review-readability") + "\n```\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "fenced payload + conflicting schema-required wrapper",
				raw:    "```json\n{\"value\":42}\n```\n{\"result\":{\"value\":99}}",
				schema: `{"type":"object","required":["result"]}`,
			},
			{
				name:   "non-JSON error text",
				raw:    "Error: model failed to produce JSON output",
				schema: compactSchemaPath,
			},
			{
				name:   "plain non-JSON error prelude before valid review_result JSON",
				raw:    "Error: quota exceeded\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "fenced valid JSON + error text before valid review_result JSON",
				raw:    "```json\n" + unwrapped + "\n```\nError: quota exceeded\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "malformed JSON draft + final JSON missing schema required key",
				raw:    "{\"lens\":\"review-risk\",bad}\n" + compactV2,
				schema: otherSchemaPath,
			},
			{
				name:   "malformed JSON draft + final JSON not an object",
				raw:    "{\"lens\":\"review-risk\",bad}\n[1,2,3]",
				schema: compactSchemaPath,
			},
			{
				name:   "valid JSON followed by trailing prose",
				raw:    compactV2 + "\nExtra prose that invalidates strict JSON",
				schema: compactSchemaPath,
			},
			{
				name:   "two distinct valid status schema objects",
				raw:    "{\"status\":\"ok\"}\n{\"status\":\"fail\"}",
				schema: `{"type":"object","required":["status"]}`,
			},
			{
				name:   "prefix with non-empty lens and empty findings + wrapped object with finding",
				raw:    "```json\n{\"lens\":\"review-risk\",\"findings\":[]}\n```\n" + wrappedWithFinding,
				schema: compactSchemaPath,
			},
			{
				name:   "prefix unlabelled object with non-empty findings + wrapped review_result",
				raw:    "{\"findings\":[{\"id\":\"R1-999\"}]}\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "draft prefix + trailing review_result with two lens_results entries",
				raw:    "{}\n{\"review_result\":{\"lens_results\":[{\"lens\":\"review-risk\",\"findings\":[],\"evidence\":[]},{\"lens\":\"review-reliability\",\"findings\":[],\"evidence\":[]}]}}",
				schema: compactSchemaPath,
			},
			{
				name:   "draft prefix + trailing review_result with empty lens name",
				raw:    "{}\n{\"review_result\":{\"lens_results\":[{\"lens\":\"\",\"findings\":[],\"evidence\":[]}]}}",
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped prefix with non-empty lens + valid review-reliability result",
				raw:    `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":[]}]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped prefix with non-empty findings + valid review-reliability result",
				raw:    `{"review_result":{"lens_results":[{"lens":"","findings":[{"id":"R1-001"}]}]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped prefix with non-empty evidence + valid review-reliability result",
				raw:    `{"review_result":{"lens_results":[{"lens":"","findings":[],"evidence":["a.go:1"]}]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "bare prefix with non-empty evidence (compact-v2 schema) + valid review-reliability result",
				raw:    `{"findings":[],"evidence":["Inspected auth.go:10"]}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "bare prefix with non-empty evidence (empty schema) + valid review-reliability result",
				raw:    `{"findings":[],"evidence":["Inspected auth.go:10"]}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: "",
			},
			{
				name:   "bare prefix with non-slice string evidence (compact-v2 schema) + valid review-reliability result",
				raw:    `{"findings":[],"evidence":"Inspected auth.go:10"}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "bare prefix with non-slice string evidence (empty schema) + valid review-reliability result",
				raw:    `{"findings":[],"evidence":"Inspected auth.go:10"}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected runner.go:1"]}]}}`,
				schema: "",
			},
			{
				name:   "raw multi-line notes draft prefix + valid review_result rejected (strict allowlist)",
				raw:    "{\"notes\":\"draft\"}\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "raw multi-line empty findings draft prefix + valid status schema object rejected (reserved review key)",
				raw:    "{\"findings\":[]}\n{\"status\":\"ok\"}",
				schema: `{"type":"object","required":["status"]}`,
			},
			{
				name:   "unwrapped lens_results prefix + clean wrapped review_result",
				raw:    `{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001"}]}]}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "inspection prefix with empty findings/evidence + clean wrapped review_result",
				raw:    `{"inspection":{"paths":["auth.go"],"status":"completed"},"findings":[],"evidence":[]}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "malformed review_result string with empty schema + valid wrapped review_result",
				raw:    `{"review_result":"bad"}` + "\n" + compactV2,
				schema: "",
			},
			{
				name:   "multi-key schema partial conflict",
				raw:    `{"a":1}` + "\n" + `{"a":1,"b":2}`,
				schema: `{"type":"object","required":["a","b"]}`,
			},
			{
				name:   "multi-key schema nested map conflict",
				raw:    `{"sub":1}` + "\n" + `{"a":{"sub":1},"b":2}`,
				schema: `{"type":"object","required":["a","b"]}`,
			},
			{
				name:   "incomplete trailing review_result with empty evidence after empty object",
				raw:    `{}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":[]}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "incomplete trailing review_result with missing evidence after bare stub",
				raw:    `{"findings":[]}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[]}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "incomplete trailing review_result with extra wrapper key",
				raw:    `{}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["auth.go:1"]}]},"extra":true}`,
				schema: compactSchemaPath,
			},
			{
				name:   "incomplete trailing review_result with extra review_result key",
				raw:    `{}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["auth.go:1"]}],"extra":true}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "incomplete trailing review_result with extra lens_results item key",
				raw:    `{}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["auth.go:1"],"extra":true}]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "bare extra-key stub + valid wrapped review_result",
				raw:    `{"findings":[],"notes":"x"}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "trailing wrapped empty stub after valid review_result",
				raw:    compactV2 + "\n" + `{"review_result":{"lens_results":[]}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "trailing wrapped empty review_result object after valid review_result",
				raw:    compactV2 + "\n" + `{"review_result":{}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "trailing wrapped null review_result after valid review_result",
				raw:    compactV2 + "\n" + `{"review_result":null}`,
				schema: compactSchemaPath,
			},
			{
				name:   "trailing wrapped null lens_results after valid review_result",
				raw:    compactV2 + "\n" + `{"review_result":{"lens_results":null}}`,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped review_result array + valid wrapped review_result",
				raw:    `{"review_result":[]}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped review_result null with extra key + valid wrapped review_result",
				raw:    `{"review_result":null,"extra":true}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped review_result unknown null key + valid wrapped review_result",
				raw:    `{"review_result":{"extra":null}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results null with extra key + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":null,"extra":true}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results non-array string + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":"bad"}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results object + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":{}}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results null item + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[null]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results non-empty lens only + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[{"lens":"review-risk"}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results null lens non-empty findings + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[{"lens":null,"findings":[{"id":"R1-001"}]}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results null lens non-empty evidence + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[{"lens":null,"evidence":["a.go:1"]}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results non-array findings + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[{"lens":null,"findings":"bad"}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results non-array evidence + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[{"lens":null,"evidence":"bad"}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results inspection key + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[{"inspection":{}}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "wrapped lens_results unknown key + valid wrapped review_result",
				raw:    `{"review_result":{"lens_results":[{"notes":"draft"}]}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "bare non-empty lens only + valid wrapped review_result",
				raw:    `{"lens":"review-risk"}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "bare non-string lens + valid wrapped review_result",
				raw:    `{"lens":123}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
			{
				name:   "bare inspection key + valid wrapped review_result",
				raw:    `{"inspection":{}}` + "\n" + compactV2,
				schema: compactSchemaPath,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				want := strings.TrimSpace(tc.raw)
				got := normalizeJSONSchemaResponse(tc.raw, tc.schema)
				if got != want {
					t.Fatalf("expected fail-closed raw preservation:\ngot:\n%s\nwant:\n%s", got, want)
				}
			})
		}
	})
}

func TestRunTaskAndParallelJSONSchemaNormalization(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	repoDir := organicWorkspace(t, "")
	schemaFile := filepath.Join(t.TempDir(), "compact-v2.schema.json")
	if err := os.WriteFile(schemaFile, []byte(`{"type":"object","required":["review_result"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	riskWrapped := `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected auth.go:1"]}]}}`
	riskDual := "```json\n{\"lens\":\"review-risk\",\"findings\":[],\"evidence\":[\"Inspected auth.go:1\"]}\n```\n" + riskWrapped
	relWrapped := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected auth_test.go:1"]}]}}`
	relDual := relWrapped + "\n" + relWrapped
	relMalformedDual := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected auth_test.go:1"]}]}}]}}` + "\n" + relWrapped
	conflictDual := `{"review_result":{"lens_results":[{"lens":"review-readability","findings":[],"evidence":["a.go:1"]}]}}` + "\n" +
		`{"review_result":{"lens_results":[{"lens":"review-readability","findings":[],"evidence":["b.go:2"]}]}}`
	nonJSONText := "Error: upstream schema timeout"

	// Write stub agy reading MODE from prompt substring and returning agyOutputEnvelope JSON.
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-jsonschema-stub.sh")
	envJSON := func(resp string) string {
		b, err := json.Marshal(map[string]string{
			"status":   "SUCCESS",
			"response": resp,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	script := "#!/bin/sh\nPROMPT=\"\"\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-p\" ]; then PROMPT=\"$2\"; shift 2; continue; fi\n  shift\ndone\ncase \"$PROMPT\" in\n  *CASE_RISK*) printf '%s\\n' " + shellSingleQuoteRunnerTest(envJSON(riskDual)) + " ;;\n  *CASE_REL_MALFORMED*) printf '%s\\n' " + shellSingleQuoteRunnerTest(envJSON(relMalformedDual)) + " ;;\n  *CASE_REL*) printf '%s\\n' " + shellSingleQuoteRunnerTest(envJSON(relDual)) + " ;;\n  *CASE_CONFLICT*) printf '%s\\n' " + shellSingleQuoteRunnerTest(envJSON(conflictDual)) + " ;;\n  *CASE_ERR*) printf '%s\\n' " + shellSingleQuoteRunnerTest(envJSON(nonJSONText)) + " ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	results, err := RunParallel(context.Background(), []TaskSpec{
		{ID: "r1", Role: "review-risk", Cwd: repoDir, Prompt: "CASE_RISK", JSONSchema: schemaFile},
		{ID: "r3", Role: "review-reliability", Cwd: repoDir, Prompt: "CASE_REL", JSONSchema: schemaFile},
		{ID: "r2", Role: "review-readability", Cwd: repoDir, Prompt: "CASE_CONFLICT", JSONSchema: schemaFile},
		{ID: "r4", Role: "review-resilience", Cwd: repoDir, Prompt: "CASE_ERR", JSONSchema: schemaFile},
		{ID: "no-schema", Role: "review-risk", Cwd: repoDir, Prompt: "CASE_RISK"},
		{ID: "r3-malformed", Role: "review-reliability", Cwd: repoDir, Prompt: "CASE_REL_MALFORMED", JSONSchema: schemaFile},
	}, 4)
	if err != nil {
		t.Fatalf("RunParallel failed: %v", err)
	}
	if results[0].Output != riskWrapped {
		t.Errorf("risk dual fenced+wrapped output not normalized:\ngot:  %s\nwant: %s", results[0].Output, riskWrapped)
	}
	if results[1].Output != relWrapped {
		t.Errorf("reliability duplicated output not normalized:\ngot:  %s\nwant: %s", results[1].Output, relWrapped)
	}
	if results[2].Output != conflictDual {
		t.Errorf("conflicting output must be preserved unmodified:\ngot:  %s\nwant: %s", results[2].Output, conflictDual)
	}
	if results[3].Output != nonJSONText {
		t.Errorf("non-JSON output must be preserved unmodified:\ngot:  %s\nwant: %s", results[3].Output, nonJSONText)
	}
	if results[4].Output != riskDual {
		t.Errorf("task without JSONSchema must leave response untouched:\ngot:  %s\nwant: %s", results[4].Output, riskDual)
	}
	if results[5].Output != relWrapped {
		t.Errorf("malformed draft + valid review_result output not rescued:\ngot:  %s\nwant: %s", results[5].Output, relWrapped)
	}
}

func shellSingleQuoteRunnerTest(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func TestVerifierScratchContextPromptInjection(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	// Guard: prependVerifierScratchContext is a no-op when scratchDir or origRepoRoot is empty.
	origPrompt := "Risk: item 2 (verify)\nprobe exact behavior"
	if got := prependVerifierScratchContext(origPrompt, "", "/repo"); got != origPrompt {
		t.Fatalf("empty scratchDir must return prompt unchanged, got %q", got)
	}
	if got := prependVerifierScratchContext(origPrompt, "/tmp/scratch", ""); got != origPrompt {
		t.Fatalf("empty origRepoRoot must return prompt unchanged, got %q", got)
	}

	repoDir := committedWorkspace(t)
	preBuilt := committedWorkspace(t)
	nonGit := t.TempDir()

	stubDir := t.TempDir()
	promptOutFile := filepath.Join(stubDir, "captured-prompt.txt")
	stub := filepath.Join(stubDir, "agy-prompt-capture.sh")
	script := `#!/bin/sh
PROMPT=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-p" ]; then
    PROMPT="$2"
    shift 2
    continue
  fi
  shift
done
printf '%s' "$PROMPT" > "` + promptOutFile + `"
printf '{"status":"SUCCESS","response":"ok"}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	// 1. Verifier with runner-provisioned --scratch receives concise scratch context notice.
	res, err := RunTask(context.Background(), TaskSpec{
		ID:             "v-ctx-scratch",
		Role:           "gentle-ai-verify",
		Cwd:            repoDir,
		IsolateScratch: true,
		Prompt:         origPrompt,
	})
	if err != nil {
		t.Fatalf("RunTask verifier --scratch failed: %v res=%+v", err, res)
	}
	if res.ScratchDir == "" {
		t.Fatalf("expected non-empty ScratchDir")
	}
	capturedBytes, err := os.ReadFile(promptOutFile)
	if err != nil {
		t.Fatal(err)
	}
	captured := string(capturedBytes)
	for _, want := range []string{
		"GENTLE_ODD_REPO_ROOT",
		"git -C " + shellSingleQuoteRunnerTest(eval(repoDir)) + " diff|show|log|status",
		"go -C <subdir> test",
		shellSingleQuoteRunnerTest(eval(res.ScratchDir)),
		"(auto-cleaned on exit)",
		origPrompt,
	} {
		if !strings.Contains(captured, want) {
			t.Errorf("verifier scratch prompt missing %q:\n%s", want, captured)
		}
	}
	if strings.Contains(captured, "so the parent removes it") {
		t.Errorf("auto-cleaned verifier scratch prompt must NOT ask parent to remove scratch:\n%s", captured)
	}

	// 1b. Verifier with --keep-scratch instructs reporting (parent to remove).
	resKeep, err := RunTask(context.Background(), TaskSpec{
		ID:             "v-ctx-scratch-keep",
		Role:           "gentle-ai-verify",
		Cwd:            repoDir,
		IsolateScratch: true,
		KeepScratch:    true,
		Prompt:         origPrompt,
	})
	if err != nil {
		t.Fatalf("RunTask verifier --scratch --keep-scratch failed: %v res=%+v", err, resKeep)
	}
	t.Cleanup(func() { _ = os.RemoveAll(resKeep.ScratchDir) })
	capturedKeepBytes, err := os.ReadFile(promptOutFile)
	if err != nil {
		t.Fatal(err)
	}
	capturedKeep := string(capturedKeepBytes)
	for _, want := range []string{"--keep-scratch", "(parent to remove)"} {
		if !strings.Contains(capturedKeep, want) {
			t.Errorf("keep-scratch verifier prompt missing %q:\n%s", want, capturedKeep)
		}
	}
	if strings.Contains(captured, `git -C "$GENTLE_ODD_REPO_ROOT"`) || strings.Contains(captured, `git -C $GENTLE_ODD_REPO_ROOT`) {
		t.Errorf("verifier scratch prompt must NOT instruct variable expansion in git -C:\n%s", captured)
	}
	if reason, blocked := guard.CheckChildShellMutationForRole(
		"git -C "+shellSingleQuoteRunnerTest(eval(repoDir))+" diff",
		eval(repoDir),
		true,
		nil,
		"gentle-ai-verify",
		eval(res.ScratchDir),
	); blocked {
		t.Errorf("documented git -C command was blocked by child guard: %s", reason)
	}

	// Safely quotes paths containing spaces and single quotes, and stays accepted by child guard.
	spacedScratch := "/tmp/scratch dir/Bob's copy"
	spacedRepo := "/Users/alice/My Projects/Bob's repo"
	quotedSpaced := prependVerifierScratchContext(origPrompt, spacedScratch, spacedRepo)
	wantSpacedScratch := shellSingleQuoteRunnerTest(spacedScratch)
	wantSpacedRepo := shellSingleQuoteRunnerTest(spacedRepo)
	for _, want := range []string{
		wantSpacedScratch,
		"git -C " + wantSpacedRepo + " diff|show|log|status",
		origPrompt,
	} {
		if !strings.Contains(quotedSpaced, want) {
			t.Errorf("quoted scratch context missing %q:\n%s", want, quotedSpaced)
		}
	}
	if strings.Contains(quotedSpaced, `git -C "$GENTLE_ODD_REPO_ROOT"`) {
		t.Errorf("quoted scratch context must NOT instruct variable expansion in git -C:\n%s", quotedSpaced)
	}

	// End-to-end RunTask on a repo path containing spaces and a single quote.
	specialParent := t.TempDir()
	specialRepo := filepath.Join(specialParent, "Bob's repo")
	if err := os.MkdirAll(specialRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Tester"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = specialRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(specialRepo, "tracked.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "tracked.txt"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = specialRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	resSpecial, err := RunTask(context.Background(), TaskSpec{
		ID:             "v-ctx-special",
		Role:           "gentle-ai-verify",
		Cwd:            specialRepo,
		IsolateScratch: true,
		Prompt:         origPrompt,
	})
	if err != nil {
		t.Fatalf("RunTask verifier special path failed: %v res=%+v", err, resSpecial)
	}
	specialCapturedBytes, err := os.ReadFile(promptOutFile)
	if err != nil {
		t.Fatal(err)
	}
	specialCaptured := string(specialCapturedBytes)
	wantSpecialGitCmd := "git -C " + shellSingleQuoteRunnerTest(eval(specialRepo)) + " diff|show|log|status"
	if !strings.Contains(specialCaptured, wantSpecialGitCmd) {
		t.Errorf("special-path verifier scratch prompt missing %q:\n%s", wantSpecialGitCmd, specialCaptured)
	}
	if reason, blocked := guard.CheckChildShellMutationForRole(
		"git -C "+shellSingleQuoteRunnerTest(eval(specialRepo))+" diff",
		eval(specialRepo),
		true,
		nil,
		"gentle-ai-verify",
		eval(resSpecial.ScratchDir),
	); blocked {
		t.Errorf("special-path documented git -C command was blocked by child guard: %s", reason)
	}

	// 2. Verifier in pre-built disjoint scratch (runner did NOT provision scratchDir) must NOT get scratch context notice.
	resPre, err := RunTask(context.Background(), TaskSpec{
		ID:           "v-ctx-prebuilt",
		Role:         "gentle-ai-verify",
		Cwd:          preBuilt,
		TelemetryCwd: repoDir,
		Prompt:       origPrompt,
	})
	if err != nil {
		t.Fatalf("RunTask verifier preBuilt failed: %v", err)
	}
	if resPre.ScratchDir != "" {
		t.Fatalf("expected empty ScratchDir for preBuilt, got %q", resPre.ScratchDir)
	}
	preBytes, err := os.ReadFile(promptOutFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(preBytes) != origPrompt {
		t.Fatalf("preBuilt verifier prompt must be unmodified, got:\n%s", string(preBytes))
	}

	// 3. Verifier in non-git dir (scratch inactive) must NOT get scratch context notice.
	if _, err := RunTask(context.Background(), TaskSpec{
		ID:     "v-ctx-nongit",
		Role:   "gentle-ai-verify",
		Cwd:    nonGit,
		Prompt: origPrompt,
	}); err != nil {
		t.Fatalf("RunTask verifier nonGit failed: %v", err)
	}
	nonGitBytes, err := os.ReadFile(promptOutFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(nonGitBytes) != origPrompt {
		t.Fatalf("non-git verifier prompt must be unmodified, got:\n%s", string(nonGitBytes))
	}

	// 4. Non-verifier worker role must NOT get scratch context notice.
	workerPrompt := "Spec: odd/tasks/feature.md, T1\nimplement"
	if _, err := RunTask(context.Background(), TaskSpec{
		ID:       "w-ctx",
		Role:     "gentle-ai-worker",
		Cwd:      repoDir,
		Surfaces: []string{"tracked.txt"},
		Prompt:   workerPrompt,
	}); err != nil {
		t.Fatalf("RunTask worker failed: %v", err)
	}
	workerBytes, err := os.ReadFile(promptOutFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(workerBytes) != workerPrompt {
		t.Fatalf("worker prompt must be unmodified, got:\n%s", string(workerBytes))
	}
}

func TestVerifierScratchVendorLinking(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearRunnerChildAndOutputEnv(t)

	eval := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}

	repoDir := committedWorkspace(t)
	trackedFiles := map[string]string{
		"go.mod":                          "module root\ngo 1.24\n",
		"backend/go.mod":                  "module backend\ngo 1.24\n",
		"services/api/go.mod":             "module api\ngo 1.24\n",
		"apps/core/svc/go.mod":            "module svc\ngo 1.24\n",
		"a/b/c/d/go.mod":                  "module deep\ngo 1.24\n",
		"tracked_v/vendor/keep":           "head-vendor-keep\n",
		"tracked_v/vendor/nested/go.mod":  "module insidevendor\ngo 1.24\n",
		"tracked_nm/node_modules/pkg/k":   "head-nm-keep\n",
		"dist/keep.txt":                   "dist-tracked\n",
		"escaped_parent/keep.txt":         "parent-tracked\n",
		"file_v/keep.txt":                 "file-tracked\n",
	}
	for rel, content := range trackedFiles {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-m", "add go modules and tracked vendor"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	// Untracked vendor/ at depths 0, 1, 2, 3, 4, plus inside dist/, tracked_nm/node_modules/, and tracked_v/vendor/nested/.
	untrackedVendors := map[string]string{
		"vendor/root-mod/mod.go":                         "root-vendor",
		"backend/vendor/be-mod/mod.go":                   "be-vendor",
		"services/api/vendor/api-mod/mod.go":             "api-vendor",
		"apps/core/svc/vendor/svc-mod/mod.go":            "svc-vendor",
		"a/b/c/d/vendor/deep-mod/mod.go":                 "deep-vendor",
		"dist/vendor/dist-mod/mod.go":                    "dist-vendor",
		"tracked_nm/node_modules/pkg/vendor/nm-mod/m.go": "nm-vendor",
		"tracked_v/vendor/nested/vendor/x.go":            "nested-vendor",
		"tracked_v/vendor/nested/node_modules/x.js":      "nested-nm",
	}
	for rel, content := range untrackedVendors {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Extra untracked file inside tracked_v/vendor must NOT appear in scratch (HEAD preserved).
	if err := os.WriteFile(filepath.Join(repoDir, "tracked_v", "vendor", "extra.txt"), []byte("untracked"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Regular file named vendor in file_v/ must be skipped.
	if err := os.WriteFile(filepath.Join(repoDir, "file_v", "vendor"), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink escape via escaped_parent -> outsideDir.
	outsideDir := eval(t.TempDir())
	if err := os.MkdirAll(filepath.Join(outsideDir, "vendor", "evil-mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "vendor", "evil-mod", "mod.go"), []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(repoDir, "escaped_parent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "escaped_parent")); err != nil {
		t.Fatal(err)
	}

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-verify-vendor.sh")
	script := `#!/bin/sh
ROOT_V=$(cat vendor/root-mod/mod.go 2>/dev/null || echo missing)
BE_V=$(cat backend/vendor/be-mod/mod.go 2>/dev/null || echo missing)
API_V=$(cat services/api/vendor/api-mod/mod.go 2>/dev/null || echo missing)
SVC_V=$(cat apps/core/svc/vendor/svc-mod/mod.go 2>/dev/null || echo missing)
DEEP_V="absent"
if [ -e a/b/c/d/vendor ]; then DEEP_V="present"; fi
DIST_V="absent"
if [ -e dist/vendor ]; then DIST_V="present"; fi
NM_V="absent"
if [ -e tracked_nm/node_modules/pkg/vendor ]; then NM_V="present"; fi
NESTED_V="absent"
if [ -e tracked_v/vendor/nested/vendor ]; then NESTED_V="present"; fi
NESTED_NM="absent"
if [ -e tracked_v/vendor/nested/node_modules ]; then NESTED_NM="present"; fi
ESC_V="absent"
if [ -e escaped_parent/vendor ]; then ESC_V="present"; fi
FILE_V="absent"
if [ -e file_v/vendor ]; then FILE_V="present"; fi
TKEEP=$(cat tracked_v/vendor/keep 2>/dev/null || echo missing)
TEXTRA="absent"
if [ -e tracked_v/vendor/extra.txt ]; then TEXTRA="present"; fi
TLINK="no"
if [ -L tracked_v/vendor ]; then TLINK="yes"; fi
printf '{"status":"SUCCESS","response":"root=%s|be=%s|api=%s|svc=%s|deep=%s|dist=%s|nm=%s|nested=%s|nestednm=%s|esc=%s|filev=%s|tkeep=%s|textra=%s|tlink=%s"}\n' \
  "$ROOT_V" "$BE_V" "$API_V" "$SVC_V" "$DEEP_V" "$DIST_V" "$NM_V" "$NESTED_V" "$NESTED_NM" "$ESC_V" "$FILE_V" "$TKEEP" "$TEXTRA" "$TLINK"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "v-vendor",
		Role:   "gentle-ai-verify",
		Cwd:    repoDir,
		Prompt: "Risk: item 2 (verify)\nprobe vendor",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}
	for _, want := range []string{
		"root=root-vendor",
		"be=be-vendor",
		"api=api-vendor",
		"svc=svc-vendor",
		"deep=absent",
		"dist=absent",
		"nm=absent",
		"nested=absent",
		"nestednm=absent",
		"esc=absent",
		"filev=absent",
		"tkeep=head-vendor-keep",
		"textra=absent",
		"tlink=no",
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("output missing %q:\n%s", want, res.Output)
		}
	}

	// Verify scratch cleanup did NOT delete or mutate origRepoRoot's vendor files.
	for rel, wantContent := range untrackedVendors {
		got, rerr := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if rerr != nil || string(got) != wantContent {
			t.Fatalf("origRepoRoot %s was mutated or deleted after scratch cleanup: err=%v got=%q want=%q", rel, rerr, got, wantContent)
		}
	}

	// Direct symlink backend/vendor -> outsideDir/vendor in origRepoRoot must be rejected fail-closed.
	symRepo := committedWorkspace(t)
	if err := os.MkdirAll(filepath.Join(symRepo, "backend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symRepo, "backend", "go.mod"), []byte("module be\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "backend/go.mod"},
		{"commit", "-m", "add backend"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = symRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.Symlink(filepath.Join(outsideDir, "vendor"), filepath.Join(symRepo, "backend", "vendor")); err != nil {
		t.Fatal(err)
	}
	scratchDir, _, cleanup, err := prepareVerifierScratch(context.Background(), symRepo, TaskSpec{
		Role:   "gentle-ai-verify",
		Cwd:    symRepo,
		Prompt: "Risk: item 2\nprobe",
	})
	if err != nil {
		t.Fatalf("prepareVerifierScratch failed: %v", err)
	}
	defer cleanup()
	if _, lerr := os.Lstat(filepath.Join(scratchDir, "backend", "vendor")); !os.IsNotExist(lerr) {
		t.Fatalf("untrusted symlink backend/vendor in origRepoRoot must NOT be linked, lstat err=%v", lerr)
	}

	// Tracked symlink alias_v -> vendor/pkg must taint root vendor/ (fail closed) while leaving sub/vendor/ linked.
	aliasRepo := committedWorkspace(t)
	if err := os.MkdirAll(filepath.Join(aliasRepo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aliasRepo, "sub", "go.mod"), []byte("module sub\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("vendor/pkg", filepath.Join(aliasRepo, "alias_v")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "."},
		{"commit", "-m", "commit symlink aliasing vendor"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = aliasRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(aliasRepo, "vendor", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aliasRepo, "vendor", "pkg", "mod.go"), []byte("root-pkg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(aliasRepo, "sub", "vendor", "subpkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aliasRepo, "sub", "vendor", "subpkg", "mod.go"), []byte("sub-pkg"), 0o644); err != nil {
		t.Fatal(err)
	}

	aliasScratch, _, aliasCleanup, err := prepareVerifierScratch(context.Background(), aliasRepo, TaskSpec{
		Role:   "gentle-ai-verify",
		Cwd:    aliasRepo,
		Prompt: "Risk: item 2\nprobe",
	})
	if err != nil {
		t.Fatalf("prepareVerifierScratch aliasRepo failed: %v", err)
	}
	defer aliasCleanup()
	if _, lerr := os.Lstat(filepath.Join(aliasScratch, "vendor")); !os.IsNotExist(lerr) {
		t.Fatalf("tainted root vendor/ must NOT be linked when tracked symlink aliases vendor/pkg, lstat err=%v", lerr)
	}
	if got, rerr := os.ReadFile(filepath.Join(aliasScratch, "sub", "vendor", "subpkg", "mod.go")); rerr != nil || string(got) != "sub-pkg" {
		t.Fatalf("untainted sub/vendor must be linked, err=%v got=%q", rerr, got)
	}
}

func TestMissingSurfaceHint(t *testing.T) {
	writeStubAgy(t)
	dir := organicWorkspace(t, "")

	for _, role := range []string{"gentle-ai-worker", "jd-fix-agent"} {
		t.Run("RunTask/"+role+"/nil", func(t *testing.T) {
			res, err := RunTask(context.Background(), TaskSpec{
				ID:     "no-surf",
				Role:   role,
				Cwd:    dir,
				Prompt: "Spec: odd/tasks/feature.md, T1\nwork",
			})
			if err == nil {
				t.Fatalf("expected missing surface error for %s", role)
			}
			for _, want := range []string{"allowed edit surfaces must not be empty", "--surface"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing %q", err.Error(), want)
				}
				if !strings.Contains(res.Error, want) {
					t.Errorf("res.Error %q missing %q", res.Error, want)
				}
			}
		})

		t.Run("RunTask/"+role+"/blank", func(t *testing.T) {
			_, err := RunTask(context.Background(), TaskSpec{
				ID:       "blank-surf",
				Role:     role,
				Cwd:      dir,
				Surfaces: []string{"   "},
				Prompt:   "Spec: odd/tasks/feature.md, T1\nwork",
			})
			if err == nil {
				t.Fatalf("expected blank surface error for %s", role)
			}
			for _, want := range []string{"allowed edit surfaces must contain at least one valid entry", "--surface"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing %q", err.Error(), want)
				}
			}
		})

		t.Run("ValidateParallelSpecs/"+role, func(t *testing.T) {
			err := ValidateParallelSpecs([]TaskSpec{
				{ID: "p1", Role: role, Cwd: dir, Prompt: "Spec: odd/tasks/feature.md, T1\nwork"},
			})
			if err == nil {
				t.Fatalf("expected ValidateParallelSpecs missing surface error for %s", role)
			}
			for _, want := range []string{"allowed edit surfaces must not be empty", "--surface", `"surfaces"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("ValidateParallelSpecs error %q missing %q", err.Error(), want)
				}
			}
		})
	}

	t.Run("RunCLI/gentle-ai-worker", func(t *testing.T) {
		_, err := captureStdoutRunner(t, func() error {
			return RunCLI([]string{
				"run",
				"--role", "gentle-ai-worker",
				"--cwd", dir,
				"--prompt", "Spec: odd/tasks/feature.md, T1\nwork",
				"--json",
			})
		})
		if err == nil {
			t.Fatalf("expected RunCLI missing surface error for gentle-ai-worker")
		}
		for _, want := range []string{"allowed edit surfaces must not be empty", "--surface"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("RunCLI error %q missing %q", err.Error(), want)
			}
		}
	})

	t.Run("non-writer role succeeds without surface", func(t *testing.T) {
		if _, err := RunTask(context.Background(), TaskSpec{
			ID:     "exp-no-surf",
			Role:   "gentle-ai-explore",
			Cwd:    dir,
			Prompt: "map files",
		}); err != nil {
			t.Fatalf("gentle-ai-explore without surfaces must succeed, got %v", err)
		}
		if _, err := captureStdoutRunner(t, func() error {
			return RunCLI([]string{
				"run",
				"--role", "gentle-ai-explore",
				"--cwd", dir,
				"--prompt", "map files",
				"--json",
			})
		}); err != nil {
			t.Fatalf("RunCLI gentle-ai-explore without --surface must succeed, got %v", err)
		}
	})
}

func TestVerifierScratchCleanupOnCancelAndTimeout(t *testing.T) {
	repoDir := committedWorkspace(t)
	clearRunnerChildAndOutputEnv(t)

	stubDir := t.TempDir()
	envFile := filepath.Join(stubDir, "cache-env.txt")
	startedFile := filepath.Join(stubDir, "started")
	stub := filepath.Join(stubDir, "agy-sleep-cancel.sh")
	script := `#!/bin/sh
printf '%s\n' "$XDG_CACHE_HOME" > "` + envFile + `"
touch "` + startedFile + `"
exec sleep 10
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedFile); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	res, err := RunTask(ctx, TaskSpec{
		ID:     "v-cancel-clean",
		Role:   "gentle-ai-verify",
		Cwd:    repoDir,
		Prompt: "Risk: item 2 (verify)\nprobe cancel",
	})
	if err == nil {
		t.Fatalf("expected cancellation error, got res=%+v", res)
	}
	if res.ScratchDir == "" {
		t.Fatalf("expected ScratchDir to be set")
	}
	if _, statErr := os.Stat(res.ScratchDir); !os.IsNotExist(statErr) {
		t.Fatalf("ScratchDir %q must be removed on cancel, stat err=%v", res.ScratchDir, statErr)
	}
	cacheBytes, rErr := os.ReadFile(envFile)
	if rErr != nil {
		t.Fatalf("read cache env file: %v", rErr)
	}
	if cacheDir := strings.TrimSpace(string(cacheBytes)); cacheDir != "" {
		if _, statErr := os.Stat(cacheDir); !os.IsNotExist(statErr) {
			t.Fatalf("cacheDir %q must be removed on cancel, stat err=%v", cacheDir, statErr)
		}
	}

	// KeepScratch=true preserves ScratchDir on timeout while still removing cacheDir.
	_ = os.Remove(startedFile)
	_ = os.Remove(envFile)
	resKeep, err := RunTask(context.Background(), TaskSpec{
		ID:          "v-timeout-keep",
		Role:        "gentle-ai-verify",
		Cwd:         repoDir,
		KeepScratch: true,
		Timeout:     300 * time.Millisecond,
		Prompt:      "Risk: item 2 (verify)\nprobe timeout keep",
	})
	if err == nil {
		t.Fatalf("expected timeout error, got res=%+v", resKeep)
	}
	t.Cleanup(func() { _ = os.RemoveAll(resKeep.ScratchDir) })
	if resKeep.ScratchDir == "" {
		t.Fatalf("expected ScratchDir to be set")
	}
	if _, statErr := os.Stat(resKeep.ScratchDir); statErr != nil {
		t.Fatalf("KeepScratch ScratchDir %q must survive timeout, stat err=%v", resKeep.ScratchDir, statErr)
	}
	cacheBytes, rErr = os.ReadFile(envFile)
	if rErr == nil {
		if cacheDir := strings.TrimSpace(string(cacheBytes)); cacheDir != "" {
			if _, statErr := os.Stat(cacheDir); !os.IsNotExist(statErr) {
				t.Fatalf("cacheDir %q must be removed on timeout even with KeepScratch, stat err=%v", cacheDir, statErr)
			}
		}
	}
}

func TestRunTaskQuotaCooldownSkipClearAndNoRecordRules(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv(EnvFailoverCooldownSec, "120")

	stubDir := t.TempDir()
	callsFile := filepath.Join(stubDir, "calls.txt")
	modeFile := filepath.Join(stubDir, "mode.txt")
	stub := filepath.Join(stubDir, "agy-cooldown.sh")
	script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
MODE=$(cat "` + modeFile + `" 2>/dev/null || echo quota)
printf '%s\n' "$MODEL" >> "` + callsFile + `"
if [ "$MODE" = "quota" ] && [ "$MODEL" = "gemini-4-carbon-low" ]; then
  echo "429 resource_exhausted quota exceeded" >&2
  exit 1
fi
if [ "$MODE" = "all-quota" ]; then
  echo "429 quota exceeded" >&2
  exit 1
fi
if [ "$MODE" = "auth" ] && [ "$MODEL" = "gemini-4-carbon-low" ]; then
  echo "401 unauthorized permission denied" >&2
  exit 1
fi
if [ "$MODE" = "fallbacks-down" ] && [ "$MODEL" != "gemini-4-carbon-low" ]; then
  echo "429 quota exceeded" >&2
  exit 1
fi
printf '{"status":"SUCCESS","response":"ok:%s"}\n' "$MODEL"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	readCalls := func() []string {
		b, err := os.ReadFile(callsFile)
		if err != nil {
			return nil
		}
		return strings.Fields(string(b))
	}
	resetCalls := func(mode string) {
		_ = os.Remove(callsFile)
		if err := os.WriteFile(modeFile, []byte(mode), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. All candidates fail with quota -> MUST NOT record cooldown.
	resetCalls("all-quota")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err == nil {
		t.Fatalf("expected all-quota failure")
	}
	if store := loadCooldownStore(); len(store.Models) != 0 {
		t.Fatalf("all-failed run must not record cooldowns, got %+v", store.Models)
	}

	// 2. Non-quota auth failure -> MUST NOT record cooldown or retry.
	resetCalls("auth")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err == nil {
		t.Fatalf("expected auth failure")
	}
	if store := loadCooldownStore(); len(store.Models) != 0 {
		t.Fatalf("auth failure must not record cooldowns, got %+v", store.Models)
	}

	// 3. Quota failure on primary + fallback success records cooldown for primary.
	resetCalls("quota")
	res1, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"})
	if err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	if !res1.FallbackUsed || res1.Model != "gemini-4-hydrogen-low" {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if calls := readCalls(); !slices.Equal(calls, []string{"gemini-4-carbon-low", "gemini-4-hydrogen-low"}) {
		t.Fatalf("res1 calls = %v", calls)
	}

	// 4. Subsequent run skips cooled-down primary straight to fallback at idx==0, FallbackUsed STILL true.
	resetCalls("ok")
	res2, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"})
	if err != nil {
		t.Fatalf("expected cached fallback success, got %v", err)
	}
	if !res2.FallbackUsed || res2.Model != "gemini-4-hydrogen-low" {
		t.Fatalf("expected FallbackUsed=true on skipped primary, got %+v", res2)
	}
	if calls := readCalls(); !slices.Equal(calls, []string{"gemini-4-hydrogen-low"}) {
		t.Fatalf("res2 should skip cooled-down primary, got calls=%v", calls)
	}

	// 5. When healthy fallbacks fail, last-resort primary runs, succeeds, and clears its cooldown.
	resetCalls("fallbacks-down")
	res3, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"})
	if err != nil {
		t.Fatalf("expected last-resort primary success, got %v", err)
	}
	if res3.FallbackUsed || res3.Model != "gemini-4-carbon-low" {
		t.Fatalf("unexpected res3: %+v", res3)
	}
	if _, stillCooled := loadCooldownStore().Models["gemini-4-carbon-low"]; stillCooled {
		t.Fatalf("expected primary cooldown cleared after last-resort success")
	}
}

func TestChildConversationCleanupAndOptOuts(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv(EnvKeepChildSessions, "")

	stubDir := t.TempDir()
	t.Setenv("GENTLE_ODD_BRAIN_DIR", filepath.Join(stubDir, "brain"))
	t.Setenv(EnvConversationsDir, filepath.Join(stubDir, "conversations"))
	cleanedFile := filepath.Join(stubDir, "cleaned.txt")
	modeFile := filepath.Join(stubDir, "mode.txt")
	stub := filepath.Join(stubDir, "agy-conv-clean.sh")
	script := `#!/bin/sh
if [ "$1" = "conversations" ] && [ "$2" = "clean" ] && [ "$3" = "-y" ]; then
  printf '%s\n' "$4" >> "` + cleanedFile + `"
  if [ "$(cat "` + modeFile + `" 2>/dev/null)" = "clean-fail" ]; then
    exit 9
  fi
  exit 0
fi
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
MODE=$(cat "` + modeFile + `" 2>/dev/null || echo conv)
case "$MODE" in
  conv|clean-fail)
    printf '{"conversation_id":"conv-valid-12345","status":"SUCCESS","response":"ok"}\n'
    ;;
  sess)
    printf '{"session_id":"sess-valid-67890","status":"SUCCESS","response":"ok"}\n'
    ;;
  invalid)
    printf '{"conversation_id":"../bad id","status":"SUCCESS","response":"ok"}\n'
    ;;
  flag)
    printf '{"conversation_id":"--all-sessions","status":"SUCCESS","response":"ok"}\n'
    ;;
  short)
    printf '{"conversation_id":"abc123","status":"SUCCESS","response":"ok"}\n'
    ;;
  fallback)
    if [ "$MODEL" = "gemini-4-carbon-low" ]; then
      printf '{"conversation_id":"conv-fail-11111","status":"ERROR","response":""}\n'
      echo "429 quota exceeded" >&2
      exit 1
    fi
    printf '{"conversation_id":"conv-good-22222","status":"SUCCESS","response":"ok"}\n'
    ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	readCleaned := func() []string {
		b, err := os.ReadFile(cleanedFile)
		if err != nil {
			return nil
		}
		return strings.Fields(string(b))
	}
	setMode := func(mode string) {
		_ = os.Remove(cleanedFile)
		if err := os.WriteFile(modeFile, []byte(mode), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// JSON aliases for keep_session / keepSession.
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{"role":"gentle-ai-explore","keep_session":true}`, true},
		{`{"role":"gentle-ai-explore","keepSession":true}`, true},
		{`{"role":"gentle-ai-explore"}`, false},
	} {
		var sp TaskSpec
		if err := json.Unmarshal([]byte(tc.raw), &sp); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.raw, err)
		}
		if sp.KeepSession != tc.want {
			t.Fatalf("unmarshal %s KeepSession=%v, want %v", tc.raw, sp.KeepSession, tc.want)
		}
	}

	// 1. Valid conversation_id cleaned on success.
	setMode("conv")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask conv failed: %v", err)
	}
	if got := readCleaned(); !slices.Equal(got, []string{"conv-valid-12345"}) {
		t.Fatalf("cleaned = %v, want [conv-valid-12345]", got)
	}

	// 2. Fallback to session_id when conversation_id absent.
	setMode("sess")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask sess failed: %v", err)
	}
	if got := readCleaned(); !slices.Equal(got, []string{"sess-valid-67890"}) {
		t.Fatalf("cleaned = %v, want [sess-valid-67890]", got)
	}

	// 3. Cleanup failure never fails the agent run.
	setMode("clean-fail")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("cleanup failure must not fail RunTask, got %v", err)
	}
	if got := readCleaned(); !slices.Equal(got, []string{"conv-valid-12345"}) {
		t.Fatalf("cleaned = %v, want [conv-valid-12345]", got)
	}

	// 4. Both failed attempt and successful fallback attempt are cleaned.
	setMode("fallback")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask fallback failed: %v", err)
	}
	if got := readCleaned(); !slices.Equal(got, []string{"conv-fail-11111", "conv-good-22222"}) {
		t.Fatalf("cleaned = %v, want [conv-fail-11111 conv-good-22222]", got)
	}

	// 5. Invalid IDs are rejected fail-closed.
	for _, badMode := range []string{"invalid", "flag", "short"} {
		setMode(badMode)
		if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
			t.Fatalf("RunTask %s failed: %v", badMode, err)
		}
		if got := readCleaned(); len(got) != 0 {
			t.Fatalf("mode %s must not clean invalid ID, got %v", badMode, got)
		}
	}

	// 6. Opt-out via --keep-session CLI flag (run and run-parallel).
	setMode("conv")
	if _, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run", "--role", "gentle-ai-explore", "--cwd", dir, "--prompt", "scan", "--keep-session", "--json"})
	}); err != nil {
		t.Fatalf("agent run --keep-session failed: %v", err)
	}
	if got := readCleaned(); len(got) != 0 {
		t.Fatalf("--keep-session must skip cleanup, got %v", got)
	}

	specPath := filepath.Join(stubDir, "keep-par.json")
	if err := os.WriteFile(specPath, []byte(`[{"id":"e1","role":"gentle-ai-explore","cwd":"`+dir+`","prompt":"scan"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := captureStdoutRunner(t, func() error {
		return RunCLI([]string{"run-parallel", "--spec", specPath, "--keep-session", "--json"})
	}); err != nil {
		t.Fatalf("agent run-parallel --keep-session failed: %v", err)
	}
	if got := readCleaned(); len(got) != 0 {
		t.Fatalf("run-parallel --keep-session must skip cleanup, got %v", got)
	}

	// 7. Opt-out via GENTLE_ODD_KEEP_CHILD_SESSIONS=1.
	t.Setenv(EnvKeepChildSessions, "1")
	setMode("conv")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask env opt-out failed: %v", err)
	}
	if got := readCleaned(); len(got) != 0 {
		t.Fatalf("GENTLE_ODD_KEEP_CHILD_SESSIONS=1 must skip cleanup, got %v", got)
	}

	// 8. Parent and root conversation IDs must NEVER be deleted even if emitted by child stdout.
	t.Setenv(EnvKeepChildSessions, "")
	t.Setenv(telemetry.EnvAntigravityConversationID, "conv-valid-12345")
	setMode("conv")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask parent protection failed: %v", err)
	}
	if got := readCleaned(); len(got) != 0 {
		t.Fatalf("parent conversation ID must never be deleted, got %v", got)
	}

	t.Setenv(telemetry.EnvAntigravityConversationID, "")
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "sess-valid-67890")
	setMode("sess")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask root protection failed: %v", err)
	}
	if got := readCleaned(); len(got) != 0 {
		t.Fatalf("root conversation ID must never be deleted, got %v", got)
	}
}

func TestChildConversationBrainCleanupFailClosed(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv(EnvKeepChildSessions, "")

	stubDir := t.TempDir()
	rootDir := filepath.Join(stubDir, "antigravity-cli")
	brainDir := filepath.Join(rootDir, "brain")
	convDir := filepath.Join(rootDir, "conversations")
	if err := os.MkdirAll(brainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brainDir)
	t.Setenv(EnvConversationsDir, "")

	modeFile := filepath.Join(stubDir, "mode.txt")
	convDirFile := filepath.Join(stubDir, "convdir.txt")
	if err := os.WriteFile(convDirFile, []byte(convDir), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(stubDir, "agy-brain-clean.sh")
	script := `#!/bin/sh
MODE=$(cat "` + modeFile + `" 2>/dev/null || echo delete-db)
CONVDIR=$(cat "` + convDirFile + `" 2>/dev/null)
if [ "$1" = "conversations" ] && [ "$2" = "clean" ] && [ "$3" = "-y" ]; then
  ID="$4"
  case "$MODE" in
    delete-db)
      rm -f "$CONVDIR/$ID.db" "$CONVDIR/$ID.pb"
      exit 0
      ;;
    keep-db|keep-pb|non-notexist|symlink|regfile)
      exit 0
      ;;
    clean-fail)
      rm -f "$CONVDIR/$ID.db" "$CONVDIR/$ID.pb"
      exit 9
      ;;
    *)
      exit 0
      ;;
  esac
fi
case "$MODE" in
  dotdot)
    printf '{"conversation_id":"conv..bad-12345","status":"SUCCESS","response":"ok"}\n'
    ;;
  *)
    printf '{"conversation_id":"conv-brain-12345","status":"SUCCESS","response":"ok"}\n'
    ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	const convID = "conv-brain-12345"
	setMode := func(mode string) {
		t.Helper()
		if err := os.WriteFile(modeFile, []byte(mode), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resetArtifacts := func(cdir string) (brainPath, dbPath, pbPath string) {
		t.Helper()
		t.Setenv(EnvConversationsDir, cdir)
		if cdir == "" {
			cdir = convDir
		}
		if err := os.WriteFile(convDirFile, []byte(cdir), 0o600); err != nil {
			t.Fatal(err)
		}
		brainPath = filepath.Join(brainDir, convID)
		_ = os.RemoveAll(brainPath)
		if err := os.MkdirAll(brainPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(brainPath, "note.txt"), []byte("scratch"), 0o600); err != nil {
			t.Fatal(err)
		}
		dbPath = filepath.Join(cdir, convID+".db")
		pbPath = filepath.Join(cdir, convID+".pb")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(pbPath)
		return brainPath, dbPath, pbPath
	}
	assertExists := func(path, label string) {
		t.Helper()
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("expected %s (%s) to exist, got err: %v", label, path, err)
		}
	}
	assertMissing := func(path, label string) {
		t.Helper()
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s (%s) to be removed, got err: %v", label, path, err)
		}
	}

	// (a) agy exits 0 and deletes <convID>.db (sibling conversations/ dir derived from brainDir) -> brain/<convID> deleted.
	setMode("delete-db")
	brainPath, dbPath, _ := resetArtifacts("")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask delete-db failed: %v", err)
	}
	assertMissing(dbPath, "db")
	assertMissing(brainPath, "brain dir")

	// (a2) Explicit GENTLE_ODD_CONVERSATIONS_DIR override works independently of brainDir parent.
	customConvDir := filepath.Join(stubDir, "custom-conversations")
	if err := os.MkdirAll(customConvDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setMode("delete-db")
	brainPath, dbPath, _ = resetArtifacts(customConvDir)
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask custom conv dir failed: %v", err)
	}
	assertMissing(dbPath, "custom db")
	assertMissing(brainPath, "brain dir with custom conv dir")

	// (b) agy exits 0 but <convID>.db still exists -> brain/<convID> preserved (fail-closed).
	setMode("keep-db")
	brainPath, dbPath, _ = resetArtifacts("")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask keep-db failed: %v", err)
	}
	assertExists(dbPath, "db")
	assertExists(brainPath, "brain dir when db remains")

	// (b2) agy exits 0 and .db is gone, but <convID>.pb still exists -> brain/<convID> preserved (fail-closed).
	setMode("keep-pb")
	brainPath, dbPath, pbPath := resetArtifacts("")
	_ = os.Remove(dbPath)
	if err := os.WriteFile(pbPath, []byte("pb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask keep-pb failed: %v", err)
	}
	assertExists(pbPath, "pb")
	assertExists(brainPath, "brain dir when pb remains")

	// (b3) Non-NotExist error from os.Lstat on conversations dir (regular file -> ENOTDIR) -> fail-closed.
	notADir := filepath.Join(stubDir, "not-a-dir")
	if err := os.WriteFile(notADir, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	setMode("non-notexist")
	brainPath = filepath.Join(brainDir, convID)
	_ = os.RemoveAll(brainPath)
	if err := os.MkdirAll(brainPath, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvConversationsDir, notADir)
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask non-notexist failed: %v", err)
	}
	assertExists(brainPath, "brain dir when conversations Lstat errors")

	// (c) agy exits non-zero -> brain/<convID> preserved even if .db is removed.
	setMode("clean-fail")
	brainPath, dbPath, _ = resetArtifacts("")
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask clean-fail must remain non-fatal, got %v", err)
	}
	assertMissing(dbPath, "db removed by failing stub")
	assertExists(brainPath, "brain dir when agy exits non-zero")

	// (d) brain/<convID> is a symlink -> symlink and its target are NOT deleted.
	setMode("symlink")
	t.Setenv(EnvConversationsDir, "")
	if err := os.WriteFile(convDirFile, []byte(convDir), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(convDir, convID+".db"))
	_ = os.Remove(filepath.Join(convDir, convID+".pb"))
	targetDir := filepath.Join(stubDir, "symlink-target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetSentinel := filepath.Join(targetDir, "keep.txt")
	if err := os.WriteFile(targetSentinel, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	brainPath = filepath.Join(brainDir, convID)
	_ = os.RemoveAll(brainPath)
	if err := os.Symlink(targetDir, brainPath); err != nil {
		t.Fatal(err)
	}
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask symlink failed: %v", err)
	}
	assertExists(brainPath, "brain symlink")
	assertExists(targetSentinel, "symlink target sentinel")

	// (d2) brain/<convID> is a regular file (not a directory) -> preserved.
	setMode("regfile")
	_ = os.RemoveAll(brainPath)
	if err := os.WriteFile(brainPath, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask regfile failed: %v", err)
	}
	assertExists(brainPath, "regular file at brain/<convID>")

	// (d3) convID containing ".." is rejected fail-closed.
	setMode("dotdot")
	dotdotBrain := filepath.Join(brainDir, "conv..bad-12345")
	if err := os.MkdirAll(dotdotBrain, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
		t.Fatalf("RunTask dotdot failed: %v", err)
	}
	assertExists(dotdotBrain, "brain dir for dotdot convID")

	// (e) Opt-outs and parent/root guards preserve both .db and brain/<convID>.
	setMode("delete-db")
	for _, tc := range []struct {
		name  string
		spec  TaskSpec
		setup func(t *testing.T)
	}{
		{
			name:  "keep_session",
			spec:  TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan", KeepSession: true},
			setup: func(t *testing.T) {},
		},
		{
			name: "env_keep_child_sessions",
			spec: TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"},
			setup: func(t *testing.T) {
				t.Setenv(EnvKeepChildSessions, "1")
			},
		},
		{
			name: "parent_conversation_id",
			spec: TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"},
			setup: func(t *testing.T) {
				t.Setenv(telemetry.EnvAntigravityConversationID, convID)
			},
		},
		{
			name: "root_conversation_id",
			spec: TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"},
			setup: func(t *testing.T) {
				t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", convID)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvKeepChildSessions, "")
			t.Setenv(telemetry.EnvAntigravityConversationID, "")
			t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "")
			tc.setup(t)
			bp, dp, _ := resetArtifacts("")
			if _, err := RunTask(context.Background(), tc.spec); err != nil {
				t.Fatalf("RunTask %s failed: %v", tc.name, err)
			}
			assertExists(dp, "db under "+tc.name)
			assertExists(bp, "brain dir under "+tc.name)
		})
	}

	assertExistsT := func(t *testing.T, path, label string) {
		t.Helper()
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("expected %s (%s) to exist, got err: %v", label, path, err)
		}
	}
	assertMissingT := func(t *testing.T, path, label string) {
		t.Helper()
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s (%s) to be removed, got err: %v", label, path, err)
		}
	}

	// (f) Missing conversationsDir fails closed and preserves brain/<convID>.
	t.Run("missing_conversations_dir", func(t *testing.T) {
		missingConvDir := filepath.Join(stubDir, "does-not-exist-conversations")
		setMode("non-notexist")
		brainPath := filepath.Join(brainDir, convID)
		_ = os.RemoveAll(brainPath)
		if err := os.MkdirAll(brainPath, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvConversationsDir, missingConvDir)
		if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
			t.Fatalf("RunTask missing_conversations_dir failed: %v", err)
		}
		assertExistsT(t, brainPath, "brain dir when conversationsDir does not exist")
	})

	// (g) Dangling symlink conversationsDir fails closed and preserves brain/<convID>.
	t.Run("dangling_symlink_conversations_dir", func(t *testing.T) {
		danglingConvDir := filepath.Join(stubDir, "dangling-conversations")
		_ = os.Remove(danglingConvDir)
		if err := os.Symlink(filepath.Join(stubDir, "missing-target-dir"), danglingConvDir); err != nil {
			t.Fatal(err)
		}
		setMode("non-notexist")
		brainPath := filepath.Join(brainDir, convID)
		_ = os.RemoveAll(brainPath)
		if err := os.MkdirAll(brainPath, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvConversationsDir, danglingConvDir)
		if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
			t.Fatalf("RunTask dangling_symlink_conversations_dir failed: %v", err)
		}
		assertExistsT(t, brainPath, "brain dir when conversationsDir is a dangling symlink")
	})

	// (h) Relative GENTLE_ODD_CONVERSATIONS_DIR fails closed even when it resolves to a real dir.
	t.Run("relative_conversations_dir", func(t *testing.T) {
		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		relName := "rel-conversations"
		if err := os.MkdirAll(filepath.Join(stubDir, relName), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(stubDir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWd) })
		setMode("non-notexist")
		brainPath := filepath.Join(brainDir, convID)
		_ = os.RemoveAll(brainPath)
		if err := os.MkdirAll(brainPath, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvConversationsDir, relName)
		if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
			t.Fatalf("RunTask relative_conversations_dir failed: %v", err)
		}
		assertExistsT(t, brainPath, "brain dir when conversationsDir is relative")
	})

	// (i) Unrelated sibling brain directory and sibling .db stay intact when brain/<convID> is deleted.
	t.Run("preserves_siblings_on_delete", func(t *testing.T) {
		const siblingID = "conv-sibling-99999"
		siblingBrain := filepath.Join(brainDir, siblingID)
		siblingSentinel := filepath.Join(siblingBrain, "keep.txt")
		if err := os.MkdirAll(siblingBrain, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(siblingSentinel, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		siblingDB := filepath.Join(convDir, siblingID+".db")
		if err := os.WriteFile(siblingDB, []byte("sibling-db"), 0o600); err != nil {
			t.Fatal(err)
		}
		setMode("delete-db")
		brainPath, dbPath, _ := resetArtifacts("")
		if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
			t.Fatalf("RunTask preserves_siblings_on_delete failed: %v", err)
		}
		assertMissingT(t, dbPath, "target db")
		assertMissingT(t, brainPath, "target brain dir")
		assertExistsT(t, siblingBrain, "sibling brain dir")
		assertExistsT(t, siblingSentinel, "sibling brain sentinel")
		assertExistsT(t, siblingDB, "sibling conversation db")
	})

	// (j) Symlinked parent brainDir pointing to a real directory removes only <realBrainDir>/<convID>.
	t.Run("symlinked_parent_brain_dir", func(t *testing.T) {
		const siblingID = "conv-sibling-88888"
		realBrainDir := filepath.Join(stubDir, "real-brain")
		linkBrainDir := filepath.Join(stubDir, "link-brain")
		_ = os.RemoveAll(realBrainDir)
		_ = os.Remove(linkBrainDir)
		targetBrain := filepath.Join(realBrainDir, convID)
		siblingBrain := filepath.Join(realBrainDir, siblingID)
		siblingSentinel := filepath.Join(siblingBrain, "keep.txt")
		if err := os.MkdirAll(targetBrain, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(targetBrain, "note.txt"), []byte("scratch"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(siblingBrain, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(siblingSentinel, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realBrainDir, linkBrainDir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GENTLE_ODD_BRAIN_DIR", linkBrainDir)
		t.Setenv(EnvConversationsDir, convDir)
		if err := os.WriteFile(convDirFile, []byte(convDir), 0o600); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(convDir, convID+".db")
		if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(convDir, convID+".pb"))
		setMode("delete-db")
		if _, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"}); err != nil {
			t.Fatalf("RunTask symlinked_parent_brain_dir failed: %v", err)
		}
		assertMissingT(t, dbPath, "target db")
		assertMissingT(t, targetBrain, "real target brain dir")
		assertExistsT(t, linkBrainDir, "symlinked parent brainDir")
		assertExistsT(t, siblingBrain, "sibling brain dir under realBrainDir")
		assertExistsT(t, siblingSentinel, "sibling sentinel under realBrainDir")
	})
}

func TestRunTaskNonZeroExitDeniedActionsNoRetryNoCooldown(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv(EnvFailoverCooldownSec, "120")

	stubDir := t.TempDir()
	callsFile := filepath.Join(stubDir, "calls.txt")
	stub := filepath.Join(stubDir, "agy-denied-nonzero.sh")
	script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
printf '%s\n' "$MODEL" >> "` + callsFile + `"
printf '{"status":"ERROR","denied_actions":[{"action":"command","display_name":"run_command"}]}\n'
echo "429 quota exceeded" >&2
exit 1
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{Role: "gentle-ai-explore", Cwd: dir, Prompt: "scan"})
	if err == nil {
		t.Fatalf("expected error on non-zero exit with denied_actions")
	}
	if len(res.DeniedActions) != 1 {
		t.Fatalf("expected 1 denied action, got %+v", res.DeniedActions)
	}
	b, _ := os.ReadFile(callsFile)
	calls := strings.Fields(string(b))
	if len(calls) != 1 {
		t.Fatalf("non-zero exit with denied_actions must not retry, got calls=%v", calls)
	}
	if store := loadCooldownStore(); len(store.Models) != 0 {
		t.Fatalf("non-zero exit with denied_actions must not record cooldowns, got %+v", store.Models)
	}
}

func TestRunnerScopeFallbackAndAgentPID(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	boundSessionID := "conv-bound-scope-s4"
	scopeID := "scope-bound-s4"
	if err := telemetry.InitScope(scopeID, dir); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.BindScope(scopeID, dir, boundSessionID); err != nil {
		t.Fatal(err)
	}
	// ANTIGRAVITY_CONVERSATION_ID is intentionally empty; runner must fall back to GENTLE_ODD_SESSION_SCOPE.
	t.Setenv(telemetry.EnvAntigravityConversationID, "")
	t.Setenv(telemetry.EnvSessionScope, scopeID)

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "agy-scope-pid.sh")
	script := `#!/bin/sh
printf '{"status":"SUCCESS","response":"ok","usage":{"input_tokens":200,"output_tokens":40,"thinking_tokens":10,"cache_read_tokens":50,"total_tokens":300}}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	res, err := RunTask(context.Background(), TaskSpec{
		ID:     "exp-scope-fb",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Model:  "gemini-4-carbon-low",
		Prompt: "scan",
	})
	if err != nil {
		t.Fatalf("RunTask failed: %v res=%+v", err, res)
	}
	if _, err := os.Stat(telemetry.RepoStatePath(dir)); !os.IsNotExist(err) {
		t.Fatalf("legacy RepoStatePath must NOT be written when GENTLE_ODD_SESSION_SCOPE resolves a session; stat err=%v", err)
	}
	st, err := telemetry.LoadSessionState(dir, boundSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 || st.Agents[0].Status != "done" {
		t.Fatalf("expected 1 done agent in bound session %q, got %+v", boundSessionID, st.Agents)
	}
	if st.Agents[0].PID <= 0 {
		t.Fatalf("expected recorded child PID > 0 on agent entry, got %+v", st.Agents[0])
	}
	if m := st.Models["gemini-4-carbon-low"]; m.Runs != 1 || m.Usage.TotalTokens != 300 {
		t.Fatalf("expected model usage on bound session, got %+v", m)
	}
}

func TestRunnerFallbackRetryRecordsFailedAttemptUsage(t *testing.T) {
	t.Run("non-zero retryable failure records attempt 1 and attempt 2 without double counting", func(t *testing.T) {
		dir := organicWorkspace(t, "")
		clearRunnerChildAndOutputEnv(t)

		sessionID := "conv-retry-usage-s7"
		t.Setenv(telemetry.EnvAntigravityConversationID, sessionID)

		stubDir := t.TempDir()
		stub := filepath.Join(stubDir, "agy-retry-usage.sh")
		script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
if [ "$MODEL" = "gemini-4-carbon-low" ]; then
  printf '{"status":"ERROR","response":"","usage":{"input_tokens":111,"output_tokens":22,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":133}}\n'
  echo "429 resource_exhausted quota exceeded" >&2
  exit 1
fi
printf '{"status":"SUCCESS","response":"ok-fallback","usage":{"input_tokens":500,"output_tokens":100,"thinking_tokens":0,"cache_read_tokens":200,"total_tokens":800}}\n'
`
		if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, stub)

		res, err := RunTask(context.Background(), TaskSpec{
			ID:     "exp-retry-usage",
			Role:   "gentle-ai-explore",
			Cwd:    dir,
			Prompt: "scan",
		})
		if err != nil {
			t.Fatalf("expected fallback success, got err=%v res=%+v", err, res)
		}
		if !res.FallbackUsed || res.Model != "gemini-4-hydrogen-low" {
			t.Fatalf("unexpected fallback result: %+v", res)
		}

		st, err := telemetry.LoadSessionState(dir, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		m1 := st.Models["gemini-4-carbon-low"]
		if m1.Runs != 1 || m1.Usage.InputTokens != 111 || m1.Usage.OutputTokens != 22 || m1.Usage.TotalTokens != 133 {
			t.Fatalf("expected failed attempt 1 usage recorded once for gemini-4-carbon-low, got %+v", m1)
		}
		m2 := st.Models["gemini-4-hydrogen-low"]
		if m2.Runs != 1 || m2.Usage.InputTokens != 500 || m2.Usage.OutputTokens != 100 || m2.Usage.CacheReadTokens != 200 || m2.Usage.TotalTokens != 800 {
			t.Fatalf("expected successful attempt 2 usage recorded once for gemini-4-hydrogen-low, got %+v", m2)
		}
	})

	t.Run("exit-0 retryable ERROR records failed attempt usage and skips zero-usage attempts", func(t *testing.T) {
		dir := organicWorkspace(t, "")
		clearRunnerChildAndOutputEnv(t)

		sessionID := "conv-retry-exit0-usage-s7"
		t.Setenv(telemetry.EnvAntigravityConversationID, sessionID)

		stubDir := t.TempDir()
		stub := filepath.Join(stubDir, "agy-retry-exit0-usage.sh")
		script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
if [ "$MODEL" = "gemini-4-carbon-low" ]; then
  printf '{"status":"ERROR","response":"","usage":{"input_tokens":50,"output_tokens":10,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":60}}\n'
  echo "429 quota exceeded" >&2
  exit 0
fi
printf '{"status":"SUCCESS","response":"ok","usage":{"input_tokens":300,"output_tokens":50,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":350}}\n'
`
		if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, stub)

		res, err := RunTask(context.Background(), TaskSpec{
			ID:     "exp-retry-exit0-usage",
			Role:   "gentle-ai-explore",
			Cwd:    dir,
			Prompt: "scan",
		})
		if err != nil {
			t.Fatalf("expected fallback success, got err=%v res=%+v", err, res)
		}
		st, err := telemetry.LoadSessionState(dir, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		m1 := st.Models["gemini-4-carbon-low"]
		if m1.Runs != 1 || m1.Usage.TotalTokens != 60 {
			t.Fatalf("expected exit-0 retryable attempt 1 usage recorded once, got %+v", m1)
		}
		m2 := st.Models["gemini-4-hydrogen-low"]
		if m2.Runs != 1 || m2.Usage.TotalTokens != 350 {
			t.Fatalf("expected attempt 2 usage recorded once, got %+v", m2)
		}

		// Zero-usage retryable failure must NOT increment Runs for the failed model.
		zeroSessionID := "conv-retry-zero-usage-s7"
		t.Setenv(telemetry.EnvAntigravityConversationID, zeroSessionID)
		zeroStub := filepath.Join(stubDir, "agy-retry-zero-usage.sh")
		zeroScript := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
if [ "$MODEL" = "gemini-4-carbon-low" ]; then
  echo "429 quota exceeded" >&2
  exit 1
fi
printf '{"status":"SUCCESS","response":"ok","usage":{"input_tokens":100,"output_tokens":20,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":120}}\n'
`
		if err := os.WriteFile(zeroStub, []byte(zeroScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvAgyBin, zeroStub)

		if _, err := RunTask(context.Background(), TaskSpec{
			ID:     "exp-retry-zero-usage",
			Role:   "gentle-ai-explore",
			Cwd:    dir,
			Prompt: "scan",
		}); err != nil {
			t.Fatalf("expected fallback success, got %v", err)
		}
		stZero, err := telemetry.LoadSessionState(dir, zeroSessionID)
		if err != nil {
			t.Fatal(err)
		}
		if m, exists := stZero.Models["gemini-4-carbon-low"]; exists || m.Runs != 0 {
			t.Fatalf("zero-usage retryable failure must NOT create or increment model entry, got %+v (exists=%v)", m, exists)
		}
		if m := stZero.Models["gemini-4-hydrogen-low"]; m.Runs != 1 || m.Usage.TotalTokens != 120 {
			t.Fatalf("expected successful fallback model entry, got %+v", m)
		}
	})
}

func TestRunnerFallbackRetryCancelledBeforeNextAttemptNoDoubleCount(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	sessionID := "conv-retry-cancel-nodbl"
	t.Setenv(telemetry.EnvAntigravityConversationID, sessionID)

	stubDir := t.TempDir()
	callsFile := filepath.Join(stubDir, "calls.txt")
	stub := filepath.Join(stubDir, "agy-retry-cancel.sh")
	script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
printf '%s\n' "$MODEL" >> "` + callsFile + `"
printf '{"status":"ERROR","response":"","usage":{"input_tokens":111,"output_tokens":22,"thinking_tokens":5,"cache_read_tokens":10,"total_tokens":148}}\n'
echo "429 resource_exhausted quota exceeded" >&2
exit 1
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	afterRetryAttemptUsageHook = func() {
		cancel()
	}
	t.Cleanup(func() {
		afterRetryAttemptUsageHook = nil
	})

	_, err := RunTask(ctx, TaskSpec{
		ID:     "exp-retry-cancel",
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "scan",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	callsBytes, rErr := os.ReadFile(callsFile)
	if rErr != nil {
		t.Fatal(rErr)
	}
	if calls := strings.Fields(string(callsBytes)); len(calls) != 1 || calls[0] != "gemini-4-carbon-low" {
		t.Fatalf("expected only attempt 1 before cancellation, got calls=%v", calls)
	}

	st, err := telemetry.LoadSessionState(dir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 || st.Agents[0].Status != "failed" || st.Agents[0].EndedAt == nil {
		t.Fatalf("expected 1 failed agent entry with EndedAt set, got %+v", st.Agents)
	}
	m := st.Models["gemini-4-carbon-low"]
	if m.Runs != 1 {
		t.Errorf("model Runs = %d, want 1 (must not double count on cancel before fallback)", m.Runs)
	}
	if m.Usage.InputTokens != 111 || m.Usage.OutputTokens != 22 || m.Usage.ThinkingTokens != 5 || m.Usage.CacheReadTokens != 10 || m.Usage.TotalTokens != 148 {
		t.Errorf("model Usage = %+v, want exact single-attempt {Input:111 Output:22 Thinking:5 CacheRead:10 Total:148}", m.Usage)
	}
}

func TestRunnerFallbackRetryKeepsAgentRunningNotDeadPIDError(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)

	sessionID := "conv-retry-live-agent"
	t.Setenv(telemetry.EnvAntigravityConversationID, sessionID)

	stubDir := t.TempDir()
	attempt2Started := filepath.Join(stubDir, "attempt2-started")
	releaseFile := filepath.Join(stubDir, "release")
	stub := filepath.Join(stubDir, "agy-retry-live.sh")
	script := `#!/bin/sh
MODEL=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--model" ]; then
    MODEL="$2"
    shift 2
    continue
  fi
  shift
done
if [ "$MODEL" = "gemini-4-carbon-low" ]; then
  printf '{"status":"ERROR","response":"","usage":{"input_tokens":50,"output_tokens":10,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":60}}\n'
  echo "429 quota exceeded" >&2
  exit 1
fi
touch "` + attempt2Started + `"
i=0
while [ ! -f "` + releaseFile + `" ] && [ $i -lt 200 ]; do
  sleep 0.02
  i=$((i + 1))
done
printf '{"status":"SUCCESS","response":"ok-fallback","usage":{"input_tokens":200,"output_tokens":40,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":240}}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	doneCh := make(chan error, 1)
	go func() {
		_, err := RunTask(context.Background(), TaskSpec{
			ID:     "exp-retry-live",
			Role:   "gentle-ai-explore",
			Cwd:    dir,
			Prompt: "scan",
		})
		doneCh <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(attempt2Started); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(attempt2Started); err != nil {
		t.Fatalf("attempt 2 never started: %v", err)
	}

	stMid, err := telemetry.LoadSessionState(dir, sessionID)
	_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
	if err != nil {
		t.Fatalf("LoadSessionState during attempt 2 failed: %v", err)
	}
	if runErr := <-doneCh; runErr != nil {
		t.Fatalf("RunTask failed: %v", runErr)
	}
	if len(stMid.Agents) != 1 {
		t.Fatalf("expected 1 agent entry during attempt 2, got %+v", stMid.Agents)
	}
	if stMid.Agents[0].Status != "running" {
		t.Errorf("agent Status during attempt 2 = %q, want %q", stMid.Agents[0].Status, "running")
	}
	if stMid.Agents[0].EndedAt != nil {
		t.Errorf("agent EndedAt during attempt 2 = %v, want nil", stMid.Agents[0].EndedAt)
	}
}

func TestCleanupChildConversationProtectsScopeResolvedParent(t *testing.T) {
	dir := organicWorkspace(t, "")
	clearRunnerChildAndOutputEnv(t)
	t.Setenv(EnvKeepChildSessions, "")

	const parentConvID = "conv-scope-parent-12345"
	const scopeID = "scope-protect-parent-1"
	if err := telemetry.InitScope(scopeID, dir); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.BindScope(scopeID, dir, parentConvID); err != nil {
		t.Fatal(err)
	}
	// ANTIGRAVITY_CONVERSATION_ID and ANTIGRAVITY_ROOT_CONVERSATION_ID stay unset.
	t.Setenv(telemetry.EnvSessionScope, scopeID)

	stubDir := t.TempDir()
	rootDir := filepath.Join(stubDir, "antigravity-cli")
	brainDir := filepath.Join(rootDir, "brain")
	convDir := filepath.Join(rootDir, "conversations")
	parentBrain := filepath.Join(brainDir, parentConvID)
	if err := os.MkdirAll(parentBrain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentNote := filepath.Join(parentBrain, "note.txt")
	if err := os.WriteFile(parentNote, []byte("keep-parent"), 0o600); err != nil {
		t.Fatal(err)
	}
	parentDB := filepath.Join(convDir, parentConvID+".db")
	if err := os.WriteFile(parentDB, []byte("parent-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brainDir)
	t.Setenv(EnvConversationsDir, convDir)

	cleanedFile := filepath.Join(stubDir, "cleaned.txt")
	stub := filepath.Join(stubDir, "agy-scope-protect.sh")
	script := `#!/bin/sh
if [ "$1" = "conversations" ] && [ "$2" = "clean" ] && [ "$3" = "-y" ]; then
  printf '%s\n' "$4" >> "` + cleanedFile + `"
  rm -f "` + convDir + `/$4.db" "` + convDir + `/$4.pb"
  exit 0
fi
printf '{"conversation_id":"` + parentConvID + `","status":"SUCCESS","response":"ok"}\n'
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgyBin, stub)

	if _, err := RunTask(context.Background(), TaskSpec{
		Role:   "gentle-ai-explore",
		Cwd:    dir,
		Prompt: "scan",
	}); err != nil {
		t.Fatalf("RunTask failed: %v", err)
	}

	if b, err := os.ReadFile(cleanedFile); err == nil && strings.TrimSpace(string(b)) != "" {
		t.Errorf("agy conversations clean must NOT be invoked for scope-resolved parent %q, got cleaned=%q", parentConvID, string(b))
	}
	if _, err := os.Lstat(parentDB); err != nil {
		t.Errorf("scope-resolved parent DB (%s) was deleted or missing: %v", parentDB, err)
	}
	if _, err := os.Lstat(parentNote); err != nil {
		t.Errorf("scope-resolved parent brain note (%s) was deleted or missing: %v", parentNote, err)
	}
}




