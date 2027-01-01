package tui

import (
	"encoding/json"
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

	// Row 5: toggle Repo RDD -> off
	app.HandleKey(KeyDown) // row 3: Profile Style
	app.HandleKey(KeyDown) // row 4: This Repo Style
	app.HandleKey(KeyDown) // row 5: RDD (This Repo)
	app.HandleKey(KeyEnter)
	if app.RDDState.Mode != "off" || app.RDDState.Source != "repo" {
		t.Fatalf("expected repo RDD off, got %+v", app.RDDState)
	}

	// Navigate to visible Row 8 (+ Create new profile) and open New Profile modal
	app.HandleKey(KeyDown) // row 6: RDD Global
	app.HandleKey(KeyDown) // row 7: Pin
	app.HandleKey(KeyDown) // row 8: + Create new profile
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

	// Row 7 (Pin) pins 'fast' to this repo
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
	// (multi-fallback + profile-management coverage lives in
	// TestTUIMultiFallbackEditor and TestTUIProfileManagement below)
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

func newTUIApp(t *testing.T, catalog []string) (*App, string) {
	t.Helper()
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/unreachable")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := initTUIRepo(t)
	app := NewApp(repo, catalog, true)
	app.SetSize(92, 28)
	return app, repo
}

func setRoleFallbacks(t *testing.T, app *App, profile, role string, fbs []string) {
	t.Helper()
	pf := app.Profiles
	cur := pf.Profiles[profile][role]
	cur.Fallbacks = append([]string(nil), fbs...)
	if pf.Profiles[profile] == nil {
		pf.Profiles[profile] = map[string]profiles.RoleRouting{}
	}
	pf.Profiles[profile][role] = cur
	if err := profiles.SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}
}

func roleFallbacks(app *App, profile, role string) []string {
	return app.Profiles.Profiles[profile][role].Fallbacks
}

func openRoleEditor(t *testing.T, app *App, roleIdx int) {
	t.Helper()
	app.HandleKey("2")
	for i := 0; i < roleIdx; i++ {
		app.HandleKey(KeyDown)
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayRoleEditor {
		t.Fatalf("expected OverlayRoleEditor, got %v", app.Overlay)
	}
}

func TestTUIMultiFallbackEditor(t *testing.T) {
	catalog := []string{"model-a", "model-b", "model-c", "model-d"}
	app, _ := newTUIApp(t, catalog)
	role := "gentle-ai-worker" // ValidRoles[1]
	setRoleFallbacks(t, app, "default", role, []string{"model-b", "model-c"})
	app.Refresh()

	openRoleEditor(t, app, 1)
	// Editor shows ALL fallbacks, not only Fallbacks[0]
	rendered := app.Render()
	if !strings.Contains(rendered, "model-b") || !strings.Contains(rendered, "model-c") {
		t.Fatalf("role editor must render every fallback:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Fallbacks") {
		t.Errorf("role editor must label the multi-fallback chain:\n%s", rendered)
	}

	// Navigate to the fallbacks row; Enter opens the picker in add mode.
	// Opening the editor preselects the first pre-existing fallback.
	if app.FallbackCursor() != 0 {
		t.Fatalf("expected first pre-existing fallback selected on open, got %d", app.FallbackCursor())
	}
	app.HandleKey(KeyDown) // effort
	app.HandleKey(KeyDown) // fallbacks row
	if app.RoleEditorCursor != 2 {
		t.Fatalf("expected fallbacks row cursor 2, got %d", app.RoleEditorCursor)
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayModelPicker {
		t.Fatalf("expected model picker for add-fallback, got %v", app.Overlay)
	}
	// pick model-d: move down past (inherit / none), model-a..model-d
	for i := 0; i < 4; i++ {
		app.HandleKey(KeyDown)
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayRoleEditor {
		t.Fatalf("expected back to role editor, got %v", app.Overlay)
	}
	if got := roleFallbacks(app, "default", role); len(got) != 3 || got[2] != "model-d" {
		t.Fatalf("add fallback must append model-d, got %v", got)
	}
	if app.FallbackCursor() != 2 {
		t.Fatalf("new fallback must become selected, cursor=%d", app.FallbackCursor())
	}

	// Move selected fallback up (Alt+Up equivalent is 'K' shift-up key)
	app.HandleKey("K")
	if got := roleFallbacks(app, "default", role); len(got) != 3 || got[1] != "model-d" || got[2] != "model-c" {
		t.Fatalf("move-up must swap selected fallback up, got %v", got)
	}
	// Move down again
	app.HandleKey("J")
	if got := roleFallbacks(app, "default", role); len(got) != 3 || got[2] != "model-d" {
		t.Fatalf("move-down must swap selected fallback down, got %v", got)
	}

	// Remove selected fallback with x
	app.HandleKey("x")
	if got := roleFallbacks(app, "default", role); len(got) != 2 || got[0] != "model-b" || got[1] != "model-c" {
		t.Fatalf("remove must drop selected fallback, got %v", got)
	}
	if app.FallbackCursor() != 1 {
		t.Fatalf("cursor must clamp to last fallback after remove, got %d", app.FallbackCursor())
	}

	// Clear all fallbacks with X
	app.HandleKey("X")
	if got := roleFallbacks(app, "default", role); len(got) != 0 {
		t.Fatalf("clear must empty fallbacks, got %v", got)
	}
	if app.FallbackCursor() != -1 {
		t.Fatalf("cursor must be -1 after clear, got %d", app.FallbackCursor())
	}

	// Persisted to disk
	pf, _, err := profiles.LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if got := pf.Profiles["default"][role].Fallbacks; len(got) != 0 {
		t.Fatalf("cleared fallbacks must persist, got %v", got)
	}
}

func TestTUIProfileManagement(t *testing.T) {
	catalog := []string{"model-a"}
	app, _ := newTUIApp(t, catalog)
	if app.Tab != TabModes || app.ActiveProfile != "default" {
		t.Fatalf("expected Modes tab on default profile, got tab=%d profile=%q", app.Tab, app.ActiveProfile)
	}

	// 'd' duplicates the active profile
	app.HandleKey("d")
	if _, ok := app.Profiles.Profiles["default-copy"]; !ok {
		t.Fatalf("duplicate must create default-copy, profiles=%v", app.ProfileNames)
	}
	// 'c' also duplicates with the next free suffix
	app.HandleKey("c")
	if _, ok := app.Profiles.Profiles["default-copy-2"]; !ok {
		t.Fatalf("second duplicate must create default-copy-2, profiles=%v", app.ProfileNames)
	}

	// 'r' opens the rename overlay pre-filled with the active name
	app.HandleKey("r")
	if app.Overlay != OverlayRenameProfile {
		t.Fatalf("expected OverlayRenameProfile, got %v", app.Overlay)
	}
	if app.RenameInput != "default" {
		t.Fatalf("rename input must prefill active profile, got %q", app.RenameInput)
	}
	for i := 0; i < len("default"); i++ {
		app.HandleKey(KeyBackspace)
	}
	for _, ch := range []Key{"r", "e", "n", "a", "m", "e", "d"} {
		app.HandleKey(ch)
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayNone || app.ActiveProfile != "renamed" {
		t.Fatalf("rename must activate the new name, overlay=%v active=%q", app.Overlay, app.ActiveProfile)
	}
	if _, ok := app.Profiles.Profiles["default"]; ok {
		t.Error("rename must remove the old profile")
	}

	// 'x' asks for confirmation before deleting a non-sole profile
	app.HandleKey("x")
	if app.Overlay != OverlayConfirmDeleteProfile {
		t.Fatalf("expected OverlayConfirmDeleteProfile, got %v", app.Overlay)
	}
	app.HandleKey(KeyEsc) // cancel
	if app.Overlay != OverlayNone {
		t.Fatalf("Esc must cancel delete confirmation, got %v", app.Overlay)
	}
	if _, ok := app.Profiles.Profiles["renamed"]; !ok {
		t.Fatal("cancelled delete must keep the profile")
	}
	app.HandleKey("x")
	app.HandleKey(KeyEnter) // confirm
	if app.Overlay != OverlayNone {
		t.Fatalf("confirm must close overlay, got %v", app.Overlay)
	}
	if _, ok := app.Profiles.Profiles["renamed"]; ok {
		t.Fatal("confirmed delete must remove the profile")
	}
	if app.ActiveProfile == "renamed" || app.ActiveProfile == "" {
		t.Fatalf("Active must move to a survivor after delete, got %q", app.ActiveProfile)
	}

	// Delete down to a single profile; further deletes are refused
	for len(app.ProfileNames) > 1 {
		app.HandleKey("x")
		app.HandleKey(KeyEnter)
	}
	if len(app.ProfileNames) != 1 {
		t.Fatalf("expected one profile left, got %v", app.ProfileNames)
	}
	sole := app.ActiveProfile
	app.HandleKey("x")
	if app.Overlay == OverlayConfirmDeleteProfile {
		t.Fatal("deleting the sole profile must not even ask")
	}
	if !app.ToastIsError || !strings.Contains(app.StatusToast, "last") {
		t.Fatalf("sole-profile delete must be refused with an error toast, got %q err=%v", app.StatusToast, app.ToastIsError)
	}
	if _, ok := app.Profiles.Profiles[sole]; !ok {
		t.Fatal("sole profile must survive the refused delete")
	}

	// Backspace also arms the delete confirmation on Modes tab
	app.HandleKey(KeyBackspace)
	if app.Overlay == OverlayConfirmDeleteProfile {
		t.Fatal("Backspace on sole profile must also be refused")
	}
}

func TestTUIMultiFallbackPreexistingSelectRemoveReorder(t *testing.T) {
	catalog := []string{"model-a", "model-b", "model-c", "model-d"}
	app, _ := newTUIApp(t, catalog)
	role := "gentle-ai-worker" // ValidRoles[1]
	setRoleFallbacks(t, app, "default", role, []string{"model-b", "model-c", "model-d"})
	app.Refresh()

	openRoleEditor(t, app, 1)
	// Pre-existing fallbacks are selectable immediately on open.
	if app.FallbackCursor() != 0 {
		t.Fatalf("expected first fallback selected on open, got %d", app.FallbackCursor())
	}
	app.HandleKey(KeyDown) // effort
	app.HandleKey(KeyDown) // fallbacks row

	// '[' / ']' move the fallback selection (h/l aliases too).
	app.HandleKey("[")
	if app.FallbackCursor() != 0 {
		t.Fatalf("'[' at first fallback must stay at 0, got %d", app.FallbackCursor())
	}
	app.HandleKey("]")
	if app.FallbackCursor() != 1 {
		t.Fatalf("']' must select next fallback, got %d", app.FallbackCursor())
	}
	app.HandleKey("l")
	if app.FallbackCursor() != 2 {
		t.Fatalf("'l' must select next fallback, got %d", app.FallbackCursor())
	}
	app.HandleKey("h")
	if app.FallbackCursor() != 1 {
		t.Fatalf("'h' must select previous fallback, got %d", app.FallbackCursor())
	}

	// 'x' removes the selected pre-existing fallback without adding one first.
	app.HandleKey("x")
	if got := roleFallbacks(app, "default", role); len(got) != 2 || got[0] != "model-b" || got[1] != "model-d" {
		t.Fatalf("remove must drop selected fallback model-c, got %v", got)
	}
	if app.FallbackCursor() != 1 {
		t.Fatalf("cursor must clamp after remove, got %d", app.FallbackCursor())
	}

	// 'K'/'J' reorder the selected pre-existing fallback immediately.
	app.HandleKey("K")
	if got := roleFallbacks(app, "default", role); len(got) != 2 || got[0] != "model-d" || got[1] != "model-b" {
		t.Fatalf("move-up must reorder pre-existing fallback, got %v", got)
	}
	app.HandleKey("J")
	if got := roleFallbacks(app, "default", role); len(got) != 2 || got[1] != "model-d" {
		t.Fatalf("move-down must reorder pre-existing fallback, got %v", got)
	}

	// Refresh keeps a valid selection; removing down to empty clamps to -1.
	app.Refresh()
	if app.FallbackCursor() < 0 || app.FallbackCursor() > 1 {
		t.Fatalf("Refresh must keep a valid fallback selection, got %d", app.FallbackCursor())
	}
	app.HandleKey("x")
	app.HandleKey("x")
	if got := roleFallbacks(app, "default", role); len(got) != 0 {
		t.Fatalf("expected all fallbacks removed, got %v", got)
	}
	if app.FallbackCursor() != -1 {
		t.Fatalf("empty fallbacks must report -1, got %d", app.FallbackCursor())
	}

	// A role with no fallbacks opens with no selection. Close the worker
	// editor first (cursor still on role index 1), then move up to explore.
	app.HandleKey(KeyEsc)
	if app.Overlay != OverlayNone {
		t.Fatalf("expected editor closed before reopening empty role, got %v", app.Overlay)
	}
	setRoleFallbacks(t, app, "default", "gentle-ai-explore", nil)
	app.Refresh()
	app.HandleKey(KeyUp)
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayRoleEditor || app.RoleEditorRole != "gentle-ai-explore" {
		t.Fatalf("expected RoleEditor for gentle-ai-explore, got overlay=%v role=%q", app.Overlay, app.RoleEditorRole)
	}
	if app.FallbackCursor() != -1 {
		t.Fatalf("empty role must open with no fallback selection, got %d", app.FallbackCursor())
	}
	if !strings.Contains(app.Render(), "[/]") {
		t.Error("role editor footer/render must document [ / ] fallback selection")
	}
}

func TestTUINewProfileRejectsInvalidName(t *testing.T) {
	catalog := []string{"model-a"}
	app, _ := newTUIApp(t, catalog)
	if app.Tab != TabModes {
		t.Fatalf("expected Modes tab, got %d", app.Tab)
	}
	// Open the New Profile overlay via the create row.
	for i := 0; i < 8; i++ {
		app.HandleKey(KeyDown)
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayNewProfile {
		t.Fatalf("expected OverlayNewProfile, got %v", app.Overlay)
	}
	for _, ch := range []string{"-", "b", "a", "d"} {
		app.HandleKey(Key(ch))
	}
	if app.NewProfileInput != "-bad" {
		t.Fatalf("expected typed input -bad, got %q", app.NewProfileInput)
	}
	app.HandleKey(KeyEnter)
	if app.Overlay != OverlayNone {
		t.Fatalf("invalid name must close overlay with error toast, got %v", app.Overlay)
	}
	if !app.ToastIsError || !strings.Contains(app.StatusToast, "invalid profile name") {
		t.Fatalf("expected invalid-name error toast, got %q err=%v", app.StatusToast, app.ToastIsError)
	}
	if _, ok := app.Profiles.Profiles["-bad"]; ok {
		t.Fatal("invalid profile must not be created")
	}
	if app.ActiveProfile != "default" {
		t.Fatalf("active profile must stay default, got %q", app.ActiveProfile)
	}
}

func TestTUIRenameAndDeleteSyncRepoPin(t *testing.T) {
	catalog := []string{"model-a"}

	t.Run("rename updates repo pin", func(t *testing.T) {
		app, repo := newTUIApp(t, catalog)
		if err := profiles.SetRepoPin(repo, "default"); err != nil {
			t.Fatal(err)
		}
		app.Refresh()
		if app.RepoPinned != "default" {
			t.Fatalf("expected repo pinned to default, got %q", app.RepoPinned)
		}
		app.HandleKey("r")
		if app.Overlay != OverlayRenameProfile {
			t.Fatalf("expected OverlayRenameProfile, got %v", app.Overlay)
		}
		for i := 0; i < len("default"); i++ {
			app.HandleKey(KeyBackspace)
		}
		for _, ch := range []Key{"p", "i", "n", "-", "r", "e", "n", "a", "m", "e", "d"} {
			app.HandleKey(ch)
		}
		app.HandleKey(KeyEnter)
		if app.ActiveProfile != "pin-renamed" {
			t.Fatalf("expected active pin-renamed, got %q (toast %q)", app.ActiveProfile, app.StatusToast)
		}
		if got := profiles.ReadRepoPin(repo); got != "pin-renamed" {
			t.Fatalf("TUI rename must update repo pin on disk, got %q", got)
		}
		if app.RepoPinned != "pin-renamed" {
			t.Fatalf("TUI rename must refresh RepoPinned, got %q", app.RepoPinned)
		}
	})

	t.Run("delete clears repo pin", func(t *testing.T) {
		app, repo := newTUIApp(t, catalog)
		app.HandleKey("d") // creates default-copy so delete is allowed
		if _, ok := app.Profiles.Profiles["default-copy"]; !ok {
			t.Fatalf("setup duplicate failed, profiles=%v toast=%q", app.ProfileNames, app.StatusToast)
		}
		if err := profiles.SetRepoPin(repo, "default"); err != nil {
			t.Fatal(err)
		}
		app.Refresh()
		app.HandleKey("x")
		if app.Overlay != OverlayConfirmDeleteProfile {
			t.Fatalf("expected OverlayConfirmDeleteProfile, got %v", app.Overlay)
		}
		app.HandleKey(KeyEnter)
		if _, ok := app.Profiles.Profiles["default"]; ok {
			t.Fatal("confirmed delete must remove default")
		}
		if got := profiles.ReadRepoPin(repo); got != "" {
			t.Fatalf("TUI delete must clear repo pin on disk (no dangling pin), got %q", got)
		}
		if app.RepoPinned != "" {
			t.Fatalf("TUI delete must refresh RepoPinned, got %q", app.RepoPinned)
		}
	})
}

func TestTUISaveFailureRestoresProfilesFromDisk(t *testing.T) {
	catalog := []string{"model-a", "model-b"}
	setup := func(t *testing.T) (*App, string, string) {
		t.Helper()
		stateDir := t.TempDir()
		t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/unreachable")
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		repo := initTUIRepo(t)
		app := NewApp(repo, catalog, true)
		app.SetSize(92, 28)
		if err := profiles.SaveProfiles(app.Profiles); err != nil {
			t.Fatal(err)
		}
		return app, repo, stateDir
	}
	makeReadOnly := func(t *testing.T, stateDir string) {
		t.Helper()
		if err := os.Chmod(stateDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })
	}

	t.Run("duplicate", func(t *testing.T) {
		app, _, stateDir := setup(t)
		makeReadOnly(t, stateDir)
		app.HandleKey("d")
		if !app.ToastIsError {
			t.Fatalf("expected error toast on save failure, got %q", app.StatusToast)
		}
		if _, ok := app.Profiles.Profiles["default-copy"]; ok {
			t.Fatal("failed duplicate save must restore a.Profiles from disk (no default-copy)")
		}
		if len(app.ProfileNames) != 1 || app.ProfileNames[0] != "default" {
			t.Fatalf("ProfileNames must reflect disk state, got %v", app.ProfileNames)
		}
	})

	t.Run("rename", func(t *testing.T) {
		app, _, stateDir := setup(t)
		makeReadOnly(t, stateDir)
		app.HandleKey("r")
		for i := 0; i < len("default"); i++ {
			app.HandleKey(KeyBackspace)
		}
		for _, ch := range []Key{"r", "e", "n", "a", "m", "e", "d", "2"} {
			app.HandleKey(ch)
		}
		app.HandleKey(KeyEnter)
		if !app.ToastIsError {
			t.Fatalf("expected error toast on save failure, got %q", app.StatusToast)
		}
		if _, ok := app.Profiles.Profiles["default"]; !ok {
			t.Fatal("failed rename save must restore a.Profiles from disk (default must survive)")
		}
		if _, ok := app.Profiles.Profiles["renamed2"]; ok {
			t.Fatal("failed rename save must not leave renamed2 in memory")
		}
		if app.ActiveProfile != "default" {
			t.Fatalf("active must stay default after failed rename save, got %q", app.ActiveProfile)
		}
	})

	t.Run("delete", func(t *testing.T) {
		app, _, stateDir := setup(t)
		app.HandleKey("d") // default-copy persisted before read-only
		if _, ok := app.Profiles.Profiles["default-copy"]; !ok {
			t.Fatalf("setup duplicate failed, profiles=%v", app.ProfileNames)
		}
		makeReadOnly(t, stateDir)
		app.HandleKey("x")
		app.HandleKey(KeyEnter)
		if !app.ToastIsError {
			t.Fatalf("expected error toast on save failure, got %q", app.StatusToast)
		}
		if _, ok := app.Profiles.Profiles["default"]; !ok {
			t.Fatal("failed delete save must restore a.Profiles from disk (default must survive)")
		}
	})

	t.Run("fallback edit", func(t *testing.T) {
		app, _, stateDir := setup(t)
		setRoleFallbacks(t, app, "default", "gentle-ai-worker", []string{"model-b"})
		app.Refresh()
		makeReadOnly(t, stateDir)
		openRoleEditor(t, app, 1)
		app.HandleKey(KeyDown) // effort
		app.HandleKey(KeyDown) // fallbacks row
		app.HandleKey("X")     // clear fallbacks -> save must fail
		if !app.ToastIsError {
			t.Fatalf("expected error toast on save failure, got %q", app.StatusToast)
		}
		if got := roleFallbacks(app, "default", "gentle-ai-worker"); len(got) != 1 || got[0] != "model-b" {
			t.Fatalf("failed fallback save must restore fallbacks from disk, got %v", got)
		}
	})
}

func TestTUIDuplicateLongNameBoundedTo64(t *testing.T) {
	catalog := []string{"model-a"}
	app, _ := newTUIApp(t, catalog)
	longName := strings.Repeat("a", 64)
	pf := app.Profiles
	if err := profiles.DuplicateProfile(pf, "default", longName); err != nil {
		t.Fatal(err)
	}
	pf.Active = longName
	if err := profiles.SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}
	app.Refresh()
	if app.ActiveProfile != longName {
		t.Fatalf("expected active %q, got %q", longName, app.ActiveProfile)
	}

	app.HandleKey("d")
	if app.ToastIsError {
		t.Fatalf("duplicating a 64-char profile must succeed, got error toast %q", app.StatusToast)
	}
	first := strings.Repeat("a", 59) + "-copy"
	if len(first) != 64 {
		t.Fatalf("test bug: first candidate len=%d", len(first))
	}
	if err := profiles.ValidateProfileName(first); err != nil {
		t.Fatalf("first duplicate name must be valid: %v", err)
	}
	if _, ok := app.Profiles.Profiles[first]; !ok {
		t.Fatalf("expected truncated duplicate %q (len %d), profiles=%v toast=%q", first, len(first), app.ProfileNames, app.StatusToast)
	}

	app.HandleKey("d")
	if app.ToastIsError {
		t.Fatalf("second duplicate of 64-char profile must succeed, got error toast %q", app.StatusToast)
	}
	second := strings.Repeat("a", 57) + "-copy-2"
	if len(second) != 64 {
		t.Fatalf("test bug: second candidate len=%d", len(second))
	}
	if err := profiles.ValidateProfileName(second); err != nil {
		t.Fatalf("second duplicate name must be valid: %v", err)
	}
	if _, ok := app.Profiles.Profiles[second]; !ok {
		t.Fatalf("expected truncated duplicate %q, profiles=%v toast=%q", second, app.ProfileNames, app.StatusToast)
	}
	for _, name := range app.ProfileNames {
		if len(name) > 64 {
			t.Errorf("profile name %q exceeds 64 chars", name)
		}
	}
}

func findRenderLine(rendered, needle string) string {
	for _, line := range strings.Split(rendered, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

func TestTUIResponseStyleControls(t *testing.T) {
	catalog := []string{"model-a"}

	t.Run("header and tab 1 render style controls and option ordering", func(t *testing.T) {
		app, _ := newTUIApp(t, catalog)
		rendered := app.Render()
		for _, want := range []string{"Style:", "normal (default)", "Profile Style", "This Repo Style"} {
			if !strings.Contains(rendered, want) {
				t.Errorf("expected %q in TUI render:\n%s", want, rendered)
			}
		}

		profLine := findRenderLine(rendered, "Profile Style")
		if !strings.Contains(profLine, "[● normal]") {
			t.Errorf("expected active pill [● normal] on Profile Style line, got %q", profLine)
		}
		if idxN, idxP := strings.Index(profLine, "normal"), strings.Index(profLine, "plain"); idxN < 0 || idxP <= idxN {
			t.Errorf("expected Profile Style order normal -> plain, got %q", profLine)
		}

		repoLine := findRenderLine(rendered, "This Repo Style")
		if !strings.Contains(repoLine, "[● inherit]") {
			t.Errorf("expected active pill [● inherit] on This Repo Style line, got %q", repoLine)
		}
		idxI := strings.Index(repoLine, "inherit")
		idxN := strings.Index(repoLine, "normal")
		idxP := strings.Index(repoLine, "plain")
		if idxI < 0 || idxN <= idxI || idxP <= idxN {
			t.Errorf("expected This Repo Style order inherit -> normal -> plain, got %q", repoLine)
		}
	})

	t.Run("toggle profile style first without prior workflow sets organic and passes export round-trip", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/unreachable")
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		repo := initTUIRepo(t)

		// Persist a profile with no Workflow entry at all.
		pf := profiles.DefaultProfiles()
		pf.Workflow = nil
		if err := profiles.SaveProfiles(pf); err != nil {
			t.Fatal(err)
		}

		app := NewApp(repo, catalog, true)
		if _, hasWF := app.Profiles.Workflow["default"]; hasWF {
			t.Fatalf("setup bug: expected no prior Workflow entry for default, got %+v", app.Profiles.Workflow)
		}

		// Row 3: Profile Style (normal -> plain)
		for i := 0; i < 3; i++ {
			app.HandleKey(KeyDown)
		}
		app.HandleKey(KeyEnter)
		if app.ToastIsError {
			t.Fatalf("unexpected error toast toggling Profile Style: %q", app.StatusToast)
		}

		reloaded, _, err := profiles.LoadProfiles()
		if err != nil {
			t.Fatal(err)
		}
		wf, ok := reloaded.Workflow["default"]
		if !ok {
			t.Fatal("expected Workflow entry for default after toggling Profile Style")
		}
		if wf.OrchestratorMode != profiles.ModeOrganic || wf.ResponseStyle != profiles.StylePlain {
			t.Fatalf("expected persisted workflow {organic, plain}, got %+v", wf)
		}

		// Verify raw JSON key name orchestratorMode is present and non-empty.
		raw, err := os.ReadFile(filepath.Join(stateDir, "profiles.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"orchestratorMode": "organic"`) {
			t.Fatalf("expected orchestratorMode: organic in profiles.json, got:\n%s", string(raw))
		}

		// Export/import round-trip must pass.
		payload, err := profiles.BuildExportPayload(reloaded, "default")
		if err != nil {
			t.Fatalf("BuildExportPayload failed: %v", err)
		}
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal export payload failed: %v", err)
		}
		parsed, err := profiles.ParseExportPayload(data)
		if err != nil {
			t.Fatalf("ParseExportPayload failed: %v", err)
		}
		if parsed.Workflow == nil || parsed.Workflow.OrchestratorMode != profiles.ModeOrganic || parsed.Workflow.ResponseStyle != profiles.StylePlain {
			t.Fatalf("unexpected round-tripped workflow: %+v", parsed.Workflow)
		}

		// Active pill reflects plain.
		if profLine := findRenderLine(app.Render(), "Profile Style"); !strings.Contains(profLine, "[● plain]") {
			t.Errorf("expected active pill [● plain] on Profile Style line, got %q", profLine)
		}
	})

	t.Run("toggle profile style preserves concurrent disk edits and fails closed on corrupt profiles.json", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/unreachable")
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		repo := initTUIRepo(t)

		app := NewApp(repo, catalog, true)
		if err := profiles.SaveProfiles(app.Profiles); err != nil {
			t.Fatal(err)
		}

		// Simulate a concurrent CLI edit after TUI cached app.Profiles.
		diskPF, _, err := profiles.LoadProfiles()
		if err != nil {
			t.Fatal(err)
		}
		if err := profiles.DuplicateProfile(diskPF, "default", "cli-added"); err != nil {
			t.Fatal(err)
		}
		if err := profiles.SaveProfiles(diskPF); err != nil {
			t.Fatal(err)
		}

		for i := 0; i < 3; i++ {
			app.HandleKey(KeyDown)
		}
		app.HandleKey(KeyEnter)
		if app.ToastIsError {
			t.Fatalf("unexpected error toast: %q", app.StatusToast)
		}
		if _, ok := app.Profiles.Profiles["cli-added"]; !ok {
			t.Fatalf("expected concurrent CLI profile cli-added preserved, got %v", app.ProfileNames)
		}
		if app.Profiles.Workflow["default"].ResponseStyle != profiles.StylePlain {
			t.Fatalf("expected profile style plain, got %+v", app.Profiles.Workflow["default"])
		}

		// Corrupt profiles.json on disk: toggling Profile Style must fail closed without overwriting.
		profilesFile := filepath.Join(stateDir, "profiles.json")
		corrupt := []byte("{not-json")
		if err := os.WriteFile(profilesFile, corrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		app.HandleKey(KeyEnter)
		if !app.ToastIsError {
			t.Fatalf("expected error toast on corrupt profiles.json, got %q", app.StatusToast)
		}
		after, err := os.ReadFile(profilesFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(corrupt) {
			t.Fatalf("corrupt profiles.json was overwritten: got %q", string(after))
		}
	})

	t.Run("toggle profile style preserves orchestrator mode and vice versa", func(t *testing.T) {
		app, _ := newTUIApp(t, catalog)
		// Row 1: switch Profile Mode organic -> full-delegation
		app.HandleKey(KeyDown)
		app.HandleKey(KeyEnter)
		if got := app.Profiles.Workflow["default"].OrchestratorMode; got != profiles.ModeFullDelegation {
			t.Fatalf("expected profile mode full-delegation, got %q", got)
		}

		// Row 3: switch Profile Style normal -> plain, preserving OrchestratorMode
		app.HandleKey(KeyDown) // row 2: This Repo Mode
		app.HandleKey(KeyDown) // row 3: Profile Style
		app.HandleKey(KeyEnter)
		if got := app.Profiles.Workflow["default"].ResponseStyle; got != profiles.StylePlain {
			t.Fatalf("expected profile style plain, got %q", got)
		}
		if got := app.Profiles.Workflow["default"].OrchestratorMode; got != profiles.ModeFullDelegation {
			t.Fatalf("toggling Profile Style clobbered OrchestratorMode: got %q", got)
		}
		if app.EffectiveStyle.Style != profiles.StylePlain || app.EffectiveStyle.Source != "profile:default" {
			t.Fatalf("unexpected EffectiveStyle after toggle: %+v", app.EffectiveStyle)
		}
		renderedPlain := app.Render()
		if !strings.Contains(renderedPlain, "plain (profile:default)") {
			t.Errorf("expected header to reflect plain (profile:default):\n%s", renderedPlain)
		}
		if profLine := findRenderLine(renderedPlain, "Profile Style"); !strings.Contains(profLine, "[● plain]") {
			t.Errorf("expected active pill [● plain] on Profile Style line, got %q", profLine)
		}

		// Verify persisted to disk
		pf, _, err := profiles.LoadProfiles()
		if err != nil {
			t.Fatal(err)
		}
		if wf := pf.Workflow["default"]; wf.ResponseStyle != profiles.StylePlain || wf.OrchestratorMode != profiles.ModeFullDelegation {
			t.Fatalf("unexpected persisted workflow: %+v", wf)
		}

		// Row 1: toggle Profile Mode full-delegation -> organic, preserving ResponseStyle
		app.HandleKey(KeyUp) // row 2: This Repo Mode
		app.HandleKey(KeyUp) // row 1: Profile Mode
		app.HandleKey(KeySpace)
		if got := app.Profiles.Workflow["default"].OrchestratorMode; got != profiles.ModeOrganic {
			t.Fatalf("expected profile mode organic, got %q", got)
		}
		if got := app.Profiles.Workflow["default"].ResponseStyle; got != profiles.StylePlain {
			t.Fatalf("toggling Profile Mode clobbered ResponseStyle: got %q", got)
		}

		// Row 3: toggle Profile Style back plain -> normal via Left key and verify disk persistence
		app.HandleKey(KeyDown) // row 2
		app.HandleKey(KeyDown) // row 3
		app.HandleKey(KeyLeft)
		if got := app.Profiles.Workflow["default"].ResponseStyle; got != profiles.StyleNormal {
			t.Fatalf("expected profile style normal, got %q", got)
		}
		if got := app.Profiles.Workflow["default"].OrchestratorMode; got != profiles.ModeOrganic {
			t.Fatalf("toggling Profile Style back clobbered OrchestratorMode: got %q", got)
		}
		pf, _, err = profiles.LoadProfiles()
		if err != nil {
			t.Fatal(err)
		}
		if wf := pf.Workflow["default"]; wf.ResponseStyle != profiles.StyleNormal || wf.OrchestratorMode != profiles.ModeOrganic {
			t.Fatalf("expected persisted workflow {organic, normal} after plain->normal, got %+v", wf)
		}
		if profLine := findRenderLine(app.Render(), "Profile Style"); !strings.Contains(profLine, "[● normal]") {
			t.Errorf("expected active pill [● normal] on Profile Style line after plain->normal, got %q", profLine)
		}
	})

	t.Run("cycle this repo style writes and clears response-style.json", func(t *testing.T) {
		app, repo := newTUIApp(t, catalog)
		stylePath := filepath.Join(repo, ".git", "gentle-odd", "response-style.json")

		// Set active profile to plain so clearing repo override falls back to plain profile.
		if err := profiles.SetProfileStyle("default", profiles.StylePlain); err != nil {
			t.Fatal(err)
		}
		app.Refresh()

		// Move to row 4: This Repo Style
		for i := 0; i < 4; i++ {
			app.HandleKey(KeyDown)
		}

		if repoLine := findRenderLine(app.Render(), "This Repo Style"); !strings.Contains(repoLine, "[● inherit]") {
			t.Errorf("expected active pill [● inherit] initially, got %q", repoLine)
		}

		// "" (inherit) -> normal
		app.HandleKey(KeyRight)
		if !app.RepoStyleSet || app.RepoStyle != profiles.StyleNormal {
			t.Fatalf("expected repo style normal, got set=%v style=%q", app.RepoStyleSet, app.RepoStyle)
		}
		if app.EffectiveStyle.Style != profiles.StyleNormal || app.EffectiveStyle.Source != "repo" {
			t.Fatalf("unexpected EffectiveStyle: %+v", app.EffectiveStyle)
		}
		data, err := os.ReadFile(stylePath)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", stylePath, err)
		}
		if !strings.Contains(string(data), `"normal"`) {
			t.Fatalf("expected normal in %s, got %s", stylePath, string(data))
		}
		renderedNormal := app.Render()
		if !strings.Contains(renderedNormal, "normal (repo)") {
			t.Errorf("expected header to reflect normal (repo):\n%s", renderedNormal)
		}
		if repoLine := findRenderLine(renderedNormal, "This Repo Style"); !strings.Contains(repoLine, "[● normal]") {
			t.Errorf("expected active pill [● normal] on This Repo Style line, got %q", repoLine)
		}

		// normal -> plain
		app.HandleKey(KeyEnter)
		if !app.RepoStyleSet || app.RepoStyle != profiles.StylePlain {
			t.Fatalf("expected repo style plain, got set=%v style=%q", app.RepoStyleSet, app.RepoStyle)
		}
		data, err = os.ReadFile(stylePath)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", stylePath, err)
		}
		if !strings.Contains(string(data), `"plain"`) {
			t.Fatalf("expected plain in %s, got %s", stylePath, string(data))
		}
		renderedPlain := app.Render()
		if !strings.Contains(renderedPlain, "plain (repo)") {
			t.Errorf("expected header to reflect plain (repo):\n%s", renderedPlain)
		}
		if repoLine := findRenderLine(renderedPlain, "This Repo Style"); !strings.Contains(repoLine, "[● plain]") {
			t.Errorf("expected active pill [● plain] on This Repo Style line, got %q", repoLine)
		}

		// plain -> "" (inherit), file removed, falls back to plain profile
		app.HandleKey(KeySpace)
		if app.RepoStyleSet || app.RepoStyle != "" {
			t.Fatalf("expected repo style cleared, got set=%v style=%q", app.RepoStyleSet, app.RepoStyle)
		}
		if _, err := os.Stat(stylePath); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed after cycling back to inherit, err=%v", stylePath, err)
		}
		if app.EffectiveStyle.Style != profiles.StylePlain || app.EffectiveStyle.Source != "profile:default" {
			t.Fatalf("expected fallback to plain profile:default after clear, got %+v", app.EffectiveStyle)
		}
		if repoLine := findRenderLine(app.Render(), "This Repo Style"); !strings.Contains(repoLine, "[● inherit]") {
			t.Errorf("expected active pill [● inherit] after clear, got %q", repoLine)
		}

		// Reverse cycle: "" (inherit) -> plain via Left key
		app.HandleKey(KeyLeft)
		if !app.RepoStyleSet || app.RepoStyle != profiles.StylePlain {
			t.Fatalf("expected reverse cycle to plain, got set=%v style=%q", app.RepoStyleSet, app.RepoStyle)
		}
		if repoLine := findRenderLine(app.Render(), "This Repo Style"); !strings.Contains(repoLine, "[● plain]") {
			t.Errorf("expected active pill [● plain] after reverse cycle, got %q", repoLine)
		}
	})

	t.Run("corrupt repo response-style.json preserves profile fallback and surfaces warning", func(t *testing.T) {
		app, repo := newTUIApp(t, catalog)
		if err := profiles.SetProfileStyle("default", profiles.StylePlain); err != nil {
			t.Fatal(err)
		}
		styleDir := filepath.Join(repo, ".git", "gentle-odd")
		if err := os.MkdirAll(styleDir, 0o700); err != nil {
			t.Fatal(err)
		}
		stylePath := filepath.Join(styleDir, "response-style.json")
		if err := os.WriteFile(stylePath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}

		app.StatusToast = ""
		app.ToastIsError = false
		app.Refresh()

		if app.RepoStyleSet || app.RepoStyle != "" {
			t.Fatalf("expected RepoStyle cleared on corrupt file, got set=%v style=%q", app.RepoStyleSet, app.RepoStyle)
		}
		if app.EffectiveStyle.Style != profiles.StylePlain || app.EffectiveStyle.Source != "profile:default" {
			t.Fatalf("expected fallback to plain (profile:default), got %+v", app.EffectiveStyle)
		}
		if app.ToastIsError {
			t.Fatalf("expected non-fatal warning (ToastIsError=false), got toast=%q", app.StatusToast)
		}
		if !strings.Contains(strings.ToLower(app.StatusToast), "warning") || !strings.Contains(app.StatusToast, "response-style") {
			t.Fatalf("expected warning mentioning response-style in StatusToast, got %q", app.StatusToast)
		}

		// A higher-priority error toast already set must not be overwritten by the warning.
		app.setToast("primary error", true)
		app.Refresh()
		if !app.ToastIsError || app.StatusToast != "primary error" {
			t.Fatalf("expected primary error preserved on Refresh, got %q err=%v", app.StatusToast, app.ToastIsError)
		}
	})

	t.Run("this repo style outside git repo reports error", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/unreachable")
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		nonGit := t.TempDir()
		app := NewApp(nonGit, catalog, true)
		for i := 0; i < 4; i++ {
			app.HandleKey(KeyDown)
		}
		app.HandleKey(KeyEnter)
		if !app.ToastIsError || !strings.Contains(app.StatusToast, "git repository") {
			t.Fatalf("expected git repository error toast, got %q err=%v", app.StatusToast, app.ToastIsError)
		}
	})

	t.Run("new profile overlay preserves active response style and defaults empty mode to organic", func(t *testing.T) {
		app, _ := newTUIApp(t, catalog)
		if err := profiles.SetProfileStyle("default", profiles.StylePlain); err != nil {
			t.Fatal(err)
		}
		app.Refresh()
		if app.EffectiveStyle.Style != profiles.StylePlain {
			t.Fatalf("expected refreshed style plain, got %+v", app.EffectiveStyle)
		}
		for i := 0; i < 8; i++ {
			app.HandleKey(KeyDown)
		}
		app.HandleKey(KeyEnter)
		if app.Overlay != OverlayNewProfile {
			t.Fatalf("expected OverlayNewProfile, got %v", app.Overlay)
		}
		app.NewProfileMode = ""
		for _, ch := range []Key{"p", "l", "a", "i", "n", "p"} {
			app.HandleKey(ch)
		}
		app.HandleKey(KeyEnter)
		if app.ActiveProfile != "plainp" {
			t.Fatalf("expected active profile plainp, got %q (toast %q)", app.ActiveProfile, app.StatusToast)
		}
		wf := app.Profiles.Workflow["plainp"]
		if wf.ResponseStyle != profiles.StylePlain {
			t.Fatalf("new profile must preserve ResponseStyle plain, got %q", wf.ResponseStyle)
		}
		if wf.OrchestratorMode != profiles.ModeOrganic {
			t.Fatalf("new profile with empty NewProfileMode must default OrchestratorMode to organic, got %q", wf.OrchestratorMode)
		}
	})

	t.Run("save failure on profile style restores disk state", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/unreachable")
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		repo := initTUIRepo(t)
		app := NewApp(repo, catalog, true)
		if err := profiles.SaveProfiles(app.Profiles); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(stateDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

		for i := 0; i < 3; i++ {
			app.HandleKey(KeyDown)
		}
		app.HandleKey(KeyEnter)
		if !app.ToastIsError {
			t.Fatalf("expected error toast on save failure, got %q", app.StatusToast)
		}
		if got := app.Profiles.Workflow["default"].ResponseStyle; got != "" {
			t.Fatalf("expected ResponseStyle restored from disk on save failure, got %q", got)
		}
	})
}
