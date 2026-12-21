package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	EnvFailoverCooldownSec = "GENTLE_ODD_FAILOVER_COOLDOWN_SEC"

	defaultFailoverCooldownSec = 300
	modelCooldownFileName      = "model-cooldowns.json"
)

type modelCooldownStore struct {
	Models map[string]time.Time `json:"models"`
}

var cooldownMu sync.Mutex

func cooldownStatePath() string {
	if dir := strings.TrimSpace(os.Getenv("GENTLE_ODD_STATE_DIR")); dir != "" {
		return filepath.Join(dir, modelCooldownFileName)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".gentle-odd", "state", modelCooldownFileName)
	}
	return filepath.Join(os.TempDir(), "gentle-odd-state", modelCooldownFileName)
}

func failoverCooldownTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv(EnvFailoverCooldownSec))
	if raw == "" {
		return defaultFailoverCooldownSec * time.Second
	}
	sec, err := strconv.Atoi(raw)
	if err != nil {
		return defaultFailoverCooldownSec * time.Second
	}
	if sec <= 0 {
		return 0
	}
	return time.Duration(sec) * time.Second
}

func loadCooldownStore() modelCooldownStore {
	cooldownMu.Lock()
	defer cooldownMu.Unlock()
	return loadCooldownStoreUnlocked()
}

func loadCooldownStoreUnlocked() modelCooldownStore {
	data, err := os.ReadFile(cooldownStatePath())
	if err != nil {
		return modelCooldownStore{Models: map[string]time.Time{}}
	}
	var store modelCooldownStore
	if err := json.Unmarshal(data, &store); err != nil || store.Models == nil {
		return modelCooldownStore{Models: map[string]time.Time{}}
	}
	return store
}

func saveCooldownStoreUnlocked(store modelCooldownStore) {
	path := cooldownStatePath()
	if len(store.Models) == 0 {
		_ = os.Remove(path)
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.Chmod(dir, 0o700)
	data, err := json.Marshal(store)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".model-cooldowns-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanupTmp()
	}
}

func isQuotaCooldownError(parts ...string) bool {
	lower := strings.ToLower(strings.Join(parts, "\n"))
	triggers := []string{
		"429", "quota", "rate limit", "rate_limit",
		"too many requests", "resource_exhausted",
		"capacity", "overloaded",
	}
	for _, t := range triggers {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

// reorderModelsForCooldown moves any candidate with an active cooldown to the end,
// preserving relative order within healthy and cooled groups and never dropping candidates.
func reorderModelsForCooldown(candidates []string, now time.Time) []string {
	if len(candidates) <= 1 || failoverCooldownTTL() <= 0 {
		return candidates
	}
	store := loadCooldownStore()
	if len(store.Models) == 0 {
		return candidates
	}
	healthy := make([]string, 0, len(candidates))
	cooled := make([]string, 0, len(candidates))
	for _, m := range candidates {
		if until, ok := store.Models[m]; ok && until.After(now) {
			cooled = append(cooled, m)
			continue
		}
		healthy = append(healthy, m)
	}
	if len(cooled) == 0 {
		return candidates
	}
	return append(healthy, cooled...)
}

// recordModelCooldowns prunes expired entries, records cooldowns for quota-failed
// candidates (excluding succeededModel), and clears any cooldown for succeededModel.
func recordModelCooldowns(failedModels []string, succeededModel string, now time.Time) {
	ttl := failoverCooldownTTL()
	if ttl <= 0 {
		return
	}
	cooldownMu.Lock()
	defer cooldownMu.Unlock()

	store := loadCooldownStoreUnlocked()
	changed := false
	for m, until := range store.Models {
		if !until.After(now) {
			delete(store.Models, m)
			changed = true
		}
	}
	expiry := now.Add(ttl)
	for _, m := range failedModels {
		if m == "" || m == succeededModel {
			continue
		}
		store.Models[m] = expiry
		changed = true
	}
	if succeededModel != "" {
		if _, exists := store.Models[succeededModel]; exists {
			delete(store.Models, succeededModel)
			changed = true
		}
	}
	if !changed {
		return
	}
	saveCooldownStoreUnlocked(store)
}
