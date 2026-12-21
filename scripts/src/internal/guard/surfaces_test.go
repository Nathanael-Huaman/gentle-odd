package guard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBracketedRouteSurfacesMatch(t *testing.T) {
	cases := []struct {
		name    string
		surface string
		relPath string
		want    bool
	}{
		// Exact Next.js / SvelteKit dynamic route files
		{"catch-all exact route.ts", "apps/web/src/app/api/v1/[...path]/route.ts", "apps/web/src/app/api/v1/[...path]/route.ts", true},
		{"locale exact page.tsx", "apps/web/src/app/[locale]/page.tsx", "apps/web/src/app/[locale]/page.tsx", true},
		{"pages dynamic file exact", "pages/posts/[id].tsx", "pages/posts/[id].tsx", true},
		{"optional catch-all exact", "apps/web/src/app/[[...slug]]/page.tsx", "apps/web/src/app/[[...slug]]/page.tsx", true},
		{"optional catch-all file ext exact", "pages/docs/[[...slug]].tsx", "pages/docs/[[...slug]].tsx", true},
		{"sveltekit param matcher exact", "src/routes/[lang=locale]/+page.svelte", "src/routes/[lang=locale]/+page.svelte", true},
		{"hyphenated route segment exact", "apps/web/src/app/[user-id]/page.tsx", "apps/web/src/app/[user-id]/page.tsx", true},
		{"nested dynamic route segments exact", "apps/web/src/app/[locale]/[slug]/route.ts", "apps/web/src/app/[locale]/[slug]/route.ts", true},

		// Literal bracketed directory prefixes (with and without trailing slash)
		{"dir prefix with slash matches child", "apps/web/src/app/[...slug]/", "apps/web/src/app/[...slug]/page.tsx", true},
		{"dir prefix with slash matches nested", "apps/web/src/app/[...slug]/", "apps/web/src/app/[...slug]/a/b/page.tsx", true},
		{"dir prefix with slash matches dir itself", "apps/web/src/app/[...slug]/", "apps/web/src/app/[...slug]", true},
		{"dir prefix without slash matches child", "apps/web/src/app/[...slug]", "apps/web/src/app/[...slug]/page.tsx", true},
		{"dir prefix without slash matches exact", "apps/web/src/app/[...slug]", "apps/web/src/app/[...slug]", true},
		{"dir prefix without slash rejects sibling prefix", "apps/web/src/app/[...slug]", "apps/web/src/app/[...slug]-other/page.tsx", false},
		{"char class glob does not match literal dir prefix", "src/[a-z]", "src/[a-z]/foo.go", false},
		{"char class digit glob does not match literal dir prefix", "src/[0-9]", "src/[0-9]/foo.go", false},
		{"char class negated glob does not match literal dir prefix", "src/[^0-9]", "src/[^0-9]/foo.go", false},
		{"char class glob still matches exact literal", "src/[a-z]", "src/[a-z]", true},

		// Double-star and single-star globs with literal bracketed segments
		{"doublestar matches direct child", "apps/web/src/app/[...path]/**", "apps/web/src/app/[...path]/route.ts", true},
		{"doublestar matches nested child", "apps/web/src/app/[...path]/**", "apps/web/src/app/[...path]/sub/deep/route.ts", true},
		{"doublestar matches optional catch-all child", "apps/web/src/app/[[...slug]]/**", "apps/web/src/app/[[...slug]]/page.tsx", true},
		{"single star after bracketed dir", "apps/web/src/app/api/v1/[...path]/*.ts", "apps/web/src/app/api/v1/[...path]/route.ts", true},
		{"single star does not cross slash", "apps/web/src/app/api/v1/[...path]/*.ts", "apps/web/src/app/api/v1/[...path]/sub/route.ts", false},
		{"question mark after bracketed dir", "apps/web/src/app/[id]/f?.ts", "apps/web/src/app/[id]/fa.ts", true},
		{"question mark mismatch after bracketed dir", "apps/web/src/app/[id]/f?.ts", "apps/web/src/app/[id]/fab.ts", false},

		// Fail-closed: bracketed route segments must NOT match single characters via path.Match
		{"catch-all rejects single char p", "apps/web/src/app/api/v1/[...path]/route.ts", "apps/web/src/app/api/v1/p/route.ts", false},
		{"locale rejects single char l", "apps/web/src/app/[locale]/page.tsx", "apps/web/src/app/l/page.tsx", false},
		{"dynamic file rejects single char i", "pages/posts/[id].tsx", "pages/posts/i.tsx", false},
		{"doublestar catch-all rejects single char p", "apps/web/src/app/[...path]/**", "apps/web/src/app/p/route.ts", false},
		{"optional catch-all rejects single char s", "apps/web/src/app/[[...slug]]/page.tsx", "apps/web/src/app/s/page.tsx", false},
		{"hyphenated route rejects char in range", "apps/web/src/app/[org-id]/page.tsx", "apps/web/src/app/h/page.tsx", false},
		{"param matcher rejects single char l", "src/routes/[lang=locale]/+page.svelte", "src/routes/l/+page.svelte", false},
		{"out-of-surface sibling route rejected", "apps/web/src/app/[locale]/page.tsx", "apps/web/src/app/[slug]/page.tsx", false},
		{"unclosed bracket matches literal only", "apps/web/src/file[unclosed.ts", "apps/web/src/file[unclosed.ts", true},
		{"unclosed bracket rejects other", "apps/web/src/file[unclosed.ts", "apps/web/src/filex.ts", false},

		// Genuine globs and character classes remain working
		{"char class range matches digit", "src/file_[0-9].go", "src/file_1.go", true},
		{"char class range rejects letter", "src/file_[0-9].go", "src/file_a.go", false},
		{"char class dir range matches lower", "src/[a-z]/file.go", "src/m/file.go", true},
		{"char class dir range rejects digit", "src/[a-z]/file.go", "src/1/file.go", false},
		{"char class multi-range matches hex", "src/[0-9a-f]/file.go", "src/c/file.go", true},
		{"char class multi-range rejects g", "src/[0-9a-f]/file.go", "src/g/file.go", false},
		{"char class negated matches non-digit", "src/[^0-9]/file.go", "src/a/file.go", true},
		{"char class negated rejects digit", "src/[^0-9]/file.go", "src/5/file.go", false},
		{"char class embedded set matches a", "src/file_[ab].go", "src/file_a.go", true},
		{"char class embedded set rejects c", "src/file_[ab].go", "src/file_c.go", false},
		{"plain wildcard star", "src/*.go", "src/main.go", true},
		{"plain wildcard doublestar", "src/auth/**", "src/auth/sub/login.go", true},
		{"exact file still matches", "src/auth/login.go", "src/auth/login.go", true},
		{"exact file rejects sibling", "src/auth/login.go", "src/auth/logout.go", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MatchesSurface(tc.relPath, tc.surface); got != tc.want {
				t.Errorf("MatchesSurface(%q, %q) = %v, want %v", tc.relPath, tc.surface, got, tc.want)
			}
		})
	}
}

func TestBracketedRouteSurfacesOverlap(t *testing.T) {
	cases := []struct {
		name string
		a, b []string
		want bool
	}{
		{"disjoint files under [id]", []string{"apps/web/[id]/a.ts"}, []string{"apps/web/[id]/b.ts"}, false},
		{"disjoint files under [...path]", []string{"apps/web/[...path]/route.ts"}, []string{"apps/web/[...path]/helper.ts"}, false},
		{"disjoint dynamic route dirs", []string{"apps/web/[id]/a.ts"}, []string{"apps/web/[slug]/b.ts"}, false},
		{"disjoint dynamic dir prefixes", []string{"apps/web/[...path]/"}, []string{"apps/web/[...slug]/"}, false},
		{"dynamic route vs single-char dir", []string{"apps/web/[id]/a.ts"}, []string{"apps/web/i/a.ts"}, false},
		{"identical file under [id]", []string{"apps/web/[id]/a.ts"}, []string{"apps/web/[id]/a.ts"}, true},
		{"file vs dir prefix with slash under [id]", []string{"apps/web/[id]/a.ts"}, []string{"apps/web/[id]/"}, true},
		{"file vs dir prefix without slash under [...path]", []string{"apps/web/[...path]"}, []string{"apps/web/[...path]/route.ts"}, true},
		{"file vs doublestar under [id]", []string{"apps/web/[id]/a.ts"}, []string{"apps/web/[id]/**"}, true},
		{"file vs single-star under [id]", []string{"apps/web/[id]/a.ts"}, []string{"apps/web/[id]/*.ts"}, true},
		{"file vs doublestar under [...path]", []string{"apps/web/[...path]/route.ts"}, []string{"apps/web/[...path]/**"}, true},
		{"char class glob vs matching file", []string{"src/file_[0-9].go"}, []string{"src/file_1.go"}, true},
		{"char class glob vs char class glob", []string{"src/file_[0-9].go"}, []string{"src/file_[1-5].go"}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := SurfacesOverlap(tc.a, tc.b)
			if got != tc.want {
				t.Errorf("SurfacesOverlap(%v, %v) = (%v, %q), want %v", tc.a, tc.b, got, reason, tc.want)
			}
		})
	}
}

func TestBracketedRouteValidationAndSecurityInvariants(t *testing.T) {
	// Root-level globs including character-class globs must remain rejected.
	for _, bad := range []string{
		"[a-z]/foo.go",
		"[0-9]/foo.go",
		"[...path]/route.ts",
		"[[...slug]]/page.tsx",
		"*/foo.go",
		"?/foo.go",
		".",
		"../outside",
		"/etc/passwd",
		"apps/web/../../../escape.ts",
	} {
		if _, err := ValidateSurfaces([]string{bad}); err == nil {
			t.Errorf("expected ValidateSurfaces(%q) to fail closed, got nil error", bad)
		}
	}

	// Non-root literal bracketed route surfaces validate cleanly and enforce IsPathAllowed + symlink escapes.
	repo := t.TempDir()
	outside := t.TempDir()
	routeDir := filepath.Join(repo, "apps", "web", "src", "app", "api", "v1", "[...path]")
	if err := os.MkdirAll(routeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	surfaces, err := ValidateSurfaces([]string{
		"apps/web/src/app/api/v1/[...path]/route.ts",
		"apps/web/src/app/[locale]/page.tsx",
	})
	if err != nil {
		t.Fatalf("unexpected error validating bracketed surfaces: %v", err)
	}

	// Allowed exact bracketed path
	if ok, _, err := IsPathAllowed(repo, filepath.Join(routeDir, "route.ts"), surfaces); err != nil || !ok {
		t.Errorf("expected [...path]/route.ts allowed, got ok=%v err=%v", ok, err)
	}
	// Denied single-character substitute path
	if ok, _, err := IsPathAllowed(repo, filepath.Join(repo, "apps", "web", "src", "app", "api", "v1", "p", "route.ts"), surfaces); err != nil || ok {
		t.Errorf("expected single-char v1/p/route.ts denied, got ok=%v err=%v", ok, err)
	}
	// Denied sibling file inside same bracketed dir
	if ok, _, err := IsPathAllowed(repo, filepath.Join(routeDir, "other.ts"), surfaces); err != nil || ok {
		t.Errorf("expected [...path]/other.ts denied, got ok=%v err=%v", ok, err)
	}
	// Denied traversal
	if ok, _, err := IsPathAllowed(repo, filepath.Join(routeDir, "..", "..", "secret.ts"), surfaces); err != nil || ok {
		t.Errorf("expected traversal out of [...path] denied, got ok=%v err=%v", ok, err)
	}
	// Denied symlink escape outside repo
	escapeLink := filepath.Join(routeDir, "escape.ts")
	if err := os.Symlink(filepath.Join(outside, "pwn.ts"), escapeLink); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := IsPathAllowed(repo, escapeLink, surfaces); err == nil || ok {
		t.Errorf("expected symlink escape out of [...path] denied, got ok=%v err=%v", ok, err)
	}
}
