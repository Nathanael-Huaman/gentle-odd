package design

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	SourceMaxDepth = 6
	SourceMaxFiles = 5000
	SourceMaxBytes = 256 * 1024
)

var (
	skippedSourceDirs = map[string]struct{}{
		"node_modules": {},
		"dist":         {},
		"build":        {},
		"out":          {},
		"coverage":     {},
		"vendor":       {},
	}

	reTailwindConfig = regexp.MustCompile(`^tailwind\.config\.(?:js|cjs|mjs|ts)$`)
	reTokenFile      = regexp.MustCompile(`(?i)^(?:.*[.\-_])?tokens(?:[.\-_].*)?\.(?:json|js|ts|css)$`)
	reTestFile       = regexp.MustCompile(`(?i)\.(?:test|spec)\.[^.]+$`)
	reStylesheet     = regexp.MustCompile(`\.(?:css|scss|pcss)$`)
	reThemeFile      = regexp.MustCompile(`^theme\.(?:js|ts)$`)
	reCSSComment     = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reThemeBlockProp = regexp.MustCompile(`(?::root|\[data-theme[^\]]*\])[^{};]*\{[^}]*--[\w-]+\s*:`)
	reJSExport       = regexp.MustCompile(`\bexport\b|module\.exports`)
	reColorsKey      = regexp.MustCompile(`\bcolou?rs\s*[:=]`)
)

// DesignSourcesResult describes detected design system sources and staleness vs design/system.md.
type DesignSourcesResult struct {
	Sources      []string `json:"sources"`
	StaleSources []string `json:"staleSources"`
	SystemExists bool     `json:"systemExists"`
}

func readHead(path string, buf []byte) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return ""
	}
	return string(buf[:n])
}

func isDesignSourceFile(name, fullPath string, buf []byte) bool {
	if reTailwindConfig.MatchString(name) || (reTokenFile.MatchString(name) && !reTestFile.MatchString(name)) {
		return true
	}
	if reStylesheet.MatchString(name) {
		head := readHead(fullPath, buf)
		stripped := reCSSComment.ReplaceAllString(head, "")
		return strings.Contains(stripped, "@theme") || reThemeBlockProp.MatchString(stripped)
	}
	if reThemeFile.MatchString(name) {
		head := readHead(fullPath, buf)
		return reJSExport.MatchString(head) && reColorsKey.MatchString(head)
	}
	return false
}

// DetectDesignSources performs a bounded, non-symlink-following walk of repoRoot
// for design source files and checks staleness against <designRoot>/system.md.
func DetectDesignSources(repoRoot, designRoot string) (*DesignSourcesResult, error) {
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}
	absDesign := ""
	if designRoot != "" {
		if d, derr := filepath.Abs(designRoot); derr == nil {
			absDesign = filepath.Clean(d)
		}
	}

	buf := make([]byte, SourceMaxBytes)
	found := make([]string, 0)
	files := 0

	var walk func(dir, rel string, depth int) bool
	walk = func(dir, rel string, depth int) bool {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return true
		}
		for _, entry := range entries {
			name := entry.Name()
			full := filepath.Join(dir, name)
			entryRel := name
			if rel != "" {
				entryRel = rel + "/" + name
			}

			// os.ReadDir uses Lstat; symlinks return false for both IsDir() and Type().IsRegular().
			if entry.IsDir() {
				if strings.HasPrefix(name, ".") {
					continue
				}
				if _, skip := skippedSourceDirs[name]; skip {
					continue
				}
				if depth == 0 && name == "design" {
					continue
				}
				if absDesign != "" && filepath.Clean(full) == absDesign {
					continue
				}
				if depth+1 > SourceMaxDepth {
					continue
				}
				if !walk(full, entryRel, depth+1) {
					return false
				}
				continue
			}

			if entry.Type().IsRegular() {
				files++
				if files > SourceMaxFiles {
					return false
				}
				if isDesignSourceFile(name, full, buf) {
					found = append(found, entryRel)
				}
			}
		}
		return true
	}

	walk(absRepo, "", 0)
	sort.Strings(found)

	res := &DesignSourcesResult{
		Sources:      found,
		StaleSources: []string{},
	}

	if absDesign != "" {
		sysPath := filepath.Join(absDesign, SystemTokensFile)
		if sysInfo, err := os.Stat(sysPath); err == nil && sysInfo.Mode().IsRegular() {
			res.SystemExists = true
			sysMtime := sysInfo.ModTime()
			for _, src := range found {
				srcPath := filepath.Join(absRepo, filepath.FromSlash(src))
				if info, err := os.Stat(srcPath); err == nil {
					if info.ModTime().After(sysMtime) {
						res.StaleSources = append(res.StaleSources, src)
					}
				}
			}
		}
	}

	return res, nil
}
