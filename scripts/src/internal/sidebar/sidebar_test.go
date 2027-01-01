package sidebar

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/rdd"
	"gentle-odd/internal/telemetry"
)

func TestRenderHBar(t *testing.T) {
	cases := []struct {
		name      string
		pct       float64
		mode      string
		wantPlain string
		wantANSI  string
	}{
		{"zero_quota", 0, "quota", "──────────", cliout.Dim},
		{"ctx_34", 34, "ctx", "━━━───────", cliout.Cyan},
		{"ctx_66", 66, "ctx", "━━━━━━━───", cliout.Amber},
		{"ctx_85", 85, "ctx", "━━━━━━━━━─", cliout.Red},
		{"quota_10", 10, "quota", "━─────────", cliout.Red},
		{"quota_30", 30, "quota", "━━━───────", cliout.Amber},
		{"quota_95", 95, "quota", "━━━━━━━━━─", cliout.Green},
		{"quota_100", 100, "quota", "━━━━━━━━━━", cliout.Green},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plain := RenderHBar(tc.pct, 10, false, tc.mode)
			if plain != tc.wantPlain {
				t.Fatalf("plain RenderHBar(%v) = %q, want %q", tc.pct, plain, tc.wantPlain)
			}
			if cliout.VisibleLen(plain) != 10 {
				t.Fatalf("VisibleLen(%q) = %d, want 10", plain, cliout.VisibleLen(plain))
			}

			colored := RenderHBar(tc.pct, 10, true, tc.mode)
			if cliout.StripANSI(colored) != tc.wantPlain {
				t.Fatalf("StripANSI(colored) = %q, want %q", cliout.StripANSI(colored), tc.wantPlain)
			}
			if !strings.Contains(colored, tc.wantANSI) {
				t.Fatalf("colored RenderHBar(%v, %q) = %q, missing ANSI %q", tc.pct, tc.mode, colored, tc.wantANSI)
			}
		})
	}
}

func TestFormatHelpers(t *testing.T) {
	if got := FormatTokens(850); got != "850" {
		t.Fatalf("FormatTokens(850) = %q, want 850", got)
	}
	if got := FormatTokens(5400); got != "5.4k" {
		t.Fatalf("FormatTokens(5400) = %q, want 5.4k", got)
	}
	if got := FormatTokens(420000); got != "420k" {
		t.Fatalf("FormatTokens(420000) = %q, want 420k", got)
	}
	if got := FormatTokens(1200000); got != "1.2M" {
		t.Fatalf("FormatTokens(1200000) = %q, want 1.2M", got)
	}

	if got := FormatElapsed(42 * time.Second); got != "00:42" {
		t.Fatalf("FormatElapsed(42s) = %q, want 00:42", got)
	}
	if got := FormatElapsed(78 * time.Second); got != "01:18" {
		t.Fatalf("FormatElapsed(78s) = %q, want 01:18", got)
	}
	if got := FormatElapsed(62 * time.Minute); got != "1h02m" {
		t.Fatalf("FormatElapsed(62m) = %q, want 1h02m", got)
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if got := FormatResetCountdown(now.Add(3*time.Hour+48*time.Minute).Format(time.RFC3339), now); got != "reset 3h 48m" {
		t.Fatalf("FormatResetCountdown(3h48m) = %q, want %q", got, "reset 3h 48m")
	}
	if got := FormatResetCountdown(now.Add(6*24*time.Hour+14*time.Hour).Format(time.RFC3339), now); got != "reset 6d 14h" {
		t.Fatalf("FormatResetCountdown(6d14h) = %q, want %q", got, "reset 6d 14h")
	}
	if got := FormatResetCountdown(now.Add(-5*time.Minute).Format(time.RFC3339), now); got != "" {
		t.Fatalf("FormatResetCountdown(past) = %q, want empty", got)
	}

	if got := ShortModelName("gemini-4-hydrogen-high"); got != "hydrogen-high" {
		t.Fatalf("ShortModelName = %q", got)
	}
	if got := ShortModelName("claude-opus-5-5-high"); got != "opus-5-5-high" {
		t.Fatalf("ShortModelName = %q", got)
	}
	if got := ShortModelName("claude-sonnet-5-5-high"); got != "sonnet-5-5-high" {
		t.Fatalf("ShortModelName = %q", got)
	}
	if got := ShortModelName("custom-model-v1"); got != "custom-model-v1" {
		t.Fatalf("ShortModelName = %q", got)
	}
}

func TestParseFeatureTasks(t *testing.T) {
	root := t.TempDir()
	tasksDir := filepath.Join(root, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	oldFile := filepath.Join(tasksDir, "older-feature.md")
	if err := os.WriteFile(oldFile, []byte("## Tasks\n- [x] T1 | Old task | done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	newFile := filepath.Join(tasksDir, "right-sidebar.md")
	content := `Objective: Build sidebar

## Specs
- S1: something

## Tasks

- [x] T1 | S1 | delegated (` + "`gentle-ai-worker`" + `) | Live state + usage telemetry | done (` + "`4b33bbe`" + `)
- [ ] T2 | S2 | delegated (` + "`gentle-ai-worker`" + `) | Narrow pastel-dark renderer | in_progress
- [ ] T3 | S3 | inline | Wire statusline and split | pending

## Log
- L1: created
`
	if err := os.WriteFile(newFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	ft := ParseFeatureTasks(root)
	if ft == nil {
		t.Fatal("ParseFeatureTasks returned nil")
	}
	if ft.Feature != "right-sidebar" {
		t.Fatalf("Feature = %q, want right-sidebar", ft.Feature)
	}
	if ft.Done != 1 || ft.Total != 3 || len(ft.Items) != 3 {
		t.Fatalf("unexpected counts: done=%d total=%d items=%d", ft.Done, ft.Total, len(ft.Items))
	}
	if ft.Items[0].ID != "T1" || ft.Items[0].Status != "done" || ft.Items[0].Title != "Live state + usage telemetry" {
		t.Fatalf("item 0 = %+v", ft.Items[0])
	}
	if ft.Items[1].ID != "T2" || ft.Items[1].Status != "in_progress" || ft.Items[1].Title != "Narrow pastel-dark renderer" {
		t.Fatalf("item 1 = %+v", ft.Items[1])
	}
	if ft.Items[2].ID != "T3" || ft.Items[2].Status != "pending" || ft.Items[2].Title != "Wire statusline and split" {
		t.Fatalf("item 2 = %+v", ft.Items[2])
	}
}

func sampleSnapshot(now time.Time) *Snapshot {
	end := now.Add(-12 * time.Second)
	return &Snapshot{
		CollectedAt:   now,
		RepoRoot:      "/tmp/gentle-odd",
		Mode:          "organic",
		Profile:       "default",
		ProfileSource: "global",
		Git: GitSummary{
			IsRepo:       true,
			RepoName:     "gentle-odd",
			Branch:       "feat/right-sidebar",
			DirtyCount:   2,
			AddedLines:   120,
			DeletedLines: 14,
			CommitsAhead: 3,
		},
		Live: &telemetry.RepoLiveState{
			Session: telemetry.SessionInfo{
				State:       "working",
				ActiveModel: "gemini-4-hydrogen-high",
				ContextPct:  34,
				UpdatedAt:   now,
			},
			Jobs: []telemetry.JobEntry{
				{
					ID:        "job-1",
					Label:     "go test -race ./internal/sidebar/...",
					Status:    "running",
					StartedAt: now.Add(-18 * time.Second),
				},
			},
			Agents: []telemetry.AgentEntry{
				{
					ID:        "ag-1",
					Role:      "gentle-ai-worker",
					Model:     "claude-sonnet-5-5-high",
					Status:    "done",
					StartedAt: now.Add(-54 * time.Second),
					EndedAt:   &end,
				},
			},
			Models: map[string]telemetry.ModelUsageEntry{
				"gemini-4-neon-high": {
					Model: "gemini-4-neon-high",
					Runs:  4,
					Usage: telemetry.TokenUsage{
						InputTokens:     420000,
						OutputTokens:    12000,
						CacheReadTokens: 1680000,
						TotalTokens:     2112000,
					},
				},
				"claude-opus-5-5-high": {
					Model: "claude-opus-5-5-high",
					Runs:  1,
					Usage: telemetry.TokenUsage{
						InputTokens:     100000,
						OutputTokens:    5400,
						CacheReadTokens: 100000,
						TotalTokens:     205400,
					},
				},
			},
		},
		Quota: &telemetry.QuotaSnapshot{
			FetchedAt: now.Add(-15 * time.Second),
			Groups: []telemetry.QuotaGroup{
				{
					Name: "Gemini Models",
					Buckets: []telemetry.QuotaBucket{
						{ID: "g-5h", Window: "5h", RemainingFraction: 0.95, ResetTime: now.Add(3*time.Hour + 48*time.Minute).Format(time.RFC3339)},
						{ID: "g-wk", Window: "weekly", RemainingFraction: 0.97, ResetTime: now.Add(6*24*time.Hour + 14*time.Hour).Format(time.RFC3339)},
					},
				},
				{
					Name: "Claude and GPT models",
					Buckets: []telemetry.QuotaBucket{
						{ID: "c-5h", Window: "5h", RemainingFraction: 1.00, ResetTime: now.Add(4 * time.Hour).Format(time.RFC3339)},
						{ID: "c-wk", Window: "weekly", RemainingFraction: 0.66, ResetTime: now.Add(4 * 24 * time.Hour).Format(time.RFC3339)},
					},
				},
			},
		},
		Tasks: &FeatureTasks{
			File:    "odd/tasks/right-sidebar.md",
			Feature: "right-sidebar",
			Done:    1,
			Total:   3,
			Items: []TaskItem{
				{ID: "T1", Title: "Live state + usage telemetry", Status: "done"},
				{ID: "T2", Title: "Narrow pastel-dark renderer", Status: "in_progress"},
				{ID: "T3", Title: "Statusline + split + CLI", Status: "pending"},
			},
		},
		RDDMode:      "on",
		RDDBackend:   "native",
		RDDStatus:    "acknowledged",
		RDDLineage:   "review-bb5cdea9",
		EngramOK:     true,
		EngramVersion: "1.2.0",
	}
}

func TestRenderSectionOrderAndUsageLayout(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	out := Render(snap, ViewState{Width: 50}, false)

	markers := []string{
		"TASKS · right-sidebar (1/3)",
		"JOBS · 1 running",
		"AGENTS · recent",
		"CHANGES & REVIEW",
		"MODEL USAGE · 5 runs · ~$2.22 · hit 77%",
		"QUOTA · agy usage (",
		"1-6 fold · v · s chat · l · t normal · r · q",
	}

	lastIdx := -1
	for _, m := range markers {
		idx := strings.Index(out, m)
		if idx < 0 {
			t.Fatalf("missing marker %q in output:\n%s", m, out)
		}
		if idx <= lastIdx {
			t.Fatalf("section %q appeared out of order (idx=%d <= lastIdx=%d):\n%s", m, idx, lastIdx, out)
		}
		lastIdx = idx
	}

	// Verify 2-line model usage block with cost and in / out / c <vol> (<hit>%)
	if !strings.Contains(out, "neon-high (4×) · ~$1.69") {
		t.Fatalf("missing model run line with cost in:\n%s", out)
	}
	if !strings.Contains(out, "opus-5-5-high (1×) · ~$0.53") {
		t.Fatalf("missing second model run line with cost in:\n%s", out)
	}
	if !strings.Contains(out, "in 420k · out 12k · c 1.7M (80%)") {
		t.Fatalf("missing model token breakdown line in:\n%s", out)
	}
	if !strings.Contains(out, "in 100k · out 5.4k · c 100k (50%)") {
		t.Fatalf("missing second model token breakdown line in:\n%s", out)
	}
	if !strings.Contains(out, "Gemini") || !strings.Contains(out, "Claude / GPT") {
		t.Fatalf("missing shortened quota group headers in:\n%s", out)
	}
	if !strings.Contains(out, "5h      ━━━━━━━━━─   95%") && !strings.Contains(out, "5h      ━━━━━━━━━━   95%") {
		// Check 5h bar + 95% exists
		if !strings.Contains(out, "95%") || !strings.Contains(out, "reset 3h 48m") {
			t.Fatalf("missing quota 5h bar/reset in:\n%s", out)
		}
	}
}

func TestJobsAndAgentsAlwaysVisibleWhenEmpty(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Live.Jobs = nil
	snap.Live.Agents = nil

	out := Render(snap, ViewState{Width: 50}, false)
	for _, want := range []string{
		"JOBS · idle",
		"(no recent jobs)",
		"AGENTS · idle",
		"(no recent agents)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in expanded empty sidebar:\n%s", want, out)
		}
	}

	// Folded empty sections still show idle headers without body placeholder lines.
	var folded [6]bool
	folded[1] = true
	folded[2] = true
	outFolded := Render(snap, ViewState{Width: 50, Folded: folded}, false)
	for _, want := range []string{"▸ JOBS · idle", "▸ AGENTS · idle"} {
		if !strings.Contains(outFolded, want) {
			t.Fatalf("expected %q in folded empty sidebar:\n%s", want, outFolded)
		}
	}
	for _, hidden := range []string{"(no recent jobs)", "(no recent agents)"} {
		if strings.Contains(outFolded, hidden) {
			t.Fatalf("expected %q to be hidden when folded:\n%s", hidden, outFolded)
		}
	}

	// Even when snap.Live is nil, JOBS and AGENTS idle placeholders still render.
	snap.Live = nil
	outNil := Render(snap, ViewState{Width: 50}, false)
	for _, want := range []string{"JOBS · idle", "(no recent jobs)", "AGENTS · idle", "(no recent agents)"} {
		if !strings.Contains(outNil, want) {
			t.Fatalf("expected %q when Live is nil:\n%s", want, outNil)
		}
	}
}

func TestRenderSectionDividersBetweenBlocks(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	const width = 50
	wantDivider := "├" + strings.Repeat("─", width-2) + "┤"

	assertDividers := func(t *testing.T, snap *Snapshot, wantCount int, blockHeaders []string) {
		t.Helper()
		plain := Render(snap, ViewState{Width: width}, false)
		colored := Render(snap, ViewState{Width: width}, true)

		if stripped := cliout.StripANSI(colored); stripped != plain {
			t.Fatalf("color and no-color plain outputs differ:\nplain:\n%s\nstripped:\n%s", plain, stripped)
		}
		if got := strings.Count(plain, wantDivider); got != wantCount {
			t.Fatalf("divider count = %d, want %d\n%s", got, wantCount, plain)
		}

		plainLines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
		coloredLines := strings.Split(strings.TrimSuffix(colored, "\n"), "\n")
		if len(plainLines) != len(coloredLines) {
			t.Fatalf("line count mismatch: plain=%d colored=%d", len(plainLines), len(coloredLines))
		}
		for i, ln := range plainLines {
			if cliout.VisibleLen(ln) != width {
				t.Fatalf("line %d width = %d, want %d: %q", i, cliout.VisibleLen(ln), width, ln)
			}
			if ln == wantDivider && !strings.Contains(coloredLines[i], cliout.Dim) {
				t.Fatalf("colored divider line %d missing Dim ANSI: %q", i, coloredLines[i])
			}
		}

		for _, header := range blockHeaders {
			found := false
			for i, ln := range plainLines {
				if strings.Contains(ln, header) {
					found = true
					if i == 0 || plainLines[i-1] != wantDivider {
						prev := "<none>"
						if i > 0 {
							prev = plainLines[i-1]
						}
						t.Fatalf("block %q not immediately preceded by divider %q (got %q)\n%s", header, wantDivider, prev, plain)
					}
					break
				}
			}
			if !found {
				t.Fatalf("missing expected block %q in:\n%s", header, plain)
			}
		}
	}

	t.Run("all_sections_visible", func(t *testing.T) {
		snap := sampleSnapshot(now)
		assertDividers(t, snap, 7, []string{
			"TASKS · right-sidebar (1/3)",
			"JOBS · 1 running",
			"AGENTS · recent",
			"CHANGES & REVIEW",
			"MODEL USAGE · 5 runs",
			"QUOTA · agy usage (",
			"1-6 fold · v · s chat · l · t normal · r · q",
		})
	})

	t.Run("jobs_and_agents_empty_always_visible", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Live.Jobs = nil
		snap.Live.Agents = nil
		assertDividers(t, snap, 7, []string{
			"TASKS · right-sidebar (1/3)",
			"JOBS · idle",
			"AGENTS · idle",
			"CHANGES & REVIEW",
			"MODEL USAGE · 5 runs",
			"QUOTA · agy usage (",
			"1-6 fold · v · s chat · l · t normal · r · q",
		})
	})
}

func TestFoldAndScrollViewport(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)

	var folded [6]bool
	folded[0] = true // fold TASKS
	folded[5] = true // fold QUOTA
	out := Render(snap, ViewState{Width: 50, Folded: folded}, false)

	if !strings.Contains(out, "▸ TASKS · right-sidebar (1/3)") {
		t.Fatalf("expected folded TASKS summary in:\n%s", out)
	}
	if strings.Contains(out, "Live state + usage telemetry") {
		t.Fatalf("expected folded TASKS body to be hidden in:\n%s", out)
	}
	if !strings.Contains(out, "▸ QUOTA · Gemini") {
		t.Fatalf("expected folded QUOTA summary in:\n%s", out)
	}
	if strings.Contains(out, "reset 3h 48m") {
		t.Fatalf("expected folded QUOTA body to be hidden in:\n%s", out)
	}

	// Scroll viewport test
	scrolledTop := Render(snap, ViewState{Width: 50, Height: 14, ScrollOffset: 0}, false)
	scrolledBot := Render(snap, ViewState{Width: 50, Height: 14, ScrollOffset: 999}, false)

	topLines := strings.Split(strings.TrimSuffix(scrolledTop, "\n"), "\n")
	botLines := strings.Split(strings.TrimSuffix(scrolledBot, "\n"), "\n")
	if len(topLines) != 14 {
		t.Fatalf("scrolledTop line count = %d, want 14", len(topLines))
	}
	if len(botLines) != 14 {
		t.Fatalf("scrolledBot line count = %d, want 14", len(botLines))
	}
	// Header and footer remain pinned in both
	if !strings.Contains(scrolledTop, "repo    gentle-odd") || !strings.Contains(scrolledBot, "repo    gentle-odd") {
		t.Fatalf("header must remain pinned while scrolling")
	}
	if !strings.Contains(scrolledTop, "1-6 fold") || !strings.Contains(scrolledBot, "1-6 fold") {
		t.Fatalf("footer must remain pinned while scrolling")
	}
	if scrolledTop == scrolledBot {
		t.Fatalf("expected scrolled bottom view to differ from scrolled top view")
	}
}

func TestExactLineWidthAndSanitization(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	// Inject malicious CSI/OSC/control sequences and long multi-byte UTF-8 titles
	snap.Git.Branch = "feat/\x1b[31mevil\x1b]0;pwn\x07-branch-with-very-long-name-áéíóú-日本語"
	snap.Tasks.Items[0].Title = "Extremely long task title \x1b[2J with OSC \x1b]52;c;YQ==\x07 and UTF-8 🚀🔥✨ that exceeds fifty columns easily"
	snap.Live.Jobs[0].Label = "cmd \x1b[33mwith\x1b[0m ansi and a super long command line argument list"

	for _, color := range []bool{false, true} {
		for _, width := range []int{38, 50, 64} {
			out := Render(snap, ViewState{Width: width}, color)
			if strings.Contains(out, "\x1b]0;") || strings.Contains(out, "\x1b[2J") || strings.Contains(out, "\x1b]52;") {
				t.Fatalf("unsanitized escape sequence leaked into output (color=%v width=%d):\n%q", color, width, out)
			}
			lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
			for i, ln := range lines {
				plain := cliout.StripANSI(ln)
				w := cliout.VisibleLen(plain)
				if w != width {
					t.Fatalf("line %d width=%d, want %d (color=%v): %q", i, w, width, color, plain)
				}
			}
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRunCLISnapshotAndJSON(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "disabled")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://engram.test/health")

	origClient := engramHTTPClient
	engramHTTPClient = &http.Client{
		Timeout: 400 * time.Millisecond,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"version":"9.9.9"}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	defer func() {
		engramHTTPClient = origClient
	}()

	repo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Tester")

	if err := os.MkdirAll(filepath.Join(repo, "odd", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "odd", "tasks", "demo.md"), []byte("## Tasks\n- [x] T1 | S1 | inline | Demo done | done\n- [ ] T2 | S2 | inline | Demo active | in_progress\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	// Seed live telemetry & quota cache
	if err := telemetry.UpdateSession(repo, func(s *telemetry.SessionInfo) {
		s.State = "working"
		s.ActiveModel = "gemini-4-hydrogen-high"
		s.ContextPct = 42
		s.TaskFile = "odd/tasks/demo.md"
	}); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.SaveQuotaCache(&telemetry.QuotaSnapshot{
		FetchedAt: time.Now().UTC(),
		Groups: []telemetry.QuotaGroup{
			{
				Name: "Gemini Models",
				Buckets: []telemetry.QuotaBucket{
					{ID: "g-5h", Window: "5h", RemainingFraction: 0.90},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Test --json
	jsonOut := captureStdout(t, func() {
		if err := RunCLI([]string{"--json", "--cwd", repo}); err != nil {
			t.Fatalf("RunCLI --json failed: %v", err)
		}
	})
	var parsed Snapshot
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("invalid --json output: %v\n%s", err, jsonOut)
	}
	if !parsed.Git.IsRepo || !parsed.EngramOK || parsed.EngramVersion != "9.9.9" {
		t.Fatalf("unexpected json snapshot: %+v", parsed)
	}
	if parsed.Tasks == nil || parsed.Tasks.Feature != "demo" || parsed.Tasks.Total != 2 {
		t.Fatalf("unexpected tasks in json snapshot: %+v", parsed.Tasks)
	}

	// Test --snapshot
	snapOut := captureStdout(t, func() {
		if err := RunCLI([]string{"--snapshot", "--cwd", repo, "--width", "48", "--no-color"}); err != nil {
			t.Fatalf("RunCLI --snapshot failed: %v", err)
		}
	})
	if !strings.Contains(snapOut, "TASKS · demo (1/2)") {
		t.Fatalf("snapshot missing TASKS header:\n%s", snapOut)
	}
	if !strings.Contains(snapOut, "Engram ok") {
		t.Fatalf("snapshot missing Engram status:\n%s", snapOut)
	}
	for i, ln := range strings.Split(strings.TrimSuffix(snapOut, "\n"), "\n") {
		if cliout.VisibleLen(ln) != 48 {
			t.Fatalf("snapshot line %d len=%d, want 48: %q", i, cliout.VisibleLen(ln), ln)
		}
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = orig
	}()

	fn()

	_ = w.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	_ = r.Close()
	return buf.String()
}

func TestCollectSnapshotContextCancelSafe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	snap := CollectSnapshot(ctx, t.TempDir(), CollectOptions{CacheOnlyQuota: true})
	if snap == nil {
		t.Fatal("CollectSnapshot returned nil")
	}
}

func TestWatchKeyAndDigestHelpers(t *testing.T) {
	var view ViewState
	if quit, refresh := applyWatchKey(&view, "1", 10); quit || refresh || !view.Folded[0] {
		t.Fatalf("expected key '1' to toggle Folded[0], got quit=%v refresh=%v folded=%v", quit, refresh, view.Folded)
	}
	if quit, refresh := applyWatchKey(&view, "6", 10); quit || refresh || !view.Folded[5] {
		t.Fatalf("expected key '6' to toggle Folded[5]")
	}
	applyWatchKey(&view, "j", 5)
	if view.ScrollOffset != 1 {
		t.Fatalf("ScrollOffset = %d, want 1", view.ScrollOffset)
	}
	applyWatchKey(&view, "G", 5)
	if view.ScrollOffset != 5 {
		t.Fatalf("ScrollOffset = %d, want 5", view.ScrollOffset)
	}
	applyWatchKey(&view, "k", 5)
	if view.ScrollOffset != 4 {
		t.Fatalf("ScrollOffset = %d, want 4", view.ScrollOffset)
	}
	applyWatchKey(&view, "g", 5)
	if view.ScrollOffset != 0 {
		t.Fatalf("ScrollOffset = %d, want 0", view.ScrollOffset)
	}
	if quit, refresh := applyWatchKey(&view, "r", 5); quit || !refresh {
		t.Fatalf("expected 'r' to trigger refresh")
	}
	if quit, _ := applyWatchKey(&view, "q", 5); !quit {
		t.Fatalf("expected 'q' to quit")
	}
	if quit, _ := applyWatchKey(&view, "ctrl+c", 5); !quit {
		t.Fatalf("expected 'ctrl+c' to quit")
	}

	if d1, d2 := frameDigest("abc"), frameDigest("abc"); d1 != d2 {
		t.Fatalf("identical frames should produce identical digest")
	}
	if d1, d2 := frameDigest("abc"), frameDigest("abd"); d1 == d2 {
		t.Fatalf("different frames should produce different digest")
	}
}

func TestCollectRDDStatusUnavailableOnErrors(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	rdd.SetProbeHookForTest(func() rdd.ProbeResult {
		return rdd.ProbeResult{
			Binary:    filepath.Join(t.TempDir(), "missing-gentle-ai"),
			Version:   "2.0.0",
			Available: true,
		}
	})
	t.Cleanup(func() {
		rdd.SetProbeHookForTest(nil)
	})

	dir := t.TempDir()
	got := collectRDDStatus(dir, GitSummary{IsRepo: true})
	if got.Status != "unavailable" {
		t.Fatalf("collectRDDStatus on errors = %q, want %q", got.Status, "unavailable")
	}
}

func TestCollectRDDStatusUnavailableOnPartialAssessError(t *testing.T) {
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())

	dir := t.TempDir()
	rep, statusErr := rdd.Status(dir, "")
	if statusErr != nil {
		t.Fatalf("rdd.Status(%q) unexpected error: %v", dir, statusErr)
	}
	if rep != nil && rep.LatestReceipt != nil {
		t.Fatalf("expected no prior receipt, got %+v", rep.LatestReceipt)
	}

	if _, assessErr := rdd.Assess(rdd.AssessOptions{Cwd: dir, CommittedOnly: true}); assessErr == nil {
		t.Fatalf("expected rdd.Assess on non-git dir %q to return an error", dir)
	}

	got := collectRDDStatus(dir, GitSummary{IsRepo: true})
	if got.Status != "unavailable" {
		t.Fatalf("collectRDDStatus on partial assess error = %q, want %q", got.Status, "unavailable")
	}
}

func TestWatchFrameOmitsTrailingNewlineAtExactHeight(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)

	for _, color := range []bool{false, true} {
		frame, _ := RenderFrame(snap, ViewState{Width: 50, Height: 14}, color)
		got := formatWatchFrame(frame)
		if seps := strings.Count(got, "\r\n"); seps != 13 {
			t.Fatalf("color=%v: got %d CRLF separators, want 13\nframe=%q", color, seps, got)
		}
		if strings.HasSuffix(got, "\n") || strings.HasSuffix(got, "\r") {
			t.Fatalf("color=%v: formatted watch frame must not end in CR or LF: %q", color, got)
		}
	}
}

func TestParseNumstatStats(t *testing.T) {
	raw := "10\t2\ta.go\n-\t-\tlogo.png\n\n3\t0\tb.go\n"
	files, added, deleted := parseNumstatStats(raw)
	if files != 3 || added != 13 || deleted != 2 {
		t.Fatalf("parseNumstatStats = (%d, %d, %d), want (3, 13, 2)", files, added, deleted)
	}
	if a, d := parseNumstatTotals(raw); a != 13 || d != 2 {
		t.Fatalf("parseNumstatTotals = (%d, %d), want (13, 2)", a, d)
	}
}

func TestCollectGitSummaryIgnoresUntrackedOddAndRendersBranchDiff(t *testing.T) {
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
	runGit("commit", "-m", "init main")

	runGit("checkout", "-b", "feat/demo")
	if err := os.WriteFile(filepath.Join(repo, "feature.go"), []byte("package demo\n\nfunc Hello() string {\n\treturn \"hi\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "feature.go")
	runGit("commit", "-m", "feat: add hello")

	// Advance main independently to confirm three-dot diff (<def>...HEAD) excludes main-only commits.
	runGit("checkout", "main")
	if err := os.WriteFile(filepath.Join(repo, "main_only.txt"), []byte("1\n2\n3\n4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main_only.txt")
	runGit("commit", "-m", "main: advance independently")
	runGit("checkout", "feat/demo")

	// Untracked odd/ directory must not count toward DirtyCount.
	if err := os.MkdirAll(filepath.Join(repo, "odd", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "odd", "tasks", "demo.md"), []byte("## Tasks\n- [ ] T1 | Demo | pending\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sum := collectGitSummary(context.Background(), repo)
	if sum.DirtyCount != 0 {
		t.Fatalf("DirtyCount = %d, want 0 when only untracked odd/ exists", sum.DirtyCount)
	}
	if sum.CommitsAhead != 1 {
		t.Fatalf("CommitsAhead = %d, want 1", sum.CommitsAhead)
	}
	if sum.BranchFiles != 1 || sum.BranchAdded != 5 || sum.BranchDeleted != 0 {
		t.Fatalf("Branch diff = (%d files, +%d, -%d), want (1, +5, -0)", sum.BranchFiles, sum.BranchAdded, sum.BranchDeleted)
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Git = sum
	cleanBranchOut := Render(snap, ViewState{Width: 50}, false)
	if strings.Contains(cleanBranchOut, "(±") {
		t.Fatalf("expected no (±N) dirty badge in header when only odd/ is untracked:\n%s", cleanBranchOut)
	}
	if !strings.Contains(cleanBranchOut, "1 file · +5 -0 · 1 commit") {
		t.Fatalf("expected feature branch diff summary in clean working tree:\n%s", cleanBranchOut)
	}

	// Other untracked files must still be counted while odd/ remains ignored.
	if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sumDirty := collectGitSummary(context.Background(), repo)
	if sumDirty.DirtyCount != 1 {
		t.Fatalf("DirtyCount with untracked scratch.txt = %d, want 1", sumDirty.DirtyCount)
	}
	_ = os.Remove(filepath.Join(repo, "scratch.txt"))

	// Tracked changes under odd/ must still be counted normally.
	runGit("add", "odd/tasks/demo.md")
	sumTrackedOdd := collectGitSummary(context.Background(), repo)
	if sumTrackedOdd.DirtyCount != 1 {
		t.Fatalf("DirtyCount with staged odd/tasks/demo.md = %d, want 1", sumTrackedOdd.DirtyCount)
	}
}

func TestRenderChangesSectionDiffVariants(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("working_tree_dirty_with_commits_ahead", func(t *testing.T) {
		snap := sampleSnapshot(now)
		out := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(out, "2 files · +120 -14 (wt) · 3 commits") {
			t.Fatalf("missing working-tree diff line:\n%s", out)
		}
	})

	t.Run("working_tree_dirty_singular_no_commits", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Git = GitSummary{
			IsRepo:       true,
			RepoName:     "gentle-odd",
			Branch:       "main",
			DirtyCount:   1,
			AddedLines:   4,
			DeletedLines: 1,
			CommitsAhead: 0,
		}
		out := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(out, "1 file · +4 -1 (wt)") {
			t.Fatalf("missing singular working-tree diff line:\n%s", out)
		}
		if strings.Contains(out, "0 commit") {
			t.Fatalf("unexpected 0 commits suffix:\n%s", out)
		}
	})

	t.Run("clean_feature_branch_diff_plural_and_colors", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Git = GitSummary{
			IsRepo:        true,
			RepoName:      "gentle-odd",
			Branch:        "feat/right-sidebar",
			DirtyCount:    0,
			CommitsAhead:  3,
			BranchFiles:   2,
			BranchAdded:   45,
			BranchDeleted: 7,
		}
		plain := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(plain, "2 files · +45 -7 · 3 commits") {
			t.Fatalf("missing clean branch diff line:\n%s", plain)
		}
		if strings.Contains(plain, "(wt)") {
			t.Fatalf("clean branch diff must not include (wt):\n%s", plain)
		}

		colored := Render(snap, ViewState{Width: 50}, true)
		if !strings.Contains(colored, cliout.Style("+45", cliout.Green, true)) {
			t.Fatalf("expected green +45 in colored output:\n%q", colored)
		}
		if !strings.Contains(colored, cliout.Style("-7", cliout.Red, true)) {
			t.Fatalf("expected red -7 in colored output:\n%q", colored)
		}
		if !strings.Contains(colored, cliout.Style(" · 3 commits", cliout.Dim, true)) {
			t.Fatalf("expected dim commits in colored output:\n%q", colored)
		}

		var folded [6]bool
		folded[3] = true
		foldedOut := Render(snap, ViewState{Width: 50, Folded: folded}, false)
		if !strings.Contains(foldedOut, "▸ CHANGES & REVIEW · 2 files ·") {
			t.Fatalf("expected folded summary with branch files:\n%s", foldedOut)
		}
	})

	t.Run("clean_with_no_branch_diff", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Git = GitSummary{
			IsRepo:   true,
			RepoName: "gentle-odd",
			Branch:   "main",
		}
		out := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(out, "diff    clean") {
			t.Fatalf("missing clean diff line:\n%s", out)
		}
		if strings.Contains(out, "0 commit") {
			t.Fatalf("clean repo at main should not show 0 commits:\n%s", out)
		}

		snap.Git.CommitsAhead = 1
		outAhead := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(outAhead, "diff    clean · 1 commit") {
			t.Fatalf("missing clean with 1 commit ahead:\n%s", outAhead)
		}
	})
}

func TestCollectSnapshotSyncsLiveParentAndNativeSubagentTranscripts(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))
	brain := t.TempDir()
	t.Setenv("GENTLE_ODD_BRAIN_DIR", brain)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")

	repo := t.TempDir()
	parentID := "aaaa0000-1111-2222-3333-444444444444"
	subID := "bbbb0000-1111-2222-3333-555555555555"

	parentTP := filepath.Join(brain, parentID, ".system_generated", "logs", "transcript.jsonl")
	subTP := filepath.Join(brain, subID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(parentTP), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(subTP), 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-10 * time.Second).Format(time.RFC3339)

	parentData := `{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-high","input_tokens":1000,"output_tokens":200,"cache_read_tokens":3000,"created_at":"` + ts + `","tool_calls":[{"name":"invoke_subagent","args":{"TypeName":"gentle-ai-explore","Model":"inherit"}}]}` + "\n" +
		`{"step_index":1,"type":"GENERIC","status":"DONE","created_at":"` + ts + `","content":"Created the following subagent: conversationId: ` + subID + `"}` + "\n"
	if err := os.WriteFile(parentTP, []byte(parentData), 0o600); err != nil {
		t.Fatal(err)
	}
	subData := `{"step_index":0,"type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-carbon-low","input_tokens":500,"output_tokens":100,"cache_read_tokens":1500,"created_at":"` + ts + `"}` + "\n"
	if err := os.WriteFile(subTP, []byte(subData), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := telemetry.RecordSessionTranscript(repo, parentID, parentTP); err != nil {
		t.Fatal(err)
	}

	snap := CollectSnapshot(context.Background(), repo, CollectOptions{
		CacheOnlyQuota: true,
		Now:            now,
	})
	rendered := Render(snap, ViewState{Width: 50}, false)

	// AGENTS must show the native subagent with real resolved model (never "inherit").
	if strings.Contains(rendered, "inherit") {
		t.Fatalf("rendered sidebar must resolve 'inherit' to real model:\n%s", rendered)
	}
	for _, want := range []string{
		"explore · carbon-low",
		"MODEL USAGE · 2 runs · ~$0.01 · hit 75%",
		"neon-high (1×) · ~$0.006",
		"in 1k · out 200 · c 3k (75%)",
		"carbon-low (1×) · ~$0.004",
		"in 500 · out 100 · c 1.5k (75%)",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered sidebar missing %q:\n%s", want, rendered)
		}
	}
}

func TestFormatCostUSD(t *testing.T) {
	if got := FormatCostUSD(0); got != "~$0.00" {
		t.Fatalf("FormatCostUSD(0) = %q, want ~$0.00", got)
	}
	if got := FormatCostUSD(-1.25); got != "~$0.00" {
		t.Fatalf("FormatCostUSD(-1.25) = %q, want ~$0.00", got)
	}
	if got := FormatCostUSD(0.0042); got != "~$0.004" {
		t.Fatalf("FormatCostUSD(0.0042) = %q, want ~$0.004", got)
	}
	if got := FormatCostUSD(14.284); got != "~$14.28" {
		t.Fatalf("FormatCostUSD(14.284) = %q, want ~$14.28", got)
	}
}

func TestModelUsageCostRenderingAndFoldedHeader(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("folded_header_with_cost_and_hit", func(t *testing.T) {
		snap := sampleSnapshot(now)
		var folded [6]bool
		folded[4] = true
		out := Render(snap, ViewState{Width: 50, Folded: folded}, false)
		if !strings.Contains(out, "▸ MODEL USAGE · 5 runs · ~$2.22 · hit 77%") {
			t.Fatalf("missing folded MODEL USAGE cost header:\n%s", out)
		}
		if strings.Contains(out, "neon-high (4×)") {
			t.Fatalf("expected folded MODEL USAGE body to be hidden:\n%s", out)
		}
	})

	t.Run("priced_without_cache_hit", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Live.Models = map[string]telemetry.ModelUsageEntry{
			"gemini-4-neon-high": {
				Model: "gemini-4-neon-high",
				Runs:  2,
				Usage: telemetry.TokenUsage{},
			},
		}
		out := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(out, "MODEL USAGE · 2 runs · ~$0.00") {
			t.Fatalf("missing cost header without cache hit:\n%s", out)
		}
		if strings.Contains(out, "hit ") {
			t.Fatalf("unexpected hit percentage when denom is zero:\n%s", out)
		}
	})

	t.Run("unpriced_model_graceful_omission", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Live.Models = map[string]telemetry.ModelUsageEntry{
			"custom-unknown-v1": {
				Model: "custom-unknown-v1",
				Runs:  3,
				Usage: telemetry.TokenUsage{
					InputTokens:     1000,
					OutputTokens:    200,
					CacheReadTokens: 3000,
				},
			},
		}
		out := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(out, "MODEL USAGE · 3 runs · cache hit 75%") {
			t.Fatalf("expected fallback header when no priced models:\n%s", out)
		}
		if strings.Contains(out, "~$") {
			t.Fatalf("unpriced models must not show ~$:\n%s", out)
		}
		if !strings.Contains(out, "custom-unknown-v1 (3×)") {
			t.Fatalf("missing unpriced model line:\n%s", out)
		}
	})

	t.Run("mixed_priced_and_unpriced_models", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Live.Models = map[string]telemetry.ModelUsageEntry{
			"gemini-4-neon-high": {
				Model: "gemini-4-neon-high",
				Runs:  2,
				Usage: telemetry.TokenUsage{
					InputTokens:  1_000_000,
					OutputTokens: 100_000,
				},
			},
			"custom-unknown-v1": {
				Model: "custom-unknown-v1",
				Runs:  1,
				Usage: telemetry.TokenUsage{
					InputTokens:  50_000,
					OutputTokens: 5_000,
				},
			},
		}
		out := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(out, "neon-high (2×) · ~$4.50") {
			t.Fatalf("missing priced model cost:\n%s", out)
		}
		if !strings.Contains(out, "custom-unknown-v1 (1×)") || strings.Contains(out, "custom-unknown-v1 (1×) · ~$") {
			t.Fatalf("unpriced model must omit cost suffix:\n%s", out)
		}
		if !strings.Contains(out, "in 1M · out 100k · c 0 (0%)") {
			t.Fatalf("expected zero-cache breakdown for neon-high:\n%s", out)
		}
		if !strings.Contains(out, "in 50k · out 5k · c 0 (0%)") {
			t.Fatalf("expected zero-cache breakdown for custom-unknown-v1:\n%s", out)
		}
	})

	t.Run("cache_volume_and_zero_cache_breakdown", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Live.Models = map[string]telemetry.ModelUsageEntry{
			"gemini-4-hydrogen-high": {
				Model: "gemini-4-hydrogen-high",
				Runs:  3,
				Usage: telemetry.TokenUsage{
					InputTokens:     5_400_000,
					OutputTokens:    713_000,
					CacheReadTokens: 155_000_000,
				},
			},
			"gemini-4-neon-high": {
				Model: "gemini-4-neon-high",
				Runs:  2,
				Usage: telemetry.TokenUsage{
					InputTokens:     250_000,
					OutputTokens:    10_000,
					CacheReadTokens: 1_400_000,
				},
			},
			"claude-sonnet-5-5-high": {
				Model: "claude-sonnet-5-5-high",
				Runs:  1,
				Usage: telemetry.TokenUsage{
					InputTokens:     10_000,
					OutputTokens:    2_000,
					CacheReadTokens: 0,
				},
			},
		}
		out := Render(snap, ViewState{Width: 50}, false)
		for _, want := range []string{
			"in 5.4M · out 713k · c 155M (97%)",
			"in 250k · out 10k · c 1.4M (85%)",
			"in 10k · out 2k · c 0 (0%)",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing cache breakdown %q in:\n%s", want, out)
			}
		}
	})
}

func TestSnapshotJSONCostFields(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")

	repo := t.TempDir()
	if err := telemetry.StartAgent(repo, telemetry.AgentEntry{
		ID:    "ag-cost-1",
		Role:  "worker",
		Model: "gemini-4-neon-high",
	}); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.FinishAgent(repo, "ag-cost-1", "done", 0, telemetry.TokenUsage{
		InputTokens:     420_000,
		OutputTokens:    12_000,
		CacheReadTokens: 1_680_000,
		TotalTokens:     2_112_000,
	}); err != nil {
		t.Fatal(err)
	}

	snap := &Snapshot{}
	MergeFastState(context.Background(), snap, repo, CollectOptions{CacheOnlyQuota: true}, time.Now().UTC())
	if snap.TotalCostUSD == nil || *snap.TotalCostUSD < 1.69 || *snap.TotalCostUSD > 1.70 {
		t.Fatalf("TotalCostUSD = %v, want ~1.692", snap.TotalCostUSD)
	}
	if got := snap.ModelCostUSD["gemini-4-neon-high"]; got < 1.69 || got > 1.70 {
		t.Fatalf("ModelCostUSD[gemini-4-neon-high] = %v, want ~1.692", got)
	}

	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded["total_cost_usd"]; !ok {
		t.Fatalf("JSON missing total_cost_usd: %s", string(data))
	}
	if _, ok := decoded["model_cost_usd"]; !ok {
		t.Fatalf("JSON missing model_cost_usd: %s", string(data))
	}
}

func TestRenderQuotaDisabledAndPctAlignment(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("disabled_bucket_expanded_and_folded", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Quota = &telemetry.QuotaSnapshot{
			FetchedAt: now.Add(-10 * time.Second),
			Groups: []telemetry.QuotaGroup{
				{
					Name: "Claude and GPT models",
					Buckets: []telemetry.QuotaBucket{
						{ID: "3p-weekly", Window: "weekly", RemainingFraction: 0.0, ResetTime: now.Add(24 * time.Hour).Format(time.RFC3339)},
						{ID: "3p-5h", Window: "5h", RemainingFraction: 0.74, Disabled: true},
					},
				},
			},
		}

		plain := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(plain, "  5h      ──────────  disabled") {
			t.Fatalf("expected dim empty bar + disabled label for disabled 5h bucket:\n%s", plain)
		}
		if strings.Contains(plain, "74%") {
			t.Fatalf("disabled bucket must not render 74%%:\n%s", plain)
		}

		colored := Render(snap, ViewState{Width: 50}, true)
		if cliout.StripANSI(colored) != plain {
			t.Fatalf("color and plain outputs differ:\nplain:\n%s\nstripped:\n%s", plain, cliout.StripANSI(colored))
		}
		if !strings.Contains(colored, cliout.Style("──────────", cliout.Dim, true)) {
			t.Fatalf("expected dim empty bar in colored output:\n%q", colored)
		}
		if !strings.Contains(colored, cliout.Style("disabled", cliout.Dim, true)) {
			t.Fatalf("expected dim disabled label in colored output:\n%q", colored)
		}

		var folded [6]bool
		folded[5] = true
		foldedOut := Render(snap, ViewState{Width: 50, Folded: folded}, false)
		if !strings.Contains(foldedOut, "▸ QUOTA · Claude 0%/off") {
			t.Fatalf("expected folded quota summary with 'off' for disabled bucket:\n%s", foldedOut)
		}
		if strings.Contains(foldedOut, "74%") {
			t.Fatalf("folded quota summary must not contain 74%%:\n%s", foldedOut)
		}
	})

	t.Run("disabled_bucket_with_reset_time", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Quota = &telemetry.QuotaSnapshot{
			FetchedAt: now.Add(-5 * time.Second),
			Groups: []telemetry.QuotaGroup{
				{
					Name: "Claude / GPT",
					Buckets: []telemetry.QuotaBucket{
						{ID: "3p-5h", Window: "5h", RemainingFraction: 0.74, ResetTime: now.Add(2*time.Hour + 15*time.Minute).Format(time.RFC3339), Disabled: true},
					},
				},
			},
		}
		out := Render(snap, ViewState{Width: 50}, false)
		if !strings.Contains(out, "5h      ──────────  disabled   reset 2h 15m") {
			t.Fatalf("expected reset countdown when non-empty on disabled bucket:\n%s", out)
		}
	})

	t.Run("pct_truncation_and_bar_alignment", func(t *testing.T) {
		cases := []struct {
			name     string
			frac     float64
			wantRow  string
			wantFold string
		}{
			{"99_6_not_100", 0.996, "5h      ━━━━━━━━━─   99%", "99%"},
			{"100_0_full", 1.0, "5h      ━━━━━━━━━━  100%", "100%"},
			{"81_49_floored", 0.8149, "5h      ━━━━━━━━──   81%", "81%"},
			{"82_40_floored", 0.8240, "5h      ━━━━━━━━──   82%", "82%"},
			{"0_0_empty", 0.0, "5h      ──────────    0%", "0%"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				snap := sampleSnapshot(now)
				snap.Quota = &telemetry.QuotaSnapshot{
					FetchedAt: now.Add(-5 * time.Second),
					Groups: []telemetry.QuotaGroup{
						{
							Name: "Gemini",
							Buckets: []telemetry.QuotaBucket{
								{ID: "g-5h", Window: "5h", RemainingFraction: tc.frac},
							},
						},
					},
				}
				out := Render(snap, ViewState{Width: 50}, false)
				if !strings.Contains(out, tc.wantRow) {
					t.Fatalf("frac=%v: expected %q in:\n%s", tc.frac, tc.wantRow, out)
				}
				var folded [6]bool
				folded[5] = true
				foldedOut := Render(snap, ViewState{Width: 50, Folded: folded}, false)
				if !strings.Contains(foldedOut, "▸ QUOTA · Gemini "+tc.wantFold) {
					t.Fatalf("frac=%v: expected folded %q in:\n%s", tc.frac, tc.wantFold, foldedOut)
				}
			})
		}

		if got := RenderHBar(99.6, 10, false, "quota"); got != "━━━━━━━━━─" {
			t.Fatalf("RenderHBar(99.6) = %q, want ━━━━━━━━━─", got)
		}
		if got := RenderHBar(100.0, 10, false, "quota"); got != "━━━━━━━━━━" {
			t.Fatalf("RenderHBar(100.0) = %q, want ━━━━━━━━━━", got)
		}
		if got := RenderHBar(0.0, 10, false, "quota"); got != "──────────" {
			t.Fatalf("RenderHBar(0.0) = %q, want ──────────", got)
		}
	})
}

func TestModelUsageHeliumBuiltInPricing(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Live.Models = map[string]telemetry.ModelUsageEntry{
		"gemini-helium-high": {
			Model: "gemini-helium-high",
			Runs:  2,
			Usage: telemetry.TokenUsage{
				InputTokens:     1_000_000,
				OutputTokens:    500_000,
				CacheReadTokens: 2_000_000,
				ThinkingTokens:  400_000, // already included in OutputTokens by agy
			},
		},
	}

	out := Render(snap, ViewState{Width: 50}, false)
	if !strings.Contains(out, "MODEL USAGE · 2 runs · ~$5.40 · hit 67%") {
		t.Fatalf("missing Helium cost total in MODEL USAGE header:\n%s", out)
	}
	if !strings.Contains(out, "helium-high (2×) · ~$5.40") {
		t.Fatalf("missing Helium model line with cost:\n%s", out)
	}
}

func TestRenderEngramModes(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		ok        bool
		mode      string
		wantPlain string
		wantANSI  string
	}{
		{name: "mcp_mode", ok: true, mode: EngramModeMCP, wantPlain: "Engram mcp", wantANSI: cliout.Green},
		{name: "http_mode", ok: true, mode: EngramModeHTTP, wantPlain: "Engram ok", wantANSI: cliout.Green},
		{name: "empty_mode_compat", ok: true, mode: "", wantPlain: "Engram ok", wantANSI: cliout.Green},
		{name: "off", ok: false, mode: "", wantPlain: "Engram off", wantANSI: cliout.Amber},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := sampleSnapshot(now)
			snap.EngramOK = tc.ok
			snap.EngramMode = tc.mode

			plain := Render(snap, ViewState{Width: 50}, false)
			if !strings.Contains(plain, tc.wantPlain) {
				t.Fatalf("plain output missing %q:\n%s", tc.wantPlain, plain)
			}
			colored := Render(snap, ViewState{Width: 50}, true)
			wantStyled := cliout.Style(tc.wantPlain, tc.wantANSI, true)
			if !strings.Contains(colored, wantStyled) {
				t.Fatalf("colored output missing %q:\n%q", wantStyled, colored)
			}
		})
	}
}

func TestSnapshotJSONEngramMode(t *testing.T) {
	cases := []struct {
		name        string
		mode        string
		wantPresent bool
		wantValue   string
	}{
		{name: "mcp", mode: "mcp", wantPresent: true, wantValue: "mcp"},
		{name: "http", mode: "http", wantPresent: true, wantValue: "http"},
		{name: "empty_omitted", mode: "", wantPresent: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(Snapshot{EngramMode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			got, ok := decoded["engram_mode"]
			if ok != tc.wantPresent {
				t.Fatalf("engram_mode present=%v, want %v (json=%s)", ok, tc.wantPresent, string(data))
			}
			if tc.wantPresent && got != tc.wantValue {
				t.Fatalf("engram_mode=%v, want %q", got, tc.wantValue)
			}
		})
	}
}

func TestRenderTasksFailedAndSkippedDistinct(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Tasks = &FeatureTasks{
		File:    "odd/tasks/statuses.md",
		Feature: "statuses",
		Done:    1,
		Total:   5,
		Items: []TaskItem{
			{ID: "T1", Title: "Done item", Status: "done"},
			{ID: "T2", Title: "Active item", Status: "in_progress"},
			{ID: "T3", Title: "Pending item", Status: "pending"},
			{ID: "T4", Title: "Failed item", Status: "failed"},
			{ID: "T5", Title: "Skipped item", Status: "skipped"},
		},
	}

	plain := Render(snap, ViewState{Width: 50}, false)
	for _, want := range []string{
		"✓ T1  Done item",
		"◐ T2  Active item",
		"○ T3  Pending item",
		"✗ T4  Failed item",
		"– T5  Skipped item",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("plain TASKS output missing %q:\n%s", want, plain)
		}
	}

	colored := Render(snap, ViewState{Width: 50}, true)
	if !strings.Contains(colored, cliout.Style("✗", cliout.Red, true)) {
		t.Fatalf("expected red ✗ for failed task:\n%q", colored)
	}
	if !strings.Contains(colored, cliout.Style("–", cliout.Dim, true)) {
		t.Fatalf("expected dim – for skipped task:\n%q", colored)
	}
}

func TestRenderModelUsageSnapshotCostsAndUnpricedIndicator(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Live.Models = map[string]telemetry.ModelUsageEntry{
		"gemini-4-neon-high": {
			Model: "gemini-4-neon-high",
			Runs:  2,
			Usage: telemetry.TokenUsage{
				InputTokens:  100_000,
				OutputTokens: 10_000,
				TotalTokens:  110_000,
			},
		},
		"custom-unknown-v1": {
			Model: "custom-unknown-v1",
			Runs:  1,
			Usage: telemetry.TokenUsage{
				InputTokens:  50_000,
				OutputTokens: 5_000,
				TotalTokens:  55_000,
			},
		},
	}
	// Inject precomputed snapshot costs to verify Render prefers snapshot cost fields over recomputing.
	total := 7.77
	snap.TotalCostUSD = &total
	snap.ModelCostUSD = map[string]float64{
		"gemini-4-neon-high": 7.77,
	}

	out := Render(snap, ViewState{Width: 64}, false)
	if !strings.Contains(out, "~$7.77") {
		t.Fatalf("expected Render to use snap.TotalCostUSD (~$7.77):\n%s", out)
	}
	if !strings.Contains(out, "neon-high (2×) · ~$7.77") {
		t.Fatalf("expected Render to use snap.ModelCostUSD (~$7.77):\n%s", out)
	}
	if !strings.Contains(out, "(+1 unpriced)") {
		t.Fatalf("expected (+1 unpriced) indicator in header:\n%s", out)
	}
	if !strings.Contains(out, "custom-unknown-v1 (1×) · n/a") {
		t.Fatalf("expected n/a indicator on unpriced model row:\n%s", out)
	}
}

func TestRenderRDDStaleStatusAmber(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.RDDStatus = "stale"
	snap.RDDLineage = "review-old-1"

	plain := Render(snap, ViewState{Width: 50}, false)
	if !strings.Contains(plain, "⚠ stale (review-old-1)") {
		t.Fatalf("expected stale warning with lineage:\n%s", plain)
	}
	colored := Render(snap, ViewState{Width: 50}, true)
	if !strings.Contains(colored, cliout.Style("⚠ stale", cliout.Amber, true)) {
		t.Fatalf("expected amber stale status:\n%q", colored)
	}
}

func TestWatchRefreshTriggerCoalescingAndViewReset(t *testing.T) {
	tr := newRefreshTrigger()
	tr.Signal(false)
	tr.Signal(true) // upgrade pending to force=true while already queued
	ok, force := tr.TakePending()
	if !ok || !force {
		t.Fatalf("TakePending = (%v, %v), want (true, true)", ok, force)
	}
	if ok2, _ := tr.TakePending(); ok2 {
		t.Fatalf("expected second TakePending to return false after drain")
	}

	view := ViewState{
		ViewMode:  ViewProject,
		SessionID: "pinned-old-session",
		Sessions: []telemetry.SessionSummary{
			{ConversationID: "latest-session"},
		},
	}
	quit, refresh := applyWatchKey(&view, "v", 10)
	if quit || !refresh || view.ViewMode != ViewSession || view.SessionID != "" {
		t.Fatalf("v from project -> session should clear pinned SessionID, got quit=%v refresh=%v view=%+v", quit, refresh, view)
	}

	// reconcilePinnedSession clears stale pin when SessionID is no longer in snap.Sessions.
	viewPinned := ViewState{ViewMode: ViewSession, SessionID: "ghost-subagent-id"}
	snap := &Snapshot{
		ViewMode:  ViewSession,
		SessionID: "real-latest-id",
		Sessions:  []telemetry.SessionSummary{{ConversationID: "real-latest-id"}},
	}
	reconcilePinnedSession(&viewPinned, snap)
	if viewPinned.SessionID != "" || viewPinned.ActiveSessionID != "real-latest-id" {
		t.Fatalf("reconcilePinnedSession failed to clear stale pin: %+v", viewPinned)
	}
}

func TestRenderSpanishSidebarAndAllRDDStatuses(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Live.Agents[0].Role = "gentle-ai-verify"
	snap.RDDStatus = "review_due"
	snap.RDDTier = "high_risk"

	out := Render(snap, ViewState{Width: 58, Lang: LangES}, false)
	for _, want := range []string{
		"vista",
		"estado",
		"trabajando",
		"TAREAS · right-sidebar (1/3)",
		"TRABAJOS · 1 en curso",
		"AGENTES · recientes",
		"verif.",
		"CAMBIOS Y REVISIÓN",
		"cambios",
		"⚠ revisión pendiente (riesgo alto)",
		"Engram activo",
		"USO DE MODELOS · 5 ejec.",
		"ent 420k · sal 12k · c 1.7M (80%)",
		"CUOTA · uso agy (",
		"semanal",
		"reinicio",
		"hace 15s",
		"1-6 plegar · v vista · s chat · l · t normal · r · q",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Spanish sidebar missing %q:\n%s", want, out)
		}
	}

	// Verify EN footer includes l and t hints at width 54 and full l lang at width 64.
	outEN54 := Render(snap, ViewState{Width: 54, Lang: LangEN}, false)
	if !strings.Contains(outEN54, "1-6 fold · v view · s chat · l · t normal · r · q") {
		t.Errorf("width 54 EN sidebar missing 'l · t normal' footer:\n%s", outEN54)
	}
	outENWide := Render(snap, ViewState{Width: 64, Lang: LangEN}, false)
	if !strings.Contains(outENWide, "1-6 fold · v view · s chat · l lang · t normal · r · q quit") {
		t.Errorf("wide EN sidebar missing 'l lang · t normal' footer:\n%s", outENWide)
	}

	// Verify all Spanish RDD status strings
	rddCases := []struct {
		status  string
		tier    string
		lineage string
		want    string
	}{
		{"up to date", "", "", "✓ al día"},
		{"acknowledged", "", "rev-1", "✓ revisión confirmada (rev-1)"},
		{"approved", "", "rev-2", "✓ aprobada (falta confirmar) (rev-2)"},
		{"frozen", "", "rev-3", "◐ revisión en curso (rev-3)"},
		{"review_due", "high_risk", "", "⚠ revisión pendiente (riesgo alto)"},
		{"review_due", "medium", "", "⚠ revisión pendiente (riesgo medio)"},
		{"review_due", "low", "", "⚠ revisión pendiente (riesgo bajo)"},
		{"stale", "", "", "⚠ cambios nuevos sin evaluar"},
		{"correction_required", "", "rev-4", "✗ requiere corrección (rev-4)"},
		{"escalated", "", "rev-5", "⚠ escalada (requiere decisión) (rev-5)"},
		{"off", "", "", "○ desactivada"},
		{"no git", "", "", "— sin repositorio git"},
		{"unavailable", "", "", "⚠ no disponible"},
		{"loading", "", "", "○ cargando..."},
	}
	for _, tc := range rddCases {
		s := sampleSnapshot(now)
		s.RDDStatus = tc.status
		s.RDDTier = tc.tier
		s.RDDLineage = tc.lineage
		rendered := Render(s, ViewState{Width: 58, Lang: LangES}, false)
		if !strings.Contains(rendered, tc.want) {
			t.Errorf("Spanish RDD(%q/%q) missing %q in:\n%s", tc.status, tc.tier, tc.want, rendered)
		}
	}

	// Verify loading statusline label translation (ES vs EN) and dim styling.
	if got := formatStatuslineRDDBadgeLabel("loading", LangES); got != "cargando..." {
		t.Errorf("ES statusline loading label = %q, want %q", got, "cargando...")
	}
	if got := formatStatuslineRDDBadgeLabel("loading", LangEN); got != "loading" {
		t.Errorf("EN statusline loading label = %q, want %q", got, "loading")
	}
	if got := formatStatuslineRDDBadgeForLang("loading", LangES, true); got != cliout.Style("cargando...", cliout.Dim, true) {
		t.Errorf("ES colored statusline loading badge = %q, want dim cargando...", got)
	}
	slES := renderStatuslineForLang(StatuslineData{Mode: "organic", RDDStatus: "loading"}, false, LangES)
	if !strings.Contains(slES, "cargando...") {
		t.Errorf("ES rendered statusline missing cargando...: %q", slES)
	}
	slEN := renderStatuslineForLang(StatuslineData{Mode: "organic", RDDStatus: "loading"}, false, LangEN)
	if !strings.Contains(slEN, "RDD loading") {
		t.Errorf("EN rendered statusline missing RDD loading: %q", slEN)
	}
}

func TestWatchKeyLangTogglePersists(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	view := ViewState{Lang: LangEN}

	if quit, refresh := applyWatchKey(&view, "l", 0); quit || refresh {
		t.Fatalf("expected 'l' not to quit or trigger slow refresh")
	}
	if view.Lang != LangES {
		t.Fatalf("view.Lang = %q, want %q", view.Lang, LangES)
	}
	if got := telemetry.LoadUILang(); got != LangES {
		t.Fatalf("persisted UI lang = %q, want %q", got, LangES)
	}

	applyWatchKey(&view, "L", 0)
	if view.Lang != LangEN {
		t.Fatalf("view.Lang after second toggle = %q, want %q", view.Lang, LangEN)
	}
	if got := telemetry.LoadUILang(); got != LangEN {
		t.Fatalf("persisted UI lang after second toggle = %q, want %q", got, LangEN)
	}
}

func TestRunCLISidebarLangSubcommand(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_LANG", "")

	// Default status is en / default
	outStatus := captureStdout(t, func() {
		if err := RunCLI([]string{"lang", "status", "--json"}); err != nil {
			t.Fatalf("RunCLI lang status --json failed: %v", err)
		}
	})
	var res struct {
		Lang   string `json:"lang"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal([]byte(outStatus), &res); err != nil {
		t.Fatalf("invalid lang status JSON %q: %v", outStatus, err)
	}
	if res.Lang != "en" || res.Source != "default" {
		t.Fatalf("unexpected default lang status: %+v", res)
	}

	// Set to es
	outSet := captureStdout(t, func() {
		if err := RunCLI([]string{"lang", "set", "es", "--json"}); err != nil {
			t.Fatalf("RunCLI lang set es --json failed: %v", err)
		}
	})
	if err := json.Unmarshal([]byte(outSet), &res); err != nil {
		t.Fatalf("invalid lang set JSON %q: %v", outSet, err)
	}
	if res.Lang != "es" || telemetry.LoadUILang() != "es" {
		t.Fatalf("lang set es failed: res=%+v saved=%q", res, telemetry.LoadUILang())
	}

	// Status now reports saved es
	outStatus2 := captureStdout(t, func() {
		if err := RunCLI([]string{"lang", "status", "--json"}); err != nil {
			t.Fatalf("RunCLI lang status --json failed: %v", err)
		}
	})
	if err := json.Unmarshal([]byte(outStatus2), &res); err != nil {
		t.Fatal(err)
	}
	if res.Lang != "es" || res.Source != "saved" {
		t.Fatalf("expected saved es, got %+v", res)
	}

	// Invalid lang returns error
	if err := RunCLI([]string{"lang", "set", "klingon"}); err == nil {
		t.Fatalf("expected error for unsupported lang")
	}
	// Invalid subcommand returns error
	if err := RunCLI([]string{"lang", "bogus"}); err == nil {
		t.Fatalf("expected error for invalid lang subcommand")
	}
	// Extra trailing positional argument returns error in lang status and leaves saved lang unchanged
	if err := RunCLI([]string{"lang", "status", "es"}); err == nil {
		t.Fatalf("expected error for extra positional argument in lang status")
	}
	// Extra trailing positional argument returns error and leaves saved lang unchanged
	if err := RunCLI([]string{"lang", "set", "es", "extra"}); err == nil {
		t.Fatalf("expected error for extra trailing positional argument in lang set")
	}
	if err := RunCLI([]string{"lang", "set", "en", "extra"}); err == nil {
		t.Fatalf("expected error for extra trailing positional argument in lang set en")
	}
	if got := telemetry.LoadUILang(); got != "es" {
		t.Fatalf("rejected lang command mutated saved UI lang: got %q, want %q", got, "es")
	}
}

