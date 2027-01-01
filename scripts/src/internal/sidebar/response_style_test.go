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
