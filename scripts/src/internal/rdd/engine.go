package rdd

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gentle-odd/internal/gitutil"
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
	Lenses           []string              `json:"lenses"`
	LensesReason     string                `json:"lenses_reason"`
	RecordedLenses   map[string]LensResult `json:"recorded_lenses"`
	AcknowledgedAt   string                `json:"acknowledged_at,omitempty"`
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
	headSHA, resolvedBase, _, _, diffHash, err := computeCandidateSnapshot(cwd, baseRef, committedOnly)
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

// ValidateCompactV2 validates one reviewer lens output against the gentle-shell compact-v2 contract.
func ValidateCompactV2(expectedLens string, raw []byte) (LensResult, error) {
	var env CompactV2Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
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
	for i, f := range lr.Findings {
		if strings.TrimSpace(f.Location) == "" || strings.TrimSpace(f.Claim) == "" {
			return LensResult{}, fmt.Errorf("finding %d missing location or claim", i)
		}
		if !validSeverities[f.Severity] {
			return LensResult{}, fmt.Errorf("finding %d invalid severity %q", i, f.Severity)
		}
		if !validEvidenceClasses[f.EvidenceClass] {
			return LensResult{}, fmt.Errorf("finding %d invalid evidence_class %q", i, f.EvidenceClass)
		}
		if !validDispositions[f.CausalDisposition] {
			return LensResult{}, fmt.Errorf("finding %d invalid causal_disposition %q", i, f.CausalDisposition)
		}
		if len(f.ProofRefs) == 0 {
			return LensResult{}, fmt.Errorf("finding %d missing proof_refs", i)
		}
		for _, pr := range f.ProofRefs {
			if !isValidProofRef(pr) {
				return LensResult{}, fmt.Errorf("finding %d invalid proof_ref %q", i, pr)
			}
		}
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
	return rec, nil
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
		if len(rest) == 0 || rest[0] == "status" {
			fs := flag.NewFlagSet("rdd mode status", flag.ContinueOnError)
			cwd := fs.String("cwd", "", "repository directory")
			_ = fs.Bool("json", true, "json output")
			if len(rest) > 0 {
				if err := fs.Parse(rest[1:]); err != nil {
					return err
				}
			}
			state, err := ResolveModeChecked(resolveCWD(*cwd))
			if err != nil {
				return err
			}
			return encodeJSON(state)
		}
		if rest[0] == "enable" || rest[0] == "disable" {
			fs := flag.NewFlagSet("rdd mode "+rest[0], flag.ContinueOnError)
			scope := fs.String("scope", "repo", "scope: global or repo")
			cwd := fs.String("cwd", "", "repository directory")
			_ = fs.Bool("json", true, "json output")
			if err := fs.Parse(rest[1:]); err != nil {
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
			return encodeJSON(state)
		}
		return fmt.Errorf("usage: gentle-odd rdd mode <status|enable|disable> [--scope global|repo] [--cwd <dir>]")

	case "status":
		fs := flag.NewFlagSet("rdd status", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		lineage := fs.String("lineage", "", "optional lineage id")
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		rep, err := Status(resolveCWD(*cwd), *lineage)
		if err != nil {
			return err
		}
		return encodeJSON(rep)

	case "assess":
		fs := flag.NewFlagSet("rdd assess", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		baseRef := fs.String("base-ref", "", "base commit/ref")
		committedOnly := fs.Bool("committed-only", false, "assess committed range only")
		escItem := fs.Int("escalate-item", 0, "high-risk item 1-6 to escalate")
		escReason := fs.String("escalate-reason", "", "one-line escalation reason")
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest); err != nil {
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
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest); err != nil {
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
		return encodeJSON(rec)

	case "record-lens":
		fs := flag.NewFlagSet("rdd record-lens", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		lineage := fs.String("lineage", "", "lineage id")
		lens := fs.String("lens", "", "4R lens name (or role lens: review-refuter|review-validator)")
		role := fs.String("role", "", "provider role slot: refuter|targeted-validator")
		requestHash := fs.String("request-hash", "", "targeted-validator request hash (role slots)")
		inputPath := fs.String("input", "", "path to compact-v2 JSON output file")
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest); err != nil {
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
			return encodeJSON(rec)
		}
		if *lineage == "" || *lens == "" || *inputPath == "" {
			return fmt.Errorf("--lineage, --lens (or --role), and --input are required")
		}
		rec, err := RecordLens(resolveCWD(*cwd), *lineage, *lens, raw)
		if err != nil {
			return err
		}
		return encodeJSON(rec)

	case "ack":
		fs := flag.NewFlagSet("rdd ack", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		lineage := fs.String("lineage", "", "lineage id")
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *lineage == "" {
			return fmt.Errorf("--lineage is required")
		}
		rec, err := Acknowledge(resolveCWD(*cwd), *lineage)
		if err != nil {
			return err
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
	_ = fs.Bool("json", true, "json output")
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
	if err := fs.Parse(rest); err != nil {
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
	return RunMaintenanceCLI(resolveCWD(*cwd), op, opts)
}

// RunMaintenanceCLI executes an explicit RDD maintenance operation
// (recover|reset|abandon) against the effective backend. It is never invoked
// automatically and fails closed without --confirm or required arguments.
func RunMaintenanceCLI(cwd, op string, opts MaintenanceOptions) error {
	cwd = resolveCWD(cwd)
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return err
	}
	if !useGentleAI {
		return fmt.Errorf("rdd %s is only supported by the gentle-ai backend (effective backend: %s); native backend (%s) has no gentle-ai maintenance authority — refusing to invent one", op, be.Effective, be.Effective)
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
		return fmt.Errorf("unknown rdd maintenance operation %q (use recover, reset, or abandon)", op)
	}
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	return encodeJSON(raw)
}

func runBackendCLI(rest []string) error {
	if len(rest) == 0 || rest[0] == "status" || strings.HasPrefix(rest[0], "-") {
		if len(rest) > 0 && (rest[0] == "-h" || rest[0] == "--help") {
			fmt.Println("usage: gentle-odd rdd backend [status] [--cwd <dir>] [--json]")
			fmt.Println("       gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--json]")
			return nil
		}
		fs := flag.NewFlagSet("rdd backend status", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		_ = fs.Bool("json", true, "json output")
		parseArgs := rest
		if len(rest) > 0 && rest[0] == "status" {
			parseArgs = rest[1:]
		}
		if err := fs.Parse(parseArgs); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("usage: gentle-odd rdd backend [status] [--cwd <dir>] [--json]")
		}
		return encodeJSON(ResolveBackend(resolveCWD(*cwd)))
	}
	if rest[0] == "set" {
		if len(rest) < 2 {
			return fmt.Errorf("usage: gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--json]")
		}
		fs := flag.NewFlagSet("rdd backend set", flag.ContinueOnError)
		scope := fs.String("scope", "repo", "scope: repo or global")
		cwd := fs.String("cwd", "", "repository directory")
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest[1:]); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--json]")
		}
		backendVal := fs.Arg(0)
		if restTail := fs.Args()[1:]; len(restTail) > 0 {
			if err := fs.Parse(restTail); err != nil {
				return err
			}
			if fs.NArg() > 0 {
				return fmt.Errorf("usage: gentle-odd rdd backend set <auto|native|gentle-ai> [--scope repo|global] [--cwd <dir>] [--json]")
			}
		}
		st, err := SetBackend(resolveCWD(*cwd), *scope, backendVal)
		if err != nil {
			return err
		}
		return encodeJSON(st)
	}
	return fmt.Errorf("usage: gentle-odd rdd backend <status|set> [--scope repo|global] [--cwd <dir>] [--json]")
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
