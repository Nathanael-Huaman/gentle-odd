package telemetry

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

const maxUIPrefsFileBytes = int64(8 * 1024)

// UIPrefs stores persisted sidebar and statusline UI preferences.
type UIPrefs struct {
	Lang string `json:"lang,omitempty"`
}

// NormalizeUILang maps supported locale tags and language names to "en" or "es",
// returning "" for empty or unsupported values.
func NormalizeUILang(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "es", "es-es", "es-pe", "es-mx", "es-ar", "es-419", "spanish", "español", "espanol":
		return "es"
	case "en", "en-us", "en-gb", "english", "inglés", "ingles":
		return "en"
	}
	if strings.HasPrefix(norm, "es-") || strings.HasPrefix(norm, "es_") {
		return "es"
	}
	if strings.HasPrefix(norm, "en-") || strings.HasPrefix(norm, "en_") {
		return "en"
	}
	return ""
}

// UIPrefsPath returns <stateDir>/ui-prefs.json.
func UIPrefsPath() string {
	return filepath.Join(StateDir(), "ui-prefs.json")
}

// LoadUILang reads and normalizes the persisted UI language, returning "" when unset or invalid.
func LoadUILang() string {
	data, _, err := readRegularFileBounded(UIPrefsPath(), maxUIPrefsFileBytes)
	if err != nil {
		return ""
	}
	var prefs UIPrefs
	if err := json.Unmarshal(data, &prefs); err != nil {
		return ""
	}
	return NormalizeUILang(prefs.Lang)
}

// SaveUILang validates and atomically persists the UI language preference ("en" or "es").
func SaveUILang(lang string) error {
	norm := NormalizeUILang(lang)
	if norm != "en" && norm != "es" {
		return fmt.Errorf("unsupported UI language %q (expected \"en\" or \"es\")", lang)
	}
	return writeJSONAtomic(UIPrefsPath(), UIPrefs{Lang: norm})
}
