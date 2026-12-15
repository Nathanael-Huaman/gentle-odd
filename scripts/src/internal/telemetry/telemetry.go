package telemetry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	LiveStateVersion = "gentle-odd.live/v1"

	finishedRetentionTTL = 24 * time.Hour
	maxFinishedEntries   = 3
	staleRunningJobTTL   = 15 * time.Minute
	staleBgJobTTL        = 30 * time.Minute
	staleRunningAgentTTL = 30 * time.Minute
	maxTranscriptCursors = 64

	lockTimeout  = 2 * time.Second
	quotaTimeout = 8 * time.Second
)

var (
	pathMuMapMu sync.Mutex
	pathMuMap   = map[string]*sync.Mutex{}
	idSeq       uint64
)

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

// RepoStatePath returns <stateDir>/live/repo-<sha256[:16](canonicalRepoRoot)>.json.
func RepoStatePath(repoRoot string) string {
	canon := CanonicalRepoRoot(repoRoot)
	sum := sha256.Sum256([]byte(canon))
	short := hex.EncodeToString(sum[:8])
	return filepath.Join(LiveDir(), "repo-"+short+".json")
}

// QuotaCachePath returns <stateDir>/live/quota.json.
func QuotaCachePath() string {
	return filepath.Join(LiveDir(), "quota.json")
}

// SessionInfo tracks the active conversation state for a repository.
type SessionInfo struct {
	ConversationID string    `json:"conversation_id,omitempty"`
	TranscriptPath string    `json:"transcript_path,omitempty"`
	State          string    `json:"state"`
	ActiveModel    string    `json:"active_model,omitempty"`
	ContextPct     int       `json:"context_pct"`
	LastTool       string    `json:"last_tool,omitempty"`
	DiscoveryCalls int       `json:"discovery_calls"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// JobEntry tracks one foreground or background shell command.
type JobEntry struct {
	ID        string     `json:"id"`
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
	Status         string     `json:"status"`
	StartedAt      time.Time  `json:"started_at"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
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

// Prune removes stale active entries and finished entries past retention or max-3 cap.
func (s *RepoLiveState) Prune(now time.Time) {
	if s == nil {
		return
	}
	s.Jobs = pruneJobs(s.Jobs, now)
	s.Agents = pruneAgents(s.Agents, now)
	s.TranscriptCursors = pruneTranscriptCursors(s.TranscriptCursors, s.Session.ConversationID, s.Agents, now)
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

// pruneTimedEntries retains active entries within their TTL and up to maxFinishedEntries
// recently finished entries within finishedRetentionTTL.
func pruneTimedEntries[T any](
	entries []T,
	now time.Time,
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
	for i := 0; i < len(finished) && i < maxFinishedEntries; i++ {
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
	return pruneTimedEntries(jobs, now, func(j JobEntry) (time.Time, *time.Time, time.Duration, bool) {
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
	return pruneTimedEntries(agents, now, func(a AgentEntry) (time.Time, *time.Time, time.Duration, bool) {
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
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_ = os.Chmod(lockPath, 0o600)

	deadline := time.Now().Add(lockTimeout)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("acquire lock %s: timeout", lockPath)
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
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

func readRepoStateUnlocked(path, canonRoot string) (*RepoLiveState, error) {
	data, err := os.ReadFile(path)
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

// LoadRepoState reads the live telemetry state for repoRoot, returning an initialized empty state if absent.
func LoadRepoState(repoRoot string) (*RepoLiveState, error) {
	canon := CanonicalRepoRoot(repoRoot)
	return readRepoStateUnlocked(RepoStatePath(canon), canon)
}

func updateRepoState(repoRoot string, fn func(st *RepoLiveState, now time.Time)) error {
	canon := CanonicalRepoRoot(repoRoot)
	path := RepoStatePath(canon)
	return withFileLock(path, func() error {
		st, err := readRepoStateUnlocked(path, canon)
		if err != nil {
			// Recover cleanly from corrupt JSON by starting fresh rather than failing future writes.
			st = newRepoLiveState(canon)
		}
		now := time.Now().UTC()
		fn(st, now)
		st.Prune(now)
		st.UpdatedAt = now
		return writeJSONAtomic(path, st)
	})
}

// UpdateSession atomically updates Session fields for repoRoot.
func UpdateSession(repoRoot string, fn func(*SessionInfo)) error {
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
		prevID := st.Session.ConversationID
		prevPath := st.Session.TranscriptPath
		if fn != nil {
			fn(&st.Session)
		}
		if prevID != "" && st.Session.ConversationID != "" && st.Session.ConversationID != prevID && st.Session.TranscriptPath == prevPath {
			st.Session.TranscriptPath = ""
		}
		st.Session.UpdatedAt = now
	})
}

// RecordStatusline updates ActiveModel and ContextPct without clobbering State, Jobs, or Agents.
func RecordStatusline(repoRoot, activeModel string, contextPct int) error {
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
		if m := strings.TrimSpace(activeModel); m != "" {
			st.Session.ActiveModel = m
		}
		if contextPct >= 0 {
			if contextPct > 100 {
				contextPct = 100
			}
			st.Session.ContextPct = contextPct
		}
		st.Session.UpdatedAt = now
	})
}

// StartJob records a new active job in repoRoot's live telemetry.
func StartJob(repoRoot string, job JobEntry) error {
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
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
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
		idx := -1
		target := strings.TrimSpace(matchLabelOrCmd)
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
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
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
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
		idx := -1
		target := strings.TrimSpace(role)
		if target != "" {
			for i := len(st.Agents) - 1; i >= 0; i-- {
				if st.Agents[i].Status == "running" && st.Agents[i].Effort == "native" && st.Agents[i].Role == target {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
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
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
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
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
		if strings.TrimSpace(status) == "" {
			if exitCode == 0 {
				status = "done"
			} else {
				status = "failed"
			}
		}
		effectiveModel := strings.TrimSpace(model)
		end := now
		code := exitCode

		for i := len(st.Agents) - 1; i >= 0; i-- {
			if st.Agents[i].ID != id {
				continue
			}
			st.Agents[i].Status = status
			st.Agents[i].EndedAt = &end
			st.Agents[i].ExitCode = &code
			st.Agents[i].Usage = usage
			if effectiveModel != "" {
				st.Agents[i].Model = effectiveModel
			} else {
				effectiveModel = strings.TrimSpace(st.Agents[i].Model)
			}
			break
		}

		if effectiveModel != "" {
			entry := st.Models[effectiveModel]
			entry.Model = effectiveModel
			entry.Runs++
			addTokenUsage(&entry.Usage, usage)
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
	return withFileLock(path, func() error {
		return writeJSONAtomic(path, q)
	})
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
