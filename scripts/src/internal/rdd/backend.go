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

	probeCacheTTL           = 5 * time.Minute
	probeTimeoutCooldownTTL = 15 * time.Second
	maxProbeDiskCacheBytes  = 64 * 1024
	probeDiskCacheFilename  = "gentle-ai-probe-cache.json"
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
	Binary         string `json:"binary,omitempty"`
	Version        string `json:"version,omitempty"`
	Available      bool   `json:"available"`
	SandboxBlocked bool   `json:"sandbox_blocked,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type probeDiskCacheEntry struct {
	BinaryPath      string      `json:"binary_path"`
	ModTimeUnixNano int64       `json:"mod_time_unix_nano"`
	Size            int64       `json:"size"`
	CheckedAt       time.Time   `json:"checked_at"`
	TimeoutFallback bool        `json:"timeout_fallback,omitempty"`
	Probe           ProbeResult `json:"probe"`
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
	probeCache   = map[string]probeDiskCacheEntry{}

	probeDiskMu sync.Mutex

	probeHookMu       sync.Mutex
	probeGentleAIHook func() ProbeResult
)

// SetProbeHookForTest overrides ProbeGentleAI for deterministic unit tests; pass nil to restore default probing.
func SetProbeHookForTest(hook func() ProbeResult) {
	probeHookMu.Lock()
	probeGentleAIHook = hook
	probeHookMu.Unlock()
}

// ResetProbeCache clears the in-memory gentle-ai probe cache.
func ResetProbeCache() {
	probeCacheMu.Lock()
	probeCache = map[string]probeDiskCacheEntry{}
	probeCacheMu.Unlock()
}

func clearProbeCacheForTest() {
	ResetProbeCache()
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

func probeDiskCachePath() string {
	return filepath.Join(profiles.GlobalStateDir(), probeDiskCacheFilename)
}

func probeEntryTTL(entry probeDiskCacheEntry) time.Duration {
	if entry.TimeoutFallback {
		return probeTimeoutCooldownTTL
	}
	return probeCacheTTL
}

func probeEntryMatchesLive(entry probeDiskCacheEntry, binPath string, binInfo os.FileInfo, now time.Time, allowTimeoutCooldown bool) bool {
	if entry.TimeoutFallback && !allowTimeoutCooldown {
		return false
	}
	if entry.BinaryPath != binPath {
		return false
	}
	age := now.Sub(entry.CheckedAt)
	if age < 0 || age >= probeEntryTTL(entry) {
		return false
	}
	if binInfo != nil {
		if entry.ModTimeUnixNano != binInfo.ModTime().UnixNano() || entry.Size != binInfo.Size() {
			return false
		}
	}
	return true
}

func readProbeDiskCache(cachePath, binPath string, binInfo os.FileInfo, now time.Time, allowTimeoutCooldown bool) (probeDiskCacheEntry, bool) {
	if binInfo == nil {
		return probeDiskCacheEntry{}, false
	}
	data, err := readBoundedRegularFile(cachePath, maxProbeDiskCacheBytes)
	if err != nil {
		return probeDiskCacheEntry{}, false
	}
	var entry probeDiskCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return probeDiskCacheEntry{}, false
	}
	if !probeEntryMatchesLive(entry, binPath, binInfo, now, allowTimeoutCooldown) {
		return probeDiskCacheEntry{}, false
	}
	return entry, true
}

// ProbeGentleAI detects the external gentle-ai binary and verifies v2 review capabilities.
// Results are cached per resolved binary path in memory and best-effort on disk.
func ProbeGentleAI() ProbeResult {
	return probeGentleAICached(gentleAIProbeTimout, false)
}

func probeGentleAIWithTimeout(timeout time.Duration) ProbeResult {
	allowTimeoutCooldown := timeout > 0 && timeout < gentleAIProbeTimout
	return probeGentleAICached(timeout, allowTimeoutCooldown)
}

func probeEntryFromRealBinary(entry probeDiskCacheEntry) bool {
	return entry.Probe.Available || entry.ModTimeUnixNano != 0 || entry.Size != 0
}

func lookupPositiveMemoryProbeCacheLocked(bin string, binInfo os.FileInfo, statErr error, now time.Time) (ProbeResult, bool) {
	existing, ok := probeCache[bin]
	if !ok || existing.TimeoutFallback {
		return ProbeResult{}, false
	}
	if statErr != nil {
		if probeEntryFromRealBinary(existing) {
			delete(probeCache, bin)
		}
		return ProbeResult{}, false
	}
	if probeEntryMatchesLive(existing, bin, binInfo, now, false) {
		return existing.Probe, true
	}
	return ProbeResult{}, false
}

func probeGentleAICached(timeout time.Duration, allowTimeoutCooldown bool) ProbeResult {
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
		if !filepath.IsAbs(bin) && !strings.ContainsRune(bin, filepath.Separator) {
			if looked, lookErr := exec.LookPath(bin); lookErr == nil {
				bin = looked
			}
		}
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

	binInfo, statErr := os.Stat(bin)
	now := time.Now()

	probeCacheMu.Lock()
	if cached, ok := probeCache[bin]; ok {
		if statErr == nil {
			if probeEntryMatchesLive(cached, bin, binInfo, now, allowTimeoutCooldown) {
				probeCacheMu.Unlock()
				return cached.Probe
			}
		} else if probeEntryFromRealBinary(cached) {
			// Binary disappeared since the entry was cached; invalidate instead of serving stale availability.
			delete(probeCache, bin)
		} else if (!cached.TimeoutFallback || allowTimeoutCooldown) &&
			now.Sub(cached.CheckedAt) >= 0 && now.Sub(cached.CheckedAt) < probeEntryTTL(cached) {
			probeCacheMu.Unlock()
			return cached.Probe
		}
	}
	probeCacheMu.Unlock()

	if statErr == nil {
		probeDiskMu.Lock()
		diskEntry, ok := readProbeDiskCache(probeDiskCachePath(), bin, binInfo, now, allowTimeoutCooldown)
		probeDiskMu.Unlock()
		if ok {
			probeCacheMu.Lock()
			probeCache[bin] = diskEntry
			probeCacheMu.Unlock()
			return diskEntry.Probe
		}
	}

	res, cacheable := probeBinaryCapabilitiesWithTimeout(bin, timeout)
	shouldCache := cacheable || (allowTimeoutCooldown && !res.SandboxBlocked)
	if shouldCache {
		if info, sErr := os.Stat(bin); sErr == nil {
			binInfo = info
			statErr = nil
		}
		entry := probeDiskCacheEntry{
			BinaryPath:      bin,
			CheckedAt:       time.Now().UTC(),
			TimeoutFallback: !cacheable,
			Probe:           res,
		}
		if statErr == nil {
			entry.ModTimeUnixNano = binInfo.ModTime().UnixNano()
			entry.Size = binInfo.Size()
		}

		if entry.TimeoutFallback {
			probeCacheMu.Lock()
			if positive, ok := lookupPositiveMemoryProbeCacheLocked(bin, binInfo, statErr, time.Now()); ok {
				probeCacheMu.Unlock()
				return positive
			}
			probeCacheMu.Unlock()

			if statErr == nil {
				probeDiskMu.Lock()
				if existing, ok := readProbeDiskCache(probeDiskCachePath(), bin, binInfo, time.Now(), false); ok {
					probeDiskMu.Unlock()
					probeCacheMu.Lock()
					probeCache[bin] = existing
					probeCacheMu.Unlock()
					return existing.Probe
				}
				_ = writePrivateJSON(probeDiskCachePath(), entry)
				probeDiskMu.Unlock()
			}

			probeCacheMu.Lock()
			if positive, ok := lookupPositiveMemoryProbeCacheLocked(bin, binInfo, statErr, time.Now()); ok {
				probeCacheMu.Unlock()
				return positive
			}
			probeCache[bin] = entry
			probeCacheMu.Unlock()
		} else {
			probeCacheMu.Lock()
			probeCache[bin] = entry
			probeCacheMu.Unlock()

			if statErr == nil {
				probeDiskMu.Lock()
				_ = writePrivateJSON(probeDiskCachePath(), entry)
				probeDiskMu.Unlock()
			}
		}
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
	return probeBinaryCapabilitiesWithTimeout(bin, gentleAIProbeTimout)
}

func probeBinaryCapabilitiesWithTimeout(bin string, timeout time.Duration) (ProbeResult, bool) {
	if timeout <= 0 {
		timeout = gentleAIProbeTimout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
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
	return resolveBackend(cwd, gentleAIProbeTimout, false)
}

func resolveBackendWithProbeTimeout(cwd string, probeTimeout time.Duration) RDDBackendState {
	allowTimeoutCooldown := probeTimeout > 0 && probeTimeout < gentleAIProbeTimout
	return resolveBackend(cwd, probeTimeout, allowTimeoutCooldown)
}

func resolveBackend(cwd string, probeTimeout time.Duration, allowTimeoutCooldown bool) RDDBackendState {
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

	probe := probeGentleAICached(probeTimeout, allowTimeoutCooldown)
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
	return requireGentleAIBackend(cwd, gentleAIProbeTimout, false)
}

func requireGentleAIBackendWithProbeTimeout(cwd string, probeTimeout time.Duration) (RDDBackendState, error) {
	allowTimeoutCooldown := probeTimeout > 0 && probeTimeout < gentleAIProbeTimout
	return requireGentleAIBackend(cwd, probeTimeout, allowTimeoutCooldown)
}

func requireGentleAIBackend(cwd string, probeTimeout time.Duration, allowTimeoutCooldown bool) (RDDBackendState, error) {
	st := resolveBackend(cwd, probeTimeout, allowTimeoutCooldown)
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
