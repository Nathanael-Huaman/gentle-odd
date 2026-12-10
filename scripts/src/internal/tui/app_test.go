package tui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gentle-odd/internal/profiles"
)

func initTUIRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644)
	run("add", ".")
	run("commit", "-m", "chore: init")
	return dir
}

func TestParseAgyModelsOutput(t *testing.T) {
	raw := "\r\x1b[2K⠋ Fetching...\rgemini-4-neon-high             Gemini 4 Neon (High)\nclaude-opus-5-5-high           Claude Opus 5.5 (High)\n"
	got := ParseAgyModelsOutput(raw)
	if len(got) != 2 || got[0] != "gemini-4-neon-high" || got[1] != "claude-opus-5-5-high" {
		t.Fatalf("unexpected parsed models: %v", got)
	}
}

func TestRedesignedTUIPillsModalsAndSearchablePicker(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/unreachable")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := initTUIRepo(t)

	catalog := []string{"gemini-4-carbon-low", "gemini-4-neon-high", "claude-opus-5-5-high", "claude-sonnet-5-5-high"}
	app := NewApp(repo, catalog, true)
	app.SetSize(84, 26)

	// Initial render shows rounded cards, pills, and contextual help
	r0 := app.Render()
	for _, want := range []string{"╭─", "Overview & Modes", "What this setting does", "[● organic]", "+ Create new profile"} {
		if !strings.Contains(r0, want) {
			t.Errorf("expected %q in initial TUI render:\n%s", want, r0)
		}
	}

	// Row 1: toggle Profile Mode -> full-delegation
	app.HandleKey(KeyDown)
	app.HandleKey(KeyEnter)
	if app.EffectiveMode.Mode != profiles.ModeFullDelegation {
		t.Fatalf("expected full-delegation, got %+v", app.EffectiveMode)
	}

	// Row 2: cycle This Repo Mode -> organic
	app.HandleKey(KeyDown)
	app.HandleKey(KeyRight)
	if app.EffectiveMode.Mode != profiles.ModeOrganic || app.EffectiveMode.Source != "repo" {
		t.Fatalf("expected repo organic override, got %+v", app.EffectiveMode)
	}

	// Row 3: toggle Repo RDD -> off
	app.HandleKey(KeyDown)
	app.HandleKey(KeyEnter)
	if app.RDDState.Mode != "off" || app.RDDState.Source != "repo" {
		t.Fatalf("expected repo RDD off, got %+v", app.RDDState)
	}

	// Navigate to visible Row 6 (+ Create new profile) and open New Profile modal
	app.HandleKey(KeyDown) // row 4: RDD Global
	app.HandleKey(KeyDown) // row 5: Pin
	app.HandleKey(KeyDown) // row 6: + Create new profile
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayNewProfile {
		t.Fatalf("expected OverlayNewProfile, got %v", app.Overlay)
	}
	for _, ch := range []Key{"f", "a", "s", "t"} {
		app.HandleKey(ch)
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayNone || app.ActiveProfile != "fast" {
		t.Fatalf("expected new profile 'fast' active, got overlay=%v profile=%q", app.Overlay, app.ActiveProfile)
	}

	// Row 5 (Pin) pins 'fast' to this repo
	app.HandleKey(KeyUp)
	app.HandleKey(KeyEnter)
	if app.RepoPinned != "fast" {
		t.Fatalf("expected repo pinned to 'fast', got %q", app.RepoPinned)
	}

	// Switch to Tab 2 (Role Models) -> Enter opens Role Editor -> Enter opens searchable Model Picker
	app.HandleKey("2")
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayRoleEditor || app.RoleEditorRole != profiles.ValidRoles[0] {
		t.Fatalf("expected RoleEditor for %s, got overlay=%v role=%q", profiles.ValidRoles[0], app.Overlay, app.RoleEditorRole)
	}

	// Open Model Picker (row 0), type "opus" to filter, hit Enter to apply
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayModelPicker {
		t.Fatalf("expected OverlayModelPicker, got %v", app.Overlay)
	}
	for _, ch := range []Key{"o", "p", "u", "s"} {
		app.HandleKey(ch)
	}
	filtered := app.FilteredModels()
	if len(filtered) != 1 || filtered[0] != "claude-opus-5-5-high" {
		t.Fatalf("expected filter 'opus' to match only claude-opus-5-5-high, got %v", filtered)
	}
	if !strings.Contains(app.Render(), "claude-opus-5-5-high") {
		t.Error("expected filtered model visible in picker render")
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayRoleEditor {
		t.Fatalf("expected return to OverlayRoleEditor after pick, got %v", app.Overlay)
	}
	if got := app.Profiles.Profiles["fast"][profiles.ValidRoles[0]].Model; got != "claude-opus-5-5-high" {
		t.Fatalf("expected saved model claude-opus-5-5-high, got %q", got)
	}

	// Row 1 in Role Editor: cycle Effort with KeyRight
	app.HandleKey(KeyDown)
	beforeEffort := app.Profiles.Profiles["fast"][profiles.ValidRoles[0]].Effort
	app.HandleKey(KeyRight)
	if app.Profiles.Profiles["fast"][profiles.ValidRoles[0]].Effort == beforeEffort {
		t.Error("expected effort to change on KeyRight")
	}

	// Esc closes Role Editor -> Tab 3 renders RDD & Repo Status -> q quits
	app.HandleKey(KeyEsc)
	if app.Overlay != OverlayNone {
		t.Fatalf("expected OverlayNone after Esc, got %v", app.Overlay)
	}
	app.HandleKey("3")
	if !strings.Contains(app.Render(), "Live RDD & Repository Status") {
		t.Error("expected Tab 3 RDD card in render")
	}
	app.HandleKey("q")
	if !app.Quit {
		t.Error("expected Quit=true")
	}
}
