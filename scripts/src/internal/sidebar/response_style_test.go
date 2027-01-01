package sidebar

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/profiles"
)

func initTestGitRepoForStyle(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Tester")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")
	return repo
}

func TestResponseStyleLabel(t *testing.T) {
	cases := []struct {
		lang  string
		style string
		want  string
	}{
		{LangEN, profiles.StyleNormal, "normal"},
		{LangEN, profiles.StylePlain, "plain"},
		{LangEN, "", "normal"},
		{LangES, profiles.StyleNormal, "normal"},
		{LangES, profiles.StylePlain, "simple"},
		{LangES, "", "normal"},
	}
	for _, tc := range cases {
		if got := ResponseStyleLabel(tc.lang, tc.style); got != tc.want {
			t.Errorf("ResponseStyleLabel(%q, %q) = %q, want %q", tc.lang, tc.style, got, tc.want)
		}
	}
}

func TestCollectSnapshotPopulatesResponseStyle(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")

	repo := initTestGitRepoForStyle(t)

	// Default when nothing is configured
	snapDef := CollectSnapshot(context.Background(), repo, CollectOptions{CacheOnlyQuota: true})
	if snapDef.ResponseStyle != profiles.StyleNormal {
		t.Fatalf("default ResponseStyle = %q, want %q", snapDef.ResponseStyle, profiles.StyleNormal)
	}
	if snapDef.ResponseStyleSource != "default" {
		t.Fatalf("default ResponseStyleSource = %q, want %q", snapDef.ResponseStyleSource, "default")
	}

	// Profile override
	if err := profiles.SetProfileStyle("default", profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	snapProf := CollectSnapshot(context.Background(), repo, CollectOptions{CacheOnlyQuota: true})
	if snapProf.ResponseStyle != profiles.StylePlain {
		t.Fatalf("profile ResponseStyle = %q, want %q", snapProf.ResponseStyle, profiles.StylePlain)
	}
	if snapProf.ResponseStyleSource != "profile:default" {
		t.Fatalf("profile ResponseStyleSource = %q, want %q", snapProf.ResponseStyleSource, "profile:default")
	}
	if snapProf.ResponseStyleProfile != "default" {
		t.Fatalf("profile ResponseStyleProfile = %q, want %q", snapProf.ResponseStyleProfile, "default")
	}

	// Repo override wins over profile
	if err := profiles.SetRepoStyle(repo, profiles.StyleNormal); err != nil {
		t.Fatal(err)
	}
	snapRepo := CollectSnapshot(context.Background(), repo, CollectOptions{CacheOnlyQuota: true})
	if snapRepo.ResponseStyle != profiles.StyleNormal {
		t.Fatalf("repo ResponseStyle = %q, want %q", snapRepo.ResponseStyle, profiles.StyleNormal)
	}
	if snapRepo.ResponseStyleSource != "repo" {
		t.Fatalf("repo ResponseStyleSource = %q, want %q", snapRepo.ResponseStyleSource, "repo")
	}
}

func TestRenderResponseStyleIndicatorAndFooterWidths(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		lang       string
		mode       string
		style      string
		width      int
		wantHeader string
		wantFooter string
		accent     bool
	}{
		{
			name:       "en_normal_wide",
			lang:       LangEN,
			mode:       profiles.ModeFullDelegation,
			style:      profiles.StyleNormal,
			width:      64,
			wantHeader: "✿ Gentle ODD · full-delegation · normal",
			wantFooter: "t normal",
		},
		{
			name:       "en_plain_default_width",
			lang:       LangEN,
			mode:       profiles.ModeFullDelegation,
			style:      profiles.StylePlain,
			width:      50,
			wantHeader: "✿ Gentle ODD · full-delegation · plain",
			wantFooter: "t plain",
			accent:     true,
		},
		{
			name:       "es_simple_wide",
			lang:       LangES,
			mode:       profiles.ModeFullDelegation,
			style:      profiles.StylePlain,
			width:      58,
			wantHeader: "✿ Gentle ODD · full-delegation · simple",
			wantFooter: "t simple",
			accent:     true,
		},
		{
			name:       "es_normal_narrow",
			lang:       LangES,
			mode:       profiles.ModeFullDelegation,
			style:      profiles.StyleNormal,
			width:      38,
			wantHeader: "normal",
			wantFooter: "t normal",
		},
		{
			name:       "en_plain_narrow",
			lang:       LangEN,
			mode:       profiles.ModeFullDelegation,
			style:      profiles.StylePlain,
			width:      38,
			wantHeader: "plain",
			wantFooter: "t plain",
			accent:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := sampleSnapshot(now)
			snap.Mode = tc.mode
			snap.ResponseStyle = tc.style

			plain := Render(snap, ViewState{Width: tc.width, Lang: tc.lang}, false)
			lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
			if len(lines) < 3 {
				t.Fatalf("unexpected short frame:\n%s", plain)
			}
			for i, ln := range lines {
				if gotW := cliout.VisibleLen(ln); gotW != tc.width {
					t.Fatalf("line %d visible len = %d, want %d: %q", i, gotW, tc.width, ln)
				}
			}
			if !strings.Contains(lines[0], tc.wantHeader) {
				t.Fatalf("top border %q missing %q", lines[0], tc.wantHeader)
			}
			footerLine := lines[len(lines)-2]
			if !strings.Contains(footerLine, tc.wantFooter) {
				t.Fatalf("footer %q missing %q", footerLine, tc.wantFooter)
			}
			if !strings.Contains(footerLine, "l") {
				t.Fatalf("footer %q missing 'l' hint", footerLine)
			}

			colored := Render(snap, ViewState{Width: tc.width, Lang: tc.lang}, true)
			if stripped := cliout.StripANSI(colored); stripped != plain {
				t.Fatalf("color vs plain mismatch:\nplain:\n%s\nstripped:\n%s", plain, stripped)
			}
			if tc.accent {
				cTop := strings.Split(strings.TrimSuffix(colored, "\n"), "\n")[0]
				if !strings.Contains(cTop, cliout.Amber) {
					t.Fatalf("expected amber accent styling for plain/simple in %q", cTop)
				}
			}
		})
	}

	// Very narrow footer helper collapses cleanly to `t` without overflowing innerW.
	for _, lang := range []string{LangEN, LangES} {
		for _, innerW := range []int{20, 27, 30, 34, 46, 54, 60} {
			got := footerTextForLangStyle(innerW, lang, profiles.StylePlain)
			if cliout.VisibleLen(got) > innerW {
				t.Fatalf("footerTextForLangStyle(%d, %q, plain) = %q (len %d) overflows %d", innerW, lang, got, cliout.VisibleLen(got), innerW)
			}
			if !strings.Contains(got, "t") || !strings.Contains(got, "l") {
				t.Fatalf("footerTextForLangStyle(%d, %q, plain) = %q missing 't' or 'l'", innerW, lang, got)
			}
		}
	}
}

func TestWatchKeyToggleResponseStyleProfileAndRepoScopes(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initTestGitRepoForStyle(t)

	// Seed profile with full-delegation so we verify OrchestratorMode is preserved.
	pf := profiles.DefaultProfiles()
	pf.Workflow["default"] = profiles.ProfileWorkflow{
		OrchestratorMode: profiles.ModeFullDelegation,
		ResponseStyle:    profiles.StyleNormal,
	}
	if err := profiles.SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}

	view := ViewState{RepoRoot: repo}

	// 1) Profile scope: 't' toggles normal -> plain
	quit, refresh := applyWatchKey(&view, "t", 0)
	if quit || !refresh {
		t.Fatalf("expected 't' to return quit=false, refresh=true; got quit=%v refresh=%v", quit, refresh)
	}
	eff, err := profiles.ResolveEffectiveStyle(repo)
	if err != nil {
		t.Fatal(err)
	}
	if eff.Style != profiles.StylePlain || eff.Source != "profile:default" {
		t.Fatalf("after 't' in profile scope: got %+v, want plain from profile:default", eff)
	}
	if mode := profiles.ResolveEffectiveMode(repo); mode.Mode != profiles.ModeFullDelegation {
		t.Fatalf("OrchestratorMode was clobbered: got %+v, want %q", mode, profiles.ModeFullDelegation)
	}

	// 2) Profile scope: 'T' toggles plain -> normal
	quit, refresh = applyWatchKey(&view, "T", 0)
	if quit || !refresh {
		t.Fatalf("expected 'T' to return quit=false, refresh=true; got quit=%v refresh=%v", quit, refresh)
	}
	eff, err = profiles.ResolveEffectiveStyle(repo)
	if err != nil {
		t.Fatal(err)
	}
	if eff.Style != profiles.StyleNormal || eff.Source != "profile:default" {
		t.Fatalf("after 'T' in profile scope: got %+v, want normal from profile:default", eff)
	}

	// 3) Repo override scope: repo pinned to normal while profile is plain.
	// Pressing 't' MUST flip the repo override to plain (never shadowed!).
	if err := profiles.SetProfileStyle("default", profiles.StylePlain); err != nil {
		t.Fatal(err)
	}
	if err := profiles.SetRepoStyle(repo, profiles.StyleNormal); err != nil {
		t.Fatal(err)
	}

	quit, refresh = applyWatchKey(&view, "t", 0)
	if quit || !refresh {
		t.Fatalf("expected 't' in repo scope to return quit=false, refresh=true")
	}
	eff, err = profiles.ResolveEffectiveStyle(repo)
	if err != nil {
		t.Fatal(err)
	}
	if eff.Style != profiles.StylePlain || eff.Source != "repo" {
		t.Fatalf("after 't' in repo scope: got %+v, want plain from repo", eff)
	}
	repoStyle, hasOverride, err := profiles.ReadRepoStyle(repo)
	if err != nil || !hasOverride || repoStyle != profiles.StylePlain {
		t.Fatalf("ReadRepoStyle = (%q, %v, %v), want (plain, true, nil)", repoStyle, hasOverride, err)
	}

	// Flip back repo override plain -> normal, leaving profile untouched at plain.
	applyWatchKey(&view, "T", 0)
	eff, err = profiles.ResolveEffectiveStyle(repo)
	if err != nil {
		t.Fatal(err)
	}
	if eff.Style != profiles.StyleNormal || eff.Source != "repo" {
		t.Fatalf("after 'T' in repo scope: got %+v, want normal from repo", eff)
	}
	pfAfter, _, err := profiles.LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if pfAfter.Workflow["default"].ResponseStyle != profiles.StylePlain {
		t.Fatalf("profile style should remain plain when toggling repo override, got %q", pfAfter.Workflow["default"].ResponseStyle)
	}
	if pfAfter.Workflow["default"].OrchestratorMode != profiles.ModeFullDelegation {
		t.Fatalf("OrchestratorMode should remain %q, got %q", profiles.ModeFullDelegation, pfAfter.Workflow["default"].OrchestratorMode)
	}
}

func TestRunStatuslineResponseStyleJSONAndRendered(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")

	repo := initTestGitRepoForStyle(t)
	if err := profiles.SetRepoStyle(repo, profiles.StylePlain); err != nil {
		t.Fatal(err)
	}

	// JSON output in EN
	var buf bytes.Buffer
	if err := RunStatuslineCLI([]string{"--cwd", repo, "--lang", "en", "--json", "--no-color"}, strings.NewReader("{}"), &buf); err != nil {
		t.Fatalf("RunStatuslineCLI --json failed: %v", err)
	}
	var data StatuslineData
	if err := json.Unmarshal(buf.Bytes(), &data); err != nil {
		t.Fatalf("invalid statusline json %q: %v", buf.String(), err)
	}
	if data.ResponseStyle != profiles.StylePlain {
		t.Fatalf("ResponseStyle = %q, want %q", data.ResponseStyle, profiles.StylePlain)
	}
	if !strings.Contains(data.Rendered, "organic · plain") {
		t.Fatalf("EN rendered statusline missing 'organic · plain': %q", data.Rendered)
	}

	// Text output in ES
	buf.Reset()
	if err := RunStatuslineCLI([]string{"--cwd", repo, "--lang", "es", "--no-color"}, strings.NewReader("{}"), &buf); err != nil {
		t.Fatalf("RunStatuslineCLI ES text failed: %v", err)
	}
	if got := strings.TrimSpace(buf.String()); !strings.Contains(got, "organic · simple") {
		t.Fatalf("ES rendered statusline missing 'organic · simple': %q", got)
	}

	// Switch repo style to normal and confirm both EN and ES show "normal"
	if err := profiles.SetRepoStyle(repo, profiles.StyleNormal); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := RunStatuslineCLI([]string{"--cwd", repo, "--lang", "es", "--json", "--no-color"}, strings.NewReader("{}"), &buf); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(buf.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data.ResponseStyle != profiles.StyleNormal {
		t.Fatalf("ResponseStyle = %q, want %q", data.ResponseStyle, profiles.StyleNormal)
	}
	if !strings.Contains(data.Rendered, "organic · normal") {
		t.Fatalf("ES rendered statusline missing 'organic · normal': %q", data.Rendered)
	}
}

func TestCorruptRepoResponseStylePreservesProfileFallbackAndFailClosedToggle(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")

	repo := initTestGitRepoForStyle(t)

	// Configure active profile with full-delegation and plain style.
	pf := profiles.DefaultProfiles()
	pf.Workflow["default"] = profiles.ProfileWorkflow{
		OrchestratorMode: profiles.ModeFullDelegation,
		ResponseStyle:    profiles.StylePlain,
	}
	if err := profiles.SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}

	profilesPath := filepath.Join(stateDir, "profiles.json")
	profilesBefore, err := os.ReadFile(profilesPath)
	if err != nil {
		t.Fatal(err)
	}

	// Write corrupt repo response-style.json override.
	overridePath := filepath.Join(repo, ".git", "gentle-odd", "response-style.json")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o700); err != nil {
		t.Fatal(err)
	}
	corruptData := []byte("{not valid json")
	if err := os.WriteFile(overridePath, corruptData, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1) Shared resolver preserves profile fallback (plain) while still returning err.
	resolved, err := resolveNormalizedResponseStyle(repo)
	if err == nil {
		t.Fatal("expected resolveNormalizedResponseStyle to return error on corrupt response-style.json")
	}
	if resolved.Style != profiles.StylePlain || resolved.Source != "profile:default" || resolved.Profile != "default" {
		t.Fatalf("resolveNormalizedResponseStyle fallback = %+v, want plain from profile:default", resolved)
	}

	// 2) CollectSlowSnapshot preserves plain fallback (not normal).
	slow := CollectSlowSnapshot(context.Background(), repo, time.Now().UTC())
	if slow.ResponseStyle != profiles.StylePlain {
		t.Fatalf("CollectSlowSnapshot ResponseStyle = %q, want %q", slow.ResponseStyle, profiles.StylePlain)
	}
	if slow.ResponseStyleSource != "profile:default" {
		t.Fatalf("CollectSlowSnapshot ResponseStyleSource = %q, want %q", slow.ResponseStyleSource, "profile:default")
	}
	if slow.ResponseStyleProfile != "default" {
		t.Fatalf("CollectSlowSnapshot ResponseStyleProfile = %q, want %q", slow.ResponseStyleProfile, "default")
	}

	// 3) RunStatuslineCLI preserves plain fallback in both JSON and rendered text.
	var buf bytes.Buffer
	if err := RunStatuslineCLI([]string{"--cwd", repo, "--lang", "en", "--json", "--no-color"}, strings.NewReader("{}"), &buf); err != nil {
		t.Fatalf("RunStatuslineCLI --json failed: %v", err)
	}
	var data StatuslineData
	if err := json.Unmarshal(buf.Bytes(), &data); err != nil {
		t.Fatalf("invalid statusline json %q: %v", buf.String(), err)
	}
	if data.ResponseStyle != profiles.StylePlain {
		t.Fatalf("statusline ResponseStyle = %q, want %q", data.ResponseStyle, profiles.StylePlain)
	}
	if !strings.Contains(data.Rendered, "full-delegation · plain") {
		t.Fatalf("statusline rendered missing 'full-delegation · plain': %q", data.Rendered)
	}

	// 4) Pressing t/T must fail closed: refresh=false, no mutation to profiles.json or response-style.json.
	view := ViewState{RepoRoot: repo}
	for _, key := range []string{"t", "T"} {
		quit, refresh, toggled := applyWatchKeyWithStyle(&view, key, 0)
		if quit || refresh || toggled != nil {
			t.Fatalf("key %q on corrupt override: got quit=%v refresh=%v toggled=%v, want false/false/nil", key, quit, refresh, toggled)
		}
		if q, r := applyWatchKey(&view, key, 0); q || r {
			t.Fatalf("applyWatchKey(%q) on corrupt override: got quit=%v refresh=%v, want false/false", key, q, r)
		}
	}

	profilesAfter, err := os.ReadFile(profilesPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(profilesBefore, profilesAfter) {
		t.Fatalf("profiles.json was mutated on corrupt override:\nbefore: %s\nafter:  %s", profilesBefore, profilesAfter)
	}
	overrideAfter, err := os.ReadFile(overridePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(corruptData, overrideAfter) {
		t.Fatalf("response-style.json was mutated on corrupt override: got %q, want %q", overrideAfter, corruptData)
	}
}

func TestToggleResponseStyleNonDefaultActiveProfilePreservesMode(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initTestGitRepoForStyle(t)

	pf := profiles.DefaultProfiles()
	pf.Profiles["work"] = map[string]profiles.RoleRouting{
		"gentle-ai-worker": {Model: "gemini-4-neon-high", Effort: "high"},
	}
	pf.Workflow["default"] = profiles.ProfileWorkflow{
		OrchestratorMode: profiles.ModeOrganic,
		ResponseStyle:    profiles.StyleNormal,
	}
	pf.Workflow["work"] = profiles.ProfileWorkflow{
		OrchestratorMode: profiles.ModeFullDelegation,
		ResponseStyle:    profiles.StyleNormal,
	}
	pf.Active = "work"
	if err := profiles.SaveProfiles(pf); err != nil {
		t.Fatal(err)
	}

	view := ViewState{RepoRoot: repo}

	quit, refresh, toggled := applyWatchKeyWithStyle(&view, "t", 0)
	if quit || !refresh || toggled == nil {
		t.Fatalf("expected 't' to succeed: quit=%v refresh=%v toggled=%v", quit, refresh, toggled)
	}
	if toggled.Style != profiles.StylePlain || toggled.Source != "profile:work" || toggled.Profile != "work" {
		t.Fatalf("toggled = %+v, want plain from profile:work", *toggled)
	}

	pfAfter, _, err := profiles.LoadProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if pfAfter.Workflow["work"].ResponseStyle != profiles.StylePlain {
		t.Fatalf("work ResponseStyle = %q, want %q", pfAfter.Workflow["work"].ResponseStyle, profiles.StylePlain)
	}
	if pfAfter.Workflow["work"].OrchestratorMode != profiles.ModeFullDelegation {
		t.Fatalf("work OrchestratorMode = %q, want %q", pfAfter.Workflow["work"].OrchestratorMode, profiles.ModeFullDelegation)
	}
	if pfAfter.Workflow["default"].ResponseStyle != profiles.StyleNormal {
		t.Fatalf("default ResponseStyle mutated to %q, want %q", pfAfter.Workflow["default"].ResponseStyle, profiles.StyleNormal)
	}

	// Toggle back plain -> normal on non-default active profile.
	quit, refresh, toggled = applyWatchKeyWithStyle(&view, "T", 0)
	if quit || !refresh || toggled == nil {
		t.Fatalf("expected 'T' to succeed: quit=%v refresh=%v toggled=%v", quit, refresh, toggled)
	}
	if toggled.Style != profiles.StyleNormal || toggled.Source != "profile:work" || toggled.Profile != "work" {
		t.Fatalf("second toggled = %+v, want normal from profile:work", *toggled)
	}
	if mode := profiles.ResolveEffectiveMode(repo); mode.Mode != profiles.ModeFullDelegation {
		t.Fatalf("work OrchestratorMode after second toggle = %+v, want %q", mode, profiles.ModeFullDelegation)
	}
}

func TestMergeSlowProbeResultPreservesToggledStyleAcrossStaleProbe(t *testing.T) {
	dst := SlowSnapshot{
		Mode:                 profiles.ModeOrganic,
		ResponseStyle:        profiles.StylePlain,
		ResponseStyleSource:  "profile:work",
		ResponseStyleProfile: "work",
		Git:                  GitSummary{RepoName: "old"},
	}

	// Stale probe started at gen 0 before a toggle bumped gen to 1.
	staleProbe := SlowSnapshot{
		Mode:                 profiles.ModeFullDelegation,
		ResponseStyle:        profiles.StyleNormal,
		ResponseStyleSource:  "default",
		ResponseStyleProfile: "default",
		Git:                  GitSummary{RepoName: "fresh"},
	}
	mergeSlowProbeResult(&dst, staleProbe, 1, 0)
	if dst.ResponseStyle != profiles.StylePlain || dst.ResponseStyleSource != "profile:work" || dst.ResponseStyleProfile != "work" {
		t.Fatalf("stale probe overwrote toggled style: %+v", dst)
	}
	if dst.Git.RepoName != "fresh" || dst.Mode != profiles.ModeFullDelegation {
		t.Fatalf("stale probe should still refresh non-style fields: %+v", dst)
	}

	// Fresh probe started at gen 1 updates everything including style.
	freshProbe := SlowSnapshot{
		Mode:                 profiles.ModeFullDelegation,
		ResponseStyle:        profiles.StyleNormal,
		ResponseStyleSource:  "repo",
		ResponseStyleProfile: "work",
		Git:                  GitSummary{RepoName: "newest"},
	}
	mergeSlowProbeResult(&dst, freshProbe, 1, 1)
	if dst.ResponseStyle != profiles.StyleNormal || dst.ResponseStyleSource != "repo" || dst.ResponseStyleProfile != "work" {
		t.Fatalf("fresh probe did not update style: %+v", dst)
	}
	if dst.Git.RepoName != "newest" {
		t.Fatalf("fresh probe did not update git summary: %+v", dst)
	}
}
