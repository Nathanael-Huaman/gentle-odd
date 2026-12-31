package telemetry

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	maxTranscriptLineBytes  = 4 * 1024 * 1024
	transcriptBufSize       = 64 * 1024
	maxPendingSubagentCalls = 32
	shortAgentIDLen         = 8

	uuidPattern = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`
)

var (
	validConversationIDRe = regexp.MustCompile(`\A[A-Za-z0-9][A-Za-z0-9_-]{7,63}\z`)

	brainUUIDSegmentRe = regexp.MustCompile(`(?:^|/)brain/(` + uuidPattern + `)(?:/|$)`)
	brainLogsUUIDRe    = regexp.MustCompile(`(?:^|/)(` + uuidPattern + `)/\.system_generated/logs/transcript(?:_full)?\.jsonl$`)

	subagentIDPatterns = []*regexp.Regexp{
		regexp.MustCompile(`"conversation_?[Ii][Dd]"\s*:\s*"(` + uuidPattern + `)"`),
		regexp.MustCompile(`\bconversation_?[Ii][Dd]\s*:\s*(` + uuidPattern + `)\b`),
		regexp.MustCompile(`brain[/\\](` + uuidPattern + `)[/\\]\.system_generated[/\\]logs[/\\]transcript(?:_full)?\.jsonl`),
		regexp.MustCompile(`conversation://(` + uuidPattern + `)`),
	}
)

// BrainDir returns GENTLE_ODD_BRAIN_DIR if non-empty, else ~/.gemini/antigravity-cli/brain.
func BrainDir() string {
	if v := strings.TrimSpace(os.Getenv("GENTLE_ODD_BRAIN_DIR")); v != "" {
		return filepath.Clean(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "gentle-odd-brain")
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "brain")
}

// ValidConversationID strictly validates conversation IDs against traversal and control characters.
func ValidConversationID(id string) bool {
	return validConversationIDRe.MatchString(id)
}

// ExtractSubagentConversationID extracts the first subagent UUID from invoke_subagent outputs.
func ExtractSubagentConversationID(text string) string {
	ids := extractAllSubagentConversationIDs(text)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func extractAllSubagentConversationIDs(text string) []string {
	if text == "" {
		return nil
	}
	type matchPos struct {
		pos int
		id  string
	}
	var found []matchPos
	for _, re := range subagentIDPatterns {
		locs := re.FindAllStringSubmatchIndex(text, -1)
		for _, loc := range locs {
			if len(loc) >= 4 && loc[2] >= 0 && loc[3] > loc[2] {
				id := text[loc[2]:loc[3]]
				if ValidConversationID(id) {
					found = append(found, matchPos{pos: loc[2], id: id})
				}
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	// Preserve earliest appearance order across patterns while deduplicating.
	for i := 1; i < len(found); i++ {
		for j := i; j > 0 && found[j].pos < found[j-1].pos; j-- {
			found[j], found[j-1] = found[j-1], found[j]
		}
	}
	seen := make(map[string]bool, len(found))
	out := make([]string, 0, len(found))
	for _, m := range found {
		if !seen[m.id] {
			seen[m.id] = true
			out = append(out, m.id)
		}
	}
	return out
}

func evalSymlinksWithMissing(target string) (string, error) {
	clean := filepath.Clean(target)
	if !filepath.IsAbs(clean) {
		abs, err := filepath.Abs(clean)
		if err != nil {
			return "", err
		}
		clean = abs
	}
	var suffix []string
	cur := clean
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, resolved)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func isWithinDir(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isAllowedTranscriptPath(resolvedTarget string, allowTemp bool) bool {
	if resolvedBrain, err := evalSymlinksWithMissing(BrainDir()); err == nil && isWithinDir(resolvedBrain, resolvedTarget) {
		return true
	}
	if allowTemp {
		if resolvedTemp, err := evalSymlinksWithMissing(os.TempDir()); err == nil && isWithinDir(resolvedTemp, resolvedTarget) {
			return true
		}
	}
	return false
}

func validateExplicitTranscriptSyntax(rawPath string) (string, error) {
	if strings.ContainsAny(rawPath, "\x00\r\n") {
		return "", fmt.Errorf("transcript path contains control characters")
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("empty transcript path")
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("transcript path must be absolute: %q", clean)
	}
	if !strings.EqualFold(filepath.Ext(clean), ".jsonl") {
		return "", fmt.Errorf("transcript path must have .jsonl suffix: %q", clean)
	}
	resolvedTarget, err := evalSymlinksWithMissing(clean)
	if err != nil {
		return "", err
	}
	if !isAllowedTranscriptPath(resolvedTarget, true) {
		return "", fmt.Errorf("transcript path %q is outside allowed directories", clean)
	}
	return clean, nil
}

func isTranscriptVariantBase(base string) bool {
	return base == "transcript.jsonl" || base == "transcript_full.jsonl"
}

func isSameTranscriptVariant(pathA, pathB string) bool {
	if pathA == "" || pathB == "" {
		return false
	}
	baseA := filepath.Base(pathA)
	baseB := filepath.Base(pathB)
	if !isTranscriptVariantBase(baseA) || !isTranscriptVariantBase(baseB) {
		return false
	}
	dirA := filepath.Clean(filepath.Dir(pathA))
	dirB := filepath.Clean(filepath.Dir(pathB))
	if dirA == dirB {
		return true
	}
	resA, errA := evalSymlinksWithMissing(dirA)
	resB, errB := evalSymlinksWithMissing(dirB)
	return errA == nil && errB == nil && resA == resB
}

func validateExplicitRegularTranscript(clean string) (string, error) {
	linfo, err := os.Lstat(clean)
	if err != nil {
		return "", err
	}
	if !linfo.Mode().IsRegular() {
		return "", fmt.Errorf("transcript path %q is not a regular file", clean)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err
	}
	if !isAllowedTranscriptPath(resolved, true) {
		return "", fmt.Errorf("transcript path %q escapes allowed directories", clean)
	}
	return resolved, nil
}

func transcriptPathFor(conversationID, explicitPath string) (string, error) {
	if trimmed := strings.TrimSpace(explicitPath); trimmed != "" {
		clean, err := validateExplicitTranscriptSyntax(trimmed)
		if err != nil {
			return "", err
		}
		return validateExplicitRegularTranscript(clean)
	}

	if !ValidConversationID(conversationID) {
		return "", fmt.Errorf("invalid conversation ID %q", conversationID)
	}
	candidate := filepath.Join(BrainDir(), conversationID, ".system_generated", "logs", "transcript.jsonl")
	linfo, err := os.Lstat(candidate)
	if err != nil {
		return "", err
	}
	if !linfo.Mode().IsRegular() {
		return "", fmt.Errorf("transcript %q is not a regular file", candidate)
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	if !isAllowedTranscriptPath(resolved, false) {
		return "", fmt.Errorf("transcript %q escapes brain directory", candidate)
	}
	return resolved, nil
}

// RecordSessionTranscript atomically updates Session.ConversationID and Session.TranscriptPath when valid.
func RecordSessionTranscript(repoRoot, conversationID, transcriptPath string) error {
	return RecordSessionTranscriptForSession(repoRoot, "", conversationID, transcriptPath)
}

// RecordSessionTranscriptForSession atomically updates Session.ConversationID and Session.TranscriptPath
// inside sessionID's state file (or legacy repo state when sessionID is empty).
func RecordSessionTranscriptForSession(repoRoot, sessionID, conversationID, transcriptPath string) error {
	sid := strings.TrimSpace(sessionID)
	id := strings.TrimSpace(conversationID)
	tp := strings.TrimSpace(transcriptPath)
	if id == "" && tp == "" {
		return nil
	}
	if id != "" && !ValidConversationID(id) {
		return fmt.Errorf("invalid conversation ID %q", conversationID)
	}
	cleanTP := ""
	if tp != "" {
		var err error
		cleanTP, err = validateExplicitTranscriptSyntax(tp)
		if err != nil {
			return err
		}
	}
	return updateStateForSession(repoRoot, sid, func(st *RepoLiveState, now time.Time) {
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
		st.Session.UpdatedAt = now
	})
}

// AttachNativeAgentConversation validates conversationID, attaches it to the newest matching
// native AgentEntry, and registers a subagent TranscriptCursor if absent.
func AttachNativeAgentConversation(repoRoot, role, conversationID string) error {
	return AttachNativeAgentConversationForSession(repoRoot, "", role, conversationID)
}

// AttachNativeAgentConversationForSession validates conversationID, attaches it to the newest
// matching native AgentEntry inside sessionID's state file (or legacy repo state when sessionID
// is empty), and registers a subagent TranscriptCursor if absent.
func AttachNativeAgentConversationForSession(repoRoot, sessionID, role, conversationID string) error {
	id := strings.TrimSpace(conversationID)
	if !ValidConversationID(id) {
		return fmt.Errorf("invalid conversation ID %q", conversationID)
	}
	sid := strings.TrimSpace(sessionID)
	targetRole := strings.TrimSpace(role)

	return updateStateForSession(repoRoot, sid, func(st *RepoLiveState, now time.Time) {
		alreadyAttached := hasAgentConversationID(st.Agents, id)
		if !alreadyAttached {
			idx := findNewestUnattachedNativeAgent(st.Agents, targetRole)
			if idx >= 0 {
				st.Agents[idx].ConversationID = id
				if cur, ok := st.TranscriptCursors[id]; ok && cur.LastModel != "" {
					if strings.TrimSpace(st.Agents[idx].Model) == "" || strings.EqualFold(strings.TrimSpace(st.Agents[idx].Model), "inherit") {
						st.Agents[idx].Model = cur.LastModel
					}
				}
			}
		}
		if _, exists := st.TranscriptCursors[id]; !exists {
			st.TranscriptCursors[id] = TranscriptCursor{
				LastStepIndex:  -1,
				LastSyncedStep: -1,
				IsSubagent:     true,
				UpdatedAt:      now,
			}
		}
	})
}

// findNewestUnattachedNativeAgent returns the most recent unattached native AgentEntry
// matching targetRole, falling back to the most recent unattached native entry regardless of role.
// Used when a subagent spawn hook explicitly identifies the newly created conversation.
func findNewestUnattachedNativeAgent(agents []AgentEntry, targetRole string) int {
	if targetRole != "" {
		for i := len(agents) - 1; i >= 0; i-- {
			if agents[i].Effort == "native" && agents[i].Role == targetRole && agents[i].ConversationID == "" {
				return i
			}
		}
	}
	for i := len(agents) - 1; i >= 0; i-- {
		if agents[i].Effort == "native" && agents[i].ConversationID == "" {
			return i
		}
	}
	return -1
}

type discoveredSubagent struct {
	convID    string
	role      string
	model     string
	startedAt time.Time
}

type syncCandidate struct {
	convID       string
	explicitPath string
	isSubagent   bool
	meta         discoveredSubagent
}

type transcriptToolCall struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Args          map[string]any  `json:"args"`
	Arguments     json.RawMessage `json:"arguments"`
	ArgumentsJSON string          `json:"arguments_json"`
}

type transcriptLine struct {
	Type            string               `json:"type"`
	StepIndex       int                  `json:"step_index"`
	Status          string               `json:"status"`
	Model           string               `json:"model"`
	InputTokens     int64                `json:"input_tokens"`
	OutputTokens    int64                `json:"output_tokens"`
	ThinkingTokens  int64                `json:"thinking_tokens"`
	CacheReadTokens int64                `json:"cache_read_tokens"`
	TotalTokens     int64                `json:"total_tokens"`
	CreatedAt       string               `json:"created_at"`
	Content         string               `json:"content"`
	ToolCallID      string               `json:"tool_call_id"`
	ToolCalls       []transcriptToolCall `json:"tool_calls"`
}

type transcriptStepDelta struct {
	stepIndex int
	model     string
	usage     TokenUsage
}

type candidateSyncResult struct {
	convID                  string
	path                    string
	headDigest              string
	isSubagent              bool
	meta                    discoveredSubagent
	expectedPrevPath        string
	expectedPrevOffset      int64
	newOffset               int64
	modTimeUnixNano         int64
	rewindOffset            bool
	resetLastStep           bool
	maxSeenStep             int
	steps                   []transcriptStepDelta
	pendingCalls            []PendingSubagentCall
	firstEventAt            time.Time
	lastEventAt             time.Time
	hasTerminalPlannerReply bool
}

func cursorHighStepIndex(cur TranscriptCursor) int {
	high := cur.LastStepIndex
	if cur.LastSyncedStep > high && (cur.LastSyncedStep > 0 || cur.ByteOffset > 0 || cur.LastStepIndex >= 0 || cur.Path != "") {
		high = cur.LastSyncedStep
	}
	return high
}

// SyncSessionTranscripts incrementally syncs PLANNER_RESPONSE token usage from the active
// parent session transcript and any tracked/discovered native subagent transcripts.
func SyncSessionTranscripts(repoRoot string) error {
	return SyncSessionTranscriptsForSession(repoRoot, "")
}

// SyncSessionTranscriptsForSession incrementally syncs PLANNER_RESPONSE token usage purely
// within sessionID's state file (or legacy repo state when sessionID is empty).
func SyncSessionTranscriptsForSession(repoRoot, sessionID string) error {
	canon := CanonicalRepoRoot(repoRoot)
	targetPath, sid := statePathForSession(canon, sessionID)
	return syncSessionTranscriptsAtPathWithFallback(canon, targetPath, sid)
}

func syncSessionTranscriptsAtPath(repoRoot, statePath string) error {
	canon := CanonicalRepoRoot(repoRoot)
	return syncSessionTranscriptsAtPathWithFallback(canon, statePath, "")
}

func syncSessionTranscriptsAtPathWithFallback(canonRoot, statePath, fallbackSessionID string) error {
	st, err := readRepoStateUnlocked(statePath, canonRoot)
	if err != nil {
		return err
	}
	sid := strings.TrimSpace(fallbackSessionID)
	if sid != "" && strings.TrimSpace(st.Session.ConversationID) == "" {
		st.Session.ConversationID = sid
	}

	queue, parentID := collectSyncCandidates(st)
	if len(queue) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(queue))
	for _, c := range queue {
		seen[c.convID] = true
	}

	var results []candidateSyncResult
	var discoveredSubagents []discoveredSubagent

	for i := 0; i < len(queue); i++ {
		cand := queue[i]
		resolvedPath, err := transcriptPathFor(cand.convID, cand.explicitPath)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolvedPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}

		cur, hasCursor := st.TranscriptCursors[cand.convID]
		startOffset := int64(0)
		expectedPrevPath := ""
		expectedPrevOffset := int64(0)
		lastStep := -1
		prevHighStep := -1
		rewindOffset := false
		resetLastStep := false

		if hasCursor {
			expectedPrevPath = cur.Path
			expectedPrevOffset = cur.ByteOffset
			lastStep = cur.LastStepIndex
			prevHighStep = cursorHighStepIndex(cur)
			if cur.Path != "" && cur.Path != resolvedPath {
				rewindOffset = true
				if !isSameTranscriptVariant(cur.Path, resolvedPath) {
					resetLastStep = true
					lastStep = -1
					prevHighStep = -1
				}
			} else if info.Size() == cur.ByteOffset {
				if cur.ModTimeUnixNano == 0 || info.ModTime().UnixNano() == cur.ModTimeUnixNano {
					continue
				}
				rewindOffset = true
				currentHeadDigest := readTranscriptHeadDigest(resolvedPath)
				if cur.HeadDigest == "" || currentHeadDigest == "" || cur.HeadDigest != currentHeadDigest {
					resetLastStep = true
					lastStep = -1
					prevHighStep = -1
				}
			} else if info.Size() < cur.ByteOffset {
				rewindOffset = true
				currentHeadDigest := readTranscriptHeadDigest(resolvedPath)
				if cur.HeadDigest == "" || currentHeadDigest == "" || cur.HeadDigest != currentHeadDigest {
					resetLastStep = true
					lastStep = -1
					prevHighStep = -1
				}
			} else {
				startOffset = cur.ByteOffset
			}
		} else if info.Size() == 0 {
			continue
		}

		var initialPending []PendingSubagentCall
		if !cand.isSubagent && hasCursor && !resetLastStep && startOffset > 0 && len(cur.PendingSubagentCalls) > 0 {
			initialPending = capAndClonePendingCalls(cur.PendingSubagentCalls)
		}

		scanRes, err := scanTranscriptRange(resolvedPath, startOffset, lastStep, prevHighStep, !cand.isSubagent, parentID, initialPending)
		if err != nil {
			continue
		}
		if scanRes.lastEventAt.IsZero() {
			scanRes.lastEventAt = info.ModTime().UTC()
		}

		for _, sub := range scanRes.discovered {
			discoveredSubagents = append(discoveredSubagents, sub)
			if !seen[sub.convID] {
				seen[sub.convID] = true
				queue = append(queue, syncCandidate{convID: sub.convID, isSubagent: true, meta: sub})
			}
		}

		if scanRes.newOffset > startOffset || rewindOffset || resetLastStep || len(scanRes.steps) > 0 {
			headDigest := scanRes.headDigest
			if headDigest == "" && startOffset > 0 && hasCursor {
				if cur.HeadDigest != "" {
					headDigest = cur.HeadDigest
				} else {
					headDigest = readTranscriptHeadDigest(resolvedPath)
				}
			}
			results = append(results, candidateSyncResult{
				convID:                  cand.convID,
				path:                    resolvedPath,
				headDigest:              headDigest,
				isSubagent:              cand.isSubagent,
				meta:                    cand.meta,
				expectedPrevPath:        expectedPrevPath,
				expectedPrevOffset:      expectedPrevOffset,
				newOffset:               scanRes.newOffset,
				modTimeUnixNano:         info.ModTime().UnixNano(),
				rewindOffset:            rewindOffset,
				resetLastStep:           resetLastStep,
				maxSeenStep:             scanRes.maxSeenStep,
				steps:                   scanRes.steps,
				pendingCalls:            scanRes.pendingCalls,
				firstEventAt:            scanRes.firstEventAt,
				lastEventAt:             scanRes.lastEventAt,
				hasTerminalPlannerReply: scanRes.hasTerminalPlannerReply,
			})
		}
	}

	if len(results) == 0 && len(discoveredSubagents) == 0 {
		return nil
	}

	return updateStateAtPath(canonRoot, statePath, sid, func(live *RepoLiveState, now time.Time) {
		for _, sub := range discoveredSubagents {
			cur, exists := live.TranscriptCursors[sub.convID]
			if !exists {
				live.TranscriptCursors[sub.convID] = TranscriptCursor{
					LastStepIndex:  -1,
					LastSyncedStep: -1,
					IsSubagent:     true,
					UpdatedAt:      now,
				}
			} else if cur.ByteOffset > 0 && !hasAgentConversationID(live.Agents, sub.convID) {
				// Already synced and pruned from Agents; do not resurrect a phantom running entry.
				continue
			}
			upsertOrUpdateNativeAgent(live, nativeAgentUpdate{
				convID:    sub.convID,
				role:      sub.role,
				model:     sub.model,
				startedAt: sub.startedAt,
				now:       now,
			})
		}
		for _, res := range results {
			applyCandidateSyncResult(live, res, now)
		}
	})
}

func collectSyncCandidates(st *RepoLiveState) ([]syncCandidate, string) {
	if st == nil {
		return nil, ""
	}
	var candidates []syncCandidate
	seen := map[string]bool{}

	parentID := ""
	if ValidConversationID(st.Session.ConversationID) {
		parentID = st.Session.ConversationID
	}
	explicitPath := strings.TrimSpace(st.Session.TranscriptPath)
	if parentID != "" && explicitPath != "" && transcriptPathMismatchesConversation(explicitPath, parentID) {
		explicitPath = ""
	}
	if parentID == "" && explicitPath != "" {
		if extracted := ExtractSubagentConversationID(explicitPath); ValidConversationID(extracted) {
			parentID = extracted
		} else {
			parentID = "session:" + filepath.Clean(explicitPath)
		}
	}
	if parentID != "" {
		candidates = append(candidates, syncCandidate{
			convID:       parentID,
			explicitPath: explicitPath,
			isSubagent:   false,
		})
		seen[parentID] = true
	}

	for _, ag := range st.Agents {
		if ag.Effort == "native" && ValidConversationID(ag.ConversationID) && !seen[ag.ConversationID] {
			seen[ag.ConversationID] = true
			candidates = append(candidates, syncCandidate{
				convID:     ag.ConversationID,
				isSubagent: true,
				meta: discoveredSubagent{
					convID:    ag.ConversationID,
					role:      ag.Role,
					model:     ag.Model,
					startedAt: ag.StartedAt,
				},
			})
		}
	}
	for id, cur := range st.TranscriptCursors {
		if cur.IsSubagent && ValidConversationID(id) && !seen[id] {
			seen[id] = true
			candidates = append(candidates, syncCandidate{
				convID:     id,
				isSubagent: true,
				meta: discoveredSubagent{
					convID: id,
					role:   "subagent",
					model:  cur.LastModel,
				},
			})
		}
	}
	return candidates, parentID
}

type transcriptScanResult struct {
	newOffset               int64
	headDigest              string
	maxSeenStep             int
	steps                   []transcriptStepDelta
	discovered              []discoveredSubagent
	pendingCalls            []PendingSubagentCall
	firstEventAt            time.Time
	lastEventAt             time.Time
	hasTerminalPlannerReply bool
}

func digestTranscriptLine(trimmed []byte) string {
	sum := sha256.Sum256(trimmed)
	return hex.EncodeToString(sum[:])
}

func isNativeSubagentTranscriptFile(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return false
	}
	linfo, err := os.Lstat(clean)
	if err != nil || !linfo.Mode().IsRegular() {
		return false
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil || !isAllowedTranscriptPath(resolved, true) {
		return false
	}
	f, err := os.Open(resolved)
	if err != nil {
		return false
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, transcriptBufSize)
	const maxHeadLines = 10
	checked := 0
	for checked < maxHeadLines {
		lineBytes, complete, tooLong, _, readErr := readLineBounded(reader, maxTranscriptLineBytes)
		if !complete {
			return false
		}
		if !tooLong {
			trimmedLine := bytes.TrimSpace(lineBytes)
			if len(trimmedLine) > 0 {
				checked++
				var head struct {
					Source  string `json:"source"`
					Type    string `json:"type"`
					Content string `json:"content"`
				}
				if json.Unmarshal(trimmedLine, &head) == nil {
					srcUpper := strings.ToUpper(strings.TrimSpace(head.Source))
					typeUpper := strings.ToUpper(strings.TrimSpace(head.Type))
					if typeUpper == "USER_INPUT" || strings.HasPrefix(srcUpper, "USER") {
						return false
					}
					if (typeUpper == "SYSTEM" || typeUpper == "SYSTEM_MESSAGE") &&
						strings.Contains(head.Content, "[Message]") &&
						strings.Contains(head.Content, "sender=") &&
						!strings.Contains(head.Content, "/task-") {
						return true
					}
				}
			}
		}
		if readErr != nil {
			return false
		}
	}
	return false
}

func readTranscriptHeadDigest(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}

	reader := bufio.NewReaderSize(f, transcriptBufSize)
	for {
		lineBytes, complete, tooLong, _, err := readLineBounded(reader, maxTranscriptLineBytes)
		if !complete {
			return ""
		}
		if !tooLong {
			trimmed := bytes.TrimSpace(lineBytes)
			if len(trimmed) > 0 {
				return digestTranscriptLine(trimmed)
			}
		}
		if err != nil {
			return ""
		}
	}
}

type transcriptScanner struct {
	startOffset         int64
	lastStep            int
	prevHighStep        int
	discoverSubagents   bool
	parentID            string
	out                 transcriptScanResult
	subSeen             map[string]bool
	pendingCalls        []PendingSubagentCall
	sawPlannerToolCalls bool
	nonSubagentCallIDs  map[string]bool
}

func scanTranscriptRange(
	path string,
	startOffset int64,
	lastStep int,
	prevHighStep int,
	discoverSubagents bool,
	parentID string,
	initialPending []PendingSubagentCall,
) (transcriptScanResult, error) {
	out := transcriptScanResult{newOffset: startOffset, maxSeenStep: -1}
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return out, err
	}
	if !info.Mode().IsRegular() {
		return out, fmt.Errorf("transcript path %q is not a regular file", path)
	}

	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return out, err
		}
	}

	scanner := &transcriptScanner{
		startOffset:       startOffset,
		lastStep:          lastStep,
		prevHighStep:      prevHighStep,
		discoverSubagents: discoverSubagents,
		parentID:          parentID,
		out:               out,
		subSeen:           map[string]bool{},
		pendingCalls:      capAndClonePendingCalls(initialPending),
	}

	reader := bufio.NewReaderSize(f, transcriptBufSize)
	offset := startOffset

	for {
		lineBytes, complete, tooLong, nRead, readErr := readLineBounded(reader, maxTranscriptLineBytes)
		if !complete {
			// Stop before any partial line without '\n' or at EOF.
			break
		}
		offset += nRead

		if !tooLong {
			scanner.processLine(bytes.TrimSpace(lineBytes))
		}
		if readErr != nil {
			break
		}
	}

	scanner.out.newOffset = offset
	if discoverSubagents {
		scanner.out.pendingCalls = capAndClonePendingCalls(scanner.pendingCalls)
	}
	return scanner.out, nil
}

func (s *transcriptScanner) processLine(trimmed []byte) {
	if len(trimmed) == 0 {
		return
	}
	if s.startOffset == 0 && s.out.headDigest == "" {
		s.out.headDigest = digestTranscriptLine(trimmed)
	}

	var line transcriptLine
	if err := json.Unmarshal(trimmed, &line); err != nil {
		return
	}

	if line.StepIndex > s.out.maxSeenStep {
		s.out.maxSeenStep = line.StepIndex
	}

	lineTime, hasTime := parseTranscriptTime(line.CreatedAt)
	if hasTime {
		if s.out.firstEventAt.IsZero() {
			s.out.firstEventAt = lineTime
		}
		s.out.lastEventAt = lineTime
	}

	if line.Type == "PLANNER_RESPONSE" {
		s.processPlannerResponse(line)
	}
	if s.discoverSubagents {
		if len(line.ToolCalls) > 0 {
			s.collectToolCalls(line.ToolCalls, lineTime)
		}
		s.discoverSubagentsFromLine(line, lineTime)
	}
}

func (s *transcriptScanner) processPlannerResponse(line transcriptLine) {
	if len(line.ToolCalls) > 0 {
		s.sawPlannerToolCalls = true
	}
	lineStatus := strings.TrimSpace(line.Status)
	if strings.EqualFold(lineStatus, "DONE") && len(line.ToolCalls) == 0 {
		s.out.hasTerminalPlannerReply = true
	} else if len(line.ToolCalls) > 0 || (lineStatus != "" && !strings.EqualFold(lineStatus, "DONE")) {
		s.out.hasTerminalPlannerReply = false
	}

	if line.Model == "" || line.StepIndex <= s.lastStep {
		return
	}
	if line.InputTokens+line.OutputTokens+line.CacheReadTokens+line.ThinkingTokens <= 0 {
		return
	}
	total := line.TotalTokens
	if total <= 0 {
		total = line.InputTokens + line.OutputTokens
	}
	s.out.steps = append(s.out.steps, transcriptStepDelta{
		stepIndex: line.StepIndex,
		model:     line.Model,
		usage: TokenUsage{
			InputTokens:     line.InputTokens,
			OutputTokens:    line.OutputTokens,
			ThinkingTokens:  line.ThinkingTokens,
			CacheReadTokens: line.CacheReadTokens,
			TotalTokens:     total,
		},
	})
	s.lastStep = line.StepIndex
}

func (s *transcriptScanner) collectToolCalls(toolCalls []transcriptToolCall, lineTime time.Time) {
	for _, tc := range toolCalls {
		if strings.EqualFold(strings.TrimSpace(tc.Name), "invoke_subagent") {
			callID, role, model := extractSubagentCallMeta(tc)
			s.pendingCalls = append(s.pendingCalls, PendingSubagentCall{
				CallID:    callID,
				Role:      role,
				Model:     model,
				StartedAt: lineTime,
			})
			if len(s.pendingCalls) > maxPendingSubagentCalls {
				s.pendingCalls = s.pendingCalls[len(s.pendingCalls)-maxPendingSubagentCalls:]
			}
			continue
		}
		if tcID := strings.TrimSpace(tc.ID); tcID != "" {
			if s.nonSubagentCallIDs == nil {
				s.nonSubagentCallIDs = map[string]bool{}
			}
			s.nonSubagentCallIDs[tcID] = true
		}
	}
}

func (s *transcriptScanner) discoverSubagentsFromLine(line transcriptLine, lineTime time.Time) {
	if !isNativeSubagentResultLine(line) {
		return
	}
	if shouldRejectSubagentResultByToolCalls(line.ToolCallID, s.sawPlannerToolCalls, s.pendingCalls, s.nonSubagentCallIDs) {
		return
	}
	suppressHistorical := s.startOffset == 0 && s.prevHighStep >= 0 && line.StepIndex <= s.prevHighStep
	for _, subID := range extractAllSubagentConversationIDs(line.Content) {
		if subID == s.parentID || s.subSeen[subID] {
			continue
		}
		s.subSeen[subID] = true
		matched, ok := popPendingSubagentCall(&s.pendingCalls, line.ToolCallID)
		if suppressHistorical {
			continue
		}
		meta := discoveredSubagent{
			convID:    subID,
			role:      "subagent",
			model:     "inherit",
			startedAt: lineTime,
		}
		if ok {
			meta.role = matched.Role
			meta.model = matched.Model
			if !matched.StartedAt.IsZero() {
				meta.startedAt = matched.StartedAt
			}
		}
		s.out.discovered = append(s.out.discovered, meta)
	}
}

func capAndClonePendingCalls(calls []PendingSubagentCall) []PendingSubagentCall {
	if len(calls) == 0 {
		return nil
	}
	if len(calls) > maxPendingSubagentCalls {
		calls = calls[len(calls)-maxPendingSubagentCalls:]
	}
	out := make([]PendingSubagentCall, len(calls))
	copy(out, calls)
	return out
}

func parseTranscriptTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func parseToolCallArgs(tc transcriptToolCall) map[string]any {
	if len(tc.Args) > 0 {
		return tc.Args
	}
	if raw := strings.TrimSpace(tc.ArgumentsJSON); raw != "" {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err == nil && len(m) > 0 {
			return m
		}
	}
	raw := bytes.TrimSpace(tc.Arguments)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '{' {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err == nil && len(m) > 0 {
			return m
		}
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			var m map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &m); err == nil && len(m) > 0 {
				return m
			}
		}
	}
	return nil
}

func firstStringValue(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func extractSubagentCallMeta(tc transcriptToolCall) (callID, role, model string) {
	args := parseToolCallArgs(tc)
	role = firstStringValue(args, "TypeName", "typeName", "type_name", "Role", "role")
	if role == "" {
		role = "subagent"
	}
	model = firstStringValue(args, "Model", "model")
	if model == "" {
		model = "inherit"
	}
	return strings.TrimSpace(tc.ID), role, model
}

func shouldRejectSubagentResultByToolCalls(toolCallID string, sawPlannerToolCalls bool, pending []PendingSubagentCall, nonSubagentCallIDs map[string]bool) bool {
	tcID := strings.TrimSpace(toolCallID)
	if tcID != "" {
		if nonSubagentCallIDs[tcID] {
			return true
		}
		if sawPlannerToolCalls {
			for _, c := range pending {
				if c.CallID == tcID {
					return false
				}
			}
			return true
		}
		return false
	}
	return sawPlannerToolCalls && len(pending) == 0
}

func popPendingSubagentCall(pending *[]PendingSubagentCall, toolCallID string) (PendingSubagentCall, bool) {
	calls := *pending
	if len(calls) == 0 {
		return PendingSubagentCall{}, false
	}
	if id := strings.TrimSpace(toolCallID); id != "" {
		for i, c := range calls {
			if c.CallID == id {
				*pending = append(calls[:i], calls[i+1:]...)
				return c, true
			}
		}
		return PendingSubagentCall{}, false
	}
	first := calls[0]
	*pending = calls[1:]
	return first, true
}

func readLineBounded(r *bufio.Reader, maxBytes int) (line []byte, complete bool, tooLong bool, nRead int64, err error) {
	var buf []byte
	for {
		frag, readErr := r.ReadSlice('\n')
		nRead += int64(len(frag))

		if readErr != nil && readErr != bufio.ErrBufferFull {
			// Reached EOF (without trailing '\n') or unexpected read error: do not mark complete.
			return nil, false, tooLong, nRead, readErr
		}

		if !tooLong {
			if len(buf)+len(frag) > maxBytes {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}

		if readErr == nil {
			return buf, true, tooLong, nRead, nil
		}
	}
}

func transcriptPathMismatchesConversation(explicitPath, convID string) bool {
	if convID == "" || strings.TrimSpace(explicitPath) == "" {
		return false
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(explicitPath))
	slashTarget := filepath.ToSlash(cleanTarget)
	if m := brainUUIDSegmentRe.FindStringSubmatch(slashTarget); len(m) >= 2 {
		if !strings.EqualFold(m[1], convID) {
			return true
		}
	}
	if m := brainLogsUUIDRe.FindStringSubmatch(slashTarget); len(m) >= 2 {
		if !strings.EqualFold(m[1], convID) {
			return true
		}
	}
	cleanBrain := filepath.Clean(BrainDir())
	if isWithinDir(cleanBrain, cleanTarget) {
		if rel, err := filepath.Rel(cleanBrain, cleanTarget); err == nil {
			first := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
			if ValidConversationID(first) && first != convID {
				return true
			}
		}
	} else if resolvedBrain, errB := evalSymlinksWithMissing(cleanBrain); errB == nil {
		if resolvedTarget, errT := evalSymlinksWithMissing(cleanTarget); errT == nil && isWithinDir(resolvedBrain, resolvedTarget) {
			if rel, err := filepath.Rel(resolvedBrain, resolvedTarget); err == nil {
				first := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
				if ValidConversationID(first) && first != convID {
					return true
				}
			}
		}
	}
	return false
}

func hasAgentConversationID(agents []AgentEntry, convID string) bool {
	for i := range agents {
		if agents[i].ConversationID == convID {
			return true
		}
	}
	return false
}

func isNativeSubagentResultLine(line transcriptLine) bool {
	switch strings.ToUpper(strings.TrimSpace(line.Type)) {
	case "", "GENERIC", "TOOL_RESULT":
	default:
		// Reject PLANNER_RESPONSE, USER_INPUT, SYSTEM_MESSAGE, CHECKPOINT, and any non-tool-result types.
		return false
	}
	if line.Content == "" {
		return false
	}
	// Never discover runner/CLI conversations from run_command outputs.
	if strings.Contains(line.Content, "Command exited with code") || strings.Contains(line.Content, "Command output:") {
		return false
	}
	body := stripLeadingToolHeaders(line.Content)
	return strings.HasPrefix(strings.ToLower(body), "created the following subagent:")
}

func stripLeadingToolHeaders(content string) string {
	rest := content
	for rest != "" {
		var line string
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line = rest[:idx]
			rest = rest[idx+1:]
		} else {
			line = rest
			rest = ""
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "created at:") || strings.HasPrefix(lower, "completed at:") {
			continue
		}
		if rest == "" {
			return trimmed
		}
		return trimmed + "\n" + rest
	}
	return ""
}

func applyCandidateSyncResult(st *RepoLiveState, res candidateSyncResult, now time.Time) {
	cur, hadCursor := st.TranscriptCursors[res.convID]
	if !hadCursor {
		cur = TranscriptCursor{
			LastStepIndex:  -1,
			LastSyncedStep: -1,
			IsSubagent:     res.isSubagent,
		}
	}

	if res.resetLastStep || res.rewindOffset {
		casMatch := (!hadCursor && res.expectedPrevPath == "" && res.expectedPrevOffset == 0) ||
			(hadCursor && cur.Path == res.expectedPrevPath && cur.ByteOffset == res.expectedPrevOffset)
		if !casMatch {
			// Another sync already advanced or transitioned this cursor; ignore stale reset/rewind.
			return
		}
	} else if hadCursor {
		if (cur.Path != "" && cur.Path != res.path) ||
			cur.ByteOffset < res.expectedPrevOffset ||
			(cur.HeadDigest != "" && res.headDigest != "" && cur.HeadDigest != res.headDigest) {
			// Reject stale pre-rotation/pre-flip incremental scan.
			return
		}
	}

	prevByteOffset := cur.ByteOffset

	if res.resetLastStep {
		cur.LastStepIndex = -1
		cur.LastSyncedStep = -1
		cur.ByteOffset = 0
		cur.HeadDigest = res.headDigest
		cur.PendingSubagentCalls = nil
	} else if res.rewindOffset {
		cur.ByteOffset = 0
		if cur.Path != res.path || res.headDigest != "" {
			cur.HeadDigest = res.headDigest
		}
	} else if cur.HeadDigest == "" && res.headDigest != "" {
		cur.HeadDigest = res.headDigest
	}

	var subDelta TokenUsage

	for _, step := range res.steps {
		if step.stepIndex <= cur.LastStepIndex {
			continue
		}
		entry := st.Models[step.model]
		entry.Model = step.model
		if !containsString(cur.CountedModels, step.model) {
			entry.Runs++
			cur.CountedModels = append(cur.CountedModels, step.model)
		}
		addTokenUsage(&entry.Usage, step.usage)
		entry.LastUsedAt = now
		st.Models[step.model] = entry

		if res.isSubagent {
			addTokenUsage(&subDelta, step.usage)
		}

		cur.LastStepIndex = step.stepIndex
		cur.LastModel = step.model
	}

	if res.maxSeenStep > cur.LastSyncedStep {
		cur.LastSyncedStep = res.maxSeenStep
	}
	if cur.LastStepIndex > cur.LastSyncedStep {
		cur.LastSyncedStep = cur.LastStepIndex
	}

	if res.resetLastStep || res.rewindOffset {
		cur.ByteOffset = res.newOffset
	} else if res.newOffset > cur.ByteOffset {
		cur.ByteOffset = res.newOffset
	}
	if res.modTimeUnixNano != 0 {
		cur.ModTimeUnixNano = res.modTimeUnixNano
	}
	if !res.isSubagent && (res.resetLastStep || res.rewindOffset || !hadCursor || res.newOffset > prevByteOffset) {
		cur.PendingSubagentCalls = capAndClonePendingCalls(res.pendingCalls)
	}
	cur.Path = res.path
	cur.IsSubagent = res.isSubagent
	cur.UpdatedAt = now
	st.TranscriptCursors[res.convID] = cur

	if !res.isSubagent {
		if res.convID != "" && res.convID == st.Session.ConversationID && cur.LastModel != "" {
			st.Session.ActiveModel = cur.LastModel
		}
		return
	}

	resolvedModel := cur.LastModel
	if resolvedModel == "" {
		resolvedModel = res.meta.model
	}
	startedAt := res.meta.startedAt
	if startedAt.IsZero() {
		startedAt = res.firstEventAt
	}
	upsertOrUpdateNativeAgent(st, nativeAgentUpdate{
		convID:           res.convID,
		role:             res.meta.role,
		model:            resolvedModel,
		startedAt:        startedAt,
		lastEventAt:      res.lastEventAt,
		usageDelta:       subDelta,
		hasTerminalReply: res.hasTerminalPlannerReply,
		now:              now,
	})
}

type nativeAgentUpdate struct {
	convID           string
	role             string
	model            string
	startedAt        time.Time
	lastEventAt      time.Time
	usageDelta       TokenUsage
	hasTerminalReply bool
	now              time.Time
}

func applyNativeAgentCompletion(ag *AgentEntry, lastEventAt, now time.Time, hasTerminalReply bool) {
	if !hasTerminalReply {
		if strings.TrimSpace(ag.Status) == "" {
			ag.Status = "running"
		}
		return
	}
	if ag.Status != "done" && ag.Status != "failed" {
		ag.Status = "done"
	}
	if ag.EndedAt == nil {
		end := lastEventAt
		if end.IsZero() {
			end = now
		}
		ag.EndedAt = &end
	}
	if ag.ExitCode == nil {
		zero := 0
		ag.ExitCode = &zero
	}
}

func upsertOrUpdateNativeAgent(st *RepoLiveState, u nativeAgentUpdate) {
	idx := -1
	for i := range st.Agents {
		if st.Agents[i].ConversationID == u.convID {
			idx = i
			break
		}
	}
	if idx < 0 {
		idx = findCompatibleUnattachedNativeAgent(st.Agents, u.role)
		if idx >= 0 {
			st.Agents[idx].ConversationID = u.convID
		}
	}
	if idx >= 0 {
		ag := &st.Agents[idx]
		if u.role != "" && u.role != "subagent" && (strings.TrimSpace(ag.Role) == "" || ag.Role == "subagent") {
			ag.Role = u.role
		}
		if u.model != "" && !strings.EqualFold(u.model, "inherit") &&
			(strings.TrimSpace(ag.Model) == "" || strings.EqualFold(strings.TrimSpace(ag.Model), "inherit")) {
			ag.Model = u.model
		}
		addTokenUsage(&ag.Usage, u.usageDelta)
		applyNativeAgentCompletion(ag, u.lastEventAt, u.now, u.hasTerminalReply)
		return
	}

	shortID := u.convID
	if len(shortID) > shortAgentIDLen {
		shortID = shortID[:shortAgentIDLen]
	}
	entryRole := strings.TrimSpace(u.role)
	if entryRole == "" {
		entryRole = "subagent"
	}
	entryModel := strings.TrimSpace(u.model)
	if entryModel == "" {
		entryModel = "inherit"
	}
	startedAt := u.startedAt
	if startedAt.IsZero() {
		startedAt = u.lastEventAt
		if startedAt.IsZero() {
			startedAt = u.now
		}
	}
	entry := AgentEntry{
		ID:             "native-" + shortID,
		Role:           entryRole,
		Model:          entryModel,
		Effort:         "native",
		ConversationID: u.convID,
		Status:         "running",
		StartedAt:      startedAt,
		Usage:          u.usageDelta,
	}
	applyNativeAgentCompletion(&entry, u.lastEventAt, u.now, u.hasTerminalReply)
	st.Agents = append(st.Agents, entry)
}

// findCompatibleUnattachedNativeAgent finds an unattached native AgentEntry during transcript sync.
// It prefers an exact role match (when targetRole is specific) and only falls back to a singleton
// unattached entry with compatible role so concurrent native subagents are never misattributed.
func findCompatibleUnattachedNativeAgent(agents []AgentEntry, targetRole string) int {
	role := strings.TrimSpace(targetRole)
	if role != "" && role != "subagent" {
		for i := range agents {
			if agents[i].Effort == "native" && agents[i].ConversationID == "" && agents[i].Role == role {
				return i
			}
		}
	}
	unattachedIdx := -1
	unattachedCount := 0
	for i := range agents {
		if agents[i].Effort == "native" && agents[i].ConversationID == "" {
			unattachedIdx = i
			unattachedCount++
		}
	}
	if unattachedCount == 1 {
		existingRole := strings.TrimSpace(agents[unattachedIdx].Role)
		if role == "" || role == "subagent" || existingRole == "" || existingRole == "subagent" || existingRole == role {
			return unattachedIdx
		}
	}
	return -1
}

func addTokenUsage(dst *TokenUsage, delta TokenUsage) {
	dst.InputTokens += delta.InputTokens
	dst.OutputTokens += delta.OutputTokens
	dst.ThinkingTokens += delta.ThinkingTokens
	dst.CacheReadTokens += delta.CacheReadTokens
	dst.TotalTokens += delta.TotalTokens
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
