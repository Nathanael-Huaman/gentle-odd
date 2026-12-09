package profiles

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v %s", err, string(out))
	}
	return dir
}

func TestProfileModesAndPrecedence(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	repo := initTestRepo(t)

	// Default mode is organic and does not write files
	m := ResolveEffectiveMode(repo)
	if m.Mode != ModeOrganic {
		t.Fatalf("expected default organic, got %+v", m)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "profiles.json")); !os.IsNotExist(err) {
		t.Error("expected read-only ResolveEffectiveMode not to create profiles.json")
	}

	// Create a full-delegation profile and customize a role
	if err := RunCLI([]string{"create", "strict-fd", "--mode", ModeFullDelegation}); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if err := RunCLI([]string{"set-role", "gentle-ai-explore", "--profile", "strict-fd", "--model", "gemini-4-carbon-low", "--effort", "low", "--fallback", "gemini-4-hydrogen-low"}); err != nil {
		t.Fatalf("set-role failed: %v", err)
	}
	if err := RunCLI([]string{"pin", "strict-fd", "--cwd", repo}); err != nil {
		t.Fatalf("pin failed: %v", err)
	}

	m = ResolveEffectiveMode(repo)
	if m.Mode != ModeFullDelegation || m.Profile != "strict-fd" {
		t.Fatalf("expected full-delegation via pinned profile, got %+v", m)
	}

	// Role resolution uses pinned profile unless CLI override is supplied
	r, err := ResolveRole(repo, "gentle-ai-explore", "", "")
	if err != nil {
		t.Fatalf("ResolveRole failed: %v", err)
	}
	if r.Model != "gemini-4-carbon-low" || r.Source != "repo-pin" || len(r.Fallbacks) != 1 {
		t.Fatalf("unexpected resolved role: %+v", r)
	}

	rOverride, err := ResolveRole(repo, "gentle-ai-explore", "claude-opus-5-5-high", "high")
	if err != nil {
		t.Fatalf("ResolveRole override failed: %v", err)
	}
	if rOverride.Model != "claude-opus-5-5-high" || rOverride.Effort != "high" || rOverride.Source != "cli-override" {
		t.Fatalf("unexpected CLI override role: %+v", rOverride)
	}

	// Repo mode override wins over profile mode
	if err := RunCLI([]string{"mode", "set", ModeOrganic, "--scope", "repo", "--cwd", repo}); err != nil {
		t.Fatalf("repo mode set failed: %v", err)
	}
	m = ResolveEffectiveMode(repo)
	if m.Mode != ModeOrganic || m.Source != "repo" {
		t.Fatalf("expected repo organic override, got %+v", m)
	}
}

func TestGlobalStateDirIgnoresPluginData(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", "")
	t.Setenv("PLUGIN_DATA", filepath.Join(t.TempDir(), "plugin-data-isolated"))

	got := GlobalStateDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	want := filepath.Join(home, ".gemini", "config", "plugins", "gentle-odd", ".state")
	if got != want {
		t.Fatalf("GlobalStateDir() must ignore PLUGIN_DATA so hooks and CLI/TUI share state: got %q, want %q", got, want)
	}
}
