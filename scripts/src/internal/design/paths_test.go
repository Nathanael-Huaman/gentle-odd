package design

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestValidSlug(t *testing.T) {
	valid := []string{"a", "0", "hero-cards", "login-v2", "my-design-123"}
	for _, s := range valid {
		if !ValidSlug(s) {
			t.Errorf("ValidSlug(%q) = false, want true", s)
		}
	}
	invalid := []string{"", ".", "..", "-abc", ".hidden", "A-Z", "a/b", "a\\b", "a b", "a_b", "a:b"}
	for _, s := range invalid {
		if ValidSlug(s) {
			t.Errorf("ValidSlug(%q) = true, want false", s)
		}
	}
}

func TestSafeSegment(t *testing.T) {
	valid := []string{"index.html", "01-a.html", "sub", "my_file-1.png", "a b.html"}
	for _, s := range valid {
		if !SafeSegment(s) {
			t.Errorf("SafeSegment(%q) = false, want true", s)
		}
	}
	invalid := []string{
		"", ".", "..", ".git", ".screenshots",
		"a/b", "a\\b", "a:b", "a\x00b", "a\nb", "a\x1fb", "a\x7fb",
	}
	for _, s := range invalid {
		if SafeSegment(s) {
			t.Errorf("SafeSegment(%q) = true, want false", s)
		}
	}
}

func TestRelativeSegments(t *testing.T) {
	segs, ok := RelativeSegments("sub/dir/01-a.html")
	if !ok || len(segs) != 3 || segs[0] != "sub" || segs[2] != "01-a.html" {
		t.Fatalf("RelativeSegments valid failed: got %v, %v", segs, ok)
	}

	tooLong := string(make([]byte, 513))
	invalid := []string{"", "/abs.html", "a//b.html", "../escape.html", "sub/.hidden/a.html", "a\\b.html", "C:foo.html", tooLong}
	for _, r := range invalid {
		if segs, ok := RelativeSegments(r); ok {
			t.Errorf("RelativeSegments(%q) = %v, true; want false", r, segs)
		}
	}
}

func TestWithin(t *testing.T) {
	cases := []struct {
		root, target string
		want         bool
	}{
		{"/tmp/design", "/tmp/design", true},
		{"/tmp/design", "/tmp/design/a/b.html", true},
		{"/tmp/design", "/tmp/design2/a.html", false},
		{"/tmp/design", "/tmp/other", false},
		{"/tmp/design", "/tmp", false},
		{"/", "/tmp/a", true},
		{"/tmp/design", "relative/path", false},
	}
	for _, tc := range cases {
		if got := Within(tc.root, tc.target); got != tc.want {
			t.Errorf("Within(%q, %q) = %v, want %v", tc.root, tc.target, got, tc.want)
		}
	}
}

func TestResolveInsideDesignAndSymlinkContainment(t *testing.T) {
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(filepath.Join(designRoot, "demo", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outsideDir, "secret.html")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	artboard := filepath.Join(designRoot, "demo", "sub", "01.html")
	if err := os.WriteFile(artboard, []byte("<h1>ok</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved, err := ResolveInsideDesign(designRoot, "demo", "sub", "01.html")
	if err != nil {
		t.Fatalf("ResolveInsideDesign valid failed: %v", err)
	}
	realArtboard, _ := filepath.EvalSymlinks(artboard)
	if resolved != realArtboard {
		t.Fatalf("got %q, want %q", resolved, realArtboard)
	}

	// Symlink file escaping design
	escapeLink := filepath.Join(designRoot, "demo", "escape.html")
	if err := os.Symlink(secret, escapeLink); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveInsideDesign(designRoot, "demo", "escape.html"); err == nil {
		t.Fatal("expected escaping file symlink to be rejected")
	}

	// Symlink slug escaping designRoot
	escapeSlug := filepath.Join(designRoot, "evil-slug")
	if err := os.Symlink(outsideDir, escapeSlug); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveInsideDesign(designRoot, "evil-slug", "secret.html"); err == nil {
		t.Fatal("expected escaping slug symlink to be rejected")
	}

	// Traversal segment
	if _, err := ResolveInsideDesign(designRoot, "demo", "..", "outside", "secret.html"); err == nil {
		t.Fatal("expected traversal segment to be rejected")
	}
}

func TestLocateDesignFileAndWriteAtomicFileSymlinkSafety(t *testing.T) {
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")
	outside := filepath.Join(tmp, "outside.json")
	if err := os.WriteFile(outside, []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Missing slug with createDir=false -> ErrNotFound
	if _, err := LocateDesignFile(designRoot, "new-slug", "comments.json", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// createDir=true creates dir and returns path
	p, err := LocateDesignFile(designRoot, "new-slug", "comments.json", true)
	if err != nil {
		t.Fatalf("LocateDesignFile createDir=true failed: %v", err)
	}
	if err := WriteAtomicFile(p, []byte(`{"version":1}`), 0o644); err != nil {
		t.Fatalf("WriteAtomicFile failed: %v", err)
	}
	got, err := os.ReadFile(p)
	if err != nil || string(got) != `{"version":1}` {
		t.Fatalf("unexpected file content: %q, err=%v", got, err)
	}

	// Replace target with symlink -> LocateDesignFile AND WriteAtomicFile must refuse
	symTarget := filepath.Join(filepath.Dir(p), "handoffs.json")
	if err := os.Symlink(outside, symTarget); err != nil {
		t.Fatal(err)
	}
	if _, err := LocateDesignFile(designRoot, "new-slug", "handoffs.json", false); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for symlink target, got %v", err)
	}
	if err := WriteAtomicFile(symTarget, []byte("overwrite"), 0o644); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected WriteAtomicFile to refuse symlink target, got %v", err)
	}
	outsideBytes, _ := os.ReadFile(outside)
	if string(outsideBytes) != "keep-me" {
		t.Fatalf("symlink target outside file was modified: %q", outsideBytes)
	}

	// Target is a directory -> refused
	dirTarget := filepath.Join(filepath.Dir(p), "parts.json")
	if err := os.Mkdir(dirTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LocateDesignFile(designRoot, "new-slug", "parts.json", false); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for directory target, got %v", err)
	}
}

func TestSerializeWriteRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file.json")
	var active atomic.Int32
	var maxActive atomic.Int32
	counter := 0

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := SerializeWrite(path, func() error {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				counter++
				active.Add(-1)
				return nil
			})
			if err != nil {
				t.Errorf("SerializeWrite failed: %v", err)
			}
		}()
	}
	wg.Wait()

	if maxActive.Load() != 1 {
		t.Fatalf("expected max concurrency 1, got %d", maxActive.Load())
	}
	if counter != 32 {
		t.Fatalf("expected counter=32, got %d", counter)
	}
}
