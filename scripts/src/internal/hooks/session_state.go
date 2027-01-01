package hooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SessionState tracks per-conversation ephemeral ODD metrics in os.TempDir().
type SessionState struct {
	LastUserInput             string   `json:"lastUserInput,omitempty"`
	DiscoveryCalls            int      `json:"discoveryCalls"`
	SeenDiscoveryPaths        []string `json:"seenDiscoveryPaths,omitempty"`
	BudgetWarned              bool     `json:"budgetWarned"`
	MutatedFiles              bool     `json:"mutatedFiles"`
	RanVerification           bool     `json:"ranVerification"`
	RanVerifier               bool     `json:"ran_verifier,omitempty"`
	VerifierReminded          bool     `json:"verifier_reminded,omitempty"`
	StopChecked               bool     `json:"stopChecked"`
	LastCommitSliceHead       string   `json:"lastCommitSliceHead,omitempty"`
	SliceOverBudgetWarned     bool     `json:"sliceOverBudgetWarned,omitempty"`
	PendingNotices            []string `json:"pendingNotices,omitempty"`
	LastInjectedResponseStyle string   `json:"last_injected_response_style,omitempty"`
}

func sessionStateDir() string {
	if d := strings.TrimSpace(os.Getenv("GENTLE_ODD_SESSION_DIR")); d != "" {
		return d
	}
	return filepath.Join(os.TempDir(), "gentle-odd-sessions")
}

func sessionFilePath(conversationID string) string {
	id := strings.TrimSpace(conversationID)
	if id == "" {
		id = "default"
	}
	h := sha256.Sum256([]byte(id))
	return filepath.Join(sessionStateDir(), hex.EncodeToString(h[:12])+".json")
}

func loadSessionState(conversationID string) *SessionState {
	p := sessionFilePath(conversationID)
	data, err := os.ReadFile(p)
	if err != nil {
		return &SessionState{}
	}
	var st SessionState
	if err := json.Unmarshal(data, &st); err != nil {
		return &SessionState{}
	}
	return &st
}

func saveSessionState(conversationID string, st *SessionState) error {
	p := sessionFilePath(conversationID)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", p, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(tmp)
		}
		return err
	}
	return nil
}

// resetTurnIfNewUserInput resets per-turn counters when a new user turn begins
// and reports whether any session state field changed.
func (s *SessionState) resetTurnIfNewUserInput(lastInput string) bool {
	changed := false
	trimmed := strings.TrimSpace(lastInput)
	if trimmed != "" && s.LastUserInput != "" && s.LastUserInput != trimmed {
		s.DiscoveryCalls = 0
		s.SeenDiscoveryPaths = nil
		s.BudgetWarned = false
		s.MutatedFiles = false
		s.RanVerification = false
		s.StopChecked = false
		for _, notice := range s.PendingNotices {
			if notice == verifierReminderMessage || strings.Contains(notice, "ODD Verify check:") {
				s.VerifierReminded = false
				break
			}
		}
		s.PendingNotices = nil
		changed = true
	}
	if trimmed != "" && s.LastUserInput != trimmed {
		s.LastUserInput = trimmed
		changed = true
	}
	return changed
}
