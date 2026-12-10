package rdd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/guard"
)

const (
	gentleAICommandTimeout = 30 * time.Second
	gentleAIContractV2     = "gentle-ai.review-integration/v2"
)

var gentleAIModeTimeout = 5 * time.Second

// ErrGentleAISandboxBlocked indicates that gentle-ai failed with an EPERM / permission denied
// error touching ~/.gentle-ai or .git/gentle-ai inside a restricted sandbox.
var ErrGentleAISandboxBlocked = errors.New("gentle-ai blocked by sandbox")

var (
	validGentleAILineageRe   = regexp.MustCompile(`\A(?:review|lin)-[0-9a-f]{16}\z`)
	validGentleAIFindingIDRe = regexp.MustCompile(`\AR[1-4]-[A-Za-z0-9][A-Za-z0-9._-]*\z`)
	placeholderEvidenceRe    = regexp.MustCompile(`(?i)\A(?:ok|okay|none|n/?a|clean|lgtm|looks\s+good|no\s+issues?|no\s+findings?|pass(?:ed)?|tbd|todo|placeholder|verified|done|[.\-_]+)\z`)
)

type gentleAIArtifactSubject struct {
	Lens          string `json:"lens"`
	SelectedOrder int    `json:"selected_order"`
	SubjectHash   string `json:"subject_hash"`
}

type gentleAISession struct {
	LineageID           string                    `json:"lineage_id"`
	TargetIdentity      string                    `json:"target_identity"`
	RepositoryContext   string                    `json:"repository_context"`
	Revision            string                    `json:"revision"`
	BaseRef             string                    `json:"base_ref,omitempty"`
	HeadSHA             string                    `json:"head_sha"`
	CommittedOnly       bool                      `json:"committed_only"`
	Lenses              []string                  `json:"lenses"`
	LensesReason        string                    `json:"lenses_reason"`
	ChangedPaths        []string                  `json:"changed_paths,omitempty"`
	Subjects            []gentleAIArtifactSubject `json:"subjects,omitempty"`
	RecordedLenses      map[string]LensResult     `json:"recorded_lenses"`
	Status              string                    `json:"status"`
	CreatedAt           string                    `json:"created_at"`
	AcknowledgedAt      string                    `json:"acknowledged_at,omitempty"`
	AckTarget           string                    `json:"ack_target,omitempty"`
	AckExpectedRevision string                    `json:"ack_expected_revision,omitempty"`
	AckToken            string                    `json:"ack_token,omitempty"`
}

func (s *gentleAISession) toReceipt() *Receipt {
	recorded := map[string]LensResult{}
	for k, v := range s.RecordedLenses {
		recorded[k] = v
	}
	lenses := append([]string(nil), s.Lenses...)
	return &Receipt{
		Backend:         BackendGentleAI,
		LineageID:       s.LineageID,
		CreatedAt:       s.CreatedAt,
		Status:          s.Status,
		HeadSHA:         s.HeadSHA,
		BaseRef:         s.BaseRef,
		CommittedOnly:   s.CommittedOnly,
		CandidateSHA256: s.TargetIdentity,
		Lenses:          lenses,
		LensesReason:    s.LensesReason,
		RecordedLenses:  recorded,
		AcknowledgedAt:  s.AcknowledgedAt,
	}
}

type gentleAIModeResponse struct {
	Status struct {
		Effective string `json:"effective"`
		Source    string `json:"source"`
	} `json:"status"`
	Effective string `json:"effective"`
	Source    string `json:"source"`
}

type gentleAIAssessReason struct {
	Code   string `json:"code"`
	Path   string `json:"path"`
	Detail string `json:"detail"`
}

type gentleAIArgMap map[string]string

func (m *gentleAIArgMap) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*m = nil
		return nil
	}
	if trimmed[0] == '{' {
		var raw map[string]string
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return err
		}
		*m = raw
		return nil
	}
	if trimmed[0] == '[' {
		var items []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return err
		}
		out := make(map[string]string, len(items))
		for _, it := range items {
			name := strings.TrimSpace(it.Name)
			val := it.Value
			if name == "" && strings.HasPrefix(it.Token, "--") {
				tok := strings.TrimPrefix(it.Token, "--")
				if eq := strings.Index(tok, "="); eq > 0 {
					name = tok[:eq]
					val = tok[eq+1:]
				}
			}
			if name != "" {
				out[name] = val
			}
		}
		*m = out
		return nil
	}
	return fmt.Errorf("unexpected gentle-ai arguments JSON: %s", string(trimmed))
}

type gentleAIAssessResponse struct {
	Schema          string                 `json:"schema"`
	Risk            string                 `json:"risk"`
	ReviewDue       bool                   `json:"review_due"`
	ReviewDueReason string                 `json:"review_due_reason"`
	ChangedPaths    json.RawMessage        `json:"changed_paths"`
	ChangedLines    int                    `json:"changed_lines"`
	Reasons         []gentleAIAssessReason `json:"reasons"`
	Candidate       struct {
		Kind           string `json:"kind"`
		BaseRef        string `json:"base_ref"`
		Consumed       bool   `json:"consumed"`
		TargetIdentity string `json:"target_identity"`
	} `json:"candidate"`
}

type gentleAIStatusResponse struct {
	Action                     string `json:"action"`
	EligibleUntrackedInventory string `json:"eligible_untracked_inventory"`
	Forecast                   struct {
		Action     string `json:"action"`
		ReasonCode string `json:"reason_code"`
	} `json:"forecast"`
	Binding        map[string]string `json:"binding"`
	NextTransition struct {
		Action                     string `json:"action"`
		ReasonCode                 string `json:"reason_code"`
		EligibleUntrackedInventory string `json:"eligible_untracked_inventory"`
		Execute                    struct {
			Arguments gentleAIArgMap `json:"arguments"`
		} `json:"execute"`
	} `json:"next_transition"`
}

type gentleAIPathManifest []string

func (m *gentleAIPathManifest) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*m = nil
		return nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return err
	}
	out := make([]string, 0, len(rawItems))
	for _, item := range rawItems {
		itemTrim := bytes.TrimSpace(item)
		if len(itemTrim) == 0 {
			continue
		}
		if itemTrim[0] == '"' {
			var s string
			if err := json.Unmarshal(itemTrim, &s); err != nil {
				return err
			}
			if s != "" {
				out = append(out, s)
			}
		} else if itemTrim[0] == '{' {
			var obj struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(itemTrim, &obj); err != nil {
				return err
			}
			if obj.Path != "" {
				out = append(out, obj.Path)
			}
		}
	}
	*m = out
	return nil
}

type gentleAIStartResponse struct {
	Schema              string                    `json:"schema"`
	LineageID           string                    `json:"lineage_id"`
	SelectedLenses      []string                  `json:"selected_lenses"`
	ArtifactSubjects    []gentleAIArtifactSubject `json:"artifact_subjects"`
	ChangedPathManifest gentleAIPathManifest      `json:"changed_path_manifest"`
	RepositoryContext   struct {
		Handle         string `json:"handle"`
		Revision       string `json:"revision"`
		TargetIdentity string `json:"target_identity"`
	} `json:"repository_context"`
}

type gentleAICaptureResponse struct {
	Schema          string `json:"schema"`
	State           string `json:"state"`
	Lens            string `json:"lens"`
	Recorded        bool   `json:"recorded"`
	Acknowledgement *struct {
		Arguments gentleAIArgMap `json:"arguments"`
	} `json:"acknowledgement"`
}

type gentleAIAckResponse struct {
	Action    string `json:"action"`
	Authority string `json:"authority"`
}

type gentleAIReviewerFinding struct {
	ID                string   `json:"id,omitempty"`
	Lens              string   `json:"lens"`
	Location          string   `json:"location"`
	Severity          string   `json:"severity"`
	Claim             string   `json:"claim"`
	EvidenceClass     string   `json:"evidence_class"`
	CausalDisposition string   `json:"causal_disposition"`
	ProofRefs         []string `json:"proof_refs"`
}

type gentleAIInspection struct {
	Paths  []string `json:"paths"`
	Status string   `json:"status"`
}

type gentleAIReviewerPayload struct {
	Evidence   []string                  `json:"evidence"`
	Findings   []gentleAIReviewerFinding `json:"findings"`
	Inspection gentleAIInspection        `json:"inspection"`
}

func isGentleAISandboxErr(err error, stdout, stderr string) bool {
	combined := strings.ToLower(stderr + "\n" + stdout)
	if err != nil {
		combined += "\n" + strings.ToLower(err.Error())
	}
	hasPerm := strings.Contains(combined, "operation not permitted") || strings.Contains(combined, "permission denied")
	hasTarget := strings.Contains(combined, ".gentle-ai") || strings.Contains(combined, "gentle-ai")
	return hasPerm && hasTarget
}

func runGentleAI(bin, cwd string, stdin []byte, args ...string) ([]byte, error) {
	return runGentleAIWithTimeout(bin, cwd, gentleAICommandTimeout, stdin, args...)
}

func configureProcessGroupTimeout(cmd *exec.Cmd) {
	// Put the child in its own process group so timeout kills forked descendants
	// (e.g. /bin/sh children holding stdout/stderr pipes open on Linux).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 250 * time.Millisecond
}

func runGentleAIWithTimeout(bin, cwd string, timeout time.Duration, stdin []byte, args ...string) ([]byte, error) {
	if strings.TrimSpace(bin) == "" {
		return nil, fmt.Errorf("gentle-ai binary path is empty")
	}
	if timeout <= 0 {
		timeout = gentleAICommandTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	configureProcessGroupTimeout(cmd)
	if strings.TrimSpace(cwd) != "" {
		cmd.Dir = cwd
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("gentle-ai %s timed out after %s", strings.Join(args, " "), timeout)
		}
		if isGentleAISandboxErr(err, stdout.String(), stderr.String()) {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = strings.TrimSpace(stdout.String())
			}
			if detail == "" {
				detail = err.Error()
			}
			return nil, fmt.Errorf(
				"%w: sandbox blocked access to ~/.gentle-ai or .git/gentle-ai; re-run with BypassSandbox: true or switch backend via 'gentle-odd rdd backend set native' (%s)",
				ErrGentleAISandboxBlocked, detail,
			)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("gentle-ai %v failed: %w (%s)", args[:minInt(2, len(args))], err, msg)
		}
		return nil, fmt.Errorf("gentle-ai %v failed: %w", args[:minInt(2, len(args))], err)
	}
	return stdout.Bytes(), nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func mapGentleAISource(src string) string {
	switch strings.TrimSpace(src) {
	case "clone", "clone_local", "repo":
		return "repo"
	case "global":
		return "global"
	case "default", "":
		return "default"
	default:
		return strings.TrimSpace(src)
	}
}

func parseGentleAIModeOutput(raw []byte) (RDDModeState, error) {
	var resp gentleAIModeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return RDDModeState{}, fmt.Errorf("parse gentle-ai mode JSON: %w", err)
	}
	eff := strings.TrimSpace(resp.Status.Effective)
	src := strings.TrimSpace(resp.Status.Source)
	if eff == "" {
		eff = strings.TrimSpace(resp.Effective)
		src = strings.TrimSpace(resp.Source)
	}
	if eff != "on" && eff != "off" {
		return RDDModeState{}, fmt.Errorf("unexpected gentle-ai mode %q", eff)
	}
	return RDDModeState{
		Mode:   eff,
		Source: mapGentleAISource(src),
	}, nil
}

func gentleAIResolveMode(bin, cwd string) (RDDModeState, error) {
	cwd = resolveCWD(cwd)
	out, err := runGentleAIWithTimeout(bin, cwd, gentleAIModeTimeout, nil, "review", "mode", "status", "--cwd", cwd, "--json")
	if err != nil {
		return RDDModeState{}, err
	}
	return parseGentleAIModeOutput(out)
}

func gentleAISetMode(bin, cwd, scope, mode string) (RDDModeState, error) {
	cwd = resolveCWD(cwd)
	if mode != "on" && mode != "off" {
		return RDDModeState{}, fmt.Errorf("invalid RDD mode %q", mode)
	}
	var mappedScope string
	switch scope {
	case "repo":
		mappedScope = "clone"
	case "global":
		mappedScope = "global"
	default:
		return RDDModeState{}, fmt.Errorf("invalid scope %q (use global or repo)", scope)
	}
	sub := "enable"
	if mode == "off" {
		sub = "disable"
	}
	out, err := runGentleAI(bin, cwd, nil, "review", "mode", sub, "--cwd", cwd, "--scope", mappedScope, "--json")
	if err != nil {
		return RDDModeState{}, err
	}
	if st, pErr := parseGentleAIModeOutput(out); pErr == nil {
		return st, nil
	}
	return gentleAIResolveMode(bin, cwd)
}

func resolveGentleAIRepoRefs(cwd, baseRef string, committedOnly bool) (headSHA, resolvedBase string, err error) {
	if err := validateBaseRef(baseRef); err != nil {
		return "", "", err
	}
	headSHA, err = gitutil.RunGit(cwd, "rev-parse", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("resolve HEAD: %w", err)
	}
	resolvedBase = strings.TrimSpace(baseRef)
	if committedOnly && resolvedBase == "" {
		if def := gitutil.DefaultBranch(cwd); def != "" {
			if mb, mbErr := gitutil.RunGit(cwd, "merge-base", "HEAD", def); mbErr == nil && mb != "" && mb != headSHA {
				resolvedBase = mb
			}
		}
		if resolvedBase == "" {
			if parent, pErr := gitutil.RunGit(cwd, "rev-parse", "--verify", "HEAD~1"); pErr == nil && parent != "" {
				resolvedBase = parent
			}
		}
	}
	if err := validateBaseRef(resolvedBase); err != nil {
		return "", "", err
	}
	return headSHA, resolvedBase, nil
}

func gentleAIAssess(bin string, opts AssessOptions) (*Assessment, error) {
	cwd := resolveCWD(opts.Cwd)
	if opts.EscalateItem < 0 || opts.EscalateItem > 6 {
		return nil, fmt.Errorf("escalate-item must be between 1 and 6")
	}
	if err := validateBaseRef(opts.BaseRef); err != nil {
		return nil, err
	}

	mode, err := gentleAIResolveMode(bin, cwd)
	if err != nil {
		return nil, err
	}

	headSHA, baseRef, err := resolveGentleAIRepoRefs(cwd, opts.BaseRef, opts.CommittedOnly)
	if err != nil {
		return nil, err
	}

	if mode.Mode == "off" {
		return &Assessment{
			Backend:         BackendGentleAI,
			RDDMode:         "off",
			RDDSource:       mode.Source,
			HeadSHA:         headSHA,
			BaseRef:         baseRef,
			CommittedOnly:   opts.CommittedOnly,
			Tier:            "passive",
			ReviewDue:       false,
			ReviewDueReason: "passive",
			TouchedFiles:    []string{},
		}, nil
	}

	args := []string{"review", "assess", "--cwd", cwd}
	if baseRef != "" {
		args = append(args, "--base-ref", baseRef)
	}
	if opts.CommittedOnly {
		args = append(args, "--committed-only")
	}
	if opts.EscalateItem > 0 {
		args = appendEscalateArgs(args, opts.EscalateItem, opts.EscalateReason)
	}
	args = append(args, "--json")

	out, err := runGentleAI(bin, cwd, nil, args...)
	if err != nil && isUntrackedDeclarationErr(err) {
		if !opts.CommittedOnly {
			return nil, fmt.Errorf("untracked files exist in the working tree; refusing to silently exclude them without --committed-only (re-run with --committed-only or commit/stage untracked files first): %w", err)
		}
		inv, invRaw, invErr := resolveUntrackedInventory(bin, cwd, baseRef, opts.CommittedOnly)
		if invErr != nil {
			return nil, fmt.Errorf("%w (status fallback: %v)", err, invErr)
		}
		if inv == "" {
			return nil, fmt.Errorf("%w (status returned no untracked inventory: %s)", err, string(invRaw))
		}
		retryArgs := append([]string(nil), args[:len(args)-1]...)
		retryArgs = append(retryArgs, "--untracked-scope", "exclude", "--expected-untracked-inventory", inv, "--json")
		out, err = runGentleAI(bin, cwd, nil, retryArgs...)
	}
	if err != nil {
		return nil, err
	}
	var resp gentleAIAssessResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("parse gentle-ai assess JSON: %w\nraw: %s", err, strings.TrimSpace(string(out)))
	}

	resolvedBase := baseRef
	if resolvedBase == "" && strings.TrimSpace(resp.Candidate.BaseRef) != "" {
		resolvedBase = strings.TrimSpace(resp.Candidate.BaseRef)
	}
	touched, candidateHash := resolveGentleAIAssessPathsAndHash(cwd, resolvedBase, opts.CommittedOnly, resp.ChangedPaths, resp.Candidate.TargetIdentity, headSHA)

	tier := mapGentleAIRiskToTier(resp.Risk)
	reviewDue := resp.ReviewDue
	reviewDueReason := strings.TrimSpace(resp.ReviewDueReason)
	if resp.Candidate.Consumed {
		reviewDue = false
		reviewDueReason = "already_reviewed"
	}
	if opts.EscalateItem >= 1 && opts.EscalateItem <= 6 {
		tier = "high_risk"
		reviewDue = true
		reviewDueReason = "high_risk"
	} else if reviewDueReason == "" {
		if reviewDue {
			reviewDueReason = "high_risk"
		} else {
			reviewDueReason = tier
		}
	}

	res := &Assessment{
		Backend:         BackendGentleAI,
		RDDMode:         mode.Mode,
		RDDSource:       mode.Source,
		HeadSHA:         headSHA,
		BaseRef:         resolvedBase,
		CommittedOnly:   opts.CommittedOnly,
		Tier:            tier,
		ReviewDue:       reviewDue,
		ReviewDueReason: reviewDueReason,
		AuthoredLines:   resp.ChangedLines,
		TouchedFiles:    touched,
		CandidateSHA256: candidateHash,
	}

	if res.ReviewDue {
		matched, lenses, lReason := deriveLensesFromGentleAIReasons(resp.Reasons, touched, opts.EscalateItem, opts.EscalateReason)
		res.MatchedRiskItems = matched
		res.RecommendedLenses = lenses
		res.LensesReason = lReason
	}
	return res, nil
}

func resolveGentleAIAssessPathsAndHash(cwd, baseRef string, committedOnly bool, rawPaths json.RawMessage, targetID, headSHA string) ([]string, string) {
	var paths []string
	trimmed := bytes.TrimSpace(rawPaths)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		_ = json.Unmarshal(trimmed, &paths)
	}
	candidateHash := strings.TrimSpace(targetID)
	if paths == nil || candidateHash == "" {
		if _, _, snapFiles, _, snapHash, err := computeCandidateSnapshot(cwd, baseRef, committedOnly); err == nil {
			if paths == nil {
				paths = snapFiles
			}
			if candidateHash == "" {
				candidateHash = snapHash
			}
		}
	}
	if paths == nil {
		paths = []string{}
	}
	if candidateHash == "" {
		candidateHash = headSHA
	}
	return paths, candidateHash
}

func mapGentleAIRiskToTier(risk string) string {
	switch strings.ToLower(strings.TrimSpace(risk)) {
	case "high", "high_risk":
		return "high_risk"
	case "standard", "medium":
		return "medium"
	case "low", "passive", "":
		return "passive"
	default:
		return "medium"
	}
}

func deriveLensesFromGentleAIReasons(reasons []gentleAIAssessReason, touched []string, escalateItem int, escalateReason string) ([]string, []string, string) {
	lensSet := map[string]bool{}
	var matched []string
	seenMatched := map[string]bool{}
	addMatched := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seenMatched[s] {
			seenMatched[s] = true
			matched = append(matched, s)
		}
	}

	for _, r := range reasons {
		item := strings.TrimSpace(r.Detail)
		if item == "" {
			if r.Code != "" && r.Path != "" {
				item = fmt.Sprintf("%s (%s)", r.Code, r.Path)
			} else {
				item = firstNonEmpty(r.Code, r.Path)
			}
		}
		addMatched(item)

		lower := strings.ToLower(r.Code + " " + r.Detail)
		switch {
		case strings.Contains(lower, "data") || strings.Contains(lower, "migration") || strings.Contains(lower, "schema"):
			lensSet["review-risk"] = true
			lensSet["review-resilience"] = true
		case strings.Contains(lower, "security") || strings.Contains(lower, "auth") || strings.Contains(lower, "secret") || strings.Contains(lower, "guard") || strings.Contains(lower, "sandbox") || strings.Contains(lower, "permission"):
			lensSet["review-risk"] = true
		case strings.Contains(lower, "contract") || strings.Contains(lower, "api") || strings.Contains(lower, "cli") || strings.Contains(lower, "config"):
			lensSet["review-risk"] = true
			lensSet["review-readability"] = true
		case strings.Contains(lower, "concur") || strings.Contains(lower, "lock") || strings.Contains(lower, "race") || strings.Contains(lower, "async"):
			lensSet["review-resilience"] = true
			lensSet["review-reliability"] = true
		case strings.Contains(lower, "delivery") || strings.Contains(lower, "release") || strings.Contains(lower, "ci") || strings.Contains(lower, "install"):
			lensSet["review-risk"] = true
			lensSet["review-resilience"] = true
		case strings.Contains(lower, "test") || strings.Contains(lower, "regression") || strings.Contains(lower, "untested"):
			lensSet["review-reliability"] = true
		}
		if r.Path != "" {
			applyPathRiskLenses(r.Path, lensSet)
		}
	}

	hasProdCode := false
	for _, f := range touched {
		applyPathRiskLenses(f, lensSet)
		if !testFileRe.MatchString(f) && !passiveDocRe.MatchString(f) && !gitutil.IsGeneratedPath(f) {
			hasProdCode = true
		}
	}
	if hasProdCode {
		lensSet["review-reliability"] = true
	}

	if escalateItem >= 1 && escalateItem <= 6 {
		reason := strings.TrimSpace(escalateReason)
		if reason == "" {
			reason = "explicit parent escalation"
		}
		addMatched(fmt.Sprintf("item %d (escalated: %s)", escalateItem, reason))
		switch escalateItem {
		case 1, 2, 5:
			lensSet["review-risk"] = true
		case 3:
			lensSet["review-risk"] = true
			lensSet["review-readability"] = true
		case 4:
			lensSet["review-resilience"] = true
		case 6:
			lensSet["review-reliability"] = true
		}
	}

	if len(lensSet) == 0 {
		lensSet["review-risk"] = true
		lensSet["review-reliability"] = true
	}

	var lenses []string
	for _, l := range []string{"review-risk", "review-readability", "review-reliability", "review-resilience"} {
		if lensSet[l] {
			lenses = append(lenses, l)
		}
	}
	return matched, lenses, strings.Join(matched, "; ")
}

func applyPathRiskLenses(f string, lensSet map[string]bool) {
	if dataRiskRe.MatchString(f) {
		lensSet["review-risk"] = true
		lensSet["review-resilience"] = true
	}
	if securityRiskRe.MatchString(f) || guard.IsSensitivePath(f) {
		lensSet["review-risk"] = true
	}
	if contractRiskRe.MatchString(f) {
		lensSet["review-risk"] = true
		lensSet["review-readability"] = true
	}
	if concurRiskRe.MatchString(f) {
		lensSet["review-resilience"] = true
		lensSet["review-reliability"] = true
	}
	if deliveryRiskRe.MatchString(f) {
		lensSet["review-risk"] = true
		lensSet["review-resilience"] = true
	}
}

func validateGentleAILineageID(lineageID string) error {
	if !validGentleAILineageRe.MatchString(lineageID) {
		return fmt.Errorf("invalid gentle-ai lineage ID %q (expected ^(review|lin)-[0-9a-f]{16}$)", lineageID)
	}
	return nil
}

func gentleAISessionsDir(cwd string) (string, error) {
	gdir, err := RepoGitDir(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(gdir, "gentle-odd", "gentle-ai-sessions"), nil
}

func fallbackGentleAISessionsDir(cwd string) string {
	return filepath.Join(fallbackRepoDir(cwd), "gentle-ai-sessions")
}

func isSessionFallbackErr(err error) bool {
	if err == nil {
		return false
	}
	return isPermissionErr(err) || errors.Is(err, syscall.EROFS) || strings.Contains(strings.ToLower(err.Error()), "read-only file system")
}

var (
	gentleAISessionLocksMu sync.Mutex
	gentleAISessionLocks   = map[string]*sync.Mutex{}
)

func getGentleAISessionMutex(key string) *sync.Mutex {
	gentleAISessionLocksMu.Lock()
	defer gentleAISessionLocksMu.Unlock()
	mu, ok := gentleAISessionLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		gentleAISessionLocks[key] = mu
	}
	return mu
}

func openGentleAISessionLockFile(cwd, lineageID string) (*os.File, error) {
	sdir, err := gentleAISessionsDir(cwd)
	if err != nil {
		return nil, err
	}
	tryOpen := func(dir string) (*os.File, error) {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return nil, mkErr
		}
		_ = os.Chmod(dir, 0o700)
		lockPath := filepath.Join(dir, lineageID+".lock")
		return os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	}
	f, openErr := tryOpen(sdir)
	if openErr != nil {
		if isSessionFallbackErr(openErr) {
			return tryOpen(fallbackGentleAISessionsDir(cwd))
		}
		return nil, openErr
	}
	return f, nil
}

// withGentleAISessionLock serializes mutations to a gentle-ai session across both
// in-process goroutines and separate processes using an advisory flock.
func withGentleAISessionLock(cwd, lineageID string, fn func() error) error {
	if err := validateGentleAILineageID(lineageID); err != nil {
		return err
	}
	lockKey := fallbackGentleAISessionsDir(cwd) + "|" + lineageID
	if sdir, err := gentleAISessionsDir(cwd); err == nil {
		lockKey = filepath.Clean(sdir) + "|" + lineageID
	}
	mu := getGentleAISessionMutex(lockKey)
	mu.Lock()
	defer mu.Unlock()

	f, err := openGentleAISessionLockFile(cwd, lineageID)
	if err != nil {
		return err
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}()
	for {
		if fErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); fErr != nil {
			if errors.Is(fErr, syscall.EINTR) {
				continue
			}
			return fErr
		}
		break
	}
	return fn()
}

func saveGentleAISession(cwd string, s *gentleAISession) (string, error) {
	if s == nil {
		return "", fmt.Errorf("nil gentle-ai session")
	}
	if err := validateGentleAILineageID(s.LineageID); err != nil {
		return "", err
	}
	sdir, err := gentleAISessionsDir(cwd)
	if err != nil {
		return "", err
	}
	primary := filepath.Join(sdir, s.LineageID+".json")
	if wErr := writePrivateJSON(primary, s); wErr != nil {
		if isSessionFallbackErr(wErr) {
			fb := filepath.Join(fallbackGentleAISessionsDir(cwd), s.LineageID+".json")
			if fbErr := writePrivateJSON(fb, s); fbErr != nil {
				return "", fbErr
			}
			return fb, nil
		}
		return "", wErr
	}
	return primary, nil
}

func appendEscalateArgs(args []string, item int, reason string) []string {
	r := strings.TrimSpace(reason)
	if r == "" {
		r = "explicit parent escalation"
	}
	return append(args, "--escalate-item", strconv.Itoa(item), "--escalate-reason", r)
}

func readGentleAISessionFile(path string) (gentleAISession, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return gentleAISession{}, 0, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return gentleAISession{}, 0, err
	}
	var sess gentleAISession
	if err := json.Unmarshal(data, &sess); err != nil {
		return gentleAISession{}, 0, fmt.Errorf("parse gentle-ai session: %w", err)
	}
	if sess.RecordedLenses == nil {
		sess.RecordedLenses = map[string]LensResult{}
	}
	return sess, info.ModTime().UnixNano(), nil
}

func isFresherGentleAISession(cand *gentleAISession, candMtime int64, best *gentleAISession, bestMtime int64) bool {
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

func loadGentleAISession(cwd, lineageID string) (*gentleAISession, string, error) {
	if err := validateGentleAILineageID(lineageID); err != nil {
		return nil, "", err
	}
	sdir, err := gentleAISessionsDir(cwd)
	if err != nil {
		return nil, "", err
	}
	primary := filepath.Join(sdir, lineageID+".json")
	fallback := filepath.Join(fallbackGentleAISessionsDir(cwd), lineageID+".json")

	sess, _, rErr := readGentleAISessionFile(primary)
	if rErr == nil {
		if sess.LineageID != lineageID {
			return nil, primary, fmt.Errorf("read gentle-ai session %s: session lineage_id %q does not match filename stem %q", lineageID, sess.LineageID, lineageID)
		}
		return &sess, primary, nil
	}
	if !errors.Is(rErr, os.ErrNotExist) && !isSessionFallbackErr(rErr) {
		return nil, primary, fmt.Errorf("read gentle-ai session %s: %w", lineageID, rErr)
	}

	fbSess, _, fbErr := readGentleAISessionFile(fallback)
	if fbErr != nil {
		if !errors.Is(fbErr, os.ErrNotExist) {
			return nil, fallback, fmt.Errorf("read gentle-ai session %s: %w", lineageID, fbErr)
		}
		return nil, primary, fmt.Errorf("read gentle-ai session %s: %w", lineageID, rErr)
	}
	if fbSess.LineageID != lineageID {
		return nil, fallback, fmt.Errorf("read gentle-ai session %s: session lineage_id %q does not match filename stem %q", lineageID, fbSess.LineageID, lineageID)
	}
	return &fbSess, fallback, nil
}

func loadAllGentleAISessions(cwd string) []gentleAISession {
	type sessionEntry struct {
		sess  gentleAISession
		mtime int64
	}
	seen := map[string]sessionEntry{}
	var primaryDir string
	var dirs []string
	if sdir, err := gentleAISessionsDir(cwd); err == nil {
		primaryDir = sdir
		dirs = append(dirs, sdir)
	}
	dirs = append(dirs, fallbackGentleAISessionsDir(cwd))

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), ".json")
			fullPath := filepath.Join(dir, e.Name())
			sess, modTime, rErr := readGentleAISessionFile(fullPath)
			if rErr != nil || validateGentleAILineageID(sess.LineageID) != nil || sess.LineageID != stem {
				continue
			}
			prev, exists := seen[sess.LineageID]
			if !exists {
				seen[sess.LineageID] = sessionEntry{sess: sess, mtime: modTime}
				continue
			}
			if dir != primaryDir {
				// Primary session already loaded; never let $TMPDIR fallback override it.
				continue
			}
			prevCopy := prev.sess
			if isFresherGentleAISession(&sess, modTime, &prevCopy, prev.mtime) {
				seen[sess.LineageID] = sessionEntry{sess: sess, mtime: modTime}
			}
		}
	}

	out := make([]gentleAISession, 0, len(seen))
	for _, entry := range seen {
		out = append(out, entry.sess)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].LineageID > out[j].LineageID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

func toGentleAILens(lens string) (string, error) {
	switch strings.TrimSpace(lens) {
	case "review-risk", "risk":
		return "risk", nil
	case "review-readability", "readability":
		return "readability", nil
	case "review-reliability", "reliability":
		return "reliability", nil
	case "review-resilience", "resilience":
		return "resilience", nil
	default:
		return "", fmt.Errorf("invalid 4R lens %q", lens)
	}
}

func toGentleODDLens(lens string) string {
	switch strings.TrimSpace(lens) {
	case "risk", "review-risk":
		return "review-risk"
	case "readability", "review-readability":
		return "review-readability"
	case "reliability", "review-reliability":
		return "review-reliability"
	case "resilience", "review-resilience":
		return "review-resilience"
	default:
		return strings.TrimSpace(lens)
	}
}

func lensFindingPrefix(lens string) (string, error) {
	switch toGentleODDLens(lens) {
	case "review-risk":
		return "R1-", nil
	case "review-readability":
		return "R2-", nil
	case "review-reliability":
		return "R3-", nil
	case "review-resilience":
		return "R4-", nil
	default:
		return "", fmt.Errorf("invalid 4R lens %q", lens)
	}
}

func isUntrackedDeclarationErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "untracked files require an explicit declaration") ||
		strings.Contains(lower, "intended_untracked_selection_required")
}

func resolveUntrackedInventory(bin, cwd, baseRef string, committedOnly bool) (string, []byte, error) {
	args := []string{"review", "status", "--cwd", cwd}
	if baseRef != "" {
		args = append(args, "--base-ref", baseRef)
	}
	if committedOnly {
		args = append(args, "--committed-only")
	}
	args = append(args, "--contract", gentleAIContractV2, "--next-transition")
	raw, err := runGentleAI(bin, cwd, nil, args...)
	if err != nil {
		return "", raw, err
	}
	var resp gentleAIStatusResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", raw, fmt.Errorf("parse gentle-ai status JSON: %w", err)
	}
	inv := extractUntrackedInventory(&resp)
	return inv, raw, nil
}

func extractUntrackedInventory(resp *gentleAIStatusResponse) string {
	if resp == nil {
		return ""
	}
	return firstNonEmpty(
		resp.NextTransition.EligibleUntrackedInventory,
		resp.NextTransition.Execute.Arguments["expected-untracked-inventory"],
		resp.EligibleUntrackedInventory,
		resp.Binding["eligible_untracked_inventory"],
	)
}

func queryGentleAIStatusTransition(bin, cwd, baseRef string, committedOnly bool, untrackedInv string) (*gentleAIStatusResponse, error) {
	args := []string{"review", "status", "--cwd", cwd}
	if baseRef != "" {
		args = append(args, "--base-ref", baseRef)
	}
	if committedOnly {
		args = append(args, "--committed-only")
	}
	if untrackedInv != "" {
		args = append(args, "--untracked-scope", "exclude", "--expected-untracked-inventory", untrackedInv)
	}
	args = append(args, "--contract", gentleAIContractV2, "--next-transition")

	out, err := runGentleAI(bin, cwd, nil, args...)
	if err != nil {
		return nil, err
	}
	var resp gentleAIStatusResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("parse gentle-ai status JSON: %w", err)
	}
	return &resp, nil
}

func isAlreadyAcknowledgedStatus(resp *gentleAIStatusResponse) bool {
	if resp == nil {
		return false
	}
	if resp.NextTransition.ReasonCode == "target_already_acknowledged" || resp.Forecast.ReasonCode == "target_already_acknowledged" {
		return true
	}
	if resp.Action == "stop" && (resp.NextTransition.ReasonCode == "" || strings.Contains(resp.NextTransition.ReasonCode, "acknowledged")) {
		return true
	}
	return false
}

func gentleAIFreeze(bin, cwd, baseRef string, committedOnly bool, lenses []string, lensesReason string, escalateItem int, escalateReason string) (*Receipt, error) {
	cwd = resolveCWD(cwd)
	if len(lenses) == 0 {
		return nil, fmt.Errorf("at least one 4R lens is required")
	}
	if strings.TrimSpace(lensesReason) == "" {
		return nil, fmt.Errorf("--lenses-reason is required")
	}
	if escalateItem < 0 || escalateItem > 6 {
		return nil, fmt.Errorf("escalate-item must be between 1 and 6")
	}
	if err := validateBaseRef(baseRef); err != nil {
		return nil, err
	}

	cleanLenses := make([]string, 0, len(lenses))
	mappedLenses := make([]string, 0, len(lenses))
	seen := map[string]bool{}
	for _, l := range lenses {
		l = strings.TrimSpace(l)
		if !ValidLenses[l] {
			return nil, fmt.Errorf("invalid 4R lens %q (valid: review-risk, review-readability, review-reliability, review-resilience)", l)
		}
		if !seen[l] {
			seen[l] = true
			cleanLenses = append(cleanLenses, l)
			mapped, err := toGentleAILens(l)
			if err != nil {
				return nil, err
			}
			mappedLenses = append(mappedLenses, mapped)
		}
	}

	headSHA, resolvedBase, err := resolveGentleAIRepoRefs(cwd, baseRef, committedOnly)
	if err != nil {
		return nil, err
	}

	statusResp, err := queryGentleAIStatusTransition(bin, cwd, resolvedBase, committedOnly, "")
	if err != nil {
		if !committedOnly && isUntrackedDeclarationErr(err) {
			return nil, fmt.Errorf("untracked files exist in the working tree; refusing to silently exclude them without --committed-only (re-run with --committed-only or commit/stage untracked files first): %w", err)
		}
		return nil, err
	}

	var untrackedInv string
	if statusResp.NextTransition.ReasonCode == "intended_untracked_selection_required" || statusResp.Forecast.ReasonCode == "intended_untracked_selection_required" {
		if !committedOnly {
			return nil, fmt.Errorf("untracked files exist in the working tree; refusing to silently exclude them without --committed-only (re-run with --committed-only or commit/stage untracked files first)")
		}
		untrackedInv = extractUntrackedInventory(statusResp)
		if untrackedInv == "" {
			return nil, fmt.Errorf("gentle-ai requested untracked selection without eligible_untracked_inventory")
		}
		statusResp, err = queryGentleAIStatusTransition(bin, cwd, resolvedBase, committedOnly, untrackedInv)
		if err != nil {
			return nil, err
		}
	}

	if isAlreadyAcknowledgedStatus(statusResp) {
		return nil, fmt.Errorf("candidate is already acknowledged in gentle-ai")
	}
	if statusResp.Action == "stop" || statusResp.NextTransition.Action == "stop" {
		return nil, fmt.Errorf("gentle-ai stopped transition (%s)", firstNonEmpty(statusResp.NextTransition.ReasonCode, statusResp.Forecast.ReasonCode, "stop"))
	}

	execArgs := statusResp.NextTransition.Execute.Arguments
	binding := statusResp.Binding
	target := firstNonEmpty(execArgs["target"], binding["target"], binding["target_identity"])
	targetEvidence := firstNonEmpty(execArgs["target-evidence"], binding["target-evidence"], binding["target_evidence"])
	projection := firstNonEmpty(execArgs["projection"], binding["projection"])
	argBaseRef := firstNonEmpty(execArgs["base-ref"], binding["base-ref"], binding["base_ref"], resolvedBase)
	if err := validateBaseRef(argBaseRef); err != nil {
		return nil, err
	}
	lineageArg := firstNonEmpty(execArgs["lineage"], binding["lineage"], binding["lineage_id"])
	if committedOnly {
		if inv := firstNonEmpty(execArgs["expected-untracked-inventory"], untrackedInv); inv != "" {
			untrackedInv = inv
		}
	} else {
		untrackedInv = ""
	}

	if target == "" || targetEvidence == "" || projection == "" || lineageArg == "" {
		return nil, fmt.Errorf("gentle-ai status missing required transition arguments (target=%q evidence=%q projection=%q lineage=%q)", target, targetEvidence, projection, lineageArg)
	}

	startArgs := []string{
		"review", "start",
		"--cwd", cwd,
		"--contract", gentleAIContractV2,
		"--target", target,
		"--target-evidence", targetEvidence,
		"--projection", projection,
	}
	if argBaseRef != "" {
		startArgs = append(startArgs, "--base-ref", argBaseRef)
	}
	if committedOnly {
		startArgs = append(startArgs, "--committed-only")
	}
	if committedOnly && untrackedInv != "" {
		startArgs = append(startArgs, "--untracked-scope", "exclude", "--expected-untracked-inventory", untrackedInv)
	}
	startArgs = append(startArgs,
		"--lineage", lineageArg,
		"--lenses", strings.Join(mappedLenses, ","),
		"--lenses-reason", strings.TrimSpace(lensesReason),
	)
	if escalateItem > 0 {
		startArgs = appendEscalateArgs(startArgs, escalateItem, escalateReason)
	}
	startArgs = append(startArgs, "--consent", "granted")

	startOut, err := runGentleAI(bin, cwd, nil, startArgs...)
	if err != nil {
		return nil, err
	}
	var startResp gentleAIStartResponse
	if err := json.Unmarshal(startOut, &startResp); err != nil {
		return nil, fmt.Errorf("parse gentle-ai start JSON: %w\nraw: %s", err, strings.TrimSpace(string(startOut)))
	}
	if err := validateGentleAILineageID(startResp.LineageID); err != nil {
		return nil, err
	}

	finalBaseRef := firstNonEmpty(argBaseRef, resolvedBase)
	targetIdentity := firstNonEmpty(startResp.RepositoryContext.TargetIdentity, target)
	session := &gentleAISession{
		LineageID:         startResp.LineageID,
		TargetIdentity:    targetIdentity,
		RepositoryContext: startResp.RepositoryContext.Handle,
		Revision:          startResp.RepositoryContext.Revision,
		BaseRef:           finalBaseRef,
		HeadSHA:           headSHA,
		CommittedOnly:     committedOnly,
		Lenses:            cleanLenses,
		LensesReason:      strings.TrimSpace(lensesReason),
		ChangedPaths:      startResp.ChangedPathManifest,
		Subjects:          startResp.ArtifactSubjects,
		RecordedLenses:    map[string]LensResult{},
		Status:            "frozen",
		CreatedAt:         time.Now().UTC().Format(time.RFC3339),
	}
	if _, err := saveGentleAISession(cwd, session); err != nil {
		return nil, err
	}
	return session.toReceipt(), nil
}

func isPlaceholderEvidence(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" {
		return true
	}
	return placeholderEvidenceRe.MatchString(t)
}

func filterNonPlaceholderEvidence(ev []string) []string {
	var valid []string
	for _, item := range ev {
		if !isPlaceholderEvidence(item) {
			valid = append(valid, strings.TrimSpace(item))
		}
	}
	return valid
}

// TranslateCompactV2ToGentleAI translates one validated compact-v2 LensResult into
// gentle-ai's https://gentle-ai.dev/schema/review/reviewer/v1 JSON payload.
func TranslateCompactV2ToGentleAI(lr LensResult, lens string, inspectedPaths []string) ([]byte, error) {
	prefix, err := lensFindingPrefix(lens)
	if err != nil {
		return nil, err
	}
	validEvidence := filterNonPlaceholderEvidence(lr.Evidence)
	if len(validEvidence) == 0 {
		return nil, fmt.Errorf("evidence must contain at least one non-placeholder string")
	}

	pathSet := map[string]bool{}
	var paths []string
	addPath := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !pathSet[p] {
			pathSet[p] = true
			paths = append(paths, p)
		}
	}
	for _, p := range inspectedPaths {
		addPath(p)
	}

	collectFromFindings := len(paths) == 0
	findings := make([]gentleAIReviewerFinding, 0, len(lr.Findings))
	for _, f := range lr.Findings {
		if collectFromFindings {
			loc := strings.TrimSpace(f.Location)
			if idx := strings.Index(loc, ":"); idx > 0 {
				addPath(loc[:idx])
			} else if loc != "" {
				addPath(loc)
			}
		}
		outID := ""
		if strings.HasPrefix(f.ID, prefix) && validGentleAIFindingIDRe.MatchString(f.ID) {
			outID = f.ID
		}
		outLens := strings.TrimSpace(f.Lens)
		if outLens == "" {
			outLens = toGentleODDLens(lens)
		}
		proofRefs := append([]string(nil), f.ProofRefs...)
		if proofRefs == nil {
			proofRefs = []string{}
		}
		findings = append(findings, gentleAIReviewerFinding{
			ID:                outID,
			Lens:              outLens,
			Location:          f.Location,
			Severity:          f.Severity,
			Claim:             f.Claim,
			EvidenceClass:     f.EvidenceClass,
			CausalDisposition: f.CausalDisposition,
			ProofRefs:         proofRefs,
		})
	}
	if paths == nil {
		paths = []string{}
	}

	payload := gentleAIReviewerPayload{
		Evidence: validEvidence,
		Findings: findings,
		Inspection: gentleAIInspection{
			Paths:  paths,
			Status: "completed",
		},
	}
	return json.Marshal(payload)
}

func parseOrTranslateLensPayload(lens string, rawJSON []byte, changedPaths []string) (LensResult, []byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawJSON, &top); err != nil {
		return LensResult{}, nil, fmt.Errorf("malformed lens JSON: %w", err)
	}
	if _, hasCompact := top["review_result"]; hasCompact {
		lr, err := ValidateCompactV2(lens, rawJSON)
		if err != nil {
			return LensResult{}, nil, err
		}
		translated, err := TranslateCompactV2ToGentleAI(lr, lens, changedPaths)
		if err != nil {
			return LensResult{}, nil, err
		}
		return lr, translated, nil
	}

	// Native gentle-ai reviewer JSON ({evidence, findings, inspection})
	var native gentleAIReviewerPayload
	if err := json.Unmarshal(rawJSON, &native); err != nil {
		return LensResult{}, nil, fmt.Errorf("malformed gentle-ai reviewer JSON: %w", err)
	}
	validEv := filterNonPlaceholderEvidence(native.Evidence)
	if len(validEv) == 0 {
		return LensResult{}, nil, fmt.Errorf("native gentle-ai reviewer payload must include at least one non-placeholder evidence string")
	}
	if strings.TrimSpace(native.Inspection.Status) == "" {
		return LensResult{}, nil, fmt.Errorf("native gentle-ai reviewer payload missing inspection.status")
	}
	findings := make([]LensFinding, 0, len(native.Findings))
	for _, f := range native.Findings {
		findings = append(findings, LensFinding{
			ID:                f.ID,
			Lens:              firstNonEmpty(toGentleODDLens(f.Lens), lens),
			Location:          f.Location,
			Severity:          f.Severity,
			Claim:             f.Claim,
			EvidenceClass:     f.EvidenceClass,
			CausalDisposition: f.CausalDisposition,
			ProofRefs:         f.ProofRefs,
		})
	}
	lr := LensResult{
		Lens:     lens,
		Findings: findings,
		Evidence: validEv,
	}
	return lr, rawJSON, nil
}

func lookupGentleAISubject(subjects []gentleAIArtifactSubject, lens string) (gentleAIArtifactSubject, bool) {
	shortLens, _ := toGentleAILens(lens)
	oddLens := toGentleODDLens(lens)
	for _, s := range subjects {
		if s.Lens == shortLens || s.Lens == oddLens || s.Lens == lens {
			return s, true
		}
	}
	return gentleAIArtifactSubject{}, false
}

func gentleAIRecordLens(bin, cwd, lineageID, lens string, rawJSON []byte) (*Receipt, error) {
	cwd = resolveCWD(cwd)
	if err := validateGentleAILineageID(lineageID); err != nil {
		return nil, err
	}
	lens = strings.TrimSpace(lens)
	if !ValidLenses[lens] {
		return nil, fmt.Errorf("invalid 4R lens %q", lens)
	}

	sess, _, err := loadGentleAISession(cwd, lineageID)
	if err != nil {
		return nil, err
	}
	if sess.Status == "acknowledged" {
		return nil, fmt.Errorf("lineage %s is already acknowledged and burned", lineageID)
	}
	if sess.Status != "frozen" {
		return nil, fmt.Errorf("lineage %s cannot accept new lens results in status %q (must be frozen)", lineageID, sess.Status)
	}
	inScope := false
	for _, l := range sess.Lenses {
		if l == lens {
			inScope = true
			break
		}
	}
	if !inScope {
		return nil, fmt.Errorf("lens %q was not frozen in lineage %s", lens, lineageID)
	}
	if _, exists := sess.RecordedLenses[lens]; exists {
		return nil, fmt.Errorf("lens %q was already recorded for lineage %s and cannot be overwritten", lens, lineageID)
	}

	subj, ok := lookupGentleAISubject(sess.Subjects, lens)
	if !ok {
		return nil, fmt.Errorf("no gentle-ai artifact subject found for lens %q in lineage %s", lens, lineageID)
	}

	lr, payload, err := parseOrTranslateLensPayload(lens, rawJSON, sess.ChangedPaths)
	if err != nil {
		return nil, err
	}

	captureOut, err := runGentleAI(bin, cwd, payload,
		"review", "capture-result",
		"--cwd", cwd,
		"--lineage", sess.LineageID,
		"--target", sess.TargetIdentity,
		"--expected-revision", sess.Revision,
		"--repository-context", sess.RepositoryContext,
		"--lens", subj.Lens,
		"--order", strconv.Itoa(subj.SelectedOrder),
		"--subject-hash", subj.SubjectHash,
		"--input", "-",
	)
	if err != nil {
		return nil, err
	}

	var resp gentleAICaptureResponse
	if err := json.Unmarshal(captureOut, &resp); err != nil {
		return nil, fmt.Errorf("parse gentle-ai capture-result JSON: %w\nraw: %s", err, strings.TrimSpace(string(captureOut)))
	}

	var updated *Receipt
	err = withGentleAISessionLock(cwd, lineageID, func() error {
		latest, _, lErr := loadGentleAISession(cwd, lineageID)
		if lErr != nil {
			return lErr
		}
		if latest.Status == "acknowledged" {
			return fmt.Errorf("lineage %s is already acknowledged and burned", lineageID)
		}
		if latest.RecordedLenses == nil {
			latest.RecordedLenses = map[string]LensResult{}
		}
		if _, exists := latest.RecordedLenses[lens]; exists {
			return fmt.Errorf("lens %q was already recorded for lineage %s and cannot be overwritten", lens, lineageID)
		}
		latest.RecordedLenses[lens] = lr

		if resp.Schema == "gentle-ai.review-last-event-closure/v1" || resp.State != "" {
			if resp.State != "" && receiptStatusRank(resp.State) > receiptStatusRank(latest.Status) {
				latest.Status = resp.State
			}
			if latest.Status != "acknowledged" && resp.Acknowledgement != nil && resp.Acknowledgement.Arguments != nil {
				if v := resp.Acknowledgement.Arguments["target"]; strings.TrimSpace(v) != "" && strings.TrimSpace(latest.AckTarget) == "" {
					latest.AckTarget = v
				}
				if v := resp.Acknowledgement.Arguments["expected-revision"]; strings.TrimSpace(v) != "" && strings.TrimSpace(latest.AckExpectedRevision) == "" {
					latest.AckExpectedRevision = v
				}
				if v := resp.Acknowledgement.Arguments["token"]; strings.TrimSpace(v) != "" && strings.TrimSpace(latest.AckToken) == "" {
					latest.AckToken = v
				}
			}
		}

		if _, sErr := saveGentleAISession(cwd, latest); sErr != nil {
			return sErr
		}
		updated = latest.toReceipt()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func gentleAIAcknowledge(bin, cwd, lineageID string) (*Receipt, error) {
	cwd = resolveCWD(cwd)
	if err := validateGentleAILineageID(lineageID); err != nil {
		return nil, err
	}
	var updated *Receipt
	err := withGentleAISessionLock(cwd, lineageID, func() error {
		sess, _, err := loadGentleAISession(cwd, lineageID)
		if err != nil {
			return err
		}
		if sess.Status == "acknowledged" {
			return fmt.Errorf("lineage %s was already acknowledged (burned authority cannot be reused)", lineageID)
		}
		if sess.Status != "approved" {
			return fmt.Errorf("lineage %s cannot be acknowledged in status %q (must be approved)", lineageID, sess.Status)
		}
		if strings.TrimSpace(sess.AckTarget) == "" || strings.TrimSpace(sess.AckExpectedRevision) == "" || strings.TrimSpace(sess.AckToken) == "" {
			return fmt.Errorf("lineage %s is missing acknowledgement arguments from gentle-ai closure", lineageID)
		}

		ackOut, err := runGentleAI(bin, cwd, nil,
			"review", "acknowledge-approved",
			"--cwd", cwd,
			"--lineage", sess.LineageID,
			"--target", sess.AckTarget,
			"--expected-revision", sess.AckExpectedRevision,
			"--token", sess.AckToken,
		)
		if err != nil {
			return err
		}

		var resp gentleAIAckResponse
		if err := json.Unmarshal(ackOut, &resp); err != nil {
			return fmt.Errorf("parse gentle-ai acknowledge-approved JSON: %w\nraw: %s", err, strings.TrimSpace(string(ackOut)))
		}
		if resp.Action != "acknowledged" || (resp.Authority != "" && resp.Authority != "burned") {
			return fmt.Errorf("unexpected gentle-ai acknowledge response: action=%q authority=%q", resp.Action, resp.Authority)
		}

		sess.Status = "acknowledged"
		sess.AcknowledgedAt = time.Now().UTC().Format(time.RFC3339)
		sess.AckToken = ""
		if _, err := saveGentleAISession(cwd, sess); err != nil {
			return err
		}
		updated = sess.toReceipt()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func gentleAIStatus(bin, cwd, lineageID string) (*StatusReport, error) {
	cwd = resolveCWD(cwd)
	mode, err := gentleAIResolveMode(bin, cwd)
	if err != nil {
		return nil, err
	}
	be := ResolveBackend(cwd)
	rep := &StatusReport{
		Backend:      BackendGentleAI,
		BackendState: &be,
		Mode:         mode,
		Receipts:     []Receipt{},
	}
	if branch, bErr := gitutil.RunGit(cwd, "symbolic-ref", "-q", "--short", "HEAD"); bErr == nil && branch != "" {
		rep.Branch = branch
	}
	if _, revErr := gitutil.RunGit(cwd, "rev-parse", "--verify", "HEAD"); revErr == nil {
		if _, sErr := queryGentleAIStatusTransition(bin, cwd, "", false, ""); sErr != nil {
			if errors.Is(sErr, ErrGentleAISandboxBlocked) {
				return nil, sErr
			}
		}
	}

	if strings.TrimSpace(lineageID) != "" {
		sess, _, err := loadGentleAISession(cwd, strings.TrimSpace(lineageID))
		if err != nil {
			return nil, err
		}
		rec := sess.toReceipt()
		rep.Receipts = []Receipt{*rec}
		rep.LatestReceipt = rec
		return rep, nil
	}

	sessions := loadAllGentleAISessions(cwd)
	for _, s := range sessions {
		rep.Receipts = append(rep.Receipts, *s.toReceipt())
	}
	if len(rep.Receipts) > 0 {
		latest := rep.Receipts[0]
		rep.LatestReceipt = &latest
	}
	return rep, nil
}
