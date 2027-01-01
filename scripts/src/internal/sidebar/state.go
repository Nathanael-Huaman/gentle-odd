package sidebar

import (
	"bytes"
	"context"
	"encoding/json"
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
	"sync"
	"time"

	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/telemetry"
)

const (
	ViewSession = "session"
	ViewProject = "project"

	EngramModeHTTP = "http"
	EngramModeMCP  = "mcp"

	quotaCacheTTL    = 60 * time.Second
	gitCmdTimeout    = 1500 * time.Millisecond
	engramTimeout    = 400 * time.Millisecond
	defaultEngramURL = "http://127.0.0.1:7437/health"
)

var (
	singleSpecOrFindingRe = regexp.MustCompile(`(?i)^(?:[sbf]\d+|r\d+-\d+)$`)
	specRefRe             = regexp.MustCompile(`(?i)^(?:[sbf]\d+|r\d+-\d+)(?:\s*[-–—]\s*(?:[sbf]\d+|r\d+-\d+))?(?:\s*[,;/]\s*(?:[sbf]\d+|r\d+-\d+)(?:\s*[-–—]\s*(?:[sbf]\d+|r\d+-\d+))?)*$`)
	oddTaskIDRe           = regexp.MustCompile(`(?i)^t\d+[a-z]?(?:[.-]\d+[a-z]?)*$`)
	bareGitSHARe          = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	inlineStatusMarkerRe  = regexp.MustCompile("(?i)\\bstatus:\\s*[`*_]*(in_progress|in-progress|done|skipped|failed|pending)\\b")
	engramHTTPClient      = &http.Client{Timeout: engramTimeout}
	engramProbeMu         sync.RWMutex
	engramMCPProcessProbe = defaultEngramMCPProcessProbe
	rddProbeMu            sync.RWMutex
	rddStatusFn           = rdd.Status
	rddAssessFn           = rdd.Assess
	gitAncestorFn         = defaultIsGitAncestor
)

const emptyTreeSHA1 = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// TaskItem represents one parsed task line from odd/tasks/*.md.
type TaskItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"` // "done", "in_progress", "pending", "skipped", "failed"
}

// FeatureTasks holds the parsed tasks for the most recently updated feature task file.
type FeatureTasks struct {
	File    string     `json:"file"`
	Feature string     `json:"feature"`
	Done    int        `json:"done"`
	Total   int        `json:"total"`
	Items   []TaskItem `json:"items"`
}

// GitSummary summarizes repository branch, working tree dirtiness, line diff, and commits ahead.
type GitSummary struct {
	IsRepo          bool   `json:"is_repo"`
	RepoName        string `json:"repo_name"`
	Branch          string `json:"branch"`
	HeadSHA         string `json:"head_sha,omitempty"`
	DirtyCount      int    `json:"dirty_count"`
	HasTrackedDirty bool   `json:"has_tracked_dirty,omitempty"`
	AddedLines      int    `json:"added_lines"`
	DeletedLines    int    `json:"deleted_lines"`
	CommitsAhead    int    `json:"commits_ahead"`
	BranchFiles     int    `json:"branch_files,omitempty"`
	BranchAdded     int    `json:"branch_added,omitempty"`
	BranchDeleted   int    `json:"branch_deleted,omitempty"`
}

// CollectOptions configures Snapshot collection.
type CollectOptions struct {
	RefreshQuota   bool
	CacheOnlyQuota bool
	AgyBin         string
	Now            time.Time
	ViewMode       string
	ScopeID        string
	SessionID      string
}

// Snapshot holds all aggregated state rendered by the sidebar.
type Snapshot struct {
	CollectedAt          time.Time                  `json:"collected_at"`
	RepoRoot             string                     `json:"repo_root"`
	Mode                 string                     `json:"mode"`
	Profile              string                     `json:"profile"`
	ProfileSource        string                     `json:"profile_source"`
	ResponseStyle        string                     `json:"response_style,omitempty"`
	ResponseStyleSource  string                     `json:"response_style_source,omitempty"`
	ResponseStyleProfile string                     `json:"response_style_profile,omitempty"`
	Lang                 string                     `json:"lang,omitempty"`
	ViewMode             string                     `json:"view_mode"`
	ScopeID              string                     `json:"scope_id,omitempty"`
	SessionID            string                     `json:"session_id,omitempty"`
	SessionCount         int                        `json:"session_count,omitempty"`
	Sessions             []telemetry.SessionSummary `json:"sessions,omitempty"`
	Git                  GitSummary                 `json:"git"`
	Live                 *telemetry.RepoLiveState   `json:"live"`
	ModelCostUSD         map[string]float64         `json:"model_cost_usd,omitempty"`
	TotalCostUSD         *float64                   `json:"total_cost_usd,omitempty"`
	Quota                *telemetry.QuotaSnapshot   `json:"quota,omitempty"`
	Tasks                *FeatureTasks              `json:"tasks,omitempty"`
	RDDMode              string                     `json:"rdd_mode"`
	RDDBackend           string                     `json:"rdd_backend"`
	RDDBackendVersion    string                     `json:"rdd_backend_version,omitempty"`
	RDDStatus            string                     `json:"rdd_status"`
	RDDLineage           string                     `json:"rdd_lineage,omitempty"`
	RDDReviewDue         bool                       `json:"rdd_review_due"`
	RDDTier              string                     `json:"rdd_tier,omitempty"`
	EngramOK             bool                       `json:"engram_ok"`
	EngramVersion        string                     `json:"engram_version,omitempty"`
	EngramMode           string                     `json:"engram_mode,omitempty"` // "", EngramModeHTTP ("http"), or EngramModeMCP ("mcp")
}

// SlowSnapshot holds the slower repository/process probes that can be cached briefly across 1s ticks.
type SlowSnapshot struct {
	CollectedAt          time.Time
	Mode                 string
	Profile              string
	ProfileSource        string
	ResponseStyle        string
	ResponseStyleSource  string
	ResponseStyleProfile string
	Git                  GitSummary
	RDDMode              string
	RDDBackend           string
	RDDBackendVersion    string
	RDDStatus            string
	RDDLineage           string
	RDDReviewDue         bool
	RDDTier              string
	EngramOK             bool
	EngramVersion        string
	EngramMode           string // "", EngramModeHTTP ("http"), or EngramModeMCP ("mcp")
}

// resolveNormalizedResponseStyle resolves the effective response style while
// preserving any non-empty fallback returned by profiles.ResolveEffectiveStyle
// even when an error occurs (e.g. corrupt repo override file).
func resolveNormalizedResponseStyle(repoRoot string) (profiles.ResolvedStyle, error) {
	eff, err := profiles.ResolveEffectiveStyle(repoRoot)
	if strings.TrimSpace(eff.Style) == "" {
		eff.Style = profiles.StyleNormal
	}
	if strings.TrimSpace(eff.Source) == "" {
		eff.Source = "default"
	}
	return eff, err
}

// CollectSnapshot gathers live telemetry, quota, feature tasks, git summary, RDD, and Engram health.
func CollectSnapshot(ctx context.Context, cwd string, opts CollectOptions) *Snapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	root := resolveRepoRoot(ctx, cwd)
	slow := CollectSlowSnapshot(ctx, root, now)

	snap := &Snapshot{
		CollectedAt:          now,
		RepoRoot:             root,
		Mode:                 slow.Mode,
		Profile:              slow.Profile,
		ProfileSource:        slow.ProfileSource,
		ResponseStyle:        slow.ResponseStyle,
		ResponseStyleSource:  slow.ResponseStyleSource,
		ResponseStyleProfile: slow.ResponseStyleProfile,
		Git:                  slow.Git,
		RDDMode:              slow.RDDMode,
		RDDBackend:           slow.RDDBackend,
		RDDBackendVersion:    slow.RDDBackendVersion,
		RDDStatus:            slow.RDDStatus,
		RDDLineage:           slow.RDDLineage,
		RDDReviewDue:         slow.RDDReviewDue,
		RDDTier:              slow.RDDTier,
		EngramOK:             slow.EngramOK,
		EngramVersion:        slow.EngramVersion,
		EngramMode:           slow.EngramMode,
	}

	MergeFastState(ctx, snap, root, opts, now)
	return snap
}

// CollectSlowSnapshot runs git, profile, RDD, and Engram probes concurrently.
func CollectSlowSnapshot(ctx context.Context, repoRoot string, now time.Time) SlowSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var (
		gitSum        GitSummary
		rddSum        rddStatusSummary
		mode          string
		profile       string
		profSource    string
		respStyle     string
		respStyleSrc  string
		respStyleProf string
		engOK         bool
		engVer        string
		engMode       string
		wg            sync.WaitGroup
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		gitSum = collectGitSummary(ctx, repoRoot)
		rddSum = collectRDDStatus(repoRoot, gitSum)
	}()
	go func() {
		defer wg.Done()
		eff := profiles.ResolveEffectiveMode(repoRoot)
		mode = eff.Mode
		profile = eff.Profile
		profSource = "default"
		if pName, pSrc, _, err := profiles.ResolveEffectiveProfile(repoRoot); err == nil {
			if pName != "" {
				profile = pName
			}
			if pSrc != "" {
				profSource = pSrc
			}
		}
		effStyle, _ := resolveNormalizedResponseStyle(repoRoot)
		respStyle = effStyle.Style
		respStyleSrc = effStyle.Source
		respStyleProf = effStyle.Profile
		if respStyleProf == "" {
			respStyleProf = profile
		}
	}()
	go func() {
		defer wg.Done()
		engOK, engVer, engMode = probeEngram(ctx)
	}()
	wg.Wait()

	return SlowSnapshot{
		CollectedAt:          now,
		Mode:                 mode,
		Profile:              profile,
		ProfileSource:        profSource,
		ResponseStyle:        respStyle,
		ResponseStyleSource:  respStyleSrc,
		ResponseStyleProfile: respStyleProf,
		Git:                  gitSum,
		RDDMode:              rddSum.Mode,
		RDDBackend:           rddSum.Backend,
		RDDBackendVersion:    rddSum.BackendVersion,
		RDDStatus:            rddSum.Status,
		RDDLineage:           rddSum.Lineage,
		RDDReviewDue:         rddSum.ReviewDue,
		RDDTier:              rddSum.Tier,
		EngramOK:             engOK,
		EngramVersion:        engVer,
		EngramMode:           engMode,
	}
}

// MergeFastState populates Snapshot with fast disk reads (live telemetry, quota cache, feature tasks)
// and optionally refreshes quota if not CacheOnlyQuota.
func MergeFastState(ctx context.Context, snap *Snapshot, repoRoot string, opts CollectOptions, now time.Time) {
	if snap == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	snap.CollectedAt = now
	snap.RepoRoot = repoRoot

	viewMode := ViewSession
	if strings.EqualFold(strings.TrimSpace(opts.ViewMode), ViewProject) {
		viewMode = ViewProject
	}
	scopeID := strings.TrimSpace(opts.ScopeID)
	snap.ViewMode = viewMode
	snap.ScopeID = scopeID
	snap.SessionID = ""
	snap.ModelCostUSD = nil
	snap.TotalCostUSD = nil

	sessions, _ := telemetry.ListRepoSessions(repoRoot)
	snap.Sessions = sessions
	snap.SessionCount = len(sessions)

	if viewMode == ViewProject {
		_ = telemetry.SyncAllRepoSessionTranscripts(repoRoot)
		live, _ := telemetry.LoadProjectAggregateState(repoRoot)
		finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, true, true)
		return
	}

	targetSessionID := strings.TrimSpace(opts.SessionID)
	if targetSessionID != "" && len(sessions) > 0 && !sessionListContains(sessions, targetSessionID) {
		targetSessionID = sessions[0].ConversationID
	}
	if targetSessionID == "" && scopeID != "" {
		convID, _ := telemetry.ResolveScopeConversation(scopeID, repoRoot)
		if convID == "" {
			live := &telemetry.RepoLiveState{
				Version:           telemetry.LiveStateVersion,
				RepoRoot:          repoRoot,
				Session:           telemetry.SessionInfo{State: "idle", ContextPct: -1},
				Jobs:              []telemetry.JobEntry{},
				Agents:            []telemetry.AgentEntry{},
				Models:            map[string]telemetry.ModelUsageEntry{},
				TranscriptCursors: map[string]telemetry.TranscriptCursor{},
			}
			finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, false, false)
			return
		}
		targetSessionID = convID
	}
	if targetSessionID == "" && len(sessions) > 0 {
		targetSessionID = sessions[0].ConversationID
	}

	if targetSessionID != "" {
		_ = telemetry.SyncSessionTranscriptsForSession(repoRoot, targetSessionID)
		live, _ := telemetry.LoadSessionState(repoRoot, targetSessionID)
		snap.SessionID = targetSessionID
		finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, false, true)
		return
	}

	_ = telemetry.SyncSessionTranscripts(repoRoot)
	live, _ := telemetry.LoadRepoState(repoRoot)
	finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, false, true)
}

func sessionListContains(sessions []telemetry.SessionSummary, id string) bool {
	for _, s := range sessions {
		if s.ConversationID == id {
			return true
		}
	}
	return false
}

func finalizeLiveSnapshot(ctx context.Context, snap *Snapshot, repoRoot string, opts CollectOptions, now time.Time, live *telemetry.RepoLiveState, useRepoTasks bool, allowRepoTaskFallback bool) {
	if live != nil {
		live.Prune(now)
	}
	snap.Live = live
	populateModelCosts(snap)
	if useRepoTasks {
		snap.Tasks = ParseFeatureTasks(repoRoot)
	} else if live != nil && live.Session.TaskFile != "" {
		if ft := ParseFeatureTaskFile(repoRoot, live.Session.TaskFile); ft != nil {
			snap.Tasks = ft
		} else if allowRepoTaskFallback {
			snap.Tasks = activeIncompleteFeatureTasks(repoRoot)
		} else {
			snap.Tasks = nil
		}
	} else if allowRepoTaskFallback {
		snap.Tasks = activeIncompleteFeatureTasks(repoRoot)
	} else {
		snap.Tasks = nil
	}
	populateQuota(ctx, snap, opts, now)
}

func populateModelCosts(snap *Snapshot) {
	if snap == nil || snap.Live == nil || len(snap.Live.Models) == 0 {
		return
	}
	totalCost, priced, _ := telemetry.TotalEstimatedCostUSD(snap.Live.Models)
	if priced <= 0 {
		return
	}
	perModel := make(map[string]float64, priced)
	for key, entry := range snap.Live.Models {
		name := strings.TrimSpace(entry.Model)
		if name == "" {
			name = strings.TrimSpace(key)
		}
		if c, ok := telemetry.EstimateCostUSD(name, entry.Usage); ok {
			mapKey := strings.TrimSpace(key)
			if mapKey == "" {
				mapKey = name
			}
			perModel[mapKey] = c
		}
	}
	if len(perModel) > 0 {
		snap.ModelCostUSD = perModel
		snap.TotalCostUSD = &totalCost
	}
}

func populateQuota(ctx context.Context, snap *Snapshot, opts CollectOptions, now time.Time) {
	cached, err := telemetry.LoadQuotaCache()
	needRefresh := opts.RefreshQuota || err != nil || cached == nil || now.Sub(cached.FetchedAt) >= quotaCacheTTL
	if !opts.CacheOnlyQuota && needRefresh {
		if refreshed, _ := telemetry.RefreshQuota(ctx, opts.AgyBin, quotaCacheTTL); refreshed != nil {
			snap.Quota = refreshed
			return
		}
	}
	snap.Quota = cached
}

func resolveRepoRoot(ctx context.Context, cwd string) string {
	dir := strings.TrimSpace(cwd)
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	canon := telemetry.CanonicalRepoRoot(dir)
	if top, err := runGitTimeout(ctx, canon, "rev-parse", "--show-toplevel"); err == nil && top != "" {
		return telemetry.CanonicalRepoRoot(top)
	}
	return canon
}

func runGitTimeout(ctx context.Context, cwd string, args ...string) (string, error) {
	out, err := runGitRawTimeout(ctx, cwd, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func runGitRawTimeout(ctx context.Context, cwd string, args ...string) (string, error) {
	gCtx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(gCtx, "git", args...)
	cmd.Dir = cwd
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

func collectGitSummary(ctx context.Context, repoRoot string) GitSummary {
	baseName := filepath.Base(repoRoot)
	if baseName == "" || baseName == "." || baseName == string(filepath.Separator) {
		baseName = "workspace"
	}

	top, err := runGitTimeout(ctx, repoRoot, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return GitSummary{
			IsRepo:   false,
			RepoName: baseName,
		}
	}

	sum := GitSummary{
		IsRepo:   true,
		RepoName: filepath.Base(top),
	}
	if sum.RepoName == "" {
		sum.RepoName = baseName
	}

	branch, err := runGitTimeout(ctx, repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err == nil {
		sum.Branch = branch
	}
	if sum.Branch == "HEAD" {
		if short, sErr := runGitTimeout(ctx, repoRoot, "rev-parse", "--short", "HEAD"); sErr == nil && short != "" {
			sum.Branch = short
		}
	}
	if head, hErr := runGitTimeout(ctx, repoRoot, "rev-parse", "HEAD"); hErr == nil && head != "" {
		sum.HeadSHA = head
	}

	if porcelain, pErr := runGitRawTimeout(ctx, repoRoot, "status", "--porcelain"); pErr == nil {
		for _, line := range strings.Split(strings.TrimRight(porcelain, "\r\n"), "\n") {
			if line == "" {
				continue
			}
			if !strings.HasPrefix(line, "?? ") {
				sum.HasTrackedDirty = true
			}
			if isUntrackedOddEntry(line) {
				continue
			}
			sum.DirtyCount++
		}
	}

	numstat, nErr := runGitRawTimeout(ctx, repoRoot, "diff", "--numstat", "HEAD")
	if nErr != nil {
		// Fallback for unborn HEAD (initial commits before first commit): diff against empty tree
		// so files that are both staged and modified unstaged are not double-counted.
		if emptyNumstat, eErr := runGitRawTimeout(ctx, repoRoot, "diff", "--numstat", emptyTreeSHA1); eErr == nil {
			numstat = emptyNumstat
		} else {
			unstaged, _ := runGitRawTimeout(ctx, repoRoot, "diff", "--numstat")
			staged, _ := runGitRawTimeout(ctx, repoRoot, "diff", "--cached", "--numstat")
			numstat = unstaged + "\n" + staged
		}
	}
	sum.AddedLines, sum.DeletedLines = parseNumstatTotals(numstat)

	if def := gitutil.DefaultBranch(repoRoot); def != "" && sum.Branch != "" && sum.Branch != def && "origin/"+sum.Branch != def {
		if cntStr, cErr := runGitTimeout(ctx, repoRoot, "rev-list", "--count", def+"..HEAD"); cErr == nil {
			if cnt, convErr := strconv.Atoi(cntStr); convErr == nil && cnt >= 0 {
				sum.CommitsAhead = cnt
			}
		}
		if sum.CommitsAhead > 0 {
			if branchNumstat, bErr := runGitRawTimeout(ctx, repoRoot, "diff", "--numstat", def+"...HEAD"); bErr == nil {
				sum.BranchFiles, sum.BranchAdded, sum.BranchDeleted = parseNumstatStats(branchNumstat)
			}
		}
	} else if cntStr, cErr := runGitTimeout(ctx, repoRoot, "rev-list", "--count", "@{upstream}..HEAD"); cErr == nil {
		if cnt, convErr := strconv.Atoi(cntStr); convErr == nil && cnt >= 0 {
			sum.CommitsAhead = cnt
		}
	}

	return sum
}

func isUntrackedOddEntry(line string) bool {
	if !strings.HasPrefix(line, "?? ") {
		return false
	}
	path := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
	path = strings.Trim(path, "\"")
	return path == "odd" || path == "odd/" || strings.HasPrefix(path, "odd/")
}

func parseNumstatTotals(raw string) (added, deleted int) {
	_, added, deleted = parseNumstatStats(raw)
	return added, deleted
}

func parseNumstatStats(raw string) (files, added, deleted int) {
	seen := make(map[string]struct{})
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		filePath := strings.TrimSpace(parts[2])
		if _, dup := seen[filePath]; !dup {
			seen[filePath] = struct{}{}
			files++
		}
		if parts[0] == "-" || parts[1] == "-" {
			continue
		}
		if a, err := strconv.Atoi(parts[0]); err == nil && a > 0 {
			added += a
		}
		if d, err := strconv.Atoi(parts[1]); err == nil && d > 0 {
			deleted += d
		}
	}
	return files, added, deleted
}

func currentRDDStatusFn() func(string, string) (*rdd.StatusReport, error) {
	rddProbeMu.RLock()
	defer rddProbeMu.RUnlock()
	return rddStatusFn
}

func currentRDDAssessFn() func(rdd.AssessOptions) (*rdd.Assessment, error) {
	rddProbeMu.RLock()
	defer rddProbeMu.RUnlock()
	return rddAssessFn
}

func currentGitAncestorFn() func(repoRoot, ancestorSHA, headSHA string) bool {
	rddProbeMu.RLock()
	defer rddProbeMu.RUnlock()
	return gitAncestorFn
}

func isHexCommitSHA(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

func defaultIsGitAncestor(repoRoot, ancestorSHA, headSHA string) bool {
	anc := strings.TrimSpace(ancestorSHA)
	head := strings.TrimSpace(headSHA)
	if anc == "" || head == "" || strings.HasPrefix(anc, "-") || strings.HasPrefix(head, "-") {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := runGitTimeout(ctx, repoRoot, "merge-base", "--is-ancestor", anc, head)
	return err == nil
}

func isUntrackedAssessError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "untracked") || strings.Contains(msg, "--committed-only")
}

type rddStatusSummary struct {
	Mode           string
	Backend        string
	BackendVersion string
	Status         string
	Lineage        string
	ReviewDue      bool
	Tier           string
}

func collectRDDStatus(repoRoot string, gitSum GitSummary) rddStatusSummary {
	modeState := rdd.ResolveMode(repoRoot)
	mode := modeState.Mode
	if mode == "" {
		mode = "on"
	}

	be := rdd.ResolveBackend(repoRoot)
	backend := be.Effective
	if backend == "" {
		backend = rdd.BackendNative
	}

	summary := rddStatusSummary{
		Mode:           mode,
		Backend:        backend,
		BackendVersion: be.GentleAIVersion,
	}

	if mode == "off" {
		summary.Status = "off"
		summary.Tier = "off"
		return summary
	}
	if !gitSum.IsRepo {
		summary.Status = "no git"
		return summary
	}

	statusFn := currentRDDStatusFn()
	assessFn := currentRDDAssessFn()

	rep, statusErr := statusFn(repoRoot, "")
	baseRef := ""
	if statusErr == nil && rep != nil && rep.LatestReceipt != nil &&
		strings.EqualFold(strings.TrimSpace(rep.LatestReceipt.Status), "acknowledged") &&
		rep.LatestReceipt.CommittedOnly {
		ackHead := strings.TrimSpace(rep.LatestReceipt.HeadSHA)
		if isHexCommitSHA(ackHead) && isHexCommitSHA(gitSum.HeadSHA) &&
			!strings.EqualFold(ackHead, gitSum.HeadSHA) &&
			currentGitAncestorFn()(repoRoot, ackHead, gitSum.HeadSHA) {
			baseRef = ackHead
		}
	}
	committedOnly := gitSum.DirtyCount == 0
	ass, assessErr := assessFn(rdd.AssessOptions{Cwd: repoRoot, CommittedOnly: committedOnly, BaseRef: baseRef})
	if !committedOnly && isUntrackedAssessError(assessErr) {
		committedOnly = true
		ass, assessErr = assessFn(rdd.AssessOptions{Cwd: repoRoot, CommittedOnly: true, BaseRef: baseRef})
	}
	resolved := resolveRDDStatusWithHead(rep, statusErr, ass, assessErr, committedOnly, gitSum.HeadSHA)
	resolved.Mode = summary.Mode
	resolved.Backend = summary.Backend
	resolved.BackendVersion = summary.BackendVersion
	if assessErr == nil && committedOnly && !gitSum.HasTrackedDirty &&
		gitSum.HeadSHA != "" && resolved.Status != "" &&
		!strings.EqualFold(resolved.Status, "unavailable") &&
		!strings.EqualFold(resolved.Status, "stale") {
		_ = telemetry.SaveRDDVerdict(repoRoot, telemetry.RDDVerdict{
			HeadSHA:   gitSum.HeadSHA,
			Status:    resolved.Status,
			Tier:      resolved.Tier,
			ReviewDue: resolved.ReviewDue,
			Lineage:   resolved.Lineage,
		})
	}
	return resolved
}

// resolveRDDStatus reconciles the latest RDD receipt with the current candidate assessment.
func resolveRDDStatus(rep *rdd.StatusReport, statusErr error, ass *rdd.Assessment, assessErr error, committedOnly bool) rddStatusSummary {
	return resolveRDDStatusWithHead(rep, statusErr, ass, assessErr, committedOnly, "")
}

// resolveRDDStatusWithHead reconciles the latest RDD receipt with the current candidate assessment
// and current git HEAD SHA so post-ack drift is never masked as up-to-date.
func resolveRDDStatusWithHead(rep *rdd.StatusReport, statusErr error, ass *rdd.Assessment, assessErr error, committedOnly bool, headSHA string) rddStatusSummary {
	var out rddStatusSummary
	var latestHeadSHA, latestCandidateSHA string
	if statusErr == nil && rep != nil && rep.LatestReceipt != nil {
		out.Lineage = rep.LatestReceipt.LineageID
		out.Status = strings.TrimSpace(rep.LatestReceipt.Status)
		latestHeadSHA = strings.TrimSpace(rep.LatestReceipt.HeadSHA)
		latestCandidateSHA = strings.TrimSpace(rep.LatestReceipt.CandidateSHA256)
	}

	currentHead := strings.TrimSpace(headSHA)
	if currentHead == "" && assessErr == nil && ass != nil {
		currentHead = strings.TrimSpace(ass.HeadSHA)
	}
	headDrifted := latestHeadSHA != "" && currentHead != "" && !strings.EqualFold(latestHeadSHA, currentHead)

	ackCoversCurrent := false
	if out.Status == "acknowledged" && assessErr == nil && ass != nil {
		if committedOnly {
			ackCoversCurrent = latestHeadSHA != "" && strings.EqualFold(latestHeadSHA, strings.TrimSpace(ass.HeadSHA))
		} else {
			ackCoversCurrent = latestCandidateSHA != "" && strings.EqualFold(latestCandidateSHA, strings.TrimSpace(ass.CandidateSHA256))
		}
	}

	if assessErr == nil && ass != nil {
		out.Tier = ass.Tier
		out.ReviewDue = ass.ReviewDue
		inFlight := out.Status == "frozen" || out.Status == "approved" || out.Status == "correction_required" || out.Status == "escalated"
		switch {
		case inFlight && !headDrifted:
			// Active in-flight receipt for the current HEAD takes precedence.
		case ackCoversCurrent:
			out.ReviewDue = false
		case ass.ReviewDue:
			out.Status = "review_due"
			out.ReviewDue = true
		case out.Status == "acknowledged", inFlight:
			if headDrifted {
				out.Status = "up to date"
				out.Lineage = ""
			}
		default:
			out.Status = "up to date"
		}
	} else if (out.Status == "acknowledged" || out.Status == "approved") && headDrifted {
		out.Status = "stale"
		out.ReviewDue = true
	}

	if out.Status == "" {
		if statusErr != nil || assessErr != nil {
			out.Status = "unavailable"
		} else {
			out.Status = "up to date"
		}
	}
	return out
}

func currentEngramMCPProcessProbe() func(context.Context) bool {
	engramProbeMu.RLock()
	defer engramProbeMu.RUnlock()
	return engramMCPProcessProbe
}

func probeEngram(ctx context.Context) (ok bool, version string, mode string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false, "", ""
	}
	customURL := strings.TrimSpace(os.Getenv("GENTLE_ODD_ENGRAM_HEALTH_URL"))
	url := customURL
	if url == "" {
		url = defaultEngramURL
	}
	if httpOK, httpVer := probeEngramHTTP(ctx, url); httpOK {
		return true, httpVer, EngramModeHTTP
	}
	if customURL != "" || ctx.Err() != nil {
		return false, "", ""
	}
	if probe := currentEngramMCPProcessProbe(); probe != nil && probe(ctx) {
		return true, "", EngramModeMCP
	}
	return false, "", ""
}

func probeEngramHTTP(ctx context.Context, url string) (bool, string) {
	reqCtx, cancel := context.WithTimeout(ctx, engramTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return false, ""
	}
	resp, err := engramHTTPClient.Do(req)
	if err != nil {
		return false, ""
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, ""
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2048)).Decode(&body); err == nil {
		return true, strings.TrimSpace(body.Version)
	}
	return true, ""
}

func defaultEngramMCPProcessProbe(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	pCtx, cancel := context.WithTimeout(ctx, engramTimeout)
	defer cancel()
	psBin := "ps"
	if _, err := os.Stat("/bin/ps"); err == nil {
		psBin = "/bin/ps"
	}
	cmd := exec.CommandContext(pCtx, psBin, "-u", strconv.Itoa(os.Getuid()), "-o", "args=")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return hasRunningEngramMCPProcess(string(out))
}

var shellOrSearchWrappers = map[string]struct{}{
	"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "fish": {},
	"grep": {}, "egrep": {}, "fgrep": {}, "rg": {}, "ag": {}, "ack": {},
	"pgrep": {}, "ps": {}, "awk": {}, "sed": {},
	"cmd": {}, "cmd.exe": {}, "powershell": {}, "powershell.exe": {}, "pwsh": {},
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

// ParseFeatureTasks scans <repoRoot>/odd/tasks/*.md, preferring the newest incomplete
// feature task file over all-done files, and falling back to the newest file by ModTime.
func ParseFeatureTasks(repoRoot string) *FeatureTasks {
	return parseFeatureTasks(repoRoot, false)
}

func activeIncompleteFeatureTasks(repoRoot string) *FeatureTasks {
	return parseFeatureTasks(repoRoot, true)
}

func hasIncompleteTasks(ft *FeatureTasks) bool {
	if ft == nil {
		return false
	}
	for _, it := range ft.Items {
		if it.Status != "done" && it.Status != "skipped" {
			return true
		}
	}
	return false
}

func parseFeatureTasks(repoRoot string, incompleteOnly bool) *FeatureTasks {
	tasksDir := filepath.Join(repoRoot, "odd", "tasks")
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return nil
	}

	type candidate struct {
		name  string
		path  string
		mtime time.Time
	}
	var cands []candidate
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		cands = append(cands, candidate{
			name:  e.Name(),
			path:  filepath.Join(tasksDir, e.Name()),
			mtime: info.ModTime(),
		})
	}
	if len(cands) == 0 {
		return nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].mtime.Equal(cands[j].mtime) {
			return cands[i].mtime.After(cands[j].mtime)
		}
		return cands[i].name > cands[j].name
	})

	var newestReadable *FeatureTasks
	for _, cand := range cands {
		data, err := os.ReadFile(cand.path)
		if err != nil {
			continue
		}
		relFile := filepath.ToSlash(filepath.Join("odd", "tasks", cand.name))
		ft := buildFeatureTasks(relFile, cand.name, data)
		if newestReadable == nil {
			newestReadable = ft
		}
		if hasIncompleteTasks(ft) {
			return ft
		}
	}
	if incompleteOnly {
		return nil
	}
	return newestReadable
}

// ParseFeatureTaskFile validates a clean repo-relative odd/tasks/<file>.md path
// inside repoRoot and parses only that file, returning nil if empty, invalid, traversal, or missing.
func ParseFeatureTaskFile(repoRoot, relPath string) *FeatureTasks {
	trimmedRepo := strings.TrimSpace(repoRoot)
	if trimmedRepo == "" || strings.ContainsAny(relPath, "\x00\r\n") {
		return nil
	}
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" || filepath.IsAbs(trimmed) {
		return nil
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(slashed, "/") || (len(slashed) >= 2 && slashed[1] == ':') {
		return nil
	}
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return nil
		}
	}
	cleaned := path.Clean(slashed)
	if !strings.HasPrefix(cleaned, "odd/tasks/") {
		return nil
	}
	fileName := strings.TrimPrefix(cleaned, "odd/tasks/")
	if fileName == "" || fileName == "." || fileName == ".." || strings.Contains(fileName, "/") {
		return nil
	}
	if !strings.HasSuffix(strings.ToLower(fileName), ".md") || len(fileName) <= len(".md") {
		return nil
	}

	absRepo, err := filepath.Abs(trimmedRepo)
	if err != nil {
		return nil
	}
	resolvedRepo, err := filepath.EvalSymlinks(absRepo)
	if err != nil {
		return nil
	}
	expectedTasksDir := filepath.Join(resolvedRepo, "odd", "tasks")
	resolvedTasksDir, err := filepath.EvalSymlinks(expectedTasksDir)
	if err != nil || resolvedTasksDir != expectedTasksDir {
		return nil
	}
	tasksInfo, err := os.Stat(resolvedTasksDir)
	if err != nil || !tasksInfo.IsDir() {
		return nil
	}

	fullPath := filepath.Join(resolvedTasksDir, fileName)
	resolvedFile, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return nil
	}
	if filepath.Dir(resolvedFile) != resolvedTasksDir {
		return nil
	}
	info, err := os.Stat(resolvedFile)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(resolvedFile)
	if err != nil {
		return nil
	}
	return buildFeatureTasks(cleaned, fileName, data)
}

func buildFeatureTasks(relFile, fileName string, data []byte) *FeatureTasks {
	feature := strings.TrimSuffix(fileName, filepath.Ext(fileName))
	items := parseTasksMarkdown(string(data))
	done := 0
	for _, it := range items {
		if it.Status == "done" {
			done++
		}
	}
	return &FeatureTasks{
		File:    relFile,
		Feature: feature,
		Done:    done,
		Total:   len(items),
		Items:   items,
	}
}

func parseMarkdownHeading(trimmed string) (level int, text string, ok bool) {
	if !strings.HasPrefix(trimmed, "#") {
		return 0, "", false
	}
	i := 0
	for i < len(trimmed) && trimmed[i] == '#' {
		i++
	}
	if i == 0 || i >= len(trimmed) || trimmed[i] != ' ' {
		return 0, "", false
	}
	return i, strings.TrimSpace(trimmed[i+1:]), true
}

func isTasksSectionHeadingText(heading string) bool {
	low := strings.ToLower(strings.TrimSpace(heading))
	for _, prefix := range []string{"tasks", "task list"} {
		if low == prefix {
			return true
		}
		if strings.HasPrefix(low, prefix) {
			rest := low[len(prefix):]
			if rest != "" && strings.ContainsRune(" \t(:—–-", rune(rest[0])) {
				return true
			}
		}
	}
	return false
}

func parseTasksMarkdown(raw string) []TaskItem {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	inTasks := false
	tasksLevel := 0
	var items []TaskItem

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if level, heading, ok := parseMarkdownHeading(trimmed); ok {
			if (level == 2 || level == 3) && isTasksSectionHeadingText(heading) {
				inTasks = true
				tasksLevel = level
				continue
			}
			if inTasks && level <= tasksLevel {
				break
			}
			continue
		}
		if !inTasks {
			continue
		}

		item, ok := parseTaskLine(trimmed)
		if ok {
			items = append(items, item)
		}
	}
	return items
}

func parseTaskLine(line string) (TaskItem, bool) {
	var isCheckbox bool
	var doneBox bool
	var boxStatus string
	var isTable bool
	var segments []string
	var rest string

	switch {
	case strings.HasPrefix(line, "|"):
		isTable = true
		inner := strings.TrimPrefix(line, "|")
		inner = strings.TrimSuffix(inner, "|")
		segments = strings.Split(inner, "|")
		if len(segments) == 0 || isMarkdownTableSeparatorRow(segments) {
			return TaskItem{}, false
		}
		rest = inner
	case strings.HasPrefix(line, "- [x] "), strings.HasPrefix(line, "- [X] "),
		strings.HasPrefix(line, "* [x] "), strings.HasPrefix(line, "* [X] "):
		isCheckbox = true
		doneBox = true
		boxStatus = "done"
		rest = strings.TrimSpace(line[6:])
	case strings.HasPrefix(line, "- [/] "), strings.HasPrefix(line, "* [/] "):
		isCheckbox = true
		boxStatus = "in_progress"
		rest = strings.TrimSpace(line[6:])
	case strings.HasPrefix(line, "- [-] "), strings.HasPrefix(line, "* [-] "):
		isCheckbox = true
		boxStatus = "skipped"
		rest = strings.TrimSpace(line[6:])
	case strings.HasPrefix(line, "- [ ] "), strings.HasPrefix(line, "* [ ] "):
		isCheckbox = true
		doneBox = false
		rest = strings.TrimSpace(line[6:])
	case strings.HasPrefix(line, "- "), strings.HasPrefix(line, "* "):
		isCheckbox = false
		rest = strings.TrimSpace(line[2:])
	default:
		return TaskItem{}, false
	}
	if strings.TrimSpace(rest) == "" {
		return TaskItem{}, false
	}

	if !isTable {
		if strings.Contains(rest, "|") {
			segments = strings.Split(rest, "|")
		} else if strings.Contains(rest, "·") {
			segments = strings.Split(rest, "·")
		} else {
			segments = []string{rest}
		}
	}

	firstSeg := strings.TrimSpace(segments[0])
	fields := strings.Fields(firstSeg)
	if len(fields) == 0 {
		return TaskItem{}, false
	}

	rawID := stripInlineMarkdown(fields[0])
	id := stripInlineMarkdown(strings.TrimRight(rawID, ":.-"))
	if (!isCheckbox || isTable) && !oddTaskIDRe.MatchString(id) {
		return TaskItem{}, false
	}

	afterID := strings.TrimSpace(strings.TrimPrefix(firstSeg, fields[0]))
	inlineTitle, bracketStatus := parseTaskBracketHeader(afterID)

	status := "pending"
	explicitStatus := false
	if boxStatus != "" {
		status = boxStatus
		explicitStatus = true
	} else if bracketStatus != "" {
		status = bracketStatus
		explicitStatus = true
	} else {
		for _, seg := range segments[1:] {
			if st, ok := parseStatusMarker(seg); ok {
				status = st
				explicitStatus = true
				break
			}
		}
		if !explicitStatus {
			if m := inlineStatusMarkerRe.FindStringSubmatch(rest); len(m) == 2 {
				if st, ok := parseStatusMarker(m[1]); ok {
					status = st
					explicitStatus = true
				}
			}
		}
	}

	title := inlineTitle
	if title == "" {
		for _, seg := range segments[1:] {
			clean := strings.TrimSpace(seg)
			if clean == "" || isMetadataSegment(clean) {
				continue
			}
			title = clean
			break
		}
	}
	if title == "" {
		title = fallbackMetadataTitle(segments[1:])
	}
	if st, cleanTitle, ok := parseTrailingDashStatus(title); ok {
		// Precedence: checked boxes and explicit status markers beat trailing
		// dash statuses; strip the trailing suffix only when it sets status
		// or redundantly repeats the authoritative status.
		shouldStrip := false
		if !doneBox && !explicitStatus {
			status = st
			shouldStrip = true
		} else if (doneBox && st == "done") || (explicitStatus && st == status) {
			shouldStrip = true
		}
		if shouldStrip && cleanTitle != "" {
			title = cleanTitle
		}
	}
	title = stripLeadingCommitSHA(title)
	if title == "" {
		title = id
	}

	return TaskItem{
		ID:     id,
		Title:  title,
		Status: status,
	}, true
}

func isMarkdownTableSeparatorRow(segments []string) bool {
	hasDash := false
	for _, seg := range segments {
		trimmed := strings.TrimSpace(seg)
		for i := 0; i < len(trimmed); i++ {
			switch trimmed[i] {
			case '-':
				hasDash = true
			case ':', ' ', '\t':
			default:
				return false
			}
		}
	}
	return hasDash
}

// stripInlineMarkdown trims whitespace and iteratively unwraps balanced outer
// Markdown code/emphasis delimiters (`...`, **...**, __...__, *...*, _..._)
// that wrap the entire token, without stripping underscores inside identifiers.
func stripInlineMarkdown(s string) string {
	cur := strings.TrimSpace(s)
	for len(cur) >= 2 {
		next := unwrapOneMarkdownLayer(cur)
		if next == cur {
			break
		}
		cur = strings.TrimSpace(next)
	}
	return cur
}

func unwrapOneMarkdownLayer(s string) string {
	if len(s) >= 2 && strings.HasPrefix(s, "`") && strings.HasSuffix(s, "`") {
		inner := s[1 : len(s)-1]
		if inner != "" && !strings.Contains(inner, "`") {
			return inner
		}
	}
	for _, delim := range []string{"**", "__"} {
		if len(s) > 2*len(delim) && strings.HasPrefix(s, delim) && strings.HasSuffix(s, delim) {
			inner := s[len(delim) : len(s)-len(delim)]
			if !strings.Contains(inner, delim) {
				return inner
			}
		}
	}
	if len(s) > 2 && strings.HasPrefix(s, "*") && strings.HasSuffix(s, "*") &&
		!strings.HasPrefix(s, "**") && !strings.HasSuffix(s, "**") {
		inner := s[1 : len(s)-1]
		if !strings.Contains(inner, "*") {
			return inner
		}
	}
	if len(s) > 2 && strings.HasPrefix(s, "_") && strings.HasSuffix(s, "_") &&
		!strings.HasPrefix(s, "__") && !strings.HasSuffix(s, "__") {
		inner := s[1 : len(s)-1]
		if !hasBoundaryUnderscore(inner) {
			return inner
		}
	}
	return s
}

func hasBoundaryUnderscore(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '_' {
			continue
		}
		prevAlnum := i > 0 && isASCIIAlnum(s[i-1])
		nextAlnum := i+1 < len(s) && isASCIIAlnum(s[i+1])
		if !prevAlnum || !nextAlnum {
			return true
		}
	}
	return false
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isSpecOrFindingRef(tok string) bool {
	unwrapped := stripInlineMarkdown(tok)
	if unwrapped == "" {
		return false
	}
	if specRefRe.MatchString(unwrapped) {
		return true
	}
	for _, sep := range []string{"–", "—"} {
		if strings.Contains(unwrapped, sep) {
			parts := strings.Split(unwrapped, sep)
			if len(parts) == 2 {
				return singleSpecOrFindingRe.MatchString(stripInlineMarkdown(parts[0])) &&
					singleSpecOrFindingRe.MatchString(stripInlineMarkdown(parts[1]))
			}
			return false
		}
	}
	if parts := strings.Split(unwrapped, "-"); len(parts) == 2 {
		return singleSpecOrFindingRe.MatchString(stripInlineMarkdown(parts[0])) &&
			singleSpecOrFindingRe.MatchString(stripInlineMarkdown(parts[1]))
	}
	return false
}

func isSpecOrFindingList(s string) bool {
	unwrapped := stripInlineMarkdown(s)
	if unwrapped == "" {
		return false
	}
	fields := strings.FieldsFunc(unwrapped, func(r rune) bool {
		return r == ',' || r == ';' || r == '/'
	})
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		if !isSpecOrFindingRef(f) {
			return false
		}
	}
	return true
}

func fallbackMetadataTitle(segs []string) string {
	for _, seg := range segs {
		if val, ok := extractMetadataValue(seg, "surfaces:"); ok && isDescriptiveMetadataValue(val) {
			return val
		}
	}
	for _, seg := range segs {
		for _, prefix := range []string{"evidence:", "commit:"} {
			if val, ok := extractMetadataValue(seg, prefix); ok && isDescriptiveMetadataValue(val) {
				return val
			}
		}
	}
	return ""
}

func extractMetadataValue(seg, prefix string) (string, bool) {
	clean := strings.TrimSpace(seg)
	if strings.HasPrefix(strings.ToLower(clean), prefix) {
		return strings.TrimSpace(clean[len(prefix):]), true
	}
	unwrapped := stripInlineMarkdown(clean)
	if strings.HasPrefix(strings.ToLower(unwrapped), prefix) {
		return strings.TrimSpace(unwrapped[len(prefix):]), true
	}
	return "", false
}

func isDescriptiveMetadataValue(val string) bool {
	unwrapped := stripInlineMarkdown(val)
	if unwrapped == "" {
		return false
	}
	switch strings.ToLower(unwrapped) {
	case "pending", "none", "n/a", "-", "tbd":
		return false
	}
	if _, ok := parseStatusMarker(unwrapped); ok {
		return false
	}
	if bareGitSHARe.MatchString(unwrapped) {
		return false
	}
	return true
}

// parseTaskBracketHeader strips leading metadata/status bracket or parenthesized tags
// such as `[S1, S2]`, `[delegated]`, `(delegated)`, `(inline+verify)`, `[done]`, and
// optional delimited bare status words immediately following stripped tags, returning
// the clean title plus any normalized status found in those header markers.
func parseTaskBracketHeader(s string) (string, string) {
	rem := strings.TrimSpace(s)
	status := ""
	strippedTag := false

tagLoop:
	for rem != "" {
		switch rem[0] {
		case '[':
			end := strings.IndexByte(rem, ']')
			if end < 0 {
				break tagLoop
			}
			tag := strings.TrimSpace(rem[1:end])
			after := strings.TrimSpace(rem[end+1:])
			st, isSt := parseStatusMarker(tag)
			if !isSt && !isMetadataSegment(tag) && !hasColonAfterBrackets(after) {
				break tagLoop
			}
			if isSt {
				status = st
			}
			rem = after
			strippedTag = true
		case '(':
			end := closingParenIndex(rem)
			if end < 0 {
				break tagLoop
			}
			tag := strings.TrimSpace(rem[1:end])
			st, ok := parseParenMetadataTag(tag)
			if !ok {
				break tagLoop
			}
			if st != "" {
				status = st
			}
			rem = strings.TrimSpace(rem[end+1:])
			strippedTag = true
		default:
			break tagLoop
		}
	}

	if strippedTag && status == "" {
		if bareSt, afterBare, ok := consumeBareStatusWord(rem); ok {
			status = bareSt
			rem = afterBare
		}
	}
	return strings.TrimLeft(rem, ":.-—– \t"), status
}

// closingParenIndex returns the index of the ')' balancing the leading '(' in s,
// or -1 when s does not start with '(' or has unbalanced parentheses.
func closingParenIndex(s string) int {
	if s == "" || s[0] != '(' {
		return -1
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func hasColonAfterBrackets(s string) bool {
	rem := strings.TrimSpace(s)
	for strings.HasPrefix(rem, "[") {
		end := strings.IndexByte(rem, ']')
		if end < 0 {
			return false
		}
		rem = strings.TrimSpace(rem[end+1:])
	}
	return strings.HasPrefix(rem, ":")
}

var taskStatusCandidates = []struct {
	prefix string
	status string
}{
	{"in_progress", "in_progress"},
	{"in-progress", "in_progress"},
	{"done", "done"},
	{"skipped", "skipped"},
	{"failed", "failed"},
	{"pending", "pending"},
}

var trailingDashSeparators = []string{" — ", " – ", " - "}

var symmetricMarkdownDelims = []string{"`", "**", "__", "*"}

type dashSeparatorSpan struct {
	start int
	end   int
}

// findTopLevelDashSeparators collects " — ", " – ", and " - " separators in a
// single O(n) pass, ignoring anything inside parentheses or inline backtick
// code spans. An unclosed backtick treats the remainder as inside a code span.
func findTopLevelDashSeparators(s string) []dashSeparatorSpan {
	var spans []dashSeparatorSpan
	parenDepth := 0
	for i := 0; i < len(s); {
		switch s[i] {
		case '`':
			tickLen := 1
			for i+tickLen < len(s) && s[i+tickLen] == '`' {
				tickLen++
			}
			closeIdx := findClosingBackticks(s, i+tickLen, tickLen)
			if closeIdx < 0 {
				return spans
			}
			i = closeIdx + tickLen
		case '(':
			parenDepth++
			i++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
			i++
		case ' ':
			if parenDepth == 0 {
				matched := false
				for _, sep := range trailingDashSeparators {
					if strings.HasPrefix(s[i:], sep) {
						spans = append(spans, dashSeparatorSpan{start: i, end: i + len(sep)})
						i += len(sep)
						matched = true
						break
					}
				}
				if matched {
					continue
				}
			}
			i++
		default:
			i++
		}
	}
	return spans
}

func findClosingBackticks(s string, from, tickLen int) int {
	for i := from; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		n := 1
		for i+n < len(s) && s[i+n] == '`' {
			n++
		}
		if n == tickLen {
			return i
		}
		i += n
	}
	return -1
}

// parseTrailingDashStatus scans title from right to left across top-level
// " — ", " – ", or " - " separators (outside parens and inline code spans)
// followed strictly by an optional status: prefix, a normalized status token
// (bare or balanced inline markdown), and an allowed trailing delimiter (EOF,
// ".", "(", ":", ",", or ";"). Ordinary prose after a status word is never matched.
func parseTrailingDashStatus(title string) (status, cleanTitle string, ok bool) {
	spans := findTopLevelDashSeparators(title)
	for i := len(spans) - 1; i >= 0; i-- {
		span := spans[i]
		rhs := strings.TrimSpace(title[span.end:])
		if st, matched := parseTrailingStatusSuffix(rhs); matched {
			return st, strings.TrimSpace(title[:span.start]), true
		}
	}
	return "", "", false
}

func hasPrefixASCIIFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		a := s[i]
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if a != prefix[i] {
			return false
		}
	}
	return true
}

func parseTrailingStatusSuffix(rhs string) (string, bool) {
	cur := strings.TrimSpace(rhs)
	if cur == "" {
		return "", false
	}

	var token, after string
	if inner, rest, ok := consumeLeadingMarkdownSpan(cur); ok {
		tok := stripInlineMarkdown(inner)
		if len(tok) == len("status:") && hasPrefixASCIIFold(tok, "status:") {
			cur = strings.TrimSpace(rest)
		} else {
			if hasPrefixASCIIFold(tok, "status:") {
				tok = stripInlineMarkdown(strings.TrimSpace(tok[len("status:"):]))
			}
			if tok == "" {
				return "", false
			}
			token, after = tok, rest
		}
	} else if hasPrefixASCIIFold(cur, "status:") {
		cur = strings.TrimSpace(cur[len("status:"):])
	}

	bareMode := false
	if token == "" {
		if cur == "" {
			return "", false
		}
		if inner, rest, ok := consumeLeadingMarkdownSpan(cur); ok {
			token, after = stripInlineMarkdown(inner), rest
		} else if isLeadingMarkdownDelimiter(cur) {
			return "", false
		} else {
			bareMode = true
		}
	}

	for _, cand := range taskStatusCandidates {
		if bareMode {
			if hasPrefixASCIIFold(cur, cand.prefix) && hasValidTrailingStatusDelimiter(cur[len(cand.prefix):]) {
				return cand.status, true
			}
		} else if len(token) == len(cand.prefix) && hasPrefixASCIIFold(token, cand.prefix) && hasValidTrailingStatusDelimiter(after) {
			return cand.status, true
		}
	}
	return "", false
}

func isLeadingMarkdownDelimiter(s string) bool {
	return strings.HasPrefix(s, "`") || strings.HasPrefix(s, "*") || strings.HasPrefix(s, "_")
}

func consumeLeadingMarkdownSpan(s string) (inner, rest string, ok bool) {
	for _, delim := range symmetricMarkdownDelims {
		if !strings.HasPrefix(s, delim) {
			continue
		}
		dlen := len(delim)
		end := strings.Index(s[dlen:], delim)
		if end <= 0 {
			return "", "", false
		}
		return s[dlen : dlen+end], s[2*dlen+end:], true
	}
	if strings.HasPrefix(s, "_") {
		for j := 1; j < len(s); j++ {
			if s[j] != '_' {
				continue
			}
			hi := j + 2
			if hi > len(s) {
				hi = len(s)
			}
			if !hasBoundaryUnderscore(s[j-1 : hi]) {
				continue
			}
			if j == 1 {
				return "", "", false
			}
			return s[1:j], s[j+1:], true
		}
	}
	return "", "", false
}

func hasValidTrailingStatusDelimiter(after string) bool {
	if after == "" || after == "." {
		return true
	}
	trimmedLeft := strings.TrimLeft(after, " \t")
	if strings.HasPrefix(trimmedLeft, "(") {
		return true
	}
	return strings.HasPrefix(after, ":") || strings.HasPrefix(after, ",") || strings.HasPrefix(after, ";")
}

// parseParenMetadataTag accepts a leading parenthesized tag only when every
// comma-separated token is a recognized spec ref, route token, status marker, or git SHA.
func parseParenMetadataTag(tag string) (string, bool) {
	trimmed := strings.TrimSpace(tag)
	if trimmed == "" {
		return "", false
	}
	if isSpecOrFindingList(trimmed) {
		return "", true
	}
	unwrapped := stripInlineMarkdown(trimmed)
	outerWrapped := unwrapped != trimmed
	status := ""
	for _, part := range strings.Split(unwrapped, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return "", false
		}
		if isSpecOrFindingRef(tok) || isParenRouteToken(tok) || matchParenGitSHAToken(tok, outerWrapped) {
			continue
		}
		if st, ok := parseStatusMarker(tok); ok {
			status = st
			continue
		}
		return "", false
	}
	return status, true
}

func isParenGitSHAToken(raw string) bool {
	return matchParenGitSHAToken(raw, false)
}

func matchParenGitSHAToken(raw string, outerWrapped bool) bool {
	trimmed := strings.TrimSpace(raw)
	cleaned := stripInlineMarkdown(trimmed)
	low := strings.ToLower(cleaned)
	if strings.HasPrefix(low, "commit:") {
		val := stripInlineMarkdown(strings.TrimSpace(cleaned[len("commit:"):]))
		return bareGitSHARe.MatchString(val)
	}
	return matchesCommitSHA(cleaned, outerWrapped || cleaned != trimmed)
}

func isRouteAtom(tok string) bool {
	switch tok {
	case "inline", "delegated", "verify":
		return true
	default:
		return false
	}
}

// isRouteExpression matches single base routes ("inline", "delegated") or any
// `+`-joined combination of route tokens ("inline", "delegated", "verify"),
// with or without spaces around `+`.
func isRouteExpression(expr string) bool {
	cleaned := strings.ToLower(stripInlineMarkdown(expr))
	if cleaned == "" {
		return false
	}
	parts := strings.Split(cleaned, "+")
	if len(parts) == 1 {
		p := strings.TrimSpace(stripInlineMarkdown(parts[0]))
		return p == "inline" || p == "delegated"
	}
	for _, part := range parts {
		p := strings.TrimSpace(stripInlineMarkdown(part))
		if !isRouteAtom(p) {
			return false
		}
	}
	return true
}

func stripRoutePrefix(tok string) string {
	cleaned := stripInlineMarkdown(tok)
	low := strings.ToLower(cleaned)
	if strings.HasPrefix(low, "route:") {
		val := strings.TrimSpace(cleaned[len("route:"):])
		return strings.ToLower(stripInlineMarkdown(val))
	}
	return low
}

func isParenRouteToken(tok string) bool {
	return isRouteExpression(stripRoutePrefix(tok))
}

func isRouteMetadataSegment(low string) bool {
	if isRouteExpression(low) {
		return true
	}
	if idx := strings.IndexAny(low, "(:"); idx > 0 {
		prefix := strings.TrimSpace(low[:idx])
		if isRouteExpression(prefix) && matchesTokenWithDelimiter(low, prefix) {
			return true
		}
	}
	return false
}

// stripLeadingCommitSHA strips a leading 7-40 lowercase hex git commit SHA
// (optionally wrapped in inline markdown and/or followed by `:`, `—`, `–`, or `- `)
// when non-empty trailing title text follows. Inline-markdown-wrapped tokens strip
// any valid 7-40 lowercase hex SHA; bare tokens strip only when they contain both an
// ASCII digit (0-9) and a lowercase hex letter (a-f), preserving bare English words
// and numeric counts. SHA-only strings without trailing prose are returned unchanged.
func stripLeadingCommitSHA(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return trimmed
	}

	if idx := strings.IndexAny(trimmed, " \t"); idx > 0 {
		tok := trimmed[:idx]
		rest := strings.TrimSpace(trimmed[idx+1:])
		if isLeadingCommitSHAToken(tok) {
			if cleanRest := trimLeadingTitleSeparator(rest); cleanRest != "" {
				return cleanRest
			}
			return trimmed
		}
	}

	for i, r := range trimmed {
		if r == ':' || r == '—' || r == '–' {
			if i == 0 {
				break
			}
			prefix := strings.TrimSpace(trimmed[:i])
			rest := strings.TrimSpace(trimmed[i:])
			if isBareOrWrappedCommitSHA(prefix) {
				if cleanRest := trimLeadingTitleSeparator(rest); cleanRest != "" {
					return cleanRest
				}
				return trimmed
			}
			break
		}
	}

	return trimmed
}

func isLeadingCommitSHAToken(tok string) bool {
	trimmed := strings.TrimSpace(tok)
	if isBareOrWrappedCommitSHA(trimmed) {
		return true
	}
	if strings.HasSuffix(trimmed, ":") {
		if isBareOrWrappedCommitSHA(strings.TrimSuffix(trimmed, ":")) {
			return true
		}
	}
	unwrapped := stripInlineMarkdown(trimmed)
	if unwrapped != trimmed && strings.HasSuffix(unwrapped, ":") {
		inner := stripInlineMarkdown(strings.TrimSuffix(unwrapped, ":"))
		return matchesCommitSHA(inner, true)
	}
	return false
}

func isBareOrWrappedCommitSHA(tok string) bool {
	trimmed := strings.TrimSpace(tok)
	unwrapped := stripInlineMarkdown(trimmed)
	return matchesCommitSHA(unwrapped, unwrapped != trimmed)
}

func matchesCommitSHA(unwrapped string, wrapped bool) bool {
	if !bareGitSHARe.MatchString(unwrapped) {
		return false
	}
	return wrapped || hasDigitAndHexLetter(unwrapped)
}

func hasDigitAndHexLetter(s string) bool {
	hasDigit := false
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'a' && c <= 'f':
			hasLetter = true
		}
		if hasDigit && hasLetter {
			return true
		}
	}
	return false
}

func trimLeadingTitleSeparator(rest string) string {
	r := strings.TrimSpace(rest)
	for _, sep := range []string{"—", "–", ":"} {
		if strings.HasPrefix(r, sep) {
			return strings.TrimSpace(strings.TrimPrefix(r, sep))
		}
	}
	if strings.HasPrefix(r, "- ") || strings.HasPrefix(r, "-\t") {
		return strings.TrimSpace(strings.TrimPrefix(r, "-"))
	}
	return r
}

// consumeBareStatusWord consumes a leading status word only when it reaches
// end-of-line or is separated from the title by a delimiter (:, |, —, –, or space + -).
func consumeBareStatusWord(s string) (string, string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", "", false
	}
	low := strings.ToLower(trimmed)
	for _, cand := range taskStatusCandidates {
		if !strings.HasPrefix(low, cand.prefix) {
			continue
		}
		after := trimmed[len(cand.prefix):]
		if strings.TrimSpace(after) == "" {
			return cand.status, "", true
		}
		if hasLeadingBareStatusDelimiter(after) {
			return cand.status, after, true
		}
		return "", "", false
	}
	return "", "", false
}

func hasLeadingBareStatusDelimiter(after string) bool {
	if strings.HasPrefix(after, ":") ||
		strings.HasPrefix(after, "|") ||
		strings.HasPrefix(after, "—") ||
		strings.HasPrefix(after, "–") {
		return true
	}
	if strings.HasPrefix(after, " ") || strings.HasPrefix(after, "\t") {
		afterSpaces := strings.TrimLeft(after, " \t")
		return strings.HasPrefix(afterSpaces, ":") ||
			strings.HasPrefix(afterSpaces, "|") ||
			strings.HasPrefix(afterSpaces, "—") ||
			strings.HasPrefix(afterSpaces, "–") ||
			strings.HasPrefix(afterSpaces, "-")
	}
	return false
}

func matchesTokenWithDelimiter(low, token string) bool {
	return low == token ||
		strings.HasPrefix(low, token+"(") ||
		strings.HasPrefix(low, token+" (") ||
		strings.HasPrefix(low, token+":")
}

func parseStatusMarker(seg string) (string, bool) {
	cleaned := stripInlineMarkdown(seg)
	low := strings.ToLower(cleaned)
	if low == "" {
		return "", false
	}
	if strings.HasPrefix(low, "status:") {
		val := strings.TrimSpace(cleaned[len("status:"):])
		low = strings.ToLower(stripInlineMarkdown(val))
	}
	for _, cand := range taskStatusCandidates {
		if matchesTokenWithDelimiter(low, cand.prefix) {
			return cand.status, true
		}
	}
	return "", false
}

func isMetadataSegment(seg string) bool {
	unwrapped := stripInlineMarkdown(seg)
	low := strings.ToLower(unwrapped)
	if low == "" {
		return true
	}
	if isSpecOrFindingList(unwrapped) || isParenRouteToken(unwrapped) {
		return true
	}
	if _, ok := parseStatusMarker(unwrapped); ok {
		return true
	}
	if isRouteMetadataSegment(low) {
		return true
	}
	if bareGitSHARe.MatchString(unwrapped) {
		return true
	}
	return strings.HasPrefix(low, "status:") ||
		strings.HasPrefix(low, "route:") ||
		strings.HasPrefix(low, "commit:") ||
		strings.HasPrefix(low, "evidence:") ||
		strings.HasPrefix(low, "spec:") ||
		strings.HasPrefix(low, "specs:") ||
		strings.HasPrefix(low, "surfaces:")
}
