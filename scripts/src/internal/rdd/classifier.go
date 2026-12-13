package rdd

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/guard"
)

// AssessOptions controls candidate risk assessment.
type AssessOptions struct {
	Cwd            string
	BaseRef        string
	CommittedOnly  bool
	EscalateItem   int
	EscalateReason string
}

// Assessment is the deterministic JSON result returned by `gentle-odd rdd assess`.
type Assessment struct {
	Backend           string            `json:"backend,omitempty"`
	RDDMode           string            `json:"rdd_mode"`
	RDDSource         string            `json:"rdd_source"`
	HeadSHA           string            `json:"head_sha"`
	BaseRef           string            `json:"base_ref,omitempty"`
	CommittedOnly     bool              `json:"committed_only"`
	Tier              string            `json:"tier"`              // passive | medium | high_risk
	ReviewDue         bool              `json:"review_due"`        // true only on high_risk (when not already_reviewed)
	ReviewDueReason   string            `json:"review_due_reason"` // passive | under_budget | high_risk | already_reviewed
	AuthoredLines     int               `json:"authored_lines"`
	TouchedFiles      []string          `json:"touched_files"`
	MatchedRiskItems  []string          `json:"matched_risk_items,omitempty"`
	RecommendedLenses []string          `json:"recommended_lenses,omitempty"`
	LensesReason      string            `json:"lenses_reason,omitempty"`
	CandidateSHA256   string            `json:"candidate_sha256"`
	CostForecast      *CostForecast     `json:"cost_forecast,omitempty"`
	Forecast          *Forecast         `json:"forecast,omitempty"`
	StopReason        string            `json:"stop_reason,omitempty"`
	StopContinuation  *StopContinuation `json:"stop_continuation,omitempty"`
	StopDetail        string            `json:"stop_detail,omitempty"`
}

var (
	passiveDocRe   = regexp.MustCompile(`(?i)(^|/)(readme|changelog|license|contributing|authors)(\.[a-z0-9]+)?$|\.(md|mdx|txt|rst|svg|png|jpg|jpeg|gif|webp)$`)
	testFileRe     = regexp.MustCompile(`(?i)(_test\.go|\.test\.[jt]sx?|\.spec\.[jt]sx?|(^|/)tests?/|(^|/)__tests__/|(^|/)fixtures/)`)
	dataRiskRe     = regexp.MustCompile(`(?i)(migration|schema|sqlite|postgres|mysql|drizzle|prisma|\.sql$)`)
	securityRiskRe = regexp.MustCompile(`(?i)(auth|security|permission|credential|secret|crypto|token|oauth|jwt|guard|sandbox|acl|policy)`)
	contractRiskRe = regexp.MustCompile(`(?i)(^|/)(api|contracts?|cli|cmd|exports?|plugin\.json|hooks\.json|mcp_config\.json|openapi|swagger|proto)`)
	concurRiskRe   = regexp.MustCompile(`(?i)(lock|mutex|atomic|worker|queue|concurrency|parallel|runner|scheduler|channel|async)`)
	deliveryRiskRe = regexp.MustCompile(`(?i)(^\.github/workflows/|dockerfile|docker-compose|makefile|release|deploy|install|package\.json|go\.mod|cargo\.toml|pyproject\.toml)`)
)

func validateBaseRef(baseRef string) error {
	trimmed := strings.TrimSpace(baseRef)
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("invalid base-ref %q: must not start with '-'", trimmed)
	}
	return nil
}

func computeCandidateSnapshot(cwd, baseRef string, committedOnly bool) (headSHA, resolvedBase string, files []string, authoredLines int, diffHash string, err error) {
	if err := validateBaseRef(baseRef); err != nil {
		return "", "", nil, 0, "", err
	}
	headSHA, err = gitutil.RunGit(cwd, "rev-parse", "HEAD")
	if err != nil {
		return "", "", nil, 0, "", fmt.Errorf("resolve HEAD: %w", err)
	}
	resolvedBase = strings.TrimSpace(baseRef)
	if resolvedBase == "" && committedOnly {
		// Try boundary first, then merge-base with default branch, then HEAD~1
		if branch, bErr := gitutil.RunGit(cwd, "symbolic-ref", "-q", "--short", "HEAD"); bErr == nil && branch != "" {
			if bState, lErr := LoadBoundary(cwd); lErr == nil && bState.Branches[branch] != "" {
				resolvedBase = bState.Branches[branch]
			}
		}
		if resolvedBase == "" {
			if def := gitutil.DefaultBranch(cwd); def != "" {
				if mb, mbErr := gitutil.RunGit(cwd, "merge-base", "HEAD", def); mbErr == nil && mb != "" && mb != headSHA {
					resolvedBase = mb
				}
			}
		}
		if resolvedBase == "" {
			if parent, pErr := gitutil.RunGit(cwd, "rev-parse", "--verify", "HEAD~1"); pErr == nil && parent != "" {
				resolvedBase = parent
			}
		}
	}
	if err := validateBaseRef(resolvedBase); err != nil {
		return "", "", nil, 0, "", err
	}

	var diffArgs []string
	var numstatArgs []string
	var nameArgs []string

	if committedOnly && resolvedBase != "" {
		rng := resolvedBase + ".." + headSHA
		diffArgs = []string{"diff", "--binary", rng}
		numstatArgs = []string{"diff", "--numstat", "-z", "-M", rng}
		nameArgs = []string{"diff", "--name-only", rng}
	} else if committedOnly {
		// Root commit with no parent
		diffArgs = []string{"show", "--format=", headSHA}
		numstatArgs = []string{"diff-tree", "--no-commit-id", "--numstat", "-z", "-r", "--root", headSHA}
		nameArgs = []string{"diff-tree", "--no-commit-id", "--name-only", "-r", "--root", headSHA}
	} else if resolvedBase != "" {
		diffArgs = []string{"diff", "--binary", resolvedBase}
		numstatArgs = []string{"diff", "--numstat", "-z", "-M", resolvedBase}
		nameArgs = []string{"diff", "--name-only", resolvedBase}
	} else {
		diffArgs = []string{"diff", "--binary", "HEAD"}
		numstatArgs = []string{"diff", "--numstat", "-z", "-M", "HEAD"}
		nameArgs = []string{"diff", "--name-only", "HEAD"}
	}

	rawDiff, err := rawGitOutput(cwd, diffArgs...)
	if err != nil {
		return "", "", nil, 0, "", err
	}
	rawNumstat, err := rawGitOutput(cwd, numstatArgs...)
	if err != nil {
		return "", "", nil, 0, "", err
	}
	rawNames, err := rawGitOutput(cwd, nameArgs...)
	if err != nil {
		return "", "", nil, 0, "", err
	}

	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(rawNames)), "\n") {
		f := strings.TrimSpace(line)
		if f != "" && !seen[f] {
			seen[f] = true
			files = append(files, filepath.ToSlash(f))
		}
	}
	authoredLines = gitutil.CountAuthoredLines(string(rawNumstat))

	// In working-tree mode (committedOnly == false), also include untracked non-ignored files.
	var untrackedBuf strings.Builder
	if !committedOnly {
		if rawUntracked, uErr := rawGitOutput(cwd, "ls-files", "--others", "--exclude-standard"); uErr == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(rawUntracked)), "\n") {
				f := filepath.ToSlash(strings.TrimSpace(line))
				if f == "" || seen[f] {
					continue
				}
				seen[f] = true
				files = append(files, f)
				if data, rErr := os.ReadFile(filepath.Join(cwd, filepath.FromSlash(f))); rErr == nil {
					untrackedBuf.WriteString("untracked:" + f + "\n")
					untrackedBuf.Write(data)
					if !gitutil.IsGeneratedPath(f) {
						authoredLines += countTextLines(data)
					}
				}
			}
		}
	}
	sort.Strings(files)

	h := sha256.New()
	h.Write([]byte("head:" + headSHA + "\n"))
	h.Write([]byte("base:" + resolvedBase + "\n"))
	h.Write([]byte(fmt.Sprintf("committedOnly:%v\n", committedOnly)))
	h.Write(rawDiff)
	h.Write([]byte(untrackedBuf.String()))
	diffHash = hex.EncodeToString(h.Sum(nil))
	return headSHA, resolvedBase, files, authoredLines, diffHash, nil
}

func countTextLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	lines := strings.Count(string(data), "\n")
	if data[len(data)-1] != '\n' {
		lines++
	}
	return lines
}

func rawGitOutput(cwd string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// Assess evaluates a git candidate against the 6 high-risk items and maps proportionate 4R lenses.
func Assess(opts AssessOptions) (*Assessment, error) {
	cwd := opts.Cwd
	if strings.TrimSpace(cwd) == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	if opts.EscalateItem < 0 || opts.EscalateItem > 6 {
		return nil, fmt.Errorf("escalate-item must be between 1 and 6")
	}
	if err := validateBaseRef(opts.BaseRef); err != nil {
		return nil, err
	}

	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return nil, err
	}
	if useGentleAI {
		opts.Cwd = cwd
		return gentleAIAssess(be.Binary, opts)
	}

	mode := resolveNativeMode(cwd)
	headSHA, resolvedBase, files, authoredLines, diffHash, err := computeCandidateSnapshot(cwd, opts.BaseRef, opts.CommittedOnly)
	if err != nil {
		return nil, err
	}

	res := &Assessment{
		Backend:         BackendNative,
		RDDMode:         mode.Mode,
		RDDSource:       mode.Source,
		HeadSHA:         headSHA,
		BaseRef:         resolvedBase,
		CommittedOnly:   opts.CommittedOnly,
		AuthoredLines:   authoredLines,
		TouchedFiles:    files,
		CandidateSHA256: diffHash,
	}

	// Check already_reviewed boundary when committedOnly and HEAD matches boundary.
	if opts.CommittedOnly {
		if branch, bErr := gitutil.RunGit(cwd, "symbolic-ref", "-q", "--short", "HEAD"); bErr == nil && branch != "" {
			if bState, lErr := LoadBoundary(cwd); lErr == nil && bState.Branches[branch] == headSHA && opts.EscalateItem == 0 {
				res.Tier = "passive"
				res.ReviewDue = false
				res.ReviewDueReason = "already_reviewed"
				return res, nil
			}
		}
	}

	if len(files) == 0 && opts.EscalateItem == 0 {
		res.Tier = "passive"
		res.ReviewDue = false
		res.ReviewDueReason = "passive"
		return res, nil
	}

	allPassive := len(files) > 0
	hasProdCode := false
	hasTests := false
	riskMap := map[int]string{}
	lensSet := map[string]bool{}
	var lensReasons []string

	for _, f := range files {
		if !passiveDocRe.MatchString(f) && !gitutil.IsGeneratedPath(f) {
			allPassive = false
		}
		if testFileRe.MatchString(f) {
			hasTests = true
		} else if !passiveDocRe.MatchString(f) && !gitutil.IsGeneratedPath(f) {
			hasProdCode = true
		}
		if dataRiskRe.MatchString(f) {
			riskMap[1] = "item 1 (data/schema/migration path: " + f + ")"
			lensSet["review-risk"] = true
			lensSet["review-resilience"] = true
		}
		if securityRiskRe.MatchString(f) || guard.IsSensitivePath(f) {
			riskMap[2] = "item 2 (security/guard/permission path: " + f + ")"
			lensSet["review-risk"] = true
		}
		if contractRiskRe.MatchString(f) {
			riskMap[3] = "item 3 (public contract/CLI/config path: " + f + ")"
			lensSet["review-risk"] = true
			lensSet["review-readability"] = true
		}
		if concurRiskRe.MatchString(f) {
			riskMap[4] = "item 4 (concurrency/runner/worker path: " + f + ")"
			lensSet["review-resilience"] = true
			lensSet["review-reliability"] = true
		}
		if deliveryRiskRe.MatchString(f) {
			riskMap[5] = "item 5 (delivery/build/dependency path: " + f + ")"
			lensSet["review-risk"] = true
			lensSet["review-resilience"] = true
		}
	}

	if hasProdCode && !hasTests {
		riskMap[6] = "item 6 (executable code changed without accompanying tests in candidate)"
		lensSet["review-reliability"] = true
	}

	if opts.EscalateItem >= 1 && opts.EscalateItem <= 6 {
		reason := strings.TrimSpace(opts.EscalateReason)
		if reason == "" {
			reason = "explicit parent escalation"
		}
		riskMap[opts.EscalateItem] = fmt.Sprintf("item %d (escalated: %s)", opts.EscalateItem, reason)
		switch opts.EscalateItem {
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

	if len(riskMap) > 0 {
		res.Tier = "high_risk"
		res.ReviewDue = true
		res.ReviewDueReason = "high_risk"
		keys := make([]int, 0, len(riskMap))
		for k := range riskMap {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, k := range keys {
			res.MatchedRiskItems = append(res.MatchedRiskItems, riskMap[k])
			lensReasons = append(lensReasons, riskMap[k])
		}
		if hasProdCode {
			lensSet["review-reliability"] = true
		}
		for _, l := range []string{"review-risk", "review-readability", "review-reliability", "review-resilience"} {
			if lensSet[l] {
				res.RecommendedLenses = append(res.RecommendedLenses, l)
			}
		}
		res.LensesReason = strings.Join(lensReasons, "; ")
		return res, nil
	}

	if allPassive {
		res.Tier = "passive"
		res.ReviewDue = false
		res.ReviewDueReason = "passive"
		return res, nil
	}

	res.Tier = "medium"
	res.ReviewDue = false
	res.ReviewDueReason = "under_budget"
	if hasProdCode {
		res.RecommendedLenses = []string{"review-reliability"}
		res.LensesReason = "contained behavior change with tests"
	}
	return res, nil
}
