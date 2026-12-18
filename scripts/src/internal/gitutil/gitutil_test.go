package gitutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func canonicalPath(t *testing.T, base, p string) string {
	t.Helper()
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	p = filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return p
}

func assertParityWithGit(t *testing.T, dir string, got RepoPaths) {
	t.Helper()
	wantRoot := canonicalPath(t, dir, runGitOut(t, dir, "rev-parse", "--show-toplevel"))
	wantGitDir := canonicalPath(t, dir, runGitOut(t, dir, "rev-parse", "--git-dir"))
	wantCommonDir := canonicalPath(t, dir, runGitOut(t, dir, "rev-parse", "--git-common-dir"))
	wantBranch := runGitOut(t, dir, "rev-parse", "--abbrev-ref", "HEAD")

	if got.RepoRoot != wantRoot {
		t.Errorf("RepoRoot = %q, want %q", got.RepoRoot, wantRoot)
	}
	if got.GitDir != wantGitDir {
		t.Errorf("GitDir = %q, want %q", got.GitDir, wantGitDir)
	}
	if got.CommonDir != wantCommonDir {
		t.Errorf("CommonDir = %q, want %q", got.CommonDir, wantCommonDir)
	}
	if wantBranch == "HEAD" {
		if !got.Detached {
			t.Errorf("Detached = false, want true on detached HEAD")
		}
		wantShort := runGitOut(t, dir, "rev-parse", "--short=7", "HEAD")
		if got.Branch != wantShort {
			t.Errorf("Branch = %q, want %q (detached short SHA)", got.Branch, wantShort)
		}
	} else {
		if got.Detached {
			t.Errorf("Detached = true, want false on branch %q", wantBranch)
		}
		if got.Branch != wantBranch {
			t.Errorf("Branch = %q, want %q", got.Branch, wantBranch)
		}
	}
}

func clearGitEnvs(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES"} {
		orig, had := os.LookupEnv(k)
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(k, orig)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}
}

func TestResolveRepoPathsStandardRepoAndWorktreeParity(t *testing.T) {
	clearGitEnvs(t)

	repo := t.TempDir()
	runGitTest(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repo, "add", ".")
	runGitTest(t, repo, "commit", "-m", "chore: init")

	// Standard repo root
	gotRoot, ok := ResolveRepoPaths(repo)
	if !ok {
		t.Fatalf("ResolveRepoPaths(repo) returned ok=false")
	}
	assertParityWithGit(t, repo, gotRoot)

	// Nested subdirectory
	nested := filepath.Join(repo, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	gotNested, ok := ResolveRepoPaths(nested)
	if !ok {
		t.Fatalf("ResolveRepoPaths(nested) returned ok=false")
	}
	assertParityWithGit(t, nested, gotNested)

	// Regular file inside repo starts from parent directory
	filePath := filepath.Join(nested, "file.txt")
	if err := os.WriteFile(filePath, []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotFile, ok := ResolveRepoPaths(filePath)
	if !ok {
		t.Fatalf("ResolveRepoPaths(filePath) returned ok=false")
	}
	if gotFile != gotNested {
		t.Errorf("ResolveRepoPaths(filePath) = %+v, want %+v", gotFile, gotNested)
	}

	// Linked worktree (.git file + commondir)
	wt := filepath.Join(t.TempDir(), "wt-feature")
	runGitTest(t, repo, "worktree", "add", "-b", "feat/wt-branch", wt)
	gotWT, ok := ResolveRepoPaths(wt)
	if !ok {
		t.Fatalf("ResolveRepoPaths(wt) returned ok=false")
	}
	assertParityWithGit(t, wt, gotWT)
	if gotWT.CommonDir != gotRoot.CommonDir {
		t.Errorf("worktree CommonDir = %q, want main repo CommonDir %q", gotWT.CommonDir, gotRoot.CommonDir)
	}
	if gotWT.GitDir == gotWT.CommonDir {
		t.Errorf("worktree GitDir %q should differ from CommonDir %q", gotWT.GitDir, gotWT.CommonDir)
	}

	// Detached HEAD in worktree (40-char SHA -> 7-char branch + Detached=true)
	sha := runGitOut(t, wt, "rev-parse", "HEAD")
	runGitTest(t, wt, "checkout", "--detach", sha)
	gotDetached, ok := ResolveRepoPaths(wt)
	if !ok {
		t.Fatalf("ResolveRepoPaths(detached wt) returned ok=false")
	}
	assertParityWithGit(t, wt, gotDetached)
}

func TestResolveRepoPathsSubmoduleAndHEADVariants(t *testing.T) {
	clearGitEnvs(t)

	base := t.TempDir()
	// Submodule-style .git file without commondir (relative gitdir path)
	subWork := filepath.Join(base, "super", "modules", "sub")
	subGitDir := filepath.Join(base, "super", ".git", "modules", "sub")
	if err := os.MkdirAll(subWork, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subWork, ".git"), []byte("gitdir: ../../.git/modules/sub\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subGitDir, "HEAD"), []byte("ref: refs/heads/sub-main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, ok := ResolveRepoPaths(subWork)
	if !ok {
		t.Fatalf("ResolveRepoPaths(submodule) returned ok=false")
	}
	wantRoot := canonicalPath(t, "", subWork)
	wantGitDir := canonicalPath(t, "", subGitDir)
	if got.RepoRoot != wantRoot || got.GitDir != wantGitDir || got.CommonDir != wantGitDir {
		t.Errorf("submodule paths = %+v, want root=%q gitDir=%q commonDir=%q", got, wantRoot, wantGitDir, wantGitDir)
	}
	if got.Branch != "sub-main" || got.Detached {
		t.Errorf("submodule branch/detached = (%q, %v), want (sub-main, false)", got.Branch, got.Detached)
	}

	// 64-char SHA detached HEAD (SHA-256 object format)
	sha64 := strings.Repeat("a1b2c3d4", 8)
	if err := os.WriteFile(filepath.Join(subGitDir, "HEAD"), []byte(sha64+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got64, ok := ResolveRepoPaths(subWork)
	if !ok {
		t.Fatalf("ResolveRepoPaths(64-char HEAD) returned ok=false")
	}
	if !got64.Detached || got64.Branch != sha64[:7] {
		t.Errorf("64-char detached HEAD = (%q, %v), want (%q, true)", got64.Branch, got64.Detached, sha64[:7])
	}

	// Symbolic ref outside refs/heads/ -> ok=true with Branch=""
	if err := os.WriteFile(filepath.Join(subGitDir, "HEAD"), []byte("ref: refs/tags/v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotSym, ok := ResolveRepoPaths(subWork)
	if !ok {
		t.Fatalf("ResolveRepoPaths(non-heads ref) returned ok=false")
	}
	if gotSym.Branch != "" || gotSym.Detached {
		t.Errorf("non-heads ref = (%q, %v), want (\"\", false)", gotSym.Branch, gotSym.Detached)
	}
}

func TestResolveRepoPathsFallbacksAndValidation(t *testing.T) {
	clearGitEnvs(t)

	// Non-git directory
	nonGit := t.TempDir()
	if got, ok := ResolveRepoPaths(nonGit); ok || got != (RepoPaths{}) {
		t.Errorf("non-git dir should return ok=false, got (%+v, %v)", got, ok)
	}

	// Empty .git directory (missing HEAD)
	emptyGitRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(emptyGitRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolveRepoPaths(emptyGitRepo); ok {
		t.Errorf("empty .git dir should return ok=false, got %+v", got)
	}

	// Empty HEAD file
	if err := os.WriteFile(filepath.Join(emptyGitRepo, ".git", "HEAD"), []byte("   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolveRepoPaths(emptyGitRepo); ok {
		t.Errorf("empty HEAD should return ok=false, got %+v", got)
	}

	// Invalid HEAD content
	if err := os.WriteFile(filepath.Join(emptyGitRepo, ".git", "HEAD"), []byte("not-a-sha-or-ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolveRepoPaths(emptyGitRepo); ok {
		t.Errorf("invalid HEAD should return ok=false, got %+v", got)
	}

	// Reftable HEAD (ref: refs/heads/.invalid) -> ok=false
	if err := os.WriteFile(filepath.Join(emptyGitRepo, ".git", "HEAD"), []byte("ref: refs/heads/.invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolveRepoPaths(emptyGitRepo); ok {
		t.Errorf("reftable .invalid HEAD should return ok=false, got %+v", got)
	}

	// Symlinked HEAD -> ok=false
	symHeadRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symHeadRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	realHead := filepath.Join(t.TempDir(), "real-HEAD")
	if err := os.WriteFile(realHead, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realHead, filepath.Join(symHeadRepo, ".git", "HEAD")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got, ok := ResolveRepoPaths(symHeadRepo); ok {
		t.Errorf("symlinked HEAD should return ok=false, got %+v", got)
	}

	// Symlinked commondir -> ok=false
	symCommonWork := t.TempDir()
	symCommonMain := filepath.Join(t.TempDir(), "main-git")
	symCommonWT := filepath.Join(t.TempDir(), "wt-git")
	if err := os.MkdirAll(symCommonMain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(symCommonWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symCommonWT, "HEAD"), []byte("ref: refs/heads/wt-branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	realCommonFile := filepath.Join(t.TempDir(), "real-commondir")
	if err := os.WriteFile(realCommonFile, []byte(symCommonMain+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realCommonFile, filepath.Join(symCommonWT, "commondir")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.WriteFile(filepath.Join(symCommonWork, ".git"), []byte("gitdir: "+symCommonWT+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolveRepoPaths(symCommonWork); ok {
		t.Errorf("symlinked commondir should return ok=false, got %+v", got)
	}

	// Malformed .git files
	validTarget := filepath.Join(t.TempDir(), "real-git")
	if err := os.MkdirAll(validTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(validTarget, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)

	malformed := map[string]string{
		"wrong prefix":       "notgitdir: " + validTarget + "\n",
		"uppercase prefix":   "GITDIR: " + validTarget + "\n",
		"empty target":       "gitdir:   \n",
		"nul byte":           "gitdir: " + validTarget + "\x00extra\n",
		"embedded newline":   "gitdir: " + validTarget + "\nextra\n",
		"missing target dir": "gitdir: " + filepath.Join(t.TempDir(), "does-not-exist") + "\n",
		"oversized":          "gitdir: " + strings.Repeat("a", 5000) + "\n",
	}
	for name, body := range malformed {
		t.Run("malformed .git file/"+name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, ".git"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if got, ok := ResolveRepoPaths(d); ok {
				t.Errorf("%s: expected ok=false, got %+v", name, got)
			}
		})
	}

	// Malformed commondir inside worktree gitdir -> ok=false
	for name, body := range map[string]string{
		"nul byte":         "/tmp/x\x00y\n",
		"embedded newline": "/tmp/x\ny\n",
		"missing dir":      filepath.Join(t.TempDir(), "missing-common") + "\n",
	} {
		t.Run("malformed commondir/"+name, func(t *testing.T) {
			d := t.TempDir()
			gd := filepath.Join(t.TempDir(), "wt-git")
			if err := os.MkdirAll(gd, 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
			_ = os.WriteFile(filepath.Join(gd, "commondir"), []byte(body), 0o644)
			_ = os.WriteFile(filepath.Join(d, ".git"), []byte("gitdir: "+gd+"\n"), 0o644)
			if got, ok := ResolveRepoPaths(d); ok {
				t.Errorf("%s: expected ok=false, got %+v", name, got)
			}
		})
	}

	// Symlink .git -> ok=false
	symRepo := t.TempDir()
	if err := os.Symlink(validTarget, filepath.Join(symRepo, ".git")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got, ok := ResolveRepoPaths(symRepo); ok {
		t.Errorf("symlink .git should return ok=false, got %+v", got)
	}

	// Valid repo with env overrides -> ok=false
	validRepo := t.TempDir()
	runGitTest(t, validRepo, "init", "-b", "main")
	for _, envName := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES"} {
		t.Run("env/"+envName, func(t *testing.T) {
			clearGitEnvs(t)
			t.Setenv(envName, "/tmp/override")
			if got, ok := ResolveRepoPaths(validRepo); ok || got != (RepoPaths{}) {
				t.Errorf("env %s set: expected ok=false, got (%+v, %v)", envName, got, ok)
			}
		})
	}
}
