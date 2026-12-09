package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildAgyArgsAndValidation(t *testing.T) {
	args := BuildAgyArgs(TaskSpec{Role: "review-risk", Prompt: "audit", JSONSchema: `{"type":"object"}`}, "claude-opus-5-5-medium", "medium")
	joined := strings.Join(args, " ")
	for _, want := range []string{"-p audit", "--output-format json", "--disable-slash-commands", "--model claude-opus-5-5-medium", "--effort medium", "--json-schema", "--sandbox"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in args: %s", want, joined)
		}
	}
	if strings.Contains(joined, "--mode plan") {
		t.Errorf("read-only args must omit --mode plan when --disable-slash-commands is set: %s", joined)
	}

	// Workers and verifiers use --mode accept-edits --sandbox (never --dangerously-skip-permissions or --mode auto)
	for _, role := range []string{"gentle-ai-worker", "gentle-ai-verify", "jd-fix-agent"} {
		wArgs := BuildAgyArgs(TaskSpec{Role: role, Prompt: "run tests"}, "claude-sonnet-5-5-high", "high")
		wJoined := strings.Join(wArgs, " ")
		for _, want := range []string{"--mode accept-edits", "--sandbox", "--model claude-sonnet-5-5-high", "--effort high"} {
			if !strings.Contains(wJoined, want) {
				t.Errorf("role %s expected %q in args: %s", role, want, wJoined)
			}
		}
		if strings.Contains(wJoined, "--dangerously-skip-permissions") || strings.Contains(wJoined, "--mode auto") {
			t.Errorf("role %s must not use --dangerously-skip-permissions or --mode auto: %s", role, wJoined)
		}
	}

	// Parallel writers with overlapping surfaces must fail preflight
	err := ValidateParallelSpecs([]TaskSpec{
		{ID: "w1", Role: "gentle-ai-worker", Surfaces: []string{"src/auth/**"}},
		{ID: "w2", Role: "gentle-ai-worker", Surfaces: []string{"src/auth/login.go"}},
	})
	if err == nil {
		t.Error("expected overlapping parallel writers to fail preflight")
	}

	// Disjoint parallel writers pass preflight
	err = ValidateParallelSpecs([]TaskSpec{
		{ID: "w1", Role: "gentle-ai-worker", Surfaces: []string{"src/auth/**"}},
		{ID: "w2", Role: "gentle-ai-worker", Surfaces: []string{"src/billing/**"}},
	})
	if err != nil {
		t.Errorf("expected disjoint parallel writers to pass, got %v", err)
	}
}

func TestRunTaskFallbackAndChildEnv(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv(EnvChild, "")
	t.Setenv(EnvDepth, "")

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
