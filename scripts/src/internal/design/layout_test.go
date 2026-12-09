package design

import (
	"bytes"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestLayoutStoreReadSaveAndValidation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	setupDesignSlug(t, root, "hero")
	store := NewLayoutStore(root)

	// Absent layout.json -> nil, nil
	l, err := store.Read("hero")
	if err != nil || l != nil {
		t.Fatalf("expected nil, nil for absent layout.json, got %+v, %v", l, err)
	}

	// Save valid layout
	want := &Layout{
		Arrangement: "free",
		Positions: map[string]Position{
			"system":      {X: 0, Y: 0},
			"01-a.html":   {X: 1600, Y: -200},
			"sub/02.html": {X: -2000000, Y: 2000000},
		},
	}
	if err := store.Save("hero", want); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	got, err := store.Read("hero")
	if err != nil || got == nil {
		t.Fatalf("Read failed: %+v, %v", got, err)
	}
	if got.Arrangement != "free" || len(got.Positions) != 3 || got.Positions["01-a.html"].X != 1600 {
		t.Fatalf("unexpected layout: %+v", got)
	}

	// Reject invalid arrangement
	if err := store.Save("hero", &Layout{Arrangement: "diagonal", Positions: map[string]Position{}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid arrangement, got %v", err)
	}

	// Reject out of bounds and NaN/Inf
	if err := store.Save("hero", &Layout{
		Arrangement: "row",
		Positions:   map[string]Position{"01.html": {X: 2000001, Y: 0}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for out-of-bounds coord, got %v", err)
	}
	if err := store.Save("hero", &Layout{
		Arrangement: "row",
		Positions:   map[string]Position{"01.html": {X: math.NaN(), Y: 0}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for NaN coord, got %v", err)
	}

	// Reject non-integer float64 coordinates in both Save and ParseLayout
	if err := store.Save("hero", &Layout{
		Arrangement: "free",
		Positions:   map[string]Position{"01.html": {X: 10.5, Y: 0}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for fractional X coord, got %v", err)
	}
	if err := store.Save("hero", &Layout{
		Arrangement: "free",
		Positions:   map[string]Position{"01.html": {X: 0, Y: -0.25}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for fractional Y coord, got %v", err)
	}
	if _, err := ParseLayout([]byte(`{"arrangement":"free","positions":{"01.html":{"x":12.5,"y":0}}}`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput from ParseLayout for fractional x, got %v", err)
	}
	if _, err := ParseLayout([]byte(`{"arrangement":"free","positions":{"01.html":{"x":0,"y":-3.14}}}`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput from ParseLayout for fractional y, got %v", err)
	}
	if parsed, err := ParseLayout([]byte(`{"arrangement":"free","positions":{"01.html":{"x":10.0,"y":-20.0}}}`)); err != nil || parsed.Positions["01.html"].X != 10 || parsed.Positions["01.html"].Y != -20 {
		t.Fatalf("expected integral float JSON coordinates to pass, got %+v, %v", parsed, err)
	}

	// Reject invalid position key
	if err := store.Save("hero", &Layout{
		Arrangement: "row",
		Positions:   map[string]Position{"../evil.html": {X: 0, Y: 0}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for traversal key, got %v", err)
	}

	// Corrupt layout.json -> ErrUnreadableLayout and file preserved
	layoutPath := filepath.Join(root, "hero", "layout.json")
	corrupt := []byte(`{"arrangement":"row","positions":{},"extra":1}`)
	_ = os.WriteFile(layoutPath, corrupt, 0o644)
	if _, err := store.Read("hero"); !errors.Is(err, ErrUnreadableLayout) {
		t.Fatalf("expected ErrUnreadableLayout for corrupt layout.json, got %v", err)
	}
	after, _ := os.ReadFile(layoutPath)
	if !bytes.Equal(after, corrupt) {
		t.Fatal("corrupt layout.json was overwritten by Read")
	}
}
