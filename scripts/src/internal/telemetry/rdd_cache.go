package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const maxRDDVerdictFileBytes = int64(16 * 1024)

// RDDVerdict caches the last resolved RDD evaluation for a repository HEAD.
type RDDVerdict struct {
	HeadSHA   string    `json:"head_sha"`
	Status    string    `json:"status"`
	Tier      string    `json:"tier,omitempty"`
	ReviewDue bool      `json:"review_due"`
	Lineage   string    `json:"lineage,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RDDVerdictPath returns <stateDir>/rdd-verdict-<repoHash>.json for repoRoot.
func RDDVerdictPath(repoRoot string) string {
	return filepath.Join(StateDir(), fmt.Sprintf("rdd-verdict-%s.json", repoHash(CanonicalRepoRoot(repoRoot))))
}

// SaveRDDVerdict atomically persists a normalized RDD verdict for repoRoot.
func SaveRDDVerdict(repoRoot string, v RDDVerdict) error {
	if strings.TrimSpace(repoRoot) == "" {
		return errors.New("repoRoot must not be empty")
	}
	v.HeadSHA = strings.TrimSpace(v.HeadSHA)
	v.Status = strings.TrimSpace(v.Status)
	v.Tier = strings.TrimSpace(v.Tier)
	v.Lineage = strings.TrimSpace(v.Lineage)
	if v.HeadSHA == "" {
		return errors.New("verdict head_sha must not be empty")
	}
	if v.Status == "" {
		return errors.New("verdict status must not be empty")
	}
	if v.UpdatedAt.IsZero() {
		v.UpdatedAt = time.Now().UTC()
	}
	return writeJSONAtomic(RDDVerdictPath(repoRoot), v)
}

// LoadRDDVerdict reads the cached RDD verdict for repoRoot, failing closed on missing or invalid data.
func LoadRDDVerdict(repoRoot string) (*RDDVerdict, bool) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, false
	}
	data, _, err := readRegularFileBounded(RDDVerdictPath(repoRoot), maxRDDVerdictFileBytes)
	if err != nil {
		return nil, false
	}
	var v RDDVerdict
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, false
	}
	v.HeadSHA = strings.TrimSpace(v.HeadSHA)
	v.Status = strings.TrimSpace(v.Status)
	v.Tier = strings.TrimSpace(v.Tier)
	v.Lineage = strings.TrimSpace(v.Lineage)
	if v.HeadSHA == "" || v.Status == "" {
		return nil, false
	}
	return &v, true
}
