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
	"time"

	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/telemetry"
)

const (
	ViewSession = "session"
	ViewProject = "project"

	quotaCacheTTL    = 60 * time.Second
	gitCmdTimeout    = 1500 * time.Millisecond
	engramTimeout    = 400 * time.Millisecond
	defaultEngramURL = "http://127.0.0.1:7437/health"
)

var (
	specRefRe        = regexp.MustCompile(`(?i)^s\d+(?:\s*[,;/]\s*s\d+)*$`)
	oddTaskIDRe      = regexp.MustCompile(`(?i)^t\d+(?:[.-]\d+)*$`)
	engramHTTPClient = &http.Client{Timeout: engramTimeout}
)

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
	IsRepo        bool   `json:"is_repo"`
	RepoName      string `json:"repo_name"`
	Branch        string `json:"branch"`
	DirtyCount    int    `json:"dirty_count"`
	AddedLines    int    `json:"added_lines"`
	DeletedLines  int    `json:"deleted_lines"`
	CommitsAhead  int    `json:"commits_ahead"`
	BranchFiles   int    `json:"branch_files,omitempty"`
	BranchAdded   int    `json:"branch_added,omitempty"`
	BranchDeleted int    `json:"branch_deleted,omitempty"`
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
	CollectedAt       time.Time                  `json:"collected_at"`
	RepoRoot          string                     `json:"repo_root"`
	Mode              string                     `json:"mode"`
	Profile           string                     `json:"profile"`
	ProfileSource     string                     `json:"profile_source"`
	ViewMode          string                     `json:"view_mode"`
	ScopeID           string                     `json:"scope_id,omitempty"`
	SessionID         string                     `json:"session_id,omitempty"`
	SessionCount      int                        `json:"session_count,omitempty"`
	Sessions          []telemetry.SessionSummary `json:"sessions,omitempty"`
	Git               GitSummary                 `json:"git"`
	Live              *telemetry.RepoLiveState   `json:"live"`
	ModelCostUSD      map[string]float64       `json:"model_cost_usd,omitempty"`
	TotalCostUSD      *float64                 `json:"total_cost_usd,omitempty"`
	Quota             *telemetry.QuotaSnapshot `json:"quota,omitempty"`
	Tasks             *FeatureTasks            `json:"tasks,omitempty"`
	RDDMode           string                   `json:"rdd_mode"`
	RDDBackend        string                   `json:"rdd_backend"`
	RDDBackendVersion string                   `json:"rdd_backend_version,omitempty"`
	RDDStatus         string                   `json:"rdd_status"`
	RDDLineage        string                   `json:"rdd_lineage,omitempty"`
	RDDReviewDue      bool                     `json:"rdd_review_due"`
	RDDTier           string                   `json:"rdd_tier,omitempty"`
	EngramOK          bool                     `json:"engram_ok"`
	EngramVersion     string                   `json:"engram_version,omitempty"`
}

// SlowSnapshot holds the slower repository/process probes that can be cached briefly across 1s ticks.
type SlowSnapshot struct {
	CollectedAt       time.Time
	Mode              string
	Profile           string
	ProfileSource     string
	Git               GitSummary
	RDDMode           string
	RDDBackend        string
	RDDBackendVersion string
	RDDStatus         string
	RDDLineage        string
	RDDReviewDue      bool
	RDDTier           string
	EngramOK          bool
	EngramVersion     string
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
		CollectedAt:       now,
		RepoRoot:          root,
		Mode:              slow.Mode,
		Profile:           slow.Profile,
		ProfileSource:     slow.ProfileSource,
		Git:               slow.Git,
		RDDMode:           slow.RDDMode,
		RDDBackend:        slow.RDDBackend,
		RDDBackendVersion: slow.RDDBackendVersion,
		RDDStatus:         slow.RDDStatus,
		RDDLineage:        slow.RDDLineage,
		RDDReviewDue:      slow.RDDReviewDue,
		RDDTier:           slow.RDDTier,
		EngramOK:          slow.EngramOK,
		EngramVersion:     slow.EngramVersion,
	}

	MergeFastState(ctx, snap, root, opts, now)
	return snap
}

// CollectSlowSnapshot runs git, profile, RDD, and Engram probes.
func CollectSlowSnapshot(ctx context.Context, repoRoot string, now time.Time) SlowSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	gitSum := collectGitSummary(ctx, repoRoot)

	eff := profiles.ResolveEffectiveMode(repoRoot)
	mode := eff.Mode
	profile := eff.Profile
	profSource := "default"
	if pName, pSrc, _, err := profiles.ResolveEffectiveProfile(repoRoot); err == nil {
		if pName != "" {
			profile = pName
		}
		if pSrc != "" {
			profSource = pSrc
		}
	}

	rddSum := collectRDDStatus(repoRoot, gitSum)
	engOK, engVer := probeEngram(ctx)

	return SlowSnapshot{
		CollectedAt:       now,
		Mode:              mode,
		Profile:           profile,
		ProfileSource:     profSource,
		Git:               gitSum,
		RDDMode:           rddSum.Mode,
		RDDBackend:        rddSum.Backend,
		RDDBackendVersion: rddSum.BackendVersion,
		RDDStatus:         rddSum.Status,
		RDDLineage:        rddSum.Lineage,
		RDDReviewDue:      rddSum.ReviewDue,
		RDDTier:           rddSum.Tier,
		EngramOK:          engOK,
		EngramVersion:     engVer,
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
		finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, true)
		return
	}

	targetSessionID := strings.TrimSpace(opts.SessionID)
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
			finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, false)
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
		finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, false)
		return
	}

	_ = telemetry.SyncSessionTranscripts(repoRoot)
	live, _ := telemetry.LoadRepoState(repoRoot)
	finalizeLiveSnapshot(ctx, snap, repoRoot, opts, now, live, false)
}

func finalizeLiveSnapshot(ctx context.Context, snap *Snapshot, repoRoot string, opts CollectOptions, now time.Time, live *telemetry.RepoLiveState, useRepoTasks bool) {
	if live != nil {
		live.Prune(now)
	}
	snap.Live = live
	populateModelCosts(snap)
	if useRepoTasks {
		snap.Tasks = ParseFeatureTasks(repoRoot)
	} else if live != nil && live.Session.TaskFile != "" {
		snap.Tasks = ParseFeatureTaskFile(repoRoot, live.Session.TaskFile)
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

	if porcelain, pErr := runGitRawTimeout(ctx, repoRoot, "status", "--porcelain"); pErr == nil {
		for _, line := range strings.Split(strings.TrimRight(porcelain, "\r\n"), "\n") {
			if line == "" || isUntrackedOddEntry(line) {
				continue
			}
			sum.DirtyCount++
		}
	}

	numstat, nErr := runGitRawTimeout(ctx, repoRoot, "diff", "--numstat", "HEAD")
	if nErr != nil {
		// Fallback for unborn HEAD (initial commits before first commit).
		unstaged, _ := runGitRawTimeout(ctx, repoRoot, "diff", "--numstat")
		staged, _ := runGitRawTimeout(ctx, repoRoot, "diff", "--cached", "--numstat")
		numstat = unstaged + "\n" + staged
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
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		files++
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

	rep, statusErr := rdd.Status(repoRoot, "")
	committedOnly := gitSum.DirtyCount == 0
	ass, assessErr := rdd.Assess(rdd.AssessOptions{Cwd: repoRoot, CommittedOnly: committedOnly})
	resolved := resolveRDDStatus(rep, statusErr, ass, assessErr, committedOnly)
	resolved.Mode = summary.Mode
	resolved.Backend = summary.Backend
	resolved.BackendVersion = summary.BackendVersion
	return resolved
}

// resolveRDDStatus reconciles the latest RDD receipt with the current candidate assessment.
func resolveRDDStatus(rep *rdd.StatusReport, statusErr error, ass *rdd.Assessment, assessErr error, committedOnly bool) rddStatusSummary {
	var out rddStatusSummary
	var latestHeadSHA, latestCandidateSHA string
	if statusErr == nil && rep != nil && rep.LatestReceipt != nil {
		out.Lineage = rep.LatestReceipt.LineageID
		out.Status = strings.TrimSpace(rep.LatestReceipt.Status)
		latestHeadSHA = strings.TrimSpace(rep.LatestReceipt.HeadSHA)
		latestCandidateSHA = strings.TrimSpace(rep.LatestReceipt.CandidateSHA256)
	}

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
		assessHeadSHA := strings.TrimSpace(ass.HeadSHA)
		switch {
		case out.Status == "frozen" || out.Status == "approved" || out.Status == "correction_required" || out.Status == "escalated":
			// Active in-flight receipt takes precedence.
		case ackCoversCurrent:
			out.ReviewDue = false
		case ass.ReviewDue:
			out.Status = "review_due"
			out.ReviewDue = true
		case out.Status == "acknowledged":
			if latestHeadSHA != "" && assessHeadSHA != "" && !strings.EqualFold(latestHeadSHA, assessHeadSHA) {
				out.Status = "up to date"
				out.Lineage = ""
			}
		default:
			out.Status = "up to date"
		}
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

func probeEngram(ctx context.Context) (bool, string) {
	url := strings.TrimSpace(os.Getenv("GENTLE_ODD_ENGRAM_HEALTH_URL"))
	if url == "" {
		url = defaultEngramURL
	}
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

// ParseFeatureTasks scans <repoRoot>/odd/tasks/*.md, selects the most recently modified .md file,
// and parses its `## Tasks` section into concise TaskItems.
func ParseFeatureTasks(repoRoot string) *FeatureTasks {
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

	chosen := cands[0]
	data, err := os.ReadFile(chosen.path)
	if err != nil {
		return nil
	}
	relFile := filepath.ToSlash(filepath.Join("odd", "tasks", chosen.name))
	return buildFeatureTasks(relFile, chosen.name, data)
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

func parseTasksMarkdown(raw string) []TaskItem {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	inTasks := false
	var items []TaskItem

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			heading := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
			if heading == "tasks" {
				inTasks = true
				continue
			}
			if inTasks {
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
	var rest string

	switch {
	case strings.HasPrefix(line, "- [x] "), strings.HasPrefix(line, "- [X] "),
		strings.HasPrefix(line, "* [x] "), strings.HasPrefix(line, "* [X] "):
		isCheckbox = true
		doneBox = true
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
	if rest == "" {
		return TaskItem{}, false
	}

	segments := strings.Split(rest, "|")
	firstSeg := strings.TrimSpace(segments[0])
	fields := strings.Fields(firstSeg)
	if len(fields) == 0 {
		return TaskItem{}, false
	}

	id := strings.TrimRight(fields[0], ":.-")
	if !isCheckbox && !oddTaskIDRe.MatchString(id) {
		return TaskItem{}, false
	}

	afterID := strings.TrimSpace(strings.TrimPrefix(firstSeg, fields[0]))
	inlineTitle, bracketStatus := parseTaskBracketHeader(afterID)

	status := "pending"
	if doneBox {
		status = "done"
	} else if bracketStatus != "" {
		status = bracketStatus
	} else {
		for _, seg := range segments[1:] {
			if st, ok := parseStatusMarker(seg); ok {
				status = st
				break
			}
		}
		if status == "pending" {
			lowRest := strings.ToLower(rest)
			if strings.Contains(lowRest, "status: in_progress") || strings.Contains(lowRest, "status:in_progress") {
				status = "in_progress"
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
		title = id
	}

	return TaskItem{
		ID:     id,
		Title:  title,
		Status: status,
	}, true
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

// parseParenMetadataTag accepts a leading parenthesized tag only when every
// comma-separated token is a recognized spec ref, route token, or status marker.
func parseParenMetadataTag(tag string) (string, bool) {
	trimmed := strings.TrimSpace(tag)
	if trimmed == "" {
		return "", false
	}
	if specRefRe.MatchString(trimmed) {
		return "", true
	}
	status := ""
	for _, part := range strings.Split(trimmed, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return "", false
		}
		if specRefRe.MatchString(tok) || isParenRouteToken(tok) {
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

var taskRouteTokens = []string{
	"inline+verify",
	"delegated+verify",
	"inline",
	"delegated",
}

func isParenRouteToken(tok string) bool {
	low := strings.ToLower(strings.TrimSpace(tok))
	if strings.HasPrefix(low, "route:") {
		low = strings.TrimSpace(strings.TrimPrefix(low, "route:"))
	}
	for _, rt := range taskRouteTokens {
		if low == rt {
			return true
		}
	}
	return false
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
	low := strings.ToLower(strings.TrimSpace(seg))
	if low == "" {
		return "", false
	}
	if strings.HasPrefix(low, "status:") {
		low = strings.TrimSpace(strings.TrimPrefix(low, "status:"))
	}
	for _, cand := range taskStatusCandidates {
		if matchesTokenWithDelimiter(low, cand.prefix) {
			return cand.status, true
		}
	}
	return "", false
}

func isMetadataSegment(seg string) bool {
	low := strings.ToLower(strings.TrimSpace(seg))
	if low == "" {
		return true
	}
	if specRefRe.MatchString(low) || isParenRouteToken(low) {
		return true
	}
	if _, ok := parseStatusMarker(low); ok {
		return true
	}
	for _, rt := range taskRouteTokens {
		if matchesTokenWithDelimiter(low, rt) {
			return true
		}
	}
	return strings.HasPrefix(low, "status:") || strings.HasPrefix(low, "route:")
}
