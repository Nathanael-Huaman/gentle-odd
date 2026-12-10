package rdd

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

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
	validProofPrefixes = []string{
		"changed-hunk:", "candidate-created-path:", "differential-test:", "before-after:",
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
	Backend         string                `json:"backend,omitempty"`
	LineageID       string                `json:"lineage_id"`
	CreatedAt       string                `json:"created_at"`
	Status          string                `json:"status"` // frozen | approved | correction_required | escalated | acknowledged
	HeadSHA         string                `json:"head_sha"`
	BaseRef         string                `json:"base_ref,omitempty"`
	CommittedOnly   bool                  `json:"committed_only"`
	CandidateSHA256 string                `json:"candidate_sha256"`
	Lenses          []string              `json:"lenses"`
	LensesReason    string                `json:"lenses_reason"`
	RecordedLenses  map[string]LensResult `json:"recorded_lenses"`
	AcknowledgedAt  string                `json:"acknowledged_at,omitempty"`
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
			ok := false
			for _, prefix := range validProofPrefixes {
				if strings.HasPrefix(pr, prefix) {
					ok = true
					break
				}
			}
			if !ok {
				return LensResult{}, fmt.Errorf("finding %d invalid proof_ref %q", i, pr)
			}
		}
	}
	return lr, nil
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

// StatusReport summarizes current RDD mode, branch reviewed boundary, and receipts.
type StatusReport struct {
	Backend          string           `json:"backend,omitempty"`
	BackendState     *RDDBackendState `json:"backend_state,omitempty"`
	Mode             RDDModeState     `json:"mode"`
	Branch           string       `json:"branch,omitempty"`
	ReviewedBoundary string       `json:"reviewed_boundary,omitempty"`
	LatestReceipt    *Receipt     `json:"latest_receipt,omitempty"`
	Receipts         []Receipt    `json:"receipts"`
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
		return fmt.Errorf("usage: gentle-odd rdd <mode|backend|status|assess|freeze|record-lens|ack>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "-h", "--help", "help":
		fmt.Println("usage: gentle-odd rdd <mode|backend|status|assess|freeze|record-lens|ack> [flags]")
		return nil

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
		lens := fs.String("lens", "", "4R lens name")
		inputPath := fs.String("input", "", "path to compact-v2 JSON output file")
		_ = fs.Bool("json", true, "json output")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *lineage == "" || *lens == "" || *inputPath == "" {
			return fmt.Errorf("--lineage, --lens, and --input are required")
		}
		raw, err := os.ReadFile(*inputPath)
		if err != nil {
			return err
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
