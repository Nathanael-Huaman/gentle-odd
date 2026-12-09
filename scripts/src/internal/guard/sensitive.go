package guard

import (
	"regexp"
	"strings"
)

// Ported directly from Gentleman-Programming/gentle-shell lib/sensitive-paths.ts.
var (
	envPathPattern      = regexp.MustCompile(`(^|/)\.env($|[./_-])`)
	envFileNamePattern  = regexp.MustCompile(`(^|/)\.env([._-][^/]*)?$`)
	sshDirectoryPattern = regexp.MustCompile(`(^|/)\.ssh(/|$)`)

	sensitivePathPatterns = []*regexp.Regexp{
		sshDirectoryPattern,
		regexp.MustCompile(`(^|/)\.credentials(/|$)`),
		regexp.MustCompile(`(^|/)library/keychains(/|$)`),
		regexp.MustCompile(`(^|/)\.aws/credentials$`),
		regexp.MustCompile(`(^|/)\.config/gh/hosts\.ya?ml$`),
		regexp.MustCompile(`(^|/)secrets(/|$)`),
		envPathPattern,
		regexp.MustCompile(`(^|/)\.(envrc|netrc)($|/)`),
		regexp.MustCompile(`(^|/)auth\.json$`),
		regexp.MustCompile(`\.(pem|key|p12|pfx)$`),
	}
)

// NormalizePath normalizes a file path to lowercase with forward slashes.
func NormalizePath(p string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
}

// MatchesSensitivePathPattern checks a path already normalized to lowercase with forward slashes.
func MatchesSensitivePathPattern(normalized string) bool {
	for _, pat := range sensitivePathPatterns {
		if pat.MatchString(normalized) {
			return true
		}
	}
	return false
}

// IsSensitivePath returns true if a raw path matches any sensitive-path policy rule.
func IsSensitivePath(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	return MatchesSensitivePathPattern(NormalizePath(p))
}

// IsEnvFilePath returns true when the final component is an env file name and no other pattern denies it.
func IsEnvFilePath(normalized string) bool {
	if !envFileNamePattern.MatchString(normalized) {
		return false
	}
	for _, pat := range sensitivePathPatterns {
		if pat != envPathPattern && pat.MatchString(normalized) {
			return false
		}
	}
	return true
}

// FindSensitivePathInCommand inspects tokenized shell arguments (ignoring heredoc bodies)
// and returns the first argument that looks like a sensitive file path.
func FindSensitivePathInCommand(command string) (string, bool) {
	tokens := tokenize(command, true)
	for _, tok := range tokens {
		if tok.operator || tok.value == "" {
			continue
		}
		candidate := tok.value
		// Strip common flag=path prefixes like --file=.env or -i ~/.ssh/id_rsa
		if idx := strings.IndexByte(candidate, '='); idx > 0 && strings.HasPrefix(candidate, "-") {
			candidate = candidate[idx+1:]
		}
		if strings.HasPrefix(candidate, "-") {
			continue
		}
		// Strip leading ~ so ~/.ssh/id_rsa normalizes cleanly
		candidate = strings.TrimPrefix(candidate, "~")
		if IsSensitivePath(candidate) {
			return tok.value, true
		}
	}
	return "", false
}
