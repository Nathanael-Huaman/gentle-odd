package design

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDetectDesignSourcesAndStaleness(t *testing.T) {
	repoRoot := t.TempDir()
	designRoot := filepath.Join(repoRoot, "design")
	if err := os.MkdirAll(designRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	mustWrite := func(rel, content string) string {
		p := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	pTw := mustWrite("tailwind.config.ts", "export default {}")
	pCss := mustWrite("src/styles/app.css", "/* @theme ignored */\n:root {\n  --color-bg: #fff;\n}")
	pTok := mustWrite("src/design-tokens.json", `{"bg":"#fff"}`)
	pTheme := mustWrite("src/theme.ts", "export const theme = { colors: { bg: '#fff' } };")

	// Should be skipped:
	mustWrite("src/auth/token.ts", "export const token = 'abc'")
	mustWrite("src/design-tokens.test.ts", "test('ok', () => {})")
	mustWrite("node_modules/pkg/tokens.json", "{}")
	mustWrite("dist/tokens.css", ":root { --x: 1; }")
	mustWrite("vendor/pkg/tokens.css", ":root { --x: 1; }")
	mustWrite(".git/tokens.json", "{}")
	mustWrite("design/tokens.css", ":root { --x: 1; }")

	// Symlink directory should not be followed
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "tokens.json"), []byte("{}"), 0o644)
	_ = os.Symlink(outside, filepath.Join(repoRoot, "linked"))

	// Without system.md
	res, err := DetectDesignSources(repoRoot, designRoot)
	if err != nil {
		t.Fatalf("DetectDesignSources failed: %v", err)
	}
	if res.SystemExists || len(res.StaleSources) != 0 {
		t.Fatalf("expected SystemExists=false, got %+v", res)
	}
	want := []string{
		"src/design-tokens.json",
		"src/styles/app.css",
		"src/theme.ts",
		"tailwind.config.ts",
	}
	if len(res.Sources) != len(want) {
		t.Fatalf("got sources %v, want %v", res.Sources, want)
	}
	for i := range want {
		if res.Sources[i] != want[i] {
			t.Errorf("sources[%d] = %q, want %q", i, res.Sources[i], want[i])
		}
	}

	// Create system.md and make two sources newer
	sysPath := filepath.Join(designRoot, "system.md")
	if err := os.WriteFile(sysPath, []byte("# Design System\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(sysPath, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(pTw, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(pTok, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(pCss, now.Add(-1*time.Hour), now.Add(-1*time.Hour))
	_ = os.Chtimes(pTheme, now.Add(-1*time.Hour), now.Add(-1*time.Hour))

	res, err = DetectDesignSources(repoRoot, designRoot)
	if err != nil {
		t.Fatalf("DetectDesignSources with system.md failed: %v", err)
	}
	if !res.SystemExists || len(res.StaleSources) != 2 || res.StaleSources[0] != "src/styles/app.css" || res.StaleSources[1] != "src/theme.ts" {
		t.Fatalf("unexpected stale sources: %+v", res)
	}
}
