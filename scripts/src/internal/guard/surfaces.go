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
var allowedSurfacesHeadingRe = regexp.MustCompile(`(?mi)^## Allowed edit surfaces[ \t]*\r?$`)
var listMarkerRe = regexp.MustCompile(`^(?:[-*+]|\d+[.)]) +`)

// IsMarkdownHeadingLine reports whether line terminates a surfaces section:
// 0-3 leading ASCII spaces, 1-6 '#', then an ASCII space (gentle-pi parity).
func IsMarkdownHeadingLine(line string) bool {
	return markdownHeadingLineRe.MatchString(strings.TrimSuffix(line, "\r"))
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

func validateSurfaceEntry(entry string, backticked bool) (string, error) {
	if entry == "" {
		return "", fmt.Errorf("empty surface entry")
	}
	if strings.ContainsAny(entry, "\n\r") {
		return "", fmt.Errorf("surface %q contains control characters", entry)
	}
	if !backticked && strings.ContainsAny(entry, " \t") {
		return "", fmt.Errorf("surface %q contains whitespace; wrap the whole entry in backticks for a path with spaces", entry)
	}
	if strings.HasPrefix(entry, "/") || strings.HasPrefix(entry, `\`) || strings.HasPrefix(entry, "~") || (len(entry) >= 2 && entry[1] == ':') {
		return "", fmt.Errorf("surface %q must be repository-relative, not absolute", entry)
	}
	norm := strings.ReplaceAll(entry, `\`, "/")
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "~") || (len(norm) >= 2 && norm[1] == ':') {
		return "", fmt.Errorf("surface %q must be repository-relative, not absolute", entry)
	}
	isDirPrefix := strings.HasSuffix(norm, "/")
	normClean := path.Clean(strings.TrimSuffix(norm, "/"))
	if normClean == "." || normClean == "" || normClean == "/" || normClean == "*" || normClean == "**" || normClean == "**/*" {
		return "", fmt.Errorf("surface %q is too broad (never '.' or bare repository root)", entry)
	}
	if normClean == ".." || strings.HasPrefix(normClean, "../") || strings.Contains(normClean, "/../") || strings.HasSuffix(normClean, "/..") {
		return "", fmt.Errorf("surface %q escapes repository root", entry)
	}
	firstSeg := strings.Split(normClean, "/")[0]
	if strings.ContainsAny(firstSeg, "*?[") {
		return "", fmt.Errorf("surface %q starts with a glob, so it spans the whole repository", entry)
	}
	if isDirPrefix {
		normClean += "/"
	}
	return normClean, nil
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
		normClean, err := validateSurfaceEntry(entry, backticked)
		if err != nil {
			return nil, err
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
		entry, backticked := surfaceEntryPath(strings.TrimSpace(raw))
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == "-" || entry == "*" || entry == "+" {
			return nil, fmt.Errorf("allowed edit surfaces entry is a list marker with no path")
		}
		if strings.Contains(entry, "`") && !backticked {
			return nil, fmt.Errorf("surface %q has stray backticks or text outside its backticked path", raw)
		}
		normClean, err := validateSurfaceEntry(entry, backticked)
		if err != nil {
			return nil, err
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
	// Check exact file match and literal directory prefix before path.Match
	// interprets bracketed route segments (e.g. [...path], [id]) as character classes.
	if relPath == surface || (!strings.ContainsAny(surface, "*?") && strings.HasPrefix(relPath, surface+"/")) {
		return true
	}
	if strings.Contains(surface, "**") || strings.Contains(surface, "[") {
		return matchDoubleStar(surface, relPath)
	}
	if strings.ContainsAny(surface, "*?") {
		ok, err := path.Match(surface, relPath)
		return err == nil && ok
	}
	return false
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
			return strings.HasSuffix(b, "/") || hasGlob(b) || MatchesSurface(strings.TrimSuffix(a, "/"), b) || !strings.Contains(path.Base(b), ".")
		}
		return strings.HasSuffix(a, "/") || hasGlob(a) || MatchesSurface(strings.TrimSuffix(b, "/"), a) || !strings.Contains(path.Base(a), ".")
	}
	return false
}

func hasGlob(s string) bool {
	for _, seg := range strings.Split(strings.TrimSuffix(s, "/"), "/") {
		if segmentHasGlob(seg) {
			return true
		}
	}
	return false
}

func segmentHasGlob(seg string) bool {
	if strings.ContainsAny(seg, "*?") {
		return true
	}
	return hasCharClassGlob(seg)
}

// hasCharClassGlob distinguishes genuine glob character classes (such as
// "file_[0-9].go", "file_[ab].go", "[a-z]", "[0-9a-f]", or "[^0-9]") from
// literal bracketed route segments (such as "[...path]", "[[...slug]]",
// "[id]", "[locale]", "[id].tsx", "[user-id]", or "[lang=locale]").
func hasCharClassGlob(seg string) bool {
	i := 0
	for i < len(seg) {
		open := strings.IndexByte(seg[i:], '[')
		if open < 0 {
			return false
		}
		open += i
		closeRel := strings.IndexByte(seg[open+1:], ']')
		if closeRel < 0 {
			return false
		}
		closeIdx := open + 1 + closeRel
		if open == 0 && strings.HasPrefix(seg, "[[") {
			if close2 := strings.Index(seg[open:], "]]"); close2 >= 0 {
				i = open + close2 + 2
				continue
			}
			i = closeIdx + 1
			continue
		}
		if open == 0 && strings.HasPrefix(seg, "[...") {
			i = closeIdx + 1
			continue
		}
		if open > 0 {
			return true
		}
		inner := seg[open+1 : closeIdx]
		if len(inner) > 0 && (inner[0] == '^' || isCharClassRanges(inner)) {
			return true
		}
		i = closeIdx + 1
	}
	return false
}

func isCharClassRanges(s string) bool {
	if len(s) == 0 || len(s)%3 != 0 {
		return false
	}
	for i := 0; i < len(s); i += 3 {
		lo, dash, hi := s[i], s[i+1], s[i+2]
		if dash != '-' || lo > hi || !sameASCIIClass(lo, hi) {
			return false
		}
	}
	return true
}

func sameASCIIClass(a, b byte) bool {
	switch {
	case a >= '0' && a <= '9' && b >= '0' && b <= '9':
		return true
	case a >= 'a' && a <= 'z' && b >= 'a' && b <= 'z':
		return true
	case a >= 'A' && a <= 'Z' && b >= 'A' && b <= 'Z':
		return true
	default:
		return false
	}
}

func surfaceBasePrefix(s string) string {
	s = strings.TrimSuffix(s, "/")
	parts := strings.Split(s, "/")
	var static []string
	for _, p := range parts {
		if segmentHasGlob(p) {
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
	if !matchSegment(p[0], n[0]) {
		return false
	}
	return matchParts(p[1:], n[1:])
}

func matchSegment(pSeg, nSeg string) bool {
	if pSeg == nSeg {
		return true
	}
	if !segmentHasGlob(pSeg) {
		return false
	}
	ok, err := path.Match(pSeg, nSeg)
	return err == nil && ok
}
