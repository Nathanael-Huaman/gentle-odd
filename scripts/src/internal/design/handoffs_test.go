package design

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidatePreviewURL(t *testing.T) {
	valid := []string{
		"http://localhost:3000",
		"https://localhost:8443/app?tab=1",
		"http://127.0.0.1:8080/",
		"http://[::1]:5173/preview",
	}
	for _, u := range valid {
		if got, err := ValidatePreviewURL(u); err != nil || got == "" {
			t.Errorf("ValidatePreviewURL(%q) failed: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"ftp://localhost:3000",
		"http://example.com:3000",
		"http://127.0.0.2:3000",
		"http://user:pass@localhost:3000",
		"http://user@127.0.0.1:3000",
		"http://localhost:3000/a b",
		"http://localhost:3000/\nfoo",
		"http://localhost:3000/" + strings.Repeat("a", 2048),
	}
	for _, u := range invalid {
		if _, err := ValidatePreviewURL(u); !errors.Is(err, ErrInvalidPreviewURL) {
			t.Errorf("ValidatePreviewURL(%q) expected ErrInvalidPreviewURL, got %v", u, err)
		}
	}
}

func TestHandoffStoreLifecycle(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "hero")

	tick := 0
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	store := NewHandoffStore(root, WithHandoffClock(func() time.Time {
		tick++
		return baseTime.Add(time.Duration(tick) * time.Second)
	}))

	// Missing file returns empty doc with chosen=null
	doc, err := store.Read("hero")
	if err != nil {
		t.Fatalf("Read empty failed: %v", err)
	}
	if doc.Version != 1 || doc.Chosen != nil || len(doc.Handoffs) != 0 {
		t.Fatalf("unexpected empty doc: %+v", doc)
	}

	// SetStatus on artboard with no prior handoff auto-sets chosen
	e1, err := store.SetStatus("hero", "01.html", "in_progress", "  Starting work  ", "http://127.0.0.1:3000/p")
	if err != nil {
		t.Fatalf("SetStatus failed: %v", err)
	}
	if e1.Status != "in_progress" || e1.StartedAt == nil || e1.ImplementedAt != nil || e1.Note != "Starting work" {
		t.Fatalf("unexpected entry: %+v", e1)
	}
	doc, _ = store.Read("hero")
	if doc.Chosen == nil || *doc.Chosen != "01.html" {
		t.Fatalf("expected auto-chosen 01.html, got %v", doc.Chosen)
	}

	// Repeated in_progress preserves first startedAt
	firstStart := *e1.StartedAt
	e1b, err := store.SetStatus("hero", "01.html", "in_progress", "Still going", "")
	if err != nil {
		t.Fatal(err)
	}
	if e1b.StartedAt == nil || *e1b.StartedAt != firstStart || e1b.PreviewURL != "" {
		t.Fatalf("expected preserved startedAt and cleared previewUrl, got %+v", e1b)
	}

	// MarkSent on 02.html switches chosen to 02.html
	sent, err := store.MarkSent("hero", "02.html", false, "odd/tasks/hero.md")
	if err != nil {
		t.Fatalf("MarkSent failed: %v", err)
	}
	doc, _ = store.Read("hero")
	if doc.Chosen == nil || *doc.Chosen != "02.html" || sent.Entry.Feature != "odd/tasks/hero.md" {
		t.Fatalf("unexpected doc after MarkSent: %+v", doc)
	}

	// Implemented
	e2, err := store.SetStatus("hero", "02.html", "implemented", "Done", "http://localhost:4000")
	if err != nil {
		t.Fatalf("SetStatus implemented failed: %v", err)
	}
	if e2.Status != "implemented" || e2.ImplementedAt == nil || e2.PreviewURL != "http://localhost:4000" {
		t.Fatalf("unexpected implemented entry: %+v", e2)
	}

	// Invalid previewUrl rejected
	if _, err := store.SetStatus("hero", "02.html", "implemented", "", "https://evil.example/x"); !errors.Is(err, ErrInvalidPreviewURL) {
		t.Fatalf("expected ErrInvalidPreviewURL, got %v", err)
	}

	// Corrupt handoffs.json never overwritten
	setupDesignSlug(t, root, "bad")
	badPath := filepath.Join(root, "bad", "handoffs.json")
	badData := []byte(`{"version":2}`)
	_ = os.WriteFile(badPath, badData, 0o644)
	if _, err := store.MarkSent("bad", "01.html", false, ""); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile, got %v", err)
	}
	after, _ := os.ReadFile(badPath)
	if !bytes.Equal(after, badData) {
		t.Fatal("corrupt handoffs.json was overwritten")
	}
}

func TestHandoffStoreQueueAndRevert(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "q")
	store := NewHandoffStore(root)

	s1, err := store.MarkSent("q", "01.html", false, "")
	if err != nil {
		t.Fatal(err)
	}
	ok, err := store.MarkQueued("q", s1)
	if err != nil || !ok {
		t.Fatalf("MarkQueued failed: ok=%v, err=%v", ok, err)
	}

	s2, err := store.MarkSent("q", "02.html", false, "")
	if err != nil {
		t.Fatal(err)
	}
	reverted, err := store.RevertSent("q", s2)
	if err != nil || !reverted {
		t.Fatalf("RevertSent failed: reverted=%v, err=%v", reverted, err)
	}
	doc, err := store.Read("q")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Chosen == nil || *doc.Chosen != "01.html" {
		t.Fatalf("expected chosen restored to 01.html, got %v", doc.Chosen)
	}
	if _, exists := doc.Handoffs["02.html"]; exists {
		t.Fatal("expected 02.html removed after RevertSent")
	}
}

func TestHandoffStoreRejectsOversizedSave(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "bigh")
	store := NewHandoffStore(root)

	bigNote := strings.Repeat("€", MaxHandoffNoteLength) // 3000 UTF-8 bytes
	bigURL := "http://localhost:3000/" + strings.Repeat("a", 2000)
	sample := HandoffEntry{
		Status:     "implemented",
		SentAt:     "2026-12-09T12:00:00.000Z",
		Note:       bigNote,
		PreviewURL: bigURL,
	}
	sampleBytes, err := json.MarshalIndent(sample, "    ", "  ")
	if err != nil {
		t.Fatal(err)
	}
	entrySize := len(sampleBytes) + 32
	targetCount := (MaxHandoffFileBytes - 1024) / entrySize
	doc := HandoffsDocument{
		Version:  1,
		Handoffs: make(map[string]HandoffEntry, targetCount),
	}
	for i := 0; i < targetCount; i++ {
		key := fmt.Sprintf("dir/%04d-artboard.html", i)
		doc.Handoffs[key] = sample
	}
	encoded, err := json.MarshalIndent(&doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	for len(encoded)+1 <= MaxHandoffFileBytes-entrySize {
		key := fmt.Sprintf("dir/%04d-artboard.html", len(doc.Handoffs))
		doc.Handoffs[key] = sample
		encoded, err = json.MarshalIndent(&doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; len(encoded)+1 <= MaxHandoffFileBytes-180; i++ {
		remaining := MaxHandoffFileBytes - (len(encoded) + 1)
		note := ""
		if remaining > 1200 {
			note = strings.Repeat("a", 1000)
		} else if remaining > 250 {
			note = strings.Repeat("a", remaining-200)
		}
		doc.Handoffs[fmt.Sprintf("pad-%d.html", i)] = HandoffEntry{
			Status: "sent",
			SentAt: "2026-12-09T12:00:00.000Z",
			Note:   note,
		}
		encoded, err = json.MarshalIndent(&doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
	}
	initialBytes, err := json.MarshalIndent(&doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	initialBytes = append(initialBytes, '\n')
	if len(initialBytes) > MaxHandoffFileBytes {
		t.Fatalf("setup exceeded MaxHandoffFileBytes: %d", len(initialBytes))
	}
	handoffsPath := filepath.Join(root, "bigh", HandoffsFile)
	if err := os.WriteFile(handoffsPath, initialBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = store.MarkSent("bigh", "overflow-"+strings.Repeat("x", 200)+".html", false, "")
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge on oversized handoffs save, got %v", err)
	}
	after, err := os.ReadFile(handoffsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, initialBytes) {
		t.Fatal("oversized save modified handoffs.json on disk")
	}
}
