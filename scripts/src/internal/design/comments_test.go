package design

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func setupDesignSlug(t *testing.T, root, slug string) string {
	t.Helper()
	dir := filepath.Join(root, slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "design.json"), []byte(`{"title":"Test","artboards":[{"file":"01.html","width":800,"height":600}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCommentStoreLifecycleAndOperations(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "hero")
	setupDesignSlug(t, root, "other")

	tick := 0
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	seq := 0
	store := NewCommentStore(root,
		WithCommentClock(func() time.Time {
			tick++
			return baseTime.Add(time.Duration(tick) * time.Second)
		}),
		WithCommentIDGen(func() string {
			seq++
			return fmt.Sprintf("id%06d", seq)
		}),
	)

	// Empty initially
	list, err := store.List("hero", "")
	if err != nil || len(list) != 0 {
		t.Fatalf("expected empty comments, got %v, %v", list, err)
	}

	// Add with PNG screenshot and viewport
	pngMagic := append([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, []byte("payload")...)
	c1, err := store.Add("hero", CommentInput{
		File:     "01.html",
		Selector: ".card > h2",
		Excerpt:  "Welcome",
		Comment:  "Make headline tighter",
		Viewport: &Viewport{Width: 390, Height: 844},
		Screenshot: &ScreenshotInput{
			MIMEType: "image/png",
			Data:     pngMagic,
		},
	})
	if err != nil {
		t.Fatalf("Add c1 failed: %v", err)
	}
	if c1.ID != "id000001" || c1.Status != "open" || c1.SentAt != nil || c1.ResolvedAt != nil || c1.Screenshot != ".screenshots/id000001.png" {
		t.Fatalf("unexpected c1: %+v", c1)
	}

	// Add second comment on another file
	c2, err := store.Add("hero", CommentInput{
		File:     "02.html",
		Selector: "button.cta",
		Comment:  "Increase contrast",
	})
	if err != nil {
		t.Fatalf("Add c2 failed: %v", err)
	}

	// Add comment in other design
	if _, err := store.Add("other", CommentInput{File: "01.html", Selector: "main", Comment: "Other"}); err != nil {
		t.Fatal(err)
	}

	// List with file filter
	filtered, err := store.List("hero", "01.html")
	if err != nil || len(filtered) != 1 || filtered[0].ID != c1.ID {
		t.Fatalf("List filtered failed: %+v, err=%v", filtered, err)
	}

	// ReadScreenshot
	shot, err := store.ReadScreenshot("hero", c1.ID)
	if err != nil || shot == nil || shot.MIMEType != "image/png" || !bytes.Equal(shot.Data, pngMagic) {
		t.Fatalf("ReadScreenshot failed: %+v, err=%v", shot, err)
	}

	// SetText on open comment
	updated, prev, err := store.SetText("hero", c1.ID, "  Make headline even tighter\r\n")
	if err != nil {
		t.Fatalf("SetText failed: %v", err)
	}
	if prev != "Make headline tighter" || updated.Comment != "Make headline even tighter" {
		t.Fatalf("SetText mismatch: prev=%q, new=%q", prev, updated.Comment)
	}

	// MarkSent on c1
	sent, err := store.MarkSent("hero", []string{c1.ID})
	if err != nil || len(sent) != 1 || sent[0].SentAt == nil {
		t.Fatalf("MarkSent failed: %+v, err=%v", sent, err)
	}

	// SendAllOpen sends only c2 (c1 already has sentAt)
	batch, err := store.SendAllOpen("hero")
	if err != nil || len(batch) != 1 || batch[0].ID != c2.ID {
		t.Fatalf("SendAllOpen failed: %+v, err=%v", batch, err)
	}

	// ListAllOpen across all designs returns 3 open comments
	allOpen, err := store.ListAllOpen()
	if err != nil || len(allOpen) != 3 {
		t.Fatalf("ListAllOpen expected 3, got %d, err=%v", len(allOpen), err)
	}

	// Resolve c1 with multiline note + unknown id
	res, err := store.Resolve("hero", []string{c1.ID, "missing-id"}, "  Fixed spacing\n  on mobile  ")
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if len(res.Resolved) != 1 || res.Resolved[0] != c1.ID || len(res.Unknown) != 1 || res.Unknown[0] != "missing-id" {
		t.Fatalf("unexpected resolve result: %+v", res)
	}

	// SetText on resolved comment returns ErrCommentResolved
	if _, _, err := store.SetText("hero", c1.ID, "Cannot edit"); !errors.Is(err, ErrCommentResolved) {
		t.Fatalf("expected ErrCommentResolved, got %v", err)
	}

	// Reopen via SetStatus clears resolution
	reopened, err := store.SetStatus("hero", c1.ID, "open")
	if err != nil {
		t.Fatalf("SetStatus reopen failed: %v", err)
	}
	if reopened.Status != "open" || reopened.ResolvedAt != nil || reopened.Resolution != "" {
		t.Fatalf("expected resolution & resolvedAt cleared on reopen: %+v", reopened)
	}

	// Verify JSON schema on disk matches upstream
	raw, err := os.ReadFile(filepath.Join(root, "hero", "comments.json"))
	if err != nil {
		t.Fatal(err)
	}
	var docMap map[string]any
	if err := json.Unmarshal(raw, &docMap); err != nil || docMap["version"] != float64(1) {
		t.Fatalf("unexpected comments.json on disk: %s", raw)
	}
}

func TestCommentStoreValidationAndLimits(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	dir := setupDesignSlug(t, root, "hero")
	store := NewCommentStore(root)

	// Magic-byte validation for all supported formats + rejection of forged bytes
	validShots := []struct {
		mime string
		data []byte
	}{
		{"image/png", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 1}},
		{"image/jpeg", []byte{0xff, 0xd8, 0xff, 0xe0}},
		{"image/gif", []byte("GIF89a...")},
		{"image/webp", []byte("RIFF\x00\x00\x00\x00WEBP")},
	}
	for _, s := range validShots {
		if _, err := store.Add("hero", CommentInput{
			File:       "01.html",
			Selector:   "div",
			Comment:    "ok",
			Screenshot: &ScreenshotInput{MIMEType: s.mime, Data: s.data},
		}); err != nil {
			t.Fatalf("valid screenshot %s rejected: %v", s.mime, err)
		}
	}

	if _, err := store.Add("hero", CommentInput{
		File:       "01.html",
		Selector:   "div",
		Comment:    "bad magic",
		Screenshot: &ScreenshotInput{MIMEType: "image/png", Data: []byte("<html>not png</html>")},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for bad PNG magic, got %v", err)
	}

	if _, err := store.Add("hero", CommentInput{
		File:       "01.html",
		Selector:   "div",
		Comment:    "too big shot",
		Screenshot: &ScreenshotInput{MIMEType: "image/png", Data: append([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, make([]byte, MaxScreenshotBytes)...)},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for >5MB screenshot, got %v", err)
	}

	// Resolve > 500 ids rejected
	tooManyIDs := make([]string, 501)
	for i := range tooManyIDs {
		tooManyIDs[i] = fmt.Sprintf("id%d", i)
	}
	if _, err := store.Resolve("hero", tooManyIDs, "note"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for >500 resolve ids, got %v", err)
	}

	// Symlink .screenshots dir rejected
	setupDesignSlug(t, root, "symshots")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "symshots", ".screenshots")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add("symshots", CommentInput{
		File:       "01.html",
		Selector:   "div",
		Comment:    "shot",
		Screenshot: &ScreenshotInput{MIMEType: "image/png", Data: validShots[0].data},
	}); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for symlinked .screenshots, got %v", err)
	}

	// Corrupt comments.json preserved and never overwritten
	setupDesignSlug(t, root, "corrupt")
	corruptPath := filepath.Join(root, "corrupt", "comments.json")
	corruptData := []byte(`{"version":1,"comments":"not-an-array"`)
	if err := os.WriteFile(corruptPath, corruptData, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add("corrupt", CommentInput{File: "01.html", Selector: "div", Comment: "hi"}); !errors.Is(err, ErrInvalidFile) {
		t.Fatalf("expected ErrInvalidFile for corrupt comments.json, got %v", err)
	}
	after, _ := os.ReadFile(corruptPath)
	if !bytes.Equal(after, corruptData) {
		t.Fatalf("corrupt comments.json was overwritten!")
	}

	// Note normalization
	if got := NormalizeNote("  line 1\u2028  line 2 \r\n\t line 3  "); got != "line 1 line 2 line 3" {
		t.Fatalf("NormalizeNote got %q", got)
	}
	_ = dir
	_ = strings.Builder{}
}

func TestCommentStoreConcurrentAddRace(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "race")
	store := NewCommentStore(root)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := store.Add("race", CommentInput{
				File:     "01.html",
				Selector: "button",
				Comment:  fmt.Sprintf("comment %d", i),
			}); err != nil {
				t.Errorf("concurrent Add %d failed: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	list, err := store.List("race", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 20 {
		t.Fatalf("expected 20 comments after concurrent adds, got %d", len(list))
	}
}

func TestCommentStoreRejectsOversizedSave(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "big")
	store := NewCommentStore(root)

	bigText := strings.Repeat("€", MaxCommentLength) // 6000 UTF-8 bytes
	sample := Comment{
		ID:         "c0000",
		File:       "01.html",
		Selector:   strings.Repeat("€", MaxSelectorLength), // 1500 UTF-8 bytes
		Excerpt:    strings.Repeat("€", MaxExcerptLength),  // 900 UTF-8 bytes
		Comment:    bigText,
		CreatedAt:  "2026-12-09T12:00:00.000Z",
		Status:     "resolved",
		Resolution: strings.Repeat("€", MaxNoteLength), // 1500 UTF-8 bytes
	}
	sampleBytes, err := json.MarshalIndent(sample, "    ", "  ")
	if err != nil {
		t.Fatal(err)
	}
	entrySize := len(sampleBytes) + 2
	targetCount := (MaxCommentBytes - 12000) / entrySize
	if targetCount >= MaxComments {
		targetCount = MaxComments - 1
	}
	doc := CommentsDocument{Version: 1, Comments: make([]Comment, targetCount)}
	for i := 0; i < targetCount; i++ {
		c := sample
		c.ID = fmt.Sprintf("c%04d", i)
		doc.Comments[i] = c
	}
	initialBytes, err := json.MarshalIndent(&doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	// If there is room for more, pad last comment's excerpt/selector isn't needed;
	// verify adding one 9KB comment exceeds MaxCommentBytes.
	for len(initialBytes)+1 <= MaxCommentBytes-8000 && len(doc.Comments) < MaxComments-1 {
		c := sample
		c.ID = fmt.Sprintf("c%04d", len(doc.Comments))
		doc.Comments = append(doc.Comments, c)
		initialBytes, err = json.MarshalIndent(&doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
	}
	initialBytes = append(initialBytes, '\n')
	if len(initialBytes) > MaxCommentBytes {
		t.Fatalf("setup exceeded MaxCommentBytes: %d", len(initialBytes))
	}
	commentsPath := filepath.Join(root, "big", CommentsFile)
	if err := os.WriteFile(commentsPath, initialBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = store.Add("big", CommentInput{
		File:     "01.html",
		Selector: strings.Repeat("€", MaxSelectorLength),
		Excerpt:  strings.Repeat("€", MaxExcerptLength),
		Comment:  bigText,
	})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge on oversized save, got %v", err)
	}
	after, err := os.ReadFile(commentsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, initialBytes) {
		t.Fatal("oversized save modified comments.json on disk")
	}
}
