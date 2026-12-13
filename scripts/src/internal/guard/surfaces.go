package guard

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Ported from Gentleman-Programming/gentle-shell lib/writer-surfaces.ts and orchestrator-full-delegation-card.md.

var markdownHeadingLineRe = regexp.MustCompile(`^ {0,3}#{1,6} `)
var allowedSurfacesHeadingRe = regexp.MustCompile(`(?mi)^## Allowed edit surfaces[ \t]*$`)
var listMarkerRe = regexp.MustCompile(`^(?:[-*+]|\d+[.)]) +`)

// IsMarkdownHeadingLine reports whether line terminates a surfaces section:
// 0-3 leading ASCII spaces, 1-6 '#', then an ASCII space (gentle-pi parity).
func IsMarkdownHeadingLine(line string) bool {
	return markdownHeadingLineRe.MatchString(line)
}

func surfaceEntryPath(rawLine string) (string, bool) {
	line := rawLine
	n := 0
	for n < len(line) && n < 3 && line[n] == ' ' {
		n++
	}
	line = line[n:]
	line = strings.TrimRight(line, " \t")
	unlisted := listMarkerRe.ReplaceAllString(line, "")
	if len(unlisted) >= 2 && strings.HasPrefix(unlisted, "`") && strings.HasSuffix(unlisted, "`") && strings.Count(unlisted, "`") == 2 {
		inner := unlisted[1 : len(unlisted)-1]
		if inner != "" && !strings.ContainsAny(inner, "`\n\r") {
			return inner, true
		}
	}
	return unlisted, false
}

func validateSurfaceEntry(entry string, backticked bool) error {
	if entry == "" {
		return fmt.Errorf("empty surface entry")
	}
	if strings.ContainsAny(entry, "\n\r") {
		return fmt.Errorf("surface %q contains control characters", entry)
	}
	if !backticked && strings.ContainsAny(entry, " \t") {
		return fmt.Errorf("surface %q contains whitespace; wrap the whole entry in backticks for a path with spaces", entry)
	}
	if strings.HasPrefix(entry, "/") || strings.HasPrefix(entry, `\`) || strings.HasPrefix(entry, "~") || (len(entry) >= 2 && entry[1] == ':') {
		return fmt.Errorf("surface %q must be repository-relative, not absolute", entry)
	}
	norm := strings.ReplaceAll(entry, `\`, "/")
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "~") || (len(norm) >= 2 && norm[1] == ':') {
		return fmt.Errorf("surface %q must be repository-relative, not absolute", entry)
	}
	isDirPrefix := strings.HasSuffix(norm, "/")
	normClean := path.Clean(strings.TrimSuffix(norm, "/"))
	if normClean == "." || normClean == "" || normClean == "/" || normClean == "*" || normClean == "**" || normClean == "**/*" {
		return fmt.Errorf("surface %q is too broad (never '.' or bare repository root)", entry)
	}
	if normClean == ".." || strings.HasPrefix(normClean, "../") || strings.Contains(normClean, "/../") || strings.HasSuffix(normClean, "/..") {
		return fmt.Errorf("surface %q escapes repository root", entry)
	}
	firstSeg := strings.Split(normClean, "/")[0]
	if strings.ContainsAny(firstSeg, "*?[") {
		return fmt.Errorf("surface %q starts with a glob, so it spans the whole repository", entry)
	}
	_ = isDirPrefix
	return nil
}

// ParseAllowedEditSurfaces extracts and validates the `## Allowed edit surfaces`
// section from prompt text. Entries run until the next Markdown heading
// (0-3 spaces + 1-6 '#' + space), a SYSTEM_MESSAGE close, or end of text.
// Whole-entry backticked paths may contain whitespace.
func ParseAllowedEditSurfaces(text string) ([]string, error) {
	loc := allowedSurfacesHeadingRe.FindStringIndex(text)
	if loc == nil {
		return nil, fmt.Errorf("no `## Allowed edit surfaces` heading found")
	}
	rest := text[loc[1]:]
	if strings.HasPrefix(rest, "\r\n") {
		rest = rest[2:]
	} else if strings.HasPrefix(rest, "\n") {
		rest = rest[1:]
	}
	var entries []string
	for _, rawLine := range strings.Split(rest, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if IsMarkdownHeadingLine(line) {
			break
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "</SYSTEM_MESSAGE>") {
			break
		}
		if trimmed == "-" || trimmed == "*" || trimmed == "+" {
			return nil, fmt.Errorf("allowed edit surfaces entry is a list marker with no path")
		}
		entry, backticked := surfaceEntryPath(line)
		entry = strings.TrimSpace(entry)
		if entry == "" || entry == "-" || entry == "*" || entry == "+" {
			return nil, fmt.Errorf("allowed edit surfaces entry is a list marker with no path")
		}
		if strings.Contains(entry, "`") && !backticked {
			return nil, fmt.Errorf("surface %q has stray backticks or text outside its backticked path", line)
		}
		if err := validateSurfaceEntry(entry, backticked); err != nil {
			return nil, err
		}
		norm := strings.ReplaceAll(entry, `\`, "/")
		norm = strings.TrimPrefix(norm, "./")
		isDir := strings.HasSuffix(norm, "/")
		normClean := path.Clean(strings.TrimSuffix(norm, "/"))
		if isDir {
			normClean += "/"
		}
		entries = append(entries, normClean)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("allowed edit surfaces section has no entries")
	}
	return entries, nil
}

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
