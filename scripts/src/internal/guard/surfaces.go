package guard

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Ported from Gentleman-Programming/gentle-shell lib/writer-surfaces.ts and orchestrator-full-delegation-card.md.

// ValidateSurfaces checks that every surface entry is a narrow repository-relative path or glob
// (never empty, never ".", never bare repo root, never absolute, never escaping via "..").
func ValidateSurfaces(surfaces []string) ([]string, error) {
	if len(surfaces) == 0 {
		return nil, fmt.Errorf("allowed edit surfaces must not be empty")
	}
	cleaned := make([]string, 0, len(surfaces))
	for _, raw := range surfaces {
		s := strings.TrimSpace(raw)
		s = strings.TrimPrefix(s, "- ")
		s = strings.Trim(s, "`")
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\\`) || (len(s) >= 2 && s[1] == ':') {
			return nil, fmt.Errorf("surface %q must be repository-relative, not absolute", raw)
		}
		norm := strings.ReplaceAll(s, `\`, "/")
		norm = strings.TrimPrefix(norm, "./")
		isDirPrefix := strings.HasSuffix(norm, "/")
		normClean := path.Clean(strings.TrimSuffix(norm, "/"))
		if normClean == "." || normClean == "" || normClean == "/" || normClean == "*" || normClean == "**" || normClean == "**/*" {
			return nil, fmt.Errorf("surface %q is too broad (never '.' or repository root)", raw)
		}
		if normClean == ".." || strings.HasPrefix(normClean, "../") {
			return nil, fmt.Errorf("surface %q escapes repository root", raw)
		}
		if isDirPrefix {
			normClean += "/"
		}
		cleaned = append(cleaned, normClean)
	}
	if len(cleaned) == 0 {
		return nil, fmt.Errorf("allowed edit surfaces must contain at least one valid entry")
	}
	return cleaned, nil
}

// ResolveRepoRelative resolves targetPath relative to repoRoot, returning an error if outside repoRoot.
func ResolveRepoRelative(repoRoot, targetPath string) (string, error) {
	if strings.TrimSpace(targetPath) == "" {
		return "", fmt.Errorf("empty target path")
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = eval
	}

	var absTarget string
	if filepath.IsAbs(targetPath) {
		absTarget = filepath.Clean(targetPath)
	} else {
		absTarget = filepath.Join(absRoot, targetPath)
	}
	absTarget, err = resolveDeepestSymlink(absTarget)
	if err != nil {
		return "", err
	}

	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("path %q is outside repository root %q", targetPath, repoRoot)
	}
	return rel, nil
}

func resolveDeepestSymlink(target string) (string, error) {
	cur := filepath.Clean(target)
	var tail []string
	hops := 0
	for {
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				eval = filepath.Join(eval, tail[i])
			}
			return eval, nil
		}
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > 40 {
				return "", fmt.Errorf("too many levels of symbolic links resolving %q", target)
			}
			linkTarget, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", fmt.Errorf("readlink %q: %w", cur, rerr)
			}
			if !filepath.IsAbs(linkTarget) {
				baseDir := filepath.Dir(cur)
				if evalDir, dErr := filepath.EvalSymlinks(baseDir); dErr == nil {
					baseDir = evalDir
				}
				linkTarget = filepath.Join(baseDir, linkTarget)
			}
			cur = filepath.Clean(linkTarget)
			continue
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(target), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// MatchesSurface returns true if a repo-relative slash path matches a validated surface entry.
func MatchesSurface(relPath string, surface string) bool {
	relPath = path.Clean(strings.TrimPrefix(strings.ReplaceAll(relPath, `\`, "/"), "./"))
	if strings.HasSuffix(surface, "/") {
		prefix := strings.TrimSuffix(surface, "/")
		return relPath == prefix || strings.HasPrefix(relPath, prefix+"/")
	}
	if strings.Contains(surface, "**") {
		return matchDoubleStar(surface, relPath)
	}
	if strings.ContainsAny(surface, "*?[") {
		ok, err := path.Match(surface, relPath)
		return err == nil && ok
	}
	// Exact file or directory prefix match
	return relPath == surface || strings.HasPrefix(relPath, surface+"/")
}

// IsPathAllowed checks whether targetPath inside repoRoot is permitted by surfaces.
func IsPathAllowed(repoRoot, targetPath string, surfaces []string) (bool, string, error) {
	rel, err := ResolveRepoRelative(repoRoot, targetPath)
	if err != nil {
		return false, "", err
	}
	for _, s := range surfaces {
		if MatchesSurface(rel, s) {
			return true, rel, nil
		}
	}
	return false, rel, nil
}

// SurfacesOverlap returns true if two surface lists can match overlapping repository paths.
func SurfacesOverlap(a, b []string) (bool, string) {
	for _, sa := range a {
		for _, sb := range b {
			if singleSurfacesOverlap(sa, sb) {
				return true, fmt.Sprintf("%q overlaps %q", sa, sb)
			}
		}
	}
	return false, ""
}

func singleSurfacesOverlap(a, b string) bool {
	if a == b {
		return true
	}
	pa := surfaceBasePrefix(a)
	pb := surfaceBasePrefix(b)
	if pa == "" || pb == "" {
		return true
	}
	if pa == pb {
		// Same base dir: if neither has wildcards they are exact distinct files unless identical.
		if !hasGlob(a) && !hasGlob(b) && !strings.HasSuffix(a, "/") && !strings.HasSuffix(b, "/") {
			return false
		}
		return MatchesSurface(strings.TrimSuffix(a, "/"), b) || MatchesSurface(strings.TrimSuffix(b, "/"), a) || (hasGlob(a) && hasGlob(b))
	}
	if strings.HasPrefix(pa, pb+"/") || strings.HasPrefix(pb, pa+"/") {
		// One is inside the other's prefix; check if parent entry is a dir/glob that covers child.
		if strings.HasPrefix(pa, pb+"/") {
			return strings.HasSuffix(b, "/") || hasGlob(b) || !strings.Contains(path.Base(b), ".")
		}
		return strings.HasSuffix(a, "/") || hasGlob(a) || !strings.Contains(path.Base(a), ".")
	}
	return false
}

func hasGlob(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

func surfaceBasePrefix(s string) string {
	s = strings.TrimSuffix(s, "/")
	parts := strings.Split(s, "/")
	var static []string
	for _, p := range parts {
		if hasGlob(p) {
			break
		}
		static = append(static, p)
	}
	return strings.Join(static, "/")
}

func matchDoubleStar(pattern, name string) bool {
	pParts := strings.Split(pattern, "/")
	nParts := strings.Split(name, "/")
	return matchParts(pParts, nParts)
}

func matchParts(p, n []string) bool {
	if len(p) == 0 {
		return len(n) == 0
	}
	if p[0] == "**" {
		// Match zero segments or consume one segment
		if matchParts(p[1:], n) {
			return true
		}
		if len(n) > 0 {
			return matchParts(p, n[1:])
		}
		return false
	}
	if len(n) == 0 {
		return false
	}
	ok, err := path.Match(p[0], n[0])
	if err != nil || !ok {
		return false
	}
	return matchParts(p[1:], n[1:])
}
