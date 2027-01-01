package telemetry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRDDVerdictRoundtripAndIsolation(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)

	repoA := filepath.Join(t.TempDir(), "repo-a")
	repoB := filepath.Join(t.TempDir(), "repo-b")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatalf("mkdir repoA: %v", err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatalf("mkdir repoB: %v", err)
	}

	pathA := RDDVerdictPath(repoA)
	pathB := RDDVerdictPath(repoB)
	if pathA == pathB {
		t.Fatalf("expected distinct verdict paths for distinct repos, got %q", pathA)
	}
	if filepath.Dir(pathA) != stateDir {
		t.Fatalf("expected verdict path under StateDir %q, got %q", stateDir, pathA)
	}
	if pathWithSlash := RDDVerdictPath(repoA + string(filepath.Separator)); pathWithSlash != pathA {
		t.Fatalf("expected canonical path match for trailing slash: %q vs %q", pathWithSlash, pathA)
	}

	linkA := filepath.Join(t.TempDir(), "repo-a-link")
	if err := os.Symlink(repoA, linkA); err != nil {
		t.Fatalf("symlink repoA: %v", err)
	}
	if RDDVerdictPath(linkA) != pathA {
		t.Fatalf("expected symlink repo path to match canonical path: %q vs %q", RDDVerdictPath(linkA), pathA)
	}

	before := time.Now().UTC().Add(-time.Second)
	inA := RDDVerdict{
		HeadSHA:   "  abc123def456  ",
		Status:    "  clean  ",
		Tier:      "  low_risk  ",
		ReviewDue: false,
		Lineage:   "  lin-1  ",
	}
	if err := SaveRDDVerdict(repoA, inA); err != nil {
		t.Fatalf("SaveRDDVerdict(repoA): %v", err)
	}
	after := time.Now().UTC().Add(time.Second)

	info, err := os.Stat(pathA)
	if err != nil {
		t.Fatalf("stat verdict file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("expected verdict file perms 0600, got %o", got)
	}

	gotA, ok := LoadRDDVerdict(repoA)
	if !ok || gotA == nil {
		t.Fatalf("LoadRDDVerdict(repoA) returned (%v, %v), want valid verdict", gotA, ok)
	}
	if gotA.HeadSHA != "abc123def456" || gotA.Status != "clean" || gotA.Tier != "low_risk" || gotA.ReviewDue || gotA.Lineage != "lin-1" {
		t.Fatalf("unexpected verdict for repoA: %+v", *gotA)
	}
	if gotA.UpdatedAt.IsZero() || gotA.UpdatedAt.Before(before) || gotA.UpdatedAt.After(after) {
		t.Fatalf("expected UpdatedAt in [%v, %v], got %v", before, after, gotA.UpdatedAt)
	}

	explicitTime := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	inB := RDDVerdict{
		HeadSHA:   "999888777666",
		Status:    "review_due",
		Tier:      "high_risk",
		ReviewDue: true,
		Lineage:   "lin-2",
		UpdatedAt: explicitTime,
	}
	if err := SaveRDDVerdict(repoB, inB); err != nil {
		t.Fatalf("SaveRDDVerdict(repoB): %v", err)
	}

	gotB, ok := LoadRDDVerdict(repoB)
	if !ok || gotB == nil {
		t.Fatalf("LoadRDDVerdict(repoB) returned (%v, %v), want valid verdict", gotB, ok)
	}
	if gotB.HeadSHA != "999888777666" || gotB.Status != "review_due" || gotB.Tier != "high_risk" || !gotB.ReviewDue || gotB.Lineage != "lin-2" || !gotB.UpdatedAt.Equal(explicitTime) {
		t.Fatalf("unexpected verdict for repoB: %+v", *gotB)
	}

	// Ensure repoA was not overwritten by repoB.
	gotA2, ok := LoadRDDVerdict(repoA)
	if !ok || gotA2 == nil || gotA2.HeadSHA != "abc123def456" {
		t.Fatalf("repoA verdict mutated after saving repoB: %+v, ok=%v", gotA2, ok)
	}
}

func TestRDDVerdictValidationAndFailClosed(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)

	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}

	invalidCases := []struct {
		name string
		root string
		v    RDDVerdict
	}{
		{name: "empty root", root: "", v: RDDVerdict{HeadSHA: "abc", Status: "clean"}},
		{name: "whitespace root", root: "   ", v: RDDVerdict{HeadSHA: "abc", Status: "clean"}},
		{name: "empty head sha", root: repo, v: RDDVerdict{HeadSHA: "  ", Status: "clean"}},
		{name: "empty status", root: repo, v: RDDVerdict{HeadSHA: "abc", Status: "  "}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := SaveRDDVerdict(tc.root, tc.v); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	if got, ok := LoadRDDVerdict(""); ok || got != nil {
		t.Fatalf("LoadRDDVerdict(empty) = (%v, %v), want (nil, false)", got, ok)
	}

	verdictPath := RDDVerdictPath(repo)
	if got, ok := LoadRDDVerdict(repo); ok || got != nil {
		t.Fatalf("missing verdict file returned (%v, %v), want (nil, false)", got, ok)
	}

	failClosedPayloads := []struct {
		name string
		data string
	}{
		{name: "corrupt json", data: "{not-json"},
		{name: "missing head sha", data: `{"status":"clean"}`},
		{name: "missing status", data: `{"head_sha":"abc123"}`},
		{name: "whitespace fields", data: `{"head_sha":"   ","status":"   "}`},
		{name: "oversized payload", data: `{"head_sha":"abc","status":"clean","lineage":"` + strings.Repeat("a", 17*1024) + `"}`},
	}
	for _, tc := range failClosedPayloads {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(verdictPath, []byte(tc.data), 0o600); err != nil {
				t.Fatalf("write %s: %v", tc.name, err)
			}
			if got, ok := LoadRDDVerdict(repo); ok || got != nil {
				t.Fatalf("expected (nil, false) for %s, got (%v, %v)", tc.name, got, ok)
			}
		})
	}

	// Symlink at verdict path must fail closed.
	target := filepath.Join(t.TempDir(), "real.json")
	if err := os.WriteFile(target, []byte(`{"head_sha":"abc","status":"clean"}`), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	_ = os.Remove(verdictPath)
	if err := os.Symlink(target, verdictPath); err != nil {
		t.Fatalf("symlink verdictPath: %v", err)
	}
	if got, ok := LoadRDDVerdict(repo); ok || got != nil {
		t.Fatalf("expected (nil, false) for symlink verdict file, got (%v, %v)", got, ok)
	}
}

func TestNormalizeUILang(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "es", want: "es"},
		{raw: "ES", want: "es"},
		{raw: " ES-PE ", want: "es"},
		{raw: "es-es", want: "es"},
		{raw: "es-mx", want: "es"},
		{raw: "es-ar", want: "es"},
		{raw: "es-419", want: "es"},
		{raw: "es_CO", want: "es"},
		{raw: "spanish", want: "es"},
		{raw: "español", want: "es"},
		{raw: "Español", want: "es"},
		{raw: "espanol", want: "es"},
		{raw: "en", want: "en"},
		{raw: "EN", want: "en"},
		{raw: "en-us", want: "en"},
		{raw: "en-gb", want: "en"},
		{raw: "en_US", want: "en"},
		{raw: "english", want: "en"},
		{raw: "inglés", want: "en"},
		{raw: "Ingles", want: "en"},
		{raw: "fr", want: ""},
		{raw: "de-DE", want: ""},
		{raw: "", want: ""},
		{raw: "   ", want: ""},
		{raw: "esx", want: ""},
		{raw: "enx", want: ""},
	}
	for _, tc := range cases {
		if got := NormalizeUILang(tc.raw); got != tc.want {
			t.Errorf("NormalizeUILang(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestUILangPrefsRoundtripAndFailClosed(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)

	prefsPath := UIPrefsPath()
	wantPath := filepath.Join(stateDir, "ui-prefs.json")
	if prefsPath != wantPath {
		t.Fatalf("UIPrefsPath() = %q, want %q", prefsPath, wantPath)
	}

	if got := LoadUILang(); got != "" {
		t.Fatalf("missing ui-prefs.json: LoadUILang() = %q, want empty", got)
	}

	badPayloads := []string{
		"{corrupt",
		`{"lang":"fr"}`,
		`{"lang":""}`,
		`{"lang":"` + strings.Repeat("e", 9*1024) + `"}`,
	}
	for _, payload := range badPayloads {
		if err := os.WriteFile(prefsPath, []byte(payload), 0o600); err != nil {
			t.Fatalf("write bad prefs: %v", err)
		}
		if got := LoadUILang(); got != "" {
			t.Fatalf("payload len=%d: LoadUILang() = %q, want empty", len(payload), got)
		}
	}

	if err := SaveUILang("es"); err != nil {
		t.Fatalf("SaveUILang(es): %v", err)
	}
	info, err := os.Stat(prefsPath)
	if err != nil {
		t.Fatalf("stat ui-prefs.json: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("expected ui-prefs.json perms 0600, got %o", got)
	}
	if got := LoadUILang(); got != "es" {
		t.Fatalf("after SaveUILang(es): LoadUILang() = %q, want \"es\"", got)
	}

	if err := SaveUILang("fr"); err == nil {
		t.Fatalf("SaveUILang(fr) succeeded, want error")
	}
	if got := LoadUILang(); got != "es" {
		t.Fatalf("failed SaveUILang(fr) clobbered existing lang: got %q, want \"es\"", got)
	}

	if err := SaveUILang(""); err == nil {
		t.Fatalf("SaveUILang(empty) succeeded, want error")
	}
	if got := LoadUILang(); got != "es" {
		t.Fatalf("failed SaveUILang(empty) clobbered existing lang: got %q, want \"es\"", got)
	}

	if err := SaveUILang("en"); err != nil {
		t.Fatalf("SaveUILang(en): %v", err)
	}
	if got := LoadUILang(); got != "en" {
		t.Fatalf("after SaveUILang(en): LoadUILang() = %q, want \"en\"", got)
	}

	if err := SaveUILang("es-PE"); err != nil {
		t.Fatalf("SaveUILang(es-PE): %v", err)
	}
	if got := LoadUILang(); got != "es" {
		t.Fatalf("after SaveUILang(es-PE): LoadUILang() = %q, want \"es\"", got)
	}
}
