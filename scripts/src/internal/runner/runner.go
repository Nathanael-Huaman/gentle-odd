package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gentle-odd/internal/guard"
	"gentle-odd/internal/profiles"
)

// Ported from Gentleman-Programming/gentle-shell lib/agents-runner.ts,
// adapted to launch isolated `agy -p --model --effort --output-format json` children.

const (
	EnvChild           = "GENTLE_ODD_CHILD"
	EnvRole            = "GENTLE_ODD_ROLE"
	EnvRepoRoot        = "GENTLE_ODD_REPO_ROOT"
	EnvAllowedSurfaces = "GENTLE_ODD_ALLOWED_SURFACES"
	EnvDepth           = "GENTLE_ODD_DEPTH"
	EnvAgyBin          = "GENTLE_ODD_AGY_BIN"
)

var (
	ReadOnlyRoles = map[string]bool{
		"gentle-ai-explore":  true,
		"review-risk":        true,
		"review-readability": true,
		"review-reliability": true,
		"review-resilience":  true,
		"jd-judge-a":         true,
		"jd-judge-b":         true,
	}

	WriterRoles = map[string]bool{
		"gentle-ai-worker": true,
		"jd-fix-agent":     true,
	}
)

// TaskSpec describes one bounded child invocation.
// Supports both camelCase (promptFile, jsonSchema, timeoutSeconds) and
// snake_case (prompt_file, json_schema, timeout_seconds) keys in JSON specs.
type TaskSpec struct {
	ID         string        `json:"id,omitempty"`
	Role       string        `json:"role"`
	Cwd        string        `json:"cwd,omitempty"`
	Prompt     string        `json:"prompt,omitempty"`
	PromptFile string        `json:"promptFile,omitempty"`
	Model      string        `json:"model,omitempty"`
	Effort     string        `json:"effort,omitempty"`
	Surfaces   []string      `json:"surfaces,omitempty"`
	JSONSchema string        `json:"jsonSchema,omitempty"`
	Timeout    time.Duration `json:"-"`
	TimeoutSec int           `json:"timeoutSeconds,omitempty"`
}

func expandHomePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, trimmed[2:])
		}
	}
	return p
}

// UnmarshalJSON accepts both camelCase and snake_case aliases and expands ~/ paths.
func (t *TaskSpec) UnmarshalJSON(data []byte) error {
	type Alias TaskSpec
	var raw struct {
		Alias
		PromptFileSnake string `json:"prompt_file,omitempty"`
		JSONSchemaSnake string `json:"json_schema,omitempty"`
		TimeoutSecSnake int    `json:"timeout_seconds,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*t = TaskSpec(raw.Alias)
	if strings.TrimSpace(t.PromptFile) == "" && strings.TrimSpace(raw.PromptFileSnake) != "" {
		t.PromptFile = raw.PromptFileSnake
	}
	if strings.TrimSpace(t.JSONSchema) == "" && strings.TrimSpace(raw.JSONSchemaSnake) != "" {
		t.JSONSchema = raw.JSONSchemaSnake
	}
	if t.TimeoutSec == 0 && raw.TimeoutSecSnake > 0 {
		t.TimeoutSec = raw.TimeoutSecSnake
	}
	t.PromptFile = expandHomePath(t.PromptFile)
	if strings.HasPrefix(strings.TrimSpace(t.JSONSchema), "~/") {
		t.JSONSchema = expandHomePath(t.JSONSchema)
	}
	return nil
}

// RunResult is the structured output of one child execution.
type RunResult struct {
	ID             string   `json:"id,omitempty"`
	Role           string   `json:"role"`
	Model          string   `json:"model,omitempty"`
	Effort         string   `json:"effort,omitempty"`
	Attempted      []string `json:"attemptedModels,omitempty"`
	FallbackUsed   bool     `json:"fallbackUsed"`
	ExitCode       int      `json:"exitCode"`
	DurationMs     int64    `json:"durationMs"`
	Output         string   `json:"output"`
	Stderr         string   `json:"stderr,omitempty"`
	Error          string   `json:"error,omitempty"`
	AllowedSurface []string `json:"allowedSurfaces,omitempty"`
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// AgyBinary returns the executable to invoke (defaults to `agy`, overridable for tests).
func AgyBinary() string {
	if v := strings.TrimSpace(os.Getenv(EnvAgyBin)); v != "" {
		return v
	}
	return "agy"
}

func currentDepth() int {
	if v := strings.TrimSpace(os.Getenv(EnvDepth)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	if os.Getenv(EnvChild) == "1" {
		return 1
	}
	return 0
}

// BuildAgyArgs constructs the exact `agy -p` command-line arguments for a role.
func BuildAgyArgs(spec TaskSpec, model, effort string) []string {
	args := []string{
		"-p", spec.Prompt,
		"--output-format", "json",
		"--disable-slash-commands",
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	if strings.TrimSpace(spec.JSONSchema) != "" {
		args = append(args, "--json-schema", expandHomePath(spec.JSONSchema))
	}
	if ReadOnlyRoles[spec.Role] {
		args = append(args, "--sandbox")
	} else if WriterRoles[spec.Role] || spec.Role == "gentle-ai-verify" {
		args = append(args, "--mode", "accept-edits", "--sandbox")
	}
	return args
}

// RunTask executes a single bounded child agent with fallback chain support.
func RunTask(ctx context.Context, spec TaskSpec) (RunResult, error) {
	if currentDepth() >= 1 {
		return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: "child subagents cannot spawn nested subagents (max depth 1)"},
			fmt.Errorf("child subagents cannot spawn nested subagents")
	}
	if strings.TrimSpace(spec.Prompt) == "" && strings.TrimSpace(spec.PromptFile) != "" {
		data, err := os.ReadFile(expandHomePath(spec.PromptFile))
		if err != nil {
			return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: err.Error()}, err
		}
		spec.Prompt = string(data)
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		err := fmt.Errorf("prompt is required")
		return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: err.Error()}, err
	}
	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	absCwd, err := filepath.Abs(cwd)
	if err == nil {
		cwd = absCwd
	}

	var validatedSurfaces []string
	if WriterRoles[spec.Role] {
		validatedSurfaces, err = guard.ValidateSurfaces(spec.Surfaces)
		if err != nil {
			return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: err.Error()}, err
		}
	}

	resolved, err := profiles.ResolveRole(cwd, spec.Role, spec.Model, spec.Effort)
	if err != nil {
		return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: err.Error()}, err
	}

	candidates := []string{resolved.Model}
	for _, fb := range resolved.Fallbacks {
		if fb != "" && fb != resolved.Model {
			candidates = append(candidates, fb)
		}
	}

	timeout := spec.Timeout
	if timeout <= 0 {
		if spec.TimeoutSec > 0 {
			timeout = time.Duration(spec.TimeoutSec) * time.Second
		} else {
			timeout = 10 * time.Minute
		}
	}

	surfacesJSON := "[]"
	if len(validatedSurfaces) > 0 {
		if b, mErr := json.Marshal(validatedSurfaces); mErr == nil {
			surfacesJSON = string(b)
		}
	}

	childEnv := append(os.Environ(),
		EnvChild+"=1",
		EnvRole+"="+spec.Role,
		EnvRepoRoot+"="+cwd,
		EnvAllowedSurfaces+"="+surfacesJSON,
		EnvDepth+"="+strconv.Itoa(currentDepth()+1),
	)

	var attempted []string
	var lastResult RunResult

	for idx, model := range candidates {
		attempted = append(attempted, model)
		args := BuildAgyArgs(spec, model, resolved.Effort)

		runCtx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(runCtx, AgyBinary(), args...)
		cmd.Dir = cwd
		cmd.Env = childEnv

		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		start := time.Now()
		runErr := cmd.Run()
		elapsed := time.Since(start).Milliseconds()
		cancel()

		exitCode := 0
		errMsg := ""
		if runErr != nil {
			errMsg = runErr.Error()
			if exitErr, ok := runErr.(*exec.ExitError); ok {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
			}
		}

		res := RunResult{
			ID:             spec.ID,
			Role:           spec.Role,
			Model:          model,
			Effort:         resolved.Effort,
			Attempted:      append([]string(nil), attempted...),
			FallbackUsed:   idx > 0,
			ExitCode:       exitCode,
			DurationMs:     elapsed,
			Output:         strings.TrimSpace(stdout.String()),
			Stderr:         strings.TrimSpace(stderr.String()),
			Error:          errMsg,
			AllowedSurface: validatedSurfaces,
		}
		lastResult = res

		if runErr == nil {
			return res, nil
		}
		if idx+1 < len(candidates) && isRetryableModelFailure(res.Stderr+"\n"+res.Output+"\n"+errMsg) {
			continue
		}
		return res, runErr
	}

	return lastResult, fmt.Errorf("all model candidates failed for role %s", spec.Role)
}

func isRetryableModelFailure(text string) bool {
	lower := strings.ToLower(text)
	triggers := []string{
		"quota", "rate limit", "rate_limit", "429", "resource_exhausted",
		"overloaded", "503", "capacity", "model not available", "temporarily unavailable",
	}
	for _, t := range triggers {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

// ValidateParallelSpecs checks preflight invariants before spawning any parallel children,
// including strict disjointness of Allowed edit surfaces across writer tasks.
func ValidateParallelSpecs(specs []TaskSpec) error {
	if len(specs) == 0 {
		return fmt.Errorf("parallel spec list must not be empty")
	}
	type writerInfo struct {
		label    string
		surfaces []string
	}
	var writers []writerInfo
	for i, s := range specs {
		if WriterRoles[s.Role] {
			validated, err := guard.ValidateSurfaces(s.Surfaces)
			if err != nil {
				return fmt.Errorf("task %d (%s): %w", i, s.Role, err)
			}
			label := s.ID
			if label == "" {
				label = fmt.Sprintf("task-%d", i)
			}
			writers = append(writers, writerInfo{label: label, surfaces: validated})
		}
	}
	for i := 0; i < len(writers); i++ {
		for j := i + 1; j < len(writers); j++ {
			if overlap, detail := guard.SurfacesOverlap(writers[i].surfaces, writers[j].surfaces); overlap {
				return fmt.Errorf("parallel writers %s and %s have overlapping edit surfaces: %s", writers[i].label, writers[j].label, detail)
			}
		}
	}
	return nil
}

// RunParallel executes multiple TaskSpecs concurrently with bounded concurrency.
func RunParallel(ctx context.Context, specs []TaskSpec, maxConcurrency int) ([]RunResult, error) {
	if err := ValidateParallelSpecs(specs); err != nil {
		return nil, err
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 4
	}
	results := make([]RunResult, len(specs))
	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error

	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, task TaskSpec) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			res, err := RunTask(ctx, task)
			results[idx] = res
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(i, sp)
	}
	wg.Wait()
	return results, firstErr
}

// RunCLI handles `gentle-odd agent ...` subcommands.
func RunCLI(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: gentle-odd agent <run|run-parallel|roles>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "-h", "--help", "help":
		fmt.Println("usage: gentle-odd agent <run|run-parallel|roles> [flags]")
		return nil

	case "roles":
		var out []map[string]any
		for _, r := range profiles.ValidRoles {
			kind := "verify"
			if ReadOnlyRoles[r] {
				kind = "read-only"
			} else if WriterRoles[r] {
				kind = "writer"
			}
			out = append(out, map[string]any{"role": r, "kind": kind})
		}
		return encodeJSON(out)

	case "run":
		fs := flag.NewFlagSet("agent run", flag.ContinueOnError)
		role := fs.String("role", "", "agent role")
		cwd := fs.String("cwd", "", "workspace directory")
		prompt := fs.String("prompt", "", "inline prompt text")
		promptFile := fs.String("prompt-file", "", "path to prompt file")
		model := fs.String("model", "", "override model id")
		effort := fs.String("effort", "", "override effort level")
		schema := fs.String("json-schema", "", "optional json schema string or file path")
		timeoutSec := fs.Int("timeout", 600, "timeout in seconds")
		var surfaces stringList
		fs.Var(&surfaces, "surface", "allowed edit surface (repeatable; required for writers)")
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		spec := TaskSpec{
			Role:       *role,
			Cwd:        *cwd,
			Prompt:     *prompt,
			PromptFile: *promptFile,
			Model:      *model,
			Effort:     *effort,
			Surfaces:   surfaces,
			JSONSchema: *schema,
			TimeoutSec: *timeoutSec,
		}
		res, err := RunTask(context.Background(), spec)
		_ = encodeJSON(res)
		return err

	case "run-parallel":
		fs := flag.NewFlagSet("agent run-parallel", flag.ContinueOnError)
		specPath := fs.String("spec", "", "JSON file with array of task specs")
		maxConc := fs.Int("concurrency", 4, "max concurrent children")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*specPath) == "" {
			return fmt.Errorf("--spec <json-file> is required")
		}
		data, err := os.ReadFile(*specPath)
		if err != nil {
			return err
		}
		var specs []TaskSpec
		if err := json.Unmarshal(data, &specs); err != nil {
			return fmt.Errorf("parse spec file: %w", err)
		}
		results, err := RunParallel(context.Background(), specs, *maxConc)
		_ = encodeJSON(map[string]any{"results": results})
		return err

	default:
		return fmt.Errorf("unknown agent subcommand %q", sub)
	}
}

func encodeJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
