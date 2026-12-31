package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/guard"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/telemetry"
)

// Ported from Gentleman-Programming/gentle-shell lib/agents-runner.ts,
// adapted to launch isolated `agy -p --model --effort --output-format json` children.

const (
	EnvChild           = "GENTLE_ODD_CHILD"
	EnvRole            = "GENTLE_ODD_ROLE"
	EnvRepoRoot        = "GENTLE_ODD_REPO_ROOT"
	EnvTelemetryCwd    = "GENTLE_ODD_TELEMETRY_CWD"
	EnvAllowedSurfaces = "GENTLE_ODD_ALLOWED_SURFACES"
	EnvDepth             = "GENTLE_ODD_DEPTH"
	EnvAgyBin            = "GENTLE_ODD_AGY_BIN"
	EnvKeepChildSessions = "GENTLE_ODD_KEEP_CHILD_SESSIONS"
	EnvConversationsDir  = "GENTLE_ODD_CONVERSATIONS_DIR"

	DefaultTimeoutSec          = 600
	DefaultTimeout             = DefaultTimeoutSec * time.Second
	childSessionCleanupTimeout = 5 * time.Second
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
// Supports both camelCase (telemetryCwd, promptFile, jsonSchema, timeoutSeconds, isolateScratch, keepScratch) and
// snake_case (telemetry_cwd, prompt_file, json_schema, timeout_seconds, isolate_scratch, keep_scratch) keys in JSON specs,
// as well as allowed_surfaces / allowed_edit_surfaces aliases for surfaces.
type TaskSpec struct {
	ID             string        `json:"id,omitempty"`
	Role           string        `json:"role"`
	Cwd            string        `json:"cwd,omitempty"`
	TelemetryCwd   string        `json:"telemetry_cwd,omitempty"`
	Prompt         string        `json:"prompt,omitempty"`
	PromptFile     string        `json:"promptFile,omitempty"`
	Model          string        `json:"model,omitempty"`
	Effort         string        `json:"effort,omitempty"`
	Surfaces       []string      `json:"surfaces,omitempty"`
	JSONSchema     string        `json:"jsonSchema,omitempty"`
	Timeout        time.Duration `json:"-"`
	TimeoutSec     int           `json:"timeoutSeconds,omitempty"`
	IsolateScratch bool          `json:"isolate_scratch,omitempty"`
	KeepScratch    bool          `json:"keep_scratch,omitempty"`
	KeepSession    bool          `json:"keep_session,omitempty"`
}

// ParallelDefaults supplies CLI-level fallback defaults for `agent run-parallel`.
type ParallelDefaults struct {
	Cwd          string
	TelemetryCwd string
	TimeoutSec   int
	KeepSession  bool
}

// ParallelSpecFile describes the object spec format supported by `agent run-parallel --spec`.
type ParallelSpecFile struct {
	Cwd          string     `json:"cwd,omitempty"`
	TelemetryCwd string     `json:"telemetry_cwd,omitempty"`
	TimeoutSec   int        `json:"timeout_seconds,omitempty"`
	Tasks        []TaskSpec `json:"tasks"`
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
		TelemetryCwdCamel        string   `json:"telemetryCwd,omitempty"`
		PromptFileSnake          string   `json:"prompt_file,omitempty"`
		JSONSchemaSnake          string   `json:"json_schema,omitempty"`
		TimeoutSecSnake          int      `json:"timeout_seconds,omitempty"`
		IsolateScratchCamel      bool     `json:"isolateScratch,omitempty"`
		Scratch                  bool     `json:"scratch,omitempty"`
		KeepScratchCamel         bool     `json:"keepScratch,omitempty"`
		KeepSessionCamel         bool     `json:"keepSession,omitempty"`
		AllowedSurfaces          []string `json:"allowed_surfaces,omitempty"`
		AllowedEditSurfaces      []string `json:"allowed_edit_surfaces,omitempty"`
		AllowedSurfacesCamel     []string `json:"allowedSurfaces,omitempty"`
		AllowedEditSurfacesCamel []string `json:"allowedEditSurfaces,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*t = TaskSpec(raw.Alias)
	surfaceLists := [][]string{
		t.Surfaces,
		raw.AllowedSurfaces,
		raw.AllowedEditSurfaces,
		raw.AllowedSurfacesCamel,
		raw.AllowedEditSurfacesCamel,
	}
	var nonEmptySurfaces [][]string
	for _, list := range surfaceLists {
		if len(list) > 0 {
			nonEmptySurfaces = append(nonEmptySurfaces, list)
		}
	}
	if len(nonEmptySurfaces) > 1 {
		return fmt.Errorf("conflicting surface fields: specify only one of surfaces, allowed_surfaces, allowed_edit_surfaces, allowedSurfaces, allowedEditSurfaces")
	}
	if len(t.Surfaces) == 0 && len(nonEmptySurfaces) == 1 {
		t.Surfaces = nonEmptySurfaces[0]
	}
	if strings.TrimSpace(t.TelemetryCwd) == "" && strings.TrimSpace(raw.TelemetryCwdCamel) != "" {
		t.TelemetryCwd = raw.TelemetryCwdCamel
	}
	if strings.TrimSpace(t.PromptFile) == "" && strings.TrimSpace(raw.PromptFileSnake) != "" {
		t.PromptFile = raw.PromptFileSnake
	}
	if strings.TrimSpace(t.JSONSchema) == "" && strings.TrimSpace(raw.JSONSchemaSnake) != "" {
		t.JSONSchema = raw.JSONSchemaSnake
	}
	if raw.TimeoutSecSnake < 0 || t.TimeoutSec < 0 {
		return fmt.Errorf("timeoutSeconds/timeout_seconds must be >= 0")
	}
	if t.TimeoutSec == 0 && raw.TimeoutSecSnake != 0 {
		t.TimeoutSec = raw.TimeoutSecSnake
	}
	if !t.IsolateScratch && (raw.IsolateScratchCamel || raw.Scratch) {
		t.IsolateScratch = true
	}
	if !t.KeepScratch && raw.KeepScratchCamel {
		t.KeepScratch = true
	}
	if !t.KeepSession && raw.KeepSessionCamel {
		t.KeepSession = true
	}
	if strings.TrimSpace(t.Cwd) != "" {
		t.Cwd = expandHomePath(t.Cwd)
	}
	t.TelemetryCwd = expandHomePath(t.TelemetryCwd)
	t.PromptFile = expandHomePath(t.PromptFile)
	if strings.HasPrefix(strings.TrimSpace(t.JSONSchema), "~/") {
		t.JSONSchema = expandHomePath(t.JSONSchema)
	}
	return nil
}

// DeniedAction describes a tool or command auto-denied by headless `agy`.
type DeniedAction struct {
	Action      string `json:"action,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// RunResult is the structured output of one child execution.
type RunResult struct {
	ID             string         `json:"id,omitempty"`
	Role           string         `json:"role"`
	Model          string         `json:"model,omitempty"`
	Effort         string         `json:"effort,omitempty"`
	Attempted      []string       `json:"attemptedModels,omitempty"`
	FallbackUsed   bool           `json:"fallbackUsed"`
	ExitCode       int            `json:"exitCode"`
	DurationMs     int64          `json:"durationMs"`
	Output         string         `json:"output"`
	Stderr         string         `json:"stderr,omitempty"`
	Error          string         `json:"error,omitempty"`
	DeniedActions  []DeniedAction `json:"deniedActions,omitempty"`
	AllowedSurface []string       `json:"allowedSurfaces,omitempty"`
	ScratchDir     string         `json:"scratch_dir,omitempty"`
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

func marshalHeadlessSettingsJSON(tools []string) string {
	allow := make([]string, len(tools))
	for i, tool := range tools {
		allow[i] = "command(" + tool + ")"
	}
	payload := struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}{}
	payload.Permissions.Allow = allow
	b, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return string(b)
}

var (
	// Strictly matched to the child run_command allowlist in guard/destructive.go
	// (pureReadOnlyChildCmds + checked dev/test/inspection heads).
	baseChildHeadlessTools = []string{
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
	verifierHeadlessSettingsJSON = marshalHeadlessSettingsJSON(baseChildHeadlessTools)
	writerHeadlessSettingsJSON   = marshalHeadlessSettingsJSON(append(append([]string(nil), baseChildHeadlessTools...), "mkdir", "cp"))
)

const exploreCodegraphHeadlessSettingsJSON = `{"permissions":{"allow":["command(codegraph)"]}}`

func hasCodegraphDir(cwd string) bool {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		return false
	}
	expanded := expandHomePath(trimmed)
	info, err := os.Lstat(filepath.Join(expanded, ".codegraph"))
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

// ChildHeadlessSettingsJSON returns an ephemeral `--settings` JSON payload for
// headless writer and verifier roles, pre-allowing only the exact command heads
// permitted by `guard/destructive.go` so `--mode auto` does not silently
// auto-deny allowlisted tool calls. Read-only and unknown roles return "".
//
// Security boundary: OS-level `--sandbox` remains always-on for all child roles,
// and `gentle-odd`'s `PreToolUse` hook (`GENTLE_ODD_CHILD=1`) remains the
// authoritative guard for every child command and file edit (enforcing
// `Allowed edit surfaces`, read-only repo protection on `gentle-ai-verify`,
// destructive command blocking, and forbidding `git commit` / `git push`).
func ChildHeadlessSettingsJSON(role string) string {
	if WriterRoles[role] {
		return writerHeadlessSettingsJSON
	}
	if role == "gentle-ai-verify" {
		return verifierHeadlessSettingsJSON
	}
	return ""
}

// ChildHeadlessSettingsJSONForCwd returns the ephemeral `--settings` JSON
// payload for a role in the given working directory. For `gentle-ai-explore`
// when `cwd` contains a `.codegraph` directory, it returns a narrow allowlist
// permitting only `command(codegraph)` so read-only `codegraph explore` can
// execute under `--mode auto --sandbox`. All other read-only roles return "".
func ChildHeadlessSettingsJSONForCwd(role, cwd string) string {
	if role == "gentle-ai-explore" && hasCodegraphDir(cwd) {
		return exploreCodegraphHeadlessSettingsJSON
	}
	return ChildHeadlessSettingsJSON(role)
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
		if settings := ChildHeadlessSettingsJSONForCwd(spec.Role, spec.Cwd); settings != "" {
			args = append(args, "--mode", "auto", "--sandbox", "--settings", settings)
		} else {
			args = append(args, "--sandbox")
		}
	} else if WriterRoles[spec.Role] || spec.Role == "gentle-ai-verify" {
		args = append(args, "--mode", "auto", "--sandbox", "--settings", ChildHeadlessSettingsJSON(spec.Role))
	}
	return args
}

// --- Organic admission gates (gentle-pi bounded-writer-admission / verifier-admission parity) ---
//
// A line that starts with `Spec:` (optionally as a list item), names an
// `odd/tasks/<doc>.md` document, and names a task `T<n>` later on the same
// line. A mention inside prose does not start the line.
var featureDocumentTaskRe = regexp.MustCompile("(?m)^[ \t]*(?:[-*+][ \t]+)?Spec:[ \t]*`?(odd/tasks/[^\\s,`()]+\\.md)`?[^\\n]*?\\bT\\d+\\b")

// A `Risk:` declaration that starts a line (optionally as a list item) or a
// sentence, whose first entry is `item N` with N in 1-6. The `(?m)` flag makes
// `^` match at every line start, so a declaration on its own line (optionally
// indented or bulleted) after prose is admitted just like one at the prompt
// start or right after sentence punctuation. RE2 has no negative lookahead,
// so the trailing digit guard is checked after the match.
var highRiskItemRe = regexp.MustCompile("(?m)(?:^|[.!?][ \t]+)[ \t]*(?:[-*+][ \t]+)?Risk:[ \t]*item[ \t]+([1-6])")

func hasHighRiskItem(prompt string) bool {
	for _, loc := range highRiskItemRe.FindAllStringIndex(prompt, -1) {
		if loc[1] >= len(prompt) || prompt[loc[1]] < '0' || prompt[loc[1]] > '9' {
			return true
		}
	}
	return false
}

const (
	writerSpecRejection         = "organic mode: writers run only for a task of an existing ODD feature document — add a `Spec: odd/tasks/<existing>.md, T<n>` line to the prompt (the file must exist under odd/tasks/), or launch 2+ disjoint writers together via `agent run-parallel`"
	verifierSpecOrRiskRejection = "organic mode: an independent verifier runs only for a task of an existing ODD feature document (`Spec: odd/tasks/<existing>.md, T<n>`) or a declared high-risk item (`Risk: item N`, N=1-6, at the start of a line or sentence) — add one of those lines to the prompt and relaunch"
)

// featureDocumentExists reports whether rel resolves (symlink-safe) to a
// regular file under <cwd>/odd/tasks/. Any `..` escape or symlink out of the
// tasks directory fails closed.
func featureDocumentExists(cwd, rel string) bool {
	normalized := strings.ReplaceAll(rel, "\\", "/")
	if normalized == "" || strings.HasPrefix(normalized, "/") || strings.HasPrefix(normalized, "~") {
		return false
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return false
		}
	}
	if !strings.HasPrefix(normalized, "odd/tasks/") {
		return false
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(absCwd)
	if err != nil {
		return false
	}
	realTasks, err := filepath.EvalSymlinks(filepath.Join(realRoot, "odd", "tasks"))
	if err != nil {
		return false
	}
	target := filepath.Join(realRoot, filepath.FromSlash(normalized))
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false
	}
	relToTasks, err := filepath.Rel(realTasks, realTarget)
	if err != nil || relToTasks == ".." || strings.HasPrefix(relToTasks, ".."+string(filepath.Separator)) || filepath.IsAbs(relToTasks) {
		return false
	}
	info, err := os.Stat(realTarget)
	return err == nil && info.Mode().IsRegular()
}

// specAdmissionError checks the organic Spec gate against prompt. It returns
// nil when a line names an existing feature document; when a Spec line names
// a nonexistent document the error says so explicitly.
func specAdmissionError(cwd, prompt string) error {
	matches := featureDocumentTaskRe.FindAllStringSubmatch(prompt, -1)
	if len(matches) == 0 {
		return fmt.Errorf("%s: no supported `Spec: odd/tasks/<existing>.md, T<n>` line was found in the prompt", writerSpecRejection)
	}
	for _, m := range matches {
		if featureDocumentExists(cwd, m[1]) {
			return nil
		}
	}
	return fmt.Errorf("%s: the named feature document %s does not exist under odd/tasks/", writerSpecRejection, matches[0][1])
}

// checkOrganicAdmission enforces the organic gates for one task. parallelBatch
// is true when the task belongs to a run-parallel batch of >=2 disjoint
// writers (which admits writers without Spec:). In full-delegation mode every
// gate is exempt; verifier launches always need Spec: or Risk: in organic.
func checkOrganicAdmission(cwd string, spec TaskSpec, parallelBatch bool) error {
	isWriter := WriterRoles[spec.Role]
	isVerifier := spec.Role == "gentle-ai-verify"
	if !isWriter && !isVerifier {
		return nil
	}
	if profiles.ResolveEffectiveMode(cwd).Mode == profiles.ModeFullDelegation {
		return nil
	}
	if isVerifier {
		if hasHighRiskItem(spec.Prompt) {
			return nil
		}
		if specAdmissionError(cwd, spec.Prompt) == nil {
			return nil
		}
		return fmt.Errorf("%s: no supported `Spec: odd/tasks/<existing>.md, T<n>` or `Risk: item N` declaration was recognized in the prompt", verifierSpecOrRiskRejection)
	}
	if parallelBatch {
		return nil
	}
	return specAdmissionError(cwd, spec.Prompt)
}

func resolveDirOrGitTop(dir string) string {
	trimmed := expandHomePath(strings.TrimSpace(dir))
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	if top, err := gitutil.RunGit(cleaned, "rev-parse", "--show-toplevel"); err == nil && strings.TrimSpace(top) != "" {
		return strings.TrimSpace(top)
	}
	info, err := os.Stat(cleaned)
	if err != nil || !info.IsDir() {
		return ""
	}
	return cleaned
}

func normalizeCleanPath(p string) string {
	c := filepath.Clean(strings.TrimSpace(p))
	if abs, err := filepath.Abs(c); err == nil {
		c = abs
	}
	if eval, err := filepath.EvalSymlinks(c); err == nil {
		c = eval
	}
	return filepath.Clean(c)
}

func sameCleanPath(a, b string) bool {
	return normalizeCleanPath(a) == normalizeCleanPath(b)
}

func isPathInsideOrEqual(parent, child string) bool {
	normParent := normalizeCleanPath(parent)
	normChild := normalizeCleanPath(child)
	if normParent == normChild {
		return true
	}
	rel, err := filepath.Rel(normParent, normChild)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func resolveVerifierRepoRoot(cwd string) string {
	if !guard.IsTempSubdir(cwd) {
		return cwd
	}
	if envRoot := strings.TrimSpace(os.Getenv(EnvRepoRoot)); envRoot != "" {
		return envRoot
	}
	wd, err := os.Getwd()
	if err != nil || strings.TrimSpace(wd) == "" {
		return cwd
	}
	if !isPathInsideOrEqual(cwd, wd) {
		return wd // outside cwd (scratch launch); else keep cwd fail-closed
	}
	return cwd
}

func resolveTelemetryRepoRoot(cwd, telemetryCwd, repoRootEnv string) string {
	if strings.TrimSpace(telemetryCwd) != "" {
		if resolved := resolveDirOrGitTop(telemetryCwd); resolved != "" {
			return resolved
		}
	}
	if envDir := strings.TrimSpace(os.Getenv(EnvTelemetryCwd)); envDir != "" {
		if resolved := resolveDirOrGitTop(envDir); resolved != "" {
			return resolved
		}
	}
	if top, err := gitutil.RunGit(cwd, "rev-parse", "--show-toplevel"); err == nil && strings.TrimSpace(top) != "" {
		return strings.TrimSpace(top)
	}
	if strings.TrimSpace(repoRootEnv) != "" && !sameCleanPath(repoRootEnv, cwd) {
		if top, err := gitutil.RunGit(repoRootEnv, "rev-parse", "--show-toplevel"); err == nil && strings.TrimSpace(top) != "" {
			return strings.TrimSpace(top)
		}
	}
	return cwd
}

func stripEnvPrefixes(environ []string, keys ...string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			out = append(out, entry)
			continue
		}
		envKey := entry[:eq]
		stripped := false
		for _, k := range keys {
			if strings.EqualFold(envKey, k) {
				stripped = true
				break
			}
		}
		if !stripped {
			out = append(out, entry)
		}
	}
	return out
}

// resolveJSONSchemaArg validates spec.JSONSchema before spawning any child.
// Inline schemas (starting with `{`) are validated with json.Valid.
// Path-like schemas are resolved (expanding ~/ and relative to cwd) and checked
// to exist as a non-directory file.
func resolveJSONSchemaArg(cwd, rawSchema string) (string, error) {
	trimmed := strings.TrimSpace(rawSchema)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "{") {
		if !json.Valid([]byte(trimmed)) {
			return "", fmt.Errorf("invalid inline json_schema: malformed JSON")
		}
		return trimmed, nil
	}
	expanded := expandHomePath(trimmed)
	resolved := expanded
	if !filepath.IsAbs(resolved) && strings.TrimSpace(cwd) != "" {
		resolved = filepath.Join(cwd, resolved)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("json_schema file %q not accessible: %w", rawSchema, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("json_schema path %q is a directory, expected a JSON schema file", rawSchema)
	}
	return resolved, nil
}

func hasDisjointExternalRepoRoot(origCwd string, spec TaskSpec) bool {
	if !guard.IsTempSubdir(origCwd) {
		return false
	}
	for _, candidate := range []string{spec.TelemetryCwd, os.Getenv(EnvTelemetryCwd), os.Getenv(EnvRepoRoot)} {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		resolved := resolveDirOrGitTop(candidate)
		if resolved == "" {
			continue
		}
		if !isPathInsideOrEqual(resolved, origCwd) && !isPathInsideOrEqual(origCwd, resolved) {
			return true
		}
	}
	return false
}

func validateSafeTarRelPath(raw string, allowRootDot bool) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("invalid tar entry path %q", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("absolute tar entry path %q is forbidden", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path traversal tar entry %q is forbidden", raw)
		}
	}
	trimmed := strings.TrimSuffix(raw, "/")
	if trimmed == "" {
		if allowRootDot {
			return ".", nil
		}
		return "", fmt.Errorf("empty tar entry path %q", raw)
	}
	cleanRel := path.Clean(trimmed)
	if cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || path.IsAbs(cleanRel) {
		return "", fmt.Errorf("unsafe tar entry path %q", raw)
	}
	if cleanRel == "." && !allowRootDot {
		return "", fmt.Errorf("non-directory tar entry at root %q is forbidden", raw)
	}
	return cleanRel, nil
}

func ensureSafeParentDirs(destRoot, targetPath string) error {
	rel, err := filepath.Rel(destRoot, filepath.Dir(targetPath))
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %q escapes scratch root %q", targetPath, destRoot)
	}
	cur := destRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, lerr := os.Lstat(cur)
		if lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to traverse symlink directory %q", cur)
			}
			if !info.IsDir() {
				return fmt.Errorf("parent path %q is not a directory", cur)
			}
			continue
		}
		if !os.IsNotExist(lerr) {
			return lerr
		}
		if mkErr := os.Mkdir(cur, 0o755); mkErr != nil {
			return mkErr
		}
	}
	return nil
}

const maxSymlinkHops = 64

func isLexicallyInsideOrEqual(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func validateSafeSymlinkTarget(link, relPath string) error {
	if link == "" || strings.ContainsRune(link, '\x00') || strings.ContainsRune(link, '\\') ||
		strings.HasPrefix(link, "/") || filepath.IsAbs(link) {
		return fmt.Errorf("unsafe symlink target %q for %q", link, relPath)
	}
	return nil
}

// verifyExtractedSymlink resolves relSymlink component-by-component from canonical destRoot,
// following chained symlinks (including dangling targets) while rejecting symlink loops and escapes outside destRoot.
func verifyExtractedSymlink(destRoot, relSymlink string) error {
	cur := destRoot
	queue := strings.Split(filepath.ToSlash(relSymlink), "/")
	symlinksFollowed := 0

	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			if !isLexicallyInsideOrEqual(destRoot, cur) {
				return fmt.Errorf("symlink %q escapes scratch root", relSymlink)
			}
		default:
			next := filepath.Join(cur, seg)
			info, err := os.Lstat(next)
			if err != nil {
				if os.IsNotExist(err) {
					cur = next
					continue
				}
				return fmt.Errorf("verify symlink %q: %w", relSymlink, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				symlinksFollowed++
				if symlinksFollowed > maxSymlinkHops {
					return fmt.Errorf("symlink %q exceeds max resolution depth (possible symlink loop)", relSymlink)
				}
				link, rerr := os.Readlink(next)
				if rerr != nil {
					return fmt.Errorf("read symlink %q: %w", relSymlink, rerr)
				}
				if err := validateSafeSymlinkTarget(link, relSymlink); err != nil {
					return err
				}
				expanded := strings.Split(filepath.ToSlash(link), "/")
				queue = append(expanded, queue...)
				continue
			}
			cur = next
		}
	}
	if !isLexicallyInsideOrEqual(destRoot, cur) {
		return fmt.Errorf("symlink %q escapes scratch root", relSymlink)
	}
	return nil
}

// extractTarSafely extracts a tar stream into destDir without relying on external tar,
// failing closed on path traversal, absolute paths, symlink escapes, or traversing symlinks.
func extractTarSafely(r io.Reader, destDir string) error {
	destRoot, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	if eval, err := filepath.EvalSymlinks(destRoot); err == nil {
		destRoot = eval
	}
	destRoot = filepath.Clean(destRoot)

	var extractedSymlinks []string
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		cleanRel, err := validateSafeTarRelPath(hdr.Name, hdr.Typeflag == tar.TypeDir)
		if err != nil {
			return err
		}
		if cleanRel == "." {
			continue
		}
		targetPath := filepath.Join(destRoot, filepath.FromSlash(cleanRel))
		relToRoot, err := filepath.Rel(destRoot, targetPath)
		if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
			return fmt.Errorf("tar entry %q escapes scratch root", hdr.Name)
		}

		if err := ensureSafeParentDirs(destRoot, targetPath); err != nil {
			return err
		}
		if existing, lerr := os.Lstat(targetPath); lerr == nil && existing.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to overwrite symlink %q", cleanRel)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if info, lerr := os.Lstat(targetPath); lerr == nil {
				if !info.IsDir() {
					return fmt.Errorf("existing non-directory at %q blocks directory entry", cleanRel)
				}
				continue
			} else if !os.IsNotExist(lerr) {
				return lerr
			}
			mode := (fs.FileMode(hdr.Mode) & 0o777) | 0o700
			if err := os.Mkdir(targetPath, mode); err != nil {
				return err
			}

		case tar.TypeReg, tar.TypeRegA:
			mode := fs.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			mode |= 0o600
			f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}

		case tar.TypeSymlink:
			link := hdr.Linkname
			if err := validateSafeSymlinkTarget(link, cleanRel); err != nil {
				return err
			}
			resolved := path.Clean(path.Join(path.Dir(cleanRel), link))
			if resolved == ".." || strings.HasPrefix(resolved, "../") || path.IsAbs(resolved) {
				return fmt.Errorf("symlink %q -> %q escapes scratch root", cleanRel, link)
			}
			if err := os.Symlink(link, targetPath); err != nil {
				return err
			}
			extractedSymlinks = append(extractedSymlinks, cleanRel)

		case tar.TypeLink:
			cleanLink, err := validateSafeTarRelPath(hdr.Linkname, false)
			if err != nil {
				return fmt.Errorf("unsafe hardlink target %q: %w", hdr.Linkname, err)
			}
			linkTarget := filepath.Join(destRoot, filepath.FromSlash(cleanLink))
			if err := ensureSafeParentDirs(destRoot, linkTarget); err != nil {
				return err
			}
			info, lerr := os.Lstat(linkTarget)
			if lerr != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("hardlink target %q is missing or not a regular file", cleanLink)
			}
			if err := os.Link(linkTarget, targetPath); err != nil {
				return err
			}

		default:
			return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}
	for _, rel := range extractedSymlinks {
		if err := verifyExtractedSymlink(destRoot, rel); err != nil {
			for _, sym := range extractedSymlinks {
				_ = os.Remove(filepath.Join(destRoot, filepath.FromSlash(sym)))
			}
			return err
		}
	}
	return nil
}

func populateScratchFromGitHead(ctx context.Context, origRepoRoot, scratchDir string) error {
	archiveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(archiveCtx, "git", "-C", origRepoRoot, "archive", "--format=tar", "HEAD")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	extractErr := extractTarSafely(stdout, scratchDir)
	if extractErr != nil {
		cancel()
		_ = stdout.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return fmt.Errorf("extract git archive HEAD from %q: %w", origRepoRoot, extractErr)
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return fmt.Errorf("git archive HEAD in %q failed: %w (%s)", origRepoRoot, waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

var verifierScratchSkipDirs = map[string]bool{
	".git":              true,
	".next":             true,
	"dist":              true,
	"build":             true,
	"out":               true,
	"coverage":          true,
	".gentle-odd-cache": true,
	"node_modules":      true,
	"vendor":            true,
}

func resolveSafeOrigDir(canonOrigRoot, slashRel string) (string, bool) {
	if slashRel == "." {
		return canonOrigRoot, true
	}
	cur := canonOrigRoot
	for _, part := range strings.Split(slashRel, "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		evalComp, err := filepath.EvalSymlinks(cur)
		if err != nil {
			return "", false
		}
		evalComp = filepath.Clean(evalComp)
		if !isPathInsideOrEqual(canonOrigRoot, evalComp) || evalComp == canonOrigRoot {
			return "", false
		}
		info, err := os.Stat(evalComp)
		if err != nil || !info.IsDir() {
			return "", false
		}
	}
	return cur, true
}

type verifierScratchLinkCandidate struct {
	scratchPath string
	evalTarget  string
}

func collectScratchSymlinks(canonScratch string) ([]string, error) {
	var symlinks []string
	err := filepath.WalkDir(canonScratch, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(canonScratch, p)
		if err != nil {
			return err
		}
		symlinks = append(symlinks, filepath.ToSlash(rel))
		return nil
	})
	return symlinks, err
}

func traceSymlinkCandidateHits(canonScratch, relSymlink string, candidateSet, tainted map[string]bool) error {
	cur := canonScratch
	queue := strings.Split(filepath.ToSlash(relSymlink), "/")
	symlinksFollowed := 0

	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			if !isLexicallyInsideOrEqual(canonScratch, cur) {
				return nil
			}
		default:
			next := filepath.Clean(filepath.Join(cur, seg))
			if candidateSet[next] {
				tainted[next] = true
			}
			info, err := os.Lstat(next)
			if err != nil {
				if os.IsNotExist(err) {
					cur = next
					continue
				}
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				symlinksFollowed++
				if symlinksFollowed > maxSymlinkHops {
					return fmt.Errorf("symlink %q exceeds max resolution depth", relSymlink)
				}
				link, rerr := os.Readlink(next)
				if rerr != nil {
					return rerr
				}
				if err := validateSafeSymlinkTarget(link, relSymlink); err != nil {
					return nil
				}
				expanded := strings.Split(filepath.ToSlash(link), "/")
				queue = append(expanded, queue...)
				continue
			}
			cur = next
		}
	}
	return nil
}

func linkVerifierScratchSharedDirs(origRepoRoot, scratchDir string, dirNames ...string) error {
	if len(dirNames) == 0 {
		return nil
	}
	canonOrigRoot := normalizeCleanPath(origRepoRoot)
	canonScratch := normalizeCleanPath(scratchDir)

	preExistingSymlinks, err := collectScratchSymlinks(canonScratch)
	if err != nil {
		return err
	}

	var candidates []verifierScratchLinkCandidate
	err = filepath.WalkDir(canonScratch, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(canonScratch, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		depth := 0
		if slashRel != "." {
			if verifierScratchSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			depth = strings.Count(slashRel, "/") + 1
			if depth > 3 {
				return filepath.SkipDir
			}
		}

		if origDir, ok := resolveSafeOrigDir(canonOrigRoot, slashRel); ok {
			for _, dirName := range dirNames {
				scratchTarget := filepath.Clean(filepath.Join(p, dirName))
				if _, lerr := os.Lstat(scratchTarget); lerr == nil || !os.IsNotExist(lerr) {
					continue
				}
				origTarget := filepath.Join(origDir, dirName)
				if info, lerr := os.Lstat(origTarget); lerr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
					if evalTarget, eerr := filepath.EvalSymlinks(origTarget); eerr == nil {
						evalTarget = filepath.Clean(evalTarget)
						if isPathInsideOrEqual(canonOrigRoot, evalTarget) && evalTarget != canonOrigRoot {
							candidates = append(candidates, verifierScratchLinkCandidate{
								scratchPath: scratchTarget,
								evalTarget:  evalTarget,
							})
						}
					}
				}
			}
		}

		if depth >= 3 {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil || len(candidates) == 0 {
		return err
	}

	candidateSet := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		candidateSet[c.scratchPath] = true
	}
	tainted := make(map[string]bool)
	for _, relSym := range preExistingSymlinks {
		if traceErr := traceSymlinkCandidateHits(canonScratch, relSym, candidateSet, tainted); traceErr != nil {
			return traceErr
		}
	}

	var created []verifierScratchLinkCandidate
	for _, c := range candidates {
		if tainted[c.scratchPath] {
			continue
		}
		if symErr := os.Symlink(c.evalTarget, c.scratchPath); symErr != nil {
			return symErr
		}
		created = append(created, c)
	}

	// Defense-in-depth: remove any linked directory if a pre-existing symlink still resolves into origRepoRoot.
	for _, relSym := range preExistingSymlinks {
		evalTarget, eerr := filepath.EvalSymlinks(filepath.Join(canonScratch, filepath.FromSlash(relSym)))
		if eerr != nil {
			continue
		}
		evalTarget = filepath.Clean(evalTarget)
		if isPathInsideOrEqual(canonOrigRoot, evalTarget) {
			for _, c := range created {
				if isPathInsideOrEqual(c.evalTarget, evalTarget) {
					_ = os.Remove(c.scratchPath)
				}
			}
		}
	}
	return nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func prependVerifierScratchContext(prompt, scratchDir, origRepoRoot string) string {
	return prependVerifierScratchContextWithCleanup(prompt, scratchDir, origRepoRoot, false)
}

func prependVerifierScratchContextWithCleanup(prompt, scratchDir, origRepoRoot string, keepScratch bool) string {
	if strings.TrimSpace(scratchDir) == "" || strings.TrimSpace(origRepoRoot) == "" {
		return prompt
	}
	quotedScratch := shellSingleQuote(scratchDir)
	quotedRepoRoot := shellSingleQuote(origRepoRoot)
	cleanupLine := "- Scratch cleanup: `gentle-odd` automatically deletes this scratch directory on exit (do NOT run `rm -rf`); report `scratch_dir: <path> (auto-cleaned on exit)` rather than `(parent to remove)`."
	if keepScratch {
		cleanupLine = "- Scratch cleanup: `--keep-scratch` is active, so this scratch directory persists after exit; report `scratch_dir: <path> (parent to remove)` so the parent removes it."
	}
	notice := fmt.Sprintf(
		"## Runner-Provisioned Verifier Scratch Context\n"+
			"- Isolated scratch cwd: %s (exported from `git archive HEAD` — no `.git` dir; repo `node_modules` and untracked `vendor` dirs are symlink-bridged; package-manager caches point to a disposable temp dir).\n"+
			"%s\n"+
			"- Original repository root (`GENTLE_ODD_REPO_ROOT`): %s — use read-only `git -C %s diff|show|log|status` (pass the literal repository path directly rather than a `$...` shell variable, as the child guard blocks variable expansion in `-C`) instead of running `git status` inside scratch.\n"+
			"- For Go monorepos where `go.mod` is in `<subdir>`, run `go -C <subdir> test ./...` and `go -C <subdir> vet ./...` (`-C` before the subcommand; no `cd` or synthetic `go.work` needed).",
		quotedScratch, cleanupLine, quotedRepoRoot, quotedRepoRoot,
	)
	if strings.TrimSpace(prompt) == "" {
		return notice
	}
	return notice + "\n\n" + prompt
}

func prepareVerifierScratch(ctx context.Context, origCwd string, spec TaskSpec) (string, string, func(), error) {
	if spec.IsolateScratch && spec.Role != "gentle-ai-verify" {
		return "", "", nil, fmt.Errorf("--scratch / isolate_scratch is only supported for role gentle-ai-verify")
	}
	if spec.Role != "gentle-ai-verify" {
		return "", "", nil, nil
	}
	top, topErr := gitutil.RunGit(origCwd, "rev-parse", "--show-toplevel")
	top = strings.TrimSpace(top)
	hasHead := false
	if topErr == nil && top != "" {
		if _, headErr := gitutil.RunGit(top, "rev-parse", "--verify", "HEAD"); headErr == nil {
			hasHead = true
		}
	}
	if spec.IsolateScratch {
		if topErr != nil || top == "" {
			return "", "", nil, fmt.Errorf("--scratch requires a git repository working directory (got %q): %v", origCwd, topErr)
		}
		if !hasHead {
			return "", "", nil, fmt.Errorf("--scratch requires a valid HEAD commit in %q", top)
		}
	} else {
		if topErr != nil || top == "" || !hasHead {
			return "", "", nil, nil
		}
		if !isPathInsideOrEqual(top, origCwd) || hasDisjointExternalRepoRoot(origCwd, spec) {
			return "", "", nil, nil
		}
	}

	rawScratch, err := os.MkdirTemp("", "gentle-odd-verify-*")
	if err != nil {
		return "", "", nil, fmt.Errorf("create verifier scratch dir: %w", err)
	}
	scratchDir := rawScratch
	if eval, err := filepath.EvalSymlinks(rawScratch); err == nil {
		scratchDir = eval
	}
	if err := populateScratchFromGitHead(ctx, top, scratchDir); err != nil {
		_ = os.RemoveAll(scratchDir)
		return "", "", nil, err
	}
	if err := linkVerifierScratchSharedDirs(top, scratchDir, "node_modules", "vendor"); err != nil {
		_ = os.RemoveAll(scratchDir)
		return "", "", nil, err
	}
	cleanup := func() {}
	if !spec.KeepScratch {
		cleanup = func() { _ = os.RemoveAll(scratchDir) }
	}
	return scratchDir, top, cleanup, nil
}

var afterRetryAttemptUsageHook func()

// RunTask executes a single bounded child agent with fallback chain support.
func RunTask(ctx context.Context, spec TaskSpec) (RunResult, error) {
	return runTask(ctx, spec, false)
}

func runTask(ctx context.Context, spec TaskSpec, parallelBatch bool) (RunResult, error) {
	if currentDepth() >= 1 {
		return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: "child subagents cannot spawn nested subagents (max depth 1)"},
			fmt.Errorf("child subagents cannot spawn nested subagents")
	}
	if spec.Timeout < 0 || spec.TimeoutSec < 0 {
		err := fmt.Errorf("timeout must be >= 0")
		return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: err.Error()}, err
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
	cwd := expandHomePath(strings.TrimSpace(spec.Cwd))
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	absCwd, err := filepath.Abs(cwd)
	if err == nil {
		cwd = absCwd
	}

	resolvedSchema, err := resolveJSONSchemaArg(cwd, spec.JSONSchema)
	if err != nil {
		return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: err.Error()}, err
	}
	if resolvedSchema != "" {
		spec.JSONSchema = resolvedSchema
	}

	if err := checkOrganicAdmission(cwd, spec, parallelBatch); err != nil {
		return RunResult{ID: spec.ID, Role: spec.Role, ExitCode: 1, Error: err.Error()}, err
	}

	var validatedSurfaces []string
	if WriterRoles[spec.Role] {
		validatedSurfaces, err = guard.ValidateSurfaces(spec.Surfaces)
		if err != nil {
			err = wrapSurfaceValidationError(err, false)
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
	candidates = reorderModelsForCooldown(candidates, time.Now())

	timeout := spec.Timeout
	if timeout <= 0 {
		if spec.TimeoutSec > 0 {
			timeout = time.Duration(spec.TimeoutSec) * time.Second
		} else {
			timeout = DefaultTimeout
		}
	}

	surfacesJSON := "[]"
	if len(validatedSurfaces) > 0 {
		if b, mErr := json.Marshal(validatedSurfaces); mErr == nil {
			surfacesJSON = string(b)
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return RunResult{
			ID:             spec.ID,
			Role:           spec.Role,
			Model:          resolved.Model,
			Effort:         resolved.Effort,
			ExitCode:       1,
			Error:          ctxErr.Error(),
			AllowedSurface: validatedSurfaces,
		}, ctxErr
	}

	scratchDir, origRepoRoot, cleanupScratch, err := prepareVerifierScratch(ctx, cwd, spec)
	if err != nil {
		return RunResult{
			ID:             spec.ID,
			Role:           spec.Role,
			Model:          resolved.Model,
			Effort:         resolved.Effort,
			ExitCode:       1,
			Error:          err.Error(),
			AllowedSurface: validatedSurfaces,
		}, err
	}
	if cleanupScratch != nil {
		defer cleanupScratch()
	}
	cmdCwd := cwd
	if scratchDir != "" {
		cmdCwd = scratchDir
		spec.Cwd = scratchDir
		if origRepoRoot != "" {
			spec.Prompt = prependVerifierScratchContextWithCleanup(spec.Prompt, scratchDir, origRepoRoot, spec.KeepScratch)
		}
	}

	repoRootEnv := cmdCwd
	if spec.Role == "gentle-ai-verify" {
		if origRepoRoot != "" {
			repoRootEnv = origRepoRoot
		} else {
			repoRootEnv = resolveVerifierRepoRoot(cmdCwd)
		}
	}
	stripKeys := []string{
		telemetry.EnvSessionScope,
		telemetry.EnvAntigravityConversationID,
		"ANTIGRAVITY_ROOT_CONVERSATION_ID",
	}
	var cacheEnv []string
	if scratchDir != "" {
		rawCacheDir, mkErr := os.MkdirTemp("", "gentle-odd-verify-cache-*")
		if mkErr != nil {
			return RunResult{
				ID:             spec.ID,
				Role:           spec.Role,
				Model:          resolved.Model,
				Effort:         resolved.Effort,
				ExitCode:       1,
				Error:          fmt.Sprintf("create verifier cache dir: %v", mkErr),
				AllowedSurface: validatedSurfaces,
				ScratchDir:     scratchDir,
			}, mkErr
		}
		cacheDir := rawCacheDir
		if eval, evalErr := filepath.EvalSymlinks(rawCacheDir); evalErr == nil {
			cacheDir = eval
		}
		defer func() { _ = os.RemoveAll(cacheDir) }()
		stripKeys = append(stripKeys, "XDG_CACHE_HOME", "npm_config_cache", "YARN_CACHE_FOLDER", "CACHE_DIR", "PNPM_HOME")
		cacheEnv = append(cacheEnv,
			"XDG_CACHE_HOME="+cacheDir,
			"npm_config_cache="+filepath.Join(cacheDir, "npm"),
			"YARN_CACHE_FOLDER="+filepath.Join(cacheDir, "yarn"),
			"CACHE_DIR="+filepath.Join(cacheDir, "cache"),
			"PNPM_HOME="+filepath.Join(cacheDir, "pnpm"),
		)
	}
	childEnv := append(stripEnvPrefixes(os.Environ(), stripKeys...),
		EnvChild+"=1",
		EnvRole+"="+spec.Role,
		EnvRepoRoot+"="+repoRootEnv,
		EnvAllowedSurfaces+"="+surfacesJSON,
		EnvDepth+"="+strconv.Itoa(currentDepth()+1),
	)
	childEnv = append(childEnv, cacheEnv...)

	telemetryRoot := resolveTelemetryRepoRoot(cmdCwd, spec.TelemetryCwd, repoRootEnv)
	envSessionID := telemetry.ActiveSessionIDFromEnv()
	sessionID := envSessionID
	scopeID := telemetry.ActiveScopeIDFromEnv()
	if sessionID == "" && scopeID != "" {
		if convID, ok := telemetry.ResolveScopeConversation(scopeID, telemetryRoot); ok && convID != "" {
			sessionID = convID
		}
	}
	if scopeID != "" && envSessionID != "" {
		_ = telemetry.BindScope(scopeID, telemetryRoot, envSessionID)
	}
	agentRunID, _ := telemetry.StartAgentForSession(telemetryRoot, sessionID, spec.Role, resolved.Model, resolved.Effort)
	var lastAttemptUsageRecorded bool
	recordRetryAttemptUsage := func(model, rawOutput string) bool {
		u, ok := telemetry.ParseAgyUsageJSON([]byte(rawOutput))
		if !ok {
			return false
		}
		if u.InputTokens > 0 || u.OutputTokens > 0 || u.ThinkingTokens > 0 || u.CacheReadTokens > 0 || u.TotalTokens > 0 {
			_ = telemetry.RecordModelUsageForSession(telemetryRoot, sessionID, model, u)
			return true
		}
		return false
	}
	finishTelemetry := func(res RunResult, rawOutput string, runErr error) {
		var usagePtr *telemetry.TokenUsage
		if !lastAttemptUsageRecorded {
			usage, hasUsage := telemetry.ParseAgyUsageJSON([]byte(rawOutput))
			if hasUsage {
				usagePtr = &usage
			}
		}
		status := "done"
		if runErr != nil || res.ExitCode != 0 {
			status = "failed"
		}
		_ = telemetry.FinishAgentWithModelForSession(telemetryRoot, sessionID, agentRunID, status, res.Model, res.ExitCode, usagePtr)
	}

	var attempted []string
	var quotaFailedModels []string
	var lastResult RunResult
	var lastRawOutput string

	for idx, model := range candidates {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if lastResult.Role == "" {
				lastResult = RunResult{
					ID:             spec.ID,
					Role:           spec.Role,
					Model:          model,
					Effort:         resolved.Effort,
					ExitCode:       1,
					Error:          ctxErr.Error(),
					AllowedSurface: validatedSurfaces,
					ScratchDir:     scratchDir,
				}
			}
			finishTelemetry(lastResult, lastRawOutput, ctxErr)
			return lastResult, ctxErr
		}
		lastAttemptUsageRecorded = false
		attempted = append(attempted, model)
		specForArgs := spec
		if strings.TrimSpace(specForArgs.Cwd) == "" || cmdCwd != "" {
			specForArgs.Cwd = cmdCwd
		}
		args := BuildAgyArgs(specForArgs, model, resolved.Effort)

		runCtx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(runCtx, AgyBinary(), args...)
		cmd.Dir = cmdCwd
		cmd.Env = childEnv

		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		start := time.Now()
		runErr := cmd.Start()
		if runErr == nil {
			if cmd.Process != nil && agentRunID != "" {
				_ = telemetry.SetAgentPIDForSession(telemetryRoot, sessionID, agentRunID, cmd.Process.Pid)
			}
			runErr = cmd.Wait()
			// Replace the reaped child PID with the live runner PID before any inter-attempt
			// telemetry write so Prune -> reconcileDeadAgents does not prematurely mark a
			// retrying agent as "error". (telemetry.SetAgentPIDForSession rejects pid <= 0,
			// and os.Getpid() also lets reconciliation detect a SIGKILLed runner between attempts.)
			if cmd.Process != nil && agentRunID != "" {
				_ = telemetry.SetAgentPIDForSession(telemetryRoot, sessionID, agentRunID, os.Getpid())
			}
		}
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

		rawOutput := strings.TrimSpace(stdout.String())
		res := RunResult{
			ID:             spec.ID,
			Role:           spec.Role,
			Model:          model,
			Effort:         resolved.Effort,
			Attempted:      append([]string(nil), attempted...),
			FallbackUsed:   model != resolved.Model,
			ExitCode:       exitCode,
			DurationMs:     elapsed,
			Output:         rawOutput,
			Stderr:         strings.TrimSpace(stderr.String()),
			Error:          errMsg,
			AllowedSurface: validatedSurfaces,
			ScratchDir:     scratchDir,
		}
		parsed := parseAgyOutput(rawOutput)
		cleanupChildConversationWithProtected(spec, parsed, sessionID)
		if len(parsed.DeniedActions) > 0 {
			res.DeniedActions = parsed.DeniedActions
		}
		if unwrapped := strings.TrimSpace(parsed.Response); unwrapped != "" {
			if strings.TrimSpace(spec.JSONSchema) != "" {
				unwrapped = normalizeJSONSchemaResponse(unwrapped, spec.JSONSchema)
			}
			res.Output = unwrapped
		}
		lastResult = res
		lastRawOutput = rawOutput

		if runErr == nil {
			if failMsg := classifyHeadlessFailure(parsed); failMsg != "" {
				res.ExitCode = 1
				res.Error = failMsg
				lastResult = res
				failErr := fmt.Errorf("%s", failMsg)
				if len(parsed.DeniedActions) == 0 && idx+1 < len(candidates) && ctx.Err() == nil && isRetryableModelFailure(rawOutput, res.Stderr) {
					if isQuotaCooldownError(rawOutput, res.Stderr) {
						quotaFailedModels = append(quotaFailedModels, model)
					}
					lastAttemptUsageRecorded = recordRetryAttemptUsage(model, rawOutput)
					lastRawOutput = ""
					if afterRetryAttemptUsageHook != nil {
						afterRetryAttemptUsageHook()
					}
					continue
				}
				finishTelemetry(res, rawOutput, failErr)
				return res, failErr
			}
			recordModelCooldowns(quotaFailedModels, model, time.Now())
			if res.ExitCode == 0 && res.Error == "" {
				res.Stderr = ""
				res.AllowedSurface = nil
			}
			finishTelemetry(res, rawOutput, nil)
			return res, nil
		}
		if len(parsed.DeniedActions) == 0 && idx+1 < len(candidates) && ctx.Err() == nil && isRetryableModelFailure(res.Stderr, rawOutput, errMsg) {
			if isQuotaCooldownError(res.Stderr, rawOutput, errMsg) {
				quotaFailedModels = append(quotaFailedModels, model)
			}
			lastAttemptUsageRecorded = recordRetryAttemptUsage(model, rawOutput)
			lastRawOutput = ""
			if afterRetryAttemptUsageHook != nil {
				afterRetryAttemptUsageHook()
			}
			continue
		}
		finishTelemetry(res, rawOutput, runErr)
		return res, runErr
	}

	allFailedErr := fmt.Errorf("all model candidates failed for role %s", spec.Role)
	finishTelemetry(lastResult, lastRawOutput, allFailedErr)
	return lastResult, allFailedErr
}

type agyOutputEnvelope struct {
	Status         string         `json:"status"`
	Response       string         `json:"response"`
	DeniedActions  []DeniedAction `json:"denied_actions"`
	ConversationID string         `json:"conversation_id"`
	SessionID      string         `json:"session_id"`
}

var validConversationIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{7,127}$`)

func extractChildConversationID(parsed agyOutputEnvelope) string {
	if id := strings.TrimSpace(parsed.ConversationID); id != "" {
		return id
	}
	return strings.TrimSpace(parsed.SessionID)
}

func isSafeConversationID(convID string) bool {
	if !validConversationIDRe.MatchString(convID) {
		return false
	}
	if strings.ContainsAny(convID, `/\`) || strings.Contains(convID, "..") {
		return false
	}
	return filepath.Base(convID) == convID
}

func cleanupChildConversation(spec TaskSpec, parsed agyOutputEnvelope) {
	cleanupChildConversationWithProtected(spec, parsed)
}

func cleanupChildConversationWithProtected(spec TaskSpec, parsed agyOutputEnvelope, protectedConvIDs ...string) {
	if spec.KeepSession || strings.TrimSpace(os.Getenv(EnvKeepChildSessions)) == "1" {
		return
	}
	convID := extractChildConversationID(parsed)
	if !isSafeConversationID(convID) {
		return
	}
	if parentID := strings.TrimSpace(os.Getenv(telemetry.EnvAntigravityConversationID)); parentID != "" && convID == parentID {
		return
	}
	if rootID := strings.TrimSpace(os.Getenv("ANTIGRAVITY_ROOT_CONVERSATION_ID")); rootID != "" && convID == rootID {
		return
	}
	for _, protected := range protectedConvIDs {
		if id := strings.TrimSpace(protected); id != "" && convID == id {
			return
		}
	}
	cleanCtx, cancel := context.WithTimeout(context.Background(), childSessionCleanupTimeout)
	defer cancel()
	cmd := exec.CommandContext(cleanCtx, AgyBinary(), "conversations", "clean", "-y", convID)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return
	}
	cleanupChildBrainDir(convID)
}

func cleanupChildBrainDir(convID string) {
	if !isSafeConversationID(convID) {
		return
	}
	brainDir := strings.TrimSpace(telemetry.BrainDir())
	if brainDir == "" {
		return
	}
	conversationsDir := strings.TrimSpace(os.Getenv(EnvConversationsDir))
	if conversationsDir == "" {
		conversationsDir = filepath.Join(filepath.Dir(brainDir), "conversations")
	} else {
		conversationsDir = filepath.Clean(conversationsDir)
	}
	if !filepath.IsAbs(conversationsDir) {
		return
	}
	convInfo, err := os.Stat(conversationsDir)
	if err != nil || !convInfo.IsDir() {
		return
	}
	// Fail closed unless both .db and .pb are confirmed absent (ENOENT).
	for _, ext := range []string{".db", ".pb"} {
		convFile := filepath.Join(conversationsDir, convID+ext)
		if _, err := os.Lstat(convFile); !os.IsNotExist(err) {
			return
		}
	}
	realBrainDir, err := filepath.EvalSymlinks(brainDir)
	if err != nil {
		return
	}
	target := filepath.Join(realBrainDir, convID)
	rel, err := filepath.Rel(realBrainDir, target)
	if err != nil || rel != convID || filepath.Dir(target) != filepath.Clean(realBrainDir) {
		return
	}
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	_ = os.RemoveAll(target)
}

func isAgyEnvelope(env agyOutputEnvelope) bool {
	return env.Status != "" ||
		env.Response != "" ||
		len(env.DeniedActions) > 0 ||
		env.ConversationID != "" ||
		env.SessionID != ""
}

func parseAgyOutput(raw string) agyOutputEnvelope {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return agyOutputEnvelope{}
	}
	var env agyOutputEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil {
		if isAgyEnvelope(env) {
			return env
		}
		return agyOutputEnvelope{}
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || line[0] != '{' {
			continue
		}
		var lineEnv agyOutputEnvelope
		if err := json.Unmarshal([]byte(line), &lineEnv); err == nil && isAgyEnvelope(lineEnv) {
			return lineEnv
		}
	}
	return agyOutputEnvelope{}
}

type jsonSchemaSegment struct {
	raw    string
	fenced bool
	val    any
}

// normalizeJSONSchemaResponse normalizes `agy -p --json-schema` responses that
// concatenate the model's raw (optionally ```json-fenced) output and the
// schema-validated JSON object, failing closed (returning trimmed raw unchanged)
// on non-JSON text or conflicting payloads.
func normalizeJSONSchemaResponse(raw, schemaSpec string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	clean := strings.TrimSpace(strings.TrimPrefix(trimmed, "\xef\xbb\xbf"))
	if clean == "" {
		return trimmed
	}
	if json.Valid([]byte(clean)) {
		return clean
	}
	segments, ok := parseJSONSchemaSegments(clean)
	if !ok || len(segments) == 0 {
		if rescued, rescuedOK := rescueTrailingSchemaJSONObject(clean, schemaSpec); rescuedOK {
			return rescued
		}
		return trimmed
	}
	if len(segments) == 1 {
		return segments[0].raw
	}
	if canonical, unambiguous := unifyJSONSchemaSegments(segments, schemaSpec); unambiguous {
		return canonical
	}
	return trimmed
}

// rescueTrailingSchemaJSONObject recovers the final schema-validated JSON
// object when agy concatenates a malformed raw/fenced model JSON draft on
// earlier lines with a valid schema-satisfying JSON object on the final line.
func rescueTrailingSchemaJSONObject(trimmed, schemaPath string) (string, bool) {
	trimmed = strings.TrimSpace(trimmed)
	lastIdx := strings.LastIndex(trimmed, "\n")
	if lastIdx <= 0 {
		return "", false
	}
	prefix := strings.TrimSpace(trimmed[:lastIdx])
	finalLine := strings.TrimSpace(trimmed[lastIdx+1:])
	if prefix == "" || finalLine == "" {
		return "", false
	}

	if !strings.HasPrefix(finalLine, "{") {
		return "", false
	}
	var finalObj map[string]any
	if err := json.Unmarshal([]byte(finalLine), &finalObj); err != nil || finalObj == nil {
		return "", false
	}

	if !isMalformedJSONDraftPrefix(prefix) {
		return "", false
	}

	required := parseJSONSchemaRequired(schemaPath)
	if len(required) > 0 {
		if !objectHasAllKeys(finalObj, required) {
			return "", false
		}
	} else if !isWrappedReviewResult(finalObj) {
		return "", false
	}

	return finalLine, true
}

func isMalformedJSONDraftPrefix(prefix string) bool {
	candidate := strings.TrimSpace(prefix)
	if strings.HasPrefix(candidate, "```") {
		inner, ok := stripJSONDraftFence(candidate)
		if !ok {
			return false
		}
		candidate = inner
	} else if !strings.HasPrefix(candidate, "{") {
		return false
	}

	// Never rescue when the prefix itself is a valid JSON object (e.g. conflicting payloads).
	var obj map[string]any
	if err := json.Unmarshal([]byte(candidate), &obj); err == nil && obj != nil {
		return false
	}

	for _, line := range strings.Split(candidate, "\n") {
		trimmedLine := strings.TrimSpace(line)
		if len(trimmedLine) >= 6 && strings.EqualFold(trimmedLine[:6], "error:") {
			return false
		}
	}

	// Allow trailing stray JSON closing brackets/braces (e.g. `]}}`) after a
	// decoded prefix, while rejecting trailing prose or error messages.
	if _, end, ok := decodeFirstJSONValue(candidate); ok {
		rem := strings.TrimSpace(candidate[end:])
		if rem == "" {
			return false
		}
		for _, r := range rem {
			switch r {
			case '}', ']', ' ', '\t', '\n', '\r':
			default:
				return false
			}
		}
	}

	return true
}

func stripJSONDraftFence(prefix string) (string, bool) {
	if !strings.HasPrefix(prefix, "```") {
		return "", false
	}
	rest := prefix[3:]
	var body string
	if nl := strings.IndexByte(rest, '\n'); nl != -1 {
		tag := strings.TrimSpace(strings.TrimSuffix(rest[:nl], "\r"))
		if tag != "" && !strings.EqualFold(tag, "json") {
			return "", false
		}
		body = strings.TrimSpace(rest[nl+1:])
	} else {
		trimmedLeft := strings.TrimLeft(rest, " \t")
		if len(trimmedLeft) >= 4 && strings.EqualFold(trimmedLeft[:4], "json") &&
			(len(trimmedLeft) == 4 || trimmedLeft[4] == ' ' || trimmedLeft[4] == '\t' || trimmedLeft[4] == '{') {
			body = strings.TrimSpace(trimmedLeft[4:])
		} else if strings.HasPrefix(trimmedLeft, "{") {
			body = trimmedLeft
		} else {
			return "", false
		}
	}

	if !strings.HasPrefix(body, "{") {
		return "", false
	}
	if strings.HasSuffix(body, "```") {
		body = strings.TrimSpace(strings.TrimSuffix(body, "```"))
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "```" {
			return "", false
		}
	}
	if !strings.HasPrefix(body, "{") {
		return "", false
	}
	return body, true
}

func isWrappedReviewResult(m map[string]any) bool {
	if m == nil {
		return false
	}
	rr, ok := m["review_result"].(map[string]any)
	if !ok || rr == nil {
		return false
	}
	lrs, ok := rr["lens_results"].([]any)
	return ok && lrs != nil
}

func parseJSONSchemaSegments(s string) ([]jsonSchemaSegment, bool) {
	var segments []jsonSchemaSegment
	pos := 0
	for pos < len(s) {
		for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n' || s[pos] == '\r') {
			pos++
		}
		if pos >= len(s) {
			break
		}
		if strings.HasPrefix(s[pos:], "```") {
			seg, nextPos, ok := parseFencedJSONSegment(s, pos)
			if !ok {
				return nil, false
			}
			segments = append(segments, seg)
			pos = nextPos
			continue
		}
		if s[pos] != '{' && s[pos] != '[' {
			return nil, false
		}
		val, endOffset, ok := decodeFirstJSONValue(s[pos:])
		if !ok {
			return nil, false
		}
		segRaw := strings.TrimSpace(s[pos : pos+endOffset])
		segments = append(segments, jsonSchemaSegment{
			raw:    segRaw,
			fenced: false,
			val:    val,
		})
		pos += endOffset
	}
	return segments, len(segments) > 0
}

func parseFencedJSONSegment(s string, start int) (jsonSchemaSegment, int, bool) {
	if !strings.HasPrefix(s[start:], "```") {
		return jsonSchemaSegment{}, 0, false
	}
	rest := s[start+3:]
	bodyStartOffset := 0

	if nl := strings.IndexByte(rest, '\n'); nl != -1 {
		firstLine := strings.TrimSuffix(rest[:nl], "\r")
		tag := strings.TrimSpace(firstLine)
		if tag == "" || strings.EqualFold(tag, "json") {
			bodyStartOffset = nl + 1
		}
	}
	if bodyStartOffset == 0 {
		trimmedLeft := strings.TrimLeft(rest, " \t")
		consumed := len(rest) - len(trimmedLeft)
		if len(trimmedLeft) >= 4 && strings.EqualFold(trimmedLeft[:4], "json") &&
			(len(trimmedLeft) == 4 || trimmedLeft[4] == ' ' || trimmedLeft[4] == '\t' || trimmedLeft[4] == '{' || trimmedLeft[4] == '[') {
			afterTag := strings.TrimLeft(trimmedLeft[4:], " \t")
			consumed += len(trimmedLeft) - len(afterTag)
		}
		bodyStartOffset = consumed
	}

	body := rest[bodyStartOffset:]
	bodyTrimLeft := strings.TrimLeft(body, " \t\r\n")
	wsBeforeJSON := len(body) - len(bodyTrimLeft)
	if bodyTrimLeft == "" || (bodyTrimLeft[0] != '{' && bodyTrimLeft[0] != '[') {
		return jsonSchemaSegment{}, 0, false
	}

	val, endOffset, ok := decodeFirstJSONValue(bodyTrimLeft)
	if !ok {
		return jsonSchemaSegment{}, 0, false
	}
	segRaw := strings.TrimSpace(bodyTrimLeft[:endOffset])
	afterJSON := bodyTrimLeft[endOffset:]
	afterWS := strings.TrimLeft(afterJSON, " \t\r\n")
	wsAfterJSON := len(afterJSON) - len(afterWS)
	if !strings.HasPrefix(afterWS, "```") {
		return jsonSchemaSegment{}, 0, false
	}
	afterClosing := afterWS[3:]
	lineEnd := len(afterClosing)
	for i := 0; i < len(afterClosing); i++ {
		c := afterClosing[i]
		if c == '\n' {
			lineEnd = i + 1
			break
		}
		if c != ' ' && c != '\t' && c != '\r' {
			return jsonSchemaSegment{}, 0, false
		}
	}
	nextPos := start + 3 + bodyStartOffset + wsBeforeJSON + endOffset + wsAfterJSON + 3 + lineEnd
	return jsonSchemaSegment{
		raw:    segRaw,
		fenced: true,
		val:    val,
	}, nextPos, true
}

func decodeFirstJSONValue(s string) (any, int, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, 0, false
	}
	end := int(dec.InputOffset())
	if end <= 0 || end > len(s) {
		return nil, 0, false
	}
	return val, end, true
}

func unifyJSONSchemaSegments(segments []jsonSchemaSegment, schemaSpec string) (string, bool) {
	last := segments[len(segments)-1]
	allEqual := true
	for _, seg := range segments[:len(segments)-1] {
		if !reflect.DeepEqual(seg.val, last.val) {
			allEqual = false
			break
		}
	}
	if allEqual {
		return last.raw, true
	}

	lastMap, ok := last.val.(map[string]any)
	if !ok {
		return "", false
	}

	if lrMap, isWrapped := extractSingleCompactV2LensResult(lastMap); isWrapped && isSingleLensReviewResult(lastMap) {
		allMatch := true
		for _, seg := range segments[:len(segments)-1] {
			if reflect.DeepEqual(seg.val, last.val) || isEquivalentUnwrappedLensMap(seg.val, lrMap) {
				continue
			}
			allMatch = false
			break
		}
		if allMatch {
			return last.raw, true
		}
	}

	required := parseJSONSchemaRequired(schemaSpec)
	if len(required) == 1 && !last.fenced && objectHasAllKeys(lastMap, required) {
		wrapKey := required[0]
		allMatch := true
		for _, seg := range segments[:len(segments)-1] {
			if reflect.DeepEqual(seg.val, last.val) {
				continue
			}
			segMap, isObj := seg.val.(map[string]any)
			if seg.fenced && isObj && !objectHasAllKeys(segMap, required) && reflect.DeepEqual(seg.val, lastMap[wrapKey]) {
				continue
			}
			allMatch = false
			break
		}
		if allMatch {
			return last.raw, true
		}
	}

	requiresReviewResult := len(required) == 0 || containsString(required, "review_result")
	lastConforms := false
	if len(required) > 0 {
		lastConforms = objectHasAllKeys(lastMap, required)
		if lastConforms && requiresReviewResult {
			lastConforms = isSingleLensReviewResult(lastMap)
		}
	} else {
		lastConforms = isSingleLensReviewResult(lastMap)
	}
	if lastConforms {
		allDraftPrefixes := true
		for _, seg := range segments[:len(segments)-1] {
			if !isNonSchemaDraftPrefix(seg.val, lastMap, required) {
				allDraftPrefixes = false
				break
			}
		}
		if allDraftPrefixes {
			return last.raw, true
		}
	}

	return "", false
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func isSingleLensReviewResult(m map[string]any) bool {
	lr, ok := extractSingleCompactV2LensResult(m)
	if !ok || len(lr) == 0 {
		return false
	}
	for k := range lr {
		if k != "lens" && k != "findings" && k != "evidence" {
			return false
		}
	}
	lens, ok := lr["lens"].(string)
	if !ok || strings.TrimSpace(lens) == "" {
		return false
	}
	findings, ok := lr["findings"].([]any)
	if !ok || findings == nil {
		return false
	}
	if len(findings) > 0 {
		return true
	}
	ev, ok := lr["evidence"].([]any)
	return ok && len(ev) > 0
}

func isEmptyLensStubMap(m map[string]any) bool {
	if m == nil {
		return false
	}
	for k := range m {
		if k != "lens" && k != "findings" && k != "evidence" {
			return false
		}
	}
	if rawLens, hasLens := m["lens"]; hasLens && rawLens != nil {
		lensStr, isStr := rawLens.(string)
		if !isStr || strings.TrimSpace(lensStr) != "" {
			return false
		}
	}
	if rawFindings, hasFindings := m["findings"]; hasFindings && rawFindings != nil {
		findings, isSlice := rawFindings.([]any)
		if !isSlice || len(findings) != 0 {
			return false
		}
	}
	if rawEv, hasEv := m["evidence"]; hasEv && rawEv != nil {
		ev, isSlice := rawEv.([]any)
		if !isSlice || len(ev) != 0 {
			return false
		}
	}
	return true
}

func isReservedReviewKey(k string) bool {
	switch k {
	case "review_result", "lens_results", "inspection", "lens", "findings", "evidence":
		return true
	default:
		return false
	}
}

func isWrappedEmptyReviewResultDraft(m map[string]any) bool {
	if len(m) != 1 {
		return false
	}
	rawRR, hasRR := m["review_result"]
	if !hasRR {
		return false
	}
	if rawRR == nil {
		return true
	}
	rr, ok := rawRR.(map[string]any)
	if !ok {
		return false
	}
	if len(rr) == 0 {
		return true
	}
	if len(rr) != 1 {
		return false
	}
	rawLRs, hasLRs := rr["lens_results"]
	if !hasLRs {
		return false
	}
	if rawLRs == nil {
		return true
	}
	lrs, ok := rawLRs.([]any)
	if !ok {
		return false
	}
	for _, item := range lrs {
		lr, ok := item.(map[string]any)
		if !ok || !isEmptyLensStubMap(lr) {
			return false
		}
	}
	return true
}

func isNonSchemaDraftPrefix(segVal any, lastMap map[string]any, required []string) bool {
	segMap, ok := segVal.(map[string]any)
	if !ok || segMap == nil {
		return false
	}
	requiresReviewResult := len(required) == 0 || containsString(required, "review_result")
	if requiresReviewResult {
		return isSingleLensReviewResult(lastMap) &&
			(isWrappedEmptyReviewResultDraft(segMap) || isEmptyLensStubMap(segMap))
	}
	for k := range segMap {
		if isReservedReviewKey(k) || containsString(required, k) {
			return false
		}
		if _, exists := lastMap[k]; exists {
			return false
		}
	}
	for _, val := range lastMap {
		if lastInner, isObj := val.(map[string]any); isObj {
			for k := range segMap {
				if _, exists := lastInner[k]; exists {
					return false
				}
			}
		}
	}
	return true
}

func wrapSurfaceValidationError(err error, parallelSpec bool) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "must not be empty") || strings.Contains(msg, "at least one valid entry") {
		if parallelSpec {
			return fmt.Errorf("%w (pass one or more --surface <repo-relative-path> flags or set \"surfaces\" in the parallel spec task)", err)
		}
		return fmt.Errorf("%w (pass one or more --surface <repo-relative-path> flags)", err)
	}
	return err
}

func extractSingleCompactV2LensResult(m map[string]any) (map[string]any, bool) {
	if len(m) != 1 {
		return nil, false
	}
	rr, ok := m["review_result"].(map[string]any)
	if !ok || len(rr) != 1 {
		return nil, false
	}
	lrs, ok := rr["lens_results"].([]any)
	if !ok || len(lrs) != 1 {
		return nil, false
	}
	lr, ok := lrs[0].(map[string]any)
	if !ok {
		return nil, false
	}
	return lr, true
}

func isEquivalentUnwrappedLensMap(val any, lr map[string]any) bool {
	u, ok := val.(map[string]any)
	if !ok || len(u) == 0 {
		return false
	}
	for k := range u {
		if k != "lens" && k != "findings" && k != "evidence" {
			return false
		}
	}
	findings, hasFindings := u["findings"]
	if !hasFindings || !reflect.DeepEqual(findings, lr["findings"]) {
		return false
	}
	if uLens, hasLens := u["lens"]; hasLens && !reflect.DeepEqual(uLens, lr["lens"]) {
		return false
	}
	lrEv, hasLrEv := lr["evidence"]
	if uEv, hasEv := u["evidence"]; hasEv {
		if uEv == nil {
			if !hasLrEv || lrEv == nil {
				return true
			}
			arr, ok := lrEv.([]any)
			return ok && len(arr) == 0
		}
		return hasLrEv && reflect.DeepEqual(uEv, lrEv)
	}
	if !hasLrEv || lrEv == nil {
		return true
	}
	arr, ok := lrEv.([]any)
	return ok && len(arr) == 0
}

func parseJSONSchemaRequired(schemaSpec string) []string {
	trimmed := strings.TrimSpace(schemaSpec)
	if trimmed == "" {
		return nil
	}
	var data []byte
	if strings.HasPrefix(trimmed, "{") {
		data = []byte(trimmed)
	} else {
		readData, err := os.ReadFile(expandHomePath(trimmed))
		if err != nil {
			return nil
		}
		data = readData
	}
	var parsed struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil
	}
	return parsed.Required
}

func objectHasAllKeys(m map[string]any, keys []string) bool {
	if len(keys) == 0 || m == nil {
		return false
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

func formatDeniedActions(actions []DeniedAction) string {
	if len(actions) == 0 {
		return ""
	}
	parts := make([]string, 0, len(actions))
	for _, d := range actions {
		act := strings.TrimSpace(cliout.SanitizeText(d.Action))
		disp := strings.TrimSpace(cliout.SanitizeText(d.DisplayName))
		switch {
		case act != "" && disp != "":
			parts = append(parts, act+": "+disp)
		case act != "":
			parts = append(parts, act)
		case disp != "":
			parts = append(parts, disp)
		default:
			parts = append(parts, "unknown")
		}
	}
	return strings.Join(parts, ", ")
}

func classifyHeadlessFailure(parsed agyOutputEnvelope) string {
	if strings.TrimSpace(parsed.Response) != "" {
		return ""
	}
	if len(parsed.DeniedActions) > 0 {
		return fmt.Sprintf("headless agy permission auto-denied (%s) with empty response", formatDeniedActions(parsed.DeniedActions))
	}
	status := strings.TrimSpace(cliout.SanitizeText(parsed.Status))
	if strings.EqualFold(status, "ERROR") || strings.EqualFold(status, "FAILED") {
		return fmt.Sprintf("headless agy returned status %s with empty response", status)
	}
	return ""
}

func isRetryableModelFailure(parts ...string) bool {
	lower := strings.ToLower(strings.Join(parts, "\n"))
	triggers := []string{
		"quota", "rate limit", "rate_limit", "too many requests", "429", "resource_exhausted",
		"overloaded", "503", "capacity", "model not available", "temporarily unavailable",
	}
	for _, t := range triggers {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

// countWriters reports how many specs are writer roles.
func countWriters(specs []TaskSpec) int {
	n := 0
	for _, s := range specs {
		if WriterRoles[s.Role] {
			n++
		}
	}
	return n
}

func parallelTaskLabel(idx int, spec TaskSpec) string {
	if spec.ID != "" {
		return spec.ID
	}
	return fmt.Sprintf("task-%d", idx)
}

// ValidateParallelSpecs checks preflight invariants before spawning any parallel children,
// including strict disjointness of Allowed edit surfaces across writer tasks,
// preflight JSONSchema validation, and the organic admission gates (a batch of >=2 disjoint
// writers is admitted without Spec:; a single writer or a verifier still needs Spec:/Risk:).
func ValidateParallelSpecs(specs []TaskSpec) error {
	if len(specs) == 0 {
		return fmt.Errorf("parallel spec list must not be empty")
	}
	parallelBatch := countWriters(specs) >= 2
	for i, s := range specs {
		if s.Timeout < 0 || s.TimeoutSec < 0 {
			return fmt.Errorf("task %s (%s): timeout must be >= 0", parallelTaskLabel(i, s), s.Role)
		}
		cwd := expandHomePath(strings.TrimSpace(s.Cwd))
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		if absCwd, err := filepath.Abs(cwd); err == nil {
			cwd = absCwd
		}
		if _, err := resolveJSONSchemaArg(cwd, s.JSONSchema); err != nil {
			return fmt.Errorf("task %s (%s): %w", parallelTaskLabel(i, s), s.Role, err)
		}
		// PromptFile tasks resolve their prompt before the gate, mirroring RunTask.
		prompt := s.Prompt
		if strings.TrimSpace(prompt) == "" && strings.TrimSpace(s.PromptFile) != "" {
			data, err := os.ReadFile(expandHomePath(s.PromptFile))
			if err != nil {
				return fmt.Errorf("task %s (%s): read prompt file %q: %w", parallelTaskLabel(i, s), s.Role, s.PromptFile, err)
			}
			prompt = string(data)
		}
		gated := s
		gated.Prompt = prompt
		if err := checkOrganicAdmission(cwd, gated, parallelBatch); err != nil {
			return fmt.Errorf("task %s (%s): %w", parallelTaskLabel(i, s), s.Role, err)
		}
	}
	type writerInfo struct {
		label    string
		surfaces []string
	}
	var writers []writerInfo
	for i, s := range specs {
		if s.Timeout < 0 || s.TimeoutSec < 0 {
			return fmt.Errorf("task %s (%s): timeout must be >= 0", parallelTaskLabel(i, s), s.Role)
		}
		if WriterRoles[s.Role] {
			validated, err := guard.ValidateSurfaces(s.Surfaces)
			if err != nil {
				return fmt.Errorf("task %d (%s): %w", i, s.Role, wrapSurfaceValidationError(err, true))
			}
			writers = append(writers, writerInfo{label: parallelTaskLabel(i, s), surfaces: validated})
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

func parseParallelSpecData(data []byte, cliDefaults ParallelDefaults) ([]TaskSpec, error) {
	if cliDefaults.TimeoutSec < 0 {
		return nil, fmt.Errorf("--timeout must be >= 0")
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("parse spec file: empty JSON")
	}

	var specs []TaskSpec
	var fileSpec ParallelSpecFile

	switch trimmed[0] {
	case '[':
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if err := dec.Decode(&specs); err != nil {
			return nil, fmt.Errorf("parse spec file: %w", err)
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parse spec file: unexpected trailing JSON data")
		}
		if len(specs) == 0 {
			return nil, fmt.Errorf("parallel spec list must not be empty")
		}

	case '{':
		var raw struct {
			Cwd               string     `json:"cwd"`
			TelemetryCwd      string     `json:"telemetry_cwd"`
			TelemetryCwdCamel string     `json:"telemetryCwd"`
			TimeoutSec        int        `json:"timeout_seconds"`
			TimeoutSecCamel   int        `json:"timeoutSeconds"`
			Tasks             []TaskSpec `json:"tasks"`
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("parse spec file: %w", err)
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parse spec file: unexpected trailing JSON data")
		}
		if raw.TimeoutSec < 0 || raw.TimeoutSecCamel < 0 {
			return nil, fmt.Errorf("parse spec file: timeoutSeconds must be >= 0")
		}
		fileSpec = ParallelSpecFile{
			Cwd:          expandHomePath(strings.TrimSpace(raw.Cwd)),
			TelemetryCwd: expandHomePath(strings.TrimSpace(raw.TelemetryCwd)),
			TimeoutSec:   raw.TimeoutSec,
			Tasks:        raw.Tasks,
		}
		if fileSpec.TelemetryCwd == "" && strings.TrimSpace(raw.TelemetryCwdCamel) != "" {
			fileSpec.TelemetryCwd = expandHomePath(strings.TrimSpace(raw.TelemetryCwdCamel))
		}
		if fileSpec.TimeoutSec == 0 && raw.TimeoutSecCamel > 0 {
			fileSpec.TimeoutSec = raw.TimeoutSecCamel
		}
		if len(fileSpec.Tasks) == 0 {
			return nil, fmt.Errorf("parse spec file: tasks must not be empty")
		}
		specs = fileSpec.Tasks

	default:
		return nil, fmt.Errorf("parse spec file: expected JSON array []TaskSpec or object {cwd, tasks}")
	}

	defaultCwd := fileSpec.Cwd
	if defaultCwd == "" {
		defaultCwd = expandHomePath(strings.TrimSpace(cliDefaults.Cwd))
	}
	if defaultCwd == "" {
		defaultCwd, _ = os.Getwd()
	}

	defaultTelemetryCwd := fileSpec.TelemetryCwd
	if defaultTelemetryCwd == "" {
		defaultTelemetryCwd = expandHomePath(strings.TrimSpace(cliDefaults.TelemetryCwd))
	}

	defaultTimeoutSec := fileSpec.TimeoutSec
	if defaultTimeoutSec <= 0 {
		defaultTimeoutSec = cliDefaults.TimeoutSec
	}
	if defaultTimeoutSec <= 0 {
		defaultTimeoutSec = DefaultTimeoutSec
	}

	for i := range specs {
		if specs[i].TimeoutSec < 0 {
			return nil, fmt.Errorf("task %s (%s): timeoutSeconds must be >= 0", parallelTaskLabel(i, specs[i]), specs[i].Role)
		}
		if strings.TrimSpace(specs[i].Cwd) == "" {
			specs[i].Cwd = defaultCwd
		} else {
			specs[i].Cwd = expandHomePath(specs[i].Cwd)
		}
		if strings.TrimSpace(specs[i].TelemetryCwd) == "" {
			specs[i].TelemetryCwd = defaultTelemetryCwd
		} else {
			specs[i].TelemetryCwd = expandHomePath(specs[i].TelemetryCwd)
		}
		if specs[i].Timeout <= 0 && specs[i].TimeoutSec <= 0 {
			specs[i].TimeoutSec = defaultTimeoutSec
		}
		if cliDefaults.KeepSession {
			specs[i].KeepSession = true
		}
	}
	return specs, nil
}

// RunParallel executes multiple TaskSpecs concurrently with bounded concurrency.
func RunParallel(ctx context.Context, specs []TaskSpec, maxConcurrency int) ([]RunResult, error) {
	if err := ValidateParallelSpecs(specs); err != nil {
		return nil, err
	}
	parallelBatch := countWriters(specs) >= 2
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

			res, err := runTask(ctx, task, parallelBatch)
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

func parseFlagSet(fs *flag.FlagSet, args []string) (bool, error) {
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return true, nil
	}
	return false, err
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
		fs := flag.NewFlagSet("agent roles", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "workspace directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		if pretty {
			printAgentRoles(*cwd)
			return nil
		}
		out := make([]map[string]any, 0, len(profiles.ValidRoles))
		for _, r := range profiles.ValidRoles {
			out = append(out, map[string]any{"role": r, "kind": roleKind(r)})
		}
		return encodeJSON(out)

	case "run":
		fs := flag.NewFlagSet("agent run", flag.ContinueOnError)
		role := fs.String("role", "", "agent role")
		cwd := fs.String("cwd", "", "workspace directory")
		telemetryCwd := fs.String("telemetry-cwd", "", "override repo directory for live sidebar/usage telemetry (e.g. when running gentle-ai-verify in a temp scratch)")
		prompt := fs.String("prompt", "", "inline prompt text")
		promptFile := fs.String("prompt-file", "", "path to prompt file")
		model := fs.String("model", "", "override model id")
		effort := fs.String("effort", "", "override effort level")
		schema := fs.String("json-schema", "", "optional json schema string or file path")
		timeoutSec := fs.Int("timeout", DefaultTimeoutSec, "timeout in seconds")
		isolateScratch := fs.Bool("scratch", false, "provision an isolated git archive HEAD scratch directory for gentle-ai-verify")
		keepScratch := fs.Bool("keep-scratch", false, "preserve auto-created verifier scratch directory after exit")
		keepSession := fs.Bool("keep-session", false, "keep the temporary child agy conversation after exit")
		var surfaces stringList
		fs.Var(&surfaces, "surface", "allowed edit surface (repeatable; required for writers)")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		if *timeoutSec < 0 {
			return fmt.Errorf("--timeout must be >= 0")
		}
		spec := TaskSpec{
			Role:           *role,
			Cwd:            *cwd,
			TelemetryCwd:   *telemetryCwd,
			Prompt:         *prompt,
			PromptFile:     *promptFile,
			Model:          *model,
			Effort:         *effort,
			Surfaces:       surfaces,
			JSONSchema:     *schema,
			TimeoutSec:     *timeoutSec,
			IsolateScratch: *isolateScratch,
			KeepScratch:    *keepScratch,
			KeepSession:    *keepSession,
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		res, runErr := RunTask(ctx, spec)
		if pretty {
			printAgentRun(res)
		} else {
			_ = encodeJSON(res)
		}
		return runErr

	case "run-parallel":
		fs := flag.NewFlagSet("agent run-parallel", flag.ContinueOnError)
		specPath := fs.String("spec", "", "JSON file with task specs array []TaskSpec or {cwd, telemetry_cwd, timeout_seconds, tasks} object")
		cwd := fs.String("cwd", "", "default workspace directory for tasks omitting cwd")
		telemetryCwd := fs.String("telemetry-cwd", "", "default repo directory for telemetry when tasks omit telemetry_cwd")
		timeoutSec := fs.Int("timeout", 0, "default timeout in seconds for tasks omitting timeout (default 600)")
		maxConc := fs.Int("concurrency", 4, "max concurrent children")
		keepSession := fs.Bool("keep-session", false, "keep temporary child agy conversations after exit")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		fs.Usage = func() {
			out := fs.Output()
			fmt.Fprintf(out, "Usage of %s:\n", fs.Name())
			fs.PrintDefaults()
			fmt.Fprint(out, `
TaskSpec JSON schema (--spec):
  Top-level formats:
    - []TaskSpec array
    - {"cwd", "telemetry_cwd", "timeout_seconds", "tasks": [...]} object

  Task fields:
    id               optional string task identifier
    role             required string (e.g. gentle-ai-worker, gentle-ai-verify, review-risk)
    cwd              optional string workspace dir (falls back to object cwd / --cwd / pwd)
    telemetry_cwd    optional string repo root for telemetry
    prompt           inline prompt text (or use prompt_file)
    prompt_file      path to prompt file
    surfaces         required for writers: []string globs (aliases: allowed_surfaces, allowed_edit_surfaces)
    model            optional model override
    effort           optional effort override
    json_schema      optional JSON schema string or file path
    timeout_seconds  optional int >= 0 (default 600)
    scratch          optional bool (gentle-ai-verify only)
    keep_scratch     optional bool (preserve verifier scratch dir)
    keep_session     optional bool (keep child agy conversation after exit)

  Example:
    {
      "cwd": "/path/to/repo",
      "timeout_seconds": 600,
      "tasks": [
        {
          "id": "t1",
          "role": "gentle-ai-worker",
          "surfaces": ["src/auth/**"],
          "prompt": "Spec: odd/tasks/feature.md, T1\nImplement auth."
        }
      ]
    }
`)
		}
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		if *timeoutSec < 0 {
			return fmt.Errorf("--timeout must be >= 0")
		}
		if strings.TrimSpace(*specPath) == "" {
			return fmt.Errorf("--spec <json-file> is required")
		}
		data, err := os.ReadFile(expandHomePath(*specPath))
		if err != nil {
			return err
		}
		specs, err := parseParallelSpecData(data, ParallelDefaults{
			Cwd:          *cwd,
			TelemetryCwd: *telemetryCwd,
			TimeoutSec:   *timeoutSec,
			KeepSession:  *keepSession,
		})
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		results, runErr := RunParallel(ctx, specs, *maxConc)
		if pretty {
			printAgentParallel(results)
		} else {
			_ = encodeJSON(map[string]any{"results": results})
		}
		return runErr

	default:
		return fmt.Errorf("unknown agent subcommand %q", sub)
	}
}

func encodeJSON(v any) error {
	return json.NewEncoder(os.Stdout).Encode(v)
}

func roleKind(role string) string {
	if ReadOnlyRoles[role] {
		return "read-only"
	}
	if WriterRoles[role] {
		return "writer"
	}
	return "verify"
}

func printAgentRoles(cwd string) {
	color := cliout.ColorEnabled(os.Stdout)
	if strings.TrimSpace(cwd) == "" {
		cwd, _ = os.Getwd()
	}
	rows := make([]cliout.Row, 0, len(profiles.ValidRoles))
	for _, r := range profiles.ValidRoles {
		resolved, err := profiles.ResolveRole(cwd, r, "", "")
		if err != nil {
			rows = append(rows, cliout.Row{Label: r, Value: roleKind(r)})
			continue
		}
		model := cliout.SanitizeText(resolved.Model)
		if model == "" {
			model = "(inherit)"
		}
		effort := cliout.SanitizeText(resolved.Effort)
		if effort == "" {
			effort = "default"
		}
		val := cliout.Style(model, cliout.Cyan, color) + " " +
			cliout.Style("("+effort+" · "+roleKind(r)+")", cliout.Dim, color)
		if len(resolved.Fallbacks) > 0 {
			cleanFBs := make([]string, len(resolved.Fallbacks))
			for i, fb := range resolved.Fallbacks {
				cleanFBs[i] = cliout.SanitizeText(fb)
			}
			val += cliout.Style(" · fallback: "+strings.Join(cleanFBs, " → "), cliout.Dim, color)
		}
		rows = append(rows, cliout.Row{Label: r, Value: val})
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · Agent Roles", [][]cliout.Row{rows}, color))
}

const (
	maxPrettyOutputChars = 16384
	maxPrettyStderrChars = 4096
)

func boundedFailureStderr(res RunResult) string {
	if (res.ExitCode == 0 && res.Error == "") || strings.TrimSpace(res.Stderr) == "" {
		return ""
	}
	return boundPrettyOutput(res.Stderr, maxPrettyStderrChars)
}

func boundPrettyOutput(s string, maxChars int) string {
	s = strings.TrimSpace(cliout.SanitizeText(s))
	if s == "" || maxChars <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return fmt.Sprintf("%s\n... [truncated %d chars; total %d chars]", string(runes[:maxChars]), len(runes)-maxChars, len(runes))
}

func sanitizedModel(res RunResult) string {
	if model := cliout.SanitizeText(res.Model); model != "" {
		return model
	}
	return "(unset)"
}

func parallelBlockHeader(res RunResult, index int) string {
	role := cliout.SanitizeText(res.Role)
	id := cliout.SanitizeText(res.ID)
	label := role
	switch {
	case id != "" && role != "":
		label = id + "/" + role
	case id != "":
		label = id
	case label == "":
		label = fmt.Sprintf("task-%d", index+1)
	}
	return fmt.Sprintf("--- %s (%s) ---", label, sanitizedModel(res))
}

func printAgentRun(res RunResult) {
	color := cliout.ColorEnabled(os.Stdout)
	role := cliout.SanitizeText(res.Role)
	model := sanitizedModel(res)
	effort := cliout.SanitizeText(res.Effort)
	if effort == "" {
		effort = "default"
	}
	fmt.Println(cliout.FormatDelegationHeader(role, model, effort, color))

	statusBadge := cliout.StatusBadge("ok", color)
	if res.ExitCode != 0 || res.Error != "" {
		statusBadge = cliout.StatusBadge("failed", color)
	}
	modelVal := cliout.Style(model, cliout.Cyan, color) + " " + cliout.Style("("+effort+")", cliout.Dim, color)
	if res.FallbackUsed {
		modelVal += " " + cliout.Style("[fallback]", cliout.Amber, color)
	}
	rows := []cliout.Row{
		{Label: "Role", Value: cliout.Style(role, cliout.Rose, color)},
		{Label: "Model", Value: modelVal},
		{Label: "Status", Value: fmt.Sprintf("%s (exit %d)", statusBadge, res.ExitCode)},
		{Label: "Duration", Value: fmt.Sprintf("%d ms", res.DurationMs)},
	}
	if len(res.DeniedActions) > 0 {
		rows = append(rows, cliout.Row{Label: "Denied", Value: cliout.Style(formatDeniedActions(res.DeniedActions), cliout.Amber, color)})
	}
	if res.ScratchDir != "" {
		rows = append(rows, cliout.Row{Label: "Scratch", Value: cliout.SanitizeText(res.ScratchDir)})
	}
	if cleanErr := cliout.SanitizeText(res.Error); cleanErr != "" {
		rows = append(rows, cliout.Row{Label: "Error", Value: cliout.Style(cleanErr, cliout.Red, color)})
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · Agent Run", [][]cliout.Row{rows}, color))
	if body := boundPrettyOutput(res.Output, maxPrettyOutputChars); body != "" {
		fmt.Println(body)
	}
	if cleanStderr := boundedFailureStderr(res); cleanStderr != "" {
		fmt.Printf("Stderr:\n%s\n", cleanStderr)
	}
}

func printAgentParallel(results []RunResult) {
	color := cliout.ColorEnabled(os.Stdout)
	rows := make([]cliout.Row, 0, len(results))
	for i, res := range results {
		role := cliout.SanitizeText(res.Role)
		id := cliout.SanitizeText(res.ID)
		model := sanitizedModel(res)
		effort := cliout.SanitizeText(res.Effort)
		if effort == "" {
			effort = "default"
		}
		fmt.Println(cliout.FormatDelegationHeader(role, model, effort, color))

		label := role
		if id != "" {
			label = id + " (" + role + ")"
		}
		if label == "" {
			label = fmt.Sprintf("task-%d", i+1)
		}
		statusBadge := cliout.StatusBadge("ok", color)
		if res.ExitCode != 0 || res.Error != "" {
			statusBadge = cliout.StatusBadge("failed", color)
		}
		val := fmt.Sprintf("%s · %s · exit %d · %d ms",
			statusBadge,
			cliout.Style(model, cliout.Cyan, color),
			res.ExitCode,
			res.DurationMs,
		)
		if len(res.DeniedActions) > 0 {
			val += "\n" + cliout.Style("Denied: "+formatDeniedActions(res.DeniedActions), cliout.Amber, color)
		}
		if cleanErr := cliout.SanitizeText(res.Error); cleanErr != "" {
			val += "\n" + cliout.Style(cleanErr, cliout.Red, color)
		}
		rows = append(rows, cliout.Row{Label: label, Value: val})
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · Parallel Run", [][]cliout.Row{rows}, color))
	for i, res := range results {
		body := boundPrettyOutput(res.Output, maxPrettyOutputChars)
		cleanErr := strings.TrimSpace(cliout.SanitizeText(res.Error))
		cleanStderr := boundedFailureStderr(res)
		if body == "" && cleanErr == "" && cleanStderr == "" {
			continue
		}
		fmt.Println(parallelBlockHeader(res, i))
		if body != "" {
			fmt.Println(body)
		}
		if cleanErr != "" {
			fmt.Printf("Error: %s\n", cleanErr)
		}
		if cleanStderr != "" {
			fmt.Printf("Stderr:\n%s\n", cleanStderr)
		}
	}
}
