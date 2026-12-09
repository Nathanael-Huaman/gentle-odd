package design

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	SystemTokensFile = "system.md"
	MaxSystemMDBytes = 256 * 1024
	MaxSystemTokens  = 500
	MaxTokenName     = 64
	MaxTokenValue    = 400
	MaxTokenSection  = 80
	MaxSystemLine    = 1000
)

// DesignToken describes a single CSS custom property parsed from design/system.md.
type DesignToken struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Section string `json:"section"`
	Group   string `json:"group"`
}

// SystemTokensResult is the parsed output of ParseSystemTokens.
type SystemTokensResult struct {
	Exists  bool          `json:"exists"`
	Tokens  []DesignToken `json:"tokens"`
	Problem string        `json:"problem,omitempty"`
}

var (
	tokenHeadingRegex  = regexp.MustCompile(`^##\s+(.*)$`)
	tokenNameRegex     = regexp.MustCompile(`^--[A-Za-z0-9_-]+$`)
	tokenTickedRegex   = regexp.MustCompile("`([^`]+)`")
	tokenRestSpaceOnly = regexp.MustCompile(`^[\s/,&]*$`)
	tokenInlineRegex   = regexp.MustCompile("`(--[A-Za-z0-9_-]+)`[ \\t]*(?::[ \\t]*)?(?:`([^`]+)`|(-?(?:\\d+(?:\\.\\d+)?|\\.\\d+)(?:px|rem|em|%|ms|s)?|#[0-9a-fA-F]{3,8}))[ \\t]*")

	reColorSection  = regexp.MustCompile(`(?i)color`)
	reFontSection   = regexp.MustCompile(`(?i)typograph|font`)
	reSpaceSection  = regexp.MustCompile(`(?i)spacing`)
	reRadiusSection = regexp.MustCompile(`(?i)radius`)
	reMotionSection = regexp.MustCompile(`(?i)motion|animation|transition|easing|duration`)
	reShadowSection = regexp.MustCompile(`(?i)shadow|elevation`)
	reLayoutSection = regexp.MustCompile(`(?i)layout`)
	reMotionValue   = regexp.MustCompile(`(?i)^(?:-?(?:\d+(?:\.\d+)?|\.\d+)m?s|linear|ease(?:-in|-out|-in-out)?|step-start|step-end|(?:cubic-bezier|steps|linear)\(.*\))$`)
	reMotionName    = regexp.MustCompile(`(?i)(?:^|-)(?:ease|easing|duration|delay|motion|transition|stagger|tween|timing|animation)(?:-|$)`)
)

func tokenGroupOf(section, value, name string) string {
	if reColorSection.MatchString(section) {
		return "color"
	}
	if reFontSection.MatchString(section) {
		return "font"
	}
	if reSpaceSection.MatchString(section) {
		return "spacing"
	}
	if reRadiusSection.MatchString(section) {
		return "radius"
	}
	motion := reMotionSection.MatchString(section)
	if reShadowSection.MatchString(section) {
		if motion && (reMotionValue.MatchString(value) || reMotionName.MatchString(name)) {
			return "motion"
		}
		return "shadow"
	}
	if motion {
		return "motion"
	}
	if reLayoutSection.MatchString(section) {
		return "layout"
	}
	return "other"
}

func splitTableCells(line string) ([]string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "|") {
		return nil, false
	}
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")

	var cells []string
	var cur strings.Builder
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '|' && (i == 0 || trimmed[i-1] != '\\') {
			cell := strings.ReplaceAll(cur.String(), `\|`, "|")
			cells = append(cells, strings.TrimSpace(cell))
			cur.Reset()
			continue
		}
		cur.WriteByte(trimmed[i])
	}
	cell := strings.ReplaceAll(cur.String(), `\|`, "|")
	cells = append(cells, strings.TrimSpace(cell))
	return cells, true
}

func extractTicked(cell string) ([]string, string) {
	matches := tokenTickedRegex.FindAllStringSubmatch(cell, -1)
	items := make([]string, 0, len(matches))
	for _, m := range matches {
		items = append(items, strings.TrimSpace(m[1]))
	}
	rest := tokenTickedRegex.ReplaceAllString(cell, "")
	return items, rest
}

func extractTokenPairs(cells []string) [][2]string {
	if len(cells) == 0 {
		return nil
	}
	c0 := cells[0]
	names, rest := extractTicked(c0)
	hasAnyName := false
	allNames := len(names) > 0
	for _, n := range names {
		if tokenNameRegex.MatchString(n) {
			hasAnyName = true
		} else {
			allNames = false
		}
	}
	if !hasAnyName {
		return nil
	}

	if allNames && tokenRestSpaceOnly.MatchString(rest) {
		if len(cells) < 2 {
			return nil
		}
		vals, _ := extractTicked(cells[1])
		if len(vals) != len(names) {
			return nil
		}
		pairs := make([][2]string, len(names))
		for i := range names {
			pairs[i] = [2]string{names[i], vals[i]}
		}
		return pairs
	}

	var pairs [][2]string
	locs := tokenInlineRegex.FindAllStringSubmatchIndex(c0, -1)
	for _, loc := range locs {
		tail := c0[loc[1]:]
		if tail != "" && tail[0] != ',' && tail[0] != ';' && !strings.HasPrefix(tail, "`--") {
			continue
		}
		name := c0[loc[2]:loc[3]]
		var val string
		if loc[4] >= 0 {
			val = c0[loc[4]:loc[5]]
		} else if loc[6] >= 0 {
			val = c0[loc[6]:loc[7]]
		}
		pairs = append(pairs, [2]string{name, strings.TrimSpace(val)})
	}
	return pairs
}

// ParseSystemTokensText parses design tokens from the markdown text of design/system.md.
func ParseSystemTokensText(text string) []DesignToken {
	tokens := make([]DesignToken, 0)
	seen := make(map[string]struct{})
	section := ""

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		if m := tokenHeadingRegex.FindStringSubmatch(line); m != nil {
			section = truncateUTF16(strings.TrimSpace(m[1]), MaxTokenSection)
			continue
		}
		if utf16Len(line) > MaxSystemLine {
			continue
		}
		cells, ok := splitTableCells(line)
		if !ok {
			continue
		}
		for _, pair := range extractTokenPairs(cells) {
			name, val := pair[0], pair[1]
			if utf16Len(name) > MaxTokenName || val == "" || utf16Len(val) > MaxTokenValue {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			if len(tokens) >= MaxSystemTokens {
				return tokens
			}
			seen[name] = struct{}{}
			tokens = append(tokens, DesignToken{
				Name:    name,
				Value:   val,
				Section: section,
				Group:   tokenGroupOf(section, val, name),
			})
		}
	}
	return tokens
}

// ParseSystemTokens reads and parses <designRoot>/system.md without failing on
// missing, unreadable, or oversized files.
func ParseSystemTokens(designRoot string) (*SystemTokensResult, error) {
	absRoot, err := filepath.Abs(designRoot)
	if err != nil {
		return &SystemTokensResult{Exists: false, Tokens: []DesignToken{}}, nil
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return &SystemTokensResult{Exists: false, Tokens: []DesignToken{}}, nil
	}
	realTarget, err := filepath.EvalSymlinks(filepath.Join(realRoot, SystemTokensFile))
	if err != nil || !Within(realRoot, realTarget) || realTarget == realRoot {
		return &SystemTokensResult{Exists: false, Tokens: []DesignToken{}}, nil
	}
	info, err := os.Stat(realTarget)
	if err != nil || !info.Mode().IsRegular() {
		return &SystemTokensResult{Exists: false, Tokens: []DesignToken{}}, nil
	}
	if info.Size() > MaxSystemMDBytes {
		return &SystemTokensResult{Exists: true, Tokens: []DesignToken{}, Problem: "too-large"}, nil
	}
	raw, exists, err := readDesignFile(realTarget, MaxSystemMDBytes)
	if err != nil {
		problem := "unreadable"
		if strings.Contains(err.Error(), "too large") {
			problem = "too-large"
		}
		return &SystemTokensResult{Exists: true, Tokens: []DesignToken{}, Problem: problem}, nil
	}
	if !exists {
		return &SystemTokensResult{Exists: false, Tokens: []DesignToken{}}, nil
	}
	return &SystemTokensResult{
		Exists: true,
		Tokens: ParseSystemTokensText(string(raw)),
	}, nil
}
