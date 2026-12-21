package runner

import (
	"fmt"
	"os"
	"os/exec"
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
		{"86400", 86400 * time.Second},
		{"86401", 86400 * time.Second},
		{"999999999999", 86400 * time.Second},
		{"99999999999999999999999", 86400 * time.Second},
		{"-99999999999999999999999", 0},
	}
	for _, tc := range cases {
		t.Run("ttl_"+tc.env, func(t *testing.T) {
			t.Setenv(EnvFailoverCooldownSec, tc.env)
			if got := failoverCooldownTTL(); got != tc.want {
				t.Fatalf("failoverCooldownTTL(%q) = %v, want %v", tc.env, got, tc.want)
			}
		})
	}

	// UID-scoped temp fallback when GENTLE_ODD_STATE_DIR and HOME are unset.
	t.Setenv("GENTLE_ODD_STATE_DIR", "")
	t.Setenv("HOME", "")
	wantFallback := filepath.Join(os.TempDir(), fmt.Sprintf("gentle-odd-state-%d", os.Getuid()), modelCooldownFileName)
	if got := cooldownStatePath(); got != wantFallback {
		t.Fatalf("cooldownStatePath() fallback = %q, want %q", got, wantFallback)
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

	// Exact expiry boundary (until.Equal(now)) is NOT cooled down.
	exactExpiry := base.Add(120 * time.Second)
	got = reorderModelsForCooldown([]string{"primary", "fb-1", "fb-2"}, exactExpiry)
	if !slices.Equal(got, []string{"primary", "fb-1", "fb-2"}) {
		t.Fatalf("at exact expiry order = %v, want original", got)
	}

	// After expiry, original order is restored and expired entry is pruned on write.
	afterExpiry := base.Add(121 * time.Second)
	got = reorderModelsForCooldown([]string{"primary", "fb-1", "fb-2"}, afterExpiry)
	if !slices.Equal(got, []string{"primary", "fb-1", "fb-2"}) {
		t.Fatalf("after expiry order = %v, want original", got)
	}

	// Record two entries relative to base: old-model expires exactly at base+120s while new-model remains active.
	recordModelCooldowns([]string{"old-model"}, "", base)
	recordModelCooldowns([]string{"new-model"}, "", base.Add(10*time.Second))
	// Calling recordModelCooldowns at exactExpiry prunes old-model (until.Equal(now)) and keeps new-model.
	recordModelCooldowns(nil, "unrelated", exactExpiry)
	store := loadCooldownStore()
	if _, hasOld := store.Models["old-model"]; hasOld {
		t.Fatalf("expected old-model to be pruned at exact expiry boundary, got %+v", store.Models)
	}
	if _, hasNew := store.Models["new-model"]; !hasNew {
		t.Fatalf("expected new-model to remain active, got %+v", store.Models)
	}

	// Clear on success removes new-model and deletes the state file when empty.
	recordModelCooldowns(nil, "new-model", exactExpiry)
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatalf("expected cooldown file to be removed when empty, stat err=%v", err)
	}
	cleared := loadCooldownStore()
	if len(cleared.Models) != 0 {
		t.Fatalf("expected empty store after clearing last model, got %+v", cleared.Models)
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
		"429",
		"HTTP 429 from upstream",
		"status:429",
		"quota exceeded for project",
		"rate limit reached",
		"rate_limit_exceeded",
		"Too Many Requests",
		"RESOURCE_EXHAUSTED",
		"capacity exhausted",
		"at capacity",
		"insufficient capacity",
		"over capacity",
		"model capacity",
		"server capacity",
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
		"port 14290",
		"error at file.go:4290",
		"slice capacity",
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

	now := time.Now()
	const workers = 8
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			model := "m-" + string(rune('a'+id))
			for j := 0; j < 10; j++ {
				recordModelCooldowns([]string{model}, "", now)
				_ = reorderModelsForCooldown([]string{model, "fallback"}, now)
			}
		}(i)
	}
	wg.Wait()

	store := loadCooldownStore()
	if len(store.Models) != workers {
		t.Fatalf("expected %d distinct models after concurrent updates, got %d (%+v)", workers, len(store.Models), store.Models)
	}
	for i := 0; i < workers; i++ {
		model := "m-" + string(rune('a'+i))
		if until, ok := store.Models[model]; !ok || !until.After(now) {
			t.Errorf("missing or expired model %q after concurrent updates: ok=%v until=%v", model, ok, until)
		}
	}
}

func TestCooldownHelperProcess(t *testing.T) {
	if os.Getenv("GENTLE_ODD_COOLDOWN_HELPER") != "1" {
		return
	}
	model := os.Getenv("GENTLE_ODD_COOLDOWN_MODEL")
	for i := 0; i < 20; i++ {
		recordModelCooldowns([]string{fmt.Sprintf("%s-%d", model, i)}, "", time.Now())
	}
	os.Exit(0)
}

func TestCooldownCrossProcessLockNoLostUpdates(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv(EnvFailoverCooldownSec, "300")

	const procs = 6
	const perProc = 20
	cmds := make([]*exec.Cmd, procs)
	for i := 0; i < procs; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCooldownHelperProcess$")
		cmd.Env = append(os.Environ(),
			"GENTLE_ODD_STATE_DIR="+stateDir,
			EnvFailoverCooldownSec+"=300",
			"GENTLE_ODD_COOLDOWN_HELPER=1",
			fmt.Sprintf("GENTLE_ODD_COOLDOWN_MODEL=proc-%d", i),
		)
		if err := cmd.Start(); err != nil {
			t.Fatalf("start helper proc %d: %v", i, err)
		}
		cmds[i] = cmd
	}
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("helper proc %d failed: %v", i, err)
		}
	}

	store := loadCooldownStore()
	wantCount := procs * perProc
	if len(store.Models) != wantCount {
		t.Fatalf("cross-process lock lost updates: got %d models, want %d", len(store.Models), wantCount)
	}
	lockInfo, err := os.Stat(filepath.Join(stateDir, "model-cooldowns.lock"))
	if err != nil {
		t.Fatalf("expected model-cooldowns.lock file to exist: %v", err)
	}
	if perm := lockInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("lock file perm = %o, want 600", perm)
	}
}
