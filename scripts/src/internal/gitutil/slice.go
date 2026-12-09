package gitutil

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Ported directly from Gentleman-Programming/gentle-shell lib/commit-slice-signal.ts.

const SliceLines = 400

var (
	commitSegmentRe = regexp.MustCompile(`^\s*(?:[A-Za-z_]\w*=\S+\s+)*git(?:\s+(?:-[Cc]\s+\S+|--\S+(?:=\S+)?))*\s+commit(?:\s|$)`)
	cdSegmentRe     = regexp.MustCompile(`^\s*cd\s+("[^"]+"|'[^']+'|\S+)\s*$`)
	gitCDirRe       = regexp.MustCompile(`\bgit\s+-C\s+("[^"]+"|'[^']+'|\S+)\s+(?:-[Cc]\s+\S+\s+)*commit\b`)
	segSepRe        = regexp.MustCompile(`;|&&|\|\||\n`)
	anySepRe        = regexp.MustCompile(`[;&|(\n]`)

	generatedPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(^|/)package-lock\.json$`),
		regexp.MustCompile(`(^|/)pnpm-lock\.yaml$`),
		regexp.MustCompile(`(^|/)yarn\.lock$`),
		regexp.MustCompile(`(^|/)bun\.lockb?$`),
		regexp.MustCompile(`(^|/)Cargo\.lock$`),
		regexp.MustCompile(`(^|/)go\.sum$`),
		regexp.MustCompile(`(^|/)Gemfile\.lock$`),
		regexp.MustCompile(`(^|/)poetry\.lock$`),
		regexp.MustCompile(`(^|/)composer\.lock$`),
		regexp.MustCompile(`(^|/)uv\.lock$`),
	}
)

// IsGeneratedPath returns true for lockfiles excluded from authored line counts.
func IsGeneratedPath(p string) bool {
	norm := strings.ReplaceAll(p, `\`, "/")
	for _, pat := range generatedPatterns {
		if pat.MatchString(norm) {
			return true
		}
	}
	return false
}

// IsGitCommitCommand returns true if any shell segment starts a `git commit` command.
func IsGitCommitCommand(command string) bool {
	for _, seg := range anySepRe.Split(command, -1) {
		if commitSegmentRe.MatchString(seg) {
			return true
		}
	}
	return false
}

func unquote(v string) string {
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}

// CommitTargetDirectory resolves the directory where `git commit` runs, honoring preceding `cd` and `git -C`.
func CommitTargetDirectory(command, cwd string) string {
	base := cwd
	for _, seg := range segSepRe.Split(command, -1) {
		if commitSegmentRe.MatchString(seg) {
			break
		}
		if m := cdSegmentRe.FindStringSubmatch(seg); m != nil {
			dir := unquote(m[1])
			if filepath.IsAbs(dir) {
				base = filepath.Clean(dir)
			} else {
				base = filepath.Join(base, dir)
			}
		}
	}
	if m := gitCDirRe.FindStringSubmatch(command); m != nil {
		dir := unquote(m[1])
		if filepath.IsAbs(dir) {
			return filepath.Clean(dir)
		}
		return filepath.Join(base, dir)
	}
	return base
}

// RunGit executes git with a 2-second timeout and returns trimmed stdout.
func RunGit(cwd string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = cwd
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// DefaultBranch discovers the repository default branch (origin/HEAD, main, or master).
func DefaultBranch(cwd string) string {
	if remote, err := RunGit(cwd, "symbolic-ref", "-q", "--short", "refs/remotes/origin/HEAD"); err == nil && remote != "" {
		return remote
	}
	for _, name := range []string{"main", "master"} {
		if _, err := RunGit(cwd, "rev-parse", "--verify", "-q", "refs/heads/"+name); err == nil {
			return name
		}
	}
	return ""
}

// CountAuthoredLines parses `git diff --numstat -z -M` output, excluding binary and lockfiles.
func CountAuthoredLines(numstatZ string) int {
	lines := 0
	fields := strings.Split(numstatZ, "\x00")
	for i := 0; i < len(fields); i++ {
		if fields[i] == "" {
			continue
		}
		parts := strings.Split(fields[i], "\t")
		if len(parts) < 3 {
			continue
		}
		added, deleted, inline := parts[0], parts[1], parts[2]
		filePath := inline
		if inline == "" {
			if i+2 < len(fields) {
				filePath = fields[i+2]
				i += 2
			} else {
				continue
			}
		}
		if filePath == "" || added == "-" || deleted == "-" || IsGeneratedPath(filePath) {
			continue
		}
		a, errA := strconv.Atoi(added)
		d, errD := strconv.Atoi(deleted)
		if errA == nil && errD == nil {
			lines += a + d
		}
	}
	return lines
}

// CommitSliceReport returns the one-line commit slice signal for a feature branch, or "" if not applicable.
func CommitSliceReport(cwd string) string {
	branch, err := RunGit(cwd, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil || branch == "" {
		return ""
	}
	target := DefaultBranch(cwd)
	if target == "" || branch == target || "origin/"+branch == target {
		return ""
	}
	base, err := RunGit(cwd, "merge-base", "HEAD", target)
	if err != nil || base == "" {
		return ""
	}
	countStr, err := RunGit(cwd, "rev-list", "--count", base+"..HEAD")
	if err != nil {
		return ""
	}
	commits, err := strconv.Atoi(countStr)
	if err != nil || commits <= 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "diff", "--numstat", "-z", "-M", base, "HEAD")
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	lines := CountAuthoredLines(string(out))
	plural := "s"
	if commits == 1 {
		plural = ""
	}
	head := fmt.Sprintf("Commit slice: %d authored changed lines in %d commit%s on %s since %s (lock files excluded).", lines, commits, plural, branch, target)
	if lines > SliceLines {
		return fmt.Sprintf("%s Past the ~%d-line slice: record the slice boundary in the feature document; choose the delivery shape when publishing.", head, SliceLines)
	}
	return fmt.Sprintf("%s %d lines left before the ~%d-line slice.", head, SliceLines-lines, SliceLines)
}
