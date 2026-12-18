package rdd

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/profiles"
)

// RDDModeState is the resolved user-owned Receipt-Driven Development mode.
// ON by default and opt-out; global OFF always wins over repo ON.
type RDDModeState struct {
	Mode   string `json:"mode"`   // "on" | "off"
	Source string `json:"source"` // "default" | "global" | "repo"
}

type modeFile struct {
	Mode string `json:"mode"`
}

type BoundaryState struct {
	Branches map[string]string `json:"branches"`
}

func globalModePath() string {
	return filepath.Join(profiles.GlobalStateDir(), "rdd-mode.json")
}

func resolveGitDir(cwd, revParseFlag string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return "", err
		}
	}
	dir, err := gitutil.RunGit(cwd, "rev-parse", revParseFlag)
	if err != nil || dir == "" {
		return "", fmt.Errorf("not inside a git repository: %w", err)
	}
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir), nil
	}
	return filepath.Clean(filepath.Join(cwd, dir)), nil
}

func normalizeRepoCWD(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		return os.Getwd()
	}
	return cwd, nil
}

// RepoGitDir returns the clone-local git directory (e.g. .git) for cwd.
func RepoGitDir(cwd string) (string, error) {
	dir, err := normalizeRepoCWD(cwd)
	if err != nil {
		return "", err
	}
	if paths, ok := gitutil.ResolveRepoPaths(dir); ok && paths.GitDir != "" {
		return paths.GitDir, nil
	}
	return resolveGitDir(dir, "--git-dir")
}

// RepoGitCommonDir returns the shared git common directory (e.g. .git or the main repo .git for linked worktrees).
func RepoGitCommonDir(cwd string) (string, error) {
	dir, err := normalizeRepoCWD(cwd)
	if err != nil {
		return "", err
	}
	if paths, ok := gitutil.ResolveRepoPaths(dir); ok && paths.CommonDir != "" {
		return paths.CommonDir, nil
	}
	return resolveGitDir(dir, "--git-common-dir")
}

func repoModePath(cwd string) (string, error) {
	gdir, err := RepoGitDir(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(gdir, "gentle-odd", "rdd-mode.json"), nil
}

func readModeFile(p string) (string, bool) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	var mf modeFile
	if err := json.Unmarshal(data, &mf); err != nil {
		return "", false
	}
	if mf.Mode == "on" || mf.Mode == "off" {
		return mf.Mode, true
	}
	return "", false
}

func resolveNativeMode(cwd string) RDDModeState {
	if gMode, ok := readModeFile(globalModePath()); ok && gMode == "off" {
		return RDDModeState{Mode: "off", Source: "global"}
	}
	if p, err := repoModePath(cwd); err == nil {
		if rMode, ok := readModeFile(p); ok {
			return RDDModeState{Mode: rMode, Source: "repo"}
		}
	}
	if gMode, ok := readModeFile(globalModePath()); ok {
		return RDDModeState{Mode: gMode, Source: "global"}
	}
	return RDDModeState{Mode: "on", Source: "default"}
}

func resolveEffectiveBackend(cwd string) (RDDBackendState, bool, error) {
	return resolveEffectiveBackendWithProbeTimeout(cwd, gentleAIProbeTimout)
}

func resolveEffectiveBackendWithProbeTimeout(cwd string, probeTimeout time.Duration) (RDDBackendState, bool, error) {
	cwd = resolveCWD(cwd)
	be, err := requireGentleAIBackendWithProbeTimeout(cwd, probeTimeout)
	if err != nil {
		return be, false, err
	}
	return be, be.Effective == BackendGentleAI, nil
}

// ResolveModeWithBackend resolves the active RDD mode and backend, failing closed when the
// gentle-ai backend is explicitly missing/incompatible or returns a runtime/sandbox error.
func ResolveModeWithBackend(cwd string) (RDDModeState, RDDBackendState, error) {
	cwd = resolveCWD(cwd)
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return RDDModeState{}, be, err
	}
	if useGentleAI {
		mode, mErr := gentleAIResolveMode(be.Binary, cwd)
		if mErr != nil {
			return RDDModeState{}, be, mErr
		}
		return mode, be, nil
	}
	return resolveNativeMode(cwd), be, nil
}

// ResolveModeChecked resolves the active RDD mode fail-closed (returning errors when gentle-ai is unavailable or sandbox-blocked).
func ResolveModeChecked(cwd string) (RDDModeState, error) {
	mode, _, err := ResolveModeWithBackend(cwd)
	return mode, err
}

// ResolveMode computes the effective RDD mode read-only (never writes files or returns errors).
// When the gentle-ai backend cannot be queried (e.g. sandbox EPERM), it returns Mode: "on"
// with Source: "gentle-ai-unavailable" so SessionStart never crashes.
func ResolveMode(cwd string) RDDModeState {
	mode, _, err := ResolveModeWithBackend(cwd)
	if err != nil {
		return RDDModeState{Mode: "on", Source: "gentle-ai-unavailable"}
	}
	return mode
}

// SetMode updates global or repo-local RDD mode with 0600 permissions.
func SetMode(cwd, scope, mode string) (RDDModeState, error) {
	if mode != "on" && mode != "off" {
		return RDDModeState{}, fmt.Errorf("invalid RDD mode %q", mode)
	}
	cwd = resolveCWD(cwd)
	be, useGentleAI, err := resolveEffectiveBackend(cwd)
	if err != nil {
		return RDDModeState{}, err
	}
	if useGentleAI {
		return gentleAISetMode(be.Binary, cwd, scope, mode)
	}
	switch scope {
	case "global":
		if err := writePrivateJSON(globalModePath(), modeFile{Mode: mode}); err != nil {
			return RDDModeState{}, err
		}
	case "repo":
		p, err := repoModePath(cwd)
		if err != nil {
			return RDDModeState{}, err
		}
		if mode == "on" {
			// Matches gentle-shell: repo enable clears local off override (cannot override global off).
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return RDDModeState{}, err
			}
		} else {
			if err := writePrivateJSON(p, modeFile{Mode: "off"}); err != nil {
				return RDDModeState{}, err
			}
		}
	default:
		return RDDModeState{}, fmt.Errorf("invalid scope %q (use global or repo)", scope)
	}
	return resolveNativeMode(cwd), nil
}

func fallbackDirForKey(key string) string {
	abs, err := filepath.Abs(key)
	if err != nil {
		abs = key
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		abs = eval
	}
	h := sha256.Sum256([]byte(abs))
	return filepath.Join(os.TempDir(), "gentle-odd-rdd", hex.EncodeToString(h[:12]))
}

func fallbackRepoDir(cwd string) string {
	return fallbackDirForKey(cwd)
}

func receiptsDir(cwd string) (string, error) {
	gdir, err := RepoGitDir(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(gdir, "gentle-odd", "receipts"), nil
}

func fallbackReceiptsDir(cwd string) string {
	return filepath.Join(fallbackRepoDir(cwd), "receipts")
}

func boundaryPath(cwd string) (string, error) {
	gdir, err := RepoGitDir(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Join(gdir, "gentle-odd", "boundary.json"), nil
}

func fallbackBoundaryPath(cwd string) string {
	return filepath.Join(fallbackRepoDir(cwd), "boundary.json")
}

func LoadBoundary(cwd string) (*BoundaryState, error) {
	p, err := boundaryPath(cwd)
	if err != nil {
		return nil, err
	}
	candidates := []string{p, fallbackBoundaryPath(cwd)}
	var newestData []byte
	var newestMod int64
	for _, cand := range candidates {
		info, sErr := os.Stat(cand)
		if sErr != nil {
			continue
		}
		if data, rErr := os.ReadFile(cand); rErr == nil {
			if newestData == nil || info.ModTime().UnixNano() >= newestMod {
				newestData = data
				newestMod = info.ModTime().UnixNano()
			}
		}
	}
	if newestData == nil {
		return &BoundaryState{Branches: map[string]string{}}, nil
	}
	var b BoundaryState
	if err := json.Unmarshal(newestData, &b); err != nil {
		return nil, err
	}
	if b.Branches == nil {
		b.Branches = map[string]string{}
	}
	return &b, nil
}

func SaveBoundary(cwd string, b *BoundaryState) error {
	p, err := boundaryPath(cwd)
	if err != nil {
		return err
	}
	if wErr := writePrivateJSON(p, b); wErr != nil {
		if isPermissionErr(wErr) {
			return writePrivateJSON(fallbackBoundaryPath(cwd), b)
		}
		return wErr
	}
	return nil
}

func isPermissionErr(err error) bool {
	return errors.Is(err, os.ErrPermission) || strings.Contains(strings.ToLower(err.Error()), "operation not permitted")
}

var validLineageIDRe = regexp.MustCompile(`\Alin-[0-9a-f]{16}\z`)

func validateLineageID(lineageID string) error {
	if !validLineageIDRe.MatchString(lineageID) {
		return fmt.Errorf("invalid lineage ID %q (expected lin-<16 hex chars>)", lineageID)
	}
	return nil
}

func saveReceiptWithFallback(cwd, lineageID string, rec *Receipt) (string, error) {
	if err := validateLineageID(lineageID); err != nil {
		return "", err
	}
	rdir, err := receiptsDir(cwd)
	if err != nil {
		return "", err
	}
	primary := filepath.Join(rdir, lineageID+".json")
	if wErr := writePrivateJSON(primary, rec); wErr != nil {
		if isPermissionErr(wErr) {
			fb := filepath.Join(fallbackReceiptsDir(cwd), lineageID+".json")
			if fbErr := writePrivateJSON(fb, rec); fbErr != nil {
				return "", fbErr
			}
			return fb, nil
		}
		return "", wErr
	}
	return primary, nil
}

func newLineageID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "lin-" + hex.EncodeToString(buf), nil
}

func writePrivateJSON(target string, v any) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(dir, filepath.Base(target)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("cache path %s is not a regular file", path)
	}
	if linfo.Size() > maxBytes {
		return nil, fmt.Errorf("cache path %s exceeds %d bytes", path, maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("cache path %s changed or is not regular", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("cache path %s exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}
