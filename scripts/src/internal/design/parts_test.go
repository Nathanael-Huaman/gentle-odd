package design

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPartsStoreLifecycle(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "hero")

	handoffStore := NewHandoffStore(root)
	tick := 0
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	seq := 0
	store := NewPartsStore(root,
		WithPartsClock(func() time.Time {
			tick++
			return baseTime.Add(time.Duration(tick) * time.Second)
		}),
		WithPartsIDGen(func() string {
			seq++
			return fmt.Sprintf("part%04d", seq)
		}),
	)

	// Empty initially
	doc, err := store.Read("hero")
	if err != nil || doc.Version != 1 || len(doc.Parts) != 0 {
		t.Fatalf("unexpected empty parts doc: %+v, err=%v", doc, err)
	}

	// Add part
	p1, err := store.Add("hero", PartInput{
		File:        "01.html",
		Selector:    "header   .nav",
		Excerpt:     "Home  About",
		Instruction: "  Build sticky nav\r\n",
	})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if p1.ID != "part0001" || p1.Selector != "header .nav" || p1.Excerpt != "Home About" || p1.Instruction != "Build sticky nav" || p1.Status != "sent" {
		t.Fatalf("unexpected part: %+v", p1)
	}

	// SetStatus never mutates handoffs/chosen
	updated, err := store.SetStatus("hero", p1.ID, "in_progress", "Building nav")
	if err != nil {
		t.Fatalf("SetStatus failed: %v", err)
	}
	if updated.Status != "in_progress" || updated.StartedAt == nil || updated.Note != "Building nav" {
		t.Fatalf("unexpected updated part: %+v", updated)
	}
	hdoc, err := handoffStore.Read("hero")
	if err != nil || hdoc.Chosen != nil || len(hdoc.Handoffs) != 0 {
		t.Fatalf("parts.SetStatus mutated handoffs/chosen: %+v", hdoc)
	}

	// Complete and test RemoveSent refusal vs Remove
	done, err := store.SetStatus("hero", p1.ID, "implemented", "Done in Nav.tsx")
	if err != nil || done.Status != "implemented" || done.ImplementedAt == nil {
		t.Fatalf("SetStatus implemented failed: %+v, err=%v", done, err)
	}
	if _, err := store.RemoveSent("hero", p1.ID); !errors.Is(err, ErrPartNotSent) {
		t.Fatalf("expected ErrPartNotSent, got %v", err)
	}

	removed, err := store.Remove("hero", p1.ID)
	if err != nil || !removed {
		t.Fatalf("Remove failed: removed=%v, err=%v", removed, err)
	}
	doc, _ = store.Read("hero")
	if len(doc.Parts) != 0 {
		t.Fatalf("expected 0 parts after Remove, got %d", len(doc.Parts))
	}

	// Remove missing returns false
	removed, err = store.Remove("hero", "missing")
	if err != nil || removed {
		t.Fatalf("expected false, nil for missing part, got %v, %v", removed, err)
	}
}

func TestPartsStoreLimitsAndCorruptPreservation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "lim")
	store := NewPartsStore(root)

	// Limit of 100 parts
	for i := 0; i < MaxParts; i++ {
		if _, err := store.Add("lim", PartInput{
			File:     "01.html",
			Selector: fmt.Sprintf("div.n%d", i),
		}); err != nil {
			t.Fatalf("Add %d failed: %v", i, err)
		}
	}
	if _, err := store.Add("lim", PartInput{File: "01.html", Selector: "div.extra"}); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded at 101st part, got %v", err)
	}

	// Corrupt parts.json preserved
	setupDesignSlug(t, root, "badparts")
	badPath := filepath.Join(root, "badparts", "parts.json")
	badData := []byte(`{"version":1,"parts":{}}`)
	_ = os.WriteFile(badPath, badData, 0o644)
	if _, err := store.Add("badparts", PartInput{File: "01.html", Selector: "div"}); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile, got %v", err)
	}
	after, _ := os.ReadFile(badPath)
	if !bytes.Equal(after, badData) {
		t.Fatal("corrupt parts.json was overwritten")
	}
	_ = strings.Repeat("a", 1)
}
