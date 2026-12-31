package guard

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestScratchPolicyGuardBoundaries(t *testing.T) {
	scratch := t.TempDir()
	if err := os.Symlink("/", filepath.Join(scratch, "escape")); err != nil { t.Fatal(err) }
	if err := os.Symlink("/nonexistent-outside-temp", filepath.Join(scratch, "dangling")); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(scratch, "auth.js"), []byte("console.log(1)"), 0o644); err != nil { t.Fatal(err) }
	if err := os.MkdirAll(filepath.Join(scratch, "bin"), 0o755); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(scratch, "bin", "cli.mjs"), []byte("console.log(1)"), 0o644); err != nil { t.Fatal(err) }
	for _, tc := range []struct { cmd string; safe bool }{
		{"rm -rf "+filepath.Join(scratch,"one"), true},
		{"rm -r -f -- "+filepath.Join(scratch,"one"), true},
		{"rm -rf "+filepath.Join(scratch,"escape"), false},
		{"rm -rf "+filepath.Join(scratch,"dangling"), false},
		{"rm -rf "+filepath.Join(scratch,"escape","tmp"), false},
		{"rm -rf "+scratch+"/../other", false},
		{"rm -rf "+scratch+"/*", false},
		{"rm -rf /tmp/{,foo}", false},
		{"rm -rf /tmp/{a,..}/etc", false},
		{"rm -rf "+scratch+"/$(echo x)", false},
		{"rm -rf "+scratch+"/`echo x`", false},
		{"rm -rf "+scratch+"/[ab]", false},
		{"rm -rf "+scratch+"/x?", false},
		{"rm -rf "+scratch+"; rm -rf ./repo", false},
		{"rm -rf "+scratch+" /", false},
		{"rm -r "+scratch, false},
		{"rm -rf "+os.TempDir(), false},
	} { t.Run(tc.cmd,func(t *testing.T) { if got:=IsSafeTempCleanup(tc.cmd); got!=tc.safe { t.Errorf("got %v want %v",got,tc.safe) } }) }
	for _, tc := range []struct{cmd, role, cwd, root string; blocked bool}{
		{"node auth.js --print --user x", "gentle-ai-verify", scratch, "/regular-project", false},
		{"node {-e,auth.js}", "gentle-ai-verify", scratch, "/regular-project", true},
		{"node {auth.js,../evil.js}", "gentle-ai-verify", scratch, "/regular-project", true},
		{"node '{-e,auth.js}'", "gentle-ai-verify", scratch, "/regular-project", true},
		{"node --no-warnings ./bin/cli.mjs --help", "gentle-ai-verify", scratch, "/regular-project", false},
		{"node escape/etc/x.js", "gentle-ai-verify", scratch, "/regular-project", true},
		{"node dangling/x.js", "gentle-ai-verify", scratch, "/regular-project", true},
		{"node auth.js", "gentle-ai-verify", scratch, scratch, true},
		{"node auth.js", "gentle-ai-worker", scratch, "/regular-project", true},
		{"node auth.js", "gentle-ai-verify", os.TempDir(), "/regular-project", true},
		{"node --test a.js", "gentle-ai-worker", scratch, "/regular-project", false},
	} { t.Run(tc.cmd+tc.role+tc.root,func(t *testing.T) { _, got:=CheckChildShellMutationForRole(tc.cmd,tc.root,true,nil,tc.role,tc.cwd); if got!=tc.blocked { t.Errorf("blocked %v want %v",got,tc.blocked) } }) }
	// The configured project root is excluded even when it is under OS temp.
	project := filepath.Join(scratch, "project")
	projectChild := filepath.Join(project, "subdir")
	if err := os.MkdirAll(projectChild, 0o755); err != nil { t.Fatal(err) }
	for _, cwd := range []string{project, projectChild} {
		if _, blocked := CheckChildShellMutationForRole("node auth.js", project, true, nil, "gentle-ai-verify", cwd); !blocked { t.Errorf("project cwd %q accepted", cwd) }
	}
	// A separate scratch copy is eligible regardless of whether it retains Git metadata.
	for _, gitMetadata := range []bool{false, true} {
		copyDir := filepath.Join(scratch, "copy-plain")
		if gitMetadata { copyDir = filepath.Join(scratch, "copy-git") }
		if err := os.MkdirAll(copyDir, 0o755); err != nil { t.Fatal(err) }
		if err := os.WriteFile(filepath.Join(copyDir, "auth.js"), []byte("console.log(1)"), 0o644); err != nil { t.Fatal(err) }
		if gitMetadata { if err := os.WriteFile(filepath.Join(copyDir, ".git"), []byte("gitdir: /not-read\n"), 0o600); err != nil { t.Fatal(err) } }
		for _, role := range []string{"gentle-ai-verify", "gentle-ai-worker", "other", ""} {
			_, blocked := CheckChildShellMutationForRole("node auth.js --user alice", project, true, nil, role, copyDir)
			if blocked != (role != "gentle-ai-verify") { t.Errorf("git=%v role=%q blocked=%v", gitMetadata, role, blocked) }
		}
	}
	if _, blocked := CheckChildShellMutation("node auth.js", scratch, true, nil); !blocked { t.Error("legacy child policy changed") }
	if _, blocked := CheckChildShellMutation("node --test a.js", scratch, true, nil); blocked { t.Error("legacy node --test blocked") }
}

func TestVerifierNodeScratchHardening(t *testing.T) {
	scratch := t.TempDir()
	if err := os.MkdirAll(filepath.Join(scratch, "somedir"), 0o755); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(scratch, "auth.js"), []byte("x"), 0o644); err != nil { t.Fatal(err) }
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "evil.js"), []byte("x"), 0o644); err != nil { t.Fatal(err) }
	if err := os.Symlink(filepath.Join(outside, "evil.js"), filepath.Join(scratch, "evil-link.js")); err != nil { t.Fatal(err) }
	if err := os.Symlink(filepath.Join(outside, "evil.js"), filepath.Join(scratch, "script")); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(outside, "script.js"), []byte("x"), 0o644); err != nil { t.Fatal(err) }
	if err := os.Symlink(filepath.Join(outside, "script.js"), filepath.Join(scratch, "extless")); err != nil { t.Fatal(err) }
	cases := []struct{ name, cmd, cwd, root string; blocked bool }{
		{"directory rejected", "node somedir", scratch, "/project", true},
		{"regular file allowed", "node auth.js", scratch, "/project", false},
		{"symlink to outside rejected", "node evil-link.js", scratch, "/project", true},
		{"extless symlink escape rejected", "node extless", scratch, "/project", true},
		{"extless with .js sibling outside rejected", "node script", scratch, "/project", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, blocked := CheckChildShellMutationForRole(tc.cmd, tc.root, true, nil, "gentle-ai-verify", tc.cwd)
			if blocked != tc.blocked { t.Errorf("blocked=%v want %v cmd=%q", blocked, tc.blocked, tc.cmd) }
		})
	}
	// Script path inside a nested temp repoRoot is rejected even if cwd is deeper.
	repoRoot := filepath.Join(scratch, "repo")
	if err := os.MkdirAll(repoRoot, 0o755); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(repoRoot, "inside.js"), []byte("x"), 0o644); err != nil { t.Fatal(err) }
	if _, blocked := CheckChildShellMutationForRole("node inside.js", repoRoot, true, nil, "gentle-ai-verify", repoRoot); blocked != true {
		t.Errorf("script inside repoRoot should be blocked")
	}
	if _, blocked := CheckChildShellMutationForRole("node ../auth.js", repoRoot, true, nil, "gentle-ai-verify", repoRoot); blocked != true {
		t.Errorf("dotdot script should be blocked")
	}
	// cwd deeper but script resolves inside repoRoot: cwd is subdir of repoRoot under temp
	sub := filepath.Join(repoRoot, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil { t.Fatal(err) }
	if err := os.WriteFile(filepath.Join(sub, "deep.js"), []byte("x"), 0o644); err != nil { t.Fatal(err) }
	if _, blocked := CheckChildShellMutationForRole("node deep.js", repoRoot, true, nil, "gentle-ai-verify", sub); blocked != true {
		t.Errorf("script inside nested repoRoot (via subdir cwd) should be blocked, got allowed")
	}
	// IsSafeTempCleanupForRepo checks (before TMPDIR manipulation below)
	if IsSafeTempCleanupForRepo("rm -rf "+scratch, scratch, "/tmp") { t.Errorf("repoRoot itself must not be exempt") }
	if IsSafeTempCleanupForRepo("rm -rf "+scratch+"/repo", scratch, "/tmp") { t.Errorf("descendant of repoRoot must not be exempt") }
	if !IsSafeTempCleanupForRepo("rm -rf "+filepath.Join(scratch, "one"), "/project", "") { t.Errorf("unrelated temp subdir should remain exempt") }
	if IsSafeTempCleanupForRepo("rm -rf "+filepath.Join(scratch, "one"), "", scratch) { t.Errorf("cwd-hosted temp subdir must not be exempt via ForRepo cwd arg") }
	// TMPDIR=/ must never make arbitrary paths temp descendants: a non-temp path must not be exempt.
	t.Setenv("TMPDIR", "/")
	if IsSafeTempCleanup("rm -rf /etc/foo") {
		t.Errorf("TMPDIR=/ must not exempt /etc/foo (root guard)")
	}
	if IsSafeTempCleanup("rm -rf "+filepath.Join(scratch, "one")) {
		// scratch is under real temp; with TMPDIR=/ the /tmp roots still exempt it legitimately.
		// Only assert the root-guard property above (non-temp paths stay blocked).
	}
	if _, blocked := CheckChildShellMutationForRole("node auth.js", "/project", true, nil, "gentle-ai-verify", "/tmp"); !blocked {
		t.Errorf("node in /tmp itself should be blocked (root)")
	}
}

func TestVerifierGoRunScratch(t *testing.T) {
	scratch := t.TempDir()
	repoRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(scratch, "cmd", "gentle-odd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "helper.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, "cmd", "gentle-odd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoRoot, filepath.Join(scratch, "repo-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repoRoot, "main.go"), filepath.Join(scratch, "escape-main.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-temp", filepath.Join(scratch, "dangling-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-temp/evil.go", filepath.Join(scratch, "dangling.go")); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "evil.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "evil.go"), filepath.Join(scratch, "outside-escape.go")); err != nil {
		t.Fatal(err)
	}
	scratchAlias := filepath.Join(t.TempDir(), "link-to-repo")
	if err := os.Symlink(repoRoot, scratchAlias); err != nil {
		t.Fatal(err)
	}
	nestedRepo := filepath.Join(scratch, "nested-repo")
	nestedRepoSub := filepath.Join(nestedRepo, "sub")
	if err := os.MkdirAll(nestedRepoSub, 0o755); err != nil {
		t.Fatal(err)
	}

	allowed := []struct {
		name string
		cmd  string
	}{
		{"package help", "go run ./cmd/gentle-odd --help"},
		{"package subcommand and passthrough dash-dash", "go run ./cmd/gentle-odd start --print-only --no-color -- --resume sess1"},
		{"race flag", "go run -race ./cmd/gentle-odd --version"},
		{"mod readonly", "go run -mod=readonly ./main.go"},
		{"mod vendor space", "go run -mod vendor ./main.go"},
		{"v and trimpath and tags", "go run -v -trimpath -tags foo,bar ./cmd/gentle-odd --help"},
		{"dot target", "go run . --help"},
		{"bare local go file", "go run main.go --help"},
		{"multiple local go files", "go run ./main.go helper.go"},
		{"go file with post-target dash-dash", "go run ./main.go -- ../outside.go"},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if reason, blocked := CheckChildShellMutationForRole(tc.cmd, repoRoot, true, nil, "gentle-ai-verify", scratch); blocked {
				t.Errorf("expected allowed for gentle-ai-verify in scratch, got blocked (%s): %s", reason, tc.cmd)
			}
		})
	}

	blocked := []struct {
		name string
		cmd  string
		cwd  string
		root string
	}{
		{"exec flag", "go run -exec /bin/sh ./main.go", scratch, repoRoot},
		{"toolexec flag", "go run -toolexec evil ./main.go", scratch, repoRoot},
		{"modfile flag", "go run -modfile evil.mod ./main.go", scratch, repoRoot},
		{"overlay flag", "go run -overlay evil.json ./main.go", scratch, repoRoot},
		{"output flag", "go run -o /tmp/out ./main.go", scratch, repoRoot},
		{"pre-target -C flag", "go run -C /tmp ./main.go", scratch, repoRoot},
		{"pre-subcommand -C flag", "go -C /tmp run ./main.go", scratch, repoRoot},
		{"-a flag", "go run -a ./main.go", scratch, repoRoot},
		{"pre-target dash-dash", "go run -- ./main.go", scratch, repoRoot},
		{"mod=mod disallowed", "go run -mod=mod ./main.go", scratch, repoRoot},
		{"missing target", "go run -race", scratch, repoRoot},
		{"parent traversal", "go run ../escape/main.go", scratch, repoRoot},
		{"nested parent traversal", "go run ./cmd/../../escape/main.go", scratch, repoRoot},
		{"absolute path", "go run /tmp/abs.go", scratch, repoRoot},
		{"remote module with version", "go run example.com/pkg@latest", scratch, repoRoot},
		{"remote module without version", "go run example.com/pkg", scratch, repoRoot},
		{"dynamic target", "go run ./cmd/$X", scratch, repoRoot},
		{"dynamic post-target arg", "go run ./cmd/gentle-odd --flag=$X", scratch, repoRoot},
		{"dollar quote post-target arg", "go run ./cmd/gentle-odd $'a\\nb'", scratch, repoRoot},
		{"glob target", "go run ./cmd/*", scratch, repoRoot},
		{"secondary go file traversal", "go run ./main.go ../escape.go", scratch, repoRoot},
		{"go build disallowed", "go build ./cmd/gentle-odd", scratch, repoRoot},
		{"go install disallowed", "go install ./cmd/gentle-odd", scratch, repoRoot},
		{"symlink dir escaping to repoRoot", "go run ./repo-link/cmd/gentle-odd", scratch, repoRoot},
		{"symlink file escaping to repoRoot", "go run ./escape-main.go", scratch, repoRoot},
		{"dangling symlink", "go run ./dangling-link/main.go", scratch, repoRoot},
		{"cwd is repoRoot", "go run ./cmd/gentle-odd --help", repoRoot, repoRoot},
		{"cwd is symlink to repoRoot", "go run ./cmd/gentle-odd --help", scratchAlias, repoRoot},
		{"cwd is nested repoRoot", "go run ./cmd/gentle-odd --help", nestedRepo, nestedRepo},
		{"cwd is subdir of nested repoRoot", "go run ./cmd/gentle-odd --help", nestedRepoSub, nestedRepo},
		{"cwd overlaps parent of repoRoot", "go run ./cmd/gentle-odd --help", scratch, nestedRepo},
		{"cwd is os.TempDir", "go run ./main.go", os.TempDir(), repoRoot},
		{"cwd is /tmp", "go run ./main.go", "/tmp", repoRoot},
		{"empty repoRoot", "go run ./cmd/gentle-odd --help", scratch, ""},
		{"empty cwd", "go run ./cmd/gentle-odd --help", "", repoRoot},
		{"relative repoRoot fail closed", "go run ./main.go", scratch, "relative/repo"},
		{"post-target glob bracket", "go run ./main.go ../escape.g[o]", scratch, repoRoot},
		{"post-target glob question", "go run ./main.go /tmp/evil.g?", scratch, repoRoot},
		{"post-target tilde glob", "go run ./main.go ~/evil.g[o]", scratch, repoRoot},
		{"post-target tilde go file", "go run ./main.go ~/evil.go", scratch, repoRoot},
		{"post-target glob followed by external go", "go run ./main.go ../escape.g? ../outside.go", scratch, repoRoot},
		{"post-target brace expansion", "go run ./main.go {foo,../outside.go}", scratch, repoRoot},
		{"embedded package wildcard suffix", "go run ./cmd...", scratch, repoRoot},
		{"embedded package wildcard prefix", "go run ./...a", scratch, repoRoot},
		{"nonexistent go target", "go run ./nonexistent.go", scratch, repoRoot},
		{"nonexistent package target", "go run ./nonexistent-pkg", scratch, repoRoot},
		{"dangling go symlink", "go run ./dangling.go", scratch, repoRoot},
		{"symlink escaping outside scratch", "go run ./outside-escape.go", scratch, repoRoot},
	}
	for _, tc := range blocked {
		t.Run("blocked/"+tc.name, func(t *testing.T) {
			if _, isBlocked := CheckChildShellMutationForRole(tc.cmd, tc.root, true, nil, "gentle-ai-verify", tc.cwd); !isBlocked {
				t.Errorf("expected blocked for gentle-ai-verify: cmd=%q cwd=%q root=%q", tc.cmd, tc.cwd, tc.root)
			}
		})
	}
	if _, _, ok := resolveVerifierScratch(scratch, "relative/repo", false); ok {
		t.Errorf("expected resolveVerifierScratch with relative repoRoot and requireRepoRoot=false to fail closed")
	}

	otherRoles := []string{"gentle-ai-worker", "gentle-ai-explore", "review-risk", ""}
	for _, role := range otherRoles {
		t.Run("role/"+role, func(t *testing.T) {
			if _, isBlocked := CheckChildShellMutationForRole("go run ./cmd/gentle-odd --help", repoRoot, true, nil, role, scratch); !isBlocked {
				t.Errorf("expected go run blocked for role %q even in scratch", role)
			}
		})
	}
	if _, isBlocked := CheckChildShellMutation("go run ./cmd/gentle-odd --help", repoRoot, true, nil); !isBlocked {
		t.Error("expected CheckChildShellMutation to block go run")
	}
}

func TestRecognizeDestructiveCommands(t *testing.T) {
	destructive := []struct {
		cmd  string
		kind DestructionKind
	}{
		{"rm -rf /tmp/foo", KindFilesystem},
		{"sudo env FOO=1 rm -r ./build", KindFilesystem},
		{"timeout 10 find . -name '*.tmp' -delete", KindFilesystem},
		{"git push --force origin main", KindGit},
		{"git -C /repo push -f", KindGit},
		{"git reset --hard HEAD~1", KindGit},
		{"git clean -fd", KindGit},
		{"git checkout -- .", KindGit},
		{"git branch -D feat/old", KindGit},
		{`psql -c "DROP TABLE users;"`, KindDatabase},
		{`sqlite3 app.db "DELETE FROM sessions;"`, KindDatabase},
		{`sh -c "git reset --hard"`, KindGit},
	}

	for _, tc := range destructive {
		matches := RecognizeDestructiveCommands(tc.cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", tc.cmd)
			continue
		}
		if matches[0].Kind != tc.kind {
			t.Errorf("for %q expected kind %q, got %q", tc.cmd, tc.kind, matches[0].Kind)
		}
	}

	safe := []string{
		"git status",
		"git diff --stat",
		"echo {alpha,beta}",
		`echo "rm -rf / && git push --force && DROP TABLE users"`,
		`grep -rn "DROP TABLE" ./src`,
		"cat <<'EOF'\nrm -rf /\ngit reset --hard\nEOF",
		`sqlite3 app.db "DELETE FROM sessions WHERE expired = 1;"`,
		"npm test && go test ./...",
		"gh pr view 123",
	}

	for _, cmd := range safe {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for safe command %q, got %+v", cmd, matches)
		}
	}
}

func TestSensitivePaths(t *testing.T) {
	sensitive := []string{
		"/Users/alice/.ssh/id_rsa",
		".env",
		"config/.env.local",
		"/Users/alice/.aws/credentials",
		"/Users/alice/.config/gh/hosts.yml",
		"deploy/secrets/api.txt",
		"certs/server.pem",
		"keys/private.key",
		"app/auth.json",
		".envrc",
		"/Users/alice/.netrc",
		"/Users/alice/Library/Keychains/login.keychain-db",
	}
	for _, p := range sensitive {
		if !IsSensitivePath(p) {
			t.Errorf("expected %q to be sensitive", p)
		}
	}

	safe := []string{
		"src/auth.ts",
		"internal/guard/sensitive.go",
		"docs/environment.md",
		"package.json",
	}
	for _, p := range safe {
		if IsSensitivePath(p) {
			t.Errorf("expected %q NOT to be sensitive", p)
		}
	}

	if got, ok := FindSensitivePathInCommand("cat ~/.ssh/id_rsa"); !ok || got == "" {
		t.Errorf("expected FindSensitivePathInCommand to detect ~/.ssh/id_rsa")
	}
	if _, ok := FindSensitivePathInCommand("cat src/main.go"); ok {
		t.Errorf("expected src/main.go not to trigger sensitive path")
	}
}

func TestSurfacesValidationAndOverlap(t *testing.T) {
	if _, err := ValidateSurfaces(nil); err == nil {
		t.Error("expected error on empty surfaces")
	}
	for _, bad := range []string{".", "./", "/", "*", "**", "**/*", "../outside", "/etc/passwd"} {
		if _, err := ValidateSurfaces([]string{bad}); err == nil {
			t.Errorf("expected error for invalid surface %q", bad)
		}
	}

	valid, err := ValidateSurfaces([]string{"- `src/auth/**`", "tests/auth_test.go"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	repo := t.TempDir()
	_ = os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755)
	allowed, _, err := IsPathAllowed(repo, filepath.Join(repo, "src", "auth", "login.go"), valid)
	if err != nil || !allowed {
		t.Errorf("expected src/auth/login.go to be allowed, got allowed=%v err=%v", allowed, err)
	}
	allowed, _, err = IsPathAllowed(repo, filepath.Join(repo, "src", "billing", "pay.go"), valid)
	if err != nil || allowed {
		t.Errorf("expected src/billing/pay.go to be denied, got allowed=%v err=%v", allowed, err)
	}

	if overlap, _ := SurfacesOverlap([]string{"src/auth/**"}, []string{"src/billing/**"}); overlap {
		t.Error("expected disjoint surfaces not to overlap")
	}
	if overlap, _ := SurfacesOverlap([]string{"src/auth/**"}, []string{"src/auth/login.go"}); !overlap {
		t.Error("expected overlapping surfaces to be detected")
	}
}

func TestHeredocAndCommandSubstitutionBypass_JDA002(t *testing.T) {
	destructive := []struct {
		cmd  string
		kind DestructionKind
	}{
		{"# <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"echo \"<<EOF\"\nrm -rf /\nEOF", KindFilesystem},
		{"cat <<<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"sh <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"cat <<EOF | bash\ngit reset --hard\nEOF", KindGit},
		{"psql <<EOF\nDROP TABLE users;\nEOF", KindDatabase},
		{"sqlite3 app.db <<'SQL'\nDELETE FROM sessions;\nSQL", KindDatabase},
		{`echo "$(rm -rf /)"`, KindFilesystem},
		{"echo \"`git reset --hard`\"", KindGit},
		{`FOO="$(rm -rf /)"`, KindFilesystem},
		// Round 1 Judge A & B bypasses:
		// 1. Leading redirections & transparent wrappers before interpreters
		{"<<EOF sh\nrm -rf /\nEOF", KindFilesystem},
		{"<<EOF psql\nDROP TABLE users;\nEOF", KindDatabase},
		{"</dev/null /bin/sh <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"nice -n 5 /usr/bin/bash <<EOF\ngit reset --hard\nEOF", KindGit},
		{"stdbuf -o0 env FOO=1 sh <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"time -p zsh <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"unbuffer dash <<EOF\nrm -rf /\nEOF", KindFilesystem},
		// 2. Unquoted heredoc bodies executing $(...) and backticks
		{"cat <<EOF\n$(rm -rf /)\nEOF", KindFilesystem},
		{"cat <<-EOF\n\t$(git reset --hard)\nEOF", KindGit},
		{"cat <<EOF\n'$(rm -rf /)'\nEOF", KindFilesystem},
		{"cat <<EOF\n`rm -rf /`\nEOF", KindFilesystem},
		// 3. Pipelines and backslash continuations across heredocs
		{"cat <<EOF |\nrm -rf /\nEOF\nsh", KindFilesystem},
		{"cat <<EOF |&\nrm -rf /\nEOF\nbash", KindFilesystem},
		{"cat <<EOF |\nrm -rf /\nEOF\n# comment\ngrep foo |\nsh", KindFilesystem},
		{"cat <<EOF \\\n| sh\nrm -rf /\nEOF", KindFilesystem},
		{"cat <<EOF |\nDROP TABLE users;\nEOF\npsql", KindDatabase},
		{"psql <<EOF \\\n-d mydb\nDROP TABLE users;\nEOF", KindDatabase},
	}
	for _, tc := range destructive {
		matches := RecognizeDestructiveCommands(tc.cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", tc.cmd)
			continue
		}
		if matches[0].Kind != tc.kind {
			t.Errorf("for %q expected kind %q, got %q", tc.cmd, tc.kind, matches[0].Kind)
		}
	}

	safe := []string{
		`echo "rm -rf /"`,
		`echo '$(rm -rf /)'`,
		"cat <<'EOF'\nrm -rf /\n.env\nEOF",
		"cat <<'EOF'\n$(rm -rf /)\n`git reset --hard`\nEOF",
		"cat <<\"EOF\"\n$(rm -rf /)\nEOF",
		"cat <<\\EOF\n$(rm -rf /)\nEOF",
		"cat <<EOF\nrm -rf /\nEOF",
		"cat <<EOF |\nrm -rf /\nEOF\ngrep foo",
		"cat <<EOF \\\n| cat\nrm -rf /\nEOF",
		"sqlite3 app.db <<'SQL'\nDELETE FROM sessions WHERE id = 1;\nSQL",
	}
	for _, cmd := range safe {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	for _, cmd := range []string{
		"sh <<EOF\ncat .env\nEOF",
		"</dev/null sh <<EOF\ncat .env\nEOF",
		"<<EOF /bin/sh\ncat .env\nEOF",
		"cat <<EOF\n$(cat .env)\nEOF",
		"cat <<EOF\n`cat .env`\nEOF",
		"cat <<EOF |\ncat .env\nEOF\nsh",
		"cat <<EOF \\\n| sh\ncat .env\nEOF",
		`echo "$(cat .env)"`,
		"echo \"`cat auth.json`\"",
	} {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}
	for _, cmd := range []string{
		"cat <<'EOF'\n.env\nEOF",
		"cat <<'EOF'\n$(cat .env)\nEOF",
		"cat <<\"EOF\"\n$(cat .env)\nEOF",
		"cat <<\\EOF\n$(cat .env)\nEOF",
		"cat <<EOF\n.env\nEOF",
	} {
		if _, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected literal data heredoc %q not to trigger sensitive path", cmd)
		}
	}
}

func TestSensitiveRedirectionSplitting_JDA003(t *testing.T) {
	sensitiveCmds := []string{
		"cat <.env",
		"echo x >.env",
		"cat <auth.json",
		"cat <secrets/api.txt",
		"cat .env>/tmp/out",
		"echo x 2>>.env",
		"echo x &>.env",
		`echo "$(<.env)"`,
		"cat <~/.ssh/id_rsa",
	}
	for _, cmd := range sensitiveCmds {
		if got, ok := FindSensitivePathInCommand(cmd); !ok || got == "" {
			t.Errorf("expected FindSensitivePathInCommand to detect %q", cmd)
		}
	}

	safeCmds := []string{
		"cat <src/main.go",
		"go test ./... >/tmp/out.txt 2>&1",
	}
	for _, cmd := range safeCmds {
		if got, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected %q NOT to trigger sensitive path, got %q", cmd, got)
		}
	}
}

func TestDanglingSymlinkSurfaceEscape_JDA006(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	authDir := filepath.Join(repo, "src", "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	surfaces := []string{"src/auth/**"}

	// Dangling symlink pointing outside repo
	danglingFile := filepath.Join(authDir, "pwn.go")
	if err := os.Symlink(filepath.Join(outside, "pwn.go"), danglingFile); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := IsPathAllowed(repo, danglingFile, surfaces); err == nil || allowed {
		t.Errorf("expected dangling external symlink to be denied, got allowed=%v err=%v", allowed, err)
	}

	// Dangling directory symlink pointing outside repo
	danglingDir := filepath.Join(authDir, "escape_dir")
	if err := os.Symlink(filepath.Join(outside, "dir"), danglingDir); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := IsPathAllowed(repo, filepath.Join(danglingDir, "sub", "new.go"), surfaces); err == nil || allowed {
		t.Errorf("expected path under dangling external dir symlink to be denied, got allowed=%v err=%v", allowed, err)
	}

	// Relative dangling symlink escaping repo
	relEscape := filepath.Join(authDir, "rel_escape.go")
	if err := os.Symlink("../../../outside_rel.go", relEscape); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := IsPathAllowed(repo, relEscape, surfaces); err == nil || allowed {
		t.Errorf("expected relative escaping dangling symlink to be denied, got allowed=%v err=%v", allowed, err)
	}

	// Valid internal dangling symlink staying inside allowed surface
	goodLink := filepath.Join(authDir, "good_link.go")
	if err := os.Symlink("sub/new.go", goodLink); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := IsPathAllowed(repo, goodLink, surfaces); err != nil || !allowed {
		t.Errorf("expected internal dangling symlink within surface to be allowed, got allowed=%v err=%v", allowed, err)
	}

	// Symlink loop must fail closed instead of hanging
	loopA := filepath.Join(authDir, "loop_a")
	loopB := filepath.Join(authDir, "loop_b")
	if err := os.Symlink("loop_b", loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop_a", loopB); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := IsPathAllowed(repo, loopA, surfaces); err == nil || allowed {
		t.Errorf("expected symlink loop to fail closed, got allowed=%v err=%v", allowed, err)
	}
}

func TestCheckChildShellMutation_JDB001(t *testing.T) {
	repo := t.TempDir()
	_ = os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755)
	_ = os.MkdirAll(filepath.Join(repo, "src", "billing"), 0o755)

	blocked := []string{
		// File writes, redirections, mutating utilities
		"sed -i 's/a/b/' src/auth/a.go",
		"sed -i '' 's/a/b/' src/auth/a.go",
		"sed --in-place=.bak 's/a/b/' src/auth/a.go",
		"sed 'w src/auth/a.go' src/auth/b.go",
		"sed -n '1p; W src/auth/a.go' src/auth/b.go",
		"sed 's/a/b/w src/auth/a.go' src/auth/b.go",
		"sed -f evil.sed src/auth/a.go",
		`sed -n "$EXPR" src/auth/a.go`,
		"perl -pi -e 's/a/b/' src/auth/a.go",
		"perl -e 'print 1'",
		`python3 -c 'open("x","w").write("y")'`,
		`python -c 'print(1)'`,
		`node -e 'require("fs").writeFileSync("x","y")'`,
		"node script.js",
		"node --test -r ./evil.js foo.test.js",
		`ruby -e 'File.write("x","y")'`,
		`awk '{print > "x"}' src/auth/a.go`,
		"gofmt -w .",
		"go fmt ./...",
		"go fix ./...",
		"go generate ./...",
		"go run main.go",
		"go build ./...",
		"go install ./...",
		"go test -o evil.bin ./...",
		"go test -exec=sh ./...",
		"go test -toolexec sh ./...",
		"go env -w GOPATH=/tmp",
		"tar -xf archive.tar",
		"unzip archive.zip",
		"curl -o out.txt https://example.com",
		"wget https://example.com",
		"rsync -a a b",
		"tee src/auth/a.go",
		"echo x > src/auth/a.go",
		"echo x >> src/auth/a.go",
		"echo x >| src/auth/a.go",
		"echo x &> src/auth/a.go",
		"cp -t src/auth a.go",
		"mv src/auth/a.go src/auth/b.go",
		"rm src/auth/a.go",
		"rmdir src/auth/sub",
		"touch src/auth/a.go",
		"chmod 644 src/auth/a.go",
		"chown user src/auth/a.go",
		"ln -s a b",
		"dd if=/dev/zero of=src/auth/a.go",
		"truncate -s 0 src/auth/a.go",
		"install src/auth/a.go src/auth/b.go",
		"patch < p.diff",
		"mktemp -d",
		"sort -o src/auth/a.go in.txt",
		"sort --output=src/auth/a.go in.txt",
		"find . -delete",
		"find . -exec rm {} ;",
		"find . -execdir cat {} ;",
		"find . -fprint out.txt",
		"find . -fls out.txt",
		"rg --pre sh foo src/",
		"fd -x rm .",
		"tree -o out.txt",
		"codesign -s - bin",
		"codesign --remove-signature bin",
		"tsc",
		`agy -p "hello"`,
		"npm install",
		"cargo build",
		"cargo run",
		// Mutating or unsafe git commands
		"git add .",
		`git commit -m "sneaky"`,
		"git apply p.diff",
		"git checkout -- src/auth/a.go",
		"git switch -c newbranch",
		"git restore src/auth/a.go",
		"git reset HEAD",
		"git revert HEAD",
		"git merge feat",
		"git rebase main",
		"git cherry-pick abc123",
		"git stash",
		"git stash pop",
		"git clean -fd",
		"git rm src/auth/a.go",
		"git mv src/auth/a.go src/auth/b.go",
		"git tag v1.0.0",
		"git push origin main",
		"git pull origin main",
		"git fetch origin",
		"git am patch.mbox",
		"git worktree add ../wt",
		"git update-ref HEAD abc",
		"git update-index --add a.go",
		"git notes add -m x",
		"git submodule update",
		"git gc",
		"git config user.name test",
		"git branch evil-new",
		"git branch -D feat",
		"git symbolic-ref HEAD refs/heads/evil",
		"git -c core.fsmonitor=evil status",
		"git --git-dir=/tmp/.git status",
		"git --work-tree=/tmp status",
		"git --exec-path=/tmp status",
		"git diff --ext-diff",
		"git show --textconv HEAD",
		"git diff --output=out.diff",
		// Shell syntax, wrappers, and dynamic heads
		`sh -c "echo x > src/auth/a.go"`,
		`sh -c "$CMD"`,
		"sh script.sh",
		`bash -c "git commit -m x"`,
		`bash <<< "rm -rf /"`,
		"cat <<< 'hello'",
		"cat <<EOF\nhello\nEOF",
		"cat <(ls)",
		"cat >(cat)",
		"source script.sh",
		". script.sh",
		"cd /tmp && ls",
		"pushd /tmp",
		"popd",
		"env -C /tmp ls",
		"sudo ls",
		"exec ls",
		"echo x | xargs tee src/auth/a.go",
		`eval "tee src/auth/a.go"`,
		`echo "$(touch src/auth/a.go)"`,
		"echo \"`python3 -c 'print(1)'`\"",
		"$CMD arg",
		"${CMD} arg",
		"/bin/*sh",
		"PATH=/tmp ls",
		"gentle-odd status",
	}

	surfaces := []string{"src/auth/**"}
	for _, cmd := range blocked {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should also block %q via strict allowlist", cmd)
		}
	}
	if _, isBlocked := CheckChildShellMutation("npm run build", repo, true, nil); !isBlocked {
		t.Errorf("read-only child should block %q", "npm run build")
	}
	if reason, isBlocked := CheckChildShellMutation("npm run build", repo, false, surfaces); isBlocked {
		t.Errorf("writer child should allow %q, blocked: %s", "npm run build", reason)
	}
	for _, cmd := range []string{"cp src/auth/a.go src/auth/b.go", "mkdir -p src/auth/sub"} {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow surface-bounded %q, blocked: %s", cmd, reason)
		}
	}

	allowed := []string{
		"go test -v -count=1 ./...",
		"go -C scripts/src test ./...",
		"go vet ./...",
		"go list ./...",
		"go version",
		"go test ./... 2>/dev/null",
		"go test ./... 2>&1",
		"echo ok >/dev/null",
		"ls -la",
		"ls 2>/dev/null",
		"node --test src/auth/a.test.js",
		"node --check src/auth/a.js",
		"npm test",
		"npm run lint",
		"npm run typecheck",
		"npm run check",
		"cargo test",
		"cargo check",
		"cargo clippy",
		"pytest -q",
		"tsc --noEmit",
		"agy plugin validate",
		"agy models",
		"git status",
		"git -C scripts/src status",
		"git --no-pager diff --stat",
		"git log -n 5",
		"git branch --show-current",
		"git branch --list",
		"git tag -l",
		"git remote -v",
		"git stash list",
		"git config --get user.name",
		"git symbolic-ref HEAD",
		"rg Check src/",
		"cat src/auth/a.go",
		"sed -n '1,10p' src/auth/a.go",
		"sed 's/window/wall/g' src/auth/a.go",
		"find . -name '*.go' -type f",
		"sort -u src/auth/a.go",
		"codesign --verify -v bin",
		"echo '$(tee src/auth/a.go)'",
	}
	for _, cmd := range allowed {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestASTGuardRound2Regressions_JDA002_JDB001(t *testing.T) {
	// 1. Destructive AST parsing edge cases (JD-A-002)
	destructive := []struct {
		cmd  string
		kind DestructionKind
	}{
		{"echo $((1<<true))\nrm -rf /\ntrue", KindFilesystem},
		{"echo $'it\\'s <<EOF '\nrm -rf /\nEOF", KindFilesystem},
		{`echo $'\'' "$(rm -rf /)"`, KindFilesystem},
		{"echo \"$(# )\nrm -rf /)\"", KindFilesystem},
		{`echo "$(case x in x) rm -rf /;; esac)"`, KindFilesystem},
	}
	for _, tc := range destructive {
		matches := RecognizeDestructiveCommands(tc.cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", tc.cmd)
			continue
		}
		if matches[0].Kind != tc.kind {
			t.Errorf("for %q expected kind %q, got %q", tc.cmd, tc.kind, matches[0].Kind)
		}
	}

	// Safe heredoc & data commands must remain safe
	for _, cmd := range []string{
		"cat <<'EOF'\nrm -rf /\nEOF",
		`echo "rm -rf /"`,
	} {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	// 2. Sensitive path AST parsing edge cases (JD-A-002 / JD-A-003)
	for _, cmd := range []string{
		"echo $((1<<true))\ncat .env\ntrue",
		`echo $'\'' "$(cat .env)"`,
		"echo \"$(# )\ncat .env)\"",
		`F=.env; cat "$F"`,
	} {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	// 3. Child shell mutation strict allowlist & AST gates (JD-B-001)
	repo := t.TempDir()
	surfaces := []string{"src/auth/**"}
	blockedChild := []string{
		"echo pwn | uniq - src/outside.go",
		"echo 70776e0a | xxd -r -p - src/outside.go",
		"fd -Hx tee src/outside.go .",
		"echo \"$(echo ok # )\necho pwn > src/outside.go)\"",
		"echo \"$(echo ok # )\ngit commit -m pwn)\"",
		`echo $'\'' "$(echo pwn > src/outside.go)"`,
		"echo pwn >&1.txt",
		"echo pwn >&-pwn.go",
		"go test --exec=sh ./...",
		"go test --toolexec=sh ./...",
		"go vet -vettool=/bin/sh ./...",
		"GOFLAGS=-exec=sh go test ./...",
		"go test -c",
		"go test -coverprofile=src/outside.go ./...",
		"go test -mod=mod ./...",
		"node --test --test-reporter-destination=src/outside.go",
		"pytest --junitxml=src/outside.go",
		"git config -- user.name --get",
		// Additional Round 2 hardening checks
		"rg --pre-glob='*' foo src/",
		"fd -HXx rm .",
		"tree -ao out.txt",
		"sort -uo src/outside.go in.txt",
		"go test -cpuprofile=cpu.out ./...",
		"go test -memprofile=mem.out ./...",
		"go test -blockprofile=blk.out ./...",
		"go test -mutexprofile=mtx.out ./...",
		"go test -trace=trace.out ./...",
		"go test -outputdir=/tmp ./...",
		"go test -overlay=evil.json ./...",
		"go test -mod vendor ./...",
		"go test -modfile=evil.mod ./...",
		"node --test --cpu-prof",
		"node --test --heap-prof",
		"node --test --diagnostic-dir=/tmp",
		"node --test --redirect-warnings=out.txt",
		"node --test --env-file=.env",
		"node -v evil.js",
		"pytest -o cache_dir=/tmp",
		"pytest --override-ini=cache_dir=/tmp",
		"pytest --basetemp=/tmp/p",
		"pytest --cov-report=html",
		"pytest --html=report.html",
		"pytest --log-file=out.log",
		"pytest -c/tmp/evil.ini",
		"pytest --confcutdir=/tmp",
		"pytest --rootdir=/tmp",
		"jest --json --outputFile=out.json",
		"vitest --updateSnapshot",
		"jest -u",
		"tsc --noEmit --declaration",
		"tsc --noEmit --emitDeclarationOnly",
		"tsc --noEmit --tsBuildInfoFile=evil.tsbuildinfo",
		"git config --global --list",
		"git config --get user.name a b",
		"git status &",
		"foo() { rm -rf /; }",
		"CMD='tee x'; $CMD",
		"unclosed 'quote",
	}
	for _, cmd := range blockedChild {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	allowedChild := []string{
		"go -C scripts/src test -v -count=1 ./...",
		"go test -race ./...",
		"go test -mod=readonly ./...",
		"node --test",
		"git status",
		"git diff",
		"git config --get user.name",
		"ls 2>/dev/null",
		"go test ./... 2>&1",
		"ls 1>&2",
		"ls >&-",
	}
	for _, cmd := range allowedChild {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestASTGuardRound3Regressions_JDA002_JDB001(t *testing.T) {
	// 1. JD-A-002 Destructive AST walker regressions
	destructive := []struct {
		cmd  string
		kind DestructionKind
	}{
		{"sh <<< 'rm -rf /'", KindFilesystem},
		{"bash <<< 'rm -rf ~'", KindFilesystem},
		{"psql <<< 'DROP TABLE users;'", KindDatabase},
		{"if true; then sh; fi <<'EOF'\nrm -rf /\nEOF", KindFilesystem},
		{"sh <<'EOF' | psql\nrm -rf /\nEOF", KindFilesystem},
		{"sh <<'EOF' | psql\nDROP TABLE users;\nEOF", KindDatabase},
		{"caffeinate -i sh <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"setsid bash <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{"busybox sh <<EOF\nrm -rf /\nEOF", KindFilesystem},
		{`r\m -rf /`, KindFilesystem},
		{"{rm,-rf} /", KindFilesystem},
		{"sh -c -- 'rm -rf /'", KindFilesystem},
	}
	for _, tc := range destructive {
		matches := RecognizeDestructiveCommands(tc.cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", tc.cmd)
			continue
		}
		if matches[0].Kind != tc.kind {
			t.Errorf("for %q expected kind %q, got %q", tc.cmd, tc.kind, matches[0].Kind)
		}
	}

	// Safe heredocs & pure-data commands remain safe
	for _, cmd := range []string{
		"cat <<'EOF'\nrm -rf /\nEOF",
		"cat <<'EOF' | grep foo\nrm -rf /\nEOF",
		"git commit -F - <<'EOF'\nrm -rf /\nEOF",
		"sqlite3 app.db <<'SQL'\nDELETE FROM sessions WHERE id = 1;\nSQL",
	} {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	// 2. JD-A-002 Sensitive path AST walker regressions
	for _, cmd := range []string{
		"sh <<< 'cat .env'",
		"if true; then sh; fi <<'EOF'\ncat .env\nEOF",
		"doas sh <<EOF\ncat ~/.ssh/id_rsa\nEOF",
		`cat .e\nv`,
		`cat $'\056env'`,
		`cat $'\x2eenv'`,
		`cat $'\u002eenv'`,
		`cat $'\U0000002eenv'`,
		"cat {.env,foo}",
		"bash -lc -- 'cat .env'",
	} {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	for _, cmd := range []string{
		"cat <<'EOF'\n.env\nEOF",
		"cat <<'EOF' | tee out.txt\n.env\nEOF",
	} {
		if _, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected pure-data heredoc %q not to trigger sensitive path", cmd)
		}
	}

	// 3. JD-B-001 Child shell allowlist regressions
	repo := t.TempDir()
	surfaces := []string{"src/auth/**"}
	blockedChild := []string{
		`find . -\exec tee src/outside.go \;`,
		"find . -{delete,print}",
		`go test -\exec=sh ./...`,
		`git diff --\output=src/outside.go`,
		`node --test -\e 'require("fs").writeFileSync("src/outside.go","x")'`,
		`rg --\pre=sh foo src/`,
		`echo 'a;#' | sed 's/[[:alpha:]//];#/pwn/w src/outside.go'`,
		"sed -I.bak 's/x/y/' scripts/src/main.go",
		"git remote -v add evil https://example.com",
		"git grep -Osh foo",
		"git grep -O'sed -i.bak s/a/b/' a",
		"git grep --open-files-in-p=sh foo",
		"git diff --outpu=src/outside.go",
		"sort --out=README.md f",
		"go test -test.cpuprofile=src/outside.go ./...",
		"go test -test.coverprofile=internal/hooks/handlers.go ./...",
		"go test -test.memprofile=X ./...",
		"go test -test.blockprofile=X ./...",
		"go test -test.mutexprofile=X ./...",
		"go test -test.trace=X ./...",
		"go test -test.outputdir=X ./...",
		"go test -args -test.cpuprofile=X ./...",
		"go test -ldflags='-s' ./...",
		"cargo clippy --fix --allow-dirty",
		"cargo check --config=/tmp/evil.toml",
		"cargo test --target-dir=/tmp/t",
		"cargo check -Zunstable-options",
		"RUSTC=/bin/sh cargo check",
		"RIPGREP_CONFIG_PATH=/tmp/x rg foo",
		"ls *(e:'touch pwned':)",
	}
	for _, cmd := range blockedChild {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	allowedChild := []string{
		"go -C scripts/src test -v -count=1 ./...",
		"CGO_ENABLED=0 go test ./...",
		"git status",
		"git diff",
		"git remote -v",
		"git remote show origin",
		"git remote get-url origin",
		"git config --get user.name",
		"ls 2>/dev/null",
		"go test ./... 2>&1",
		"sed 's/[[:alpha:]]/x/' scripts/src/main.go",
	}
	for _, cmd := range allowedChild {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestASTGuardRound4Regressions_JDA002_JDB001(t *testing.T) {
	// 1. JD-A-002 Global heredoc/here-string, CmdSubst, ProcSubst, SQL escapes, and shell -c flags
	destructive := []struct {
		cmd  string
		kind DestructionKind
	}{
		{"(cat <<'EOF')\nrm -rf /\nEOF\n", KindFilesystem},
		{"(cat <<'EOF') | sh\nrm -rf /\nEOF", KindFilesystem},
		{"{ cat <<'EOF'; } | psql\nDROP TABLE users;\nEOF", KindDatabase},
		{"sh -c \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"", KindFilesystem},
		{"eval \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"", KindFilesystem},
		{"echo \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"", KindFilesystem},
		{"cat <<'EOF' > >(sh)\nrm -rf ~/proj\nEOF", KindFilesystem},
		{"psql <<EOF\n\\! rm -rf ~/x\nEOF", KindFilesystem},
		{"sqlite3 app.db <<EOF\n.shell rm -rf ~/x\nEOF", KindFilesystem},
		{"sqlite3 app.db <<EOF\n.system rm -rf ~/x\nEOF", KindFilesystem},
		{"sh -c -e 'rm -rf /'", KindFilesystem},
		{"bash -lc -e 'rm -rf /'", KindFilesystem},
	}
	// Note: standalone "(cat <<'EOF')\nrm -rf /\nEOF\n" has only cat, so separate test below:
	destructive = destructive[1:]
	for _, tc := range destructive {
		matches := RecognizeDestructiveCommands(tc.cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", tc.cmd)
			continue
		}
		if matches[0].Kind != tc.kind {
			t.Errorf("for %q expected kind %q, got %q", tc.cmd, tc.kind, matches[0].Kind)
		}
	}

	// Safe pure-data heredocs remain safe
	for _, cmd := range []string{
		"cat <<'EOF'\nrm -rf /\nEOF",
		"(cat <<'EOF')\nrm -rf /\nEOF",
		"cat <<'EOF' | grep foo\nrm -rf /\nEOF",
		"sqlite3 app.db <<'SQL'\nDELETE FROM sessions WHERE id = 1;\nSQL",
	} {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	// Sensitive paths in global heredoc/pipeline/ProcSubst/CmdSubst/SQL escape/sh -c -x
	for _, cmd := range []string{
		"(cat <<'EOF') | sh\ncat .env\nEOF",
		"sh -c \"$(cat <<'EOF'\ncat .env\nEOF\n)\"",
		"cat <<'EOF' > >(bash)\ncat ~/.ssh/id_rsa\nEOF",
		"psql <<EOF\n\\! cat .env\nEOF",
		"sqlite3 app.db <<EOF\n.shell cat .env\nEOF",
		"bash -c -x 'cat .env'",
	} {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	for _, cmd := range []string{
		"cat <<'EOF'\n.env\nEOF",
		"cat <<'EOF' | tee out.txt\n.env\nEOF",
	} {
		if _, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected pure-data heredoc %q not to trigger sensitive path", cmd)
		}
	}

	// 2. JD-B-001 Positive Flag Allowlists & Loop/Bloat Removal
	repo := t.TempDir()
	surfaces := []string{"src/auth/**"}
	blockedChild := []string{
		`node --test --test-reporter='data:text/javascript,import fs from "node:fs";fs.writeFileSync("src/outside.go","pwn");export default async function*(){}'`,
		"node --test --experimental_loader=evil.mjs",
		"node --test --test_reporter_destination=out.txt",
		"node --test --prof --logfile=src/outside.go",
		"git branch --abbrev pwn",
		"git branch --abbrev -M --abbrev pwn",
		"git branch --abbrev -d --abbrev feat",
		"git tag --contains pwn",
		"for HOME in src/auth; do git status; done",
		"while false; do git status; done",
		"until true; do git status; done",
		"select x in a b; do git status; done",
		"printf -v HOME src/auth",
		"ag --pager=sh foo",
		"tsc --noEmit false",
		"sed --i 's/a/b/' src/x.go",
		"sed --e='w pwned' README.md",
		"file -C -m x",
		"tree -R -H . -L 2",
		"rg --hostname-bin=make --hyperlink-format=default x",
		"jq -n '1'",
		"go test -test.v ./...",
		"go test -- -test.cpuprofile=evil ./...",
		"npm test -- --outputFile=evil.json",
		"npm test --script-shell=/bin/sh",
		"agy --help",
		"agy models --extra",
		"find . -mtime 1 -okdir rm {} ;",
	}
	for _, cmd := range blockedChild {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	allowedChild := []string{
		"go test -v -count=1 ./...",
		"go -C scripts/src test ./...",
		"go test -race ./...",
		"node --test src/auth/a.test.js",
		"npm test",
		"cargo test",
		"cargo clippy",
		"pytest -q",
		"tsc --noEmit",
		"tsc -p tsconfig.json --noEmit",
		"agy plugin validate",
		"agy plugin validate scripts/ --strict --json",
		"agy models --json",
		"agy version",
		"git status",
		"git diff --stat",
		"git branch --show-current",
		"git branch --list",
		"git tag -l",
		"git remote -v",
		"git config --get user.name",
		"rg Check src/",
		"rg -ni --glob '*.go' Check src/",
		"sed -n '1,10p' src/auth/a.go",
		"find . -name '*.go' -type f",
		"sort -u src/auth/a.go",
		"codesign --verify -v bin",
	}
	for _, cmd := range allowedChild {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func makeLargeBraceList(prefix string, count int, suffix string) string {
	var b strings.Builder
	b.WriteByte('{')
	b.WriteString(prefix)
	for i := 1; i <= count; i++ {
		b.WriteString(",a")
		b.WriteString(strconv.Itoa(i))
	}
	b.WriteByte(',')
	b.WriteString(suffix)
	b.WriteByte('}')
	return b.String()
}

func TestASTGuardRound5FinalMicroGaps_JDA002_JDB001(t *testing.T) {
	largeRmBrace := "rm " + makeLargeBraceList("-f", 70, "-r") + " /"
	largeHeadBrace := makeLargeBraceList("echo", 70, "rm") + " -rf /"
	largeSensBrace := "cat " + makeLargeBraceList("/dev/null", 70, ".env")
	largeSafeRm := "rm -- " + makeLargeBraceList("-r", 70, "-f")

	// 1. JD-A-002 Destructive fixes (1-3)
	destructive := []struct {
		cmd  string
		kind DestructionKind
	}{
		{"sh <<EOF\necho \"\\$(rm -rf /)\"\nEOF", KindFilesystem},
		{"sh <<-EOF\n\techo \"\\$(rm -rf /)\"\nEOF", KindFilesystem},
		{"sh <<EOF\necho \\`rm -rf /\\`\nEOF", KindFilesystem},
		{"sh <<EOF\n$\\ \n(rm -rf /)\nEOF", KindFilesystem}, // placeholder checked below with exact \<newline>
		{"sh -c +e 'rm -rf /'", KindFilesystem},
		{"sh -c -o noglob 'rm -rf /'", KindFilesystem},
		{"sh -c +o noglob 'rm -rf /'", KindFilesystem},
		{"sh -c - 'rm -rf /'", KindFilesystem},
		{largeRmBrace, KindFilesystem},
		{largeHeadBrace, KindFilesystem},
	}
	// Replace index 3 with exact \<newline> line continuation in unquoted heredoc
	destructive[3].cmd = "sh <<EOF\n$\\\n(rm -rf /)\nEOF"
	for _, tc := range destructive {
		matches := RecognizeDestructiveCommands(tc.cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", tc.cmd)
			continue
		}
		if matches[0].Kind != tc.kind {
			t.Errorf("for %q expected kind %q, got %q", tc.cmd, tc.kind, matches[0].Kind)
		}
	}

	for _, cmd := range []string{
		"sh <<'EOF'\necho \"\\$(rm -rf /)\"\nEOF",
		"cat <<EOF\necho \"\\$(rm -rf /)\"\nEOF",
		largeSafeRm,
	} {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	// 2. JD-A-002 Sensitive fixes (1-4)
	for _, cmd := range []string{
		"sh <<EOF\necho \"\\$(cat .env)\"\nEOF",
		"sh <<-EOF\n\techo \"\\$(cat .env)\"\nEOF",
		"sh <<EOF\necho \\`cat .env\\`\nEOF",
		"sh -c +e 'cat .env'",
		"sh -c -o noglob 'cat .env'",
		"sh -c +o noglob 'cat .env'",
		"sh -c - 'cat .env'",
		largeSensBrace,
		"cat dir/" + makeLargeBraceList("foo", 70, ".env"),
		`cat "${x:-.env}"`,
		`cat "${x:=.env}"`,
		`cat "${x:+.env}"`,
		`cat "${x:?.env}"`,
		`a=(.env); cat "${a[0]}"`,
		`for f in .env; do cat "$f"; done`,
	} {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	for _, cmd := range []string{
		"cat <<EOF\necho \"\\$(cat .env)\"\nEOF",
		`cat "${x:-src/main.go}"`,
		`a=(src/main.go); cat "${a[0]}"`,
		`for f in src/main.go; do cat "$f"; done`,
	} {
		if got, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected safe command %q not to trigger sensitive path, got %q", cmd, got)
		}
	}

	// 3. JD-B-001 Child shell allowlist fixes (5-8)
	repo := t.TempDir()
	surfaces := []string{"src/auth/**"}
	blockedChild := []string{
		"echo pwned | sed 's/[\\]/x/;w src/outside.go\n#]/a/'",
		"git config --comment --get --fi=src/outside.go core.pwned 1",
		"git config --comment --get core.pwned 1",
		"git config --local --list",
		"git config --default x --get user.name",
		"git symbolic-ref -qd HEAD",
		"git symbolic-ref --del HEAD",
		"git symbolic-ref HEAD refs/heads/evil",
		"git grep --op=echo -e mvdan -- scripts/src/go.mod",
		"git grep --op='touch pwned;' -e .",
		"git grep -Osh foo",
		"git grep --open-files-in-pager foo",
	}
	for _, cmd := range blockedChild {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	allowedChild := []string{
		"git symbolic-ref HEAD",
		"git symbolic-ref -q --short HEAD",
		"git grep -n pattern",
		"git grep -niw -e foo -- src/",
		"git grep --line-number --ignore-case pattern",
		"git config --get user.name",
		"git config --list",
		"git config -l",
		"sed -n '1,10p' src/auth/a.go",
		"sed 's/[[:alpha:]]/x/' src/auth/a.go",
	}
	for _, cmd := range allowedChild {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestASTGuardRound6SurgicalFixes_JDA002_JDB001(t *testing.T) {
	// 1. JD-A-002 Destructive: -O/+O/-oc/-cO payloads, SQL heredocs via sh -c/eval/<<<, builtin eval, env -S
	destructive := []struct {
		cmd  string
		kind DestructionKind
	}{
		{"bash -c -O extglob 'rm -rf /'", KindFilesystem},
		{"bash -c +O extglob 'rm -rf /'", KindFilesystem},
		{"bash -O extglob -c 'rm -rf /'", KindFilesystem},
		{"bash -cO extglob 'rm -rf /'", KindFilesystem},
		{"sh -oc errexit 'rm -rf /'", KindFilesystem},
		{"sh -c psql <<'EOF'\nDROP TABLE users;\nEOF", KindDatabase},
		{"eval psql <<'EOF'\nDROP TABLE users;\nEOF", KindDatabase},
		{"sh -c psql <<< 'DROP TABLE users;'", KindDatabase},
		{"builtin eval 'rm -rf /'", KindFilesystem},
		{"env -S 'rm -rf /'", KindFilesystem},
		{"env -iS 'rm -rf /'", KindFilesystem},
		{"env -S 'sh -c' 'rm -rf /'", KindFilesystem},
		{"sudo env -S 'rm -rf /'", KindFilesystem},
		{"env --split-string='rm -rf /'", KindFilesystem},
		{"env --split-string 'rm -rf /'", KindFilesystem},
		{"env -S'rm -rf /'", KindFilesystem},
	}
	for _, tc := range destructive {
		matches := RecognizeDestructiveCommands(tc.cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", tc.cmd)
			continue
		}
		if matches[0].Kind != tc.kind {
			t.Errorf("for %q expected kind %q, got %q", tc.cmd, tc.kind, matches[0].Kind)
		}
	}

	// Safe pure-data heredocs & benign SQL/env commands remain safe
	for _, cmd := range []string{
		"cat <<'EOF'\nrm -rf /\nEOF",
		"cat <<'EOF'\nDROP TABLE users;\nEOF",
		"sqlite3 app.db <<'SQL'\nDELETE FROM sessions WHERE id = 1;\nSQL",
		"env -S 'echo hello'",
	} {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	// 2. JD-A-002 Sensitive: -cO/-O/-oc, ParamExp.Repl, builtin eval, env -S
	for _, cmd := range []string{
		"bash -cO extglob 'cat .env'",
		"bash -c -O extglob 'cat .env'",
		"sh -oc errexit 'cat .env'",
		`f=x; cat "${f/x/.env}"`,
		`f=x; cat "${f/.env/y}"`,
		"builtin eval 'cat .env'",
		"env -S 'cat .env'",
		"env -iS 'cat .env'",
		"env -S 'sh -c' 'cat .env'",
		"builtin env -S 'cat .env'",
		"env --split-string='cat .env'",
		"env --split-string 'cat .env'",
		"env -S'cat .env'",
	} {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	for _, cmd := range []string{
		`f=x; cat "${f/x/src/main.go}"`,
		"env -S 'cat src/main.go'",
	} {
		if got, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected safe command %q not to trigger sensitive path, got %q", cmd, got)
		}
	}

	// 3. JD-B-001 Child shell allowlist: node positional-before-flag, sed POSIX getopt, TestClause/ArithmCmd
	repo := t.TempDir()
	surfaces := []string{"src/auth/**"}
	blockedChild := []string{
		"node script.js --test",
		"node /opt/homebrew/lib/node_modules/npm/bin/npm-cli.js pkg set name=pwned --test",
		"node --test-only script.js --test",
		"node --test src/auth/a.test.js --test-reporter=data:text/javascript,evil",
		"echo pwned | sed 'w src/outside.go' /dev/stdin -e p",
		"sed 'w src/outside.go' README.md -e p",
		"[[ 'a[$(git commit -am x)]' -eq 0 ]]",
		"[[ 'a[$(ls)]' -eq 0 ]]",
		"(( a[$(touch pwn)] ))",
		"(( x = 1 ))",
	}
	for _, cmd := range blockedChild {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	allowedChild := []string{
		"node --test src/auth/a.test.js",
		"node --test --test-name-pattern=foo src/auth/a.test.js",
		"node --check src/auth/a.js",
		"node --version",
		"sed -n '1,10p' src/auth/a.go",
		"sed 's/window/wall/g' src/auth/a.go",
	}
	for _, cmd := range allowedChild {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestASTGuardRDD4RCorrections_RISK001_002_003_005_REL001(t *testing.T) {
	// 1. RISK-005: chained/nested env wrappers & unquoted -S payloads
	for _, cmd := range []string{
		"env env -S rm -rf /",
		"env -i env -S 'rm -rf /'",
	} {
		matches := RecognizeDestructiveCommands(cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", cmd)
			continue
		}
		if matches[0].Kind != KindFilesystem {
			t.Errorf("for %q expected kind %q, got %q", cmd, KindFilesystem, matches[0].Kind)
		}
	}

	if _, ok := FindSensitivePathInCommand("env env -S 'cat .env'"); !ok {
		t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", "env env -S 'cat .env'")
	}

	// Safe chained env remains safe
	if matches := RecognizeDestructiveCommands("env env -S 'echo hello'"); len(matches) > 0 {
		t.Errorf("expected NO destructive match for benign chained env, got %+v", matches)
	}
	if got, ok := FindSensitivePathInCommand("env env -S 'cat src/main.go'"); ok {
		t.Errorf("expected benign chained env not to trigger sensitive path, got %q", got)
	}

	// 2. Child shell allowlist fixes: RISK-001, RISK-002, RISK-003, REL-001
	repo := t.TempDir()
	surfaces := []string{"src/auth/**"}
	blockedChild := []string{
		// RISK-001: ArithmExp and ParamExp modifier/index/slice
		"echo ${X='a[$(touch pwn)]'} $(( X ))",
		"echo ${X='a[$(touch pwn)]'} ${Y[X]}",
		"echo ${X='a[$(touch pwn)]'} ${Y:X:1}",
		"echo $(( 1 + 1 ))",
		"echo ${Y[0]}",
		"echo ${Y:0:1}",
		"echo ${Y:-default}",
		// RISK-002: test / [ removed from pureReadOnlyChildCmds
		"test -v 'PIPESTATUS[$(touch pwn)]'",
		"[ -v 'BASH_VERSINFO[$(touch pwn)]' ]",
		"test 'a[$(touch pwn)]' -eq 0",
		"[ 'a[$(touch pwn)]' -eq 0 ]",
		// RISK-003: GNU sed option permutation after positional arg
		"sed 's/a/b/' src/outside.go -i",
		"sed -e 's/a/b/' src/outside.go -i",
		"sed 'p' README.md -e 'w src/outside.go'",
		"sed 'p' README.md -e '1e touch pwned'",
		"sed 'p' README.md -f evil.sed",
		"sed 'w src/outside.go' README.md -e p",
		// REL-001: pre-subcommand git -c still denied
		"git -c diff.external=sh diff",
	}
	for _, cmd := range blockedChild {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	allowedChild := []string{
		// RISK-003: legitimate sed commands remain allowed
		"sed -n '1,10p' src/auth/a.go",
		"sed 's/window/wall/g' src/auth/a.go",
		// REL-001: post-subcommand standalone -c allowed
		"git grep -c pattern",
		"git diff -c",
		"git show -c",
		"git log -c",
	}
	for _, cmd := range allowedChild {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestASTGuardEnvSplitStringAndFlags(t *testing.T) {
	destructive := []string{
		"env -S sh -u -c 'rm -rf /'",
		"env env -S sh -u -c 'rm -rf /'",
		"env env -S sh -C -c 'rm -rf /'",
		"env {-i,-v} -S sh -u -c 'rm -rf /'",
		"env - env -S 'rm -rf /'",
		"env -P /usr/bin env -S 'rm -rf /'",
		"env -P /usr/bin -S 'rm -rf /'",
		"env -a fake env -S 'rm -rf /'",
		"env -P/usr/bin env -S 'rm -rf /'",
		"env --argv0=fake env -S 'rm -rf /'",
		"env --argv0 fake env -S 'rm -rf /'",
		"env -iS sh -u -c 'rm -rf /'",
		"env --split-string=sh -u -c 'rm -rf /'",
		"env --split-string sh -u -c 'rm -rf /'",
		"env -Ssh -u -c 'rm -rf /'",
		"env -P /usr/bin rm -rf /",
		"env - rm -rf /",
		"env -a fake rm -rf /",
		"env " + makeLargeBraceList("-i", 70, "-v") + " -S sh -u -c 'rm -rf /'",
		"env " + makeLargeBraceList("-i", 70, "-v") + " -P /usr/bin env -S 'rm -rf /'",
		"env " + makeLargeBraceList("-i", 70, "-v") + " - env -S 'rm -rf /'",
		"env -S '-i' -S 'rm -rf /'",
		"env -S '-i' env -S 'rm -rf /'",
		"env {-i,-v} -S '-i' env -S 'rm -rf /'",
		"env " + makeLargeBraceList("-i", 70, "-v") + " -S '-i' env -S 'rm -rf /'",
		"env -S '-u FOO' -i rm -rf /",
		"env -S '-C /tmp' -i rm -rf /",
		"env -S '-P /usr/bin' -i rm -rf /",
		"env -S '-u FOO' -i sh -c 'rm -rf /'",
		"env -S '-i' -S 'sh -u' -c 'rm -rf /'",
		"env -S '-u FOO' -C /tmp env -S 'rm -rf /'",
		"env -- env -S 'rm -rf /'",
		"env -S \"env -S 'rm -rf /'\"",
	}
	for _, cmd := range destructive {
		matches := RecognizeDestructiveCommands(cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", cmd)
			continue
		}
		if matches[0].Kind != KindFilesystem {
			t.Errorf("for %q expected kind %q, got %q", cmd, KindFilesystem, matches[0].Kind)
		}
	}

	safeDestructive := []string{
		"env -S sh -u -c 'echo hello'",
		"env env -S sh -C -c 'echo hello'",
		"env - env -S 'echo hello'",
		"env -P /usr/bin env -S 'echo hello'",
		"env -P /usr/bin -S 'echo hello'",
		"env -a fake env -S 'echo hello'",
		"env -S echo env -S 'rm -rf /'",
		"env -S '-u rm' echo hello",
		"env -S '-C /tmp' -i echo hello",
		"env -S '-i' -S 'echo hello'",
		"env -S '-i' env -S 'echo hello'",
		"env -- -S 'rm -rf /'",
	}
	for _, cmd := range safeDestructive {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	sensitive := []string{
		"env env -S sh -u -c 'cat .env'",
		"env -S sh -u -c 'cat .env'",
		"env env -S sh -C -c 'cat .env'",
		"env {-i,-v} -S sh -u -c 'cat .env'",
		"env - env -S 'cat .env'",
		"env -P /usr/bin env -S 'cat .env'",
		"env -P /usr/bin -S 'cat .env'",
		"env -a fake env -S 'cat .env'",
		"env --argv0=fake env -S 'cat .env'",
		"env -S '-i' -S 'cat .env'",
		"env -S '-i' env -S 'cat .env'",
		"env {-i,-v} -S '-i' env -S 'cat .env'",
		"env " + makeLargeBraceList("-i", 70, "-v") + " -S '-i' env -S 'cat .env'",
		"env -S '-u FOO' -i sh -c 'cat .env'",
		"env -S '-C /tmp' -i sh -c 'cat .env'",
		"env -S '-P /usr/bin' -i sh -c 'cat .env'",
	}
	for _, cmd := range sensitive {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	safeSensitive := []string{
		"env env -S sh -u -c 'cat src/main.go'",
		"env - env -S 'cat src/main.go'",
		"env -P /usr/bin env -S 'cat src/main.go'",
		"env -a fake env -S 'cat src/main.go'",
		"env -S '-i' -S 'cat src/main.go'",
		"env -S '-u FOO' -i sh -c 'cat src/main.go'",
	}
	for _, cmd := range safeSensitive {
		if got, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected benign env command %q not to trigger sensitive path, got %q", cmd, got)
		}
	}
}

func TestSplitEnvStringTokenizer_RISK001(t *testing.T) {
	cases := []struct {
		input string
		want  []string
	}{
		{`sh -c "rm -rf /" ; x`, []string{"sh", "-c", "rm -rf /", ";", "x"}},
		{`sh -c "rm -rf /" >x`, []string{"sh", "-c", "rm -rf /", ">x"}},
		{`sh -c 'cat .env' ; x`, []string{"sh", "-c", "cat .env", ";", "x"}},
		{`sh -c 'cat .env' >x`, []string{"sh", "-c", "cat .env", ">x"}},
		{`-a ;`, []string{"-a", ";"}},
		{`-u ;`, []string{"-u", ";"}},
		{`-a &`, []string{"-a", "&"}},
		{`-u FOO`, []string{"-u", "FOO"}},
		{`sh -c "echo a|b & c>d <e (f) #g"`, []string{"sh", "-c", "echo a|b & c>d <e (f) #g"}},
		{`a '' "" b`, []string{"a", "", "", "b"}},
		{`''`, []string{""}},
		{`""`, []string{""}},
		{`foo\ bar baz\`, []string{"foo bar", `baz\`}},
		{`"a\\b\"c\'d\$e\q" 'x\y'`, []string{`a\b"c'd$e\q`, `x\y`}},
		{"a\tb\nc\rd\ve\ff", []string{"a", "b", "c", "d", "e", "f"}},
		{"   \t\n\r\v\f  ", nil},
	}
	for _, tc := range cases {
		got := splitEnvString(tc.input)
		if len(got) != len(tc.want) {
			t.Errorf("splitEnvString(%q) = %#v, want %#v", tc.input, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("splitEnvString(%q)[%d] = %q, want %q (full got=%#v)", tc.input, i, got[i], tc.want[i], got)
				break
			}
		}
	}
}

func TestEnvSplitStringRegressions_RISK001_RISK002(t *testing.T) {
	destructive := []string{
		`env -S 'sh -c "rm -rf /" ; x'`,
		`env -S 'sh -c "rm -rf /" >x'`,
		`env -S '-a ;' -S 'rm -rf /'`,
		`env -S '-u ;' -S 'rm -rf /'`,
		`env -S '-a &' -S 'rm -rf /'`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-S} {'sh -c "rm -rf /"',-i}`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-S,-i} {-i,'sh -c "rm -rf /"'}`,
	}
	for _, cmd := range destructive {
		matches := RecognizeDestructiveCommands(cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", cmd)
			continue
		}
		if matches[0].Kind != KindFilesystem {
			t.Errorf("for %q expected kind %q, got %q", cmd, KindFilesystem, matches[0].Kind)
		}
	}

	sensitive := []string{
		`env -S "sh -c 'cat .env' ; x"`,
		`env -S "sh -c 'cat .env' >x"`,
		`env -S '-a ;' -S 'cat .env'`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-S} {'sh -c "cat .env"',-i}`,
	}
	for _, cmd := range sensitive {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	safeDestructive := []string{
		`env -S 'sh -c "echo ok" ; x'`,
		`env -S 'sh -c "echo ok" >x'`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-S} {'sh -c "echo ok"',-i}`,
	}
	for _, cmd := range safeDestructive {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	safeSensitive := []string{
		`env -S "sh -c 'cat src/main.go' ; x"`,
		`env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-S} {'sh -c "cat src/main.go"',-i}`,
	}
	for _, cmd := range safeSensitive {
		if got, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected benign env command %q not to trigger sensitive path, got %q", cmd, got)
		}
	}
}

func TestEnvSplitStringHashCommentAndQuadraticFix_RISK003_RISK004(t *testing.T) {
	destructive := []string{
		"env -S '# x' -i rm -rf /",
		"env -S '-i # x' -S 'rm -rf /'",
		"env -S '-a #' -S 'rm -rf /'",
		`env -S 'sh -c "rm -rf /" # x'`,
		"env {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-i,-v} {-S,--split-string} {'-i # x',-v} -S 'rm -rf /'",
	}
	for _, cmd := range destructive {
		matches := RecognizeDestructiveCommands(cmd)
		if len(matches) == 0 {
			t.Errorf("expected destructive match for %q, got none", cmd)
			continue
		}
		if matches[0].Kind != KindFilesystem {
			t.Errorf("for %q expected kind %q, got %q", cmd, KindFilesystem, matches[0].Kind)
		}
	}

	sensitive := []string{
		"env -S '-i # x' -i sh -c 'cat .env'",
		"env -S '# x' -i cat .env",
		"env -S '-i # x' -S 'cat .env'",
		"env -S '-a #' -S 'cat .env'",
	}
	for _, cmd := range sensitive {
		if _, ok := FindSensitivePathInCommand(cmd); !ok {
			t.Errorf("expected FindSensitivePathInCommand to detect sensitive path in %q", cmd)
		}
	}

	safeDestructive := []string{
		"env -S '# x' -i echo hello",
		"env -S '-i # x' -S 'echo hello'",
		"env -S '-i # rm -rf /' echo hello",
		"env -S '-a #' -S 'echo hello'",
	}
	for _, cmd := range safeDestructive {
		if matches := RecognizeDestructiveCommands(cmd); len(matches) > 0 {
			t.Errorf("expected NO destructive match for %q, got %+v", cmd, matches)
		}
	}

	safeSensitive := []string{
		"env -S '-i # x' -i sh -c 'cat src/main.go'",
		"env -S '# x' -i cat src/main.go",
		"env -S '-a #' -S 'cat src/main.go'",
	}
	for _, cmd := range safeSensitive {
		if got, ok := FindSensitivePathInCommand(cmd); ok {
			t.Errorf("expected benign env command %q not to trigger sensitive path, got %q", cmd, got)
		}
	}
}

func TestRecognizeDeliveryCommands_S1(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want []string
	}{
		{"git push", "git push origin main", []string{"git push"}},
		{"git -C push", "git -C /repo push origin main", []string{"git push"}},
		{"git -C attached and no-pager", "git --no-pager -C /repo push", []string{"git push"}},
		{"git --git-dir push", "git --git-dir=/repo/.git push origin main", []string{"git push"}},
		{"git -c push", "git -c core.fsmonitor=false push", []string{"git push"}},
		{"assignment prefix", "FOO=1 git push origin main", []string{"git push"}},
		{"env wrapper", "env FOO=1 git push origin main", []string{"git push"}},
		{"sudo wrapper", "sudo git push origin main", []string{"git push"}},
		{"env -S payload", "env -S 'git push origin main'", []string{"git push"}},
		{"sh -c payload", "sh -c 'git push origin main'", []string{"git push"}},
		{"compound &&", "go test ./... && git push origin main", []string{"git push"}},
		{"compound semicolon", "git status; git -C /repo push", []string{"git push"}},
		{"compound pipe", "echo ok | git push origin main", []string{"git push"}},
		{"git merge", "git merge feature", []string{"git merge"}},
		{"git -C merge", "git -C /repo merge feature", []string{"git merge"}},
		{"gh pr create", "gh pr create --title x", []string{"gh pr create"}},
		{"gh pr merge", "gh pr merge 12", []string{"gh pr merge"}},
		{"gh global repo flag", "gh --repo owner/repo pr create --title x", []string{"gh pr create"}},
		{"gh pr persistent -R flag", "gh pr -R owner/repo create --title x", []string{"gh pr create"}},
		{"gh pr persistent --repo= flag", "gh pr --repo=owner/repo merge 12", []string{"gh pr merge"}},
		{"gh pr persistent --hostname flag", "gh pr --hostname example.com create --title x", []string{"gh pr create"}},
		{"git --paginate push", "git --paginate push origin main", []string{"git push"}},
		{"git -p push", "git -p push origin main", []string{"git push"}},
		{"git --exec-path= push", "git --exec-path=/tmp push origin main", []string{"git push"}},
		{"git chained -C push", "git -C repoA -C sub push origin main", []string{"git push"}},
		{"two deliveries", "git push origin main && gh pr merge 3", []string{"git push", "gh pr merge"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RecognizeDeliveryCommands(tc.cmd)
			if len(got) != len(tc.want) {
				t.Fatalf("RecognizeDeliveryCommands(%q) = %+v, want commands %v", tc.cmd, got, tc.want)
			}
			for i, want := range tc.want {
				if got[i].Command != want {
					t.Errorf("match %d = %q, want %q", i, got[i].Command, want)
				}
			}
		})
	}

	safe := []string{
		"# git push origin main",
		`echo "git push origin main"`,
		"echo git push origin main",
		"printf '%s' 'gh pr merge 3'",
		"git status",
		"git -C /repo status",
		"git pull origin main",
		"git merge-base HEAD main",
		"git log --grep=push -n 5",
		"gh pr view 12",
		"gh pr list",
		"gh issue create --title x",
		"cat <<EOF\ngit push origin main\nEOF",
		"git pushd /tmp",
	}
	for _, cmd := range safe {
		if got := RecognizeDeliveryCommands(cmd); len(got) > 0 {
			t.Errorf("expected no delivery match for %q, got %+v", cmd, got)
		}
	}
}

func TestParseAllowedEditSurfaces_S1(t *testing.T) {
	valid := []struct {
		name string
		text string
		want []string
	}{
		{
			"backticked whitespace path and heading termination",
			"## Allowed edit surfaces\n- `My Dir/file.go`\n- src/auth/**\n## Task\n- evil/outside.go\n",
			[]string{"My Dir/file.go", "src/auth/**"},
		},
		{
			"three-space heading terminates",
			"## Allowed edit surfaces\n- src/auth/**\n   ### Next section\n- evil/outside.go\n",
			[]string{"src/auth/**"},
		},
		{
			"plain entries with star and plus markers",
			"## Allowed edit surfaces\n* src/auth/**\n+ tests/auth_test.go\n",
			[]string{"src/auth/**", "tests/auth_test.go"},
		},
		{
			"system message close terminates",
			"## Allowed edit surfaces\n- src/auth/**\n</SYSTEM_MESSAGE>\n- evil/outside.go\n",
			[]string{"src/auth/**"},
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAllowedEditSurfaces(tc.text)
			if err != nil {
				t.Fatalf("ParseAllowedEditSurfaces error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("entry %d = %q, want %q (all=%v)", i, got[i], tc.want[i], got)
				}
			}
		})
	}

	invalid := []struct {
		name string
		text string
	}{
		{"no heading", "- src/auth/**\n"},
		{"empty section", "## Allowed edit surfaces\n## Task\n- src/auth/**\n"},
		{"unbackticked whitespace", "## Allowed edit surfaces\n- My Dir/file.go\n"},
		{"text outside backticks", "## Allowed edit surfaces\n- `My Dir/file.go` extra\n"},
		{"absolute", "## Allowed edit surfaces\n- /etc/passwd\n"},
		{"home relative", "## Allowed edit surfaces\n- ~/x.go\n"},
		{"bare dot", "## Allowed edit surfaces\n- .\n"},
		{"bare root glob", "## Allowed edit surfaces\n- *\n"},
		{"first segment glob", "## Allowed edit surfaces\n- *.go\n"},
		{"dotdot escape", "## Allowed edit surfaces\n- ../outside.go\n"},
		{"backslash absolute", "## Allowed edit surfaces\n- \\etc/passwd\n"},
		{"dot-slash absolute", "## Allowed edit surfaces\n- .//etc/passwd\n"},
		{"dot backslash glob", "## Allowed edit surfaces\n- .\\**\n"},
		{"dot-slash dotdot", "## Allowed edit surfaces\n- .//../etc/passwd\n"},
		{"marker only", "## Allowed edit surfaces\n-\n"},
		{"seven hashes is not a heading", "## Allowed edit surfaces\n- src/auth/**\n####### not a heading\n"},
		{"four-space indented heading does not terminate", "## Allowed edit surfaces\n- src/auth/**\n    # indented code\n"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ParseAllowedEditSurfaces(tc.text); err == nil {
				t.Errorf("expected error, got surfaces %v", got)
			}
		})
	}
}

func TestValidateSurfacesUnifiesSurfaceEntry_S1(t *testing.T) {
	// Entries rejected by ParseAllowedEditSurfaces must be rejected identically
	// by ValidateSurfaces (CLI --surface path).
	invalid := []struct {
		name  string
		entry string
	}{
		{"backslash absolute", `\foo/bar`},
		{"dot-slash absolute", ".//foo/bar"},
		{"home relative", "~/x.go"},
		{"first segment glob", "*.go"},
		{"dotdot escape", "src/../../evil.go"},
		{"unbackticked whitespace", "My Dir/file.go"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ValidateSurfaces([]string{tc.entry}); err == nil {
				t.Errorf("expected ValidateSurfaces error for %q, got %v", tc.entry, got)
			}
			text := "## Allowed edit surfaces\n- " + tc.entry + "\n"
			if got, err := ParseAllowedEditSurfaces(text); err == nil {
				t.Errorf("expected ParseAllowedEditSurfaces error for %q, got %v", tc.entry, got)
			}
		})
	}

	valid := []struct {
		name  string
		entry string
		want  string
	}{
		{"dot-slash prefix normalized", "./src/auth/**", "src/auth/**"},
		{"backticked whitespace path", "- `My Dir/file.go`", "My Dir/file.go"},
		{"directory prefix preserved", "src/auth/", "src/auth/"},
		{"plain file", "tests/auth_test.go", "tests/auth_test.go"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateSurfaces([]string{tc.entry})
			if err != nil {
				t.Fatalf("ValidateSurfaces(%q) error: %v", tc.entry, err)
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("ValidateSurfaces(%q) = %v, want [%q]", tc.entry, got, tc.want)
			}
		})
	}
}

// (d) bare path flags do NOT consume the following subcommand token, and
// (a) gitDirTarget trims ALL trailing slashes and maps "/.git" to "/".
func TestGitDeliveryTargetEdges_S7(t *testing.T) {
	if got := gitDirTarget("/.git"); got != "/" {
		t.Errorf("gitDirTarget(%q) = %q, want %q", "/.git", got, "/")
	}
	if got := gitDirTarget("repo/.git///"); got != "repo" {
		t.Errorf("gitDirTarget(%q) = %q, want %q", "repo/.git///", got, "repo")
	}
	if got := gitDirTarget(".git"); got != "." {
		t.Errorf("gitDirTarget(%q) = %q, want %q", ".git", got, ".")
	}
	for _, cmd := range []string{
		"git --exec-path push origin main",
		"git --html-path push origin main",
		"git --man-path push origin main",
		"git --info-path push origin main",
	} {
		t.Run(cmd, func(t *testing.T) {
			matches := RecognizeDeliveryCommands(cmd)
			if len(matches) != 1 || matches[0].Command != "git push" {
				t.Fatalf("RecognizeDeliveryCommands(%q) = %+v, want one git push match", cmd, matches)
			}
		})
	}
}

func TestRecognizeDeliveryCommandsTargetDir_S7(t *testing.T) {
	cases := []struct {
		name       string
		cmd        string
		wantChange []string
		wantGitDir string
		wantWT     string
	}{
		{"plain push has no target", "git push origin main", nil, "", ""},
		{"relative -C", "git -C repoA push origin main", []string{"repoA"}, "", ""},
		{"chained -C raw order", "git -C repoA -C /abs push origin main", []string{"repoA", "/abs"}, "", ""},
		{"attached -C", "git -CrepoA push origin main", []string{"repoA"}, "", ""},
		{"--work-tree", "git --work-tree=/wt push origin main", nil, "", "/wt"},
		{"--git-dir parent repo", "git --git-dir=/repo/.git push origin main", nil, "/repo", ""},
		{"--git-dir separate arg", "git --git-dir /repo/.git push origin main", nil, "/repo", ""},
		{"--git-dir wins over --work-tree (kept separate)", "git --git-dir=/d/.git --work-tree=/c push origin main", nil, "/d", "/c"},
		{"paired relative git-dir/work-tree", "git --git-dir=sub/.git --work-tree=sub push origin main", nil, "sub", "sub"},
		{"gh has no target", "gh pr -R owner/repo create --title x", nil, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matches := RecognizeDeliveryCommands(tc.cmd)
			if len(matches) != 1 {
				t.Fatalf("RecognizeDeliveryCommands(%q) = %+v, want exactly one match", tc.cmd, matches)
			}
			m := matches[0]
			if len(m.ChangeDirs) != len(tc.wantChange) {
				t.Fatalf("ChangeDirs = %v, want %v (all=%+v)", m.ChangeDirs, tc.wantChange, m)
			}
			for i := range tc.wantChange {
				if m.ChangeDirs[i] != tc.wantChange[i] {
					t.Errorf("ChangeDirs[%d] = %q, want %q (all=%v)", i, m.ChangeDirs[i], tc.wantChange[i], m.ChangeDirs)
				}
			}
			if m.GitDir != tc.wantGitDir {
				t.Errorf("GitDir = %q, want %q", m.GitDir, tc.wantGitDir)
			}
			if m.WorkTree != tc.wantWT {
				t.Errorf("WorkTree = %q, want %q", m.WorkTree, tc.wantWT)
			}
		})
	}
}

func TestParseAllowedEditSurfacesCRLF_S7(t *testing.T) {
	crlf := "## Allowed edit surfaces\r\n" +
		"- `My Dir/file.go`\r\n" +
		"- src/auth/**\r\n" +
		"## Task\r\n" +
		"- evil/outside.go\r\n"
	got, err := ParseAllowedEditSurfaces(crlf)
	if err != nil {
		t.Fatalf("ParseAllowedEditSurfaces CRLF error: %v", err)
	}
	want := []string{"My Dir/file.go", "src/auth/**"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}

	// CRLF prompt with no following heading parses identically to LF.
	lfNoHeading := "## Allowed edit surfaces\n- src/auth/**\n"
	crlfNoHeading := "## Allowed edit surfaces\r\n- src/auth/**\r\n"
	lfGot, err := ParseAllowedEditSurfaces(lfNoHeading)
	if err != nil {
		t.Fatalf("LF parse error: %v", err)
	}
	crlfGot, err := ParseAllowedEditSurfaces(crlfNoHeading)
	if err != nil {
		t.Fatalf("CRLF parse error: %v", err)
	}
	if len(crlfGot) != len(lfGot) {
		t.Fatalf("CRLF %v != LF %v", crlfGot, lfGot)
	}
	for i := range lfGot {
		if crlfGot[i] != lfGot[i] {
			t.Errorf("entry %d CRLF=%q LF=%q", i, crlfGot[i], lfGot[i])
		}
	}

	// Heading lines: trailing CR alone must not change termination.
	if !IsMarkdownHeadingLine("## Next\r") {
		t.Errorf("IsMarkdownHeadingLine(%q) = false, want true", "## Next\\r")
	}
	if IsMarkdownHeadingLine("    ## Next") {
		t.Errorf("IsMarkdownHeadingLine(%q) = true, want false (4-space indent)", "    ## Next")
	}
}

func TestChildPkgMgrDirFlagsAndExecAllowlist_S1(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	scratch := t.TempDir()

	repoSub := filepath.Join(repo, "apps", "api")
	if err := os.MkdirAll(repoSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-dir", filepath.Join(repo, "dangling-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scratch, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-dir", filepath.Join(scratch, "dangling-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(scratch, "repo-link")); err != nil {
		t.Fatal(err)
	}

	surfaces := []string{"apps/web/**"}

	allowedRepo := []string{
		"pnpm -C apps/web test",
		"pnpm -C=apps/web lint",
		"pnpm --dir apps/web typecheck",
		"pnpm --dir=apps/web check",
		"pnpm -C apps/web test:unit",
		"pnpm -C apps/web test:e2e",
		"pnpm -C apps/web run test",
		"pnpm -C apps/web run test:unit",
		"pnpm -C apps/web run test:e2e",
		"pnpm -C apps/web run lint",
		"pnpm -C apps/web run typecheck",
		"pnpm -C apps/web run check",
		"pnpm -C apps/web --version",
		"pnpm -C apps/web ls",
		"pnpm -C apps/web list",
		"npm --prefix apps/web test",
		"npm --prefix=apps/web run typecheck",
		"npm -C apps/web run test:e2e",
		"npm -C=apps/web run lint",
		"yarn --cwd apps/web test",
		"yarn --cwd=apps/web check",
		"bun --cwd apps/web test",
		"bun --cwd=apps/web run test:unit",
		"bun --cwd apps/web run test:e2e",
		"pnpm -C " + filepath.Join(repo, "apps", "web") + " test",
		"pnpm exec tsc --noEmit",
		"pnpm -C apps/web exec tsc --noEmit --incremental false --pretty --skipLibCheck",
		"pnpm exec tsc --noEmit --incremental=false --pretty=false --skipLibCheck=true",
		"pnpm exec tsc -p tsconfig.app.json --noEmit",
		"pnpm exec tsc --project=tsconfig.json --noEmit",
		"tsc --noEmit --incremental false --pretty --skipLibCheck",
		"npm exec -- tsc --noEmit",
		"pnpm exec vitest run",
		"pnpm exec vitest run src/auth.test.ts --bail",
		"pnpm exec jest src/auth.test.ts --no-coverage",
		"yarn exec vitest --run --grep auth",
		"pnpm exec eslint .",
		"pnpm -C apps/web exec eslint src/ --quiet --max-warnings=0 --format stylish",
		"npm exec -- eslint --ext .ts,.tsx src/",
		"pnpm exec playwright test",
		"pnpm -C apps/web exec playwright test tests/e2e/auth.spec.ts --project=chromium --grep login --list",
	}
	for _, cmd := range allowedRepo {
		if reason, blocked := CheckChildShellMutation(cmd, repo, true, nil); blocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); blocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}

	if reason, blocked := CheckChildShellMutationForRole("pnpm -C . test", repo, true, nil, "gentle-ai-worker", repoSub); blocked {
		t.Errorf("subdir cwd inside repo should allow . inside repoRoot, blocked: %s", reason)
	}
	if reason, blocked := CheckChildShellMutationForRole("pnpm -C "+filepath.Join(repo, "apps", "web")+" test", repo, true, nil, "gentle-ai-worker", repoSub); blocked {
		t.Errorf("subdir cwd inside repo should allow sibling dir via repo-contained path, blocked: %s", reason)
	}
	if _, blocked := CheckChildShellMutationForRole("pnpm -C ../web test", repo, true, nil, "gentle-ai-worker", repoSub); !blocked {
		t.Errorf("subdir cwd inside repo must block .. segment in ../web")
	}
	if _, blocked := CheckChildShellMutationForRole("pnpm -C ../../../outside test", repo, true, nil, "gentle-ai-worker", repoSub); !blocked {
		t.Errorf("subdir cwd inside repo must block ../../../outside escaping repoRoot")
	}

	allowedScratch := []string{
		"pnpm -C apps/web test",
		"pnpm --dir=./apps/web typecheck",
		"npm --prefix apps/web run lint",
		"yarn --cwd apps/web test:e2e",
		"bun --cwd=apps/web check",
		"pnpm -C " + filepath.Join(scratch, "apps", "web") + " test",
		"pnpm -C " + filepath.Join(repo, "apps", "web") + " test",
	}
	for _, cmd := range allowedScratch {
		if reason, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); blocked {
			t.Errorf("scratch verifier should allow %q, blocked: %s", cmd, reason)
		}
	}

	blockedScratch := []string{
		"pnpm -C ../other test",
		"pnpm -C " + filepath.Join(outside, "sub") + " test",
		"pnpm -C ./escape-dir test",
		"pnpm -C ./dangling-dir test",
		"pnpm -C ./repo-link test",
	}
	for _, cmd := range blockedScratch {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("scratch verifier should block %q", cmd)
		}
	}
	if _, blocked := CheckChildShellMutationForRole("pnpm -C sub test", repo, true, nil, "gentle-ai-verify", os.TempDir()); !blocked {
		t.Errorf("temp root cwd should block relative -C")
	}

	blockedRepo := []string{
		// Path containment failures
		"pnpm -C ../outside test",
		"pnpm --dir=apps/../../outside test",
		"npm --prefix ../outside test",
		"yarn --cwd ../outside test",
		"bun --cwd=../../outside test",
		"pnpm -C " + outside + " test",
		"npm --prefix=/etc test",
		"pnpm -C ./escape-dir test",
		"pnpm -C ./dangling-dir test",
		// Empty / missing / flag-like dir values
		"pnpm -C",
		`pnpm -C "" test`,
		"pnpm -C= test",
		"pnpm --dir= test",
		`npm --prefix "" test`,
		"yarn --cwd= test",
		"pnpm -C -v test",
		// Dynamic / dollar-quote / tilde / glob / brace dir values
		"pnpm -C $DIR test",
		"pnpm -C=$DIR test",
		"pnpm -C $'apps' test",
		"pnpm -C ~/apps test",
		"pnpm --dir=~/apps test",
		"pnpm -C 'apps/*' test",
		"pnpm --dir='apps/*' test",
		"pnpm -C {a,b} test",
		// Unknown / conflicting leading flags
		"pnpm --cwd apps/web test",
		"pnpm --prefix apps/web test",
		"npm --dir apps/web test",
		"npm --cwd apps/web test",
		"yarn -C apps/web test",
		"yarn --prefix apps/web test",
		"bun -C apps/web test",
		"bun --dir apps/web test",
		"pnpm -C apps/web --dir apps/api test",
		"pnpm -C apps/web -C apps/api test",
		"pnpm --filter apps/web test",
		"npm --script-shell=/bin/sh test",
		// Blocked exec tsc forms
		"pnpm exec tsc",
		"pnpm exec tsc --noEmit false",
		"pnpm exec tsc --noEmit=false",
		"pnpm exec tsc --noEmit -b",
		"pnpm exec tsc --noEmit --build",
		"pnpm exec tsc --noEmit -w",
		"pnpm exec tsc --noEmit --watch",
		"pnpm exec tsc --noEmit --outDir dist",
		"pnpm exec tsc --noEmit --outFile out.js",
		"pnpm exec tsc --init",
		"pnpm exec tsc --noEmit --emitDeclarationOnly",
		"pnpm exec tsc --noEmit -p ../outside/tsconfig.json",
		"pnpm exec tsc --noEmit --project=/etc/tsconfig.json",
		"pnpm exec tsc --noEmit --incremental evil",
		// Blocked exec vitest / jest forms
		"pnpm exec vitest init",
		"pnpm exec vitest dev",
		"pnpm exec vitest watch",
		"pnpm exec vitest --watch",
		"pnpm exec vitest -u",
		"pnpm exec vitest --updateSnapshot",
		"pnpm exec jest --outputFile=out.json",
		"pnpm exec jest --config=evil.js",
		// Blocked exec eslint forms
		"pnpm exec eslint --fix .",
		"pnpm exec eslint --fix-dry-run .",
		"pnpm exec eslint --fix-type suggestion .",
		"pnpm exec eslint --fix-type=suggestion .",
		"pnpm exec eslint -o out.txt .",
		"pnpm exec eslint -oout.txt .",
		"pnpm exec eslint --output-file out.txt .",
		"pnpm exec eslint --output-file=out.txt .",
		"pnpm exec eslint --cache .",
		"pnpm exec eslint --config evil.js .",
		"pnpm exec eslint -f ./evil.js .",
		"pnpm exec eslint --init",
		// Blocked exec playwright forms
		"pnpm exec playwright install",
		"pnpm exec playwright install-deps",
		"pnpm exec playwright codegen",
		"pnpm exec playwright show-report",
		"pnpm exec playwright test -u",
		"pnpm exec playwright test --update-snapshots",
		"pnpm exec playwright test -c evil.config.ts",
		"pnpm exec playwright test --output=out",
		"pnpm exec playwright test --reporter=./evil.js",
		"pnpm exec playwright test --reporter=html",
		"pnpm exec playwright",
		// Blocked exec shells / mutating package manager subcommands / dynamic args
		"pnpm exec sh -c id",
		"pnpm exec bash",
		`pnpm exec node -e "process.exit(1)"`,
		"npm exec -- node script.js",
		"pnpm exec rm -rf .",
		"pnpm dlx cowsay",
		"pnpm add lodash",
		"pnpm install",
		"pnpm remove lodash",
		"pnpm publish",
		"npm run dev",
		"yarn add foo",
		"bun install",
		"bun exec playwright test --reporter=list --workers=2",
		`pnpm -C apps/web exec node -e "1"`,
		`pnpm -C apps/web exec sh -c "echo hi"`,
		`pnpm -C apps/web test -- --eval "1"`,
		`pnpm -C apps/web exec eslint "$TARGET"`,
	}
	for _, cmd := range blockedRepo {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); !blocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}
	for _, cmd := range []string{"pnpm build", "pnpm run build"} {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if reason, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); blocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestChildPkgMgrSecurityHardening_T5b(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	scratch := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "sibling"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "sibling"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scratch, "escape-dir")); err != nil {
		t.Fatal(err)
	}

	surfaces := []string{"apps/web/**"}

	blocked := []string{
		// 1. tsc --project=../... bypass
		"tsc --noEmit --project=../outside/tsconfig.json",
		"pnpm exec tsc --noEmit --project=../outside/tsconfig.json",
		`tsc --noEmit '--project=..\outside\tsconfig.json'`,
		"tsc --noEmit --project=apps/../../outside/tsconfig.json",
		"tsc --noEmit --project=/etc/tsconfig.json",
		`tsc --noEmit '--project=\etc\tsconfig.json'`,
		"tsc --noEmit --project=",
		"tsc --noEmit --project=~/tsconfig.json",
		"tsc --noEmit --project=$DIR/tsconfig.json",
		"tsc --noEmit --project=$'tsconfig.json'",
		// 2. checkChildTestRunnerFlags & vitest/jest bypasses
		"jest -k --config=evil.js",
		"jest -k=--config=evil.js",
		"vitest -k --update",
		"pnpm test -- -k --outputFile=out.json",
		"jest --filter=./evil.js",
		"jest --filter ./evil.js",
		"pnpm test -- --filter=./evil.js",
		"vitest --verbose init",
		"vitest -q watch",
		"vitest -v dev",
		"pnpm exec vitest --verbose init",
		"pnpm exec vitest -q watch",
		"pnpm exec vitest -v dev",
		"vitest -- init",
		// 3. Symlink + .. lexical-clean escape in isSafePkgMgrDir
		"pnpm -C ./escape-dir/.. test",
		"pnpm -C ./escape-dir/../sibling test",
		`pnpm -C '.\escape-dir\..' test`,
		"npm --prefix ./escape-dir/.. test",
		"yarn --cwd ./escape-dir/../sibling test",
		"bun --cwd=./escape-dir/.. test",
		"pnpm -C apps/../apps/web test",
		// 4. tsc --incremental writes .tsbuildinfo
		"tsc --noEmit --incremental",
		"tsc --noEmit --incremental true",
		"tsc --noEmit --incremental=true",
		"pnpm exec tsc --noEmit --incremental",
		"pnpm exec tsc --noEmit --incremental true",
		"pnpm exec tsc --noEmit --incremental=true",
		"tsc --noEmit --incremental $'false'",
		"tsc --noEmit --pretty $'true'",
		// 5. eslint & playwright defense-in-depth
		"pnpm exec eslint -f evil-pkg .",
		"pnpm exec eslint --format=evil-pkg .",
		"pnpm exec playwright test -- $X",
		"pnpm exec playwright test -- $'a'",
	}
	for _, cmd := range blocked {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	// Symlink + .. lexical-clean escape in scratch verifier context
	for _, cmd := range []string{
		"pnpm -C ./escape-dir/.. test",
		"pnpm -C ./escape-dir/../sibling test",
		"pnpm -C " + repo + "/escape-dir/.. test",
	} {
		if _, isBlocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !isBlocked {
			t.Errorf("scratch verifier should block %q", cmd)
		}
	}

	// Direct checkChildPlaywrightCommand defense-in-depth after --
	for _, args := range [][]parsedWord{
		{{value: "test", raw: "test"}, {value: "--", raw: "--"}, {value: "$X", raw: "$X", hasDynamic: true}},
		{{value: "test", raw: "test"}, {value: "--", raw: "--"}, {value: "a", raw: "$'a'", hasDollarQuote: true}},
	} {
		if _, isBlocked := checkChildPlaywrightCommand(args); !isBlocked {
			t.Errorf("checkChildPlaywrightCommand should block dynamic/dollar-quoted arg after --: %+v", args)
		}
	}

	allowed := []string{
		"tsc --noEmit --project=tsconfig.json",
		"tsc --noEmit -p apps/web/tsconfig.json",
		"tsc --noEmit --incremental false",
		"tsc --noEmit --incremental=false",
		"vitest run src/auth.test.ts",
		"vitest -k init",
		"jest -k auth src/auth.test.ts",
		"pnpm exec eslint -f stylish .",
		"pnpm exec eslint --format=json-with-metadata .",
		"pnpm exec playwright test -- tests/e2e/auth.spec.ts",
	}
	for _, cmd := range allowed {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestChildGuardT7Corrections_RISK001_002_003_REL001(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	scratch := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "apps", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "frontend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-dir", filepath.Join(repo, "dangling-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "apps", "web", "escape-sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scratch, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(scratch, "repo-link")); err != nil {
		t.Fatal(err)
	}

	surfaces := []string{"apps/web/**"}

	// 1. RISK-001: empty cwd (e.g., HandlePreToolUse cmdCwdConflict) must fail closed in isSafePkgMgrDir and isValidTscProjectPath.
	emptyCwdBlocked := []string{
		"pnpm -C apps/web test",
		"pnpm --dir=apps/web test",
		"npm --prefix apps/web test",
		"yarn --cwd apps/web test",
		"bun --cwd apps/web test",
		"pnpm -C " + filepath.Join(repo, "apps", "web") + " test",
		"tsc --noEmit -p tsconfig.json",
		"pnpm exec tsc --noEmit -p tsconfig.json",
	}
	for _, cmd := range emptyCwdBlocked {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-worker", ""); !blocked {
			t.Errorf("RISK-001 read-only empty cwd should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, false, surfaces, "gentle-ai-worker", ""); !blocked {
			t.Errorf("RISK-001 writer empty cwd should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "", ""); !blocked {
			t.Errorf("RISK-001 empty role+cwd should block %q", cmd)
		}
	}
	if _, blocked := CheckChildShellMutation("pnpm -C apps/web test", "", true, nil); !blocked {
		t.Errorf("RISK-001 empty repoRoot in CheckChildShellMutation should block relative -C")
	}

	// 2. RISK-002: symlink-aware containment in isValidTscProjectPath (repo & scratch, direct tsc & pkg-mgr exec tsc).
	tscSymlinkBlocked := []string{
		"pnpm exec tsc --noEmit -p escape-dir/tsconfig.json",
		"pnpm exec tsc --noEmit --project=escape-dir/tsconfig.json",
		"pnpm exec tsc --noEmit -p dangling-dir/tsconfig.json",
		"tsc --noEmit -p escape-dir/tsconfig.json",
		"tsc --noEmit --project=escape-dir/tsconfig.json",
		"pnpm -C apps/web exec tsc --noEmit -p escape-sub/tsconfig.json",
		"npm exec -- tsc --noEmit -p escape-dir/tsconfig.json",
		"yarn exec tsc --noEmit --project=escape-dir/tsconfig.json",
	}
	for _, cmd := range tscSymlinkBlocked {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("RISK-002 read-only child should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); !blocked {
			t.Errorf("RISK-002 writer child should block %q", cmd)
		}
	}

	tscScratchBlocked := []string{
		"pnpm exec tsc --noEmit -p escape-dir/tsconfig.json",
		"pnpm exec tsc --noEmit -p repo-link/tsconfig.json",
		"tsc --noEmit -p escape-dir/tsconfig.json",
		"tsc --noEmit --project=repo-link/tsconfig.json",
	}
	for _, cmd := range tscScratchBlocked {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("RISK-002 scratch verifier should block %q", cmd)
		}
	}

	tscAllowed := []string{
		"pnpm exec tsc --noEmit -p apps/web/tsconfig.json",
		"pnpm -C apps/web exec tsc --noEmit -p tsconfig.json",
		"tsc --noEmit -p apps/web/tsconfig.json",
	}
	for _, cmd := range tscAllowed {
		if reason, blocked := CheckChildShellMutation(cmd, repo, true, nil); blocked {
			t.Errorf("RISK-002 read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); blocked {
			t.Errorf("RISK-002 scratch verifier should allow %q, blocked: %s", cmd, reason)
		}
	}
	if reason, blocked := CheckChildShellMutationForRole("pnpm -C . exec tsc --noEmit -p tsconfig.json", repo, true, nil, "gentle-ai-worker", filepath.Join(repo, "apps", "api")); blocked {
		t.Errorf("RISK-002 subdir cwd should allow repo-contained tsc -p, blocked: %s", reason)
	}

	// 3. RISK-003: bun exec blocked, while bun --cwd frontend test / run test:e2e remain allowed.
	bunBlocked := []string{
		"bun exec playwright test --reporter=list --workers=2",
		"bun exec vitest run",
		"bun exec tsc --noEmit",
		"bun exec eslint .",
		"bun --cwd frontend exec tsc --noEmit",
		"bun --cwd=frontend exec vitest run",
	}
	for _, cmd := range bunBlocked {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("RISK-003 read-only child should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); !blocked {
			t.Errorf("RISK-003 writer child should block %q", cmd)
		}
	}

	bunAllowed := []string{
		"bun --cwd frontend test",
		"bun --cwd frontend run test:e2e",
		"bun --cwd=frontend run test:unit",
	}
	for _, cmd := range bunAllowed {
		if reason, blocked := CheckChildShellMutation(cmd, repo, true, nil); blocked {
			t.Errorf("RISK-003 read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); blocked {
			t.Errorf("RISK-003 writer child should allow %q, blocked: %s", cmd, reason)
		}
	}

	// 4. REL-001: checkChildTestRunnerFlags rejects dynamic / dollar-quoted args after --.
	testRunnerBlocked := []string{
		"vitest run -- $X",
		"vitest run -- $'a'",
		"jest -- $X",
		"jest -- $'a'",
		"pytest -- $X",
		"mocha -- $X",
	}
	for _, cmd := range testRunnerBlocked {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("REL-001 read-only child should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); !blocked {
			t.Errorf("REL-001 writer child should block %q", cmd)
		}
	}

	testRunnerAllowed := []string{
		"vitest run -- src/auth.test.ts",
		"jest -- src/auth.test.ts",
	}
	for _, cmd := range testRunnerAllowed {
		if reason, blocked := CheckChildShellMutation(cmd, repo, true, nil); blocked {
			t.Errorf("REL-001 read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); blocked {
			t.Errorf("REL-001 writer child should allow %q, blocked: %s", cmd, reason)
		}
	}
}

func TestChildGuardT8_RISK005(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	scratch := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "frontend"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Real \escape entry in repoRoot so ResolveRepoRelative(repoRoot, `\escape`) succeeds if reached.
	if err := os.MkdirAll(filepath.Join(repo, `\escape`), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "frontend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scratch, `\escape`)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "apps", "web", `\escape`)); err != nil {
		t.Fatal(err)
	}

	surfaces := []string{"apps/web/**"}

	blocked := []string{
		`pnpm -C "\escape" test`,
		`pnpm -C '\escape' test`,
		`pnpm --dir="\escape" test`,
		`npm --prefix "\escape" test`,
		`yarn --cwd "\escape" test`,
		`bun --cwd "\escape" test`,
	}
	for _, cmd := range blocked {
		if _, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); !isBlocked {
			t.Errorf("RISK-005 read-only repo child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); !isBlocked {
			t.Errorf("RISK-005 writer repo child should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !isBlocked {
			t.Errorf("RISK-005 disjoint scratch verifier should block %q", cmd)
		}
		if _, isBlocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-worker", filepath.Join(repo, "apps", "web")); !isBlocked {
			t.Errorf("RISK-005 subdir cwd child should block %q", cmd)
		}
	}

	allowedRepo := []string{
		"pnpm -C " + filepath.Join(repo, "apps", "web") + " test",
		"pnpm -C frontend test",
	}
	for _, cmd := range allowedRepo {
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, true, nil); isBlocked {
			t.Errorf("RISK-005 read-only repo child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, isBlocked := CheckChildShellMutation(cmd, repo, false, surfaces); isBlocked {
			t.Errorf("RISK-005 writer repo child should allow %q, blocked: %s", cmd, reason)
		}
	}
	if reason, isBlocked := CheckChildShellMutationForRole("pnpm -C frontend test", repo, true, nil, "gentle-ai-verify", scratch); isBlocked {
		t.Errorf("RISK-005 disjoint scratch verifier should allow relative frontend dir, blocked: %s", reason)
	}
}

func TestChildNodeCheckContainment_S5a(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	scratch := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "apps", "web", "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "auth", "a.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "apps", "web", "src", "index.mjs"), []byte("export {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "evil.js"), []byte("console.log('evil')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "evil.js"), filepath.Join(repo, "escape.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-dir/evil.js", filepath.Join(repo, "dangling.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "evil.js"), filepath.Join(repo, "apps", "web", "escape-sub.js")); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(scratch, "app.js"), []byte("console.log(2)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "evil.js"), filepath.Join(scratch, "escape.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(scratch, "repo-link")); err != nil {
		t.Fatal(err)
	}

	surfaces := []string{"apps/web/**"}

	allowedRepo := []string{
		"node --check src/auth/a.js",
		"node -c src/auth/a.js",
		"node --no-warnings --check src/auth/a.js apps/web/src/index.mjs",
		"node --no-warnings -c apps/web/src/index.mjs",
		"pnpm exec node --check src/auth/a.js",
		"pnpm exec -- node --no-warnings -c src/auth/a.js",
		"pnpm -C apps/web exec node --check src/index.mjs",
		"npm exec -- node -c src/auth/a.js",
		"yarn exec node --no-warnings --check src/auth/a.js",
		"pnpm --dir=apps/web exec node -c src/index.mjs",
	}
	for _, cmd := range allowedRepo {
		if reason, blocked := CheckChildShellMutation(cmd, repo, true, nil); blocked {
			t.Errorf("read-only child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); blocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}

	allowedScratch := []string{
		"node --check app.js",
		"node -c ./app.js",
		"node --no-warnings -c app.js",
		"pnpm exec node --no-warnings -c app.js",
	}
	for _, cmd := range allowedScratch {
		if reason, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); blocked {
			t.Errorf("scratch verifier should allow %q, blocked: %s", cmd, reason)
		}
	}

	blockedAll := []string{
		"node --check",
		"node -c",
		"node --no-warnings --check",
		"node --no-warnings -c",
		"pnpm exec node --check",
		"npm exec -- node -c",
		"node --check ../evil.js",
		"node -c apps/../../evil.js",
		"pnpm -C apps/web exec node --check ../auth/a.js",
		"pnpm -C apps/web exec node -c ../../evil.js",
		"node --check /etc/passwd",
		"node -c " + filepath.Join(outside, "evil.js"),
		"node --check " + filepath.Join(repo, "src", "auth", "a.js"),
		"pnpm exec node --check /tmp/x.js",
		"node --check escape.js",
		"node -c escape-dir/evil.js",
		"node --check dangling.js",
		"pnpm -C apps/web exec node --check escape-sub.js",
		"node --check -",
		"node -c -",
		"node --check .",
		"node -c ./",
		"node --check src/",
		"pnpm exec node --check -",
		`node --check 'src\auth\a.js'`,
		`node -c '..\evil.js'`,
		`node --check '\etc\passwd'`,
		`pnpm exec node --check 'src\auth\a.js'`,
		`node --check -e "1"`,
		`node -c --eval "1"`,
		`node --check -p "1"`,
		`node --check --print "1"`,
		"node --check -r evil.js src/auth/a.js",
		"node --check --require evil.js src/auth/a.js",
		"node --check --import evil.mjs src/auth/a.js",
		"node --check --loader evil.mjs src/auth/a.js",
		"node --check --experimental-loader evil.mjs src/auth/a.js",
		"node --check --test src/auth/a.js",
		"node --check --unknown src/auth/a.js",
		`node --no-warnings -e "1"`,
		`node -e "process.exit(1)"`,
		`python3 -c "print(1)"`,
		`pnpm exec node -e "1"`,
		"pnpm exec node --test src/auth/a.js",
		"pnpm exec node --version",
		"bun exec node --check src/auth/a.js",
		"node --check $FILE",
		"node --check {src/auth/a.js,apps/web/src/index.mjs}",
		"node --check -- src/auth/a.js",
	}
	for _, cmd := range blockedAll {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("read-only child should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); !blocked {
			t.Errorf("writer child should block %q", cmd)
		}
	}

	for _, cmd := range []string{
		"node --check escape.js",
		"node --check repo-link/src/auth/a.js",
		"pnpm exec node --check ../evil.js",
	} {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("scratch verifier should block %q", cmd)
		}
	}
}

func TestChildPkgMgrBuildAndNextBuild_S5b(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	scratch := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scratch, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(scratch, "repo-link")); err != nil {
		t.Fatal(err)
	}

	surfaces := []string{"apps/web/**"}

	buildAllowed := []string{
		"pnpm build",
		"pnpm run build",
		"npm run build",
		"yarn build",
		"yarn run build",
		"bun run build",
		"bun build",
		"pnpm -C apps/web build",
		"pnpm --dir=apps/web run build",
		"npm --prefix apps/web run build",
		"yarn --cwd apps/web build",
		"bun --cwd=apps/web run build",
		"pnpm build --silent",
		"npm run build -s",
		"pnpm exec next build",
		"pnpm exec -- next build",
		"pnpm -C apps/web exec next build",
		"npm exec -- next build",
		"yarn exec next build",
		"pnpm exec next build --no-lint --debug --webpack --turbopack",
	}

	// 1. Bounded worker (readOnly=false) allows build and exec next build.
	for _, cmd := range buildAllowed {
		if reason, blocked := CheckChildShellMutationForRole(cmd, repo, false, surfaces, "gentle-ai-worker", repo); blocked {
			t.Errorf("writer child should allow %q, blocked: %s", cmd, reason)
		}
	}

	// 2. Disjoint scratch gentle-ai-verify allows build and exec next build.
	for _, cmd := range buildAllowed {
		if reason, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); blocked {
			t.Errorf("scratch verifier should allow %q, blocked: %s", cmd, reason)
		}
	}

	// 3. Read-only roles in repo (and gentle-ai-verify in non-scratch / overlapping / empty repoRoot) MUST deny build and next build.
	for _, cmd := range buildAllowed {
		for _, roRole := range []string{"gentle-ai-explore", "review-risk", "gentle-ai-verify", ""} {
			if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, roRole, repo); !blocked {
				t.Errorf("read-only role=%q in repoRoot should block %q", roRole, cmd)
			}
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-worker", scratch); !blocked {
			t.Errorf("readOnly=true worker in scratch should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, "", true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("gentle-ai-verify with empty repoRoot should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, scratch, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("gentle-ai-verify with overlapping repoRoot==scratch should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", os.TempDir()); !blocked {
			t.Errorf("gentle-ai-verify in os.TempDir() root should block %q", cmd)
		}
	}

	// 4. Scratch verifier MUST NOT direct build into repoRoot via -C / --dir / symlink.
	for _, cmd := range []string{
		"pnpm -C " + filepath.Join(repo, "apps", "web") + " build",
		"pnpm -C " + repo + " exec next build",
		"pnpm -C ./repo-link build",
		"pnpm -C ./escape-dir build",
	} {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("scratch verifier should block repo/escaping target %q", cmd)
		}
	}

	// 5. Blocked flags, subcommands, and safety invariants for ALL roles (including writer & scratch verifier).
	alwaysBlocked := []string{
		"npm run build --script-shell=/bin/sh",
		"pnpm build --script-shell=/bin/sh",
		"pnpm build -- --watch",
		"pnpm run build -- --outDir dist",
		"pnpm build --watch",
		"pnpm build extra",
		"bun build src/index.ts --outfile=out.js",
		"pnpm -C ../outside build",
		"pnpm -C ./escape-dir exec next build",
		"pnpm -C ./escape-dir/.. build",
		"bun exec next build",
		"next build",
		"pnpm exec next",
		"pnpm exec next dev",
		"pnpm exec next start",
		"pnpm exec next export",
		"pnpm exec next telemetry",
		"pnpm exec next lint",
		"pnpm exec next info",
		"pnpm exec next build ../outside",
		"pnpm exec next build /tmp/out",
		"pnpm exec next build --profile",
		"pnpm exec next build --experimental-build-mode=compile",
		"pnpm exec next build --outDir=dist",
		"pnpm exec next build --config evil.js",
		"pnpm exec next build --no-lint=false",
		"pnpm exec next build -- --debug",
		"pnpm exec next build $ARG",
		"mktemp -d",
		"tar -xf archive.tar",
		"cp a b",
		"git clone https://example.com/repo.git",
		`node -e "process.exit(1)"`,
		`python3 -c "print(1)"`,
	}
	for _, cmd := range alwaysBlocked {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, false, surfaces, "gentle-ai-worker", repo); !blocked {
			t.Errorf("writer should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("scratch verifier should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-explore", repo); !blocked {
			t.Errorf("read-only explorer should block %q", cmd)
		}
	}
}

func TestChildBackslashSymlinkAndWriterBuildContainment_T5a(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	frontend := filepath.Join(repo, "frontend")
	if err := os.MkdirAll(frontend, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "tsconfig.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "package.json"), []byte(`{"name":"outside"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. POSIX non-leading backslash symlink literally named `a\b` pointing outside repoRoot.
	if os.PathSeparator == '/' {
		if err := os.Symlink(outside, filepath.Join(repo, `a\b`)); err != nil {
			t.Fatal(err)
		}
		surfaces := []string{"frontend/**"}
		backslashBlocked := []string{
			`pnpm --dir 'a\b' build`,
			`pnpm -C 'a\b' exec next build`,
			`pnpm -C 'a\b' exec node --check secret.js`,
			`tsc -p 'a\b/tsconfig.json'`,
			`tsc --noEmit -p 'a\b/tsconfig.json'`,
			`tsc --noEmit --project='a\b/tsconfig.json'`,
			`pnpm exec tsc --noEmit -p 'a\b/tsconfig.json'`,
			`pnpm --dir='a\b' test`,
		}
		for _, cmd := range backslashBlocked {
			if _, blocked := CheckChildShellMutationForRole(cmd, repo, false, surfaces, "gentle-ai-worker", repo); !blocked {
				t.Errorf("writer should block POSIX backslash symlink escape %q", cmd)
			}
			if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-explore", repo); !blocked {
				t.Errorf("read-only child should block POSIX backslash symlink escape %q", cmd)
			}
		}
	}

	// 2. Bounded writer `canRunChildBuild` must require cwd and effectiveDir contained inside repoRoot.
	escapeCwd := filepath.Join(repo, "escape-cwd")
	if err := os.Symlink(outside, escapeCwd); err != nil {
		t.Fatal(err)
	}
	surfaces := []string{"frontend/**"}

	for _, badCwd := range []string{"/outside", outside, escapeCwd, ""} {
		for _, cmd := range []string{"pnpm build", "pnpm run build", "pnpm exec next build", "pnpm -C " + repo + " build"} {
			if _, blocked := CheckChildShellMutationForRole(cmd, repo, false, surfaces, "gentle-ai-worker", badCwd); !blocked {
				t.Errorf("writer with cwd=%q should block %q", badCwd, cmd)
			}
		}
	}

	for _, goodCwd := range []string{repo, frontend} {
		for _, cmd := range []string{"pnpm build", "pnpm run build", "pnpm exec next build"} {
			if reason, blocked := CheckChildShellMutationForRole(cmd, repo, false, surfaces, "gentle-ai-worker", goodCwd); blocked {
				t.Errorf("writer with cwd=%q should allow %q, blocked: %s", goodCwd, cmd, reason)
			}
		}
	}
}

func TestWriterBuildRequiresValidAbsRepoRoot_R1002_R3001(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	surfaces := []string{"apps/web/**"}

	for _, badRepoRoot := range []string{"", "   ", "relative/repo", "."} {
		for _, cmd := range []string{
			"pnpm build",
			"pnpm run build",
			"pnpm exec next build",
			"pnpm -C apps/web build",
			"pnpm -C apps/web exec next build",
		} {
			if _, blocked := CheckChildShellMutationForRole(cmd, badRepoRoot, false, surfaces, "gentle-ai-worker", repo); !blocked {
				t.Errorf("writer build with repoRoot=%q should be DENIED for %q", badRepoRoot, cmd)
			}
		}
	}
}

func TestChildGoAndGitDashCContainment_S1_2(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	scratch := t.TempDir()

	repoBackend := filepath.Join(repo, "backend")
	repoSub := filepath.Join(repo, "sub")
	scratchBackend := filepath.Join(scratch, "backend")
	for _, d := range []string{repoBackend, repoSub, scratchBackend} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(repo, "evil-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-dir", filepath.Join(repo, "dangling-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scratch, "evil-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scratchBackend, "evil-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent-outside-dir", filepath.Join(scratch, "dangling-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(scratch, "repo-link")); err != nil {
		t.Fatal(err)
	}
	if os.PathSeparator == '/' {
		if err := os.Symlink(outside, filepath.Join(repo, `a\b`)); err != nil {
			t.Fatal(err)
		}
	}

	surfaces := []string{"backend/**"}

	goAllowedRepo := []string{
		"go -C backend test ./...",
		"go -C=backend test -v -count=1 ./...",
		"go -C ./backend vet ./...",
		"go -C backend list ./...",
		"go -C " + repoBackend + " test ./...",
	}
	for _, cmd := range goAllowedRepo {
		if reason, blocked := CheckChildShellMutation(cmd, repo, true, nil); blocked {
			t.Errorf("read-only repo child should allow %q, blocked: %s", cmd, reason)
		}
		if reason, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); blocked {
			t.Errorf("writer repo child should allow %q, blocked: %s", cmd, reason)
		}
	}

	if reason, blocked := CheckChildShellMutationForRole("go -C . test ./...", repo, true, nil, "gentle-ai-worker", repoBackend); blocked {
		t.Errorf("subdir cwd inside repo should allow go -C . test ./..., blocked: %s", reason)
	}
	if _, blocked := CheckChildShellMutationForRole("go -C ../sub test ./...", repo, true, nil, "gentle-ai-worker", repoBackend); !blocked {
		t.Errorf("subdir cwd inside repo must block .. segment in go -C ../sub test ./...")
	}

	goBlockedRepo := []string{
		"go -C /etc test ./...",
		"go -C=/etc test ./...",
		"go -C ../../.. test ./...",
		"go -C=../../.. vet ./...",
		"go -C backend/../../outside test ./...",
		"go -C evil-link test ./...",
		"go -C ./evil-link/sub vet ./...",
		"go -C ./evil-link/.. test ./...",
		"go -C dangling-link test ./...",
		"go -C " + outside + " test ./...",
		"go -C a -C b test ./...",
		"go -C=a -C=b test ./...",
		"go -C backend -C sub test ./...",
		"go -C",
		`go -C "" test ./...`,
		"go -C= test ./...",
		"go -C ~/backend test ./...",
		"go -C=~/backend test ./...",
		"go -C -v test ./...",
		`go -C 'a\b' test ./...`,
		"go -C $DIR test ./...",
		"go -C $'backend' test ./...",
		"go -C backend",
		"go -C backend build ./...",
		"go -C backend test -exec=sh ./...",
		"go -C backend test -toolexec sh ./...",
		"go -C backend test -c",
		"go -C backend test -o out.bin ./...",
		"go -C backend test -coverprofile=cov.out ./...",
		"go -C backend test -modfile=evil.mod ./...",
		"GOFLAGS=-exec=sh go -C backend test ./...",
		"go test -C backend ./...",
		"go vet -C backend ./...",
		"cd backend && go test ./...",
		"make",
		"make test",
	}
	for _, cmd := range goBlockedRepo {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("read-only repo child should block %q", cmd)
		}
		if _, blocked := CheckChildShellMutation(cmd, repo, false, surfaces); !blocked {
			t.Errorf("writer repo child should block %q", cmd)
		}
	}

	// Scratch verifier: go -C <subdir> allowed inside scratch, escapes blocked.
	for _, cmd := range []string{
		"go -C backend test ./...",
		"go -C=backend vet ./...",
		"go -C " + scratchBackend + " test ./...",
	} {
		if reason, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); blocked {
			t.Errorf("scratch verifier should allow %q, blocked: %s", cmd, reason)
		}
	}
	for _, cmd := range []string{
		"go -C /etc test ./...",
		"go -C ../../.. test ./...",
		"go -C evil-link test ./...",
		"go -C dangling-link test ./...",
		"go -C a -C b test ./...",
		"go -C",
	} {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("scratch verifier should block %q", cmd)
		}
	}
	if _, blocked := CheckChildShellMutationForRole("go -C backend test ./...", repo, true, nil, "gentle-ai-verify", os.TempDir()); !blocked {
		t.Errorf("scratch verifier at temp root should block relative go -C")
	}

	// git -C containment from scratch verifier and repo child.
	gitAllowedScratch := []string{
		"git -C " + repo + " diff",
		"git -C '" + repo + "' diff",
		"git -C " + repo + " diff --stat",
		"git -C " + repo + " log -n 5",
		"git -C " + repo + " show HEAD",
		"git -C " + repo + " status",
		"git -C " + repo + " -C backend diff",
		"git -C backend status",
	}
	for _, cmd := range gitAllowedScratch {
		if reason, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); blocked {
			t.Errorf("scratch verifier should allow %q, blocked: %s", cmd, reason)
		}
	}
	gitBlockedScratch := []string{
		"git -C /etc status",
		"git -C/etc status",
		"git -Cbackend -C/etc status",
		"git -C backend -C evil-link status",
		`git -C "$GENTLE_ODD_REPO_ROOT" diff`,
		"git -C ../../outside diff",
		"git -C evil-link status",
		"git -C dangling-link diff",
		"git -C repo-link status",
		"git -C ~/repo status",
		`git -C "" status`,
		"git -C",
		"git -C " + repo + " -C /etc diff",
		"git -C " + repo + " push origin main",
	}
	for _, cmd := range gitBlockedScratch {
		if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-verify", scratch); !blocked {
			t.Errorf("scratch verifier should block %q", cmd)
		}
	}

	if reason, blocked := CheckChildShellMutation("git -C backend status", repo, true, nil); blocked {
		t.Errorf("repo child should allow git -C backend status, blocked: %s", reason)
	}
	spacedRepo := filepath.Join(t.TempDir(), "Bob's repo")
	if err := os.MkdirAll(spacedRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	quotedSpacedRepo := "'" + strings.ReplaceAll(spacedRepo, "'", `'\''`) + "'"
	if reason, blocked := CheckChildShellMutationForRole("git -C "+quotedSpacedRepo+" diff", spacedRepo, true, nil, "gentle-ai-verify", scratch); blocked {
		t.Errorf("scratch verifier should allow single-quoted spaced/apostrophe repo path, blocked: %s", reason)
	}
	for _, cmd := range []string{"git -C /etc status", "git -C ../../outside diff", "git -C evil-link status"} {
		if _, blocked := CheckChildShellMutation(cmd, repo, true, nil); !blocked {
			t.Errorf("repo child should block %q", cmd)
		}
	}
}

func TestChildCodegraphExploreAllowlist(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-link")); err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		`codegraph explore "catalog seed"`,
		`codegraph explore "auth*"`,
		`codegraph explore --max-files 5 --no-color "auth"`,
		`codegraph explore --max-files=3 -p . "cart"`,
		`codegraph explore --path=apps/web -- "pricing"`,
		`codegraph explore --path apps/web --color "pricing"`,
		`codegraph explore --help`,
		`codegraph explore -h`,
		`codegraph explore -- "--not-a-flag"`,
		`NO_COLOR=1 codegraph explore "auth"`,
		`codegraph explore "auth" 2>&1`,
	}
	for _, cmd := range allowed {
		t.Run("allowed/explore/"+cmd, func(t *testing.T) {
			if reason, blocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-explore", repo); blocked {
				t.Errorf("gentle-ai-explore should allow %q, blocked: %s", cmd, reason)
			}
		})
	}

	nonExplorerRoles := []string{"gentle-ai-worker", "gentle-ai-verify", "review-risk", "jd-judge-a", ""}
	for _, role := range nonExplorerRoles {
		t.Run("blocked/role/"+role, func(t *testing.T) {
			reason, blocked := CheckChildShellMutationForRole(`codegraph explore "auth"`, repo, true, nil, role, repo)
			if !blocked {
				t.Errorf("role %q must block codegraph explore", role)
			}
			if !strings.Contains(reason, "gentle-ai-explore") {
				t.Errorf("expected deny reason mentioning gentle-ai-explore for role %q, got: %s", role, reason)
			}
		})
		t.Run("blocked/role-chained/"+role, func(t *testing.T) {
			reason, blocked := CheckChildShellMutationForRole(`echo ok && codegraph explore "auth"`, repo, true, nil, role, repo)
			if !blocked {
				t.Errorf("role %q must block chained codegraph explore", role)
			}
			if !strings.Contains(reason, "gentle-ai-explore") {
				t.Errorf("expected role-restriction deny reason mentioning gentle-ai-explore for chained cmd and role %q, got: %s", role, reason)
			}
		})
	}

	for _, writerRole := range []string{"gentle-ai-worker", "jd-fix-agent"} {
		t.Run("blocked/writer-readOnly-false/"+writerRole, func(t *testing.T) {
			reason, blocked := CheckChildShellMutationForRole(`codegraph explore "auth"`, repo, false, []string{"apps/**"}, writerRole, repo)
			if !blocked {
				t.Errorf("writer role %q with readOnly=false must block codegraph explore", writerRole)
			}
			if !strings.Contains(reason, "gentle-ai-explore") {
				t.Errorf("expected role-restriction deny reason for writer role %q, got: %s", writerRole, reason)
			}
		})
	}

	blocked := []string{
		// Path-qualified executables
		`./codegraph explore "auth"`,
		`/opt/homebrew/bin/codegraph explore "auth"`,
		`/tmp/codegraph explore "auth"`,
		// Mutating or non-explore subcommands
		`codegraph`,
		`codegraph index`,
		`codegraph init`,
		`codegraph uninit`,
		`codegraph sync`,
		`codegraph unlock`,
		`codegraph daemon`,
		`codegraph daemons`,
		`codegraph install`,
		`codegraph uninstall`,
		`codegraph telemetry`,
		`codegraph upgrade`,
		`codegraph status`,
		`codegraph query foo`,
		`codegraph --color explore "foo"`,
		// Missing / blank query
		`codegraph explore`,
		`codegraph explore ""`,
		`codegraph explore "   "`,
		`codegraph explore --path=apps/web`,
		// Unknown / malformed flags
		`codegraph explore --evil foo`,
		`codegraph explore -x foo`,
		`codegraph explore --color=always foo`,
		`codegraph explore --no-color=true foo`,
		`codegraph explore -pfoo foo`,
		`codegraph explore -p=apps/web foo`,
		// Invalid --max-files
		`codegraph explore --max-files`,
		`codegraph explore --max-files 0 auth`,
		`codegraph explore --max-files -1 auth`,
		`codegraph explore --max-files abc auth`,
		`codegraph explore --max-files=0 auth`,
		`codegraph explore --max-files=00 auth`,
		`codegraph explore --max-files=+5 auth`,
		`codegraph explore --max-files=9999999999999999999999999999 auth`,
		`codegraph explore --max-files= auth`,
		`codegraph explore --max-files=1.5 auth`,
		`codegraph explore --max-files=1* auth`,
		// Unquoted globs, tildes, and braces in query arguments
		`codegraph explore *`,
		`codegraph explore *.go`,
		`codegraph explore ~/repo`,
		`codegraph explore {a,b}`,
		// Escaping / invalid -p / --path
		`codegraph explore -p`,
		`codegraph explore --path`,
		`codegraph explore --path= auth`,
		`codegraph explore --path /etc auth`,
		`codegraph explore -p ../outside auth`,
		`codegraph explore --path=apps/../../outside auth`,
		`codegraph explore -p escape-link auth`,
		`codegraph explore -p ~/repo auth`,
		`codegraph explore -p apps/* auth`,
		// Dynamic / dollar-quote args
		`codegraph explore "$(id)"`,
		`codegraph explore "$FOO"`,
		"codegraph explore $'foo\\nbar'",
		"codegraph explore \"`id`\"",
		`codegraph explore -- "$(id)"`,
		// Redirects, pipes, chaining, subshells
		`codegraph explore foo > out.txt`,
		`codegraph explore foo | head`,
		`codegraph explore foo && echo ok`,
		`echo ok && codegraph explore foo`,
		`codegraph explore foo; echo ok`,
		`(codegraph explore foo)`,
		`echo "$(codegraph explore foo)"`,
		`! codegraph explore foo`,
	}
	for _, cmd := range blocked {
		t.Run("blocked/explore/"+cmd, func(t *testing.T) {
			if _, isBlocked := CheckChildShellMutationForRole(cmd, repo, true, nil, "gentle-ai-explore", repo); !isBlocked {
				t.Errorf("gentle-ai-explore should block %q", cmd)
			}
		})
	}

	// Path-qualified head must return explicit bare-command-name denial for explorer.
	for _, pqCmd := range []string{
		`./codegraph explore "auth"`,
		`/opt/homebrew/bin/codegraph explore "auth"`,
		`/tmp/codegraph explore "auth"`,
	} {
		reason, isBlocked := CheckChildShellMutationForRole(pqCmd, repo, true, nil, "gentle-ai-explore", repo)
		if !isBlocked {
			t.Errorf("gentle-ai-explore should block %q", pqCmd)
		}
		if !strings.Contains(reason, "bare command name") {
			t.Errorf("expected bare-command-name deny reason for %q, got: %s", pqCmd, reason)
		}
	}

	// Path outside repoRoot must also fail when cwd is a separate temp directory, including bare explore without -p.
	otherTemp := t.TempDir()
	if _, isBlocked := CheckChildShellMutationForRole(`codegraph explore "auth"`, repo, true, nil, "gentle-ai-explore", otherTemp); !isBlocked {
		t.Errorf("gentle-ai-explore should block bare explore when cwd %q is outside repoRoot %q", otherTemp, repo)
	}
	if _, isBlocked := CheckChildShellMutationForRole(`codegraph explore -p . "auth"`, repo, true, nil, "gentle-ai-explore", otherTemp); !isBlocked {
		t.Errorf("gentle-ai-explore should block -p . when cwd %q is outside repoRoot %q", otherTemp, repo)
	}
	if _, isBlocked := CheckChildShellMutationForRole(`codegraph explore -p `+otherTemp+` "auth"`, repo, true, nil, "gentle-ai-explore", otherTemp); !isBlocked {
		t.Errorf("gentle-ai-explore should block absolute -p outside repoRoot %q", repo)
	}

	// In-repo subdirectory cwd is allowed for bare explore, and valid absolute -p <repoRoot>/apps/web is allowed even from out-of-repo cwd.
	inRepoSub := filepath.Join(repo, "apps", "web")
	if reason, isBlocked := CheckChildShellMutationForRole(`codegraph explore "auth"`, repo, true, nil, "gentle-ai-explore", inRepoSub); isBlocked {
		t.Errorf("gentle-ai-explore should allow bare explore from in-repo subdir %q, blocked: %s", inRepoSub, reason)
	}
	if reason, isBlocked := CheckChildShellMutationForRole(`codegraph explore -p `+inRepoSub+` "auth"`, repo, true, nil, "gentle-ai-explore", otherTemp); isBlocked {
		t.Errorf("gentle-ai-explore should allow valid absolute in-repo -p %q, blocked: %s", inRepoSub, reason)
	}
}

func TestWriterMkdirAndCp(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	repo := t.TempDir()
	outside := t.TempDir()
	tmpSrc := t.TempDir()

	// Repo structure
	assetsDir := filepath.Join(repo, "assets")
	productsDir := filepath.Join(repo, "apps", "web", "public", "images", "products")
	apiDir := filepath.Join(repo, "apps", "api")
	secretsDir := filepath.Join(repo, "secrets")
	for _, d := range []string{assetsDir, productsDir, apiDir, secretsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func(p, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	repoAsset := filepath.Join(assetsDir, "a.jpg")
	writeFile(repoAsset, "jpg")
	writeFile(filepath.Join(repo, ".env"), "SECRET=1")
	writeFile(filepath.Join(secretsDir, "api.txt"), "secret")
	existingProductFile := filepath.Join(productsDir, "existing.jpg")
	writeFile(existingProductFile, "old")

	// Temp sources
	tmpHero := filepath.Join(tmpSrc, "hero.jpg")
	tmpA := filepath.Join(tmpSrc, "a.jpg")
	tmpB := filepath.Join(tmpSrc, "b.jpg")
	tmpDir := filepath.Join(tmpSrc, "somedir")
	tmpEnv := filepath.Join(tmpSrc, ".env")
	writeFile(tmpHero, "hero")
	writeFile(tmpA, "a")
	writeFile(tmpB, "b")
	writeFile(tmpEnv, "SECRET=2")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmpLinkOutside := filepath.Join(tmpSrc, "escape.jpg")
	if err := os.Symlink(filepath.Join(outside, "evil.jpg"), tmpLinkOutside); err != nil {
		t.Fatal(err)
	}
	writeFile(filepath.Join(outside, "evil.jpg"), "evil")
	tmpLinkDirEscape := filepath.Join(tmpSrc, "dir-escape")
	if err := os.Symlink("/etc", tmpLinkDirEscape); err != nil {
		t.Fatal(err)
	}
	tmpLinkInternal := filepath.Join(tmpSrc, "internal-link.jpg")
	if err := os.Symlink(tmpHero, tmpLinkInternal); err != nil {
		t.Fatal(err)
	}

	// Fake HOME sources (allowed brain scratch/.user_uploaded vs blocked sensitive/arbitrary HOME)
	brainScratch := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "brain", "conv-123", "scratch")
	brainUploaded := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "brain", "conv-123", ".user_uploaded")
	brainSys := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "brain", "conv-123", ".system_generated", "logs")
	convDB := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "conversations", "abc.db")
	sshKey := filepath.Join(fakeHome, ".ssh", "id_rsa")
	docSecret := "/opt/arbitrary-user/Documents/secret.txt"

	brainScratchFile := filepath.Join(brainScratch, "a.jpg")
	brainUploadedFile := filepath.Join(brainUploaded, "b.png")
	brainSysFile := filepath.Join(brainSys, "t.jsonl")
	writeFile(brainScratchFile, "brain-a")
	writeFile(brainUploadedFile, "brain-b")
	writeFile(brainSysFile, "sys")
	writeFile(convDB, "db")
	writeFile(sshKey, "key")
	brainEscapeDir := filepath.Join(brainScratch, "escape-dir")
	if err := os.Symlink(filepath.Join(fakeHome, ".ssh"), brainEscapeDir); err != nil {
		t.Fatal(err)
	}
	brainLinkFile := filepath.Join(brainScratch, "link.jpg")
	if err := os.Symlink(brainScratchFile, brainLinkFile); err != nil {
		t.Fatal(err)
	}

	// Symlinks inside repo escaping surface or repo
	destLinkToOutside := filepath.Join(productsDir, "escape-out")
	if err := os.Symlink(outside, destLinkToOutside); err != nil {
		t.Fatal(err)
	}
	destLinkToAPI := filepath.Join(productsDir, "escape-api")
	if err := os.Symlink(apiDir, destLinkToAPI); err != nil {
		t.Fatal(err)
	}

	surfaces := []string{"apps/web/public/images/products/**"}
	singleFileSurfaces := []string{"apps/web/public/images/products/hero.jpg"}

	allowed := []struct {
		name     string
		cmd      string
		role     string
		surfaces []string
	}{
		{"mkdir -p exact dir", "mkdir -p apps/web/public/images/products", "gentle-ai-worker", surfaces},
		{"mkdir --parents subdir", "mkdir --parents apps/web/public/images/products/sub/deep", "jd-fix-agent", surfaces},
		{"mkdir bare without flags", "mkdir apps/web/public/images/products/sub", "", surfaces},
		{"mkdir strict parent of glob", "mkdir -p apps/web/public/images", "gentle-ai-worker", surfaces},
		{"mkdir strict parent of single file", "mkdir -p apps/web/public/images/products", "gentle-ai-worker", singleFileSurfaces},
		{"cp tmp single file", "cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp with -- separator", "cp -- " + tmpHero + " apps/web/public/images/products/hero.jpg", "jd-fix-agent", surfaces},
		{"cp tmp multiple to trailing slash dir", "cp " + tmpA + " " + tmpB + " apps/web/public/images/products/", "", surfaces},
		{"cp tmp multiple to existing dir", "cp " + tmpA + " " + tmpB + " apps/web/public/images/products", "gentle-ai-worker", surfaces},
		{"cp brain scratch file", "cp " + brainScratchFile + " apps/web/public/images/products/a.jpg", "gentle-ai-worker", surfaces},
		{"cp brain user uploaded file", "cp " + brainUploadedFile + " apps/web/public/images/products/b.png", "gentle-ai-worker", surfaces},
		{"cp repo absolute asset", "cp " + repoAsset + " apps/web/public/images/products/a.jpg", "gentle-ai-worker", surfaces},
		{"cp repo relative asset", "cp assets/a.jpg apps/web/public/images/products/a.jpg", "gentle-ai-worker", surfaces},
		{"cp abs dest inside surface", "cp " + tmpHero + " " + filepath.Join(productsDir, "hero.jpg"), "gentle-ai-worker", surfaces},
		{"cp single file to single-file surface", "cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", singleFileSurfaces},
		{"compound mkdir and cp", "mkdir -p apps/web/public/images/products && cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if reason, blocked := CheckChildShellMutationForRole(tc.cmd, repo, false, tc.surfaces, tc.role, repo); blocked {
				t.Errorf("expected allowed for role=%q cmd=%q, got blocked: %s", tc.role, tc.cmd, reason)
			}
		})
	}

	blockedWriter := []struct {
		name     string
		cmd      string
		role     string
		surfaces []string
	}{
		{"cp dest outside surface", "cp " + tmpHero + " apps/api/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp dest dotdot escape", "cp " + tmpHero + " ../outside.jpg", "gentle-ai-worker", surfaces},
		{"cp dest abs outside repo", "cp " + tmpHero + " " + filepath.Join(outside, "hero.jpg"), "gentle-ai-worker", surfaces},
		{"cp multi dest outside surface", "cp " + tmpA + " " + tmpB + " apps/api/", "gentle-ai-worker", surfaces},
		{"cp multi dest existing regular file", "cp " + tmpA + " " + tmpB + " " + existingProductFile, "gentle-ai-worker", surfaces},
		{"cp dest symlink outside repo", "cp " + tmpHero + " apps/web/public/images/products/escape-out/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp dest symlink outside surface", "cp " + tmpHero + " apps/web/public/images/products/escape-api/hero.jpg", "gentle-ai-worker", surfaces},
		{"mkdir outside surface", "mkdir -p apps/api/other", "gentle-ai-worker", surfaces},
		{"mkdir sibling prefix", "mkdir -p apps/web/public/images/products-evil", "gentle-ai-worker", surfaces},
		{"mkdir unrelated sibling", "mkdir -p apps/web/public/images/other", "gentle-ai-worker", surfaces},
		{"mkdir repo root dot", "mkdir -p .", "gentle-ai-worker", surfaces},
		{"mkdir dotdot escape", "mkdir -p ../outside", "gentle-ai-worker", surfaces},
		{"mkdir child of single-file surface", "mkdir -p apps/web/public/images/products/other", "gentle-ai-worker", singleFileSurfaces},
		{"mkdir via symlink outside repo", "mkdir -p apps/web/public/images/products/escape-out/sub", "gentle-ai-worker", surfaces},
		{"mkdir via symlink outside surface", "mkdir -p apps/web/public/images/products/escape-api/sub", "gentle-ai-worker", surfaces},
		{"mkdir disallowed -m flag", "mkdir -m 755 apps/web/public/images/products/sub", "gentle-ai-worker", surfaces},
		{"mkdir disallowed -v flag", "mkdir -v apps/web/public/images/products/sub", "gentle-ai-worker", surfaces},
		{"mkdir bare", "mkdir", "gentle-ai-worker", surfaces},
		{"mkdir flags only", "mkdir -p", "gentle-ai-worker", surfaces},
		{"cp -r", "cp -r " + tmpDir + " apps/web/public/images/products/", "gentle-ai-worker", surfaces},
		{"cp -R", "cp -R " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp -a", "cp -a " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp -s", "cp -s " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp -l", "cp -l " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp -L", "cp -L " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp -P", "cp -P " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp -H", "cp -H " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp -p", "cp -p " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp --recursive", "cp --recursive " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp --symbolic-link", "cp --symbolic-link " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp --link", "cp --link " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"cp --parents", "cp --parents " + tmpHero + " apps/web/public/images/products/", "gentle-ai-worker", surfaces},
		{"cp -t", "cp -t apps/web/public/images/products " + tmpHero, "gentle-ai-worker", surfaces},
		{"cp --target-directory", "cp --target-directory=apps/web/public/images/products " + tmpHero, "gentle-ai-worker", surfaces},
		{"cp bare", "cp", "gentle-ai-worker", surfaces},
		{"cp single arg", "cp " + tmpHero, "gentle-ai-worker", surfaces},
		{"cp glob src", "cp " + tmpSrc + "/*.jpg apps/web/public/images/products/", "gentle-ai-worker", surfaces},
		{"cp tilde src", "cp ~/x.jpg apps/web/public/images/products/x.jpg", "gentle-ai-worker", surfaces},
		{"cp quoted tilde src", `cp "~/x.jpg" apps/web/public/images/products/x.jpg`, "gentle-ai-worker", surfaces},
		{"cp dynamic src", "cp $(echo x) apps/web/public/images/products/x.jpg", "gentle-ai-worker", surfaces},
		{"cp brace src", "cp " + tmpSrc + "/{a,b}.jpg apps/web/public/images/products/", "gentle-ai-worker", surfaces},
		{"mkdir brace", "mkdir -p apps/web/public/images/{a,b}", "gentle-ai-worker", surfaces},
		{"mkdir dynamic", "mkdir -p $TARGET_DIR", "gentle-ai-worker", surfaces},
		{"cp /etc/passwd", "cp /etc/passwd apps/web/public/images/products/p", "gentle-ai-worker", surfaces},
		{"cp ~/.ssh/id_rsa", "cp ~/.ssh/id_rsa apps/web/public/images/products/k", "gentle-ai-worker", surfaces},
		{"cp fakeHome .ssh/id_rsa", "cp " + sshKey + " apps/web/public/images/products/k", "gentle-ai-worker", surfaces},
		{"cp arbitrary HOME doc", "cp " + docSecret + " apps/web/public/images/products/doc.txt", "gentle-ai-worker", surfaces},
		{"cp conversations db", "cp " + convDB + " apps/web/public/images/products/abc.db", "gentle-ai-worker", surfaces},
		{"cp brain system_generated", "cp " + brainSysFile + " apps/web/public/images/products/t.jsonl", "gentle-ai-worker", surfaces},
		{"cp brain symlink dir escape", "cp " + filepath.Join(brainEscapeDir, "id_rsa") + " apps/web/public/images/products/k", "gentle-ai-worker", surfaces},
		{"cp brain symlink leaf", "cp " + brainLinkFile + " apps/web/public/images/products/link.jpg", "gentle-ai-worker", surfaces},
		{"cp tmp .env", "cp " + tmpEnv + " apps/web/public/images/products/env", "gentle-ai-worker", surfaces},
		{"cp repo .env", "cp " + filepath.Join(repo, ".env") + " apps/web/public/images/products/env", "gentle-ai-worker", surfaces},
		{"cp repo secrets", "cp " + filepath.Join(secretsDir, "api.txt") + " apps/web/public/images/products/api.txt", "gentle-ai-worker", surfaces},
		{"cp symlink leaf outside", "cp " + tmpLinkOutside + " apps/web/public/images/products/evil.jpg", "gentle-ai-worker", surfaces},
		{"cp symlink leaf internal", "cp " + tmpLinkInternal + " apps/web/public/images/products/internal.jpg", "gentle-ai-worker", surfaces},
		{"cp parent symlink escape", "cp " + filepath.Join(tmpLinkDirEscape, "passwd") + " apps/web/public/images/products/passwd", "gentle-ai-worker", surfaces},
		{"cp directory source", "cp " + tmpDir + " apps/web/public/images/products/", "gentle-ai-worker", surfaces},
		{"path-qualified ./cp", "./cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"path-qualified /bin/cp", "/bin/cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", surfaces},
		{"path-qualified ./mkdir", "./mkdir -p apps/web/public/images/products", "gentle-ai-worker", surfaces},
		{"path-qualified /bin/mkdir", "/bin/mkdir -p apps/web/public/images/products", "gentle-ai-worker", surfaces},
		{"empty surfaces cp", "cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-worker", nil},
		{"empty surfaces mkdir", "mkdir -p apps/web/public/images/products", "gentle-ai-worker", []string{}},
		{"invalid surface dot", "mkdir -p apps/web/public/images/products", "gentle-ai-worker", []string{"."}},
		{"unknown role", "cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "other-role", surfaces},
		{"explicit read-only role verify with readOnly=false", "cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "gentle-ai-verify", surfaces},
		{"explicit read-only role explore with readOnly=false", "mkdir -p apps/web/public/images/products", "gentle-ai-explore", surfaces},
		{"explicit read-only role review with readOnly=false", "cp " + tmpHero + " apps/web/public/images/products/hero.jpg", "review-risk", surfaces},
		{"explicit read-only role judge with readOnly=false", "mkdir -p apps/web/public/images/products", "jd-judge-a", surfaces},
	}
	for _, tc := range blockedWriter {
		t.Run("blocked/"+tc.name, func(t *testing.T) {
			if _, blocked := CheckChildShellMutationForRole(tc.cmd, repo, false, tc.surfaces, tc.role, repo); !blocked {
				t.Errorf("expected blocked for role=%q cmd=%q", tc.role, tc.cmd)
			}
		})
	}

	readOnlyRoles := []string{"gentle-ai-verify", "gentle-ai-explore", "review-risk", "review-readability", "jd-judge-a", "jd-judge-b", "gentle-ai-worker", ""}
	for _, role := range readOnlyRoles {
		for _, cmd := range []string{
			"mkdir -p apps/web/public/images/products",
			"cp " + tmpHero + " apps/web/public/images/products/hero.jpg",
		} {
			t.Run("readonly/"+role+"/"+cmd, func(t *testing.T) {
				if _, blocked := CheckChildShellMutationForRole(cmd, repo, true, surfaces, role, repo); !blocked {
					t.Errorf("readOnly=true must ALWAYS block role=%q cmd=%q", role, cmd)
				}
			})
		}
	}

	// Verify brain scratch helper independently of tempDescendant (fakeHome is under t.TempDir()).
	if !isBrainScratchDescendant(brainScratchFile) {
		t.Errorf("expected brain scratch file to pass isBrainScratchDescendant: %s", brainScratchFile)
	}
	if !isBrainScratchDescendant(brainUploadedFile) {
		t.Errorf("expected brain .user_uploaded file to pass isBrainScratchDescendant: %s", brainUploadedFile)
	}
	for _, denied := range []string{brainScratch, brainSysFile, convDB, sshKey} {
		if isBrainScratchDescendant(denied) {
			t.Errorf("expected path to fail isBrainScratchDescendant: %s", denied)
		}
	}
}
