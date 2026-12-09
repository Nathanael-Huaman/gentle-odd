package gitutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestIsGitCommitCommandAndTargetDir(t *testing.T) {
	if !IsGitCommitCommand(`git commit -m "feat: add x"`) {
		t.Error("expected git commit to be detected")
	}
	if !IsGitCommitCommand(`cd sub && git commit -m "ok"`) {
		t.Error("expected chained git commit to be detected")
	}
	if IsGitCommitCommand(`echo "git commit -m fake"`) {
		t.Error("expected echo string not to be detected as git commit")
	}
	got := CommitTargetDirectory(`cd nested && git -C deep commit -m "x"`, "/repo")
	if got != "/repo/nested/deep" {
		t.Errorf("expected /repo/nested/deep, got %q", got)
	}
}

func TestCommitSliceReportExcludesLockfiles(t *testing.T) {
	repo := t.TempDir()
	runGitTest(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644)
	runGitTest(t, repo, "add", ".")
	runGitTest(t, repo, "commit", "-m", "chore: init")

	// On main branch: no slice report
	if rep := CommitSliceReport(repo); rep != "" {
		t.Errorf("expected empty report on main, got %q", rep)
	}

	// Create feature branch with 10 authored lines + 500 lockfile lines
	runGitTest(t, repo, "checkout", "-b", "feat/test-slice")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte(strings.Repeat("line\n", 10)), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "pnpm-lock.yaml"), []byte(strings.Repeat("lock\n", 500)), 0o644)
	runGitTest(t, repo, "add", ".")
	runGitTest(t, repo, "commit", "-m", "feat: small slice with lockfile")

	rep := CommitSliceReport(repo)
	if !strings.Contains(rep, "10 authored changed lines in 1 commit on feat/test-slice since main") {
		t.Errorf("unexpected under-budget slice report: %q", rep)
	}
	if !strings.Contains(rep, "390 lines left") {
		t.Errorf("expected remaining lines count, got %q", rep)
	}

	// Push past 400 authored lines
	_ = os.WriteFile(filepath.Join(repo, "big.go"), []byte(strings.Repeat("x\n", 410)), 0o644)
	runGitTest(t, repo, "add", ".")
	runGitTest(t, repo, "commit", "-m", "feat: exceed slice")

	rep2 := CommitSliceReport(repo)
	if !strings.Contains(rep2, "420 authored changed lines in 2 commits") || !strings.Contains(rep2, "Past the ~400-line slice") {
		t.Errorf("unexpected over-budget slice report: %q", rep2)
	}
}
