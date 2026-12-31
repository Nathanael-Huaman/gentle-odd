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
	"unicode"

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
	admissionFindingIDRe     = regexp.MustCompile(`"finding_id"\s*:\s*"([^"]+)"`)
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
		ChangedPaths:    copySortedUniquePaths(s.ChangedPaths),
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
	CostForecast    *CostForecast          `json:"cost_forecast"`
	Forecast        *Forecast              `json:"forecast"`
	StopReason      string                 `json:"stop_reason"`
	Reasons         []gentleAIAssessReason `json:"reasons"`
	Candidate       struct {
		Kind           string `json:"kind"`
		BaseRef        string `json:"base_ref"`
		Consumed       bool   `json:"consumed"`
		TargetIdentity string `json:"target_identity"`
	} `json:"candidate"`
}

type gentleAIStatusResponse struct {
	Action                     string                 `json:"action"`
	ActionDisposition          string                 `json:"action_disposition"`
	TargetIdentity             string                 `json:"target_identity"`
	EligibleUntrackedInventory string                 `json:"eligible_untracked_inventory"`
	Forecast                   Forecast               `json:"forecast"`
	Receipt                    json.RawMessage        `json:"receipt"`
	CostForecast               *CostForecast          `json:"cost_forecast"`
	Binding                    map[string]string      `json:"binding"`
	NextTransition             gentleAINextTransition `json:"next_transition"`
}

type gentleAINextTransition struct {
	Kind                       string `json:"kind"`
	Action                     string `json:"action"`
	ReasonCode                 string `json:"reason_code"`
	EligibleUntrackedInventory string `json:"eligible_untracked_inventory"`
	Execute                    struct {
		Arguments gentleAIArgMap    `json:"arguments"`
		Binding   map[string]string `json:"binding"`
	} `json:"execute"`
	Collect      *gentleAICollect  `json:"collect"`
	Continuation *StopContinuation `json:"continuation"`
}

type gentleAICollect struct {
	Inputs []gentleAICollectInput `json:"inputs"`
}

type gentleAICollectInput struct {
	Name             string                       `json:"name"`
	Schema           string                       `json:"schema"`
	CaptureOperation string                       `json:"capture_operation"`
	Arguments        []gentleAITransitionArgument `json:"arguments"`
	Submission       *gentleAISubmission          `json:"submission"`
	ArtifactSubject  json.RawMessage              `json:"artifact_subject"`
}

type gentleAITransitionArgument struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Token string `json:"token"`
}

type gentleAISubmission struct {
	OperationToken string                   `json:"operation_token"`
	ArgumentTokens []string                 `json:"argument_tokens"`
	Values         []CaptureSubmissionValue `json:"values"`
	Value          *CaptureSubmissionValue  `json:"value"`
}

func (s *gentleAISubmission) toCaptureSubmission() *CaptureSubmission {
	if s == nil {
		return nil
	}
	vals := append([]CaptureSubmissionValue(nil), s.Values...)
	if s.Value != nil && len(vals) == 0 {
		vals = []CaptureSubmissionValue{*s.Value}
	}
	return &CaptureSubmission{OperationToken: s.OperationToken, ArgumentTokens: append([]string(nil), s.ArgumentTokens...), Values: vals}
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

func gentleAIResolveModeWithTimeout(bin, cwd string, timeout time.Duration) (RDDModeState, error) {
	cwd = resolveCWD(cwd)
	if timeout <= 0 {
		timeout = gentleAIModeTimeout
	}
	out, err := runGentleAIWithTimeout(bin, cwd, timeout, nil, "review", "mode", "status", "--cwd", cwd, "--json")
	if err != nil {
		return RDDModeState{}, err
	}
	return parseGentleAIModeOutput(out)
}

func gentleAIResolveMode(bin, cwd string) (RDDModeState, error) {
	return gentleAIResolveModeWithTimeout(bin, cwd, gentleAIModeTimeout)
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
	_ = os.Remove(statuslineModeCachePath(cwd))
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

	if resp.CostForecast != nil && !resp.CostForecast.IsEmpty() {
		res.CostForecast = resp.CostForecast
	}
	if resp.Forecast != nil && !resp.Forecast.IsEmpty() {
		res.Forecast = resp.Forecast.Visible()
	}
	if strings.TrimSpace(resp.StopReason) != "" {
		res.StopReason = strings.TrimSpace(resp.StopReason)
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

// statusSurface extracts the S3 forecast/stop/pending-slot surface from a
// gentle-ai status envelope without dropping typed stop detail.
func statusSurface(resp *gentleAIStatusResponse) (fc *Forecast, stopReason string, cont *StopContinuation, slots []PendingSlot) {
	if resp == nil {
		return nil, "", nil, nil
	}
	if !resp.Forecast.IsEmpty() {
		fc = resp.Forecast.Visible()
	}
	isStop := resp.Action == "stop" || resp.NextTransition.Kind == "stop" || (resp.NextTransition.Action == "stop" && resp.NextTransition.Kind == "")
	if isStop {
		fcReason, fcAction := "", ""
		if fc != nil {
			fcReason, fcAction = fc.ReasonCode, fc.Action
		}
		stopReason = firstNonEmpty(resp.NextTransition.ReasonCode, fcReason, fcAction)
		if resp.NextTransition.Continuation != nil {
			cont = resp.NextTransition.Continuation
		}
	}
	if resp.NextTransition.Collect != nil {
		for _, in := range resp.NextTransition.Collect.Inputs {
			role := ""
			if in.CaptureOperation == "review.capture-refuter" {
				role = "refuter"
			} else if in.CaptureOperation == "review.capture-validation" {
				role = "targeted-validator"
			} else {
				continue
			}
			binding := map[string]string{}
			for _, a := range in.Arguments {
				if a.Name != "" {
					binding[a.Name] = a.Value
				}
			}
			slots = append(slots, PendingSlot{Name: in.Name, Role: role, Lens: role, CaptureOperation: in.CaptureOperation, Schema: in.Schema, Binding: binding, Submission: in.Submission.toCaptureSubmission()})
		}
	}
	return fc, stopReason, cont, slots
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
	if statusResp.Action == "stop" || statusResp.NextTransition.Action == "stop" || statusResp.NextTransition.Kind == "stop" {
		_, stopReason, cont, _ := statusSurface(statusResp)
		reason := firstNonEmpty(stopReason, "stop")
		if cont != nil && strings.TrimSpace(cont.Command) != "" {
			return nil, fmt.Errorf("gentle-ai stopped transition (%s): continuation: %s", reason, cont.Command)
		}
		return nil, fmt.Errorf("gentle-ai stopped transition (%s)", reason)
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
		return nil, enrichReviewStartError(err)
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

// normalizeGentleAIPathRef strips only a safe synthetic candidate-created-path:
// prefix (and an optional single leading ./) when the remainder is a clean
// repo-relative <path>:<line[-end]>. Unsafe or malformed inputs are returned
// unchanged so gentle-ai rejects them fail-closed.
func normalizeGentleAIPathRef(ref string) string {
	if ref == "" || strings.Contains(ref, ",") {
		return ref
	}
	for _, r := range ref {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ref
		}
	}
	rem := ref
	hasPrefix := false
	if strings.HasPrefix(rem, "candidate-created-path:") {
		rem = strings.TrimPrefix(rem, "candidate-created-path:")
		hasPrefix = true
	}
	if strings.HasPrefix(rem, "./") {
		rem = strings.TrimPrefix(rem, "./")
		hasPrefix = true
	}
	if !hasPrefix {
		return ref
	}
	idx := strings.LastIndex(rem, ":")
	if idx <= 0 {
		return ref
	}
	pathPart := rem[:idx]
	linePart := rem[idx+1:]
	if !isValidRepoRelProofPath(pathPart) || !isValidProofLineOrRange(linePart) {
		return ref
	}
	return pathPart + ":" + linePart
}

func normalizeFindingsForGentleAI(findings []LensFinding) bool {
	changed := false
	for i := range findings {
		normLoc := normalizeGentleAIPathRef(findings[i].Location)
		if normLoc != findings[i].Location {
			findings[i].Location = normLoc
			changed = true
		}
		if len(findings[i].ProofRefs) > 0 {
			normRefs := make([]string, len(findings[i].ProofRefs))
			for j, pr := range findings[i].ProofRefs {
				np := normalizeGentleAIPathRef(pr)
				normRefs[j] = np
				if np != pr {
					changed = true
				}
			}
			findings[i].ProofRefs = normRefs
		}
	}
	return changed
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
		normLoc := normalizeGentleAIPathRef(f.Location)
		if collectFromFindings {
			loc := strings.TrimSpace(normLoc)
			if idx := strings.LastIndex(loc, ":"); idx > 0 && isValidProofLineOrRange(loc[idx+1:]) {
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
		proofRefs := make([]string, len(f.ProofRefs))
		for j, pr := range f.ProofRefs {
			proofRefs[j] = normalizeGentleAIPathRef(pr)
		}
		findings = append(findings, gentleAIReviewerFinding{
			ID:                outID,
			Lens:              outLens,
			Location:          normLoc,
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

func normalizeRawFindingsJSON(rawFindings json.RawMessage) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(rawFindings)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return rawFindings, false, nil
	}
	var rawList []map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawList); err != nil {
		return rawFindings, false, nil
	}
	changed := false
	for i := range rawList {
		item := rawList[i]
		if item == nil {
			continue
		}
		if locRaw, hasLoc := item["location"]; hasLoc {
			if lt := bytes.TrimSpace(locRaw); len(lt) > 0 && lt[0] == '"' {
				var loc string
				if err := json.Unmarshal(lt, &loc); err == nil {
					if normLoc := normalizeGentleAIPathRef(loc); normLoc != loc {
						locBytes, mErr := json.Marshal(normLoc)
						if mErr != nil {
							return nil, false, mErr
						}
						item["location"] = locBytes
						changed = true
					}
				}
			}
		}
		if prRaw, hasPR := item["proof_refs"]; hasPR {
			if pt := bytes.TrimSpace(prRaw); len(pt) > 0 && pt[0] == '[' {
				var rawPRs []json.RawMessage
				if err := json.Unmarshal(pt, &rawPRs); err == nil {
					prChanged := false
					for j := range rawPRs {
						et := bytes.TrimSpace(rawPRs[j])
						if len(et) == 0 || et[0] != '"' {
							continue
						}
						var pr string
						if err := json.Unmarshal(et, &pr); err == nil {
							if normPR := normalizeGentleAIPathRef(pr); normPR != pr {
								prBytes, mErr := json.Marshal(normPR)
								if mErr != nil {
									return nil, false, mErr
								}
								rawPRs[j] = prBytes
								prChanged = true
							}
						}
					}
					if prChanged {
						prsBytes, mErr := json.Marshal(rawPRs)
						if mErr != nil {
							return nil, false, mErr
						}
						item["proof_refs"] = prsBytes
						changed = true
					}
				}
			}
		}
	}
	if !changed {
		return rawFindings, false, nil
	}
	out, err := json.Marshal(rawList)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func normalizeCompactV2PayloadForGentleAI(extracted []byte, top map[string]json.RawMessage) ([]byte, error) {
	if rawRR, hasCompact := top["review_result"]; hasCompact {
		rrTrim := bytes.TrimSpace(rawRR)
		if len(rrTrim) == 0 || rrTrim[0] != '{' {
			return extracted, nil
		}
		var rr map[string]json.RawMessage
		if err := json.Unmarshal(rrTrim, &rr); err != nil {
			return extracted, nil
		}
		rawLRs, hasLRs := rr["lens_results"]
		if !hasLRs {
			return extracted, nil
		}
		lrsTrim := bytes.TrimSpace(rawLRs)
		if len(lrsTrim) == 0 || lrsTrim[0] != '[' {
			return extracted, nil
		}
		var lrs []map[string]json.RawMessage
		if err := json.Unmarshal(lrsTrim, &lrs); err != nil {
			return extracted, nil
		}
		changed := false
		for i := range lrs {
			if lrs[i] == nil {
				continue
			}
			fRaw, hasF := lrs[i]["findings"]
			if !hasF {
				continue
			}
			normF, fChanged, err := normalizeRawFindingsJSON(fRaw)
			if err != nil {
				return nil, err
			}
			if fChanged {
				lrs[i]["findings"] = normF
				changed = true
			}
		}
		if !changed {
			return extracted, nil
		}
		lrsBytes, err := json.Marshal(lrs)
		if err != nil {
			return nil, err
		}
		rr["lens_results"] = lrsBytes
		rrBytes, err := json.Marshal(rr)
		if err != nil {
			return nil, err
		}
		topCopy := make(map[string]json.RawMessage, len(top))
		for k, v := range top {
			topCopy[k] = v
		}
		topCopy["review_result"] = rrBytes
		return json.Marshal(topCopy)
	}
	if rawF, hasF := top["findings"]; hasF {
		normF, fChanged, err := normalizeRawFindingsJSON(rawF)
		if err != nil {
			return nil, err
		}
		if !fChanged {
			return extracted, nil
		}
		topCopy := make(map[string]json.RawMessage, len(top))
		for k, v := range top {
			topCopy[k] = v
		}
		topCopy["findings"] = normF
		return json.Marshal(topCopy)
	}
	return extracted, nil
}

func validateGentleAIFindingLocations(findings []LensFinding) error {
	for i, f := range findings {
		if !isValidProofRef(f.Location) {
			return fmt.Errorf("finding %d invalid location %q", i, f.Location)
		}
	}
	return nil
}

func parseOrTranslateLensPayload(lens string, rawJSON []byte, changedPaths []string) (LensResult, []byte, error) {
	extracted, err := extractLensPayloadObject(rawJSON)
	if err != nil {
		return LensResult{}, nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(extracted, &top); err != nil {
		return LensResult{}, nil, fmt.Errorf("malformed lens JSON: %w", err)
	}
	_, hasCompact := top["review_result"]
	_, hasInspection := top["inspection"]
	_, hasFindings := top["findings"]

	if hasCompact || (!hasInspection && hasFindings) {
		normExtracted, err := normalizeCompactV2PayloadForGentleAI(extracted, top)
		if err != nil {
			return LensResult{}, nil, err
		}
		lr, err := ValidateCompactV2(lens, normExtracted)
		if err != nil {
			return LensResult{}, nil, err
		}
		normalizeFindingsForGentleAI(lr.Findings)
		if err := validateGentleAIFindingLocations(lr.Findings); err != nil {
			return LensResult{}, nil, err
		}
		translated, err := TranslateCompactV2ToGentleAI(lr, lens, changedPaths)
		if err != nil {
			return LensResult{}, nil, err
		}
		return lr, translated, nil
	}

	if !hasInspection {
		return LensResult{}, nil, fmt.Errorf("lens payload missing review_result, inspection, or findings")
	}

	// Native gentle-ai reviewer JSON ({evidence, findings, inspection})
	rawFindings, ok := top["findings"]
	if !ok {
		return LensResult{}, nil, fmt.Errorf("native gentle-ai reviewer payload missing findings array")
	}
	if trimmedFindings := bytes.TrimSpace(rawFindings); len(trimmedFindings) == 0 || trimmedFindings[0] != '[' {
		return LensResult{}, nil, fmt.Errorf("native gentle-ai reviewer payload findings must be a JSON array")
	}
	var native gentleAIReviewerPayload
	if err := json.Unmarshal(extracted, &native); err != nil {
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
	normalizedFindings := normalizeFindingsForGentleAI(findings)
	if err := validateFindings(findings); err != nil {
		return LensResult{}, nil, err
	}
	if err := validateGentleAIFindingLocations(findings); err != nil {
		return LensResult{}, nil, err
	}
	outPayload := extracted
	if normalizedFindings {
		normFindingsRaw, _, nErr := normalizeRawFindingsJSON(top["findings"])
		if nErr != nil {
			return LensResult{}, nil, nErr
		}
		top["findings"] = normFindingsRaw
		var mErr error
		outPayload, mErr = json.Marshal(top)
		if mErr != nil {
			return LensResult{}, nil, mErr
		}
	}
	lr := LensResult{
		Lens:     lens,
		Findings: findings,
		Evidence: validEv,
	}
	return lr, outPayload, nil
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

func enrichReviewStartError(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "lens_context_budget_exceeded") {
		return fmt.Errorf("%w; hint: split this candidate into chronological commit-range slices of ~400 authored lines per slice on a unique temporary slice branch (e.g. rdd-slice-<shortsha>-<i>), and delete the temporary slice branch on cleanup", err)
	}
	return err
}

func isProofPathOutOfScopeErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "proof_path_out_of_scope") || strings.Contains(lower, "reviewer artifact admission out_of_scope")
}

func extractFindingLocationPath(loc string) string {
	s := strings.TrimSpace(loc)
	s = strings.TrimPrefix(s, "candidate-created-path:")
	s = strings.TrimPrefix(s, "./")
	if idx := strings.LastIndex(s, ":"); idx > 0 && isValidProofLineOrRange(s[idx+1:]) {
		s = s[:idx]
	}
	return s
}

func formatOutOfScopeDiagnostics(findings []LensFinding, changedPaths []string) string {
	if len(changedPaths) == 0 || len(findings) == 0 {
		return ""
	}
	normalizedChanged := make([]string, 0, len(changedPaths))
	for _, p := range changedPaths {
		normalizedChanged = append(normalizedChanged, strings.TrimPrefix(strings.TrimSpace(p), "./"))
	}
	cleanChanged := copySortedUniquePaths(normalizedChanged)
	if len(cleanChanged) == 0 {
		return ""
	}
	inScope := make(map[string]bool, len(cleanChanged))
	for _, cp := range cleanChanged {
		inScope[cp] = true
	}
	var outOfScopeLocs []string
	var outOfScopeProofRefs []string
	seenOutOfScopeRef := map[string]bool{}
	for _, f := range findings {
		id := firstNonEmpty(f.ID, "<none>")
		fp := extractFindingLocationPath(f.Location)
		if fp != "" && !inScope[fp] {
			outOfScopeLocs = append(outOfScopeLocs, fmt.Sprintf("%s=%s", id, fp))
		}
		for _, pr := range f.ProofRefs {
			pp := extractFindingLocationPath(pr)
			if pp != "" && !inScope[pp] {
				entry := fmt.Sprintf("%s=%s", id, pp)
				if !seenOutOfScopeRef[entry] {
					seenOutOfScopeRef[entry] = true
					outOfScopeProofRefs = append(outOfScopeProofRefs, entry)
				}
			}
		}
	}
	if len(outOfScopeLocs) == 0 && len(outOfScopeProofRefs) == 0 {
		return ""
	}
	const maxFrozenPathsInError = 20
	display := cleanChanged
	extraSuffix := ""
	if len(display) > maxFrozenPathsInError {
		extra := len(display) - maxFrozenPathsInError
		display = display[:maxFrozenPathsInError]
		extraSuffix = fmt.Sprintf(", ... (+%d more)", extra)
	}
	var diagParts []string
	if len(outOfScopeLocs) > 0 {
		diagParts = append(diagParts, fmt.Sprintf("out_of_scope_locations=[%s]", strings.Join(outOfScopeLocs, ", ")))
	}
	if len(outOfScopeProofRefs) > 0 {
		diagParts = append(diagParts, fmt.Sprintf("out_of_scope_proof_refs=[%s]", strings.Join(outOfScopeProofRefs, ", ")))
	}
	diagParts = append(diagParts, fmt.Sprintf("frozen_changed_paths=[%s%s]", strings.Join(display, ", "), extraSuffix))
	return strings.Join(diagParts, "; ")
}

func enrichCaptureResultError(err error, lr LensResult, changedPaths []string) error {
	if !isProofPathOutOfScopeErr(err) {
		return err
	}
	const formatHint = "expected format: <repo-relative-path>:<line[-end]> (bare repo-relative path; never use synthetic prefixes like candidate-created-path:, changed-hunk:, or ./)"
	var diagIDs []string
	seenDiagID := map[string]bool{}
	for _, m := range admissionFindingIDRe.FindAllStringSubmatch(err.Error(), -1) {
		if len(m) == 2 {
			id := strings.TrimSpace(m[1])
			if id != "" && !seenDiagID[id] {
				seenDiagID[id] = true
				diagIDs = append(diagIDs, id)
			}
		}
	}
	var matched []LensFinding
	if len(diagIDs) > 0 {
		for _, id := range diagIDs {
			for _, f := range lr.Findings {
				if f.ID == id {
					matched = append(matched, f)
				}
			}
		}
	}
	if len(matched) == 0 {
		matched = lr.Findings
	}
	scopeDiag := formatOutOfScopeDiagnostics(lr.Findings, changedPaths)
	var parts []string
	if len(matched) > 0 {
		details := make([]string, 0, len(matched))
		for _, f := range matched {
			id := firstNonEmpty(f.ID, "<none>")
			details = append(details, fmt.Sprintf("id=%s location=%s proof_refs=[%s]", id, f.Location, strings.Join(f.ProofRefs, ", ")))
		}
		parts = append(parts, "submitted finding(s): "+strings.Join(details, "; "))
	}
	if scopeDiag != "" {
		parts = append(parts, scopeDiag)
	}
	parts = append(parts, formatHint)
	return fmt.Errorf("%w; %s", err, strings.Join(parts, "; "))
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
		return nil, enrichCaptureResultError(err, lr, sess.ChangedPaths)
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
		attachStatusSurfaceToReceipt(bin, cwd, lineageID, updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// attachStatusSurfaceToReceipt best-effort refreshes forecast/stop/pending
// slots on a receipt from fresh provider status. Failures leave the receipt
// untouched — the capture already succeeded.
func attachStatusSurfaceToReceipt(bin, cwd, lineageID string, rec *Receipt) {
	if rec == nil {
		return
	}
	resp, err := queryGentleAIStatusSurface(bin, cwd, lineageID)
	if err != nil || resp == nil {
		return
	}
	fc, stopReason, cont, slots := statusSurface(resp)
	rec.Forecast = fc
	rec.StopReason = stopReason
	rec.StopContinuation = cont
	if cont != nil && strings.TrimSpace(cont.Command) != "" {
		rec.StopDetail = cont.Command
	}
	rec.PendingSlots = slots
	if resp.CostForecast != nil && !resp.CostForecast.IsEmpty() {
		rec.CostForecast = resp.CostForecast
	}
}

func queryGentleAIStatusSurface(bin, cwd, lineageID string) (*gentleAIStatusResponse, error) {
	args := []string{"review", "status", "--cwd", cwd}
	if strings.TrimSpace(lineageID) != "" {
		args = append(args, "--lineage", strings.TrimSpace(lineageID))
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

// normalizeRoleSlot maps every accepted spelling of a provider role slot to
// its canonical routing key: refuter | targeted-validator.
func normalizeRoleSlot(role string) (string, error) {
	switch strings.TrimSpace(role) {
	case "refuter", "review-refuter":
		return "refuter", nil
	case "targeted-validator", "review-validator", "validator":
		return "targeted-validator", nil
	default:
		return "", fmt.Errorf("invalid role slot %q (valid: refuter, targeted-validator, review-refuter, review-validator)", role)
	}
}

func isRoleLens(lens string) bool {
	_, err := normalizeRoleSlot(lens)
	return err == nil
}

func validateNoOptionInjection(field, value string) error {
	// Check the raw value BEFORE trimming: a leading/trailing CR/LF/NUL would
	// otherwise be stripped by TrimSpace and slip into newline-delimited
	// authorization envelopes as an injected extra line.
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("invalid %s %q: must be non-empty and must not start with '-' or contain newlines", field, value)
	}
	v := strings.TrimSpace(value)
	if v == "" || strings.HasPrefix(v, "-") {
		return fmt.Errorf("invalid %s %q: must be non-empty and must not start with '-' or contain newlines", field, value)
	}
	return nil
}

func gentleAIRecordRole(bin, cwd, lineageID, role, target, expectedRevision, repositoryContext, requestHash string, payload []byte) (*Receipt, error) {
	if err := validateGentleAILineageID(lineageID); err != nil {
		return nil, err
	}
	canonical, err := normalizeRoleSlot(role)
	if err != nil {
		return nil, err
	}
	for field, v := range map[string]string{"target": target, "expected-revision": expectedRevision, "lineage": lineageID} {
		if err := validateNoOptionInjection(field, v); err != nil {
			return nil, err
		}
	}
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, fmt.Errorf("role payload is empty")
	}
	verb := "capture-refuter"
	if canonical == "targeted-validator" {
		verb = "capture-validation"
		if err := validateNoOptionInjection("request-hash", requestHash); err != nil {
			return nil, err
		}
	}
	// Validate the provider role schema locally so a doomed invocation never
	// burns authority: refuter needs refuter_request_hash + results[];
	// validator needs targeted_validation_request_hash + correction_target_identity.
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(payload, &probe); err != nil {
		return nil, fmt.Errorf("malformed provider role JSON: %w", err)
	}
	if canonical == "refuter" {
		if _, ok := probe["refuter_request_hash"]; !ok {
			return nil, fmt.Errorf("refuter payload missing refuter_request_hash")
		}
		if _, ok := probe["results"]; !ok {
			return nil, fmt.Errorf("refuter payload missing results")
		}
	} else {
		if _, ok := probe["targeted_validation_request_hash"]; !ok {
			return nil, fmt.Errorf("validator payload missing targeted_validation_request_hash")
		}
		if _, ok := probe["correction_target_identity"]; !ok {
			return nil, fmt.Errorf("validator payload missing correction_target_identity")
		}
	}
	args := []string{"review", verb, "--cwd", cwd, "--lineage", lineageID, "--target", target, "--expected-revision", expectedRevision, "--input", "-"}
	if canonical == "targeted-validator" {
		args = append(args, "--request-hash", requestHash)
	}
	if strings.TrimSpace(repositoryContext) != "" {
		if err := validateNoOptionInjection("repository-context", repositoryContext); err != nil {
			return nil, err
		}
		args = append(args, "--repository-context", repositoryContext)
	}
	// gentle-ai 5.2.0 requires --agent when --input is used (host-relay submissions).
	args = append(args, "--agent", "gentle-odd")
	out, err := runGentleAI(bin, cwd, payload, args...)
	if err != nil {
		return nil, err
	}
	var resp gentleAICaptureResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("parse gentle-ai %s JSON: %w\nraw: %s", verb, err, strings.TrimSpace(string(out)))
	}
	// Update the local session mirror when one exists: record the role result
	// and, when this capture closed the lineage, capture ack tokens.
	sess, _, sErr := loadGentleAISession(cwd, lineageID)
	if sErr != nil {
		rec := &Receipt{Backend: BackendGentleAI, LineageID: lineageID, Status: firstNonEmpty(resp.State, "frozen"), CandidateSHA256: target, CostForecast: nil}
		attachStatusSurfaceToReceipt(bin, cwd, lineageID, rec)
		return rec, nil
	}
	updated, uErr := applyRoleCaptureToSession(cwd, sess, canonical, resp)
	if uErr != nil {
		return nil, uErr
	}
	attachStatusSurfaceToReceipt(bin, cwd, lineageID, updated)
	return updated, nil
}

func applyRoleCaptureToSession(cwd string, sess *gentleAISession, role string, resp gentleAICaptureResponse) (*Receipt, error) {
	var updated *Receipt
	err := withGentleAISessionLock(cwd, sess.LineageID, func() error {
		latest, _, lErr := loadGentleAISession(cwd, sess.LineageID)
		if lErr != nil {
			return lErr
		}
		if latest.RecordedLenses == nil {
			latest.RecordedLenses = map[string]LensResult{}
		}
		// Role results are not 4R lenses; keep them out of RecordedLenses so the
		// frozen-lens completeness check in RecordLens stays truthful. The
		// provider authority already admitted the role verdict.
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

// MaintenanceOptions carries the explicit, human-supplied inputs for the
// destructive maintenance verbs. Confirm must be true; the adapter never
// invents an actor, reason, lineage, or authorization binding.
type MaintenanceOptions struct {
	Lineage                     string
	Actor                       string
	Reason                      string
	Confirm                     bool
	SuccessorLineage            string
	ExpectedPredecessorRevision string
	Disposition                 string
	ExpectedRevision            string
	SnapshotIdentity            string
	CapturedLensResults         []string
	FindingsPresent             bool
	BaseRef                     string
	CommittedOnly               bool
}

func validateMaintenanceCommon(op string, opts MaintenanceOptions) error {
	if !opts.Confirm {
		return fmt.Errorf("rdd %s requires explicit --confirm", op)
	}
	for field, v := range map[string]string{"lineage": opts.Lineage, "actor": opts.Actor, "reason": opts.Reason} {
		if err := validateNoOptionInjection(field, v); err != nil {
			return err
		}
	}
	return nil
}

func gentleAIReclaim(bin, cwd string, opts MaintenanceOptions) (json.RawMessage, error) {
	if err := validateMaintenanceCommon("reset", opts); err != nil {
		return nil, err
	}
	if err := validateGentleAILineageID(opts.Lineage); err != nil {
		return nil, err
	}
	out, err := runGentleAI(bin, cwd, nil, "review", "reclaim", "--cwd", cwd, "--lineage", opts.Lineage, "--actor", opts.Actor, "--reason", opts.Reason)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(out)), nil
}

// trimmedMaintenanceOpts returns a copy of opts with the user-supplied
// string fields trimmed. Callers validate the RAW values first (rejecting
// CR/LF/NUL anywhere, including edges TrimSpace would strip); the trimmed
// copy is then used for BOTH the CLI flags and the authorization envelope
// so the two can never diverge on leading/trailing spaces.
func trimmedMaintenanceOpts(opts MaintenanceOptions) MaintenanceOptions {
	opts.Lineage = strings.TrimSpace(opts.Lineage)
	opts.Actor = strings.TrimSpace(opts.Actor)
	opts.Reason = strings.TrimSpace(opts.Reason)
	opts.SuccessorLineage = strings.TrimSpace(opts.SuccessorLineage)
	opts.ExpectedPredecessorRevision = strings.TrimSpace(opts.ExpectedPredecessorRevision)
	opts.ExpectedRevision = strings.TrimSpace(opts.ExpectedRevision)
	opts.SnapshotIdentity = strings.TrimSpace(opts.SnapshotIdentity)
	opts.BaseRef = strings.TrimSpace(opts.BaseRef)
	trimmed := make([]string, len(opts.CapturedLensResults))
	for i, v := range opts.CapturedLensResults {
		trimmed[i] = strings.TrimSpace(v)
	}
	opts.CapturedLensResults = trimmed
	return opts
}

func gentleAIRecover(bin, cwd string, opts MaintenanceOptions) (json.RawMessage, error) {
	if err := validateMaintenanceCommon("recover", opts); err != nil {
		return nil, err
	}
	// Validate the RAW predecessor revision BEFORE TrimSpace (and before any
	// gentle-ai invocation): a leading/trailing CR/LF would otherwise be
	// stripped and slip into the newline-delimited recovery envelope.
	if err := validateNoOptionInjection("expected-predecessor-revision", opts.ExpectedPredecessorRevision); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.ExpectedPredecessorRevision) == "" {
		return nil, fmt.Errorf("rdd recover requires --expected-predecessor-revision (must be non-empty)")
	}
	if err := validateNoOptionInjection("successor-lineage", opts.SuccessorLineage); err != nil {
		return nil, err
	}
	// Validate the trimmed lineage/successor: raw CR/LF/NUL were already
	// rejected above (validateMaintenanceCommon / successor check), so a
	// padded-but-clean " review-... " is valid and must not fail the regex.
	trimmed := trimmedMaintenanceOpts(opts)
	if err := validateGentleAILineageID(trimmed.Lineage); err != nil {
		return nil, err
	}
	if err := validateGentleAILineageID(trimmed.SuccessorLineage); err != nil {
		return nil, err
	}
	// Read fresh status first (fail-closed): recover requires the provider's
	// own disposition + target identity + predecessor revision. Never invent.
	statusResp, err := queryGentleAIStatusSurface(bin, cwd, trimmed.Lineage)
	if err != nil {
		return nil, fmt.Errorf("rdd recover requires fresh gentle-ai status for lineage %s: %w", trimmed.Lineage, err)
	}
	disposition := strings.TrimSpace(opts.Disposition)
	if statusResp.ActionDisposition != "" {
		if disposition != "" && disposition != statusResp.ActionDisposition {
			return nil, fmt.Errorf("rdd recover disposition %q does not match provider disposition %q; resubmit with the provider disposition", disposition, statusResp.ActionDisposition)
		}
		disposition = statusResp.ActionDisposition
	}
	if disposition == "" {
		return nil, fmt.Errorf("rdd recover requires --disposition (scope_changed|invalidated|escalated); gentle-ai status for lineage %s published no action_disposition", opts.Lineage)
	}
	switch disposition {
	case "scope_changed", "invalidated", "escalated":
	default:
		return nil, fmt.Errorf("rdd recover disposition %q is invalid (scope_changed|invalidated|escalated)", disposition)
	}
	predecessorRevision := trimmed.ExpectedPredecessorRevision
	args := []string{"review", "recover", "--cwd", cwd,
		"--predecessor-lineage", trimmed.Lineage,
		"--expected-predecessor-revision", predecessorRevision,
		"--successor-lineage", trimmed.SuccessorLineage,
		"--disposition", disposition,
		"--actor", trimmed.Actor,
		"--reason", trimmed.Reason,
	}
	// --base-ref and --committed-only are a strict pair: either without the
	// other fails closed (never auto-added, never silently dropped).
	hasBaseRef := strings.TrimSpace(opts.BaseRef) != ""
	if hasBaseRef && !opts.CommittedOnly {
		return nil, fmt.Errorf("rdd recover --base-ref requires explicit --committed-only")
	}
	if opts.CommittedOnly && !hasBaseRef {
		return nil, fmt.Errorf("rdd recover --committed-only requires --base-ref")
	}
	if hasBaseRef {
		if err := validateBaseRef(opts.BaseRef); err != nil {
			return nil, err
		}
		args = append(args, "--base-ref", opts.BaseRef, "--committed-only")
	}
	if statusResp.TargetIdentityForRecover() != "" {
		auth := nativeReviewRecoverAuthorization(trimmedMaintenanceOpts(opts), predecessorRevision, statusResp.TargetIdentityForRecover())
		args = append(args, "--maintainer-authorization", auth)
	}
	out, err := runGentleAI(bin, cwd, nil, args...)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(out)), nil
}

func (r *gentleAIStatusResponse) TargetIdentityForRecover() string {
	// The v9 envelope carries target_identity at the top level; the mock/legacy
	// binding map may carry it too. Read both, never invent.
	if r == nil {
		return ""
	}
	if strings.TrimSpace(r.TargetIdentity) != "" {
		return r.TargetIdentity
	}
	if v := r.Binding["target_identity"]; strings.TrimSpace(v) != "" {
		return v
	}
	return ""
}

func nativeReviewRecoverAuthorization(opts MaintenanceOptions, predecessorRevision, targetIdentity string) string {
	return strings.Join([]string{
		"gentle-ai.review-recovery-authorization/v1",
		"predecessor_lineage=" + strings.TrimSpace(opts.Lineage),
		"predecessor_revision=" + predecessorRevision,
		"target_identity=" + targetIdentity,
		"actor=" + strings.TrimSpace(opts.Actor),
		"reason=" + strings.TrimSpace(opts.Reason),
	}, "\n")
}

func gentleAIAbandon(bin, cwd string, opts MaintenanceOptions) (json.RawMessage, error) {
	if err := validateMaintenanceCommon("abandon", opts); err != nil {
		return nil, err
	}
	trimmed := trimmedMaintenanceOpts(opts)
	if trimmed.Reason != "operator_disposition" && trimmed.Reason != "retired_schema" {
		return nil, fmt.Errorf("rdd abandon --reason must be operator_disposition or retired_schema (got %q)", trimmed.Reason)
	}
	if err := validateGentleAILineageID(trimmed.Lineage); err != nil {
		return nil, err
	}
	// Abandon needs the exact maintainer binding derived from fresh plain
	// status entries[]. Fail closed when any input is missing — never invent.
	if strings.TrimSpace(opts.ExpectedRevision) == "" || strings.TrimSpace(opts.SnapshotIdentity) == "" {
		return nil, fmt.Errorf("rdd abandon requires --expected-revision and --snapshot-identity read from fresh `gentle-ai review status` entries[] for lineage %s; refusing to invent the maintainer binding", opts.Lineage)
	}
	if err := validateNoOptionInjection("expected-revision", opts.ExpectedRevision); err != nil {
		return nil, err
	}
	if err := validateNoOptionInjection("snapshot-identity", opts.SnapshotIdentity); err != nil {
		return nil, err
	}
	// Every captured lens result is interpolated into the newline-delimited
	// authorization envelope: reject empty, option-like, or CR/LF/NUL-bearing
	// entries fail-closed so they cannot inject extra envelope lines.
	for _, item := range opts.CapturedLensResults {
		if err := validateNoOptionInjection("captured-lens-result", item); err != nil {
			return nil, err
		}
	}
	// Validate-then-trim the envelope fields so no stray whitespace survives
	// into the authorization payload or the verb arguments.
	expectedRevision := trimmed.ExpectedRevision
	snapshotIdentity := trimmed.SnapshotIdentity
	captured := trimmed.CapturedLensResults
	auth := nativeReviewAbandonAuthorization(trimmed.Lineage, expectedRevision, snapshotIdentity, trimmed.Reason, captured, opts.FindingsPresent, trimmed.Actor)
	out, err := runGentleAI(bin, cwd, nil, "review", "abandon", "--cwd", cwd, "--lineage", trimmed.Lineage, "--expected-revision", expectedRevision, "--actor", trimmed.Actor, "--reason", trimmed.Reason, "--maintainer-authorization", auth)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(out)), nil
}

func nativeReviewAbandonAuthorization(lineage, expectedRevision, snapshotIdentity, reason string, capturedLensResults []string, findingsPresent bool, actor string) string {
	trimmed := make([]string, 0, len(capturedLensResults))
	for _, item := range capturedLensResults {
		trimmed = append(trimmed, strings.TrimSpace(item))
	}
	return strings.Join([]string{
		"gentle-ai.review-abandon-authorization/v2",
		"lineage=" + strings.TrimSpace(lineage),
		"revision=" + strings.TrimSpace(expectedRevision),
		"snapshot_identity=" + strings.TrimSpace(snapshotIdentity),
		"reason=" + strings.TrimSpace(reason),
		"captured_lens_results=" + strings.Join(trimmed, ","),
		fmt.Sprintf("findings_present=%v", findingsPresent),
		"actor=" + strings.TrimSpace(actor),
	}, "\n")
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
	updated.StaleHeadWarning = staleHeadWarningForReceipt(cwd, updated)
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
	// Best-effort S3 surface: query the negotiated status (lineage-scoped when
	// the caller named one) and surface forecast/stop/pending slots. A query
	// failure never fails the report itself — receipts stay truthful.
	{
		surfaceResp, sErr := queryGentleAIStatusSurface(bin, cwd, lineageID)
		if sErr == nil && surfaceResp != nil {
			fc, stopReason, cont, slots := statusSurface(surfaceResp)
			rep.Forecast = fc
			rep.StopReason = stopReason
			rep.StopContinuation = cont
			if cont != nil && strings.TrimSpace(cont.Command) != "" {
				rep.StopDetail = cont.Command
			}
			rep.PendingSlots = slots
			if surfaceResp.CostForecast != nil && !surfaceResp.CostForecast.IsEmpty() {
				rep.CostForecast = surfaceResp.CostForecast
			}
		}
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
