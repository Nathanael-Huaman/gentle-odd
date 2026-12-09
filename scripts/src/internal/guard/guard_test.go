package guard

import (
	"os"
	"path/filepath"
	"testing"
)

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
