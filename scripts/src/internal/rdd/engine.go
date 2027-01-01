package rdd

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/profiles"
)

// Exact compact-v2 JSON envelope from Gentleman-Programming/gentle-shell assets/agents/review-*.md.

var (
	ValidLenses = map[string]bool{
		"review-risk":        true,
		"review-readability": true,
		"review-reliability": true,
		"review-resilience":  true,
	}
	validSeverities = map[string]bool{
		"BLOCKER": true, "CRITICAL": true, "WARNING": true, "SUGGESTION": true,
	}
	validEvidenceClasses = map[string]bool{
		"deterministic": true, "inferential": true, "insufficient": true,
	}
	validDispositions = map[string]bool{
		"introduced": true, "behavior-activated": true, "worsened": true,
		"pre-existing": true, "base-only": true, "unknown": true,
	}
	legacyProofPrefixes = []string{
		"changed-hunk:", "differential-test:", "before-after:",
	}
)

type LensFinding struct {
	ID                string   `json:"id"`
	Lens              string   `json:"lens"`
	Location          string   `json:"location"`
	Severity          string   `json:"severity"`
	Claim             string   `json:"claim"`
	EvidenceClass     string   `json:"evidence_class"`
	CausalDisposition string   `json:"causal_disposition"`
	ProofRefs         []string `json:"proof_refs"`
}

type LensResult struct {
	Lens     string        `json:"lens"`
	Findings []LensFinding `json:"findings"`
	Evidence []string      `json:"evidence"`
}

type CompactV2Envelope struct {
	ReviewResult struct {
		LensResults []LensResult `json:"lens_results"`
	} `json:"review_result"`
}

// Receipt represents a frozen RDD candidate lineage stored under .git/gentle-odd/receipts/.
type Receipt struct {
	Backend          string                `json:"backend,omitempty"`
	LineageID        string                `json:"lineage_id"`
	CreatedAt        string                `json:"created_at"`
	Status           string                `json:"status"` // frozen | approved | correction_required | escalated | acknowledged
	HeadSHA          string                `json:"head_sha"`
	BaseRef          string                `json:"base_ref,omitempty"`
	CommittedOnly    bool                  `json:"committed_only"`
	CandidateSHA256  string                `json:"candidate_sha256"`
	ChangedPaths     []string              `json:"changed_paths,omitempty"`
	Lenses           []string              `json:"lenses"`
	LensesReason     string                `json:"lenses_reason"`
	RecordedLenses   map[string]LensResult `json:"recorded_lenses"`
	AcknowledgedAt   string                `json:"acknowledged_at,omitempty"`
	StaleHeadWarning string                `json:"stale_head_warning,omitempty"`
	Forecast         *Forecast             `json:"forecast,omitempty"`
	StopReason       string                `json:"stop_reason,omitempty"`
	StopContinuation *StopContinuation     `json:"stop_continuation,omitempty"`
	StopDetail       string                `json:"stop_detail,omitempty"`
	CostForecast     *CostForecast         `json:"cost_forecast,omitempty"`
	PendingSlots     []PendingSlot         `json:"pending_slots,omitempty"`
}

// Freeze snapshots the exact candidate diff and persists a 0600 receipt.
func Freeze(cwd, baseRef string, committedOnly bool, lenses []string, reason string) (*Receipt, error) {
	return FreezeWithEscalation(cwd, baseRef, committedOnly, lenses, reason, 0, "")
}

// FreezeWithEscalation snapshots the exact candidate diff (with optional parent risk escalation)
// and persists a 0600 receipt via the active RDD backend.
func FreezeWithEscalation(cwd, baseRef string, committedOnly bool, lenses []string, reason string, escalateItem int, escalateReason string) (*Receipt, error) {
	cwd = resolveCWD(cwd)
	if escalateItem < 0 || escalateItem > 6 {
		return nil, fmt.Errorf("escalate-item must be between 1 and 6")
	}
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return nil, err
	}
	if useGentleAI {
		return gentleAIFreeze(be.Binary, cwd, baseRef, committedOnly, lenses, reason, escalateItem, escalateReason)
	}
	if len(lenses) == 0 {
		return nil, fmt.Errorf("at least one 4R lens is required")
	}
	if strings.TrimSpace(reason) == "" {
		return nil, fmt.Errorf("--lenses-reason is required")
	}
	cleanLenses := make([]string, 0, len(lenses))
	seen := map[string]bool{}
	for _, l := range lenses {
		l = strings.TrimSpace(l)
		if !ValidLenses[l] {
			return nil, fmt.Errorf("invalid 4R lens %q (valid: review-risk, review-readability, review-reliability, review-resilience)", l)
		}
		if !seen[l] {
			seen[l] = true
			cleanLenses = append(cleanLenses, l)
		}
	}
	headSHA, resolvedBase, touchedFiles, _, diffHash, err := computeCandidateSnapshot(cwd, baseRef, committedOnly)
	if err != nil {
		return nil, err
	}
	lid, err := newLineageID()
	if err != nil {
		return nil, err
	}
	rec := &Receipt{
		Backend:         BackendNative,
		LineageID:       lid,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
		Status:          "frozen",
		HeadSHA:         headSHA,
		BaseRef:         resolvedBase,
		CommittedOnly:   committedOnly,
		CandidateSHA256: diffHash,
		ChangedPaths:    copySortedUniquePaths(touchedFiles),
		Lenses:          cleanLenses,
		LensesReason:    strings.TrimSpace(reason),
		RecordedLenses:  map[string]LensResult{},
	}
	if _, err := saveReceiptWithFallback(cwd, lid, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func receiptStatusRank(status string) int {
	switch status {
	case "acknowledged":
		return 3
	case "approved", "correction_required", "escalated":
		return 2
	case "frozen":
		return 1
	default:
		return 0
	}
}

func isFresherReceipt(cand *Receipt, candMtime int64, best *Receipt, bestMtime int64) bool {
	if best == nil {
		return true
	}
	cr, br := receiptStatusRank(cand.Status), receiptStatusRank(best.Status)
	if cr != br {
		return cr > br
	}
	if len(cand.RecordedLenses) != len(best.RecordedLenses) {
		return len(cand.RecordedLenses) > len(best.RecordedLenses)
	}
	if cand.AcknowledgedAt != best.AcknowledgedAt {
		return cand.AcknowledgedAt > best.AcknowledgedAt
	}
	if candMtime != bestMtime {
		return candMtime > bestMtime
	}
	return true
}

func loadReceipt(cwd, lineageID string) (*Receipt, string, error) {
	if err := validateLineageID(lineageID); err != nil {
		return nil, "", err
	}
	rdir, err := receiptsDir(cwd)
	if err != nil {
		return nil, "", err
	}
	primary := filepath.Join(rdir, lineageID+".json")
	fallback := filepath.Join(fallbackReceiptsDir(cwd), lineageID+".json")

	var bestRec *Receipt
	var bestPath string
	var bestMtime int64
	var firstErr error
	firstPath := primary

	for _, cand := range []string{primary, fallback} {
		info, sErr := os.Stat(cand)
		if sErr != nil {
			if firstErr == nil {
				firstErr = sErr
				firstPath = cand
			}
			continue
		}
		data, rErr := os.ReadFile(cand)
		if rErr != nil {
			if firstErr == nil {
				firstErr = rErr
				firstPath = cand
			}
			continue
		}
		var rec Receipt
		if uErr := json.Unmarshal(data, &rec); uErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("parse receipt %s: %w", lineageID, uErr)
				firstPath = cand
			}
			continue
		}
		if rec.RecordedLenses == nil {
			rec.RecordedLenses = map[string]LensResult{}
		}
		modTime := info.ModTime().UnixNano()
		if isFresherReceipt(&rec, modTime, bestRec, bestMtime) {
			recCopy := rec
			bestRec = &recCopy
			bestPath = cand
			bestMtime = modTime
		}
	}
	if bestRec == nil {
		if firstErr == nil {
			firstErr = os.ErrNotExist
		}
		return nil, firstPath, fmt.Errorf("read receipt %s: %w", lineageID, firstErr)
	}
	return bestRec, bestPath, nil
}

func stripUTF8BOMAndSpace(b []byte) []byte {
	b = bytes.TrimSpace(b)
	b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	return bytes.TrimSpace(b)
}

func stripOptionalMarkdownFence(b []byte) []byte {
	if !bytes.HasPrefix(b, []byte("```")) {
		return b
	}
	if nl := bytes.IndexByte(b, '\n'); nl != -1 {
		tag := strings.TrimSpace(string(b[3:nl]))
		if tag == "" || strings.EqualFold(tag, "json") {
			rest := bytes.TrimSpace(b[nl+1:])
			if bytes.HasSuffix(rest, []byte("```")) {
				return stripUTF8BOMAndSpace(rest[:len(rest)-3])
			}
		}
		return b
	}
	if bytes.HasSuffix(b, []byte("```")) && len(b) >= 6 {
		inner := b[3 : len(b)-3]
		if len(inner) >= 4 && strings.EqualFold(string(inner[:4]), "json") && (len(inner) == 4 || inner[4] == ' ' || inner[4] == '\t') {
			inner = inner[4:]
		}
		return stripUTF8BOMAndSpace(inner)
	}
	return b
}

func isCandidateLensTopMap(top map[string]json.RawMessage) bool {
	if len(top) == 0 {
		return false
	}
	if _, ok := top["review_result"]; ok {
		return true
	}
	if _, ok := top["inspection"]; ok {
		return true
	}
	if _, ok := top["findings"]; ok {
		return true
	}
	return false
}

func findBalancedJSONObjectEnd(data []byte, start int) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(data); i++ {
		b := data[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				inString = false
				continue
			}
			if b == '\n' || b == '\r' {
				return 0, false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return 0, false
}

func scanCandidateLensObjects(data []byte) [][]byte {
	var candidates [][]byte
	for i := 0; i < len(data); i++ {
		if data[i] != '{' {
			continue
		}
		end, ok := findBalancedJSONObjectEnd(data, i)
		if !ok {
			continue
		}
		slice := data[i : end+1]
		var top map[string]json.RawMessage
		if err := json.Unmarshal(slice, &top); err == nil {
			if isCandidateLensTopMap(top) {
				candidates = append(candidates, slice)
			}
			i = end
		}
	}
	return candidates
}

// extractLensPayloadObject deterministically extracts a single lens payload JSON object
// from raw output, stripping UTF-8 BOM, whitespace, and an optional markdown code fence,
// and failing closed on 0 or >1 candidate lens objects.
func extractLensPayloadObject(raw []byte) ([]byte, error) {
	trimmed := stripOptionalMarkdownFence(stripUTF8BOMAndSpace(raw))
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty lens payload")
	}
	if trimmed[0] == '{' {
		var top map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &top); err == nil {
			return trimmed, nil
		}
	}
	candidates := scanCandidateLensObjects(trimmed)
	switch len(candidates) {
	case 0:
		return nil, fmt.Errorf("no lens JSON object found (expected object with review_result, inspection, or findings)")
	case 1:
		return candidates[0], nil
	default:
		if canonical, ok := resolveEquivalentLensCandidates(candidates); ok {
			return canonical, nil
		}
		if trailing, ok := resolveTrailingValidLensCandidate(candidates); ok {
			return trailing, nil
		}
		if canonical, ok := resolveTrailingCanonicalEnvelopeCandidate(candidates); ok {
			return canonical, nil
		}
		return nil, fmt.Errorf("ambiguous multi-object lens payload: found %d lens JSON objects (expected exactly 1)", len(candidates))
	}
}

func decodeLensCandidateValue(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false
	}
	return val, true
}

func extractSingleLensResultValue(val any) (map[string]any, bool) {
	m, ok := val.(map[string]any)
	if !ok || len(m) != 1 {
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

func isEquivalentUnwrappedLensCandidate(val any, lr map[string]any) bool {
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

func resolveEquivalentLensCandidates(candidates [][]byte) ([]byte, bool) {
	if len(candidates) < 2 {
		return nil, false
	}
	vals := make([]any, len(candidates))
	for i, c := range candidates {
		v, ok := decodeLensCandidateValue(c)
		if !ok {
			return nil, false
		}
		vals[i] = v
	}

	allEqual := true
	for i := 1; i < len(vals); i++ {
		if !reflect.DeepEqual(vals[i], vals[0]) {
			allEqual = false
			break
		}
	}
	if allEqual {
		return candidates[len(candidates)-1], true
	}

	wrappedIdx := -1
	var wrappedLR map[string]any
	for i := len(vals) - 1; i >= 0; i-- {
		if lr, ok := extractSingleLensResultValue(vals[i]); ok && isCompleteLensMap(lr) {
			wrappedIdx = i
			wrappedLR = lr
			break
		}
	}
	if wrappedIdx == -1 {
		return nil, false
	}
	for _, v := range vals {
		if reflect.DeepEqual(v, vals[wrappedIdx]) || isEquivalentUnwrappedLensCandidate(v, wrappedLR) {
			continue
		}
		return nil, false
	}
	return candidates[wrappedIdx], true
}

func isUnlabelledEmptyLensFields(m map[string]any, requireFindings bool) bool {
	if m == nil {
		return false
	}
	if requireFindings && len(m) == 0 {
		return false
	}
	for k := range m {
		if k != "lens" && k != "findings" && k != "evidence" {
			return false
		}
	}
	if rawLens, hasLens := m["lens"]; hasLens && rawLens != nil {
		lens, ok := rawLens.(string)
		if !ok || strings.TrimSpace(lens) != "" {
			return false
		}
	}
	rawFindings, hasFindings := m["findings"]
	if !hasFindings {
		if requireFindings {
			return false
		}
	} else if rawFindings != nil {
		findings, ok := rawFindings.([]any)
		if !ok || len(findings) != 0 {
			return false
		}
	}
	if rawEv, hasEv := m["evidence"]; hasEv && rawEv != nil {
		ev, ok := rawEv.([]any)
		if !ok || len(ev) != 0 {
			return false
		}
	}
	return true
}

func isUnlabelledEmptyLensMap(val any) bool {
	m, ok := val.(map[string]any)
	if !ok {
		return false
	}
	return isUnlabelledEmptyLensFields(m, false)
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
		if !ok || !isUnlabelledEmptyLensFields(lr, false) {
			return false
		}
	}
	return true
}

func isUnlabelledEmptyDraftStub(val any) bool {
	if m, ok := val.(map[string]any); ok {
		if _, hasRR := m["review_result"]; hasRR {
			return isWrappedEmptyReviewResultDraft(m)
		}
	}
	return isUnlabelledEmptyLensMap(val)
}

func isCompleteLensMap(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	for k := range m {
		if k != "lens" && k != "findings" && k != "evidence" {
			return false
		}
	}
	lens, ok := m["lens"].(string)
	if !ok || strings.TrimSpace(lens) == "" {
		return false
	}
	findings, ok := m["findings"].([]any)
	if !ok {
		return false
	}
	if len(findings) > 0 {
		return true
	}
	ev, ok := m["evidence"].([]any)
	return ok && len(ev) > 0
}

func isCompleteLensCandidate(val any) bool {
	if lr, ok := extractSingleLensResultValue(val); ok {
		return isCompleteLensMap(lr)
	}
	m, ok := val.(map[string]any)
	return ok && isCompleteLensMap(m)
}

// resolveTrailingValidLensCandidate accepts a multi-object payload only when every
// leading object is an unlabelled empty draft stub (empty lens, 0 findings, 0 evidence)
// and the final object is a complete lens candidate.
func resolveTrailingValidLensCandidate(candidates [][]byte) ([]byte, bool) {
	if len(candidates) < 2 {
		return nil, false
	}
	vals := make([]any, len(candidates))
	for i, c := range candidates {
		v, ok := decodeLensCandidateValue(c)
		if !ok {
			return nil, false
		}
		vals[i] = v
	}
	last := len(vals) - 1
	if !isCompleteLensCandidate(vals[last]) {
		return nil, false
	}
	for _, v := range vals[:last] {
		if !isUnlabelledEmptyDraftStub(v) {
			return nil, false
		}
	}
	return candidates[last], true
}

// resolveTrailingCanonicalEnvelopeCandidate accepts candidates[last] only when:
//  1. candidates[last] decodes as a complete canonical review_result envelope with a non-empty lens name.
//  2. Every leading candidate is a JSON object lacking both review_result and inspection keys,
//     with optional findings/evidence fields typed as arrays (or null).
//  3. No leading candidate declares a different non-empty lens (case-insensitive trim) than candidates[last].
//  4. No leading draft declares non-empty findings when the trailing canonical envelope is clean (0 findings),
//     preventing silent dropping of draft findings.
func resolveTrailingCanonicalEnvelopeCandidate(candidates [][]byte) ([]byte, bool) {
	if len(candidates) < 2 {
		return nil, false
	}
	vals := make([]any, len(candidates))
	for i, c := range candidates {
		v, ok := decodeLensCandidateValue(c)
		if !ok {
			return nil, false
		}
		vals[i] = v
	}
	last := len(vals) - 1
	lastLR, ok := extractSingleLensResultValue(vals[last])
	if !ok || !isCompleteLensMap(lastLR) {
		return nil, false
	}
	lastLensRaw, ok := lastLR["lens"].(string)
	if !ok {
		return nil, false
	}
	lastLens := strings.TrimSpace(lastLensRaw)
	if lastLens == "" {
		return nil, false
	}
	lastFindings, _ := lastLR["findings"].([]any)

	for _, v := range vals[:last] {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if _, hasRR := m["review_result"]; hasRR {
			return nil, false
		}
		if _, hasInsp := m["inspection"]; hasInsp {
			return nil, false
		}
		if rawLens, hasLens := m["lens"]; hasLens && rawLens != nil {
			lensStr, ok := rawLens.(string)
			if !ok {
				return nil, false
			}
			if trimmed := strings.TrimSpace(lensStr); trimmed != "" && !strings.EqualFold(trimmed, lastLens) {
				return nil, false
			}
		}
		if rawFindings, hasFindings := m["findings"]; hasFindings && rawFindings != nil {
			draftFindings, ok := rawFindings.([]any)
			if !ok {
				return nil, false
			}
			if len(draftFindings) > 0 && len(lastFindings) == 0 {
				return nil, false
			}
		}
		if rawEv, hasEv := m["evidence"]; hasEv && rawEv != nil {
			if _, ok := rawEv.([]any); !ok {
				return nil, false
			}
		}
	}
	return candidates[last], true
}

func normalizeUnwrappedCompactV2(expectedLens string, extracted []byte, top map[string]json.RawMessage) ([]byte, error) {
	_, hasReviewResult := top["review_result"]
	_, hasInspection := top["inspection"]
	if hasReviewResult || hasInspection {
		return extracted, nil
	}
	rawFindings, hasFindings := top["findings"]
	if !hasFindings {
		return nil, fmt.Errorf("lens payload missing review_result, inspection, or findings")
	}
	trimmedFindings := bytes.TrimSpace(rawFindings)
	if len(trimmedFindings) == 0 || trimmedFindings[0] != '[' {
		return nil, fmt.Errorf("unwrapped lens payload findings must be a JSON array")
	}

	var lensRaw json.RawMessage
	if rl, hasLens := top["lens"]; hasLens {
		var ls string
		if err := json.Unmarshal(rl, &ls); err != nil {
			return nil, fmt.Errorf("unwrapped lens payload invalid lens field: %w", err)
		}
		lensRaw = bytes.TrimSpace(rl)
	} else {
		b, err := json.Marshal(expectedLens)
		if err != nil {
			return nil, err
		}
		lensRaw = b
	}

	evRaw := json.RawMessage("[]")
	if re, hasEv := top["evidence"]; hasEv {
		trimmedEv := bytes.TrimSpace(re)
		if len(trimmedEv) > 0 && string(trimmedEv) != "null" {
			if trimmedEv[0] != '[' {
				return nil, fmt.Errorf("unwrapped lens payload evidence must be a JSON array")
			}
			evRaw = trimmedEv
		}
	}

	type rawLensResult struct {
		Lens     json.RawMessage `json:"lens"`
		Findings json.RawMessage `json:"findings"`
		Evidence json.RawMessage `json:"evidence"`
	}
	type rawCompactV2Envelope struct {
		ReviewResult struct {
			LensResults []rawLensResult `json:"lens_results"`
		} `json:"review_result"`
	}
	var env rawCompactV2Envelope
	env.ReviewResult.LensResults = []rawLensResult{
		{
			Lens:     lensRaw,
			Findings: trimmedFindings,
			Evidence: evRaw,
		},
	}
	normalized, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	return normalized, nil
}

func copySortedUniquePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		t := strings.TrimSpace(p)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func validateFindings(findings []LensFinding) error {
	for i, f := range findings {
		if strings.TrimSpace(f.Location) == "" || strings.TrimSpace(f.Claim) == "" {
			return fmt.Errorf("finding %d missing location or claim", i)
		}
		if strings.HasPrefix(f.Location, "candidate-created-path:") && !isValidProofRef(f.Location) {
			return fmt.Errorf("finding %d invalid location %q", i, f.Location)
		}
		if !validSeverities[f.Severity] {
			return fmt.Errorf("finding %d invalid severity %q", i, f.Severity)
		}
		if !validEvidenceClasses[f.EvidenceClass] {
			return fmt.Errorf("finding %d invalid evidence_class %q", i, f.EvidenceClass)
		}
		if !validDispositions[f.CausalDisposition] {
			return fmt.Errorf("finding %d invalid causal_disposition %q", i, f.CausalDisposition)
		}
		if len(f.ProofRefs) == 0 {
			return fmt.Errorf("finding %d missing proof_refs", i)
		}
		for _, pr := range f.ProofRefs {
			if !isValidProofRef(pr) {
				return fmt.Errorf("finding %d invalid proof_ref %q", i, pr)
			}
		}
	}
	return nil
}

// ValidateCompactV2 validates one reviewer lens output against the gentle-shell compact-v2 contract.
func ValidateCompactV2(expectedLens string, raw []byte) (LensResult, error) {
	extracted, err := extractLensPayloadObject(raw)
	if err != nil {
		return LensResult{}, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(extracted, &top); err != nil {
		return LensResult{}, fmt.Errorf("malformed compact-v2 JSON: %w", err)
	}
	normalized, err := normalizeUnwrappedCompactV2(expectedLens, extracted, top)
	if err != nil {
		return LensResult{}, err
	}

	var env CompactV2Envelope
	if err := json.Unmarshal(normalized, &env); err != nil {
		return LensResult{}, fmt.Errorf("malformed compact-v2 JSON: %w", err)
	}
	if len(env.ReviewResult.LensResults) != 1 {
		return LensResult{}, fmt.Errorf("expected exactly 1 lens_results entry, got %d", len(env.ReviewResult.LensResults))
	}
	lr := env.ReviewResult.LensResults[0]
	if lr.Lens != expectedLens {
		return LensResult{}, fmt.Errorf("lens mismatch: expected %q, got %q", expectedLens, lr.Lens)
	}
	if len(lr.Findings) == 0 && len(lr.Evidence) == 0 {
		return LensResult{}, fmt.Errorf("clean lens result must include non-empty evidence array")
	}
	if err := validateFindings(lr.Findings); err != nil {
		return LensResult{}, err
	}
	return lr, nil
}

func isValidProofRef(ref string) bool {
	if ref == "" || strings.Contains(ref, ",") {
		return false
	}
	for _, r := range ref {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	if strings.HasPrefix(ref, "candidate-created-path:") {
		rem := strings.TrimPrefix(ref, "candidate-created-path:")
		if rem == "" {
			return false
		}
		if idx := strings.LastIndex(rem, ":"); idx >= 0 {
			return isValidRepoRelProofPath(rem[:idx]) && isValidProofLineOrRange(rem[idx+1:])
		}
		return isValidRepoRelProofPath(rem)
	}
	for _, prefix := range legacyProofPrefixes {
		if strings.HasPrefix(ref, prefix) {
			return len(ref) > len(prefix)
		}
	}
	idx := strings.LastIndex(ref, ":")
	if idx <= 0 {
		return false
	}
	return isValidRepoRelProofPath(ref[:idx]) && isValidProofLineOrRange(ref[idx+1:])
}

func isValidRepoRelProofPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.ContainsAny(p, `\:`) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func parsePositiveBase10Line(s string) (int, bool) {
	if s == "" || s[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

func isValidProofLineOrRange(s string) bool {
	if s == "" {
		return false
	}
	parts := strings.Split(s, "-")
	switch len(parts) {
	case 1:
		_, ok := parsePositiveBase10Line(parts[0])
		return ok
	case 2:
		start, ok1 := parsePositiveBase10Line(parts[0])
		end, ok2 := parsePositiveBase10Line(parts[1])
		return ok1 && ok2 && start <= end
	default:
		return false
	}
}

// RecordRole submits a refuter / targeted-validator provider role result for
// a frozen gentle-ai lineage. role accepts refuter, targeted-validator,
// review-refuter, or review-validator. Native backend fails closed: role
// slots only exist in gentle-ai authority.
func RecordRole(cwd, lineageID, role string, raw []byte) (*Receipt, error) {
	return RecordRoleWithRequestHash(cwd, lineageID, role, "", raw)
}

// RecordRoleWithRequestHash is RecordRole with an explicit targeted-validator
// request hash (from CLI --request-hash or the provider collect binding).
func RecordRoleWithRequestHash(cwd, lineageID, role, requestHash string, raw []byte) (*Receipt, error) {
	cwd = resolveCWD(cwd)
	// Validate the lineage before any session/status/provider lookup so an
	// option-like or path-bearing ID can never reach gentle-ai.
	if err := validateGentleAILineageID(lineageID); err != nil {
		return nil, err
	}
	canonical, err := normalizeRoleSlot(role)
	if err != nil {
		return nil, err
	}
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return nil, err
	}
	if !useGentleAI {
		return nil, fmt.Errorf("rdd record role slot %q is only supported by the gentle-ai backend (effective backend: %s); native receipts have no refuter/targeted-validator slots", canonical, be.Effective)
	}
	// The submission binding (target/revision/repository-context/request-hash)
	// comes from fresh provider status — never invented. Fall back to the
	// local session mirror only when status publishes no collect slot.
	target, expectedRevision, repoCtx := "", "", ""
	if sess, _, sErr := loadGentleAISession(cwd, lineageID); sErr == nil {
		target, expectedRevision, repoCtx = sess.TargetIdentity, sess.Revision, sess.RepositoryContext
	}
	if stResp, stErr := queryGentleAIStatusSurface(be.Binary, cwd, lineageID); stErr == nil {
		_, _, _, slots := statusSurface(stResp)
		for _, s := range slots {
			if s.Role != canonical {
				continue
			}
			if v := s.Binding["target"]; strings.TrimSpace(v) != "" {
				target = v
			}
			if v := s.Binding["expected-revision"]; strings.TrimSpace(v) != "" {
				expectedRevision = v
			}
			if v := s.Binding["repository-context"]; strings.TrimSpace(v) != "" {
				repoCtx = v
			}
			if v := s.Binding["request-hash"]; strings.TrimSpace(v) != "" && strings.TrimSpace(requestHash) == "" {
				requestHash = v
			}
			break
		}
	}
	if strings.TrimSpace(target) == "" || strings.TrimSpace(expectedRevision) == "" {
		return nil, fmt.Errorf("rdd record role slot %q requires a provider-issued capture binding (target/expected-revision) from gentle-ai status or the frozen session for lineage %s; refusing to invent one", canonical, lineageID)
	}
	return gentleAIRecordRole(be.Binary, cwd, lineageID, canonical, target, expectedRevision, repoCtx, requestHash, raw)
}

// RecordLens validates and attaches a lens output to a frozen receipt and recomputes lineage status.
func RecordLens(cwd, lineageID, lens string, raw []byte) (*Receipt, error) {
	cwd = resolveCWD(cwd)
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return nil, err
	}
	if useGentleAI {
		return gentleAIRecordLens(be.Binary, cwd, lineageID, lens, raw)
	}
	if err := validateLineageID(lineageID); err != nil {
		return nil, err
	}
	rec, _, err := loadReceipt(cwd, lineageID)
	if err != nil {
		return nil, err
	}
	if rec.Status == "acknowledged" {
		return nil, fmt.Errorf("lineage %s is already acknowledged and burned", lineageID)
	}
	if rec.Status != "frozen" {
		return nil, fmt.Errorf("lineage %s cannot accept new lens results in status %q (must be frozen; freeze a new candidate after remediation)", lineageID, rec.Status)
	}
	inScope := false
	for _, l := range rec.Lenses {
		if l == lens {
			inScope = true
			break
		}
	}
	if !inScope {
		return nil, fmt.Errorf("lens %q was not frozen in lineage %s", lens, lineageID)
	}
	if _, exists := rec.RecordedLenses[lens]; exists {
		return nil, fmt.Errorf("lens %q was already recorded for lineage %s and cannot be overwritten", lens, lineageID)
	}

	lr, err := ValidateCompactV2(lens, raw)
	if err != nil {
		return nil, err
	}
	rec.RecordedLenses[lens] = lr

	// Recompute status once all frozen lenses are recorded
	if len(rec.RecordedLenses) == len(rec.Lenses) {
		hasCorrection := false
		hasEscalation := false
		for _, l := range rec.Lenses {
			for _, f := range rec.RecordedLenses[l].Findings {
				if f.Severity != "BLOCKER" && f.Severity != "CRITICAL" {
					continue
				}
				switch f.CausalDisposition {
				case "introduced", "behavior-activated", "worsened":
					if f.EvidenceClass == "insufficient" {
						hasEscalation = true
					} else {
						hasCorrection = true
					}
				case "unknown":
					hasEscalation = true
				case "pre-existing", "base-only":
					// Follow-up only, never blocks candidate
				}
			}
		}
		switch {
		case hasEscalation:
			rec.Status = "escalated"
		case hasCorrection:
			rec.Status = "correction_required"
		default:
			rec.Status = "approved"
		}
	}

	if _, err := saveReceiptWithFallback(cwd, lineageID, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// Acknowledge burns an approved receipt after verifying the candidate diff has not drifted,
// and advances the reviewed boundary for the current branch when reviewing committed changes.
func Acknowledge(cwd, lineageID string) (*Receipt, error) {
	cwd = resolveCWD(cwd)
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return nil, err
	}
	if useGentleAI {
		return gentleAIAcknowledge(be.Binary, cwd, lineageID)
	}
	if err := validateLineageID(lineageID); err != nil {
		return nil, err
	}
	rec, _, err := loadReceipt(cwd, lineageID)
	if err != nil {
		return nil, err
	}
	if rec.Status == "acknowledged" {
		return nil, fmt.Errorf("lineage %s was already acknowledged (burned authority cannot be reused)", lineageID)
	}
	if rec.Status != "approved" {
		return nil, fmt.Errorf("lineage %s cannot be acknowledged in status %q (must be approved)", lineageID, rec.Status)
	}
	headSHA, _, _, _, currentHash, err := computeCandidateSnapshot(cwd, rec.BaseRef, rec.CommittedOnly)
	if err != nil {
		return nil, err
	}
	if headSHA != rec.HeadSHA || currentHash != rec.CandidateSHA256 {
		return nil, fmt.Errorf("candidate drift detected: frozen (%s / %s) != current (%s / %s)",
			rec.HeadSHA, rec.CandidateSHA256[:12], headSHA, currentHash[:12])
	}

	var branchToUpdate string
	var bState *BoundaryState
	if rec.CommittedOnly {
		if branch, bErr := gitutil.RunGit(cwd, "symbolic-ref", "-q", "--short", "HEAD"); bErr == nil && branch != "" {
			loaded, lErr := LoadBoundary(cwd)
			if lErr != nil {
				return nil, fmt.Errorf("load reviewed boundary: %w", lErr)
			}
			branchToUpdate = branch
			bState = loaded
		}
	}

	rec.Status = "acknowledged"
	rec.AcknowledgedAt = time.Now().UTC().Format(time.RFC3339)
	if _, err := saveReceiptWithFallback(cwd, lineageID, rec); err != nil {
		return nil, err
	}

	if branchToUpdate != "" && bState != nil {
		bState.Branches[branchToUpdate] = rec.HeadSHA
		if sErr := SaveBoundary(cwd, bState); sErr != nil {
			return nil, fmt.Errorf("save reviewed boundary: %w", sErr)
		}
	}
	rec.StaleHeadWarning = staleHeadWarningForReceipt(cwd, rec)
	return rec, nil
}

func staleHeadWarningForReceipt(cwd string, rec *Receipt) string {
	if rec == nil || strings.TrimSpace(rec.HeadSHA) == "" {
		return ""
	}
	curHead, err := gitutil.RunGit(cwd, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	curHead = strings.TrimSpace(curHead)
	recHead := strings.TrimSpace(rec.HeadSHA)
	if curHead == "" || strings.EqualFold(curHead, recHead) {
		return ""
	}
	return fmt.Sprintf("HEAD (%s) has advanced past acknowledged receipt head (%s); newer commits remain unreviewed — run rdd assess before delivery.", shortRef(curHead), shortRef(recHead))
}

// ForecastStep mirrors one gentle-ai review-status forecast step
// (gentle-ai.review-integration.status/v9 `forecast.steps[]`).
type ForecastStep struct {
	Step        int    `json:"step"`
	Kind        string `json:"kind"`
	ReasonCode  string `json:"reason_code"`
	Description string `json:"description,omitempty"`
}

// Forecast mirrors the protocol forecast carried by gentle-ai review status:
// horizon/steps on the v9 wire, plus the legacy action/reason_code head some
// older envelopes still publish. Every field is omitempty so pre-S3 consumers
// see no change when the provider sends none of it.
type Forecast struct {
	Horizon    string         `json:"horizon,omitempty"`
	Steps      []ForecastStep `json:"steps,omitempty"`
	Action     string         `json:"action,omitempty"`
	ReasonCode string         `json:"reason_code,omitempty"`
}

// Visible returns f unchanged when it already carries steps or a legacy head;
// otherwise it synthesizes the legacy head fields from the first step so
// either wire shape surfaces uniformly.
func (f *Forecast) Visible() *Forecast {
	if f == nil {
		return nil
	}
	if f.Action == "" && f.ReasonCode == "" && len(f.Steps) > 0 {
		out := *f
		out.Action = f.Steps[0].Kind
		out.ReasonCode = f.Steps[0].ReasonCode
		return &out
	}
	return f
}

// IsEmpty reports whether the forecast carries no horizon, steps, or legacy head.
func (f *Forecast) IsEmpty() bool {
	if f == nil {
		return true
	}
	return f.Horizon == "" && len(f.Steps) == 0 && f.Action == "" && f.ReasonCode == ""
}

// StopContinuation mirrors a typed stop continuation (currently the
// managed_assets_outdated `gentle-ai sync` invocation, gentle-pi#627).
type StopContinuation struct {
	Operation   string   `json:"operation,omitempty"`
	Command     string   `json:"command,omitempty"`
	Agent       string   `json:"agent,omitempty"`
	StaleAssets []string `json:"stale_assets,omitempty"`
}

// CostForecast mirrors the host-relay cost forecast gentle-pi publishes before
// a model run (transport/model_runs plus lenses or roles). gentle-ai itself
// publishes the protocol forecast above; this shape is surfaced verbatim when
// a provider or host payload carries one.
type CostForecast struct {
	Transport string   `json:"transport,omitempty"`
	ModelRuns int      `json:"model_runs,omitempty"`
	Lenses    []string `json:"lenses,omitempty"`
	Roles     []string `json:"roles,omitempty"`
}

// IsEmpty reports whether no forecast field was populated.
func (c *CostForecast) IsEmpty() bool {
	if c == nil {
		return true
	}
	return c.Transport == "" && c.ModelRuns == 0 && len(c.Lenses) == 0 && len(c.Roles) == 0
}

// PendingSlot is one host-mediated capture slot (refuter / targeted-validator)
// offered by the provider's collect transition. Binding carries the exact
// opaque arguments the provider issued for it; Role/Lens are the normalized
// routing key (`refuter` or `targeted-validator`, with Lens aliasing Role for
// consumers that key on lens).
type PendingSlot struct {
	Name             string             `json:"name,omitempty"`
	Role             string             `json:"role"`
	Lens             string             `json:"lens"`
	CaptureOperation string             `json:"capture_operation"`
	Schema           string             `json:"schema,omitempty"`
	Binding          map[string]string  `json:"binding,omitempty"`
	Submission       *CaptureSubmission `json:"submission,omitempty"`
}

// CaptureSubmission mirrors the provider-issued submission descriptor on a
// host-mediated collect input (operation token + argument tokens + values).
type CaptureSubmission struct {
	OperationToken string                   `json:"operation_token"`
	ArgumentTokens []string                 `json:"argument_tokens"`
	Values         []CaptureSubmissionValue `json:"values,omitempty"`
}

// CaptureSubmissionValue is one {{value}} substitution row in a submission.
type CaptureSubmissionValue struct {
	Slot                 string `json:"slot"`
	Domain               string `json:"domain,omitempty"`
	Schema               string `json:"schema,omitempty"`
	SubstitutionLocation int    `json:"substitution_location"`
}

// StatusReport summarizes current RDD mode, branch reviewed boundary, and receipts.
type StatusReport struct {
	Backend          string            `json:"backend,omitempty"`
	BackendState     *RDDBackendState  `json:"backend_state,omitempty"`
	Mode             RDDModeState      `json:"mode"`
	Branch           string            `json:"branch,omitempty"`
	ReviewedBoundary string            `json:"reviewed_boundary,omitempty"`
	LatestReceipt    *Receipt          `json:"latest_receipt,omitempty"`
	Receipts         []Receipt         `json:"receipts"`
	Forecast         *Forecast         `json:"forecast,omitempty"`
	StopReason       string            `json:"stop_reason,omitempty"`
	StopContinuation *StopContinuation `json:"stop_continuation,omitempty"`
	StopDetail       string            `json:"stop_detail,omitempty"`
	CostForecast     *CostForecast     `json:"cost_forecast,omitempty"`
	PendingSlots     []PendingSlot     `json:"pending_slots,omitempty"`
}

func loadAllReceipts(cwd string) []Receipt {
	type receiptEntry struct {
		rec   Receipt
		mtime int64
	}
	seen := map[string]receiptEntry{}
	dirs := []string{}
	if rdir, err := receiptsDir(cwd); err == nil {
		dirs = append(dirs, rdir)
	}
	dirs = append(dirs, fallbackReceiptsDir(cwd))

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			fullPath := filepath.Join(dir, e.Name())
			data, err := os.ReadFile(fullPath)
			if err != nil {
				continue
			}
			var rec Receipt
			if err := json.Unmarshal(data, &rec); err != nil || validateLineageID(rec.LineageID) != nil {
				continue
			}
			if rec.RecordedLenses == nil {
				rec.RecordedLenses = map[string]LensResult{}
			}
			var modTime int64
			if info, iErr := os.Stat(fullPath); iErr == nil {
				modTime = info.ModTime().UnixNano()
			}
			prev, exists := seen[rec.LineageID]
			if !exists {
				seen[rec.LineageID] = receiptEntry{rec: rec, mtime: modTime}
				continue
			}
			prevCopy := prev.rec
			if isFresherReceipt(&rec, modTime, &prevCopy, prev.mtime) {
				seen[rec.LineageID] = receiptEntry{rec: rec, mtime: modTime}
			}
		}
	}

	out := make([]Receipt, 0, len(seen))
	for _, entry := range seen {
		out = append(out, entry.rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].LineageID > out[j].LineageID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

// Status returns read-only RDD state for a repository (optionally scoped to one lineage).
func Status(cwd, lineageID string) (*StatusReport, error) {
	cwd = resolveCWD(cwd)
	bs, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return nil, err
	}
	if useGentleAI {
		return gentleAIStatus(bs.Binary, cwd, lineageID)
	}
	rep := &StatusReport{
		Backend:      BackendNative,
		BackendState: &bs,
		Mode:         resolveNativeMode(cwd),
		Receipts:     []Receipt{},
	}
	if branch, err := gitutil.RunGit(cwd, "symbolic-ref", "-q", "--short", "HEAD"); err == nil && branch != "" {
		rep.Branch = branch
		if bState, bErr := LoadBoundary(cwd); bErr == nil {
			rep.ReviewedBoundary = bState.Branches[branch]
		}
	}
	if strings.TrimSpace(lineageID) != "" {
		rec, _, err := loadReceipt(cwd, strings.TrimSpace(lineageID))
		if err != nil {
			return nil, err
		}
		rep.Receipts = []Receipt{*rec}
		rep.LatestReceipt = rec
		return rep, nil
	}
	all := loadAllReceipts(cwd)
	rep.Receipts = all
	if len(all) > 0 {
		latest := all[0]
		rep.LatestReceipt = &latest
	}
	return rep, nil
}

const (
	statuslineModeCacheTTL      = 15 * time.Second
	maxStatuslineModeCacheBytes = 16 * 1024
	fastStatusTimeout           = 400 * time.Millisecond
)

var statuslineModeCacheMu sync.Mutex

type statuslineModeCacheEntry struct {
	Mode         string           `json:"mode"`
	Source       string           `json:"source,omitempty"`
	CheckedAt    time.Time        `json:"checked_at"`
	ConfigMtimes map[string]int64 `json:"config_mtimes,omitempty"`
}

func sanitizeFastStatus(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func statuslineRepoHash(cwd string) string {
	key := resolveCWD(cwd)
	if gdir, err := RepoGitDir(key); err == nil && gdir != "" {
		key = gdir
	}
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	if eval, err := filepath.EvalSymlinks(key); err == nil {
		key = eval
	}
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:12])
}

func statuslineModeCachePath(cwd string) string {
	return filepath.Join(profiles.GlobalStateDir(), fmt.Sprintf("statusline-rdd-mode-%s.json", statuslineRepoHash(cwd)))
}

func statuslineModeWatchPaths(cwd string) []string {
	paths := []string{
		globalModePath(),
		globalBackendPath(),
	}
	if commonDir, err := RepoGitCommonDir(cwd); err == nil && commonDir != "" {
		paths = append(paths, filepath.Join(commonDir, "gentle-odd", "rdd-backend.json"))
	}
	if gitDir, err := RepoGitDir(cwd); err == nil && gitDir != "" {
		paths = append(paths, filepath.Join(gitDir, "gentle-odd", "rdd-mode.json"))
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		paths = append(paths, filepath.Join(home, ".gentle-ai", "state.json"))
	}
	return paths
}

func snapshotConfigMtimes(paths []string) map[string]int64 {
	mtimes := make(map[string]int64, len(paths))
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil {
			mtimes[p] = info.ModTime().UnixNano()
		} else {
			mtimes[p] = 0
		}
	}
	return mtimes
}

func readStatuslineModeCache(cachePath string, currentMtimes map[string]int64, now time.Time) (mode string, fresh bool, staleMode string) {
	data, err := readBoundedRegularFile(cachePath, maxStatuslineModeCacheBytes)
	if err != nil {
		return "", false, ""
	}
	var entry statuslineModeCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return "", false, ""
	}
	if entry.Mode != "on" && entry.Mode != "off" {
		return "", false, ""
	}
	staleMode = entry.Mode

	age := now.Sub(entry.CheckedAt)
	if age < 0 || age >= statuslineModeCacheTTL {
		return "", false, staleMode
	}

	checkedNano := entry.CheckedAt.UnixNano()
	for p, currMtime := range currentMtimes {
		if currMtime > 0 && currMtime > checkedNano {
			return "", false, staleMode
		}
		if entry.ConfigMtimes != nil {
			if prevMtime, ok := entry.ConfigMtimes[p]; !ok || prevMtime != currMtime {
				return "", false, staleMode
			}
		}
	}
	for p, prevMtime := range entry.ConfigMtimes {
		if currMtime, ok := currentMtimes[p]; !ok || currMtime != prevMtime {
			return "", false, staleMode
		}
	}

	return entry.Mode, true, staleMode
}

func resolveFastGentleAIMode(bin, cwd string, allowSubprocess bool) string {
	cachePath := statuslineModeCachePath(cwd)
	mtimes := snapshotConfigMtimes(statuslineModeWatchPaths(cwd))

	statuslineModeCacheMu.Lock()
	cachedMode, fresh, staleMode := readStatuslineModeCache(cachePath, mtimes, time.Now())
	statuslineModeCacheMu.Unlock()
	if fresh {
		return cachedMode
	}

	if allowSubprocess && strings.TrimSpace(bin) != "" {
		res, err := gentleAIResolveModeWithTimeout(bin, cwd, fastStatusTimeout)
		if err == nil && (res.Mode == "on" || res.Mode == "off") {
			entry := statuslineModeCacheEntry{
				Mode:         res.Mode,
				Source:       res.Source,
				CheckedAt:    time.Now().UTC(),
				ConfigMtimes: mtimes,
			}
			statuslineModeCacheMu.Lock()
			_ = writePrivateJSON(cachePath, entry)
			statuslineModeCacheMu.Unlock()
			return res.Mode
		}
	}

	if staleMode == "on" || staleMode == "off" {
		return staleMode
	}
	if m := sanitizeFastStatus(resolveNativeMode(cwd).Mode); m != "" {
		return m
	}
	return "on"
}

func isHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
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

func isSafeGitRefPath(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") || strings.HasSuffix(ref, "/") || strings.ContainsAny(ref, "\\\x00\r\n") {
		return false
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func readLooseGitRefSHA(dir, ref string) string {
	if dir == "" || !isSafeGitRefPath(ref) {
		return ""
	}
	data, err := readBoundedRegularFile(filepath.Join(dir, filepath.FromSlash(ref)), 4096)
	if err != nil {
		return ""
	}
	sha := strings.TrimSpace(string(data))
	if isHexSHA(sha) {
		return strings.ToLower(sha)
	}
	return ""
}

func readPackedGitRefSHA(commonDir, ref string) string {
	if commonDir == "" || !isSafeGitRefPath(ref) {
		return ""
	}
	p := filepath.Join(commonDir, "packed-refs")
	linfo, err := os.Lstat(p)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	if finfo, err := f.Stat(); err != nil || !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		return ""
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 64*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		sha, name, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if name == ref && isHexSHA(sha) {
			return strings.ToLower(sha)
		}
	}
	return ""
}

// ReadGitHeadSHA resolves the current git HEAD SHA quickly in pure Go,
// supporting loose refs, packed-refs, detached HEAD, and linked worktrees
// with a `git rev-parse HEAD` fallback. Returns "" outside git repositories
// or on an unborn HEAD.
func ReadGitHeadSHA(cwd string) string {
	return readGitHeadSHA(cwd)
}

func readGitHeadSHA(cwd string) string {
	if paths, ok := gitutil.ResolveRepoPaths(cwd); ok && paths.GitDir != "" {
		if raw, err := readBoundedRegularFile(filepath.Join(paths.GitDir, "HEAD"), 4096); err == nil {
			head := strings.TrimSpace(string(raw))
			if isHexSHA(head) {
				return strings.ToLower(head)
			}
			if strings.HasPrefix(head, "ref: ") {
				ref := strings.TrimSpace(strings.TrimPrefix(head, "ref: "))
				if sha := readLooseGitRefSHA(paths.GitDir, ref); sha != "" {
					return sha
				}
				if paths.CommonDir != "" && paths.CommonDir != paths.GitDir {
					if sha := readLooseGitRefSHA(paths.CommonDir, ref); sha != "" {
						return sha
					}
				}
				if sha := readPackedGitRefSHA(paths.CommonDir, ref); sha != "" {
					return sha
				}
			}
		}
	}
	curHead, err := gitutil.RunGit(cwd, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	curHead = strings.TrimSpace(curHead)
	if isHexSHA(curHead) {
		return strings.ToLower(curHead)
	}
	return ""
}

func applyHeadDriftStatus(cwd, status, headSHA string) string {
	status = sanitizeFastStatus(status)
	if status != "acknowledged" && status != "approved" {
		return status
	}
	recHead := strings.TrimSpace(headSHA)
	if recHead == "" {
		return status
	}
	curHead := readGitHeadSHA(cwd)
	if curHead == "" {
		return status
	}
	if !strings.EqualFold(curHead, recHead) {
		return "stale"
	}
	return status
}

func latestGentleAISessionStatus(cwd string) string {
	sessions := loadAllGentleAISessions(cwd)
	if len(sessions) == 0 {
		return ""
	}
	return applyHeadDriftStatus(cwd, sessions[0].Status, sessions[0].HeadSHA)
}

func fastGentleAIStatus(cwd, bin string, allowSubprocess bool) string {
	mode := resolveFastGentleAIMode(bin, cwd, allowSubprocess)
	if mode == "off" {
		return "off"
	}
	if st := latestGentleAISessionStatus(cwd); st != "" {
		return st
	}
	if mode != "" {
		return mode
	}
	return "on"
}

// FastStatus returns a fast statusline summary ("off", latest receipt/session status,
// or "on") without spawning `gentle-ai review status`.
func FastStatus(cwd string) string {
	cwd = resolveCWD(cwd)
	be, useGentleAI, err := resolveEffectiveBackendWithProbeTimeout(cwd, fastStatusTimeout)
	if err != nil {
		if be.Effective != BackendGentleAI {
			if m := sanitizeFastStatus(resolveNativeMode(cwd).Mode); m != "" {
				return m
			}
			return "on"
		}
		return fastGentleAIStatus(cwd, "", false)
	}

	if !useGentleAI {
		mode := sanitizeFastStatus(resolveNativeMode(cwd).Mode)
		if mode == "off" {
			return "off"
		}
		if all := loadAllReceipts(cwd); len(all) > 0 {
			if st := applyHeadDriftStatus(cwd, all[0].Status, all[0].HeadSHA); st != "" {
				return st
			}
		}
		if mode != "" {
			return mode
		}
		return "on"
	}

	return fastGentleAIStatus(cwd, be.Binary, true)
}

func parseFlagSet(fs *flag.FlagSet, args []string) (bool, error) {
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return true, nil
	}
	return false, err
}

// RunCLI handles `gentle-odd rdd ...` subcommands.
func RunCLI(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: gentle-odd rdd <mode|backend|status|assess|freeze|record-lens|ack|recover|reset|abandon>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "-h", "--help", "help":
		fmt.Println("usage: gentle-odd rdd <mode|backend|status|assess|freeze|record-lens|ack|recover|reset|abandon> [flags]")
		fmt.Println("  rdd recover  --cwd <dir> --lineage <id> --successor-lineage <id> --actor <who> --reason <why> --confirm [--expected-predecessor-revision <rev>] [--disposition <scope_changed|invalidated|escalated>] [--base-ref <ref> --committed-only]")
		fmt.Println("  rdd reset    --cwd <dir> --lineage <id> --actor <who> --reason <why> --confirm   (routes to gentle-ai review reclaim; native backend fails closed)")
		fmt.Println("  rdd abandon  --cwd <dir> --lineage <id> --actor <who> --reason <operator_disposition|retired_schema> --confirm [--expected-revision <rev>] [--snapshot-identity <id>] [--captured-lens-results <csv>] [--findings-present]")
		return nil

	case "recover", "reset", "abandon":
		return runMaintenanceCLI(sub, rest)

	case "backend":
		return runBackendCLI(rest)

	case "mode":
		if len(rest) > 0 && (rest[0] == "-h" || rest[0] == "--help" || rest[0] == "help") {
			fmt.Println("usage: gentle-odd rdd mode <status|enable|disable> [--scope global|repo] [--cwd <dir>] [--pretty|--json]")
			return nil
		}
		if len(rest) == 0 || rest[0] == "status" {
			fs := flag.NewFlagSet("rdd mode status", flag.ContinueOnError)
			cwd := fs.String("cwd", "", "repository directory")
			prettyFlag := cliout.RegisterOutputFlags(fs)
			if len(rest) > 0 {
				if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
					return err
				}
			}
			pretty, err := cliout.ResolveMode(fs, *prettyFlag)
			if err != nil {
				return err
			}
			state, err := ResolveModeChecked(resolveCWD(*cwd))
			if err != nil {
				return err
			}
			if pretty {
				printRDDMode(state)
				return nil
			}
			return encodeJSON(state)
		}
		if rest[0] == "enable" || rest[0] == "disable" {
			fs := flag.NewFlagSet("rdd mode "+rest[0], flag.ContinueOnError)
			scope := fs.String("scope", "repo", "scope: global or repo")
			cwd := fs.String("cwd", "", "repository directory")
			prettyFlag := cliout.RegisterOutputFlags(fs)
			if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
				return err
			}
			pretty, err := cliout.ResolveMode(fs, *prettyFlag)
			if err != nil {
				return err
			}
			mode := "on"
			if rest[0] == "disable" {
				mode = "off"
			}
			state, err := SetMode(resolveCWD(*cwd), *scope, mode)
			if err != nil {
				return err
			}
			if pretty {
				printRDDMode(state)
				return nil
			}
			return encodeJSON(state)
		}
		return fmt.Errorf("usage: gentle-odd rdd mode <status|enable|disable> [--scope global|repo] [--cwd <dir>] [--pretty|--json]")

	case "status":
		fs := flag.NewFlagSet("rdd status", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		lineage := fs.String("lineage", "", "optional lineage id")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		rep, err := Status(resolveCWD(*cwd), *lineage)
		if err != nil {
			return err
		}
		if pretty {
			printRDDStatus(rep)
			return nil
		}
		return encodeJSON(rep)

	case "assess":
		fs := flag.NewFlagSet("rdd assess", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		baseRef := fs.String("base-ref", "", "base commit/ref")
		committedOnly := fs.Bool("committed-only", false, "assess committed range only")
		escItem := fs.Int("escalate-item", 0, "high-risk item 1-6 to escalate")
		escReason := fs.String("escalate-reason", "", "one-line escalation reason")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		res, err := Assess(AssessOptions{
			Cwd:            resolveCWD(*cwd),
			BaseRef:        *baseRef,
			CommittedOnly:  *committedOnly,
			EscalateItem:   *escItem,
			EscalateReason: *escReason,
		})
		if err != nil {
			return err
		}
		if pretty {
			printRDDAssess(res)
			return nil
		}
		return encodeJSON(res)

	case "freeze":
		fs := flag.NewFlagSet("rdd freeze", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		baseRef := fs.String("base-ref", "", "base commit/ref")
		committedOnly := fs.Bool("committed-only", false, "freeze committed range only")
		lensesCSV := fs.String("lenses", "", "comma-separated 4R lenses")
		reason := fs.String("lenses-reason", "", "reason for selected lenses")
		escItem := fs.Int("escalate-item", 0, "high-risk item 1-6 to escalate")
		escReason := fs.String("escalate-reason", "", "one-line escalation reason")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		var lenses []string
		for _, item := range strings.Split(*lensesCSV, ",") {
			if t := strings.TrimSpace(item); t != "" {
				lenses = append(lenses, t)
			}
		}
		rec, err := FreezeWithEscalation(resolveCWD(*cwd), *baseRef, *committedOnly, lenses, *reason, *escItem, *escReason)
		if err != nil {
			return err
		}
		if pretty {
			printRDDReceipt("Freeze", rec)
			return nil
		}
		return encodeJSON(rec)

	case "record-lens":
		fs := flag.NewFlagSet("rdd record-lens", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		lineage := fs.String("lineage", "", "lineage id")
		lens := fs.String("lens", "", "4R lens name (or role lens: review-refuter|review-validator)")
		role := fs.String("role", "", "provider role slot: refuter|targeted-validator")
		requestHash := fs.String("request-hash", "", "targeted-validator request hash (role slots)")
		inputPath := fs.String("input", "", "path to compact-v2 JSON output file")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(*inputPath)
		if err != nil && *inputPath != "" {
			return err
		}
		if *role != "" && *lens != "" {
			return fmt.Errorf("--role and --lens are mutually exclusive: pass only one of them to record a role slot")
		}
		if *role != "" || isRoleLens(*lens) {
			roleVal := firstNonEmpty(*role, *lens)
			if *lineage == "" || *inputPath == "" {
				return fmt.Errorf("--lineage and --input are required with --role/--lens role slot")
			}
			normalized, nErr := normalizeRoleSlot(roleVal)
			if nErr != nil {
				return nErr
			}
			rec, err := RecordRoleWithRequestHash(resolveCWD(*cwd), *lineage, normalized, *requestHash, raw)
			if err != nil {
				return err
			}
			if pretty {
				printRDDReceipt("Record Lens", rec)
				return nil
			}
			return encodeJSON(rec)
		}
		if *lineage == "" || *lens == "" || *inputPath == "" {
			return fmt.Errorf("--lineage, --lens (or --role), and --input are required")
		}
		rec, err := RecordLens(resolveCWD(*cwd), *lineage, *lens, raw)
		if err != nil {
			return err
		}
		if pretty {
			printRDDReceipt("Record Lens", rec)
			return nil
		}
		return encodeJSON(rec)

	case "ack":
		fs := flag.NewFlagSet("rdd ack", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		lineage := fs.String("lineage", "", "lineage id")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		if *lineage == "" {
			return fmt.Errorf("--lineage is required")
		}
		rec, err := Acknowledge(resolveCWD(*cwd), *lineage)
		if err != nil {
			return err
		}
		if pretty {
			printRDDReceipt("Ack", rec)
			return nil
		}
		return encodeJSON(rec)

	default:
		return fmt.Errorf("unknown rdd subcommand %q", sub)
	}
}

func runMaintenanceCLI(op string, rest []string) error {
	fs := flag.NewFlagSet("rdd "+op, flag.ContinueOnError)
	cwd := fs.String("cwd", "", "repository directory")
	lineage := fs.String("lineage", "", "lineage id")
	actor := fs.String("actor", "", "maintenance actor")
	reason := fs.String("reason", "", "maintenance reason")
	confirm := fs.Bool("confirm", false, "explicit confirmation (required)")
	prettyFlag := cliout.RegisterOutputFlags(fs)
	// Register ONLY flags applicable to this subcommand: inapplicable flags
	// (e.g. --expected-revision on reset) fail closed at parse time instead
	// of being silently ignored.
	var successor, expectedPredRev, disposition, expectedRev, snapshotID, capturedCSV, baseRef *string
	var findingsPresent, committedOnly *bool
	switch op {
	case "recover":
		successor = fs.String("successor-lineage", "", "successor lineage (recover)")
		expectedPredRev = fs.String("expected-predecessor-revision", "", "predecessor revision (recover)")
		disposition = fs.String("disposition", "", "scope_changed|invalidated|escalated (recover; defaults to provider disposition)")
		baseRef = fs.String("base-ref", "", "base ref (recover, requires --committed-only)")
		committedOnly = fs.Bool("committed-only", false, "acknowledge base-ref committed-only scope (recover)")
	case "abandon":
		expectedRev = fs.String("expected-revision", "", "current authority revision (abandon)")
		snapshotID = fs.String("snapshot-identity", "", "snapshot identity (abandon)")
		capturedCSV = fs.String("captured-lens-results", "", "comma-separated discarded captured lens results (abandon)")
		findingsPresent = fs.Bool("findings-present", false, "discarded work contains findings (abandon)")
	case "reset":
	default:
		return fmt.Errorf("unknown rdd maintenance operation %q (use recover, reset, or abandon)", op)
	}
	if helped, err := parseFlagSet(fs, rest); helped || err != nil {
		return err
	}
	pretty, err := cliout.ResolveMode(fs, *prettyFlag)
	if err != nil {
		return err
	}
	strVal := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	boolVal := func(p *bool) bool {
		return p != nil && *p
	}
	var captured []string
	// Reject raw CR/LF/NUL in every CSV item BEFORE TrimSpace: a trailing
	// newline would otherwise be stripped and slip into the abandon
	// authorization envelope as a forged extra line.
	for _, raw := range strings.Split(strVal(capturedCSV), ",") {
		if strings.ContainsAny(raw, "\r\n\x00") {
			return fmt.Errorf("invalid captured-lens-result %q: must not contain CR, LF, or NUL", raw)
		}
		if t := strings.TrimSpace(raw); t != "" {
			captured = append(captured, t)
		}
	}
	opts := MaintenanceOptions{
		Lineage: *lineage, Actor: *actor, Reason: *reason, Confirm: *confirm,
		SuccessorLineage: strVal(successor), ExpectedPredecessorRevision: strVal(expectedPredRev),
		Disposition: strVal(disposition), ExpectedRevision: strVal(expectedRev), SnapshotIdentity: strVal(snapshotID),
		CapturedLensResults: captured, FindingsPresent: boolVal(findingsPresent),
		BaseRef: strVal(baseRef), CommittedOnly: boolVal(committedOnly),
	}
	raw, err := runMaintenanceExec(resolveCWD(*cwd), op, opts)
	if err != nil {
		return err
	}
	if pretty {
		printRDDMaintenance(op, opts, raw)
		return nil
	}
	return encodeJSON(raw)
}

// RunMaintenanceCLI executes an explicit RDD maintenance operation
// (recover|reset|abandon) against the effective backend. It is never invoked
// automatically and fails closed without --confirm or required arguments.
func RunMaintenanceCLI(cwd, op string, opts MaintenanceOptions) error {
	raw, err := runMaintenanceExec(cwd, op, opts)
	if err != nil {
		return err
	}
	return encodeJSON(raw)
}

func runMaintenanceExec(cwd, op string, opts MaintenanceOptions) (json.RawMessage, error) {
	cwd = resolveCWD(cwd)
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return nil, err
	}
	if !useGentleAI {
		return nil, fmt.Errorf("rdd %s is only supported by the gentle-ai backend (effective backend: %s); native backend (%s) has no gentle-ai maintenance authority — refusing to invent one", op, be.Effective, be.Effective)
	}
	var raw json.RawMessage
	switch op {
	case "reset":
		raw, err = gentleAIReclaim(be.Binary, cwd, opts)
	case "recover":
		raw, err = gentleAIRecover(be.Binary, cwd, opts)
	case "abandon":
		raw, err = gentleAIAbandon(be.Binary, cwd, opts)
	default:
		return nil, fmt.Errorf("unknown rdd maintenance operation %q (use recover, reset, or abandon)", op)
	}
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	return raw, nil
}

func runBackendCLI(rest []string) error {
	if len(rest) == 0 || rest[0] == "status" || strings.HasPrefix(rest[0], "-") {
		if len(rest) > 0 && (rest[0] == "-h" || rest[0] == "--help") {
			fmt.Println("usage: gentle-odd rdd backend [status] [--cwd <dir>] [--pretty|--json]")
			fmt.Println("       gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--pretty|--json]")
			return nil
		}
		fs := flag.NewFlagSet("rdd backend status", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		parseArgs := rest
		if len(rest) > 0 && rest[0] == "status" {
			parseArgs = rest[1:]
		}
		if helped, err := parseFlagSet(fs, parseArgs); helped || err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("usage: gentle-odd rdd backend [status] [--cwd <dir>] [--pretty|--json]")
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		st := ResolveBackend(resolveCWD(*cwd))
		if pretty {
			printRDDBackend(st)
			return nil
		}
		return encodeJSON(st)
	}
	if rest[0] == "set" {
		if len(rest) < 2 {
			return fmt.Errorf("usage: gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--pretty|--json]")
		}
		fs := flag.NewFlagSet("rdd backend set", flag.ContinueOnError)
		scope := fs.String("scope", "repo", "scope: repo or global")
		cwd := fs.String("cwd", "", "repository directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--pretty|--json]")
		}
		// Preserve flags visited before the positional argument as well as tail flags.
		pretty1, err1 := cliout.ResolveMode(fs, *prettyFlag)
		if err1 != nil {
			return err1
		}
		var jsonBeforeTail, jsonBeforeTailVal bool
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "json" {
				jsonBeforeTail = true
				jsonBeforeTailVal = strings.EqualFold(strings.TrimSpace(f.Value.String()), "true")
			}
		})
		backendVal := fs.Arg(0)
		pretty := pretty1
		if restTail := fs.Args()[1:]; len(restTail) > 0 {
			if helped, err := parseFlagSet(fs, restTail); helped || err != nil {
				return err
			}
			if fs.NArg() > 0 {
				return fmt.Errorf("usage: gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--pretty|--json]")
			}
			var prettyTail, prettyTailVal bool
			fs.Visit(func(f *flag.Flag) {
				if f.Name == "pretty" {
					prettyTail = true
					prettyTailVal = strings.EqualFold(strings.TrimSpace(f.Value.String()), "true")
				}
			})
			pretty2, err2 := cliout.ResolveMode(fs, *prettyFlag)
			if err2 != nil {
				return err2
			}
			if jsonBeforeTail && prettyTail && jsonBeforeTailVal == prettyTailVal {
				return fmt.Errorf("cannot combine --json and --pretty")
			}
			if jsonBeforeTail && prettyTail && jsonBeforeTailVal == prettyTailVal {
				return fmt.Errorf("cannot combine --json and --pretty")
			}
			if jsonBeforeTail && jsonBeforeTailVal && *prettyFlag {
				return fmt.Errorf("cannot combine --json and --pretty")
			}
			jsonTail := false
			fs.Visit(func(f *flag.Flag) {
				if f.Name == "json" {
					jsonTail = true
				}
			})
			if jsonTail || prettyTail || *prettyFlag {
				pretty = pretty2
			}
		}
		st, err := SetBackend(resolveCWD(*cwd), *scope, backendVal)
		if err != nil {
			return err
		}
		if pretty {
			printRDDBackend(st)
			return nil
		}
		return encodeJSON(st)
	}
	return fmt.Errorf("usage: gentle-odd rdd backend <status|set> [--scope repo|global] [--cwd <dir>] [--pretty|--json]")
}

func resolveCWD(cwd string) string {
	if strings.TrimSpace(cwd) != "" {
		return cwd
	}
	d, _ := os.Getwd()
	return d
}

func encodeJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func shortRef(s string) string {
	s = strings.TrimSpace(cliout.SanitizeText(s))
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "-"
	}
	return s
}

func sanitizeSlice(items []string) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = cliout.SanitizeText(item)
	}
	return out
}

func scopeLabel(committedOnly bool) string {
	if committedOnly {
		return "committed-only"
	}
	return "working-tree"
}

func appendForecastRows(rows []cliout.Row, fc *Forecast, cf *CostForecast, stopReason string, stopCont *StopContinuation, stopDetail string, slots []PendingSlot, color bool) []cliout.Row {
	if vf := fc.Visible(); vf != nil && !vf.IsEmpty() {
		var parts []string
		if act := cliout.SanitizeText(vf.Action); act != "" {
			parts = append(parts, act)
		}
		if rc := cliout.SanitizeText(vf.ReasonCode); rc != "" {
			parts = append(parts, "("+rc+")")
		}
		if h := cliout.SanitizeText(vf.Horizon); h != "" {
			parts = append(parts, "horizon="+h)
		}
		if len(vf.Steps) > 0 {
			parts = append(parts, fmt.Sprintf("%d steps", len(vf.Steps)))
		}
		rows = append(rows, cliout.Row{Label: "Forecast", Value: strings.Join(parts, " ")})
	}
	if cf != nil && !cf.IsEmpty() {
		var parts []string
		if tr := cliout.SanitizeText(cf.Transport); tr != "" {
			parts = append(parts, tr)
		}
		if cf.ModelRuns > 0 {
			parts = append(parts, fmt.Sprintf("%d runs", cf.ModelRuns))
		}
		if len(cf.Lenses) > 0 {
			parts = append(parts, strings.Join(sanitizeSlice(cf.Lenses), ", "))
		}
		rows = append(rows, cliout.Row{Label: "Cost", Value: strings.Join(parts, " · ")})
	}
	if cleanStopReason := cliout.SanitizeText(stopReason); cleanStopReason != "" {
		val := cliout.StatusBadge(cleanStopReason, color)
		if cleanDetail := cliout.SanitizeText(stopDetail); cleanDetail != "" {
			val += " — " + cleanDetail
		}
		if stopCont != nil && strings.TrimSpace(stopCont.Command) != "" {
			val += "\nnext: " + cliout.Style(stopCont.Command, cliout.Cyan, color)
		}
		rows = append(rows, cliout.Row{Label: "Stop", Value: val})
	}
	if len(slots) > 0 {
		names := make([]string, 0, len(slots))
		for _, s := range slots {
			names = append(names, cliout.SanitizeText(firstNonEmpty(s.Role, s.Lens, s.Name)))
		}
		rows = append(rows, cliout.Row{Label: "Pending Slots", Value: cliout.Style(strings.Join(names, ", "), cliout.Amber, color)})
	}
	return rows
}

func printRDDMode(st RDDModeState) {
	color := cliout.ColorEnabled(os.Stdout)
	rows := []cliout.Row{
		{Label: "Mode", Value: cliout.StatusBadge(st.Mode, color)},
		{Label: "Source", Value: cliout.Style(st.Source, cliout.Cyan, color)},
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · RDD Mode", [][]cliout.Row{rows}, color))
}

func printRDDBackend(st RDDBackendState) {
	color := cliout.ColorEnabled(os.Stdout)
	avail := "unavailable"
	if st.Available {
		avail = "available"
	} else if st.SandboxBlocked {
		avail = "blocked"
	}
	sec := []cliout.Row{
		{Label: "Effective", Value: cliout.Style(st.Effective, cliout.Cyan, color) + " " + cliout.Style("(configured: "+cliout.SanitizeText(st.Configured)+", "+cliout.SanitizeText(st.Source)+")", cliout.Dim, color)},
		{Label: "Status", Value: cliout.StatusBadge(avail, color)},
	}
	if st.Binary != "" {
		binVal := cliout.Style(st.Binary, cliout.Cyan, color)
		if st.GentleAIVersion != "" {
			binVal += " " + cliout.Style("v"+cliout.SanitizeText(st.GentleAIVersion), cliout.Dim, color)
		}
		sec = append(sec, cliout.Row{Label: "Binary", Value: binVal})
	}
	if cleanReason := cliout.SanitizeText(st.Reason); cleanReason != "" {
		sec = append(sec, cliout.Row{Label: "Reason", Value: cleanReason})
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · RDD Backend", [][]cliout.Row{sec}, color))
}

func printRDDStatus(rep *StatusReport) {
	color := cliout.ColorEnabled(os.Stdout)
	branch := cliout.SanitizeText(rep.Branch)
	if branch == "" {
		branch = "(detached)"
	}
	branchVal := cliout.Style(branch, cliout.Cyan, color)
	if rep.ReviewedBoundary != "" {
		branchVal += " " + cliout.Style("(reviewed: "+shortRef(rep.ReviewedBoundary)+")", cliout.Dim, color)
	}
	backendName := rep.Backend
	if rep.BackendState != nil && rep.BackendState.Effective != "" {
		backendName = rep.BackendState.Effective
	}
	if backendName == "" {
		backendName = BackendNative
	}
	sec1 := []cliout.Row{
		{Label: "Branch", Value: branchVal},
		{Label: "Mode", Value: cliout.StatusBadge(rep.Mode.Mode, color) + " " + cliout.Style("("+cliout.SanitizeText(rep.Mode.Source)+")", cliout.Dim, color) + " · backend: " + cliout.Style(backendName, cliout.Cyan, color)},
	}

	var sections [][]cliout.Row
	sections = append(sections, sec1)

	if rep.LatestReceipt != nil {
		r := rep.LatestReceipt
		sec2 := []cliout.Row{
			{Label: "Latest", Value: cliout.Style(r.LineageID, cliout.Cyan, color) + " · " + cliout.StatusBadge(r.Status, color)},
			{Label: "Scope", Value: cliout.Style(shortRef(r.BaseRef)+".."+shortRef(r.HeadSHA), cliout.Cyan, color) + " " + cliout.Style("("+scopeLabel(r.CommittedOnly)+")", cliout.Dim, color)},
			{Label: "Lenses", Value: formatReceiptLenses(r, color)},
		}
		sections = append(sections, sec2)
	} else {
		sections = append(sections, []cliout.Row{{Label: "Latest", Value: cliout.Style("none", cliout.Dim, color)}})
	}

	var extra []cliout.Row
	var slots []PendingSlot
	if rep.LatestReceipt != nil {
		slots = rep.LatestReceipt.PendingSlots
	}
	if len(rep.PendingSlots) > 0 {
		slots = rep.PendingSlots
	}
	extra = appendForecastRows(extra, rep.Forecast, rep.CostForecast, rep.StopReason, rep.StopContinuation, rep.StopDetail, slots, color)
	if len(extra) > 0 {
		sections = append(sections, extra)
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · RDD Status", sections, color))
}

func printRDDAssess(res *Assessment) {
	color := cliout.ColorEnabled(os.Stdout)
	statusText := cliout.StatusBadge("ok", color)
	if res.ReviewDue {
		statusText = cliout.StatusBadge("review_due", color)
	}
	statusText += " (" + cliout.StatusBadge(res.ReviewDueReason, color) + ", tier: " + cliout.StatusBadge(res.Tier, color) + ")"

	scopeVal := cliout.Style(shortRef(res.BaseRef)+".."+shortRef(res.HeadSHA), cliout.Cyan, color) +
		fmt.Sprintf(" · %d lines · %d files ", res.AuthoredLines, len(res.TouchedFiles)) +
		cliout.Style("("+scopeLabel(res.CommittedOnly)+")", cliout.Dim, color)

	backend := firstNonEmpty(res.Backend, BackendNative)
	sec1 := []cliout.Row{
		{Label: "Status", Value: statusText},
		{Label: "Scope", Value: scopeVal},
		{Label: "Engine", Value: cliout.StatusBadge(res.RDDMode, color) + " " + cliout.Style("("+cliout.SanitizeText(res.RDDSource)+")", cliout.Dim, color) + " · backend: " + cliout.Style(backend, cliout.Cyan, color)},
	}
	sections := [][]cliout.Row{sec1}

	var sec2 []cliout.Row
	if len(res.MatchedRiskItems) > 0 {
		sec2 = append(sec2, cliout.Row{Label: "Triggers", Value: strings.Join(sanitizeSlice(res.MatchedRiskItems), "\n")})
	} else {
		sec2 = append(sec2, cliout.Row{Label: "Triggers", Value: cliout.Style("none", cliout.Dim, color)})
	}
	if len(res.RecommendedLenses) > 0 {
		sec2 = append(sec2, cliout.Row{Label: "Lenses", Value: cliout.Style(strings.Join(sanitizeSlice(res.RecommendedLenses), ", "), cliout.Cyan, color)})
	}
	if cleanReason := cliout.SanitizeText(res.LensesReason); cleanReason != "" {
		sec2 = append(sec2, cliout.Row{Label: "Reason", Value: cleanReason})
	}
	sections = append(sections, sec2)

	extra := appendForecastRows(nil, res.Forecast, res.CostForecast, res.StopReason, res.StopContinuation, res.StopDetail, nil, color)
	if len(extra) > 0 {
		sections = append(sections, extra)
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · RDD Assess", sections, color))
}

func formatReceiptLenses(rec *Receipt, color bool) string {
	if len(rec.Lenses) == 0 {
		return cliout.Style("none", cliout.Dim, color)
	}
	parts := make([]string, 0, len(rec.Lenses))
	for _, l := range rec.Lenses {
		cleanLens := cliout.SanitizeText(l)
		if lr, ok := rec.RecordedLenses[l]; ok {
			parts = append(parts, cliout.Style(cleanLens, cliout.Cyan, color)+fmt.Sprintf(" (%d findings)", len(lr.Findings)))
		} else {
			parts = append(parts, cliout.Style(cleanLens, cliout.Dim, color)+" (pending)")
		}
	}
	return strings.Join(parts, "\n")
}

func formatFindingSummary(rec *Receipt, color bool) string {
	counts := map[string]int{}
	order := []string{"BLOCKER", "CRITICAL", "WARNING", "SUGGESTION"}
	for _, lr := range rec.RecordedLenses {
		for _, f := range lr.Findings {
			counts[f.Severity]++
		}
	}
	var parts []string
	for _, sev := range order {
		if n := counts[sev]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, cliout.StatusBadge(sev, color)))
		}
	}
	if len(parts) == 0 {
		return cliout.StatusBadge("PASS", color) + " " + cliout.Style("(0 findings)", cliout.Dim, color)
	}
	return strings.Join(parts, " · ")
}

func printRDDReceipt(action string, rec *Receipt) {
	color := cliout.ColorEnabled(os.Stdout)
	sec1 := []cliout.Row{
		{Label: "Lineage", Value: cliout.Style(rec.LineageID, cliout.Cyan, color)},
		{Label: "Status", Value: cliout.StatusBadge(rec.Status, color)},
		{Label: "Scope", Value: cliout.Style(shortRef(rec.BaseRef)+".."+shortRef(rec.HeadSHA), cliout.Cyan, color) + " " + cliout.Style("("+scopeLabel(rec.CommittedOnly)+")", cliout.Dim, color)},
	}
	sec2 := []cliout.Row{
		{Label: "Lenses", Value: formatReceiptLenses(rec, color)},
	}
	if len(rec.RecordedLenses) > 0 {
		sec2 = append(sec2, cliout.Row{Label: "Findings", Value: formatFindingSummary(rec, color)})
	}
	if warn := cliout.SanitizeText(rec.StaleHeadWarning); warn != "" {
		sec2 = append(sec2, cliout.Row{Label: "Warning", Value: cliout.Style(warn, cliout.Amber, color)})
	}
	sections := [][]cliout.Row{sec1, sec2}
	extra := appendForecastRows(nil, rec.Forecast, rec.CostForecast, rec.StopReason, rec.StopContinuation, rec.StopDetail, rec.PendingSlots, color)
	if len(extra) > 0 {
		sections = append(sections, extra)
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · RDD "+cliout.SanitizeText(action), sections, color))
}

func printRDDMaintenance(op string, opts MaintenanceOptions, raw json.RawMessage) {
	color := cliout.ColorEnabled(os.Stdout)
	cleanOp := cliout.SanitizeText(op)
	action := ""
	if cleanOp != "" {
		action = strings.ToUpper(cleanOp[:1]) + cleanOp[1:]
	}
	rows := []cliout.Row{
		{Label: "Op", Value: cliout.StatusBadge("ok", color) + " · " + cleanOp},
		{Label: "Lineage", Value: cliout.Style(opts.Lineage, cliout.Cyan, color)},
	}
	if opts.SuccessorLineage != "" {
		rows = append(rows, cliout.Row{Label: "Successor", Value: cliout.Style(opts.SuccessorLineage, cliout.Cyan, color)})
	}
	if cleanReason := cliout.SanitizeText(opts.Reason); cleanReason != "" {
		rows = append(rows, cliout.Row{Label: "Reason", Value: cleanReason})
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		if schema, ok := obj["schema"].(string); ok && schema != "" {
			rows = append(rows, cliout.Row{Label: "Schema", Value: cliout.Style(schema, cliout.Dim, color)})
		}
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · RDD "+action, [][]cliout.Row{rows}, color))
}
