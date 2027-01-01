package sidebar

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/telemetry"
)

const (
	statuslineMaxStdinBytes       = 256 * 1024
	statuslineGitTimeout          = 500 * time.Millisecond
	statuslineTrackedDirtyTimeout = 300 * time.Millisecond
	rddVerdictCacheTTL            = 5 * time.Minute
)

var (
	statuslineProbeMu        sync.RWMutex
	statuslineNowFn          = time.Now
	statuslineTrackedDirtyFn = defaultStatuslineHasTrackedDirty
)

func currentStatuslineNowFn() func() time.Time {
	statuslineProbeMu.RLock()
	defer statuslineProbeMu.RUnlock()
	return statuslineNowFn
}

func currentStatuslineTrackedDirtyFn() func(repoRoot string) bool {
	statuslineProbeMu.RLock()
	defer statuslineProbeMu.RUnlock()
	return statuslineTrackedDirtyFn
}

func defaultStatuslineHasTrackedDirty(repoRoot string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), statuslineTrackedDirtyTimeout)
	defer cancel()
	out, err := runGitTimeout(ctx, repoRoot, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return true
	}
	return strings.TrimSpace(out) != ""
}

func isLiveRDDReceiptStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "correction_required", "escalated", "frozen", "approved", "acknowledged":
		return true
	default:
		return false
	}
}

// StatuslineData represents the structured statusline output emitted by `gentle-odd statusline --json`.
type StatuslineData struct {
	RepoRoot      string `json:"repo_root"`
	Mode          string `json:"mode"`
	ResponseStyle string `json:"response_style,omitempty"`
	Lang          string `json:"lang,omitempty"`
	Model      string `json:"model,omitempty"`
	ShortModel string `json:"short_model,omitempty"`
	ContextPct int    `json:"context_pct"`
	ContextBar string `json:"context_bar,omitempty"`
	Branch     string `json:"branch,omitempty"`
	RDDStatus  string `json:"rdd_status,omitempty"`
	RDDLabel   string `json:"rdd_label,omitempty"`
	Rendered   string `json:"rendered"`
}

type statuslineInput struct {
	Model          string
	ContextPct     int
	WorkspaceDir   string
	ConversationID string
	TranscriptPath string
}

type rawStatuslinePayload struct {
	Model          json.RawMessage   `json:"model"`
	ModelID        string            `json:"model_id"`
	ModelName      string            `json:"model_name"`
	ConversationID string            `json:"conversation_id"`
	ConvIDCamel    string            `json:"conversationId"`
	SessionID      string            `json:"session_id"`
	SessionIDCamel string            `json:"sessionId"`
	TranscriptPath string            `json:"transcript_path"`
	TranscriptCaml string            `json:"transcriptPath"`
	ContextWindow  *rawContextWindow `json:"context_window"`
	Context        *rawContextWindow `json:"context"`
	ContextPct     *float64          `json:"context_pct"`
	ContextPercent *float64          `json:"context_percent"`
	ContextUsedPct *float64          `json:"context_used_percentage"`
	Workspace      *rawWorkspace     `json:"workspace"`
	Cwd            string            `json:"cwd"`
}

type rawWorkspace struct {
	CurrentDir string `json:"current_dir"`
	ProjectDir string `json:"project_dir"`
}

type rawContextWindow struct {
	UsedPercentage    *float64        `json:"used_percentage"`
	UsedFraction      *float64        `json:"used_fraction"`
	CurrentUsage      json.RawMessage `json:"current_usage"`
	ContextWindowSize *float64        `json:"context_window_size"`
	Size              *float64        `json:"size"`
	MaxTokens         *float64        `json:"max_tokens"`
}

// RunStatusline executes `gentle-odd statusline` using os.Stdin and os.Stdout.
func RunStatusline(args []string) error {
	return RunStatuslineCLI(args, os.Stdin, os.Stdout)
}

// RunStatuslineCLI reads optional `agy` statusLine JSON from stdin, mirrors active model and
// context percentage into live telemetry for the right sidebar, and renders a single-line status bar.
func RunStatuslineCLI(args []string, stdin io.Reader, stdout io.Writer) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	fs := flag.NewFlagSet("statusline", flag.ContinueOnError)
	cwdFlag := fs.String("cwd", "", "workspace directory fallback")
	langFlag := fs.String("lang", "", "UI language (en|es)")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	jsonFlag := fs.Bool("json", false, "print structured statusline data as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if raw := strings.TrimSpace(*langFlag); raw != "" && telemetry.NormalizeUILang(raw) == "" {
		return fmt.Errorf("invalid --lang %q: expected \"en\" or \"es\"", raw)
	}
	lang, _ := ResolveLang(*langFlag)

	rawStdin := readStatuslineStdin(stdin)
	parsed := parseStatuslineJSON(rawStdin)

	workDir := strings.TrimSpace(parsed.WorkspaceDir)
	if workDir == "" {
		workDir = strings.TrimSpace(*cwdFlag)
	}
	if workDir == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			workDir = wd
		} else {
			workDir = "."
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), statuslineGitTimeout)
	defer cancel()

	repoRoot, branch := resolveStatuslineRepo(ctx, workDir)

	sessionID := parsed.ConversationID
	if sessionID == "" {
		sessionID = telemetry.ActiveSessionIDFromEnv()
	}

	// Best-effort live telemetry mirror for the right sidebar; never fail rendering on disk error.
	if parsed.Model != "" || parsed.ContextPct >= 0 || sessionID != "" || parsed.TranscriptPath != "" {
		_ = telemetry.RecordStatuslineUpdate(repoRoot, sessionID, parsed.Model, parsed.ContextPct, parsed.ContextPct >= 0, sessionID, parsed.TranscriptPath)
	}
	if scopeID := telemetry.ActiveScopeIDFromEnv(); scopeID != "" && sessionID != "" {
		_ = telemetry.BindScope(scopeID, repoRoot, sessionID)
	}

	eff := profiles.ResolveEffectiveMode(repoRoot)
	mode := sanitizeSingleLine(strings.TrimSpace(eff.Mode))
	if mode == "" {
		mode = "organic"
	}

	responseStyle := profiles.StyleNormal
	if effStyle, err := profiles.ResolveEffectiveStyle(repoRoot); err == nil && effStyle.Style != "" {
		responseStyle = effStyle.Style
	}

	rddStatus := resolveFastRDDStatus(repoRoot)

	data := StatuslineData{
		RepoRoot:      repoRoot,
		Mode:          mode,
		ResponseStyle: responseStyle,
		Lang:          lang,
		Model:      parsed.Model,
		ShortModel: ShortModelName(parsed.Model),
		ContextPct: parsed.ContextPct,
		Branch:     branch,
		RDDStatus:  rddStatus,
		RDDLabel:   formatStatuslineRDDBadgeLabel(rddStatus, lang),
	}
	if data.ContextPct >= 0 {
		data.ContextBar = RenderHBar(float64(data.ContextPct), 10, false, "ctx")
	}
	data.Rendered = renderStatuslineForLang(data, false, lang)

	if *jsonFlag {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(data)
	}

	color := statuslineColorEnabled(*noColor)
	_, err := fmt.Fprintln(stdout, renderStatuslineForLang(data, color, lang))
	return err
}

func readStatuslineStdin(stdin io.Reader) []byte {
	if stdin == nil {
		return nil
	}
	if f, ok := stdin.(*os.File); ok && cliout.IsTerminal(f) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(stdin, statuslineMaxStdinBytes))
	if err != nil {
		return nil
	}
	return data
}

func parseStatuslineJSON(raw []byte) statuslineInput {
	out := statuslineInput{ContextPct: -1}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return out
	}

	var payload rawStatuslinePayload
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return out
	}

	out.Model = extractStatuslineModel(payload.Model, payload.ModelID, payload.ModelName)
	out.ContextPct = extractStatuslineContextPct(&payload)
	out.WorkspaceDir = extractStatuslineWorkspace(&payload)
	out.ConversationID = firstNonEmptyTrimmed(payload.ConversationID, payload.ConvIDCamel, payload.SessionID, payload.SessionIDCamel)
	out.TranscriptPath = firstNonEmptyTrimmed(payload.TranscriptPath, payload.TranscriptCaml)
	return out
}

func firstNonEmptyTrimmed(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func extractStatuslineModel(rawModel json.RawMessage, modelID, modelName string) string {
	if len(rawModel) > 0 {
		var s string
		if err := json.Unmarshal(rawModel, &s); err == nil {
			if clean := sanitizeSingleLine(strings.TrimSpace(s)); clean != "" {
				return clean
			}
		}
		var obj struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			Name        string `json:"name"`
		}
		if err := json.Unmarshal(rawModel, &obj); err == nil {
			for _, cand := range []string{obj.ID, obj.DisplayName, obj.Name} {
				if clean := sanitizeSingleLine(strings.TrimSpace(cand)); clean != "" {
					return clean
				}
			}
		}
	}
	for _, cand := range []string{modelID, modelName} {
		if clean := sanitizeSingleLine(strings.TrimSpace(cand)); clean != "" {
			return clean
		}
	}
	return ""
}

func extractStatuslineContextPct(p *rawStatuslinePayload) int {
	if p == nil {
		return -1
	}
	if pct, ok := extractWindowPct(p.ContextWindow); ok {
		return pct
	}
	if pct, ok := extractWindowPct(p.Context); ok {
		return pct
	}
	for _, ptr := range []*float64{p.ContextPct, p.ContextPercent, p.ContextUsedPct} {
		if pct, ok := validStatuslinePct(ptr); ok {
			return pct
		}
	}
	return -1
}

func validStatuslinePct(v *float64) (int, bool) {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return -1, false
	}
	return int(math.Round(clampPct(*v))), true
}

func extractWindowPct(w *rawContextWindow) (int, bool) {
	if w == nil {
		return -1, false
	}
	if pct, ok := validStatuslinePct(w.UsedPercentage); ok {
		return pct, true
	}
	if w.UsedFraction != nil && !math.IsNaN(*w.UsedFraction) && !math.IsInf(*w.UsedFraction, 0) && *w.UsedFraction >= 0 {
		return int(math.Round(clampPct(*w.UsedFraction * 100.0))), true
	}

	var size float64
	for _, ptr := range []*float64{w.ContextWindowSize, w.Size, w.MaxTokens} {
		if ptr != nil && !math.IsNaN(*ptr) && !math.IsInf(*ptr, 0) && *ptr > 0 {
			size = *ptr
			break
		}
	}
	if size <= 0 || len(w.CurrentUsage) == 0 {
		return -1, false
	}

	var num float64
	if err := json.Unmarshal(w.CurrentUsage, &num); err == nil && !math.IsNaN(num) && !math.IsInf(num, 0) && num >= 0 {
		return int(math.Round(clampPct((num / size) * 100.0))), true
	}

	var uObj struct {
		TotalTokens              *float64 `json:"total_tokens"`
		InputTokens              *float64 `json:"input_tokens"`
		CacheCreationInputTokens *float64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     *float64 `json:"cache_read_input_tokens"`
		OutputTokens             *float64 `json:"output_tokens"`
	}
	if err := json.Unmarshal(w.CurrentUsage, &uObj); err == nil {
		if uObj.TotalTokens != nil && !math.IsNaN(*uObj.TotalTokens) && !math.IsInf(*uObj.TotalTokens, 0) && *uObj.TotalTokens >= 0 {
			return int(math.Round(clampPct((*uObj.TotalTokens / size) * 100.0))), true
		}
		var sum float64
		hasAny := false
		for _, ptr := range []*float64{uObj.InputTokens, uObj.CacheCreationInputTokens, uObj.CacheReadInputTokens} {
			if ptr != nil && !math.IsNaN(*ptr) && !math.IsInf(*ptr, 0) && *ptr >= 0 {
				sum += *ptr
				hasAny = true
			}
		}
		if !hasAny && uObj.OutputTokens != nil && !math.IsNaN(*uObj.OutputTokens) && !math.IsInf(*uObj.OutputTokens, 0) && *uObj.OutputTokens >= 0 {
			sum = *uObj.OutputTokens
			hasAny = true
		}
		if hasAny {
			return int(math.Round(clampPct((sum / size) * 100.0))), true
		}
	}

	return -1, false
}

func extractStatuslineWorkspace(p *rawStatuslinePayload) string {
	if p == nil {
		return ""
	}
	if p.Workspace != nil {
		if d := strings.TrimSpace(p.Workspace.CurrentDir); d != "" {
			return d
		}
		if d := strings.TrimSpace(p.Workspace.ProjectDir); d != "" {
			return d
		}
	}
	return strings.TrimSpace(p.Cwd)
}

func resolveStatuslineRepo(ctx context.Context, workDir string) (repoRoot, branch string) {
	if paths, ok := gitutil.ResolveRepoPaths(workDir); ok {
		repoRoot = telemetry.CanonicalRepoRoot(paths.RepoRoot)
		branch = sanitizeSingleLine(strings.TrimSpace(paths.Branch))
		if branch == "" {
			branch = resolveGitBranchFallback(ctx, repoRoot)
		}
		return repoRoot, branch
	}

	canon := telemetry.CanonicalRepoRoot(workDir)
	top, err := runGitTimeout(ctx, canon, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return canon, ""
	}
	repoRoot = telemetry.CanonicalRepoRoot(top)
	return repoRoot, resolveGitBranchFallback(ctx, repoRoot)
}

func resolveGitBranchFallback(ctx context.Context, repoRoot string) string {
	br, err := runGitTimeout(ctx, repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err == nil && br == "HEAD" {
		if short, sErr := runGitTimeout(ctx, repoRoot, "rev-parse", "--short", "HEAD"); sErr == nil && short != "" {
			br = short
		}
	}
	return sanitizeSingleLine(strings.TrimSpace(br))
}

func resolveFastRDDStatus(repoRoot string) string {
	mode := sanitizeSingleLine(strings.TrimSpace(rdd.ResolveMode(repoRoot).Mode))
	if strings.EqualFold(mode, "off") {
		return "off"
	}
	fast := sanitizeSingleLine(strings.TrimSpace(rdd.FastStatus(repoRoot)))
	if isLiveRDDReceiptStatus(fast) {
		return fast
	}
	if fast == "" || strings.EqualFold(fast, "stale") {
		curHead := strings.TrimSpace(rdd.ReadGitHeadSHA(repoRoot))
		if curHead != "" {
			if cached, ok := telemetry.LoadRDDVerdict(repoRoot); ok && strings.EqualFold(strings.TrimSpace(cached.HeadSHA), curHead) {
				st := sanitizeSingleLine(strings.TrimSpace(cached.Status))
				if st != "" && !strings.EqualFold(st, "unavailable") && !strings.EqualFold(st, "stale") && !cached.UpdatedAt.IsZero() {
					age := currentStatuslineNowFn()().Sub(cached.UpdatedAt)
					if age >= -time.Minute && age <= rddVerdictCacheTTL && !currentStatuslineTrackedDirtyFn()(repoRoot) {
						return st
					}
				}
			}
		}
	}
	if fast != "" {
		return fast
	}
	if mode != "" {
		return mode
	}
	return ""
}

func statuslineColorEnabled(noColorFlag bool) bool {
	if noColorFlag || os.Getenv("NO_COLOR") != "" {
		return false
	}
	override := strings.ToLower(strings.TrimSpace(os.Getenv("GENTLE_ODD_COLOR")))
	if override == "never" {
		return false
	}
	if override == "always" {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb")
}

func renderStatusline(data StatuslineData, color bool) string {
	return renderStatuslineForLang(data, color, effectiveLang(data.Lang))
}

func renderStatuslineForLang(data StatuslineData, color bool, lang string) string {
	sep := cliout.Style(" · ", cliout.Dim, color)
	parts := make([]string, 0, 6)
	parts = append(parts, cliout.Style("✿ Gentle ODD", cliout.Pink+cliout.Bold, color))

	if mode := sanitizeSingleLine(strings.TrimSpace(data.Mode)); mode != "" {
		parts = append(parts, cliout.Style(mode, cliout.Rose, color))
	}
	if rawStyle := sanitizeSingleLine(strings.TrimSpace(data.ResponseStyle)); rawStyle != "" {
		styleLabel := ResponseStyleLabel(lang, rawStyle)
		styleColor := cliout.Dim
		if strings.EqualFold(rawStyle, profiles.StylePlain) {
			styleColor = cliout.Amber + cliout.Bold
		}
		parts = append(parts, cliout.Style(styleLabel, styleColor, color))
	}
	if shortModel := sanitizeSingleLine(strings.TrimSpace(data.ShortModel)); shortModel != "" {
		parts = append(parts, cliout.Style(shortModel, cliout.Cyan, color))
	}
	if data.ContextPct >= 0 {
		pct := clampPct(float64(data.ContextPct))
		bar := RenderHBar(pct, 10, color, "ctx")
		pctCol := cliout.Cyan
		if pct >= 85 {
			pctCol = cliout.Red
		} else if pct >= 60 {
			pctCol = cliout.Amber
		}
		ctxPart := cliout.Style("ctx ", cliout.Rose, color) + bar + " " + cliout.Style(fmt.Sprintf("%.0f%%", pct), pctCol, color)
		parts = append(parts, ctxPart)
	}
	if branch := sanitizeSingleLine(strings.TrimSpace(data.Branch)); branch != "" {
		parts = append(parts, cliout.Style(branch, cliout.Cyan, color))
	}
	if rddStatus := sanitizeSingleLine(strings.TrimSpace(data.RDDStatus)); rddStatus != "" {
		parts = append(parts, cliout.Style("RDD ", cliout.Rose, color)+formatStatuslineRDDBadgeForLang(rddStatus, lang, color))
	}

	return strings.Join(parts, sep)
}

func formatStatuslineRDDBadge(rddStatus string, color bool) string {
	return formatStatuslineRDDBadgeForLang(rddStatus, LangEN, color)
}
