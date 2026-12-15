package telemetry

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const maxTranscriptLineBytes = 4 * 1024 * 1024

var (
	validConversationIDRe = regexp.MustCompile(`\A[A-Za-z0-9][A-Za-z0-9_-]{7,63}\z`)

	subagentIDPatterns = []*regexp.Regexp{
		regexp.MustCompile(`"conversation_?[Ii][Dd]"\s*:\s*"([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})"`),
		regexp.MustCompile(`\bconversation_?[Ii][Dd]\s*:\s*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\b`),
		regexp.MustCompile(`brain[/\\]([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})[/\\]\.system_generated[/\\]logs[/\\]transcript\.jsonl`),
		regexp.MustCompile(`conversation://([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`),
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
	resolvedBrain, errBrain := evalSymlinksWithMissing(BrainDir())
	resolvedTemp, errTemp := evalSymlinksWithMissing(os.TempDir())
	allowed := (errBrain == nil && isWithinDir(resolvedBrain, resolvedTarget)) ||
		(errTemp == nil && isWithinDir(resolvedTemp, resolvedTarget))
	if !allowed {
		return "", fmt.Errorf("transcript path %q is outside allowed directories", clean)
	}
	return clean, nil
}

func transcriptPathFor(conversationID, explicitPath string) (string, error) {
	if trimmed := strings.TrimSpace(explicitPath); trimmed != "" {
		clean, err := validateExplicitTranscriptSyntax(trimmed)
		if err != nil {
			return "", err
		}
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
		resolvedBrain, errBrain := evalSymlinksWithMissing(BrainDir())
		resolvedTemp, errTemp := evalSymlinksWithMissing(os.TempDir())
		if !((errBrain == nil && isWithinDir(resolvedBrain, resolved)) || (errTemp == nil && isWithinDir(resolvedTemp, resolved))) {
			return "", fmt.Errorf("transcript path %q escapes allowed directories", clean)
		}
		return resolved, nil
	}

	if !ValidConversationID(conversationID) {
		return "", fmt.Errorf("invalid conversation ID %q", conversationID)
	}
	brain := BrainDir()
	candidate := filepath.Join(brain, conversationID, ".system_generated", "logs", "transcript.jsonl")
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
	resolvedBrain, err := filepath.EvalSymlinks(brain)
	if err != nil {
		return "", err
	}
	if !isWithinDir(resolvedBrain, resolved) {
		return "", fmt.Errorf("transcript %q escapes brain directory", candidate)
	}
	return resolved, nil
}

// RecordSessionTranscript atomically updates Session.ConversationID and Session.TranscriptPath when valid.
func RecordSessionTranscript(repoRoot, conversationID, transcriptPath string) error {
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
	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
		if id != "" {
			st.Session.ConversationID = id
		}
		if cleanTP != "" {
			st.Session.TranscriptPath = cleanTP
		}
		st.Session.UpdatedAt = now
	})
}

// AttachNativeAgentConversation validates conversationID, attaches it to the newest matching
// native AgentEntry, and registers a subagent TranscriptCursor if absent.
func AttachNativeAgentConversation(repoRoot, role, conversationID string) error {
	id := strings.TrimSpace(conversationID)
	if !ValidConversationID(id) {
		return fmt.Errorf("invalid conversation ID %q", conversationID)
	}
	targetRole := strings.TrimSpace(role)

	return updateRepoState(repoRoot, func(st *RepoLiveState, now time.Time) {
		alreadyAttached := false
		for i := range st.Agents {
			if st.Agents[i].ConversationID == id {
				alreadyAttached = true
				break
			}
		}
		if !alreadyAttached {
			idx := findNativeAgentIndex(st.Agents, targetRole)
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
				LastStepIndex: -1,
				IsSubagent:    true,
				UpdatedAt:     now,
			}
		}
	})
}

func findNativeAgentIndex(agents []AgentEntry, targetRole string) int {
	if targetRole != "" {
		for i := len(agents) - 1; i >= 0; i-- {
			if agents[i].Effort == "native" && agents[i].Role == targetRole && agents[i].ConversationID == "" {
				return i
			}
		}
		for i := len(agents) - 1; i >= 0; i-- {
			if agents[i].Effort == "native" && agents[i].Role == targetRole {
				return i
			}
		}
	}
	for i := len(agents) - 1; i >= 0; i-- {
		if agents[i].Effort == "native" && agents[i].ConversationID == "" {
			return i
		}
	}
	for i := len(agents) - 1; i >= 0; i-- {
		if agents[i].Effort == "native" {
			return i
		}
	}
	return -1
}

type syncCandidate struct {
	convID       string
	explicitPath string
	isSubagent   bool
}

type transcriptLine struct {
	Type            string `json:"type"`
	StepIndex       int    `json:"step_index"`
	Status          string `json:"status"`
	Model           string `json:"model"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	ThinkingTokens  int64  `json:"thinking_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
	TotalTokens     int64  `json:"total_tokens"`
	CreatedAt       string `json:"created_at"`
	Content         string `json:"content"`
	ToolCalls       []struct {
		Name string `json:"name"`
	} `json:"tool_calls"`
}

type transcriptStepDelta struct {
	stepIndex int
	model     string
	usage     TokenUsage
}

type candidateSyncResult struct {
	convID             string
	path               string
	isSubagent         bool
	expectedPrevOffset int64
	newOffset          int64
	reset              bool
	steps              []transcriptStepDelta
}

// SyncSessionTranscripts incrementally syncs PLANNER_RESPONSE token usage from the active
// parent session transcript and any tracked/discovered native subagent transcripts.
func SyncSessionTranscripts(repoRoot string) error {
	st, err := LoadRepoState(repoRoot)
	if err != nil {
		return err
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
	var discoveredSubagents []string

	for i := 0; i < len(queue); i++ {
		cand := queue[i]
		resolvedPath, err := transcriptPathFor(cand.convID, cand.explicitPath)
		if err != nil {
			continue
		}
		info, err := os.Stat(resolvedPath)
		if err != nil {
			continue
		}

		cur, hasCursor := st.TranscriptCursors[cand.convID]
		startOffset := int64(0)
		expectedPrevOffset := int64(0)
		lastStep := -1
		reset := false

		if hasCursor {
			expectedPrevOffset = cur.ByteOffset
			lastStep = cur.LastStepIndex
			if cur.Path != "" && cur.Path != resolvedPath {
				reset = true
				lastStep = -1
			} else if info.Size() == cur.ByteOffset {
				continue
			} else if info.Size() < cur.ByteOffset {
				reset = true
				lastStep = -1
			} else {
				startOffset = cur.ByteOffset
			}
		} else if info.Size() == 0 {
			continue
		}

		newOffset, steps, subIDs, err := scanTranscriptRange(resolvedPath, startOffset, lastStep, !cand.isSubagent, parentID)
		if err != nil {
			continue
		}

		for _, subID := range subIDs {
			discoveredSubagents = append(discoveredSubagents, subID)
			if !seen[subID] {
				seen[subID] = true
				queue = append(queue, syncCandidate{convID: subID, isSubagent: true})
			}
		}

		if newOffset > startOffset || reset || len(steps) > 0 {
			results = append(results, candidateSyncResult{
				convID:             cand.convID,
				path:               resolvedPath,
				isSubagent:         cand.isSubagent,
				expectedPrevOffset: expectedPrevOffset,
				newOffset:          newOffset,
				reset:              reset,
				steps:              steps,
			})
		}
	}

	if len(results) == 0 && len(discoveredSubagents) == 0 {
		return nil
	}

	return updateRepoState(repoRoot, func(live *RepoLiveState, now time.Time) {
		for _, subID := range discoveredSubagents {
			if _, exists := live.TranscriptCursors[subID]; !exists {
				live.TranscriptCursors[subID] = TranscriptCursor{
					LastStepIndex: -1,
					IsSubagent:    true,
					UpdatedAt:     now,
				}
			}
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
			})
		}
	}
	for id, cur := range st.TranscriptCursors {
		if cur.IsSubagent && ValidConversationID(id) && !seen[id] {
			seen[id] = true
			candidates = append(candidates, syncCandidate{
				convID:     id,
				isSubagent: true,
			})
		}
	}
	return candidates, parentID
}

func scanTranscriptRange(path string, startOffset int64, lastStep int, discoverSubagents bool, parentID string) (int64, []transcriptStepDelta, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return startOffset, nil, nil, err
	}
	defer f.Close()

	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return startOffset, nil, nil, err
		}
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	offset := startOffset
	var steps []transcriptStepDelta
	var subIDs []string
	subSeen := map[string]bool{}

	for {
		lineBytes, complete, tooLong, nRead, err := readLineBounded(reader, maxTranscriptLineBytes)
		if !complete {
			// Stop before any partial line without '\n' or at EOF.
			break
		}
		offset += nRead

		if !tooLong {
			trimmed := bytes.TrimSpace(lineBytes)
			if len(trimmed) > 0 {
				var line transcriptLine
				if jsonErr := json.Unmarshal(trimmed, &line); jsonErr == nil {
					if line.Type == "PLANNER_RESPONSE" && line.Model != "" && line.StepIndex > lastStep &&
						(line.InputTokens+line.OutputTokens+line.CacheReadTokens+line.ThinkingTokens > 0) {
						total := line.TotalTokens
						if total <= 0 {
							total = line.InputTokens + line.OutputTokens
						}
						steps = append(steps, transcriptStepDelta{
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
						lastStep = line.StepIndex
					}

					if discoverSubagents && isNativeSubagentResultLine(line) {
						for _, subID := range extractAllSubagentConversationIDs(line.Content) {
							if subID != parentID && !subSeen[subID] {
								subSeen[subID] = true
								subIDs = append(subIDs, subID)
							}
						}
					}
				}
			}
		}

		if err != nil {
			break
		}
	}

	return offset, steps, subIDs, nil
}

func readLineBounded(r *bufio.Reader, maxBytes int) (line []byte, complete bool, tooLong bool, nRead int64, err error) {
	var buf []byte
	for {
		frag, readErr := r.ReadSlice('\n')
		nRead += int64(len(frag))

		if readErr == nil {
			if !tooLong {
				if len(buf)+len(frag) > maxBytes {
					tooLong = true
					buf = nil
				} else {
					buf = append(buf, frag...)
				}
			}
			return buf, true, tooLong, nRead, nil
		}

		if readErr == bufio.ErrBufferFull {
			if !tooLong {
				if len(buf)+len(frag) > maxBytes {
					tooLong = true
					buf = nil
				} else {
					buf = append(buf, frag...)
				}
			}
			continue
		}

		// Reached EOF (without trailing '\n') or unexpected read error: do not mark complete.
		return nil, false, tooLong, nRead, readErr
	}
}

func isNativeSubagentResultLine(line transcriptLine) bool {
	if line.Type == "PLANNER_RESPONSE" || line.Type == "USER_INPUT" || line.Type == "SYSTEM_MESSAGE" {
		return false
	}
	if line.Content == "" {
		return false
	}
	// Never discover runner/CLI conversations from run_command outputs.
	if strings.Contains(line.Content, "Command exited with code") || strings.Contains(line.Content, "Command output:") {
		return false
	}
	lower := strings.ToLower(line.Content)
	if strings.Contains(lower, "created the following subagent") ||
		strings.Contains(lower, "invoke_subagent") ||
		strings.Contains(line.Content, "conversation://") {
		return true
	}
	return strings.Contains(lower, "subagent") &&
		strings.Contains(line.Content, ".system_generated") &&
		strings.Contains(line.Content, "transcript.jsonl")
}

func applyCandidateSyncResult(st *RepoLiveState, res candidateSyncResult, now time.Time) {
	cur, hadCursor := st.TranscriptCursors[res.convID]
	if !hadCursor {
		cur = TranscriptCursor{
			LastStepIndex: -1,
			IsSubagent:    res.isSubagent,
		}
	}

	resetApplied := false
	if res.reset && (!hadCursor || cur.ByteOffset == res.expectedPrevOffset || (cur.Path != "" && cur.Path != res.path)) {
		cur.LastStepIndex = -1
		cur.ByteOffset = 0
		resetApplied = true
	}

	var subDelta TokenUsage
	subApplied := false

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
			subApplied = true
		}

		cur.LastStepIndex = step.stepIndex
		cur.LastModel = step.model
	}

	if resetApplied {
		cur.ByteOffset = res.newOffset
	} else if res.newOffset > cur.ByteOffset {
		cur.ByteOffset = res.newOffset
	}
	cur.Path = res.path
	cur.IsSubagent = res.isSubagent
	cur.UpdatedAt = now
	st.TranscriptCursors[res.convID] = cur

	if !res.isSubagent {
		if strings.TrimSpace(st.Session.ActiveModel) == "" && cur.LastModel != "" {
			st.Session.ActiveModel = cur.LastModel
		}
		return
	}

	if subApplied {
		for i := range st.Agents {
			if st.Agents[i].ConversationID != res.convID {
				continue
			}
			if cur.LastModel != "" && (strings.TrimSpace(st.Agents[i].Model) == "" || strings.EqualFold(strings.TrimSpace(st.Agents[i].Model), "inherit")) {
				st.Agents[i].Model = cur.LastModel
			}
			addTokenUsage(&st.Agents[i].Usage, subDelta)
		}
	}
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
