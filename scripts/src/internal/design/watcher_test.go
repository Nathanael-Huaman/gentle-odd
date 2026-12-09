package design

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestWatcherLifecycleAndZeroLeak(t *testing.T) {
	designRoot := filepath.Join(t.TempDir(), "design")
	if err := os.MkdirAll(designRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	w := NewWatcher(designRoot, func(ChangeEvent) {}, WithWatcherIntervals(15*time.Millisecond, 15*time.Millisecond))
	if w.Running() {
		t.Fatal("expected watcher to start inactive")
	}

	before := runtime.NumGoroutine()
	for i := 0; i < 3; i++ {
		w.Start()
		if !w.Running() {
			t.Fatalf("iteration %d: expected Running() == true after Start()", i)
		}
		// Idempotent Start
		w.Start()
		time.Sleep(25 * time.Millisecond)
		w.Stop()
		if w.Running() {
			t.Fatalf("iteration %d: expected Running() == false after Stop()", i)
		}
		// Idempotent Stop
		w.Stop()
	}

	// Allow runtime scheduler to settle before checking goroutine count.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutine leak suspected: before=%d after=%d", before, after)
	}
}

func TestWatcherRootSystemAndDesignChanges(t *testing.T) {
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")
	slugDir := filepath.Join(designRoot, "demo", "sub")
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "design.json"), []byte(`{"artboards":[{"file":"01.html","width":800,"height":600}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "01.html"), []byte("<h1>v1</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []ChangeEvent
	w := NewWatcher(designRoot, func(ev ChangeEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, WithWatcherIntervals(20*time.Millisecond, 25*time.Millisecond))

	w.Start()
	defer w.Stop()

	// Baseline files should not emit events without changes.
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	if len(events) != 0 {
		t.Fatalf("unexpected baseline events: %+v", events)
	}
	mu.Unlock()

	// Create system.html and system.md + ignored root txt file.
	if err := os.WriteFile(filepath.Join(designRoot, "system.html"), []byte("<html>system</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "system.md"), []byte("# Tokens\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "notes.txt"), []byte("ignored"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Rapidly edit 01.html and add sub/style.css; should debounce cleanly.
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "01.html"), []byte("<h1>v2</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "01.html"), []byte("<h1>v3 longer</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slugDir, "style.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Wait for events.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	got := append([]ChangeEvent(nil), events...)
	mu.Unlock()

	wantSeen := map[string]bool{
		"<nil>:system.html":   false,
		"<nil>:system.md":     false,
		"demo:01.html":       false,
		"demo:sub/style.css": false,
	}
	for _, ev := range got {
		key := "<nil>:" + ev.File
		if ev.Slug != nil {
			key = *ev.Slug + ":" + ev.File
		}
		if _, expected := wantSeen[key]; !expected {
			t.Fatalf("unexpected change event %+v", ev)
		}
		wantSeen[key] = true
	}
	for k, ok := range wantSeen {
		if !ok {
			t.Fatalf("missing expected change event %s; got %+v", k, got)
		}
	}

	// Deleting system.html should also emit a nil-slug change event.
	if err := os.Remove(filepath.Join(designRoot, "system.html")); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	removed := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range events[len(got):] {
			if ev.Slug == nil && ev.File == "system.html" {
				removed = true
			}
		}
		mu.Unlock()
		if removed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !removed {
		t.Fatal("expected change event on system.html deletion")
	}
}

func TestWatcherIgnoresDotfilesSymlinkEscapesAndDisallowedExt(t *testing.T) {
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")
	outside := filepath.Join(tmp, "outside")
	slugDir := filepath.Join(designRoot, "demo")
	if err := os.MkdirAll(filepath.Join(slugDir, ".screenshots"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(slugDir, ".hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "leak.html"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []ChangeEvent
	w := NewWatcher(designRoot, func(ev ChangeEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, WithWatcherIntervals(20*time.Millisecond, 20*time.Millisecond))

	w.Start()
	defer w.Stop()

	// Create dotfiles, disallowed extensions, non-slug dir, and escaping symlinks.
	_ = os.WriteFile(filepath.Join(slugDir, ".DS_Store"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(slugDir, ".screenshots", "shot.png"), []byte("png"), 0o644)
	_ = os.WriteFile(filepath.Join(slugDir, ".hidden", "x.html"), []byte("hidden"), 0o644)
	_ = os.WriteFile(filepath.Join(slugDir, "font.woff2"), []byte("font"), 0o644)
	_ = os.MkdirAll(filepath.Join(designRoot, "Bad_Slug"), 0o755)
	_ = os.WriteFile(filepath.Join(designRoot, "Bad_Slug", "01.html"), []byte("bad"), 0o644)
	_ = os.Symlink(filepath.Join(outside, "leak.html"), filepath.Join(slugDir, "escape.html"))
	_ = os.Symlink(outside, filepath.Join(designRoot, "escaped-dir"))
	// Self-referential symlink cycle inside demo should not hang.
	_ = os.Symlink(slugDir, filepath.Join(slugDir, "loop"))

	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 0 {
		t.Fatalf("expected 0 events for ignored/escaping paths, got %+v", events)
	}
}
