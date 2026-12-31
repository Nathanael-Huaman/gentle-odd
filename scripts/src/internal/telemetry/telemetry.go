package telemetry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	LiveStateVersion = "gentle-odd.live/v1"

	EnvSessionScope              = "GENTLE_ODD_SESSION_SCOPE"
	EnvAntigravityConversationID = "ANTIGRAVITY_CONVERSATION_ID"

	finishedRetentionTTL = 24 * time.Hour
	maxFinishedJobs      = 3
	maxFinishedAgents    = 8
	staleRunningJobTTL     = 15 * time.Minute
	staleBgJobTTL          = 30 * time.Minute
	staleRunningAgentTTL   = 30 * time.Minute
	staleWorkingSessionTTL = 10 * time.Minute
	maxTranscriptCursors   = 64

	staleScopeTTL        = 24 * time.Hour
	staleSessionTTL      = 7 * 24 * time.Hour
	staleTempFileTTL     = 10 * time.Minute
	maxRetainedSessions  = 50
	maxSyncSessions      = 16
	syncSessionTTL       = 24 * time.Hour

	lockTimeout           = 2 * time.Second
	quotaTimeout          = 8 * time.Second
	maxLiveStateFileBytes = int64(4 * 1024 * 1024)
)

var (
	pathMuMapMu      sync.Mutex
	pathMuMap        = map[string]*sync.Mutex{}
	idSeq            uint64
	safeStorageKeyRe = regexp.MustCompile(`\A[a-z0-9][a-z0-9_-]{0,63}\z`)
	isProcessAlive   = defaultProcessAlive
)

func defaultProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true
	}
	if errors.Is(err, syscall.ESRCH) {
		return false
	}
	return true
}

// ActiveSessionIDFromEnv returns the trimmed ANTIGRAVITY_CONVERSATION_ID env var.
func ActiveSessionIDFromEnv() string {
	return strings.TrimSpace(os.Getenv(EnvAntigravityConversationID))
}

// ActiveScopeIDFromEnv returns the trimmed GENTLE_ODD_SESSION_SCOPE env var.
func ActiveScopeIDFromEnv() string {
	return strings.TrimSpace(os.Getenv(EnvSessionScope))
}

func nextID(prefix string, now time.Time) string {
	seq := atomic.AddUint64(&idSeq, 1)
	if strings.TrimSpace(prefix) == "" {
		prefix = "item"
	}
	return fmt.Sprintf("%s-%d-%d", prefix, now.UnixNano(), seq)
}

// StateDir returns the persistent state directory matching profiles.GlobalStateDir().
func StateDir() string {
	if v := strings.TrimSpace(os.Getenv("GENTLE_ODD_STATE_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "gentle-odd-state")
	}
	return filepath.Join(home, ".gemini", "config", "plugins", "gentle-odd", ".state")
}

// LiveDir returns the live telemetry directory (<stateDir>/live).
func LiveDir() string {
	return filepath.Join(StateDir(), "live")
}

// CanonicalRepoRoot cleans and best-effort resolves symlinks for repoRoot.
func CanonicalRepoRoot(repoRoot string) string {
	trimmed := strings.TrimSpace(repoRoot)
	if trimmed == "" {
		if wd, err := os.Getwd(); err == nil {
			trimmed = wd
		}
	}
	clean := filepath.Clean(trimmed)
	if clean != "" && !filepath.IsAbs(clean) {
		if abs, err := filepath.Abs(clean); err == nil {
			clean = abs
		}
	}
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		clean = eval
	}
	return filepath.Clean(clean)
}

func repoHash(repoRoot string) string {
	canon := CanonicalRepoRoot(repoRoot)
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:8])
}

func safeStorageKey(raw string) string {
	if safeStorageKeyRe.MatchString(raw) {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "key-" + hex.EncodeToString(sum[:16])
}

// RepoStatePath returns <stateDir>/live/repo-<sha256[:16](canonicalRepoRoot)>.json.
func RepoStatePath(repoRoot string) string {
	return filepath.Join(LiveDir(), "repo-"+repoHash(repoRoot)+".json")
}

// SessionsDir returns <stateDir>/live/sessions/<repoHash>.
func SessionsDir(repoRoot string) string {
	return filepath.Join(LiveDir(), "sessions", repoHash(repoRoot))
}

// SessionStatePath returns <stateDir>/live/sessions/<repoHash>/<safeKey>.json.
func SessionStatePath(repoRoot, sessionID string) string {
	return filepath.Join(SessionsDir(repoRoot), safeStorageKey(sessionID)+".json")
}

// ScopesDir returns <stateDir>/live/scopes.
func ScopesDir() string {
	return filepath.Join(LiveDir(), "scopes")
}

// ScopePath returns <stateDir>/live/scopes/<safeKey>.json.
func ScopePath(scopeID string) string {
	return filepath.Join(ScopesDir(), safeStorageKey(scopeID)+".json")
}

// QuotaCachePath returns <stateDir>/live/quota.json.
func QuotaCachePath() string {
	return filepath.Join(LiveDir(), "quota.json")
}

// SessionInfo tracks the active conversation state for a repository.
type SessionInfo struct {
	ConversationID string    `json:"conversation_id,omitempty"`
	TranscriptPath string    `json:"transcript_path,omitempty"`
	TaskFile       string    `json:"task_file,omitempty"`
	State          string    `json:"state"`
	ActiveModel    string    `json:"active_model,omitempty"`
	ContextPct     int       `json:"context_pct"`
	LastTool       string    `json:"last_tool,omitempty"`
	DiscoveryCalls int       `json:"discovery_calls"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// ScopeBinding binds an opaque GENTLE_ODD_SESSION_SCOPE token to a repository and conversation.
type ScopeBinding struct {
	ScopeID        string    `json:"scope_id"`
	RepoRoot       string    `json:"repo_root"`
	ConversationID string    `json:"conversation_id,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// SessionSummary provides lightweight metadata for listing per-repo sessions.
type SessionSummary struct {
	ConversationID string    `json:"conversation_id"`
	State          string    `json:"state"`
	ActiveModel    string    `json:"active_model,omitempty"`
	ContextPct     int       `json:"context_pct"`
	TaskFile       string    `json:"task_file,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
	TotalTokens    int64     `json:"total_tokens"`
	ActiveJobs     int       `json:"active_jobs"`
	ActiveAgents   int       `json:"active_agents"`
}

// JobEntry tracks one foreground or background shell command.
type JobEntry struct {
	ID        string     `json:"id"`
	CallID    string     `json:"call_id,omitempty"`
	Label     string     `json:"label"`
	Command   string     `json:"command"`
	Status    string     `json:"status"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	ExitCode  *int       `json:"exit_code,omitempty"`
	TaskID    string     `json:"task_id,omitempty"`
	LogPath   string     `json:"log_path,omitempty"`
}

// TokenUsage holds token counts reported by `agy -p --output-format json`.
type TokenUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

// CacheHitPct returns CacheReadTokens / (InputTokens + CacheReadTokens) * 100.
func CacheHitPct(u TokenUsage) (float64, bool) {
	denom := u.InputTokens + u.CacheReadTokens
	if denom <= 0 {
		return 0, false
	}
	return (float64(u.CacheReadTokens) / float64(denom)) * 100, true
}

// AgentEntry tracks one bounded subagent invocation.
type AgentEntry struct {
	ID             string     `json:"id"`
	Role           string     `json:"role"`
	Model          string     `json:"model"`
	Effort         string     `json:"effort,omitempty"`
	ConversationID string     `json:"conversation_id,omitempty"`
	CallID         string     `json:"call_id,omitempty"`
	PID            int        `json:"pid,omitempty"`
	Status         string     `json:"status"`
	StartedAt      time.Time  `json:"started_at"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	DurationMs     int64      `json:"duration_ms,omitempty"`
	Usage          TokenUsage `json:"usage"`
}

// PendingSubagentCall stores bounded metadata for an in-flight invoke_subagent tool call
// across incremental transcript sync windows.
type PendingSubagentCall struct {
	CallID    string    `json:"call_id,omitempty"`
	Role      string    `json:"role,omitempty"`
	Model     string    `json:"model,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
}

// TranscriptCursor tracks incremental reading progress for a transcript.jsonl file.
type TranscriptCursor struct {
	Path                 string                `json:"path,omitempty"`
	ByteOffset           int64                 `json:"byte_offset"`
	ModTimeUnixNano      int64                 `json:"mod_time_unix_nano,omitempty"`
	LastStepIndex        int                   `json:"last_step_index"`
	LastSyncedStep       int                   `json:"last_synced_step,omitempty"`
	HeadDigest           string                `json:"head_digest,omitempty"`
	LastModel            string                `json:"last_model,omitempty"`
	CountedModels        []string              `json:"counted_models,omitempty"`
	PendingSubagentCalls []PendingSubagentCall `json:"pending_subagent_calls,omitempty"`
	IsSubagent           bool                  `json:"is_subagent,omitempty"`
	UpdatedAt            time.Time             `json:"updated_at"`
}

// ModelUsageEntry aggregates runs and token usage for a single model.
type ModelUsageEntry struct {
	Model      string     `json:"model"`
	Runs       int        `json:"runs"`
	Usage      TokenUsage `json:"usage"`
	LastUsedAt time.Time  `json:"last_used_at"`
}

// RepoLiveState is the persisted per-repository live telemetry document.
type RepoLiveState struct {
	Version           string                      `json:"version"`
	RepoRoot          string                      `json:"repo_root"`
	UpdatedAt         time.Time                   `json:"updated_at"`
	Session           SessionInfo                 `json:"session"`
	Jobs              []JobEntry                  `json:"jobs"`
	Agents            []AgentEntry                `json:"agents"`
	Models            map[string]ModelUsageEntry  `json:"models"`
	TranscriptCursors map[string]TranscriptCursor `json:"transcript_cursors,omitempty"`
}

// QuotaBucket represents a single quota window (5h or weekly).
type QuotaBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time"`
	Description       string  `json:"description,omitempty"`
	Disabled          bool    `json:"disabled,omitempty"`
}

// QuotaGroup groups quota buckets by provider/model family.
type QuotaGroup struct {
	Name    string        `json:"name"`
	Buckets []QuotaBucket `json:"buckets"`
}

// QuotaSnapshot holds cached `agy usage --json` quota state.
type QuotaSnapshot struct {
	FetchedAt time.Time    `json:"fetched_at"`
	Groups    []QuotaGroup `json:"groups"`
	Error     string       `json:"error,omitempty"`
}

func newRepoLiveState(canonRoot string) *RepoLiveState {
	return &RepoLiveState{
		Version:  LiveStateVersion,
		RepoRoot: canonRoot,
		Session: SessionInfo{
			State:      "idle",
			ContextPct: -1,
		},
		Jobs:              []JobEntry{},
		Agents:            []AgentEntry{},
		Models:            map[string]ModelUsageEntry{},
		TranscriptCursors: map[string]TranscriptCursor{},
	}
}

func normalizeRepoLiveState(st *RepoLiveState, canonRoot string) *RepoLiveState {
	if st == nil {
		return newRepoLiveState(canonRoot)
	}
	if st.Version == "" {
		st.Version = LiveStateVersion
	}
	if st.RepoRoot == "" {
		st.RepoRoot = canonRoot
	}
	if st.Session.State == "" {
		st.Session.State = "idle"
	}
	if st.Jobs == nil {
		st.Jobs = []JobEntry{}
	}
	if st.Agents == nil {
		st.Agents = []AgentEntry{}
	}
	if st.Models == nil {
		st.Models = map[string]ModelUsageEntry{}
	}
	if st.TranscriptCursors == nil {
		st.TranscriptCursors = map[string]TranscriptCursor{}
	}
	return st
}

func reconcileDeadAgents(st *RepoLiveState, now time.Time) {
	if st == nil {
		return
	}
	for i := range st.Agents {
		ag := &st.Agents[i]
		if ag.Effort == "native" || ag.Status != "running" || ag.PID <= 0 {
			continue
		}
		if !isProcessAlive(ag.PID) {
			end := now
			ag.Status = "error"
			ag.EndedAt = &end
			if !ag.StartedAt.IsZero() && end.After(ag.StartedAt) {
				ag.DurationMs = end.Sub(ag.StartedAt).Milliseconds()
			}
		}
	}
}

func hasLiveActiveWork(st *RepoLiveState, now time.Time) bool {
	if st == nil {
		return false
	}
	for _, j := range st.Jobs {
		switch j.Status {
		case "running":
			if j.StartedAt.IsZero() || now.Sub(j.StartedAt) <= staleRunningJobTTL {
				return true
			}
		case "bg":
			if j.StartedAt.IsZero() || now.Sub(j.StartedAt) <= staleBgJobTTL {
				return true
			}
		}
	}
	for _, a := range st.Agents {
		if a.Status == "running" && (a.StartedAt.IsZero() || now.Sub(a.StartedAt) <= staleRunningAgentTTL) {
			return true
		}
	}
	return false
}

func reconcileStaleState(st *RepoLiveState, now time.Time) {
	if st == nil {
		return
	}
	reconcileDeadAgents(st, now)
	if st.Session.State == "working" && !st.Session.UpdatedAt.IsZero() && now.Sub(st.Session.UpdatedAt) > staleWorkingSessionTTL && !hasLiveActiveWork(st, now) {
		st.Session.State = "idle"
	}
}

// Prune removes stale active entries and finished entries past retention or per-type finished caps.
func (s *RepoLiveState) Prune(now time.Time) {
	if s == nil {
		return
	}
	reconcileDeadAgents(s, now)
	s.Jobs = pruneJobs(s.Jobs, now)
	s.Agents = pruneAgents(s.Agents, now)
	s.TranscriptCursors = pruneTranscriptCursors(s.TranscriptCursors, s.Session.ConversationID, s.Agents, now)
	reconcileStaleState(s, now)
}

func pruneTranscriptCursors(cursors map[string]TranscriptCursor, sessionConvID string, agents []AgentEntry, now time.Time) map[string]TranscriptCursor {
	if len(cursors) == 0 {
		return map[string]TranscriptCursor{}
	}
	protected := make(map[string]bool, len(agents)+1)
	if id := strings.TrimSpace(sessionConvID); id != "" {
		protected[id] = true
	}
	for _, ag := range agents {
		if id := strings.TrimSpace(ag.ConversationID); id != "" {
			protected[id] = true
		}
	}

	type cursorItem struct {
		id        string
		cur       TranscriptCursor
		protected bool
	}
	items := make([]cursorItem, 0, len(cursors))
	for id, cur := range cursors {
		isProt := protected[id]
		if !isProt {
			if cur.UpdatedAt.IsZero() || now.Sub(cur.UpdatedAt) > finishedRetentionTTL {
				continue
			}
		}
		items = append(items, cursorItem{id: id, cur: cur, protected: isProt})
	}

	if len(items) > maxTranscriptCursors {
		sort.Slice(items, func(i, j int) bool {
			if items[i].protected != items[j].protected {
				return items[i].protected
			}
			if !items[i].cur.UpdatedAt.Equal(items[j].cur.UpdatedAt) {
				return items[i].cur.UpdatedAt.After(items[j].cur.UpdatedAt)
			}
			return items[i].id < items[j].id
		})
		items = items[:maxTranscriptCursors]
	}

	out := make(map[string]TranscriptCursor, len(items))
	for _, it := range items {
		out[it.id] = it.cur
	}
	return out
}

// pruneTimedEntries retains active entries within their TTL and up to maxFinished
// recently finished entries within finishedRetentionTTL.
func pruneTimedEntries[T any](
	entries []T,
	now time.Time,
	maxFinished int,
	describe func(T) (startedAt time.Time, endedAt *time.Time, activeTTL time.Duration, isActive bool),
) []T {
	type finishedItem struct {
		idx     int
		endedAt time.Time
		started time.Time
	}
	keepIdx := make([]bool, len(entries))
	var finished []finishedItem

	for i, entry := range entries {
		startedAt, endedAt, activeTTL, isActive := describe(entry)
		if isActive {
			if startedAt.IsZero() || now.Sub(startedAt) <= activeTTL {
				keepIdx[i] = true
			}
			continue
		}
		end := startedAt
		if endedAt != nil {
			end = *endedAt
		}
		if !end.IsZero() && now.Sub(end) <= finishedRetentionTTL {
			finished = append(finished, finishedItem{idx: i, endedAt: end, started: startedAt})
		}
	}

	sort.Slice(finished, func(i, j int) bool {
		if !finished[i].endedAt.Equal(finished[j].endedAt) {
			return finished[i].endedAt.After(finished[j].endedAt)
		}
		if !finished[i].started.Equal(finished[j].started) {
			return finished[i].started.After(finished[j].started)
		}
		return finished[i].idx > finished[j].idx
	})
	for i := 0; i < len(finished) && i < maxFinished; i++ {
		keepIdx[finished[i].idx] = true
	}

	out := make([]T, 0, len(entries))
	for i, entry := range entries {
		if keepIdx[i] {
			out = append(out, entry)
		}
	}
	return out
}

func pruneJobs(jobs []JobEntry, now time.Time) []JobEntry {
	return pruneTimedEntries(jobs, now, maxFinishedJobs, func(j JobEntry) (time.Time, *time.Time, time.Duration, bool) {
		switch j.Status {
		case "running":
			return j.StartedAt, j.EndedAt, staleRunningJobTTL, true
		case "bg":
			return j.StartedAt, j.EndedAt, staleBgJobTTL, true
		default:
			return j.StartedAt, j.EndedAt, 0, false
		}
	})
}

func pruneAgents(agents []AgentEntry, now time.Time) []AgentEntry {
	return pruneTimedEntries(agents, now, maxFinishedAgents, func(a AgentEntry) (time.Time, *time.Time, time.Duration, bool) {
		if a.Status == "running" {
			return a.StartedAt, a.EndedAt, staleRunningAgentTTL, true
		}
		return a.StartedAt, a.EndedAt, 0, false
	})
}

func ensureLiveDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

func pathMutex(targetPath string) *sync.Mutex {
	pathMuMapMu.Lock()
	defer pathMuMapMu.Unlock()
	mu, ok := pathMuMap[targetPath]
	if !ok {
		mu = &sync.Mutex{}
		pathMuMap[targetPath] = mu
	}
	return mu
}

func withFileLock(targetPath string, fn func() error) error {
	mu := pathMutex(targetPath)
	mu.Lock()
	defer mu.Unlock()

	if err := ensureLiveDir(filepath.Dir(targetPath)); err != nil {
		return err
	}
	lockPath := targetPath + ".lock"
	deadline := time.Now().Add(lockTimeout)

	var lockedFile *os.File
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		_ = f.Chmod(0o600)

		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			fdInfo, fdErr := f.Stat()
			pathInfo, pathErr := os.Stat(lockPath)
			if fdErr == nil && pathErr == nil && os.SameFile(fdInfo, pathInfo) {
				lockedFile = f
				break
			}
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		} else {
			_ = f.Close()
			if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
				return err
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("acquire lock %s: timeout", lockPath)
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer func() {
		_ = syscall.Flock(int(lockedFile.Fd()), syscall.LOCK_UN)
		_ = lockedFile.Close()
	}()

	return fn()
}

func writeJSONAtomic(targetPath string, v any) error {
	dir := filepath.Dir(targetPath)
	if err := ensureLiveDir(dir); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(dir, filepath.Base(targetPath)+".tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmpFile.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// sweepStaleTempFiles removes orphaned regular *.tmp.* files in dir older than grace.
// Symlinks, directories, non-regular files, and normal .json/.lock files are never touched.
func sweepStaleTempFiles(dir string, now time.Time, grace time.Duration) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if grace <= 0 {
		grace = staleTempFileTTL
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.Contains(name, ".tmp.") {
			continue
		}
		full := filepath.Join(dir, name)
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if now.Sub(info.ModTime()) > grace {
			_ = os.Remove(full)
		}
	}
}

func containsASCIIControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func readRegularFileBounded(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, info, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > maxBytes {
		return nil, info, fmt.Errorf("%s exceeds maximum size of %d bytes", path, maxBytes)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, info, err
	}
	defer f.Close()

	fInfo, err := f.Stat()
	if err != nil {
		return nil, info, err
	}
	if !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return nil, info, fmt.Errorf("%s changed or is not a regular file", path)
	}
	if fInfo.Size() > maxBytes {
		return nil, info, fmt.Errorf("%s exceeds maximum size of %d bytes", path, maxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, info, err
	}
	if int64(len(data)) > maxBytes {
		return nil, info, fmt.Errorf("%s exceeds maximum size of %d bytes", path, maxBytes)
	}
	return data, fInfo, nil
}

func readRepoStateUnlocked(path, canonRoot string) (*RepoLiveState, error) {
	data, _, err := readRegularFileBounded(path, maxLiveStateFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return newRepoLiveState(canonRoot), nil
		}
		return newRepoLiveState(canonRoot), err
	}
	var st RepoLiveState
	if err := json.Unmarshal(data, &st); err != nil {
		return newRepoLiveState(canonRoot), err
	}
	return normalizeRepoLiveState(&st, canonRoot), nil
}

func statePathForSession(canonRoot, sessionID string) (string, string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return RepoStatePath(canonRoot), ""
	}
	return SessionStatePath(canonRoot, sid), sid
}

// LoadRepoState reads the live telemetry state for repoRoot, returning an initialized empty state if absent.
func LoadRepoState(repoRoot string) (*RepoLiveState, error) {
	return LoadSessionState(repoRoot, "")
}

// LoadSessionState reads the live telemetry state for sessionID in repoRoot,
// delegating to the legacy repo state file when sessionID is empty.
func LoadSessionState(repoRoot, sessionID string) (*RepoLiveState, error) {
	canon := CanonicalRepoRoot(repoRoot)
	targetPath, sid := statePathForSession(canon, sessionID)
	st, err := readRepoStateUnlocked(targetPath, canon)
	if sid != "" && strings.TrimSpace(st.Session.ConversationID) == "" {
		st.Session.ConversationID = sid
	}
	reconcileStaleState(st, time.Now().UTC())
	return st, err
}

func updateRepoState(repoRoot string, fn func(st *RepoLiveState, now time.Time)) error {
	return updateStateForSession(repoRoot, "", fn)
}

func updateStateForSession(repoRoot, sessionID string, fn func(st *RepoLiveState, now time.Time)) error {
	canon := CanonicalRepoRoot(repoRoot)
	targetPath, sid := statePathForSession(canon, sessionID)
	return updateStateAtPath(canon, targetPath, sid, fn)
}

func updateStateAtPath(canonRoot, targetPath, fallbackSessionID string, fn func(st *RepoLiveState, now time.Time)) error {
	return updateStateAtPathOpts(canonRoot, targetPath, fallbackSessionID, false, fn)
}

func updateStateAtPathOpts(canonRoot, targetPath, fallbackSessionID string, skipSweep bool, fn func(st *RepoLiveState, now time.Time)) error {
	sid := strings.TrimSpace(fallbackSessionID)
	err := withFileLock(targetPath, func() error {
		st, err := readRepoStateUnlocked(targetPath, canonRoot)
		if err != nil {
			// Recover cleanly from corrupt JSON by starting fresh rather than failing future writes.
			st = newRepoLiveState(canonRoot)
		}
		if sid != "" && strings.TrimSpace(st.Session.ConversationID) == "" {
			st.Session.ConversationID = sid
		}
		now := time.Now().UTC()
		fn(st, now)
		if sid != "" && strings.TrimSpace(st.Session.ConversationID) == "" {
			st.Session.ConversationID = sid
		}
		st.Prune(now)
		st.UpdatedAt = now
		return writeJSONAtomic(targetPath, st)
	})
	if err == nil && !skipSweep {
		now := time.Now().UTC()
		liveDir := LiveDir()
		sweepStaleTempFiles(liveDir, now, staleTempFileTTL)
		if dir := filepath.Dir(targetPath); dir != liveDir {
			sweepStaleTempFiles(dir, now, staleTempFileTTL)
		}
	}
	return err
}

// UpdateSession atomically updates Session fields for repoRoot.
func UpdateSession(repoRoot string, fn func(*SessionInfo)) error {
	return UpdateSessionForSession(repoRoot, "", func(s *SessionInfo, _ time.Time) {
		if fn != nil {
			fn(s)
		}
	})
}

// UpdateSessionForSession atomically updates Session fields for sessionID in repoRoot.
func UpdateSessionForSession(repoRoot, sessionID string, fn func(*SessionInfo, time.Time)) error {
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		prevID := st.Session.ConversationID
		prevPath := st.Session.TranscriptPath
		if fn != nil {
			fn(&st.Session, now)
		}
		if prevID != "" && st.Session.ConversationID != "" && st.Session.ConversationID != prevID && st.Session.TranscriptPath == prevPath {
			st.Session.TranscriptPath = ""
		}
		st.Session.UpdatedAt = now
	})
}

// RecordStatusline updates ActiveModel and ContextPct without clobbering State, Jobs, or Agents.
func RecordStatusline(repoRoot, activeModel string, contextPct int) error {
	return RecordStatuslineForSession(repoRoot, "", activeModel, contextPct, contextPct >= 0)
}

func applyStatuslineFields(st *RepoLiveState, trimmedModel string, contextPct int, hasContext bool) {
	if trimmedModel != "" {
		st.Session.ActiveModel = trimmedModel
	}
	if hasContext && contextPct >= 0 {
		if contextPct > 100 {
			contextPct = 100
		}
		st.Session.ContextPct = contextPct
	}
}

func applySessionTranscriptMetadata(st *RepoLiveState, sid, id, cleanTP string) {
	prevID := st.Session.ConversationID
	if id != "" {
		st.Session.ConversationID = id
	} else if sid != "" && st.Session.ConversationID == "" {
		st.Session.ConversationID = sid
	}
	if cleanTP != "" {
		st.Session.TranscriptPath = cleanTP
	} else if id != "" && prevID != "" && id != prevID {
		st.Session.TranscriptPath = ""
	}
}

// RecordStatuslineForSession updates ActiveModel and ContextPct for sessionID without clobbering other fields.
func RecordStatuslineForSession(repoRoot, sessionID, model string, contextPct int, hasContext bool) error {
	trimmedModel := strings.TrimSpace(model)
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		applyStatuslineFields(st, trimmedModel, contextPct, hasContext)
		st.Session.UpdatedAt = now
	})
}

// RecordStatuslineUpdate atomically applies statusline model/context updates and optional
// session transcript metadata in a single lock + atomic write, skipping directory sweeps
// on the hot path and returning nil without touching disk when no fields are present.
// Invalid transcript metadata does not suppress persisting valid statusline fields: the
// statusline update is still written and the transcript validation error is returned.
func RecordStatuslineUpdate(repoRoot, sessionID, model string, contextPct int, hasContext bool, conversationID, transcriptPath string) error {
	sid := strings.TrimSpace(sessionID)
	trimmedModel := strings.TrimSpace(model)
	hasStatusline := trimmedModel != "" || (hasContext && contextPct >= 0)

	id := strings.TrimSpace(conversationID)
	tp := strings.TrimSpace(transcriptPath)
	hasTranscript := id != "" || tp != ""

	if !hasStatusline && !hasTranscript {
		return nil
	}

	cleanTP := ""
	var transcriptErr error
	if id != "" && !ValidConversationID(id) {
		transcriptErr = fmt.Errorf("invalid conversation ID %q", conversationID)
	} else if tp != "" {
		var err error
		cleanTP, err = validateExplicitTranscriptSyntax(tp)
		if err != nil {
			transcriptErr = err
		}
	}

	if !hasStatusline && transcriptErr != nil {
		return transcriptErr
	}

	validTranscript := hasTranscript && transcriptErr == nil
	canon := CanonicalRepoRoot(repoRoot)
	targetPath, resolvedSID := statePathForSession(canon, sid)
	fallbackSessionID := resolvedSID
	if fallbackSessionID != "" && !ValidConversationID(fallbackSessionID) {
		fallbackSessionID = ""
	}
	writeErr := updateStateAtPathOpts(canon, targetPath, fallbackSessionID, true, func(st *RepoLiveState, now time.Time) {
		if validTranscript {
			applySessionTranscriptMetadata(st, fallbackSessionID, id, cleanTP)
		}
		if hasStatusline {
			applyStatuslineFields(st, trimmedModel, contextPct, hasContext)
		}
		st.Session.UpdatedAt = now
	})
	if writeErr != nil {
		return writeErr
	}
	return transcriptErr
}

func validateRepoTaskRelPath(relPath string) (string, error) {
	if containsASCIIControl(relPath) {
		return "", fmt.Errorf("task path contains control characters")
	}
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" {
		return "", fmt.Errorf("empty task path")
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("task path must be repo-relative: %q", trimmed)
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(slashed, "/") {
		return "", fmt.Errorf("task path must be repo-relative: %q", trimmed)
	}
	if len(slashed) >= 2 && slashed[1] == ':' {
		return "", fmt.Errorf("task path must be repo-relative: %q", trimmed)
	}
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("task path must not contain '..': %q", trimmed)
		}
	}
	cleaned := path.Clean(slashed)
	if !strings.HasPrefix(cleaned, "odd/tasks/") {
		return "", fmt.Errorf("task path must be under odd/tasks/: %q", trimmed)
	}
	file := strings.TrimPrefix(cleaned, "odd/tasks/")
	if file == "" || file == "." || file == ".." || strings.Contains(file, "/") {
		return "", fmt.Errorf("task path must reference a single file under odd/tasks/: %q", trimmed)
	}
	if !strings.HasSuffix(file, ".md") || len(file) <= len(".md") {
		return "", fmt.Errorf("task path must end with .md: %q", trimmed)
	}
	return cleaned, nil
}

// RecordSessionTaskFile validates a repo-relative odd/tasks/<file>.md path and persists it on Session.TaskFile.
func RecordSessionTaskFile(repoRoot, sessionID, relPath string) error {
	cleaned, err := validateRepoTaskRelPath(relPath)
	if err != nil {
		return err
	}
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		st.Session.TaskFile = cleaned
		st.Session.UpdatedAt = now
	})
}

// StartJob records a new active job in repoRoot's live telemetry.
func StartJob(repoRoot string, job JobEntry) error {
	return startJobInState(repoRoot, "", job)
}

// StartJobForSession records a new running job in sessionID's live telemetry and returns its job ID.
func StartJobForSession(repoRoot, sessionID, label, command string) (string, error) {
	return StartJobWithCallIDForSession(repoRoot, sessionID, "", label, command)
}

// StartJobWithCallIDForSession records a new running job with an optional tool CallID and returns its job ID.
func StartJobWithCallIDForSession(repoRoot, sessionID, callID, label, command string) (string, error) {
	var createdID string
	trimmedCallID := strings.TrimSpace(callID)
	err := updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		createdID = nextID("job", now)
		st.Jobs = append(st.Jobs, JobEntry{
			ID:        createdID,
			CallID:    trimmedCallID,
			Label:     label,
			Command:   command,
			Status:    "running",
			StartedAt: now,
		})
	})
	if err != nil {
		return "", err
	}
	return createdID, nil
}

func startJobInState(repoRoot, sessionID string, job JobEntry) error {
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		if strings.TrimSpace(job.ID) == "" {
			job.ID = nextID("job", now)
		}
		if strings.TrimSpace(job.Status) == "" {
			job.Status = "running"
		}
		if job.StartedAt.IsZero() {
			job.StartedAt = now
		}
		st.Jobs = append(st.Jobs, job)
	})
}

// FinishJob transitions the latest matching active running job (or newest running job) to done/failed/bg.
func FinishJob(repoRoot, matchLabelOrCmd, status string, exitCode *int, taskID, logPath string) error {
	return FinishJobForSession(repoRoot, "", "", matchLabelOrCmd, status, exitCode, taskID, logPath)
}

// FinishJobForSession transitions a running job (matched by jobID or command/label) to done/failed/bg.
func FinishJobForSession(repoRoot, sessionID, jobID, command, status string, exitCode *int, taskID, logPath string) error {
	return finishJobInState(repoRoot, sessionID, jobID, "", command, status, exitCode, taskID, logPath)
}

// FinishJobByCallIDForSession transitions a running job matching callID first, falling back to
// command/label and LIFO running matching when callID is empty or not found.
func FinishJobByCallIDForSession(repoRoot, sessionID, callID, command, status string, exitCode *int, taskID, logPath string) error {
	return finishJobInState(repoRoot, sessionID, "", callID, command, status, exitCode, taskID, logPath)
}

func finishJobInState(repoRoot, sessionID, jobID, callID, command, status string, exitCode *int, taskID, logPath string) error {
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		idx := -1
		targetID := strings.TrimSpace(jobID)
		targetCallID := strings.TrimSpace(callID)
		matchedKnownCallID := false
		if targetID != "" {
			for i := len(st.Jobs) - 1; i >= 0; i-- {
				if st.Jobs[i].Status == "running" && st.Jobs[i].ID == targetID {
					idx = i
					break
				}
			}
		}
		if idx < 0 && targetID == "" && targetCallID != "" {
			for i := len(st.Jobs) - 1; i >= 0; i-- {
				if st.Jobs[i].CallID == targetCallID {
					matchedKnownCallID = true
					if st.Jobs[i].Status == "running" {
						idx = i
					}
					break
				}
			}
		}
		if idx < 0 && targetID == "" && !matchedKnownCallID {
			target := strings.TrimSpace(command)
			if target != "" {
				for i := len(st.Jobs) - 1; i >= 0; i-- {
					if st.Jobs[i].Status != "running" {
						continue
					}
					if st.Jobs[i].Command == target || st.Jobs[i].Label == target {
						idx = i
						break
					}
				}
			}
			if idx < 0 {
				for i := len(st.Jobs) - 1; i >= 0; i-- {
					if st.Jobs[i].Status == "running" {
						idx = i
						break
					}
				}
			}
		}
		if idx < 0 {
			return
		}
		if strings.TrimSpace(status) == "" {
			status = "done"
		}
		st.Jobs[idx].Status = status
		if taskID != "" {
			st.Jobs[idx].TaskID = taskID
		}
		if logPath != "" {
			st.Jobs[idx].LogPath = logPath
		}
		if status == "bg" {
			st.Jobs[idx].EndedAt = nil
			return
		}
		end := now
		st.Jobs[idx].EndedAt = &end
		if exitCode != nil {
			code := *exitCode
			st.Jobs[idx].ExitCode = &code
		}
	})
}

// CompleteSessionStop sets session state to idle and reconciles any leftover running jobs
// and native invoke_subagent entries to done, preserving runner-launched agents.
func CompleteSessionStop(repoRoot, conversationID string) error {
	return completeSessionStopInState(repoRoot, "", conversationID)
}

// CompleteSessionStopForSession sets session state to idle and reconciles running jobs
// and native invoke_subagent entries only within sessionID's state file.
func CompleteSessionStopForSession(repoRoot, sessionID string) error {
	return completeSessionStopInState(repoRoot, sessionID, sessionID)
}

func completeSessionStopInState(repoRoot, sessionID, conversationID string) error {
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		st.Session.State = "idle"
		if id := strings.TrimSpace(conversationID); id != "" {
			st.Session.ConversationID = id
		}
		st.Session.UpdatedAt = now

		end := now
		for i := range st.Jobs {
			if st.Jobs[i].Status == "running" {
				st.Jobs[i].Status = "done"
				st.Jobs[i].EndedAt = &end
			}
		}
		for i := range st.Agents {
			if st.Agents[i].Status == "running" && st.Agents[i].Effort == "native" {
				st.Agents[i].Status = "done"
				st.Agents[i].EndedAt = &end
			}
		}
	})
}

// FinishNativeAgent transitions the latest matching running native subagent
// (Effort == "native") to done or failed without altering runner model usage stats.
func FinishNativeAgent(repoRoot, role, status string) error {
	return FinishNativeAgentForSession(repoRoot, "", role, status)
}

// FinishNativeAgentForSession transitions a running native subagent (matched by agentID or role)
// within sessionID's state file to done or failed without altering runner model usage stats.
func FinishNativeAgentForSession(repoRoot, sessionID, agentID, status string) error {
	return finishNativeAgentInState(repoRoot, sessionID, agentID, "", "", status)
}

// FinishNativeAgentByCallIDForSession transitions a running native subagent matching callID first,
// falling back to LIFO role matching and LIFO running native matching when callID is empty or not found.
func FinishNativeAgentByCallIDForSession(repoRoot, sessionID, callID, role, status string) error {
	return finishNativeAgentInState(repoRoot, sessionID, "", callID, role, status)
}

func finishNativeAgentInState(repoRoot, sessionID, agentID, callID, role, status string) error {
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		idx := -1
		target := strings.TrimSpace(agentID)
		targetCallID := strings.TrimSpace(callID)
		targetRole := strings.TrimSpace(role)
		matchedKnownID := false
		if targetCallID != "" {
			for i := len(st.Agents) - 1; i >= 0; i-- {
				if st.Agents[i].Effort == "native" && st.Agents[i].CallID == targetCallID {
					matchedKnownID = true
					if st.Agents[i].Status == "running" {
						idx = i
					}
					break
				}
			}
		}
		if idx < 0 && !matchedKnownID && target != "" {
			for i := len(st.Agents) - 1; i >= 0; i-- {
				if st.Agents[i].Effort == "native" && st.Agents[i].ID == target {
					matchedKnownID = true
					if st.Agents[i].Status == "running" {
						idx = i
					}
					break
				}
			}
			if idx < 0 && !matchedKnownID {
				for i := len(st.Agents) - 1; i >= 0; i-- {
					if st.Agents[i].Status == "running" && st.Agents[i].Effort == "native" && st.Agents[i].Role == target {
						idx = i
						break
					}
				}
			}
		}
		if idx < 0 && !matchedKnownID && targetRole != "" {
			for i := len(st.Agents) - 1; i >= 0; i-- {
				if st.Agents[i].Status == "running" && st.Agents[i].Effort == "native" && st.Agents[i].Role == targetRole {
					idx = i
					break
				}
			}
		}
		if idx < 0 && !matchedKnownID {
			for i := len(st.Agents) - 1; i >= 0; i-- {
				if st.Agents[i].Status == "running" && st.Agents[i].Effort == "native" {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
			return
		}
		if strings.TrimSpace(status) == "" {
			status = "done"
		}
		end := now
		st.Agents[idx].Status = status
		st.Agents[idx].EndedAt = &end
	})
}

// StartAgent records a new running subagent entry.
func StartAgent(repoRoot string, ag AgentEntry) error {
	return startAgentInState(repoRoot, "", ag)
}

// StartAgentForSession records a new running subagent entry in sessionID's state and returns its agent ID.
func StartAgentForSession(repoRoot, sessionID, role, model, effort string) (string, error) {
	var createdID string
	err := updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		createdID = nextID(role, now)
		st.Agents = append(st.Agents, AgentEntry{
			ID:        createdID,
			Role:      role,
			Model:     model,
			Effort:    effort,
			Status:    "running",
			StartedAt: now,
		})
	})
	if err != nil {
		return "", err
	}
	return createdID, nil
}

// StartNativeAgentForSession records a new running native subagent entry in sessionID's state.
func StartNativeAgentForSession(repoRoot, sessionID, role, model string) (string, error) {
	return StartAgentForSession(repoRoot, sessionID, role, model, "native")
}

// StartNativeAgentWithCallIDForSession records a new running native subagent entry with an optional tool CallID.
func StartNativeAgentWithCallIDForSession(repoRoot, sessionID, callID, role, model string) (string, error) {
	var createdID string
	trimmedCallID := strings.TrimSpace(callID)
	err := updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		createdID = nextID(role, now)
		st.Agents = append(st.Agents, AgentEntry{
			ID:        createdID,
			CallID:    trimmedCallID,
			Role:      role,
			Model:     model,
			Effort:    "native",
			Status:    "running",
			StartedAt: now,
		})
	})
	if err != nil {
		return "", err
	}
	return createdID, nil
}

// SetAgentPIDForSession records the OS process ID for a headless agent entry so stale reconciliation
// can immediately detect dead processes.
func SetAgentPIDForSession(repoRoot, sessionID, agentID string, pid int) error {
	targetID := strings.TrimSpace(agentID)
	if targetID == "" {
		return fmt.Errorf("empty agent ID")
	}
	if pid <= 0 {
		return fmt.Errorf("invalid PID %d", pid)
	}
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, _ time.Time) {
		for i := len(st.Agents) - 1; i >= 0; i-- {
			if st.Agents[i].ID == targetID {
				st.Agents[i].PID = pid
				break
			}
		}
	})
}

func startAgentInState(repoRoot, sessionID string, ag AgentEntry) error {
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		if strings.TrimSpace(ag.ID) == "" {
			ag.ID = nextID(ag.Role, now)
		}
		if strings.TrimSpace(ag.Status) == "" {
			ag.Status = "running"
		}
		if ag.StartedAt.IsZero() {
			ag.StartedAt = now
		}
		st.Agents = append(st.Agents, ag)
	})
}

// FinishAgent marks an agent finished and accumulates its usage into Models.
func FinishAgent(repoRoot, id, status string, exitCode int, usage TokenUsage) error {
	return FinishAgentWithModel(repoRoot, id, "", status, exitCode, usage)
}

// FinishAgentWithModel marks an agent finished, optionally updates the effective model, and accumulates usage into Models.
func FinishAgentWithModel(repoRoot, id, model, status string, exitCode int, usage TokenUsage) error {
	return FinishAgentWithModelForSession(repoRoot, "", id, status, model, exitCode, &usage)
}

func hasNonZeroUsage(u TokenUsage) bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.ThinkingTokens > 0 || u.CacheReadTokens > 0 || u.TotalTokens > 0
}

// RecordModelUsageForSession accumulates non-zero token usage (and increments Runs) for a model attempt
// in sessionID's state (e.g., failed fallback retries before retrying with another model).
func RecordModelUsageForSession(repoRoot, sessionID, model string, usage TokenUsage) error {
	m := strings.TrimSpace(model)
	if m == "" || !hasNonZeroUsage(usage) {
		return nil
	}
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		entry := st.Models[m]
		entry.Model = m
		entry.Runs++
		addTokenUsage(&entry.Usage, usage)
		entry.LastUsedAt = now
		st.Models[m] = entry
	})
}

// FinishAgentWithModelForSession marks an agent finished in sessionID's state, optionally updates its model, and accumulates usage.
func FinishAgentWithModelForSession(repoRoot, sessionID, agentID, status, actualModel string, exitCode int, usage *TokenUsage) error {
	var u TokenUsage
	if usage != nil {
		u = *usage
	}
	return updateStateForSession(repoRoot, sessionID, func(st *RepoLiveState, now time.Time) {
		if strings.TrimSpace(status) == "" {
			if exitCode == 0 {
				status = "done"
			} else {
				status = "failed"
			}
		}
		effectiveModel := strings.TrimSpace(actualModel)
		end := now
		code := exitCode

		for i := len(st.Agents) - 1; i >= 0; i-- {
			if st.Agents[i].ID != agentID {
				continue
			}
			st.Agents[i].Status = status
			st.Agents[i].EndedAt = &end
			st.Agents[i].ExitCode = &code
			st.Agents[i].Usage = u
			if effectiveModel != "" {
				st.Agents[i].Model = effectiveModel
			} else {
				effectiveModel = strings.TrimSpace(st.Agents[i].Model)
			}
			break
		}

		isSuccess := status == "done" || status == "ok"
		if effectiveModel != "" && (isSuccess || hasNonZeroUsage(u)) {
			entry := st.Models[effectiveModel]
			entry.Model = effectiveModel
			entry.Runs++
			addTokenUsage(&entry.Usage, u)
			entry.LastUsedAt = now
			st.Models[effectiveModel] = entry
		}
	})
}

// ParseAgyUsageJSON extracts the `usage` object from `agy -p --output-format json` stdout.
func ParseAgyUsageJSON(raw []byte) (TokenUsage, bool) {
	type usageEnvelope struct {
		Usage *TokenUsage `json:"usage"`
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return TokenUsage{}, false
	}
	var env usageEnvelope
	if err := json.Unmarshal(trimmed, &env); err == nil && env.Usage != nil {
		return *env.Usage, true
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var lineEnv usageEnvelope
		if err := json.Unmarshal(line, &lineEnv); err == nil && lineEnv.Usage != nil {
			return *lineEnv.Usage, true
		}
	}
	return TokenUsage{}, false
}

// ParseQuotaCLIJSON parses `agy usage --json` output into a QuotaSnapshot.
func ParseQuotaCLIJSON(raw []byte, now time.Time) (*QuotaSnapshot, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty quota output")
	}
	var env struct {
		Command *struct {
			Data *struct {
				Groups []QuotaGroup `json:"groups"`
			} `json:"data"`
		} `json:"command"`
		Data *struct {
			Groups []QuotaGroup `json:"groups"`
		} `json:"data"`
		Groups []QuotaGroup `json:"groups"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("parse quota JSON: %w", err)
	}
	var groups []QuotaGroup
	switch {
	case env.Command != nil && env.Command.Data != nil:
		groups = env.Command.Data.Groups
	case env.Data != nil:
		groups = env.Data.Groups
	case env.Groups != nil:
		groups = env.Groups
	default:
		return nil, fmt.Errorf("quota JSON missing command.data.groups")
	}
	if groups == nil {
		groups = []QuotaGroup{}
	}
	return &QuotaSnapshot{
		FetchedAt: now.UTC(),
		Groups:    groups,
	}, nil
}

// LoadQuotaCache reads the cached quota snapshot from quota.json.
func LoadQuotaCache() (*QuotaSnapshot, error) {
	data, err := os.ReadFile(QuotaCachePath())
	if err != nil {
		return nil, err
	}
	var q QuotaSnapshot
	if err := json.Unmarshal(data, &q); err != nil {
		return nil, err
	}
	return &q, nil
}

// SaveQuotaCache writes a QuotaSnapshot atomically under an exclusive lock.
func SaveQuotaCache(q *QuotaSnapshot) error {
	if q == nil {
		return fmt.Errorf("quota snapshot is nil")
	}
	path := QuotaCachePath()
	err := withFileLock(path, func() error {
		return writeJSONAtomic(path, q)
	})
	if err == nil {
		sweepStaleTempFiles(LiveDir(), time.Now().UTC(), staleTempFileTTL)
	}
	return err
}

// RefreshQuota returns a fresh cached quota snapshot if within ttl, or runs `agy usage --json`
// with an 8s timeout, caches atomically, and returns any stale cache alongside the error on failure.
func RefreshQuota(ctx context.Context, agyBin string, ttl time.Duration) (*QuotaSnapshot, error) {
	cached, cacheErr := LoadQuotaCache()
	if cacheErr == nil && cached != nil && cached.Error == "" && ttl > 0 && time.Since(cached.FetchedAt) < ttl {
		return cached, nil
	}

	bin := strings.TrimSpace(agyBin)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("GENTLE_ODD_AGY_BIN"))
	}
	if bin == "" {
		bin = "agy"
	}

	runCtx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, "usage", "--json")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			err = fmt.Errorf("agy usage --json: %w (%s)", err, errMsg)
		} else {
			err = fmt.Errorf("agy usage --json: %w", err)
		}
		if cached != nil {
			return cached, err
		}
		return nil, err
	}

	snap, err := ParseQuotaCLIJSON(stdout.Bytes(), time.Now())
	if err != nil {
		if cached != nil {
			return cached, err
		}
		return nil, err
	}
	_ = SaveQuotaCache(snap)
	return snap, nil
}
