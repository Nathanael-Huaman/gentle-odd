package tui

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"gentle-odd/internal/runner"
)

var (
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	idRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,}$`)
)

// DefaultModelCatalog provides a safe fallback list when `agy models` is unavailable.
var DefaultModelCatalog = []string{
	"gemini-4-neon-high",
	"gemini-4-neon-xhigh",
	"gemini-4-neon-medium",
	"gemini-4-neon-low",
	"gemini-4-carbon-high",
	"gemini-4-carbon-medium",
	"gemini-4-carbon-low",
	"gemini-4-hydrogen-high",
	"gemini-4-hydrogen-medium",
	"gemini-4-hydrogen-low",
	"claude-opus-5-5-high",
	"claude-opus-5-5-medium",
	"claude-opus-5-5-low",
	"claude-sonnet-5-5-high",
	"claude-sonnet-5-5-medium",
	"claude-sonnet-5-5-low",
}

// ParseAgyModelsOutput extracts model IDs from `agy models` stdout.
func ParseAgyModelsOutput(raw string) []string {
	clean := strings.ReplaceAll(ansiRe.ReplaceAllString(raw, ""), "\r", "\n")
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(clean, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		id := fields[0]
		if !idRe.MatchString(id) || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// FetchAvailableModels queries `agy models` with a short timeout and falls back to DefaultModelCatalog.
func FetchAvailableModels() ([]string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, runner.AgyBinary(), "models")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return append([]string(nil), DefaultModelCatalog...), false
	}
	parsed := ParseAgyModelsOutput(stdout.String())
	if len(parsed) == 0 {
		return append([]string(nil), DefaultModelCatalog...), false
	}
	return parsed, true
}
