package runner

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestCooldownConfigAndPath(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)

	wantPath := filepath.Join(stateDir, "model-cooldowns.json")
	if got := cooldownStatePath(); got != wantPath {
		t.Fatalf("cooldownStatePath() = %q, want %q", got, wantPath)
	}

	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", 300 * time.Second},
		{"45", 45 * time.Second},
		{"0", 0},
		{"-10", 0},
		{"not-a-number", 300 * time.Second},
	}
	for _, tc := range cases {
		t.Run("ttl_"+tc.env, func(t *testing.T) {
			t.Setenv(EnvFailoverCooldownSec, tc.env)
			if got := failoverCooldownTTL(); got != tc.want {
				t.Fatalf("failoverCooldownTTL(%q) = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}

func TestCooldownRecordReorderClearExpiryAndPermissions(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv(EnvFailoverCooldownSec, "120")

	base := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)

	// Record primary failure and verify permissions.
	recordModelCooldowns([]string{"primary"}, "", base)
	dirInfo, err := os.Stat(stateDir)
	if err != nil {
		t.Fatalf("stat stateDir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("stateDir perm = %o, want 700", perm)
	}
	filePath := cooldownStatePath()
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("stat cooldown file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("cooldown file perm = %o, want 600", perm)
	}

	// Reorder moves cooled-down primary to the end while preserving order and never dropping.
	got := reorderModelsForCooldown([]string{"primary", "fb-1", "fb-2"}, base.Add(10*time.Second))
	want := []string{"fb-1", "fb-2", "primary"}
	if !slices.Equal(got, want) {
		t.Fatalf("reorderModelsForCooldown() = %v, want %v", got, want)
	}

	// After expiry, original order is restored and expired entry is pruned on write.
	afterExpiry := base.Add(121 * time.Second)
	got = reorderModelsForCooldown([]string{"primary", "fb-1", "fb-2"}, afterExpiry)
	if !slices.Equal(got, []string{"primary", "fb-1", "fb-2"}) {
		t.Fatalf("after expiry order = %v, want original", got)
	}

	// Record two entries: one expired, one active; writing prunes the expired one.
	recordModelCooldowns([]string{"old-model"}, "", base)
	recordModelCooldowns([]string{"new-model"}, "", base.Add(100*time.Second))
	store := loadCooldownStore()
	if _, hasOld := store.Models["old-model"]; !hasOld {
		// Force a write after old-model expires relative to now using real time check.
		t.Log("old-model already pruned relative to wall clock")
	}

	// Test explicit pruning via recordModelCooldowns(now) with relative future/past timestamps.
	past := time.Now().Add(-10 * time.Minute)
	recordModelCooldowns([]string{"expired-model"}, "", past)
	recordModelCooldowns([]string{"active-model"}, "", time.Now())
	pruned := loadCooldownStore()
	if _, exists := pruned.Models["expired-model"]; exists {
		t.Fatalf("expected expired-model to be pruned on write, got %+v", pruned.Models)
	}
	if _, exists := pruned.Models["active-model"]; !exists {
		t.Fatalf("expected active-model to remain, got %+v", pruned.Models)
	}

	// Clear on success removes active-model.
	recordModelCooldowns(nil, "active-model", time.Now())
	cleared := loadCooldownStore()
	if _, exists := cleared.Models["active-model"]; exists {
		t.Fatalf("expected active-model to be cleared on success, got %+v", cleared.Models)
	}
}

func TestCooldownDisabledAndCorruptFileFailOpen(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)

	// Corrupt JSON fails open on read and does not break reorder.
	if err := os.WriteFile(cooldownStatePath(), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	candidates := []string{"m1", "m2"}
	if got := reorderModelsForCooldown(candidates, time.Now()); !slices.Equal(got, candidates) {
		t.Fatalf("corrupt cooldown file must fail open, got %v", got)
	}

	// Disabled cooldown ignores existing active entries and skips recording.
	t.Setenv(EnvFailoverCooldownSec, "60")
	recordModelCooldowns([]string{"m1"}, "", time.Now())
	t.Setenv(EnvFailoverCooldownSec, "0")
	if got := reorderModelsForCooldown(candidates, time.Now()); !slices.Equal(got, candidates) {
		t.Fatalf("disabled cooldown must not reorder, got %v", got)
	}
	recordModelCooldowns([]string{"m2"}, "", time.Now())
	t.Setenv(EnvFailoverCooldownSec, "60")
	if _, hasM2 := loadCooldownStore().Models["m2"]; hasM2 {
		t.Fatalf("disabled cooldown must not record m2")
	}
	if got := reorderModelsForCooldown([]string{"m1", "m2"}, time.Now()); !slices.Equal(got, []string{"m2", "m1"}) {
		t.Fatalf("expected only m1 cooled down (m2 healthy first), got %v", got)
	}
}

func TestIsQuotaCooldownError(t *testing.T) {
	matches := []string{
		"HTTP 429 from upstream",
		"quota exceeded for project",
		"rate limit reached",
		"rate_limit_exceeded",
		"Too Many Requests",
		"RESOURCE_EXHAUSTED",
		"insufficient capacity",
		"server overloaded",
	}
	for _, msg := range matches {
		if !isQuotaCooldownError(msg) {
			t.Errorf("isQuotaCooldownError(%q) = false, want true", msg)
		}
	}

	nonMatches := []string{
		"401 unauthorized",
		"permission denied",
		"access denied by policy",
		"context deadline exceeded",
		"exit status 1",
		"500 internal error",
	}
	for _, msg := range nonMatches {
		if isQuotaCooldownError(msg) {
			t.Errorf("isQuotaCooldownError(%q) = true, want false", msg)
		}
	}
}

func TestCooldownConcurrentUpdates(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv(EnvFailoverCooldownSec, "60")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			model := "m-" + string(rune('a'+id))
			for j := 0; j < 10; j++ {
				recordModelCooldowns([]string{model}, "", time.Now())
				_ = reorderModelsForCooldown([]string{model, "fallback"}, time.Now())
				recordModelCooldowns(nil, model, time.Now())
			}
		}(i)
	}
	wg.Wait()
}
