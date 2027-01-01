package hooks

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/guard"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/runner"
	"gentle-odd/internal/telemetry"
	"mvdan.cc/sh/v3/syntax"
)

const EvidenceBudgetMaxCalls = 3

var (
	discoveryTools = map[string]bool{
		"read_file": true, "view_file": true, "grep_search": true, "find_by_name": true, "list_dir": true,
	}
	writeTools = map[string]bool{
		"edit_file": true, "write_file": true, "replace_file_content": true, "multi_replace_file_content": true, "write_to_file": true,
	}
	verificationCmdRe = regexp.MustCompile(`(?i)\b(go\s+test|go\s+vet|go\s+build|npm\s+(run\s+)?(test|lint|typecheck|check|build)|pnpm\s+(run\s+)?(test|lint|typecheck|check|build)|yarn\s+(test|lint|typecheck|build)|pytest|vitest|jest|cargo\s+(test|check|clippy)|ruff|eslint|tsc|mypy|shellcheck|node\s+--test|agy\s+plugin\s+validate)\b`)
)

func resolveHookSessionID(in CommonInput) string {
	if id := strings.TrimSpace(in.ConversationID); id != "" {
		return id
	}
	return telemetry.ActiveSessionIDFromEnv()
}

func bindHookScope(repoRoot, sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	if scopeID := telemetry.ActiveScopeIDFromEnv(); scopeID != "" {
		_ = telemetry.BindScope(scopeID, repoRoot, sessionID)
	}
}

func resolveODDTaskRelPath(cwd, repoRoot, targetPath string) (string, bool) {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return "", false
	}
	canonRoot := telemetry.CanonicalRepoRoot(repoRoot)
	if canonRoot == "" {
		return "", false
	}
	if evalRoot, err := filepath.EvalSymlinks(canonRoot); err == nil {
		canonRoot = filepath.Clean(evalRoot)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}

	expectedTasksDir := filepath.Join(canonRoot, "odd", "tasks")
	resolvedTasksDir := resolveTargetAbs("", expectedTasksDir)
	if evalTasks, err := filepath.EvalSymlinks(expectedTasksDir); err == nil {
		resolvedTasksDir = filepath.Clean(evalTasks)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if resolvedTasksDir != expectedTasksDir {
		return "", false
	}
	if info, err := os.Lstat(expectedTasksDir); err == nil && !info.IsDir() {
		return "", false
	}

	baseCwd := strings.TrimSpace(cwd)
	if baseCwd == "" {
		baseCwd = canonRoot
	}
	resolvedTarget := resolveTargetAbs(baseCwd, trimmed)
	if evalTarget, err := filepath.EvalSymlinks(resolvedTarget); err == nil {
		resolvedTarget = filepath.Clean(evalTarget)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	} else if info, lerr := os.Lstat(resolvedTarget); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", false
	}

	rel, err := filepath.Rel(expectedTasksDir, resolvedTarget)
	if err != nil {
		return "", false
	}
	file := filepath.ToSlash(filepath.Clean(rel))
	if file == "" || file == "." || file == ".." || strings.Contains(file, "/") {
		return "", false
	}
	if !strings.HasSuffix(file, ".md") || len(file) <= len(".md") {
		return "", false
	}
	if info, err := os.Lstat(resolvedTarget); err == nil && info.IsDir() {
		return "", false
	}
	return "odd/tasks/" + file, true
}

func isChildProcess() bool {
	return os.Getenv(runner.EnvChild) == "1"
}

// parseNativeSubagentSurfaces inspects the start of an Antigravity transcript.jsonl
// to detect a native invoke_subagent child (which starts with a SYSTEM_MESSAGE
// carrying "[Message] ... sender=<parent-id>") and extracts any declared
// "## Allowed edit surfaces" bullet items from that parent handoff.
func parseNativeSubagentSurfaces(transcriptPath string) (bool, []string) {
	p := strings.TrimSpace(transcriptPath)
	if p == "" {
		return false, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return false, nil
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		lineBytes, rErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := strings.TrimSpace(string(lineBytes))
			if line != "" {
				var step struct {
					Source  string `json:"source"`
					Type    string `json:"type"`
					Content string `json:"content"`
				}
				if uErr := json.Unmarshal([]byte(line), &step); uErr == nil {
					if step.Type == "USER_INPUT" || strings.HasPrefix(step.Source, "USER") || step.Source == "MODEL" {
						return false, nil
					}
					if step.Source == "SYSTEM" && step.Type == "SYSTEM_MESSAGE" {
						if sender, ok := extractMessageSender(step.Content); ok && !strings.Contains(sender, "/task-") {
							return true, extractAllowedSurfacesFromPrompt(step.Content)
						}
					}
				}
			}
		}
		if rErr != nil {
			break
		}
	}
	return false, nil
}

func extractMessageSender(content string) (string, bool) {
	msgIdx := strings.Index(content, "[Message] ")
	if msgIdx < 0 {
		return "", false
	}
	header := content[msgIdx+len("[Message] "):]
	if nl := strings.IndexByte(header, '\n'); nl >= 0 {
		header = header[:nl]
	}
	if contentIdx := strings.Index(header, "content="); contentIdx >= 0 {
		header = header[:contentIdx]
	}
	for _, field := range strings.Fields(header) {
		if strings.HasPrefix(field, "sender=") {
			sender := strings.TrimPrefix(field, "sender=")
			if sender != "" {
				return sender, true
			}
		}
	}
	return "", false
}

func extractAllowedSurfacesFromPrompt(content string) []string {
	surfaces, err := guard.ParseAllowedEditSurfaces(content)
	if err != nil {
		return nil
	}
	return surfaces
}

func resolveWorkingDir(common CommonInput) string {
	if strings.TrimSpace(common.Cwd) != "" {
		return common.Cwd
	}
	if len(common.WorkspacePaths) > 0 && strings.TrimSpace(common.WorkspacePaths[0]) != "" {
		return common.WorkspacePaths[0]
	}
	d, _ := os.Getwd()
	return d
}

// RunCLI dispatches `gentle-odd hook <event>` reading stdin and writing JSON to stdout.
func RunCLI(args []string, r io.Reader, w io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: gentle-odd hook <session-start|pre-invocation|pre-tool-use|post-tool-use|stop>")
	}
	switch args[0] {
	case "-h", "--help", "help":
		_, err := fmt.Fprintln(w, "usage: gentle-odd hook <session-start|pre-invocation|pre-tool-use|post-tool-use|stop>")
		return err
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	var out any
	switch args[0] {
	case "session-start":
		var in CommonInput
		_ = json.Unmarshal(raw, &in)
		applyCommonSnakeFallback(raw, &in)
		out = HandleSessionStart(in)
	case "pre-invocation":
		var in PreInvocationInput
		_ = json.Unmarshal(raw, &in)
		applyCommonSnakeFallback(raw, &in.CommonInput)
		out = HandlePreInvocation(in)
	case "pre-tool-use":
		var in PreToolUseInput
		_ = json.Unmarshal(raw, &in)
		applyCommonSnakeFallback(raw, &in.CommonInput)
		out = HandlePreToolUse(in)
	case "post-tool-use":
		var in PostToolUseInput
		_ = json.Unmarshal(raw, &in)
		applyCommonSnakeFallback(raw, &in.CommonInput)
		var extra postToolUseExtra
		_ = json.Unmarshal(raw, &extra)
		out = handlePostToolUseWithExtra(in, extra)
	case "stop":
		var in StopInput
		_ = json.Unmarshal(raw, &in)
		applyCommonSnakeFallback(raw, &in.CommonInput)
		out = HandleStop(in)
	default:
		return fmt.Errorf("unknown hook event %q", args[0])
	}
	return json.NewEncoder(w).Encode(out)
}

func applyCommonSnakeFallback(raw []byte, c *CommonInput) {
	if c == nil || len(raw) == 0 {
		return
	}
	if strings.TrimSpace(c.ConversationID) != "" && strings.TrimSpace(c.TranscriptPath) != "" {
		return
	}
	var fb struct {
		ConversationID string `json:"conversation_id"`
		TranscriptPath string `json:"transcript_path"`
	}
	if err := json.Unmarshal(raw, &fb); err != nil {
		return
	}
	if strings.TrimSpace(c.ConversationID) == "" && strings.TrimSpace(fb.ConversationID) != "" {
		c.ConversationID = strings.TrimSpace(fb.ConversationID)
	}
	if strings.TrimSpace(c.TranscriptPath) == "" && strings.TrimSpace(fb.TranscriptPath) != "" {
		c.TranscriptPath = strings.TrimSpace(fb.TranscriptPath)
	}
}

const (
	engramMCPTimeout = 400 * time.Millisecond
)

var (
	engramDefaultHealthURL = "http://127.0.0.1:7437/health"
	checkEngramMCPProcess  = defaultCheckEngramMCPProcess

	shellOrSearchWrappers = map[string]struct{}{
		"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "fish": {},
		"grep": {}, "egrep": {}, "fgrep": {}, "rg": {}, "ag": {}, "ack": {},
		"pgrep": {}, "ps": {}, "awk": {}, "sed": {},
		"cmd": {}, "cmd.exe": {}, "powershell": {}, "powershell.exe": {}, "pwsh": {},
	}
)

func checkEngramHealth() string {
	customURL := strings.TrimSpace(os.Getenv("GENTLE_ODD_ENGRAM_HEALTH_URL"))
	url := customURL
	if url == "" {
		url = engramDefaultHealthURL
	}
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get(url)
	if err != nil {
		if customURL == "" && checkEngramMCPProcess != nil && checkEngramMCPProcess() {
			return "mcp"
		}
		return "offline"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if customURL == "" && checkEngramMCPProcess != nil && checkEngramMCPProcess() {
			return "mcp"
		}
		return fmt.Sprintf("http-%d", resp.StatusCode)
	}
	var body struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body); err == nil && body.Version != "" {
		return "ok v" + body.Version
	}
	return "ok"
}

func defaultCheckEngramMCPProcess() bool {
	ctx, cancel := context.WithTimeout(context.Background(), engramMCPTimeout)
	defer cancel()
	psBin := "ps"
	if _, err := os.Stat("/bin/ps"); err == nil {
		psBin = "/bin/ps"
	}
	cmd := exec.CommandContext(ctx, psBin, "-u", strconv.Itoa(os.Getuid()), "-o", "args=")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return hasRunningEngramMCPProcess(string(out))
}

func hasRunningEngramMCPProcess(psOutput string) bool {
	for _, line := range strings.Split(psOutput, "\n") {
		if isEngramMCPProcessLine(line) {
			return true
		}
	}
	return false
}

func isEngramMCPProcessLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) >= 2 && isEngramExecutablePath(fields[0]) && fields[1] == "mcp" {
		return true
	}
	// Handle absolute POSIX or Windows paths containing spaces (e.g. "/Applications/My Tools/engram mcp").
	if !strings.HasPrefix(trimmed, "/") && !isWindowsDrivePath(trimmed) {
		return false
	}
	searchFrom := 0
	for searchFrom < len(trimmed) {
		rel := strings.Index(trimmed[searchFrom:], " mcp")
		if rel < 0 {
			break
		}
		idx := searchFrom + rel
		afterIdx := idx + len(" mcp")
		searchFrom = afterIdx
		if afterIdx < len(trimmed) && trimmed[afterIdx] != ' ' && trimmed[afterIdx] != '\t' {
			continue
		}
		exePart := trimmed[:idx]
		if strings.ContainsAny(exePart, "|&;<>`$'\"") {
			return false
		}
		hasWrapper := false
		for _, tok := range strings.Fields(exePart) {
			if isShellWrapperToken(tok) {
				hasWrapper = true
				break
			}
		}
		if hasWrapper {
			return false
		}
		if isEngramExecutablePath(exePart) {
			return true
		}
	}
	return false
}

func isEngramExecutablePath(tok string) bool {
	base := path.Base(strings.ReplaceAll(tok, "\\", "/"))
	return base == "engram" || base == "engram.exe"
}

func isWindowsDrivePath(s string) bool {
	if len(s) < 3 {
		return false
	}
	c := s[0]
	isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return isAlpha && s[1] == ':' && (s[2] == '\\' || s[2] == '/')
}

func isShellWrapperToken(tok string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(tok, "\\", "/")))
	_, ok := shellOrSearchWrappers[base]
	return ok
}

func findActiveODDTasks(cwd string) []string {
	dir := filepath.Join(cwd, "odd", "tasks")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			files = append(files, filepath.ToSlash(filepath.Join("odd", "tasks", e.Name())))
		}
	}
	sort.Strings(files)
	return files
}

// hasCodegraphIndex reports whether cwd contains a non-symlink .codegraph directory.
func hasCodegraphIndex(cwd string) bool {
	if strings.TrimSpace(cwd) == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(cwd, ".codegraph"))
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

const plainLanguageResponseStyleDirective = "PLAIN-LANGUAGE RESPONSE STYLE ACTIVE: Write all user-facing replies in everyday non-technical language (explain what changed, whether it works, and any decision needed without commit hashes, function names, CLI flags, or raw internal metrics). Keep discreet clickable file:// links or key URLs when useful, and express the final Risk line in plain language (clear risk level + plain reason, no internal item numbers unless asked). Keep all technical artifacts (code, comments, identifiers, commits, tests, repo docs, JSON outputs, and subagent prompts) strictly technical per the Language Boundary."

func resolveEffectiveStyleNonFatal(cwd string) profiles.ResolvedStyle {
	resolved, err := profiles.ResolveEffectiveStyle(cwd)
	if err != nil && strings.TrimSpace(resolved.Style) == "" {
		return profiles.ResolvedStyle{Style: profiles.StyleNormal, Source: "default"}
	}
	if resolved.Style != profiles.StylePlain {
		resolved.Style = profiles.StyleNormal
	}
	if resolved.Source == "" {
		resolved.Source = "default"
	}
	return resolved
}

// HandleSessionStart injects a compact ODD/mode/RDD/Engram status block on parent session startup,
// or bounded child-role and headless command hygiene instructions for gentle-odd agent run children.
func HandleSessionStart(in CommonInput) InjectStepsOutput {
	if isChildProcess() {
		role := strings.TrimSpace(os.Getenv(runner.EnvRole))
		if role == "" {
			role = "child"
		}
		var childLines []string
		childLines = append(childLines, fmt.Sprintf("Gentle ODD bounded headless child active | role=%s | depth=1. You are NOT the coordinator. NEVER run gentle-odd CLI commands or spawn subagents.", role))
		if rawSurfaces := strings.TrimSpace(os.Getenv(runner.EnvAllowedSurfaces)); rawSurfaces != "" {
			childLines = append(childLines, "Allowed edit surfaces (enforced at runtime): "+rawSurfaces)
		}
		childLines = append(childLines, "HEADLESS COMMAND HYGIENE: Use read_file/edit_file/write_file for all file inspection and edits (NEVER run ls, find, grep, or cat via shell). When running tests or checks, execute ONE simple prefix-matchable command per call (e.g. 'node --test src/foo.test.js', 'npm test', 'go test ./...', 'git status --short') — NEVER chain commands with &&, ||, ;, pipes |, subshells $(...), or stderr redirections, because headless Antigravity prefix-matches single allowlisted binaries.")
		childLines = append(childLines, "MCP BOUNDARY: MCP tools (gentle_design*, mem_*, codegraph_*) are unavailable and auto-denied in headless mode — do NOT call MCP tools; report any needed MCP actions back to the coordinator in your handoff.")
		cwd := resolveWorkingDir(in)
		if hasCodegraphIndex(cwd) {
			if role == "gentle-ai-explore" {
				childLines = append(childLines, `CODEGRAPH: .codegraph/ index detected. MCP codegraph_explore is unavailable in headless mode (auto-denied), so use read-only shell CLI 'codegraph explore "<query>"' (single command, no pipes/chaining) alongside read_file; NEVER call MCP codegraph_explore or mutating codegraph subcommands (index/init/sync/uninit/unlock).`)
			} else {
				childLines = append(childLines, "CODEGRAPH: .codegraph/ index detected, but codegraph_explore is unavailable in headless mode (auto-denied). Inspect files directly with read_file; NEVER call codegraph_explore or run codegraph index.")
			}
		} else {
			childLines = append(childLines, "CODEGRAPH: This repository has NO .codegraph/ directory. Do NOT call codegraph_explore or codegraph CLI; inspect files directly with read_file.")
		}
		return InjectStepsOutput{
			InjectSteps: []InjectedStep{
				{SystemMessage: &SystemMessageBody{SystemMessage: strings.Join(childLines, "\n")}},
			},
		}
	}
	if nativeChild, nativeSurfaces := detectNativeChild(in); nativeChild {
		nativeLines := []string{
			"Gentle ODD bounded native child active | depth=1. You are NOT the coordinator. NEVER run gentle-odd CLI commands or spawn nested subagents.",
		}
		if len(nativeSurfaces) > 0 {
			if rawJSON, err := json.Marshal(nativeSurfaces); err == nil {
				nativeLines = append(nativeLines, "Allowed edit surfaces (enforced at runtime): "+string(rawJSON))
			}
		}
		return InjectStepsOutput{
			InjectSteps: []InjectedStep{
				{SystemMessage: &SystemMessageBody{SystemMessage: strings.Join(nativeLines, "\n")}},
			},
		}
	}
	cwd := resolveWorkingDir(in)
	mode := profiles.ResolveEffectiveMode(cwd)
	resolvedStyle := resolveEffectiveStyleNonFatal(cwd)
	rddBackend := rdd.ResolveBackend(cwd)
	rddState := rdd.ResolveMode(cwd)
	engramStatus := checkEngramHealth()
	activeTasks := findActiveODDTasks(cwd)

	rddSummary := fmt.Sprintf("%s (%s)", rddState.Mode, rddState.Source)
	if rddBackend.Effective == rdd.BackendGentleAI {
		rddSummary = fmt.Sprintf("%s (%s, backend: gentle-ai)", rddState.Mode, rddState.Source)
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("Gentle ODD active | Orchestrator mode: %s (%s, profile=%s) | Response style: %s (%s) | Receipt-driven development: %s | Engram: %s",
		mode.Mode, mode.Source, mode.Profile, resolvedStyle.Style, resolvedStyle.Source, rddSummary, engramStatus))
	if len(activeTasks) > 0 {
		lines = append(lines, "Active ODD feature documents: "+strings.Join(activeTasks, ", "))
	}
	if mode.Mode == profiles.ModeFullDelegation {
		lines = append(lines, "FULL DELEGATION MODE ACTIVE: parent MUST NOT edit repository files directly (only odd/tasks/*.md). Delegate every authorized edit to a bounded gentle-ai-worker with explicit Allowed edit surfaces.")
		if mode.Source != "repo" {
			if _, ok := gitutil.ResolveRepoPaths(cwd); ok {
				lines = append(lines, "For small single-file or creative projects without automated tests, you may offer the user a repo-scoped override: gentle-odd profile mode set organic --scope repo --cwd <repo> (never switch without explicit user consent).")
			}
		}
	}
	if resolvedStyle.Style == profiles.StylePlain {
		lines = append(lines, plainLanguageResponseStyleDirective)
	}

	repoRoot := resolveTelemetryRepoRoot(cwd)
	sessionID := resolveHookSessionID(in)
	st := loadSessionState(sessionID)
	st.LastInjectedResponseStyle = resolvedStyle.Style
	_ = saveSessionState(sessionID, st)
	bindHookScope(repoRoot, sessionID)
	_ = telemetry.UpdateSessionForSession(repoRoot, sessionID, func(s *telemetry.SessionInfo, _ time.Time) {
		s.State = "idle"
		if sessionID != "" {
			s.ConversationID = sessionID
		}
		if strings.TrimSpace(in.ModelName) != "" {
			s.ActiveModel = strings.TrimSpace(in.ModelName)
		}
	})
	_ = telemetry.RecordSessionTranscriptForSession(repoRoot, sessionID, sessionID, in.TranscriptPath)

	return InjectStepsOutput{
		InjectSteps: []InjectedStep{
			{SystemMessage: &SystemMessageBody{SystemMessage: strings.Join(lines, "\n")}},
		},
	}
}

func extractFilePathArg(args map[string]any) string {
	for _, key := range []string{"Path", "path", "TargetFile", "AbsolutePath", "file_path", "filePath"} {
		if v, ok := args[key]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func extractCommandArg(args map[string]any) string {
	for _, key := range []string{"CommandLine", "command", "cmd"} {
		if v, ok := args[key]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func isODDTaskFile(repoRoot, targetPath string) bool {
	rel, err := guard.ResolveRepoRelative(repoRoot, targetPath)
	if err != nil {
		return false
	}
	return strings.HasPrefix(rel, "odd/tasks/") && strings.HasSuffix(rel, ".md")
}

const unreviewedDeliveryNotice = "RDD: this repository has an unreviewed candidate; review it before delivery."

// rddDeliveryAdvisory returns a non-blocking advisory when a delivery command
// runs while RDD is on and the committed candidate is review-due (or assessment
// fails open). It never blocks delivery. Each delivery match is assessed
// against its resolved target repo directory (git -C / --work-tree /
// --git-dir), falling back to cwd when no target is declared, deduplicated
// in match order — so `git -C <other-repo> push` assesses <other-repo> even
// when the session cwd is clean or has RDD disabled.
func rddDeliveryAdvisory(cwd, cmdLine string) string {
	matches := guard.RecognizeDeliveryCommands(cmdLine)
	if len(matches) == 0 {
		return ""
	}
	seen := map[string]bool{}
	var dirs []string
	for _, m := range matches {
		// guard flattens its internal target into the exported fields; the
		// resolver re-applies git precedence (-C chain, then --git-dir over
		// --work-tree) from those fields.
		target := &deliveryTarget{changeDirs: m.ChangeDirs, gitDir: m.GitDir, workTree: m.WorkTree}
		dir := resolveDeliveryTargetDir(cwd, target)
		if dir == "" {
			dir = cwd
		}
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		if advisory := rddDeliveryAdvisoryForDir(dir); advisory != "" {
			return advisory
		}
	}
	return ""
}

// deliveryTarget mirrors guard's separated git directory flags for one
// delivery invocation: -C dirs apply sequentially from cwd; --git-dir
// (raw here; normalized to the repo dir by the resolver) takes precedence
// over --work-tree.
type deliveryTarget struct {
	changeDirs []string
	gitDir     string
	workTree   string
}

// gitDirRepoDir normalizes a raw --git-dir value to its repo (parent) dir:
// ALL trailing slashes are trimmed, then a trailing ".git" segment is
// stripped, so "sub/.git" -> "sub", "repo/.git///" -> "repo", and
// "/.git" -> "/". Mirrors guard.gitDirTarget (unexported there).
func gitDirRepoDir(dir string) string {
	clean := strings.TrimRight(dir, "/")
	if clean == "" {
		return dir
	}
	if clean == ".git" {
		return "."
	}
	if strings.HasSuffix(clean, "/.git") {
		parent := strings.TrimSuffix(clean, "/.git")
		if parent == "" {
			return "/"
		}
		return parent
	}
	return clean
}

// resolveDeliveryTargetDir applies a delivery target against cwd with git
// semantics: -C dirs resolve sequentially from cwd to the effective working
// dir; then --git-dir (relative to the effective working dir) wins over
// --work-tree, which itself resolves relative to the effective working
// dir; with neither, the effective working dir is the target. Returns ""
// when no target is declared at all.
func resolveDeliveryTargetDir(cwd string, target *deliveryTarget) string {
	if target == nil {
		return ""
	}
	resolve := func(base, p string) string {
		p = strings.TrimSpace(p)
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(base, p)
	}
	effective := cwd
	hasTarget := false
	for _, d := range target.changeDirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		hasTarget = true
		effective = resolve(effective, d)
	}
	switch {
	case strings.TrimSpace(target.gitDir) != "":
		hasTarget = true
		effective = resolve(effective, gitDirRepoDir(strings.TrimSpace(target.gitDir)))
	case strings.TrimSpace(target.workTree) != "":
		hasTarget = true
		effective = resolve(effective, target.workTree)
	}
	if !hasTarget {
		return ""
	}
	return filepath.Clean(effective)
}

func rddDeliveryAdvisoryForDir(dir string) string {
	if rdd.ResolveMode(dir).Mode != "on" {
		return ""
	}
	assess, err := rdd.Assess(rdd.AssessOptions{Cwd: dir, CommittedOnly: true})
	if err != nil {
		return unreviewedDeliveryNotice + " (assessment unavailable: " + err.Error() + ")"
	}
	if assess.ReviewDue {
		msg := unreviewedDeliveryNotice
		if assess.ReviewDueReason != "" && assess.ReviewDueReason != "high_risk" {
			msg += " Reason: " + assess.ReviewDueReason + "."
		}
		if len(assess.MatchedRiskItems) > 0 {
			msg += " Matched: " + strings.Join(assess.MatchedRiskItems, "; ") + "."
		}
		return msg
	}
	return ""
}

// attachAdvisory returns the guard output with the non-blocking delivery
// advisory attached to both advisory fields (empty advisory is a no-op).
func attachAdvisory(out PreToolUseOutput, msg string) PreToolUseOutput {
	if msg != "" {
		out.SystemMessage = msg
		out.AdditionalContext = msg
	}
	return out
}

func isTempPath(resolved string) bool {
	candidates := []string{}
	if d := strings.TrimSpace(os.Getenv("TMPDIR")); d != "" {
		candidates = append(candidates, d)
	}
	candidates = append(candidates, os.TempDir(), "/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp")
	seen := map[string]bool{}
	for _, c := range candidates {
		c = filepath.Clean(c)
		if seen[c] {
			continue
		}
		seen[c] = true
		roots := []string{c}
		if eval, err := filepath.EvalSymlinks(c); err == nil {
			roots = append(roots, eval)
		}
		// macOS: /tmp -> /private/tmp and /var/tmp -> /private/var/tmp (and reverse).
		if c == "/tmp" {
			roots = append(roots, "/private/tmp")
		}
		if c == "/private/tmp" {
			roots = append(roots, "/tmp")
		}
		if c == "/var/tmp" {
			roots = append(roots, "/private/var/tmp")
		}
		if c == "/private/var/tmp" {
			roots = append(roots, "/var/tmp")
		}
		for _, root := range roots {
			if resolved == root || strings.HasPrefix(resolved, root+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

func resolveTargetAbs(cwd, targetPath string) string {
	var abs string
	if filepath.IsAbs(targetPath) {
		abs = filepath.Clean(targetPath)
	} else {
		abs = filepath.Join(cwd, targetPath)
	}
	// Resolve symlink hops even for dangling targets (mirrors
	// guard.resolveDeepestSymlink), then resolve existing ancestors
	// (handles /var -> /private/var) and append remaining components.
	cur := abs
	var tail []string
	hops := 0
	for {
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			cur = eval
			for i := len(tail) - 1; i >= 0; i-- {
				cur = filepath.Join(cur, tail[i])
			}
			return filepath.Clean(cur)
		}
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > 40 {
				return filepath.Clean(abs)
			}
			linkTarget, rerr := os.Readlink(cur)
			if rerr != nil {
				return filepath.Clean(abs)
			}
			if !filepath.IsAbs(linkTarget) {
				baseDir := filepath.Dir(cur)
				if evalDir, dErr := filepath.EvalSymlinks(baseDir); dErr == nil {
					baseDir = evalDir
				}
				linkTarget = filepath.Join(baseDir, linkTarget)
			}
			cur = filepath.Clean(linkTarget)
			continue
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func extractCmdCwdArg(args map[string]any) (string, bool) {
	present := 0
	var val string
	for _, key := range []string{"Cwd", "cwd", "WorkingDirectory", "working_directory"} {
		v, ok := args[key]
		if !ok {
			continue
		}
		present++
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" && val == "" {
			val = strings.TrimSpace(s)
		}
	}
	if present > 1 {
		return "", true
	}
	return val, false
}

const childGoSubdirHint = `Use "go -C <subdir> test ./..." or "go -C <subdir> vet ./..." (with -C before the subcommand) instead of cd/make/go test -C.`

func hasDotDotSegment(p string) bool {
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isAllowedChildCmdCwd(effectiveCmdCwd, cwd, repoRoot, role, cmdCwdArg string, isChild bool) bool {
	if strings.TrimSpace(effectiveCmdCwd) == "" || !filepath.IsAbs(effectiveCmdCwd) {
		return false
	}
	if cmdCwdArg != "" && hasDotDotSegment(cmdCwdArg) {
		return false
	}
	hasValidRepo := strings.TrimSpace(repoRoot) != "" && filepath.IsAbs(repoRoot)
	if hasValidRepo {
		if _, err := guard.ResolveRepoRelative(repoRoot, effectiveCmdCwd); err == nil {
			return true
		}
		// Reject symlinks lexically under repoRoot that resolve outside repoRoot (e.g. into temp).
		rel, err := filepath.Rel(filepath.Clean(repoRoot), filepath.Clean(effectiveCmdCwd))
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	if cmdCwdArg != "" && !filepath.IsAbs(cmdCwdArg) {
		if strings.TrimSpace(cwd) == "" || !filepath.IsAbs(cwd) {
			return false
		}
		if _, err := guard.ResolveRepoRelative(cwd, effectiveCmdCwd); err != nil {
			return false
		}
	}
	if isChild && role == "gentle-ai-verify" {
		if !guard.IsTempSubdir(effectiveCmdCwd) {
			return false
		}
		if hasValidRepo {
			// Reject parent directories of a temp-hosted repoRoot (e.g. /tmp/TestX when repoRoot is /tmp/TestX/repo).
			if _, err := guard.ResolveRepoRelative(effectiveCmdCwd, repoRoot); err == nil {
				return false
			}
		}
		isActiveScratchCwd := guard.IsTempSubdir(cwd)
		if isActiveScratchCwd && hasValidRepo {
			if _, err := guard.ResolveRepoRelative(repoRoot, cwd); err == nil {
				isActiveScratchCwd = false
			}
		}
		if isActiveScratchCwd {
			_, err := guard.ResolveRepoRelative(cwd, effectiveCmdCwd)
			return err == nil
		}
		return true
	}
	return false
}

func childGoSubdirHintIfApplicable(cmdLine string) string {
	p := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := p.Parse(strings.NewReader(cmdLine), "")
	if err != nil {
		return ""
	}
	var hasCd, hasEnvDir, hasGo, hasMake, hasGoPostSubcmdC, hasShellSubdirGo bool
	inspectCall := func(call *syntax.CallExpr) {
		if call == nil || len(call.Args) == 0 {
			return
		}
		words := make([]string, 0, len(call.Args))
		for _, w := range call.Args {
			var b strings.Builder
			_ = syntax.NewPrinter().Print(&b, w)
			words = append(words, strings.Trim(b.String(), `"'`))
		}
		idx := 0
		for idx < len(words) && strings.ContainsRune(words[idx], '=') && !strings.HasPrefix(words[idx], "-") {
			idx++
		}
		if idx >= len(words) {
			return
		}
		head := filepath.Base(strings.ReplaceAll(words[idx], `\`, "/"))
		rest := words[idx+1:]
		switch head {
		case "make":
			hasMake = true
		case "cd", "pushd":
			hasCd = true
		case "sh", "bash", "zsh", "dash", "ksh":
			for i := 0; i < len(rest); i++ {
				if rest[i] == "--" {
					break
				}
				if strings.HasPrefix(rest[i], "-") && !strings.HasPrefix(rest[i], "--") && strings.ContainsRune(rest[i][1:], 'c') {
					if i+1 < len(rest) && childGoSubdirHintIfApplicable(rest[i+1]) != "" {
						hasShellSubdirGo = true
					}
					break
				}
			}
		case "env":
			for i := 0; i < len(rest); i++ {
				if rest[i] == "-C" || strings.HasPrefix(rest[i], "-C") || rest[i] == "--chdir" || strings.HasPrefix(rest[i], "--chdir=") {
					hasEnvDir = true
				}
			}
			for i := 0; i < len(rest); i++ {
				if rest[i] == "--" {
					if i+1 < len(rest) && filepath.Base(rest[i+1]) == "go" {
						hasGo = true
					}
					break
				}
				if !strings.HasPrefix(rest[i], "-") && !strings.ContainsRune(rest[i], '=') {
					if filepath.Base(rest[i]) == "go" {
						hasGo = true
					}
					break
				}
				if (rest[i] == "-C" || rest[i] == "-u" || rest[i] == "--chdir" || rest[i] == "--unset") && i+1 < len(rest) {
					i++
				}
			}
		case "go":
			hasGo = true
			subIdx := -1
			for i := 0; i < len(rest); i++ {
				v := rest[i]
				if v == "-C" || v == "--C" {
					if subIdx >= 0 {
						hasGoPostSubcmdC = true
						break
					}
					i++
					continue
				}
				if strings.HasPrefix(v, "-C=") || strings.HasPrefix(v, "--C=") {
					if subIdx >= 0 {
						hasGoPostSubcmdC = true
						break
					}
					continue
				}
				if subIdx < 0 && !strings.HasPrefix(v, "-") {
					subIdx = i
				}
			}
		}
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok {
			inspectCall(call)
		}
		return true
	})
	if hasMake || hasGoPostSubcmdC || hasShellSubdirGo || (hasGo && (hasCd || hasEnvDir)) {
		return childGoSubdirHint
	}
	return ""
}

func isBypassSandboxArg(args map[string]any) bool {
	for _, key := range []string{"BypassSandbox", "bypassSandbox", "bypass_sandbox"} {
		if v, ok := args[key]; ok {
			if b, ok := v.(bool); ok && b {
				return true
			}
		}
	}
	return false
}

// HandlePreToolUse enforces destructive command, sensitive path, child safety, allowed surfaces, and full-delegation guards.
// Always emits an explicit valid Antigravity PreToolUse decision ("allow" | "ask" | "force_ask" | "deny").
func HandlePreToolUse(in PreToolUseInput) PreToolUseOutput {
	tool := strings.ToLower(strings.TrimSpace(in.ToolCall.Name))
	cwd := resolveWorkingDir(in.CommonInput)
	child := isChildProcess()
	role := strings.TrimSpace(os.Getenv(runner.EnvRole))
	nativeChild := false
	var nativeSurfaces []string
	if !child {
		nativeChild, nativeSurfaces = detectNativeChild(in.CommonInput)
	}
	anyChild := child || nativeChild

	out := handlePreToolUseCore(in, tool, cwd, child, role, nativeChild, nativeSurfaces, anyChild)
	if !anyChild {
		repoRoot := resolveTelemetryRepoRoot(cwd)
		sessionID := resolveHookSessionID(in.CommonInput)
		bindHookScope(repoRoot, sessionID)
		_ = telemetry.UpdateSessionForSession(repoRoot, sessionID, func(s *telemetry.SessionInfo, _ time.Time) {
			s.State = "working"
			s.LastTool = in.ToolCall.Name
			if sessionID != "" {
				s.ConversationID = sessionID
			}
		})
		_ = telemetry.RecordSessionTranscriptForSession(repoRoot, sessionID, sessionID, in.TranscriptPath)
		if tool == "run_command" && out.Decision == "allow" {
			cmdLine := extractCommandArg(in.ToolCall.Args)
			if cmdLine != "" && !shouldSkipTelemetryJob(cmdLine) {
				_, _ = telemetry.StartJobWithCallIDForSession(repoRoot, sessionID, in.ToolCall.ID, extractJobLabel(in.ToolCall.Args, cmdLine), cmdLine)
			}
		}
		if tool == "invoke_subagent" && out.Decision == "allow" {
			roleName, modelName := extractNativeAgentParams(in.ToolCall.Args)
			_, _ = telemetry.StartNativeAgentWithCallIDForSession(repoRoot, sessionID, in.ToolCall.ID, roleName, modelName)
		}
	}
	return out
}

func handlePreToolUseCore(in PreToolUseInput, tool, cwd string, child bool, role string, isNativeChild bool, nativeSurfaces []string, anyChild bool) PreToolUseOutput {
	if tool == "invoke_subagent" && anyChild {
		return PreToolUseOutput{
			Decision: "deny",
			Reason:   "Gentle ODD child safety: child agents cannot invoke nested subagents.",
		}
	}
	if tool == "invoke_subagent" && !anyChild {
		typeName, conflict := extractInvokeSubagentTypeName(in.ToolCall.Args)
		if conflict {
			return PreToolUseOutput{
				Decision: "deny",
				Reason:   "Gentle ODD dispatch guard: conflicting TypeName/typeName/type_name arguments in invoke_subagent.",
			}
		}
		if isManagedODDRole(typeName) {
			resolved, err := profiles.ResolveRole(cwd, typeName, "", "")
			if err != nil {
				cmd := managedRoleDispatchCmd(typeName)
				var reason string
				if runner.WriterRoles[typeName] {
					reason = fmt.Sprintf("Gentle ODD dispatch guard: native invoke_subagent is blocked for managed role %q because active profile resolution failed (%v). Use %s.", typeName, err, cmd)
				} else {
					reason = fmt.Sprintf("Gentle ODD dispatch guard: native invoke_subagent is blocked for managed role %q because active profile resolution failed (%v). Use %s (or gentle-odd agent run-parallel --spec <tasks.json> for parallel dispatch).", typeName, err, cmd)
				}
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   reason,
				}
			}
			if strings.TrimSpace(resolved.Model) != "" {
				modelDesc := strings.TrimSpace(resolved.Model)
				if effort := strings.TrimSpace(resolved.Effort); effort != "" {
					modelDesc += " (effort=" + effort + ")"
				}
				cmd := managedRoleDispatchCmd(resolved.Role)
				var reason string
				if runner.WriterRoles[resolved.Role] {
					reason = fmt.Sprintf("Gentle ODD dispatch guard: native invoke_subagent is blocked for managed role %q because active profile %q configures model %s. Use %s.", resolved.Role, resolved.Profile, modelDesc, cmd)
				} else {
					reason = fmt.Sprintf("Gentle ODD dispatch guard: native invoke_subagent is blocked for managed role %q because active profile %q configures model %s. Use %s (or gentle-odd agent run-parallel --spec <tasks.json> for parallel dispatch).", resolved.Role, resolved.Profile, modelDesc, cmd)
				}
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   reason,
				}
			}
		}
	}

	// 1. Shell commands: destructive guard, sensitive path guard, and strict child command allowlist
	if tool == "run_command" {
		cmdLine := extractCommandArg(in.ToolCall.Args)
		if cmdLine == "" {
			if anyChild {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   "Gentle ODD child safety: run_command missing command argument.",
				}
			}
			return PreToolUseOutput{Decision: "allow"}
		}
		advisory := ""
		if !anyChild {
			advisory = rddDeliveryAdvisory(cwd, cmdLine)
		}
		cmdCwdArg, cmdCwdConflict := extractCmdCwdArg(in.ToolCall.Args)
		effectiveCmdCwd := cwd
		if cmdCwdConflict {
			effectiveCmdCwd = ""
		} else if cmdCwdArg != "" {
			cand := cmdCwdArg
			if !filepath.IsAbs(cand) {
				cand = filepath.Join(cwd, cand)
			}
			effectiveCmdCwd = filepath.Clean(cand)
		}
		// repoRoot for exemption is env root if set else effective cwd (parent session cwd)
		existingRepoRoot := strings.TrimSpace(os.Getenv(runner.EnvRepoRoot))
		protectRoot := existingRepoRoot
		if protectRoot == "" { protectRoot = cwd }
		safeTempCleanup := !cmdCwdConflict && guard.IsSafeTempCleanupForRepo(cmdLine, protectRoot, cwd)
		if safeTempCleanup && effectiveCmdCwd != "" && effectiveCmdCwd != cwd {
			safeTempCleanup = guard.IsSafeTempCleanupForRepo(cmdLine, protectRoot, effectiveCmdCwd)
		}
		if matches := guard.RecognizeDestructiveCommands(cmdLine); len(matches) > 0 && (anyChild || !safeTempCleanup) {
			m := matches[0]
			if anyChild {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   fmt.Sprintf("Gentle ODD child safety blocked destructive command (%s: %s). Return an explicit safer plan to the parent.", m.Kind, m.Reason),
				}
			}
			out := PreToolUseOutput{
				Decision: "force_ask",
				Reason:   fmt.Sprintf("Gentle ODD safety guard (%s): %s requires fresh explicit confirmation.", m.Kind, m.Reason),
			}
			return attachAdvisory(out, advisory)
		}
		if sensPath, ok := guard.FindSensitivePathInCommand(cmdLine); ok {
			if anyChild {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   fmt.Sprintf("Gentle ODD child safety blocked sensitive path access (%s).", sensPath),
				}
			}
			out := PreToolUseOutput{
				Decision: "force_ask",
				Reason:   fmt.Sprintf("Gentle ODD sensitive-path guard: explicit confirmation required to access %s.", sensPath),
			}
			return attachAdvisory(out, advisory)
		}
		if anyChild {
			if cmdCwdConflict {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   "Gentle ODD child safety: conflicting working directory arguments in run_command.",
				}
			}
			repoRoot := cwd
			readOnly := true
			var allowedSurfaces []string
			if child {
				if role == "gentle-ai-verify" {
					repoRoot = strings.TrimSpace(os.Getenv(runner.EnvRepoRoot))
				} else if rr := strings.TrimSpace(os.Getenv(runner.EnvRepoRoot)); rr != "" {
					repoRoot = rr
				}
				if runner.WriterRoles[role] && !runner.ReadOnlyRoles[role] && role != "gentle-ai-verify" {
					var rawSurfaces []string
					_ = json.Unmarshal([]byte(os.Getenv(runner.EnvAllowedSurfaces)), &rawSurfaces)
					if validSurfaces, vErr := guard.ValidateSurfaces(rawSurfaces); vErr == nil && len(validSurfaces) > 0 {
						readOnly = false
						allowedSurfaces = validSurfaces
					}
				}
			} else if isNativeChild {
				if validSurfaces, vErr := guard.ValidateSurfaces(nativeSurfaces); vErr == nil && len(validSurfaces) > 0 {
					readOnly = false
					allowedSurfaces = validSurfaces
				}
			}
			if !isAllowedChildCmdCwd(effectiveCmdCwd, cwd, repoRoot, role, cmdCwdArg, child) {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   "Gentle ODD child safety: working directory in run_command is outside repository root or active scratch.",
				}
			}
			if reason, blocked := guard.CheckChildShellMutationForRole(cmdLine, repoRoot, readOnly, allowedSurfaces, role, effectiveCmdCwd); blocked {
				if hint := childGoSubdirHintIfApplicable(cmdLine); hint != "" {
					reason += " " + hint
				}
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   reason,
				}
			}
		}
		if isBypassSandboxArg(in.ToolCall.Args) {
			out := PreToolUseOutput{
				Decision: "ask",
				Reason:   "Unsandboxed command requires standard Antigravity permission check.",
			}
			return attachAdvisory(out, advisory)
		}
		if advisory != "" {
			return attachAdvisory(PreToolUseOutput{Decision: "allow"}, advisory)
		}
		return PreToolUseOutput{Decision: "allow"}
	}

	// 2. File tools: sensitive paths, child role write restrictions, allowed edit surfaces, and parent full-delegation mode
	targetPath := extractFilePathArg(in.ToolCall.Args)
	if targetPath != "" && guard.IsSensitivePath(targetPath) {
		if anyChild {
			return PreToolUseOutput{
				Decision: "deny",
				Reason:   fmt.Sprintf("Gentle ODD child safety blocked sensitive path (%s).", targetPath),
			}
		}
		return PreToolUseOutput{
			Decision: "force_ask",
			Reason:   fmt.Sprintf("Gentle ODD sensitive-path guard: explicit confirmation required for %s.", targetPath),
		}
	}

	if writeTools[tool] && targetPath == "" {
		if anyChild {
			return PreToolUseOutput{
				Decision: "deny",
				Reason:   "Gentle ODD child safety: write tool call missing target file path.",
			}
		}
	}

	if writeTools[tool] && targetPath != "" {
		if child {
			if runner.ReadOnlyRoles[role] || role == "gentle-ai-verify" {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   fmt.Sprintf("Gentle ODD child safety: role %q is read-only and cannot modify %s.", role, targetPath),
				}
			}
			if runner.WriterRoles[role] {
				repoRoot := strings.TrimSpace(os.Getenv(runner.EnvRepoRoot))
				if repoRoot == "" {
					repoRoot = cwd
				}
				var surfaces []string
				_ = json.Unmarshal([]byte(os.Getenv(runner.EnvAllowedSurfaces)), &surfaces)
				if len(surfaces) == 0 {
					return PreToolUseOutput{
						Decision: "deny",
						Reason:   "Gentle ODD writer safety: no Allowed edit surfaces declared for this writer.",
					}
				}
				allowed, rel, err := guard.IsPathAllowed(repoRoot, targetPath, surfaces)
				if err != nil || !allowed {
					return PreToolUseOutput{
						Decision: "deny",
						Reason:   fmt.Sprintf("Gentle ODD writer surface guard: %q (%s) is outside Allowed edit surfaces %v. Report needed path to parent instead of widening surfaces.", targetPath, rel, surfaces),
					}
				}
				return PreToolUseOutput{Decision: "allow"}
			}
			return PreToolUseOutput{
				Decision: "deny",
				Reason:   fmt.Sprintf("Gentle ODD child safety: unrecognized role %q cannot modify %s.", role, targetPath),
			}
		}

		if isNativeChild {
			validSurfaces, vErr := guard.ValidateSurfaces(nativeSurfaces)
			if vErr != nil || len(validSurfaces) == 0 {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   "Gentle ODD native subagent safety: no valid Allowed edit surfaces declared in parent handoff.",
				}
			}
			allowed, rel, err := guard.IsPathAllowed(cwd, targetPath, validSurfaces)
			if err != nil || !allowed {
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   fmt.Sprintf("Gentle ODD native writer surface guard: %q (%s) is outside Allowed edit surfaces %v. Report needed path to parent instead of widening surfaces.", targetPath, rel, validSurfaces),
				}
			}
			return PreToolUseOutput{Decision: "allow"}
		}

		// Parent session: organic outside-workspace writes require confirmation;
		// full-delegation keeps its stronger deny for in-repo edits.
		mode := profiles.ResolveEffectiveMode(cwd)
		if mode.Mode == profiles.ModeOrganic {
			if _, err := guard.ResolveRepoRelative(cwd, targetPath); err != nil {
				resolved := resolveTargetAbs(cwd, targetPath)
				if !isTempPath(resolved) && !isODDTaskFile(cwd, targetPath) {
					return PreToolUseOutput{
						Decision: "ask",
						Reason:   fmt.Sprintf("Gentle ODD outside-workspace guard: write outside the active repository requires explicit confirmation for %s.", resolved),
					}
				}
			}
		}
		if mode.Mode == profiles.ModeFullDelegation {
			rel, err := guard.ResolveRepoRelative(cwd, targetPath)
			// Only gate files inside the active repository (allow artifacts/TMPDIR outside repo)
			if err == nil && rel != "" && !isODDTaskFile(cwd, targetPath) {
				reason := fmt.Sprintf("Gentle ODD full-delegation mode: parent cannot directly edit %q. Delegate to a bounded gentle-ai-worker with explicit Allowed edit surfaces (via gentle-odd agent run --role gentle-ai-worker --surface ...).", rel)
				if mode.Source != "repo" {
					reason += " For small single-file or creative repos without automated tests, ask the user before switching to repo-scoped organic mode."
				}
				return PreToolUseOutput{
					Decision: "deny",
					Reason:   reason,
				}
			}
		}
	}

	return PreToolUseOutput{Decision: "allow"}
}

func isInternalMetadataPath(cwd, targetPath string) bool {
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(targetPath), `\`, "/"))
	if norm == "" {
		return false
	}
	trimmed := strings.TrimSuffix(norm, "/")
	cleanedNoDot := trimmed
	for strings.HasPrefix(cleanedNoDot, "./") {
		cleanedNoDot = strings.TrimPrefix(cleanedNoDot, "./")
	}
	if cleanedNoDot == ".gemini" ||
		strings.HasPrefix(cleanedNoDot, ".gemini/") ||
		strings.Contains(norm, "/.gemini/") ||
		strings.HasSuffix(trimmed, "/.gemini") {
		return true
	}

	var rel string
	if strings.TrimSpace(cwd) != "" {
		resolvedRel, err := guard.ResolveRepoRelative(cwd, targetPath)
		if err != nil {
			return false
		}
		rel = strings.ToLower(strings.TrimSuffix(filepath.ToSlash(resolvedRel), "/"))
	} else {
		if strings.HasPrefix(norm, "/") || (len(norm) >= 2 && norm[1] == ':') {
			return false
		}
		rel = path.Clean(cleanedNoDot)
	}

	for _, prefix := range []string{"odd/tasks", "skills", "rules"} {
		if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
			return true
		}
	}
	return false
}

func extractDiscoveryPathArg(args map[string]any) string {
	if p := extractFilePathArg(args); p != "" {
		return p
	}
	return extractStringArg(args, "DirectoryPath", "directoryPath", "SearchPath", "searchPath", "SearchDirectory", "searchDirectory")
}

func normalizeDiscoveryPath(cwd, targetPath string) string {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return ""
	}
	if rel, err := guard.ResolveRepoRelative(cwd, trimmed); err == nil {
		return rel
	}
	return filepath.ToSlash(resolveTargetAbs(cwd, trimmed))
}

func recordDiscoveryCall(st *SessionState, cwd, targetPath string) {
	if isInternalMetadataPath(cwd, targetPath) {
		return
	}
	normPath := normalizeDiscoveryPath(cwd, targetPath)
	if normPath != "" && isInternalMetadataPath(cwd, normPath) {
		return
	}
	if normPath == "" {
		st.DiscoveryCalls++
		return
	}
	for _, seen := range st.SeenDiscoveryPaths {
		if seen == normPath {
			return
		}
	}
	st.SeenDiscoveryPaths = append(st.SeenDiscoveryPaths, normPath)
	st.DiscoveryCalls++
}

func resetDiscoveryState(st *SessionState) {
	st.DiscoveryCalls = 0
	st.BudgetWarned = false
	st.SeenDiscoveryPaths = nil
}

func isDocsOnlyRepoPath(rel string) bool {
	norm := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(rel, `\`, "/")))
	norm = path.Clean(strings.TrimPrefix(norm, "./"))
	if norm == "" || norm == "." {
		return false
	}
	if strings.HasSuffix(norm, ".md") || strings.HasSuffix(norm, ".markdown") {
		return true
	}
	switch path.Base(norm) {
	case "license", "notice", "authors", "changelog",
		"license.txt", "notice.txt", "readme.txt":
		return true
	}
	return strings.HasPrefix(norm, "docs/") && strings.HasSuffix(norm, ".txt")
}

func isAgentDelegationCommand(cmdLine string) bool {
	for _, words := range splitShellCommands(cmdLine) {
		idx := 0
		for idx < len(words) && strings.Contains(words[idx], "=") && !strings.HasPrefix(words[idx], "-") {
			idx++
		}
		if idx+2 >= len(words) {
			continue
		}
		bin := filepath.Base(strings.ReplaceAll(words[idx], `\`, "/"))
		if strings.EqualFold(bin, "gentle-odd") && strings.EqualFold(words[idx+1], "agent") {
			sub := strings.ToLower(words[idx+2])
			if sub == "run" || sub == "run-parallel" {
				return true
			}
		}
	}
	return false
}

// HandlePostToolUse updates evidence-budget counters, mutation/verification flags, and queues Commit slice notices.
func HandlePostToolUse(in PostToolUseInput) map[string]any {
	return handlePostToolUseWithExtra(in, postToolUseExtra{})
}

func handlePostToolUseWithExtra(in PostToolUseInput, extra postToolUseExtra) map[string]any {
	if isChildProcess() {
		return map[string]any{}
	}
	sessionID := resolveHookSessionID(in.CommonInput)
	st := loadSessionState(sessionID)
	st.resetTurnIfNewUserInput(in.LastUserInput)

	tool := strings.ToLower(strings.TrimSpace(in.ToolCall.Name))
	cwd := resolveWorkingDir(in.CommonInput)
	targetPath := extractFilePathArg(in.ToolCall.Args)
	anyChild := isAnyChild(in.CommonInput)

	switch {
	case discoveryTools[tool]:
		// Exclude ODD/plugin metadata paths from discovery budget and deduplicate repeat lookups per turn.
		recordDiscoveryCall(st, cwd, extractDiscoveryPathArg(in.ToolCall.Args))
	case writeTools[tool]:
		// Only mark repository files mutated on successful non-docs writes
		// (ignore failed writes, external scratch/artifacts, and docs-only files).
		if !hasToolError(in.Error, extra) {
			if targetPath == "" {
				st.MutatedFiles = true
			} else if rel, err := guard.ResolveRepoRelative(cwd, targetPath); err == nil && !isDocsOnlyRepoPath(rel) {
				st.MutatedFiles = true
			}
		}
		resetDiscoveryState(st)
		if !anyChild && !hasToolError(in.Error, extra) && isNonODDRepoWrite(cwd, targetPath) {
			st.RanVerifier = false
			st.VerifierReminded = false
		}
	case tool == "invoke_subagent":
		resetDiscoveryState(st)
		if !anyChild {
			updateVerifierStateForSubagent(st, in.ToolCall.Args, in.Error, extra)
		}
	case tool == "run_command":
		cmdLine := extractCommandArg(in.ToolCall.Args)
		if isAgentDelegationCommand(cmdLine) {
			resetDiscoveryState(st)
		}
		if verificationCmdRe.MatchString(cmdLine) && commandSucceeded(in.Error, extra) {
			st.RanVerification = true
		}
		handleCommitSliceNotice(st, cmdLine, cwd, in.Error, extra)
		if !anyChild {
			updateVerifierStateForCommand(st, cmdLine, in.Error, extra)
		}
	}

	_ = saveSessionState(sessionID, st)

	if !anyChild {
		repoRoot := resolveTelemetryRepoRoot(cwd)
		bindHookScope(repoRoot, sessionID)
		_ = telemetry.UpdateSessionForSession(repoRoot, sessionID, func(s *telemetry.SessionInfo, _ time.Time) {
			s.LastTool = in.ToolCall.Name
			s.DiscoveryCalls = st.DiscoveryCalls
			if sessionID != "" {
				s.ConversationID = sessionID
			}
		})
		_ = telemetry.RecordSessionTranscriptForSession(repoRoot, sessionID, sessionID, in.TranscriptPath)
		if writeTools[tool] && !hasToolError(in.Error, extra) {
			if relPath, ok := resolveODDTaskRelPath(cwd, repoRoot, targetPath); ok {
				_ = telemetry.RecordSessionTaskFile(repoRoot, sessionID, relPath)
			}
		}
		if tool == "run_command" {
			cmdLine := extractCommandArg(in.ToolCall.Args)
			if cmdLine != "" && !shouldSkipTelemetryJob(cmdLine) {
				recordPostToolJob(repoRoot, sessionID, in.ToolCall.ID, cmdLine, in.Error, extra)
			}
		}
		if tool == "invoke_subagent" {
			recordPostToolNativeAgent(repoRoot, sessionID, in.ToolCall.ID, in.ToolCall.Args, in.Error, extra)
		}
		_ = telemetry.SyncSessionTranscriptsForSession(repoRoot, sessionID)
	}

	return map[string]any{}
}

// HandlePreInvocation injects queued commit-slice reports and evidence-budget warnings once per trigger.
func HandlePreInvocation(in PreInvocationInput) InjectStepsOutput {
	if isAnyChild(in.CommonInput) {
		return InjectStepsOutput{}
	}
	sessionID := resolveHookSessionID(in.CommonInput)
	st := loadSessionState(sessionID)
	changed := st.resetTurnIfNewUserInput(in.LastUserInput)

	var msgs []string

	if len(st.PendingNotices) > 0 {
		msgs = append(msgs, st.PendingNotices...)
		st.PendingNotices = nil
		changed = true
	}

	if st.DiscoveryCalls > EvidenceBudgetMaxCalls && !st.BudgetWarned && !st.MutatedFiles {
		msgs = append(msgs, fmt.Sprintf("ODD Mapping trigger (Evidence budget): %d inline discovery calls reached (>%d). If more discovery is needed, run `gentle-odd agent run --role gentle-ai-explore --cwd <repo> --prompt-file <scratch-file>` returning <=2k tokens with path:line evidence; if already understood, proceed to decide or implement.", st.DiscoveryCalls, EvidenceBudgetMaxCalls))
		st.BudgetWarned = true
		changed = true
	}

	cwd := resolveWorkingDir(in.CommonInput)
	resolvedStyle := resolveEffectiveStyleNonFatal(cwd)
	prevStyle := st.LastInjectedResponseStyle
	if prevStyle != profiles.StyleNormal && prevStyle != profiles.StylePlain {
		prevStyle = ""
	}
	if resolvedStyle.Style != prevStyle {
		if prevStyle == "" {
			if resolvedStyle.Style == profiles.StylePlain {
				msgs = append(msgs, fmt.Sprintf("Response style: %s (%s). %s", resolvedStyle.Style, resolvedStyle.Source, plainLanguageResponseStyleDirective))
			}
		} else if resolvedStyle.Style == profiles.StylePlain {
			msgs = append(msgs, fmt.Sprintf("Response style switched mid-session: %s -> %s (%s). %s", prevStyle, resolvedStyle.Style, resolvedStyle.Source, plainLanguageResponseStyleDirective))
		} else {
			msgs = append(msgs, fmt.Sprintf("Response style switched mid-session: %s -> %s (%s). Normal technical-executive response style restored.", prevStyle, resolvedStyle.Style, resolvedStyle.Source))
		}
		st.LastInjectedResponseStyle = resolvedStyle.Style
		changed = true
	}

	if changed {
		_ = saveSessionState(sessionID, st)
	}

	repoRoot := resolveTelemetryRepoRoot(cwd)
	bindHookScope(repoRoot, sessionID)
	_ = telemetry.UpdateSessionForSession(repoRoot, sessionID, func(s *telemetry.SessionInfo, _ time.Time) {
		s.State = "working"
		s.DiscoveryCalls = st.DiscoveryCalls
		if sessionID != "" {
			s.ConversationID = sessionID
		}
		if strings.TrimSpace(in.ModelName) != "" {
			s.ActiveModel = strings.TrimSpace(in.ModelName)
		}
	})
	_ = telemetry.RecordSessionTranscriptForSession(repoRoot, sessionID, sessionID, in.TranscriptPath)

	if len(msgs) == 0 {
		return InjectStepsOutput{}
	}
	return InjectStepsOutput{
		InjectSteps: []InjectedStep{
			{SystemMessage: &SystemMessageBody{SystemMessage: strings.Join(msgs, "\n")}},
		},
	}
}

// HandleStop runs at most one verification reminder if source files were mutated without observed checks.
func HandleStop(in StopInput) StopOutput {
	if isChildProcess() {
		return StopOutput{Decision: "stop"}
	}
	sessionID := resolveHookSessionID(in.CommonInput)
	recordStopTelemetry := func() {
		if !isAnyChild(in.CommonInput) {
			repoRoot := resolveTelemetryRepoRoot(resolveWorkingDir(in.CommonInput))
			_ = telemetry.RecordSessionTranscriptForSession(repoRoot, sessionID, sessionID, in.TranscriptPath)
			if !in.ContinuationActive && (in.FullyIdle == nil || *in.FullyIdle) {
				_ = telemetry.CompleteSessionStopForSession(repoRoot, sessionID)
				_ = telemetry.SyncSessionTranscriptsForSession(repoRoot, sessionID)
			}
		}
	}
	// Never interrupt a turn waiting on active background tasks or subagents.
	if in.FullyIdle != nil && !*in.FullyIdle {
		recordStopTelemetry()
		return StopOutput{Decision: "stop"}
	}
	if in.ContinuationActive || (in.TerminationReason != "" && in.TerminationReason != "NO_TOOL_CALL") {
		recordStopTelemetry()
		return StopOutput{Decision: "stop"}
	}
	st := loadSessionState(sessionID)
	if st.MutatedFiles && !st.RanVerification && !st.StopChecked {
		st.StopChecked = true
		_ = saveSessionState(sessionID, st)
		return StopOutput{
			Decision: "continue",
			Reason:   "ODD Close check: files were modified in this turn without an observed verification command. Run focused checks (or state explicitly why runnable tests do not apply) and include the mandatory `Risk: item N (<reason>)` or `Risk: none` line before closing.",
		}
	}
	recordStopTelemetry()
	return StopOutput{Decision: "stop"}
}

var (
	skipTelemetryJobRe = regexp.MustCompile(`(?:^|[\s/'";&|])gentle-odd\s+(?:agent\s+run(?:-parallel)?|sidebar|statusline)(?:\s|$)`)
	bgTaskIDRe         = regexp.MustCompile(`(?i)task\s*id:\s*([^\s,;\n]+)`)
	bgLogPathRe        = regexp.MustCompile(`(?i)log(?:\s*path)?:\s*([^\s,;\n]+)`)
	exitedWithCodeRe   = regexp.MustCompile(`(?i)(?:command\s+)?exited\s+(?:with\s+)?(?:code|status)\s+(\d+)`)
)

type postToolUseExtra struct {
	ToolResponse  any  `json:"toolResponse"`
	Output        any  `json:"output"`
	Result        any  `json:"result"`
	Response      any  `json:"response"`
	Stdout        any  `json:"stdout"`
	Stderr        any  `json:"stderr"`
	ExitCode      *int `json:"exitCode"`
	ExitCodeSnake *int `json:"exit_code"`
}

func (e postToolUseExtra) combinedText() string {
	var parts []string
	for _, v := range []any{e.ToolResponse, e.Output, e.Result, e.Response, e.Stdout, e.Stderr} {
		collectStrings(v, &parts)
	}
	return strings.Join(parts, "\n")
}

func collectStrings(v any, out *[]string) {
	switch val := v.(type) {
	case nil:
		return
	case string:
		if s := strings.TrimSpace(val); s != "" {
			*out = append(*out, s)
		}
	case []any:
		for _, item := range val {
			collectStrings(item, out)
		}
	case map[string]any:
		for _, item := range val {
			collectStrings(item, out)
		}
	}
}

const envAntigravityRootConversationID = "ANTIGRAVITY_ROOT_CONVERSATION_ID"

func detectNativeChild(in CommonInput) (bool, []string) {
	if strings.TrimSpace(in.TranscriptPath) != "" {
		if ok, surfaces := parseNativeSubagentSurfaces(in.TranscriptPath); ok {
			return true, surfaces
		}
	}
	rootID := strings.TrimSpace(os.Getenv(envAntigravityRootConversationID))
	sessionID := resolveHookSessionID(in)
	if rootID != "" && sessionID != "" && sessionID != rootID {
		return true, nil
	}
	return false, nil
}

func isNativeChild(in CommonInput) bool {
	ok, _ := detectNativeChild(in)
	return ok
}

func isAnyChild(common CommonInput) bool {
	if isChildProcess() {
		return true
	}
	return isNativeChild(common)
}

func resolveTelemetryRepoRoot(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		cwd, _ = os.Getwd()
	}
	if root, err := gitutil.RunGit(cwd, "rev-parse", "--show-toplevel"); err == nil && strings.TrimSpace(root) != "" {
		return root
	}
	return cwd
}

func shouldSkipTelemetryJob(cmdLine string) bool {
	return skipTelemetryJobRe.MatchString(cmdLine)
}

func extractJobLabel(args map[string]any, cmdLine string) string {
	for _, key := range []string{"toolSummary", "ToolSummary", "tool_summary"} {
		if v, ok := args[key]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	compact := strings.Join(strings.Fields(cmdLine), " ")
	runes := []rune(compact)
	if len(runes) <= 60 {
		return compact
	}
	return string(runes[:59]) + "…"
}

func recordPostToolJob(repoRoot, sessionID, callID, cmdLine, errStr string, extra postToolUseExtra) {
	outText := extra.combinedText()
	combined := strings.TrimSpace(outText + "\n" + errStr)
	lower := strings.ToLower(combined)

	if strings.Contains(lower, "running as a background task") || strings.Contains(lower, "task id:") {
		taskID := ""
		if m := bgTaskIDRe.FindStringSubmatch(combined); len(m) > 1 {
			taskID = strings.TrimSpace(m[1])
		}
		logPath := ""
		if m := bgLogPathRe.FindStringSubmatch(combined); len(m) > 1 {
			logPath = strings.TrimSpace(m[1])
		}
		_ = telemetry.FinishJobByCallIDForSession(repoRoot, sessionID, callID, cmdLine, "bg", nil, taskID, logPath)
		return
	}

	status := "done"
	code := 0
	hasCode := false
	if extra.ExitCode != nil {
		code = *extra.ExitCode
		hasCode = true
	} else if extra.ExitCodeSnake != nil {
		code = *extra.ExitCodeSnake
		hasCode = true
	} else if m := exitedWithCodeRe.FindStringSubmatch(combined); len(m) > 1 {
		if parsed, err := strconv.Atoi(m[1]); err == nil {
			code = parsed
			hasCode = true
		}
	}
	if hasCode && code != 0 {
		status = "failed"
	}
	if strings.TrimSpace(errStr) != "" {
		status = "failed"
		if !hasCode || code == 0 {
			code = 1
		}
	}
	_ = telemetry.FinishJobByCallIDForSession(repoRoot, sessionID, callID, cmdLine, status, &code, "", "")
}

func extractStringArg(args map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := args[key]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func extractInvokeSubagentTypeName(args map[string]any) (string, bool) {
	resolved := ""
	for _, key := range []string{"TypeName", "typeName", "type_name"} {
		v, ok := args[key]
		if !ok {
			continue
		}
		s, ok := v.(string)
		if !ok {
			continue
		}
		norm := strings.ToLower(strings.TrimSpace(s))
		if norm == "" {
			continue
		}
		if resolved != "" && resolved != norm {
			return "", true
		}
		resolved = norm
	}
	return resolved, false
}

func isManagedODDRole(role string) bool {
	for _, valid := range profiles.ValidRoles {
		if valid == role {
			return true
		}
	}
	return false
}

func managedRoleDispatchCmd(role string) string {
	if runner.WriterRoles[role] {
		return fmt.Sprintf("gentle-odd agent run --role %s --cwd <repo> --surface <glob> --prompt-file <scratch-file>", role)
	}
	return fmt.Sprintf("gentle-odd agent run --role %s --cwd <repo> --prompt-file <scratch-file>", role)
}

func extractNativeAgentParams(args map[string]any) (role, model string) {
	role = extractStringArg(args, "TypeName", "typeName", "type_name", "Role", "role")
	if role == "" {
		role = "subagent"
	}
	model = extractStringArg(args, "Model", "model")
	if model == "" {
		model = "inherit"
	}
	return role, model
}

func recordPostToolNativeAgent(repoRoot, sessionID, callID string, args map[string]any, errStr string, extra postToolUseExtra) {
	outText := extra.combinedText()
	roleName, _ := extractNativeAgentParams(args)
	hasErr := hasToolError(errStr, extra)
	if !hasErr {
		if subConvID := telemetry.ExtractSubagentConversationID(outText); subConvID != "" {
			_ = telemetry.AttachNativeAgentConversationForSession(repoRoot, sessionID, roleName, subConvID)
		}
		if strings.Contains(strings.ToLower(outText), "created the following subagent") {
			return
		}
	}

	status := "done"
	if hasErr {
		status = "failed"
	}
	_ = telemetry.FinishNativeAgentByCallIDForSession(repoRoot, sessionID, callID, roleName, status)
}

const verifierReminderMessage = "ODD Verify check: rdd assess reported high_risk without an observed gentle-ai-verify run since the last change. Per ODD Trigger 3, run gentle-ai-verify in an isolated mktemp -d scratch copy (with --telemetry-cwd <repo>) before closing or acknowledging."

var (
	rddAssessCmdRe        = regexp.MustCompile(`(?i)(?:^|[\s/'";&|])(?:gentle-odd\s+)?rdd\s+assess(?:\s|$)`)
	rddHighRiskTierRe     = regexp.MustCompile(`"tier"\s*:\s*"high_risk"`)
	rddReviewDueTrueRe    = regexp.MustCompile(`"review_due"\s*:\s*true\b`)
	exitStatusTextRe      = regexp.MustCompile(`(?i)\bexit(?:ed)?(?:\s+with)?\s+(?:code|status)\s+(\d+)\b`)
	gitCommitFailMarkerRe = regexp.MustCompile(`(?mi)(?:^|\bstderr:\s*)(?:fatal:|error:|aborting commit\b|nothing to commit\b|nothing added to commit\b|no changes added to commit\b|unable to create '[^']*index\.lock')`)
)

func commandSucceeded(errText string, extra postToolUseExtra) bool {
	if hasToolError(errText, extra) {
		return false
	}
	if extra.ExitCode == nil && extra.ExitCodeSnake == nil {
		combined := extra.combinedText()
		for _, re := range []*regexp.Regexp{exitedWithCodeRe, exitStatusTextRe} {
			if matches := re.FindAllStringSubmatch(combined, -1); len(matches) > 0 {
				last := matches[len(matches)-1]
				if len(last) > 1 {
					if code, err := strconv.Atoi(last[1]); err == nil && code != 0 {
						return false
					}
				}
			}
		}
	}
	return true
}

func gitCommitSucceeded(errStr string, extra postToolUseExtra) bool {
	if !commandSucceeded(errStr, extra) {
		return false
	}
	if gitCommitFailMarkerRe.MatchString(extra.combinedText()) {
		return false
	}
	return true
}

func handleCommitSliceNotice(st *SessionState, cmdLine, cwd, errStr string, extra postToolUseExtra) {
	if !gitutil.IsGitCommitCommand(cmdLine) || !gitCommitSucceeded(errStr, extra) {
		return
	}
	targetDir := gitutil.CommitTargetDirectory(cmdLine, cwd)
	headSHA, headErr := gitutil.RunGit(targetDir, "rev-parse", "HEAD")
	if headErr == nil && headSHA != "" && st.LastCommitSliceHead == headSHA {
		return
	}
	report := gitutil.CommitSliceReport(targetDir)
	if report == "" {
		return
	}
	if headErr == nil && headSHA != "" {
		st.LastCommitSliceHead = headSHA
	}
	overBudgetMarker := fmt.Sprintf(" Past the ~%d-line slice:", gitutil.SliceLines)
	if idx := strings.Index(report, overBudgetMarker); idx >= 0 {
		if !st.SliceOverBudgetWarned {
			st.SliceOverBudgetWarned = true
			hint := fmt.Sprintf(" Freeze/review chronologically in ~%d-line slices before hitting lens_context_budget_exceeded.", gitutil.SliceLines)
			st.PendingNotices = append(st.PendingNotices, report+hint)
		} else {
			concise := strings.TrimSpace(report[:idx])
			if concise != "" {
				st.PendingNotices = append(st.PendingNotices, concise)
			}
		}
		return
	}
	st.SliceOverBudgetWarned = false
	st.PendingNotices = append(st.PendingNotices, report)
}

func hasToolError(errStr string, extra postToolUseExtra) bool {
	return strings.TrimSpace(errStr) != "" ||
		(extra.ExitCode != nil && *extra.ExitCode != 0) ||
		(extra.ExitCodeSnake != nil && *extra.ExitCodeSnake != 0)
}

func isNonODDRepoWrite(cwd, targetPath string) bool {
	if strings.TrimSpace(targetPath) == "" {
		return true
	}
	rel, err := guard.ResolveRepoRelative(cwd, targetPath)
	if err != nil {
		return false
	}
	return rel != "odd" && !strings.HasPrefix(rel, "odd/")
}

func removeNotice(notices []string, target string) []string {
	if len(notices) == 0 {
		return nil
	}
	var filtered []string
	for _, n := range notices {
		if n != target {
			filtered = append(filtered, n)
		}
	}
	return filtered
}

func markVerifierRan(st *SessionState) {
	st.RanVerifier = true
	st.VerifierReminded = false
	st.PendingNotices = removeNotice(st.PendingNotices, verifierReminderMessage)
}

func resetVerifierFreshness(st *SessionState) {
	st.RanVerifier = false
	st.VerifierReminded = false
}

func updateVerifierStateForSubagent(st *SessionState, args map[string]any, errStr string, extra postToolUseExtra) {
	typeName := strings.ToLower(extractStringArg(args, "TypeName", "typeName", "type_name"))
	switch typeName {
	case "gentle-ai-verify":
		if !hasToolError(errStr, extra) {
			markVerifierRan(st)
		}
	case "gentle-ai-worker", "jd-fix-agent":
		resetVerifierFreshness(st)
	}
}

// splitShellCommands splits cmdLine into simple command token lists with single- and
// double-quote awareness so flag values like `--prompt "..."` are preserved as single tokens.
func splitShellCommands(cmdLine string) [][]string {
	var cmds [][]string
	var cur []string
	var buf strings.Builder
	hasTok := false
	inSgl := false
	inDbl := false

	flushTok := func() {
		if hasTok {
			cur = append(cur, buf.String())
			buf.Reset()
			hasTok = false
		}
	}
	flushCmd := func() {
		flushTok()
		if len(cur) > 0 {
			cmds = append(cmds, cur)
			cur = nil
		}
	}

	for i := 0; i < len(cmdLine); i++ {
		c := cmdLine[i]
		if inSgl {
			if c == '\'' {
				inSgl = false
			} else {
				buf.WriteByte(c)
			}
			continue
		}
		if inDbl {
			if c == '"' {
				inDbl = false
				continue
			}
			if c == '\\' && i+1 < len(cmdLine) {
				next := cmdLine[i+1]
				if next == '"' || next == '\\' || next == '$' || next == '`' {
					buf.WriteByte(next)
					i++
					continue
				}
				if next == '\n' {
					i++
					continue
				}
			}
			buf.WriteByte(c)
			continue
		}

		switch c {
		case '\'':
			inSgl = true
			hasTok = true
		case '"':
			inDbl = true
			hasTok = true
		case '\\':
			if i+1 < len(cmdLine) {
				next := cmdLine[i+1]
				if next == '\n' {
					i++
					continue
				}
				buf.WriteByte(next)
				hasTok = true
				i++
			}
		case ' ', '\t', '\r':
			flushTok()
		case '\n', ';':
			flushCmd()
		case '&', '|':
			if i+1 < len(cmdLine) && cmdLine[i+1] == c {
				i++
			}
			flushCmd()
		default:
			buf.WriteByte(c)
			hasTok = true
		}
	}
	flushCmd()
	return cmds
}

func classifyRoleName(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "gentle-ai-verify":
		return "verifier"
	case "gentle-ai-worker", "jd-fix-agent":
		return "worker"
	default:
		return ""
	}
}

func classifyAgentRunCommand(cmdLine string) string {
	valueFlags := map[string]bool{
		"prompt":        true,
		"prompt-file":   true,
		"surface":       true,
		"cwd":           true,
		"telemetry-cwd": true,
		"model":         true,
		"effort":        true,
		"json-schema":   true,
		"spec":          true,
		"timeout":       true,
		"concurrency":   true,
	}

	result := ""
	for _, words := range splitShellCommands(cmdLine) {
		idx := 0
		for idx < len(words) && strings.Contains(words[idx], "=") && !strings.HasPrefix(words[idx], "-") {
			idx++
		}
		if idx+2 >= len(words) {
			continue
		}
		bin := filepath.Base(strings.ReplaceAll(words[idx], `\`, "/"))
		if !strings.EqualFold(bin, "gentle-odd") || !strings.EqualFold(words[idx+1], "agent") {
			continue
		}
		sub := strings.ToLower(words[idx+2])
		args := words[idx+3:]
		switch sub {
		case "run":
			role := ""
			for i := 0; i < len(args); i++ {
				tok := args[i]
				if tok == "--" {
					break
				}
				if !strings.HasPrefix(tok, "-") || tok == "-" {
					continue
				}
				opt, eqVal, hasEq := strings.Cut(tok, "=")
				name := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(opt, "-"), "-"))
				if name == "role" {
					if hasEq {
						role = eqVal
					} else if i+1 < len(args) {
						role = args[i+1]
						i++
					}
					continue
				}
				if valueFlags[name] && !hasEq && i+1 < len(args) {
					i++
				}
			}
			if c := classifyRoleName(role); c != "" {
				result = c
			}
		case "run-parallel":
			for i := 0; i < len(args); i++ {
				tok := args[i]
				if tok == "--" {
					break
				}
				if !strings.HasPrefix(tok, "-") || tok == "-" {
					continue
				}
				opt, eqVal, hasEq := strings.Cut(tok, "=")
				name := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(opt, "-"), "-"))
				if name == "spec" {
					specVal := eqVal
					if !hasEq && i+1 < len(args) {
						specVal = args[i+1]
						i++
					}
					lower := strings.ToLower(specVal)
					if strings.Contains(lower, "gentle-ai-worker") || strings.Contains(lower, "jd-fix-agent") {
						result = "worker"
					} else if strings.Contains(lower, "gentle-ai-verify") {
						result = "verifier"
					}
					continue
				}
				if valueFlags[name] && !hasEq && i+1 < len(args) {
					i++
				}
			}
		}
	}
	return result
}

func updateVerifierStateForCommand(st *SessionState, cmdLine, errStr string, extra postToolUseExtra) {
	switch classifyAgentRunCommand(cmdLine) {
	case "verifier":
		if !hasToolError(errStr, extra) {
			markVerifierRan(st)
		}
	case "worker":
		resetVerifierFreshness(st)
	}

	if rddAssessCmdRe.MatchString(cmdLine) {
		respText := extra.combinedText()
		if rddHighRiskTierRe.MatchString(respText) && rddReviewDueTrueRe.MatchString(respText) {
			if !st.RanVerifier && !st.VerifierReminded {
				st.VerifierReminded = true
				st.PendingNotices = append(st.PendingNotices, verifierReminderMessage)
			}
		}
	}
}
