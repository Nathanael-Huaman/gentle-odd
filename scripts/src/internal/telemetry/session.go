package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func readScopeBindingUnlocked(path string) (*ScopeBinding, error) {
	data, _, err := readRegularFileBounded(path, maxLiveStateFileBytes)
	if err != nil {
		return nil, err
	}
	var b ScopeBinding
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

func isScopeFileStale(path string, now time.Time) (bool, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false
		}
		return false, true
	}
	if !info.Mode().IsRegular() {
		return false, true
	}
	b, readErr := readScopeBindingUnlocked(path)
	if readErr == nil && b != nil && !b.UpdatedAt.IsZero() {
		return now.Sub(b.UpdatedAt) > staleScopeTTL, true
	}
	return now.Sub(info.ModTime()) > staleScopeTTL, true
}

func pruneStaleScopes(now time.Time, skipPath string) {
	dir := ScopesDir()
	sweepStaleTempFiles(dir, now, staleTempFileTTL)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || strings.Contains(name, ".tmp.") {
			continue
		}
		full := filepath.Join(dir, name)
		if full == skipPath {
			continue
		}
		info, lstatErr := os.Lstat(full)
		if lstatErr != nil || !info.Mode().IsRegular() {
			continue
		}
		stale := false
		if now.Sub(info.ModTime()) > staleScopeTTL {
			stale = true
		} else if b, err := readScopeBindingUnlocked(full); err == nil && !b.UpdatedAt.IsZero() && now.Sub(b.UpdatedAt) > staleScopeTTL {
			stale = true
		}
		if stale {
			_ = withFileLock(full, func() error {
				stillStale, exists := isScopeFileStale(full, now)
				if !exists || !stillStale {
					return nil
				}
				if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err := os.Remove(full + ".lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				return nil
			})
		}
	}
}

// InitScope creates an unbound scope marker at <ScopesDir>/<safeKey>.json if missing.
// Existing valid scope bindings are never overwritten.
func InitScope(scopeID, repoRoot string) error {
	sid := strings.TrimSpace(scopeID)
	if sid == "" {
		return fmt.Errorf("empty scope ID")
	}
	if strings.TrimSpace(repoRoot) == "" {
		return fmt.Errorf("empty repo root")
	}
	canon := CanonicalRepoRoot(repoRoot)
	path := ScopePath(sid)
	err := withFileLock(path, func() error {
		if existing, readErr := readScopeBindingUnlocked(path); readErr == nil && existing != nil {
			if existing.ConversationID != "" || existing.RepoRoot == canon {
				return nil
			}
		}
		binding := ScopeBinding{
			ScopeID:   sid,
			RepoRoot:  canon,
			UpdatedAt: time.Now().UTC(),
		}
		return writeJSONAtomic(path, binding)
	})
	if err == nil {
		pruneStaleScopes(time.Now().UTC(), path)
	}
	return err
}

const scopeFreshTTL = 10 * time.Minute

// BindScope atomically binds scopeID to CanonicalRepoRoot(repoRoot) and conversationID.
func BindScope(scopeID, repoRoot, conversationID string) error {
	sid := strings.TrimSpace(scopeID)
	if sid == "" {
		return fmt.Errorf("empty scope ID")
	}
	if strings.TrimSpace(repoRoot) == "" {
		return fmt.Errorf("empty repo root")
	}
	if containsASCIIControl(conversationID) {
		return fmt.Errorf("conversation ID contains control characters")
	}
	convID := strings.TrimSpace(conversationID)
	if convID == "" {
		return fmt.Errorf("empty conversation ID")
	}
	canon := CanonicalRepoRoot(repoRoot)
	path := ScopePath(sid)
	now := time.Now().UTC()
	if existing, err := readScopeBindingUnlocked(path); err == nil && existing != nil {
		if existing.ScopeID == sid &&
			strings.TrimSpace(existing.RepoRoot) != "" &&
			CanonicalRepoRoot(existing.RepoRoot) == canon &&
			existing.ConversationID == convID &&
			!existing.UpdatedAt.IsZero() &&
			now.Sub(existing.UpdatedAt) >= 0 &&
			now.Sub(existing.UpdatedAt) < scopeFreshTTL {
			return nil
		}
	}
	err := withFileLock(path, func() error {
		binding := ScopeBinding{
			ScopeID:        sid,
			RepoRoot:       canon,
			ConversationID: convID,
			UpdatedAt:      time.Now().UTC(),
		}
		return writeJSONAtomic(path, binding)
	})
	if err == nil {
		pruneStaleScopes(time.Now().UTC(), path)
	}
	return err
}

// ResolveScope loads the scope binding for scopeID (returning os.ErrNotExist if absent).
func ResolveScope(scopeID string) (*ScopeBinding, error) {
	sid := strings.TrimSpace(scopeID)
	if sid == "" {
		return nil, fmt.Errorf("empty scope ID: %w", os.ErrNotExist)
	}
	return readScopeBindingUnlocked(ScopePath(sid))
}

// ResolveScopeConversation returns (binding.ConversationID, true) when scopeID exists and
// matches CanonicalRepoRoot(repoRoot) (if binding.RepoRoot is non-empty).
func ResolveScopeConversation(scopeID, repoRoot string) (convID string, found bool) {
	if strings.TrimSpace(scopeID) == "" || strings.TrimSpace(repoRoot) == "" {
		return "", false
	}
	binding, err := ResolveScope(scopeID)
	if err != nil || binding == nil {
		return "", false
	}
	if strings.TrimSpace(binding.RepoRoot) != "" {
		if CanonicalRepoRoot(binding.RepoRoot) != CanonicalRepoRoot(repoRoot) {
			return "", false
		}
	}
	return binding.ConversationID, true
}

// RemoveScope removes the scope file and its .lock file, ignoring os.ErrNotExist.
func RemoveScope(scopeID string) error {
	sid := strings.TrimSpace(scopeID)
	if sid == "" {
		return fmt.Errorf("empty scope ID")
	}
	path := ScopePath(sid)
	return withFileLock(path, func() error {
		var firstErr error
		for _, p := range []string{path, path + ".lock"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	})
}

func effectiveUpdatedAt(st *RepoLiveState, info fs.FileInfo) time.Time {
	var best time.Time
	if st != nil {
		if st.UpdatedAt.After(best) {
			best = st.UpdatedAt
		}
		if st.Session.UpdatedAt.After(best) {
			best = st.Session.UpdatedAt
		}
	}
	if best.IsZero() && info != nil {
		best = info.ModTime().UTC()
	}
	return best.UTC()
}

func sumModelTokens(models map[string]ModelUsageEntry) int64 {
	var total int64
	for _, m := range models {
		if m.Usage.TotalTokens > 0 {
			total += m.Usage.TotalTokens
		} else {
			total += m.Usage.InputTokens + m.Usage.OutputTokens
		}
	}
	return total
}

type loadedSessionFile struct {
	path      string
	state     *RepoLiveState
	updatedAt time.Time
}

func readRepoSessionFiles(canonRoot string) ([]loadedSessionFile, error) {
	dir := SessionsDir(canonRoot)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	loaded := make([]loadedSessionFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || strings.Contains(name, ".tmp.") {
			continue
		}
		full := filepath.Join(dir, name)
		data, info, err := readRegularFileBounded(full, maxLiveStateFileBytes)
		if err != nil {
			continue
		}
		var st RepoLiveState
		if err := json.Unmarshal(data, &st); err != nil {
			continue
		}
		norm := normalizeRepoLiveState(&st, canonRoot)
		if strings.TrimSpace(norm.Session.ConversationID) == "" {
			continue
		}
		loaded = append(loaded, loadedSessionFile{
			path:      full,
			state:     norm,
			updatedAt: effectiveUpdatedAt(norm, info),
		})
	}
	return loaded, nil
}

func hasActiveSessionWork(st *RepoLiveState) bool {
	if st == nil {
		return false
	}
	for _, j := range st.Jobs {
		if isActiveJobStatus(j.Status) {
			return true
		}
	}
	for _, a := range st.Agents {
		if a.Status == "running" {
			return true
		}
	}
	return false
}

func listAndPruneRepoSessionFiles(canon string) ([]loadedSessionFile, error) {
	loaded, err := readRepoSessionFiles(canon)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	sweepStaleTempFiles(SessionsDir(canon), now, staleTempFileTTL)
	if len(loaded) == 0 {
		return nil, nil
	}
	sort.Slice(loaded, func(i, j int) bool {
		if !loaded[i].updatedAt.Equal(loaded[j].updatedAt) {
			return loaded[i].updatedAt.After(loaded[j].updatedAt)
		}
		return loaded[i].state.Session.ConversationID < loaded[j].state.Session.ConversationID
	})

	kept := make([]loadedSessionFile, 0, len(loaded))
	for idx, item := range loaded {
		if idx >= maxRetainedSessions && !item.updatedAt.IsZero() && now.Sub(item.updatedAt) > staleSessionTTL {
			removedOrMissing := false
			_ = withFileLock(item.path, func() error {
				info, statErr := os.Lstat(item.path)
				if statErr != nil {
					if errors.Is(statErr, os.ErrNotExist) {
						removedOrMissing = true
						return nil
					}
					return statErr
				}
				if !info.Mode().IsRegular() {
					removedOrMissing = true
					return nil
				}
				freshState, readErr := readRepoStateUnlocked(item.path, canon)
				freshUpdatedAt := item.updatedAt
				if readErr == nil {
					freshUpdatedAt = effectiveUpdatedAt(freshState, info)
				} else {
					freshUpdatedAt = info.ModTime().UTC()
				}
				if freshUpdatedAt.IsZero() || now.Sub(freshUpdatedAt) <= staleSessionTTL {
					if readErr == nil {
						item.state = freshState
						item.updatedAt = freshUpdatedAt
					}
					return nil
				}
				if readErr == nil {
					freshState.Prune(now)
					if hasActiveSessionWork(freshState) {
						item.state = freshState
						item.updatedAt = freshUpdatedAt
						return nil
					}
				}
				if err := os.Remove(item.path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err := os.Remove(item.path + ".lock"); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				removedOrMissing = true
				return nil
			})
			if removedOrMissing {
				continue
			}
		}
		kept = append(kept, item)
	}
	return kept, nil
}

// ListRepoSessions lists valid session files in SessionsDir(repoRoot) sorted by UpdatedAt desc
// (tie-break ConversationID asc), pruning stale files (>7 days old beyond the newest 50 sessions).
func ListRepoSessions(repoRoot string) ([]SessionSummary, error) {
	canon := CanonicalRepoRoot(repoRoot)
	loaded, err := listAndPruneRepoSessionFiles(canon)
	if err != nil {
		return nil, err
	}
	if len(loaded) == 0 {
		return []SessionSummary{}, nil
	}

	childConvIDs := make(map[string]bool)
	for _, item := range loaded {
		ownerID := strings.TrimSpace(item.state.Session.ConversationID)
		for _, ag := range item.state.Agents {
			cid := strings.TrimSpace(ag.ConversationID)
			if cid != "" && cid != ownerID {
				childConvIDs[cid] = true
			}
		}
	}

	now := time.Now().UTC()
	summaries := make([]SessionSummary, 0, len(loaded))
	for _, item := range loaded {
		cid := strings.TrimSpace(item.state.Session.ConversationID)
		if childConvIDs[cid] {
			continue
		}
		tp := strings.TrimSpace(item.state.Session.TranscriptPath)
		if tp == "" && ValidConversationID(cid) {
			if resolved, tpErr := transcriptPathFor(cid, ""); tpErr == nil {
				tp = resolved
			}
		}
		if tp != "" && isNativeSubagentTranscriptFile(tp) {
			continue
		}
		item.state.Prune(now)
		activeJobs := 0
		for _, j := range item.state.Jobs {
			if isActiveJobStatus(j.Status) {
				activeJobs++
			}
		}
		activeAgents := 0
		for _, a := range item.state.Agents {
			if a.Status == "running" {
				activeAgents++
			}
		}
		summaries = append(summaries, SessionSummary{
			ConversationID: cid,
			State:          item.state.Session.State,
			ActiveModel:    item.state.Session.ActiveModel,
			ContextPct:     item.state.Session.ContextPct,
			TaskFile:       item.state.Session.TaskFile,
			UpdatedAt:      item.updatedAt,
			TotalTokens:    sumModelTokens(item.state.Models),
			ActiveJobs:     activeJobs,
			ActiveAgents:   activeAgents,
		})
	}
	return summaries, nil
}

func legacyStateHasData(st *RepoLiveState) bool {
	if st == nil {
		return false
	}
	if strings.TrimSpace(st.Session.ConversationID) != "" ||
		strings.TrimSpace(st.Session.TranscriptPath) != "" ||
		strings.TrimSpace(st.Session.ActiveModel) != "" ||
		strings.TrimSpace(st.Session.TaskFile) != "" ||
		st.Session.ContextPct >= 0 ||
		(st.Session.State != "" && st.Session.State != "idle") {
		return true
	}
	return len(st.Jobs) > 0 || len(st.Agents) > 0 || len(st.Models) > 0 || len(st.TranscriptCursors) > 0
}

func isActiveJobStatus(status string) bool {
	return status == "running" || status == "bg"
}

func mergeJobs(dst []JobEntry, src []JobEntry) []JobEntry {
	byID := make(map[string]int, len(dst))
	for i, j := range dst {
		if j.ID != "" {
			byID[j.ID] = i
		}
	}
	for _, j := range src {
		if j.ID == "" {
			dst = append(dst, j)
			continue
		}
		idx, exists := byID[j.ID]
		if !exists {
			byID[j.ID] = len(dst)
			dst = append(dst, j)
			continue
		}
		existing := dst[idx]
		// Prefer finished job over active job, or newer StartedAt.
		if (isActiveJobStatus(existing.Status) && !isActiveJobStatus(j.Status)) ||
			(isActiveJobStatus(existing.Status) == isActiveJobStatus(j.Status) && j.StartedAt.After(existing.StartedAt)) {
			dst[idx] = j
		}
	}
	return dst
}

func mergeAgents(dst []AgentEntry, src []AgentEntry) []AgentEntry {
	byID := make(map[string]int, len(dst))
	for i, a := range dst {
		if a.ID != "" {
			byID[a.ID] = i
		}
	}
	for _, a := range src {
		if a.ID == "" {
			dst = append(dst, a)
			continue
		}
		idx, exists := byID[a.ID]
		if !exists {
			byID[a.ID] = len(dst)
			dst = append(dst, a)
			continue
		}
		existing := dst[idx]
		if (existing.Status == "running" && a.Status != "running") ||
			((existing.Status == "running") == (a.Status == "running") && a.Usage.TotalTokens > existing.Usage.TotalTokens) {
			dst[idx] = a
		}
	}
	return dst
}

// LoadProjectAggregateState aggregates all session files in SessionsDir(repoRoot) plus legacy
// RepoStatePath(repoRoot) only when legacy has data and its ConversationID is not already
// present among session files (zero double-counting).
func LoadProjectAggregateState(repoRoot string) (*RepoLiveState, error) {
	canon := CanonicalRepoRoot(repoRoot)
	agg := newRepoLiveState(canon)

	loaded, err := readRepoSessionFiles(canon)
	if err != nil {
		return nil, err
	}

	seenConvIDs := make(map[string]bool, len(loaded))
	for _, item := range loaded {
		if cid := strings.TrimSpace(item.state.Session.ConversationID); cid != "" {
			seenConvIDs[cid] = true
		}
	}

	legacyPath := RepoStatePath(canon)
	if data, info, readErr := readRegularFileBounded(legacyPath, maxLiveStateFileBytes); readErr == nil {
		var legacySt RepoLiveState
		if json.Unmarshal(data, &legacySt) == nil {
			normLegacy := normalizeRepoLiveState(&legacySt, canon)
			legacyCID := strings.TrimSpace(normLegacy.Session.ConversationID)
			if legacyStateHasData(normLegacy) && (legacyCID == "" || !seenConvIDs[legacyCID]) {
				loaded = append(loaded, loadedSessionFile{
					path:      legacyPath,
					state:     normLegacy,
					updatedAt: effectiveUpdatedAt(normLegacy, info),
				})
			}
		}
	}

	if len(loaded) == 0 {
		return agg, nil
	}

	var newest loadedSessionFile
	hasNewest := false
	for _, item := range loaded {
		src := item.state
		for k, m := range src.Models {
			key := strings.TrimSpace(k)
			if key == "" {
				key = strings.TrimSpace(m.Model)
			}
			if key == "" {
				continue
			}
			cur := agg.Models[key]
			if cur.Model == "" {
				cur.Model = m.Model
			}
			if cur.Model == "" {
				cur.Model = key
			}
			cur.Runs += m.Runs
			addTokenUsage(&cur.Usage, m.Usage)
			if m.LastUsedAt.After(cur.LastUsedAt) {
				cur.LastUsedAt = m.LastUsedAt
			}
			agg.Models[key] = cur
		}
		agg.Jobs = mergeJobs(agg.Jobs, src.Jobs)
		agg.Agents = mergeAgents(agg.Agents, src.Agents)

		if !hasNewest || item.updatedAt.After(newest.updatedAt) ||
			(item.updatedAt.Equal(newest.updatedAt) && src.Session.ConversationID < newest.state.Session.ConversationID) {
			newest = item
			hasNewest = true
		}
	}

	if hasNewest {
		agg.Session = newest.state.Session
		agg.UpdatedAt = newest.updatedAt
	}

	sort.Slice(agg.Jobs, func(i, j int) bool {
		if !agg.Jobs[i].StartedAt.Equal(agg.Jobs[j].StartedAt) {
			return agg.Jobs[i].StartedAt.Before(agg.Jobs[j].StartedAt)
		}
		return agg.Jobs[i].ID < agg.Jobs[j].ID
	})
	sort.Slice(agg.Agents, func(i, j int) bool {
		if !agg.Agents[i].StartedAt.Equal(agg.Agents[j].StartedAt) {
			return agg.Agents[i].StartedAt.Before(agg.Agents[j].StartedAt)
		}
		return agg.Agents[i].ID < agg.Agents[j].ID
	})

	agg.Prune(time.Now().UTC())
	return agg, nil
}

// SyncAllRepoSessionTranscripts syncs up to the 16 most recently updated session files
// (updated within 24h) plus legacy repo state if present.
func SyncAllRepoSessionTranscripts(repoRoot string) error {
	canon := CanonicalRepoRoot(repoRoot)
	loaded, err := listAndPruneRepoSessionFiles(canon)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var firstErr error
	synced := 0
	for _, item := range loaded {
		if synced >= maxSyncSessions {
			break
		}
		if item.updatedAt.IsZero() || now.Sub(item.updatedAt) > syncSessionTTL {
			continue
		}
		synced++
		if err := syncSessionTranscriptsAtPath(canon, item.path); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	legacyPath := RepoStatePath(canon)
	if info, err := os.Lstat(legacyPath); err == nil && info.Mode().IsRegular() {
		if err := syncSessionTranscriptsAtPath(canon, legacyPath); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
