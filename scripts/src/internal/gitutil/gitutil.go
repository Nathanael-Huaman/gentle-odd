package gitutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxGitMetaBytes = 4096

// RepoPaths holds pure-Go resolved repository paths and current HEAD branch state.
type RepoPaths struct {
	RepoRoot  string
	GitDir    string
	CommonDir string
	Branch    string
	Detached  bool
}

// ResolveRepoPaths resolves repository root, git dir, common dir, and HEAD branch
// without spawning git subprocesses. It returns (RepoPaths{}, false) whenever
// git path env overrides are present or metadata is non-standard/invalid so callers
// can fall back cleanly to git.
func ResolveRepoPaths(workDir string) (RepoPaths, bool) {
	for _, envKey := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES"} {
		if os.Getenv(envKey) != "" {
			return RepoPaths{}, false
		}
	}
	if strings.TrimSpace(workDir) == "" {
		return RepoPaths{}, false
	}

	abs, err := filepath.Abs(workDir)
	if err != nil {
		return RepoPaths{}, false
	}
	dir, ok := canonicalStartDir(abs)
	if !ok {
		return RepoPaths{}, false
	}

	for {
		gitEntry := filepath.Join(dir, ".git")
		linfo, err := os.Lstat(gitEntry)
		if err == nil {
			if linfo.Mode()&os.ModeSymlink != 0 {
				return RepoPaths{}, false
			}
			if linfo.IsDir() {
				return resolveFromGitDir(dir, gitEntry, gitEntry)
			}
			if linfo.Mode().IsRegular() {
				return resolveFromGitFile(dir, gitEntry)
			}
			return RepoPaths{}, false
		}
		if !errors.Is(err, os.ErrNotExist) {
			return RepoPaths{}, false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return RepoPaths{}, false
		}
		dir = parent
	}
}

func canonicalStartDir(abs string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	cleaned := filepath.Clean(resolved)
	info, err := os.Stat(cleaned)
	if err != nil {
		return "", false
	}
	if !info.IsDir() {
		cleaned = filepath.Dir(cleaned)
	}
	return filepath.Clean(cleaned), true
}

func canonicalExistingDir(path string) (string, bool) {
	cleaned := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", false
	}
	cleaned = filepath.Clean(resolved)
	info, err := os.Stat(cleaned)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return cleaned, true
}

func resolveFromGitFile(repoRoot, gitFilePath string) (RepoPaths, bool) {
	raw, err := readBoundedFile(gitFilePath, maxGitMetaBytes)
	if err != nil {
		return RepoPaths{}, false
	}
	trimmed := strings.TrimRight(string(raw), "\r\n")
	if !strings.HasPrefix(trimmed, "gitdir:") {
		return RepoPaths{}, false
	}
	target := strings.TrimSpace(strings.TrimPrefix(trimmed, "gitdir:"))
	if target == "" || strings.ContainsAny(target, "\x00\r\n") {
		return RepoPaths{}, false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(repoRoot, target)
	}
	gitDir, ok := canonicalExistingDir(target)
	if !ok {
		return RepoPaths{}, false
	}

	commonDir := gitDir
	cdRaw, err := readBoundedFile(filepath.Join(gitDir, "commondir"), maxGitMetaBytes)
	if err == nil {
		cdTrimmed := strings.TrimRight(string(cdRaw), "\r\n")
		if strings.ContainsAny(cdTrimmed, "\x00\r\n") {
			return RepoPaths{}, false
		}
		cdTrimmed = strings.TrimSpace(cdTrimmed)
		if cdTrimmed != "" {
			cdPath := cdTrimmed
			if !filepath.IsAbs(cdPath) {
				cdPath = filepath.Join(gitDir, cdPath)
			}
			resolvedCommon, ok := canonicalExistingDir(cdPath)
			if !ok {
				return RepoPaths{}, false
			}
			commonDir = resolvedCommon
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return RepoPaths{}, false
	}

	return resolveFromGitDir(repoRoot, gitDir, commonDir)
}

func resolveFromGitDir(repoRoot, gitDir, commonDir string) (RepoPaths, bool) {
	canonRoot, ok := canonicalExistingDir(repoRoot)
	if !ok {
		return RepoPaths{}, false
	}
	canonGitDir, ok := canonicalExistingDir(gitDir)
	if !ok {
		return RepoPaths{}, false
	}
	canonCommonDir, ok := canonicalExistingDir(commonDir)
	if !ok {
		return RepoPaths{}, false
	}

	headRaw, err := readBoundedFile(filepath.Join(canonGitDir, "HEAD"), maxGitMetaBytes)
	if err != nil {
		return RepoPaths{}, false
	}
	head := strings.TrimSpace(string(headRaw))
	if head == "" || strings.ContainsAny(head, "\x00\r\n") {
		return RepoPaths{}, false
	}

	var branch string
	var detached bool
	switch {
	case strings.HasPrefix(head, "ref: "):
		ref := strings.TrimSpace(strings.TrimPrefix(head, "ref: "))
		if ref == "" {
			return RepoPaths{}, false
		}
		if strings.HasPrefix(ref, "refs/heads/") {
			b := strings.TrimPrefix(ref, "refs/heads/")
			if b == "" || b == ".invalid" {
				return RepoPaths{}, false
			}
			branch = b
		}
	case isValidHexSHA(head):
		branch = head[:7]
		detached = true
	default:
		return RepoPaths{}, false
	}

	return RepoPaths{
		RepoRoot:  canonRoot,
		GitDir:    canonGitDir,
		CommonDir: canonCommonDir,
		Branch:    branch,
		Detached:  detached,
	}, true
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if finfo, err := f.Stat(); err != nil {
		return nil, err
	} else if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s changed during open", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}

func isValidHexSHA(s string) bool {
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
