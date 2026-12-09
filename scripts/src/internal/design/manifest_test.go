package design

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadDesignManifest(t *testing.T) {
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")
	slugDir := filepath.Join(designRoot, "cards")
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatal(err)
	}

	validJSON := `{
		"title": "  Card Directions  ",
		"brief": "  Explore compact card layouts  ",
		"feature": "odd/tasks/card-studio.md",
		"artboards": [
			{"file": "01-compact.html", "title": "Compact", "tradeoff": "Dense", "width": 1280, "height": 800},
			{"file": "sub/02-airy.html", "width": 390, "height": 844}
		]
	}`
	if err := os.WriteFile(filepath.Join(slugDir, "design.json"), []byte(validJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := ReadDesignManifest(designRoot, "cards")
	if err != nil {
		t.Fatalf("ReadDesignManifest failed: %v", err)
	}
	if m.Slug != "cards" || m.Title != "Card Directions" || m.Brief != "Explore compact card layouts" {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	if m.Feature != "odd/tasks/card-studio.md" || len(m.Warnings) != 0 {
		t.Fatalf("unexpected feature/warnings: feature=%q warnings=%v", m.Feature, m.Warnings)
	}
	if len(m.Artboards) != 2 || m.Artboards[1].Title != "sub/02-airy.html" {
		t.Fatalf("unexpected artboards: %+v", m.Artboards)
	}
}

func TestReadDesignManifestValidation(t *testing.T) {
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")

	writeManifest := func(slug, content string) {
		dir := filepath.Join(designRoot, slug)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "design.json"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Invalid feature produces warning, does not fail
	writeManifest("warn-feature", `{"feature": "../evil.md", "artboards": [{"file":"01.html","width":800,"height":600}]}`)
	m, err := ReadDesignManifest(designRoot, "warn-feature")
	if err != nil {
		t.Fatalf("expected valid manifest with warning, got %v", err)
	}
	if m.Feature != "" || len(m.Warnings) != 1 {
		t.Fatalf("expected empty feature + 1 warning, got feature=%q warnings=%v", m.Feature, m.Warnings)
	}

	// Duplicate artboard files rejected
	writeManifest("dup-files", `{"artboards":[{"file":"01.html","width":800,"height":600},{"file":"01.html","width":900,"height":600}]}`)
	if _, err := ReadDesignManifest(designRoot, "dup-files"); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for duplicate files, got %v", err)
	}

	// Non-html file rejected
	writeManifest("bad-ext", `{"artboards":[{"file":"01.svg","width":800,"height":600}]}`)
	if _, err := ReadDesignManifest(designRoot, "bad-ext"); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for non-html file, got %v", err)
	}

	// Width/height out of bounds or non-integer rejected
	writeManifest("bad-size", `{"artboards":[{"file":"01.html","width":20001,"height":600}]}`)
	if _, err := ReadDesignManifest(designRoot, "bad-size"); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for oversized width, got %v", err)
	}
	writeManifest("float-size", `{"artboards":[{"file":"01.html","width":100.5,"height":600}]}`)
	if _, err := ReadDesignManifest(designRoot, "float-size"); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for float width, got %v", err)
	}

	// > 64 artboards rejected
	var b strings.Builder
	b.WriteString(`{"artboards":[`)
	for i := 0; i < 65; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"file":"b` + string(rune('a'+i/26)) + string(rune('a'+i%26)) + `.html","width":100,"height":100}`)
	}
	b.WriteString(`]}`)
	writeManifest("too-many", b.String())
	if _, err := ReadDesignManifest(designRoot, "too-many"); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for >64 artboards, got %v", err)
	}

	// > 256 KB manifest rejected
	writeManifest("too-big", `{"brief":"`+strings.Repeat("a", MaxManifestBytes+10)+`","artboards":[]}`)
	if _, err := ReadDesignManifest(designRoot, "too-big"); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for >256KB manifest, got %v", err)
	}
}

func TestListDesigns(t *testing.T) {
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")

	// Missing root returns empty list without error
	list, err := ListDesigns(designRoot)
	if err != nil || len(list) != 0 {
		t.Fatalf("expected empty list for missing root, got %v, %v", list, err)
	}

	olderDir := filepath.Join(designRoot, "alpha")
	newerDir := filepath.Join(designRoot, "beta")
	brokenDir := filepath.Join(designRoot, "gamma")
	ignoredDir := filepath.Join(designRoot, ".hidden")
	for _, d := range []string{olderDir, newerDir, brokenDir, ignoredDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pAlpha := filepath.Join(olderDir, "design.json")
	pBeta := filepath.Join(newerDir, "design.json")
	pGamma := filepath.Join(brokenDir, "design.json")
	pIgnored := filepath.Join(ignoredDir, "design.json")

	_ = os.WriteFile(pAlpha, []byte(`{"title":"Alpha Design","artboards":[]}`), 0o644)
	_ = os.WriteFile(pBeta, []byte(`{"title":"Beta Design","artboards":[]}`), 0o644)
	_ = os.WriteFile(pGamma, []byte(`{not-json`), 0o644)
	_ = os.WriteFile(pIgnored, []byte(`{"title":"Ignored","artboards":[]}`), 0o644)

	now := time.Now()
	_ = os.Chtimes(pAlpha, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(pGamma, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(pBeta, now.Add(-1*time.Hour), now.Add(-1*time.Hour))

	list, err = ListDesigns(designRoot)
	if err != nil {
		t.Fatalf("ListDesigns failed: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 designs, got %d: %+v", len(list), list)
	}
	if list[0].Slug != "beta" || !list[0].Valid || list[0].Title != "Beta Design" {
		t.Fatalf("unexpected first item: %+v", list[0])
	}
	if list[1].Slug != "gamma" || list[1].Valid || list[1].Title != "gamma" {
		t.Fatalf("unexpected second item (broken manifest): %+v", list[1])
	}
	if list[2].Slug != "alpha" || !list[2].Valid || list[2].Title != "Alpha Design" {
		t.Fatalf("unexpected third item: %+v", list[2])
	}
}
