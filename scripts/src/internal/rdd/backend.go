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
	"strings"
	"sync"
	"syscall"
	"time"

	"gentle-odd/internal/profiles"
)

const (
	BackendAuto     = "auto"
	BackendNative   = "native"
	BackendGentleAI = "gentle-ai"

	envGentleAIBin = "GENTLE_ODD_GENTLE_AI_BIN"
)

var gentleAIProbeTimout = 5 * time.Second

// RDDBackendState describes the configured and effective RDD review backend for a repository.
type RDDBackendState struct {
	Configured      string `json:"configured"`                  // "auto" | "native" | "gentle-ai"
	Effective       string `json:"effective"`                   // "native" | "gentle-ai"
	Source          string `json:"source"`                      // "default" | "global" | "repo"
	Binary          string `json:"binary,omitempty"`            // resolved path to gentle-ai if detected
	GentleAIVersion string `json:"gentle_ai_version,omitempty"` // version from gentle-ai review capabilities if probed
	Available       bool   `json:"available"`                   // whether compatible gentle-ai CLI was found
	SandboxBlocked  bool   `json:"sandbox_blocked,omitempty"`   // true if gentle-ai was found but blocked by sandbox EPERM
	Reason          string `json:"reason,omitempty"`            // short explanation
}

// ProbeResult captures the outcome of detecting and verifying the external gentle-ai CLI.
type ProbeResult struct {
	Binary         string
	Version        string
	Available      bool
	SandboxBlocked bool
	Reason         string
}

type backendFile struct {
	Backend string `json:"backend"`
}

type gentleAICapabilities struct {
	Package struct {
		Version string `json:"version"`
	} `json:"package"`
	Operations []string `json:"operations"`
	Features   struct {
		Mandatory []struct {
			Name      string `json:"name"`
			Supported bool   `json:"supported"`
		} `json:"mandatory"`
	} `json:"features"`
}

var (
	probeCacheMu sync.Mutex
	probeCache   = map[string]ProbeResult{}

	probeHookMu       sync.Mutex
	probeGentleAIHook func() ProbeResult
)

// SetProbeHookForTest overrides ProbeGentleAI for deterministic unit tests; pass nil to restore default probing.
func SetProbeHookForTest(hook func() ProbeResult) {
	probeHookMu.Lock()
	probeGentleAIHook = hook
	probeHookMu.Unlock()
}

func clearProbeCacheForTest() {
	probeCacheMu.Lock()
	probeCache = map[string]ProbeResult{}
	probeCacheMu.Unlock()
}

func isValidBackend(b string) bool {
	return b == BackendAuto || b == BackendNative || b == BackendGentleAI
}

func globalBackendPath() string {
	return filepath.Join(profiles.GlobalStateDir(), "rdd-backend.json")
}

func repoBackendPath(cwd string) (string, error) {
	gdir, err := RepoGitCommonDir(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(gdir, "gentle-odd", "rdd-backend.json"), nil
}

func fallbackBackendPath(cwd string) string {
	if gdir, err := RepoGitCommonDir(cwd); err == nil && gdir != "" {
		return filepath.Join(fallbackDirForKey(gdir), "rdd-backend.json")
	}
	return filepath.Join(fallbackRepoDir(cwd), "rdd-backend.json")
}

func readBackendFileWithErr(p string) (string, bool, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false, err
	}
	var bf backendFile
	if err := json.Unmarshal(data, &bf); err != nil {
		return "", false, nil
	}
	if isValidBackend(bf.Backend) {
		return bf.Backend, true, nil
	}
	return "", false, nil
}

func readBackendFile(p string) (string, bool) {
	val, ok, _ := readBackendFileWithErr(p)
	return val, ok
}

func readRepoBackend(cwd string) (string, bool) {
	p, err := repoBackendPath(cwd)
	if err != nil {
		return "", false
	}
	if val, ok, rErr := readBackendFileWithErr(p); ok {
		return val, true
	} else if rErr == nil || (!errors.Is(rErr, os.ErrNotExist) && !isSessionFallbackErr(rErr)) {
		return "", false
	}
	return readBackendFile(fallbackBackendPath(cwd))
}

// resolveGentleAIBinary locates the gentle-ai CLI on PATH first, then probes
// standard user executable directories from GOPATH and HOME.
func resolveGentleAIBinary() (string, error) {
	looked, lookErr := exec.LookPath("gentle-ai")
	if lookErr == nil {
		return looked, nil
	}

	var candidates []string
	for _, rawEntry := range filepath.SplitList(os.Getenv("GOPATH")) {
		if entry := strings.TrimSpace(rawEntry); entry != "" {
			candidates = append(candidates, filepath.Join(entry, "bin", "gentle-ai"))
		}
	}
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		candidates = append(candidates,
			filepath.Join(home, "go", "bin", "gentle-ai"),
			filepath.Join(home, ".local", "bin", "gentle-ai"),
			filepath.Join(home, ".gentle-ai", "bin", "gentle-ai"),
		)
	}

	for _, cand := range candidates {
		info, statErr := os.Stat(cand)
		if statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand, nil
		}
	}

	return "", lookErr
}

// ProbeGentleAI detects the external gentle-ai binary and verifies v2 review capabilities.
// Results are cached per resolved binary path within the process.
func ProbeGentleAI() ProbeResult {
	probeHookMu.Lock()
	hook := probeGentleAIHook
	probeHookMu.Unlock()
	if hook != nil {
		return hook()
	}

	var bin string
	if envBin := strings.TrimSpace(os.Getenv(envGentleAIBin)); envBin != "" {
		lower := strings.ToLower(envBin)
		if lower == "none" || lower == "disabled" {
			return ProbeResult{
				Available: false,
				Reason:    "gentle-ai disabled via " + envGentleAIBin,
			}
		}
		bin = envBin
	} else {
		looked, err := resolveGentleAIBinary()
		if err != nil {
			return ProbeResult{
				Available: false,
				Reason:    "gentle-ai not found on PATH",
			}
		}
		bin = looked
	}

	probeCacheMu.Lock()
	if cached, ok := probeCache[bin]; ok {
		probeCacheMu.Unlock()
		return cached
	}
	probeCacheMu.Unlock()

	res, cacheable := probeBinaryCapabilities(bin)
	if cacheable {
		probeCacheMu.Lock()
		probeCache[bin] = res
		probeCacheMu.Unlock()
	}

	return res
}

func isProbeSandboxPermErr(err error, stdout, stderr string) bool {
	if errors.Is(err, syscall.EROFS) {
		return true
	}
	combined := strings.ToLower(stderr + "\n" + stdout)
	if err != nil {
		combined += "\n" + strings.ToLower(err.Error())
	}
	return strings.Contains(combined, "operation not permitted") ||
		strings.Contains(combined, "permission denied") ||
		strings.Contains(combined, "read-only file system")
}

func probeBinaryCapabilities(bin string) (ProbeResult, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), gentleAIProbeTimout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "review", "capabilities")
	configureProcessGroupTimeout(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ProbeResult{
				Binary:    bin,
				Available: false,
				Reason:    "gentle-ai capabilities check timed out",
			}, false
		}
		stdDetail := firstNonEmpty(strings.TrimSpace(stderr.String()), strings.TrimSpace(stdout.String()))
		if isProbeSandboxPermErr(err, stdout.String(), stderr.String()) {
			detail := firstNonEmpty(stdDetail, err.Error())
			return ProbeResult{
				Binary:         bin,
				Available:      false,
				SandboxBlocked: true,
				Reason:         fmt.Sprintf("gentle-ai capabilities check blocked by sandbox: %s", detail),
			}, false
		}
		reason := fmt.Sprintf("gentle-ai capabilities check failed: %v", err)
		if stdDetail != "" {
			reason = fmt.Sprintf("gentle-ai capabilities check failed: %v (%s)", err, stdDetail)
		}
		return ProbeResult{
			Binary:    bin,
			Available: false,
			Reason:    reason,
		}, false
	}

	var caps gentleAICapabilities
	if err := json.Unmarshal(stdout.Bytes(), &caps); err != nil {
		return ProbeResult{
			Binary:    bin,
			Available: false,
			Reason:    "gentle-ai capabilities returned invalid JSON",
		}, false
	}

	version := strings.TrimSpace(caps.Package.Version)
	hasReviewStart := false
	for _, op := range caps.Operations {
		if op == "review.start" {
			hasReviewStart = true
			break
		}
	}
	hasCompactV2 := false
	for _, feat := range caps.Features.Mandatory {
		if feat.Name == "compact_v2_authority" && feat.Supported {
			hasCompactV2 = true
			break
		}
	}

	if !hasReviewStart || !hasCompactV2 {
		return ProbeResult{
			Binary:    bin,
			Version:   version,
			Available: false,
			Reason:    "gentle-ai binary lacks required review.start or compact_v2_authority capability",
		}, true
	}

	return ProbeResult{
		Binary:    bin,
		Version:   version,
		Available: true,
		Reason:    "detected compatible gentle-ai",
	}, true
}

// ResolveBackend computes the configured and effective RDD backend read-only (never writes files).
// Precedence: repo config > global config > default (auto).
func ResolveBackend(cwd string) RDDBackendState {
	configured := BackendAuto
	source := "default"

	if rVal, ok := readRepoBackend(cwd); ok {
		configured = rVal
		source = "repo"
	} else if gVal, ok := readBackendFile(globalBackendPath()); ok {
		configured = gVal
		source = "global"
	}

	if configured == BackendNative {
		return RDDBackendState{
			Configured: BackendNative,
			Effective:  BackendNative,
			Source:     source,
			Reason:     "forced native",
		}
	}

	probe := ProbeGentleAI()
	st := RDDBackendState{
		Configured:      configured,
		Source:          source,
		Binary:          probe.Binary,
		GentleAIVersion: probe.Version,
		Available:       probe.Available,
		SandboxBlocked:  probe.SandboxBlocked,
	}

	switch configured {
	case BackendGentleAI:
		st.Effective = BackendGentleAI
		if probe.Available {
			st.Reason = "explicit gentle-ai requested"
		} else {
			st.Reason = "explicit gentle-ai requested, but " + probe.Reason
		}
	default:
		if probe.Available {
			st.Effective = BackendGentleAI
			if strings.TrimSpace(os.Getenv(envGentleAIBin)) != "" {
				st.Reason = "detected compatible gentle-ai via " + envGentleAIBin
			} else {
				st.Reason = "detected compatible gentle-ai on PATH"
			}
		} else if probe.SandboxBlocked {
			st.Effective = BackendGentleAI
			st.Reason = probe.Reason
		} else {
			st.Effective = BackendNative
			if probe.Binary == "" {
				st.Reason = "gentle-ai not found; falling back to native"
			} else {
				st.Reason = probe.Reason + "; falling back to native"
			}
		}
	}
	return st
}

// SetBackend persists global or repo-local RDD backend preference with 0600 permissions.
func SetBackend(cwd, scope, backend string) (RDDBackendState, error) {
	if !isValidBackend(backend) {
		return RDDBackendState{}, fmt.Errorf("invalid RDD backend %q (use auto, native, or gentle-ai)", backend)
	}
	switch scope {
	case "global":
		if err := writePrivateJSON(globalBackendPath(), backendFile{Backend: backend}); err != nil {
			return RDDBackendState{}, err
		}
	case "repo":
		p, err := repoBackendPath(cwd)
		if err != nil {
			return RDDBackendState{}, err
		}
		if wErr := writePrivateJSON(p, backendFile{Backend: backend}); wErr != nil {
			if isSessionFallbackErr(wErr) {
				if fbErr := writePrivateJSON(fallbackBackendPath(cwd), backendFile{Backend: backend}); fbErr != nil {
					return RDDBackendState{}, fbErr
				}
			} else {
				return RDDBackendState{}, wErr
			}
		}
	default:
		return RDDBackendState{}, fmt.Errorf("invalid scope %q (use repo or global)", scope)
	}
	return ResolveBackend(cwd), nil
}

// RequireGentleAIBackend resolves the RDD backend and fails closed when configured explicitly
// to gentle-ai without a compatible gentle-ai binary, or when a detected gentle-ai binary is blocked by sandbox.
func RequireGentleAIBackend(cwd string) (RDDBackendState, error) {
	st := ResolveBackend(cwd)
	if st.SandboxBlocked {
		return st, fmt.Errorf(
			"%w: gentle-ai binary %q blocked by sandbox (%s); re-run with BypassSandbox: true or switch with 'gentle-odd rdd backend set native'",
			ErrGentleAISandboxBlocked, st.Binary, st.Reason,
		)
	}
	if st.Configured == BackendGentleAI && !st.Available {
		scopeHint := st.Source
		if scopeHint != "repo" && scopeHint != "global" {
			scopeHint = "repo"
		}
		return st, fmt.Errorf(
			"RDD backend is explicitly configured as %q (%s), but compatible gentle-ai CLI is unavailable (%s); install gentle-ai, set %s, or switch with 'gentle-odd rdd backend set native --scope %s'",
			BackendGentleAI, st.Source, st.Reason, envGentleAIBin, scopeHint,
		)
	}
	return st, nil
}
