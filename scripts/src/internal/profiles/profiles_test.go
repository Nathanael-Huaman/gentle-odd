package profiles

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestValidateProfileNameTable(t *testing.T) {
	valid := []string{"default", "a", "A1._-x", "strict-fd", strings.Repeat("x", 64)}
	for _, n := range valid {
		if err := ValidateProfileName(n); err != nil {
			t.Errorf("expected %q valid, got %v", n, err)
		}
	}
	invalid := []string{"", " ", "  x", "x ", "a/b", `a\b`, "../x", "a b", "a\tb", "a\nb", "__proto__", "constructor", "prototype", "-lead", ".lead", strings.Repeat("x", 65), "café"}
	for _, n := range invalid {
		if err := ValidateProfileName(n); err == nil {
			t.Errorf("expected %q invalid", n)
		}
	}
}

func TestProfileDuplicateRenameDeleteExportImport(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	load := func() *ProfilesFile {
		t.Helper()
		pf, _, err := LoadProfiles()
		must(err, "load profiles")
		return pf
	}

	must(RunCLI([]string{"create", "alpha", "--mode", ModeFullDelegation}), "create alpha")
	must(RunCLI([]string{"set-role", "gentle-ai-worker", "--profile", "alpha", "--model", "m-worker", "--fallback", "fb-1,fb-2"}), "set-role alpha")

	// duplicate: deep copy of roles + workflow
	must(RunCLI([]string{"duplicate", "alpha", "beta"}), "duplicate alpha->beta")
	pf := load()
	if got := pf.Profiles["beta"]["gentle-ai-worker"]; got.Model != "m-worker" || len(got.Fallbacks) != 2 {
		t.Fatalf("duplicate must copy routing, got %+v", got)
	}
	if pf.Workflow["beta"].OrchestratorMode != ModeFullDelegation {
		t.Fatalf("duplicate must copy workflow, got %+v", pf.Workflow["beta"])
	}
	if err := RunCLI([]string{"duplicate", "alpha", "beta"}); err == nil {
		t.Error("duplicate onto existing name must fail")
	}
	if err := RunCLI([]string{"duplicate", "missing", "x1"}); err == nil {
		t.Error("duplicate of missing profile must fail")
	}
	must(RunCLI([]string{"set-role", "gentle-ai-worker", "--profile", "beta", "--fallback", "only"}), "set-role beta")
	if n := len(load().Profiles["alpha"]["gentle-ai-worker"].Fallbacks); n != 2 {
		t.Errorf("duplicate must deep-copy fallbacks; alpha now has %d", n)
	}

	// rename: moves Active + Workflow key
	must(RunCLI([]string{"use", "beta"}), "use beta")
	must(RunCLI([]string{"rename", "beta", "gamma"}), "rename beta->gamma")
	pf = load()
	if pf.Active != "gamma" {
		t.Errorf("rename must move Active, got %q", pf.Active)
	}
	if _, ok := pf.Profiles["beta"]; ok {
		t.Error("rename must remove old profile key")
	}
	if _, ok := pf.Workflow["beta"]; ok {
		t.Error("rename must remove old workflow key")
	}
	if pf.Workflow["gamma"].OrchestratorMode != ModeFullDelegation {
		t.Error("rename must move workflow entry to new name")
	}

	// invalid renames fail and leave the store byte-identical
	before, err := os.ReadFile(profilesPath())
	must(err, "read store before invalid renames")
	for _, bad := range []string{"", " ", "a/b", `a\b`, "../x", "__proto__", "alpha"} {
		if err := RunCLI([]string{"rename", "gamma", bad}); err == nil {
			t.Errorf("rename to %q must fail", bad)
		}
	}
	after, err := os.ReadFile(profilesPath())
	must(err, "read store after invalid renames")
	if string(before) != string(after) {
		t.Error("rejected renames must leave profiles.json unchanged")
	}

	// export alpha to a file: single-profile payload
	out := filepath.Join(t.TempDir(), "alpha.json")
	must(RunCLI([]string{"export", "alpha", "--out", out}), "export alpha")
	data, err := os.ReadFile(out)
	must(err, "read export file")
	var payload struct {
		Kind  string `json:"kind"`
		Name  string `json:"name"`
		Roles map[string]struct {
			Model     string   `json:"model"`
			Fallbacks []string `json:"fallbacks"`
		} `json:"roles"`
	}
	must(json.Unmarshal(data, &payload), "decode export payload")
	if payload.Kind != ProfileExportKind || payload.Name != "alpha" {
		t.Fatalf("unexpected export payload header: %+v", payload)
	}
	if len(payload.Roles["gentle-ai-worker"].Fallbacks) != 2 {
		t.Fatalf("export must carry all fallbacks: %+v", payload.Roles["gentle-ai-worker"])
	}
	if err := RunCLI([]string{"export", "missing", "--out", out}); err == nil {
		t.Error("export of missing profile must fail")
	}

	// import: override name, conflict without --force, then --force
	must(RunCLI([]string{"import", "--in", out, "--name", "imported"}), "import as imported")
	pf = load()
	if _, ok := pf.Profiles["imported"]; !ok {
		t.Fatal("import must create the overridden profile")
	}
	if pf.Workflow["imported"].OrchestratorMode != ModeFullDelegation {
		t.Error("import must carry the workflow mode")
	}
	if err := RunCLI([]string{"import", "--in", out, "--name", "imported"}); err == nil {
		t.Error("re-import without --force must fail")
	}
	must(RunCLI([]string{"import", "--in", out, "--name", "imported", "--force"}), "force import")
	// payload default name (alpha) already exists
	if err := RunCLI([]string{"import", "--in", out}); err == nil {
		t.Error("import under existing payload name without --force must fail")
	}
	if err := RunCLI([]string{"import", "--in", out, "--name", "a/b"}); err == nil {
		t.Error("import with invalid override name must fail")
	}

	// invalid import payloads: bad kind, unknown role, bad effort, bad name
	badDir := t.TempDir()
	writeBad := func(name, body string) string {
		p := filepath.Join(badDir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	badCases := map[string]string{
		"kind":    `{"kind":"nope","version":1,"name":"badkind","roles":{"gentle-ai-worker":{"model":"m"}}}`,
		"role":    `{"kind":"` + ProfileExportKind + `","version":1,"name":"badrole","roles":{"no-such-role":{"model":"m"}}}`,
		"effort":  `{"kind":"` + ProfileExportKind + `","version":1,"name":"badeffort","roles":{"gentle-ai-worker":{"model":"m","effort":"turbo"}}}`,
		"name":    `{"kind":"` + ProfileExportKind + `","version":1,"name":"a/b","roles":{"gentle-ai-worker":{"model":"m"}}}`,
		"version": `{"kind":"` + ProfileExportKind + `","version":99,"name":"badver","roles":{"gentle-ai-worker":{"model":"m"}}}`,
	}
	for label, body := range badCases {
		p := writeBad(label+".json", body)
		if err := RunCLI([]string{"import", "--in", p}); err == nil {
			t.Errorf("import with bad %s must fail", label)
		}
	}
	pf = load()
	for _, name := range []string{"badkind", "badrole", "badeffort", "badver"} {
		if _, ok := pf.Profiles[name]; ok {
			t.Errorf("rejected import must not create profile %q", name)
		}
	}

	// delete active profile (gamma): Active moves to a survivor, workflow entry gone
	must(RunCLI([]string{"delete", "gamma"}), "delete active gamma")
	pf = load()
	if _, ok := pf.Profiles["gamma"]; ok {
		t.Error("delete must remove the profile")
	}
	if pf.Active == "gamma" {
		t.Error("delete of active profile must move Active")
	}
	if _, ok := pf.Workflow["gamma"]; ok {
		t.Error("delete must remove the workflow entry")
	}
	if err := RunCLI([]string{"delete", "gamma"}); err == nil {
		t.Error("delete of missing profile must fail")
	}
	if err := RunCLI([]string{"delete", "a/b"}); err == nil {
		t.Error("delete with invalid name must fail")
	}

	// refuse deleting the last remaining profile
	must(RunCLI([]string{"delete", "alpha"}), "delete alpha")
	must(RunCLI([]string{"delete", "imported"}), "delete imported")
	pf = load()
	if len(pf.Profiles) != 1 {
		t.Fatalf("expected exactly the default profile left, got %v", pf.Profiles)
	}
	if err := RunCLI([]string{"delete", pf.Active}); err == nil {
		t.Error("deleting the last remaining profile must fail")
	}
	if n := len(load().Profiles); n != 1 {
		t.Errorf("refused last-profile delete must leave the store unchanged, profiles=%d", n)
	}
}

func TestProfileRenameDeleteUpdatesRepoPin(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := initTestRepo(t)
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must(RunCLI([]string{"create", "pinned-1"}), "create pinned-1")
	must(RunCLI([]string{"pin", "pinned-1", "--cwd", repo}), "pin pinned-1")
	if got := ReadRepoPin(repo); got != "pinned-1" {
		t.Fatalf("expected pin pinned-1, got %q", got)
	}
	must(RunCLI([]string{"rename", "pinned-1", "pinned-2", "--cwd", repo}), "rename pinned")
	if got := ReadRepoPin(repo); got != "pinned-2" {
		t.Fatalf("rename must update the repo pin, got %q", got)
	}
	must(RunCLI([]string{"delete", "pinned-2", "--cwd", repo}), "delete pinned")
	if got := ReadRepoPin(repo); got != "" {
		t.Fatalf("delete must clear a repo pin naming the deleted profile, got %q", got)
	}
}

func TestProfileDuplicateRejectsUnknownFlagsAndPreservesStore(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must(RunCLI([]string{"create", "alpha"}), "create alpha")
	storePath := filepath.Join(stateDir, "profiles.json")
	before, err := os.ReadFile(storePath)
	must(err, "read store before bad duplicate")

	cases := []struct {
		name  string
		yargs []string
	}{
		{"duplicate unknown flag", []string{"duplicate", "alpha", "beta", "--bogus"}},
		{"duplicate unexpected extra arg", []string{"duplicate", "alpha", "beta", "extra"}},
		{"rename unknown flag", []string{"rename", "alpha", "beta", "--bogus"}},
		{"rename unexpected extra arg", []string{"rename", "alpha", "beta", "extra"}},
		{"delete unknown flag", []string{"delete", "alpha", "--bogus"}},
		{"delete unexpected extra arg", []string{"delete", "alpha", "extra"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := RunCLI(tc.yargs); err == nil {
				t.Fatalf("expected error for args %v, got nil", tc.yargs)
			}
			after, err := os.ReadFile(storePath)
			must(err, "read store after rejected command")
			if string(before) != string(after) {
				t.Fatalf("rejected command %v must leave profiles.json byte-identical", tc.yargs)
			}
		})
	}

	// Happy paths still work: duplicate with no trailing args, rename/delete with --cwd.
	must(RunCLI([]string{"duplicate", "alpha", "beta"}), "duplicate alpha->beta")
	must(RunCLI([]string{"rename", "beta", "gamma"}), "rename beta->gamma")
	must(RunCLI([]string{"delete", "gamma"}), "delete gamma")
}

func TestProfileExportRejectsIgnoredArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(string) []string
	}{
		{"positional before flag", func(p string) []string { return []string{"export", "default", "extra", "--out", p} }},
		{"empty output", func(string) []string { return []string{"export", "default", "--out", ""} }},
		{"whitespace output", func(string) []string { return []string{"export", "default", "--out", "   "} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
			out := filepath.Join(t.TempDir(), "export.json")
			if err := RunCLI(tc.args(out)); err == nil {
				t.Error("expected export to reject arguments")
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("output file must not exist: %v", err)
			}
		})
	}
}

func TestProfileImportRejectsIgnoredArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(string) []string
	}{
		{"positional before flag", func(p string) []string { return []string{"import", "--in", p, "extra", "--name", "alt"} }},
		{"empty name", func(p string) []string { return []string{"import", "--in", p, "--name", ""} }},
		{"whitespace name", func(p string) []string { return []string{"import", "--in", p, "--name", "   "} }},
		{"padded name", func(p string) []string { return []string{"import", "--in", p, "--name", " alt "} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("GENTLE_ODD_STATE_DIR", state)
			in := filepath.Join(t.TempDir(), "export.json")
			for _, args := range [][]string{{"create", "seed"}, {"export", "seed", "--out", in}, {"delete", "seed"}} {
				if err := RunCLI(args); err != nil {
					t.Fatalf("setup %v: %v", args, err)
				}
			}
			store := filepath.Join(state, "profiles.json")
			before, err := os.ReadFile(store)
			if err != nil {
				t.Fatal(err)
			}
			if err := RunCLI(tc.args(in)); err == nil {
				t.Error("expected import to reject arguments")
			}
			after, err := os.ReadFile(store)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Error("rejected import must leave profiles.json byte-identical")
			}
		})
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

func captureStdoutProfiles(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	runErr := fn()
	_ = w.Close()
	var buf [64 * 1024]byte
	var out strings.Builder
	for {
		n, rErr := r.Read(buf[:])
		if n > 0 {
			out.Write(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	_ = r.Close()
	return out.String(), runErr
}

func TestProfileCLIOutputFormatting(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("GENTLE_ODD_OUTPUT", "")
	t.Setenv("GENTLE_ODD_COLOR", "")
	t.Setenv("NO_COLOR", "1")
	repo := initTestRepo(t)

	// Default non-TTY `profile show` emits valid JSON.
	rawShow, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"show", "--cwd", repo})
	})
	if err != nil {
		t.Fatalf("profile show json failed: %v", err)
	}
	var showPayload map[string]any
	if err := json.Unmarshal([]byte(rawShow), &showPayload); err != nil {
		t.Fatalf("expected valid JSON from default piped profile show, got %v\n%s", err, rawShow)
	}

	// `profile show --pretty` renders Design-B box.
	prettyShow, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"show", "--cwd", repo, "--pretty"})
	})
	if err != nil {
		t.Fatalf("profile show --pretty failed: %v", err)
	}
	for _, want := range []string{"╭─ Gentle ODD · Active Profile", "gentle-ai-worker", "organic"} {
		if !strings.Contains(prettyShow, want) {
			t.Fatalf("profile show --pretty missing %q:\n%s", want, prettyShow)
		}
	}

	// `profile create` and `profile use` with --pretty.
	prettyCreate, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"create", "dev", "--mode", ModeFullDelegation, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyCreate, "╭─ Gentle ODD · Profile") || !strings.Contains(prettyCreate, "dev") {
		t.Fatalf("profile create --pretty unexpected: err=%v\n%s", err, prettyCreate)
	}
	prettyUse, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"use", "dev", "--pretty"})
	})
	if err != nil || !strings.Contains(prettyUse, "╭─ Gentle ODD · Profile") || !strings.Contains(prettyUse, "dev") {
		t.Fatalf("profile use --pretty unexpected: err=%v\n%s", err, prettyUse)
	}

	// `profile list --pretty` marks active profile with `*`.
	prettyList, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"list", "--pretty"})
	})
	if err != nil || !strings.Contains(prettyList, "╭─ Gentle ODD · Profiles") || !strings.Contains(prettyList, "* dev") {
		t.Fatalf("profile list --pretty unexpected: err=%v\n%s", err, prettyList)
	}

	// `profile mode status --pretty`.
	prettyMode, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"mode", "status", "--cwd", repo, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyMode, "╭─ Gentle ODD · Orchestrator Mode") {
		t.Fatalf("profile mode status --pretty unexpected: err=%v\n%s", err, prettyMode)
	}

	// Conflict `--json --pretty` must fail without mutating profiles.json.
	before, err := os.ReadFile(profilesPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := RunCLI([]string{"create", "bad-conflict", "--json", "--pretty"}); err == nil || !strings.Contains(err.Error(), "cannot combine --json and --pretty") {
		t.Fatalf("expected conflict error on create --json --pretty, got %v", err)
	}
	after, err := os.ReadFile(profilesPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("conflicting flags must not mutate profiles.json")
	}

	// `profile export` to stdout must ALWAYS stay valid JSON even with GENTLE_ODD_OUTPUT=pretty.
	t.Setenv("GENTLE_ODD_OUTPUT", "pretty")
	rawExport, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"export", "dev"})
	})
	if err != nil {
		t.Fatalf("profile export stdout failed: %v", err)
	}
	var exp ProfileExportPayload
	if err := json.Unmarshal([]byte(rawExport), &exp); err != nil || exp.Name != "dev" {
		t.Fatalf("profile export stdout must remain valid JSON even when GENTLE_ODD_OUTPUT=pretty: err=%v\n%s", err, rawExport)
	}

	// `profile export --out <file> --pretty` renders confirmation box.
	outFile := filepath.Join(t.TempDir(), "dev.json")
	prettyExport, err := captureStdoutProfiles(t, func() error {
		return RunCLI([]string{"export", "dev", "--out", outFile, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyExport, "╭─ Gentle ODD · Profile") || !strings.Contains(prettyExport, "dev.json") {
		t.Fatalf("profile export --out --pretty unexpected: err=%v\n%s", err, prettyExport)
	}
}

func TestProfileHelpExitsNil(t *testing.T) {
	for _, args := range [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"list", "--help"},
		{"show", "--help"},
		{"mode", "--help"},
		{"mode", "status", "--help"},
		{"mode", "set", "--help"},
		{"create", "--help"},
		{"use", "--help"},
		{"pin", "--help"},
		{"unpin", "--help"},
		{"set-role", "--help"},
		{"duplicate", "--help"},
		{"rename", "--help"},
		{"delete", "--help"},
		{"export", "--help"},
		{"import", "--help"},
	} {
		if err := RunCLI(args); err != nil {
			t.Errorf("profiles.RunCLI(%v) returned %v, want nil", args, err)
		}
	}
}

func TestResolveEffectiveModeZeroGitSubprocesses(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES"} {
		orig, had := os.LookupEnv(k)
		_ = os.Unsetenv(k)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(k, orig)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}

	repo := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"add", "."},
		{"commit", "-m", "chore: init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	wt := filepath.Join(t.TempDir(), "wt-linked")
	cmd := exec.Command("git", "worktree", "add", "-b", "feat/wt", wt)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add failed: %v\n%s", err, string(out))
	}

	if err := RunCLI([]string{"create", "pinned-fd", "--mode", ModeFullDelegation}); err != nil {
		t.Fatalf("create profile failed: %v", err)
	}
	if err := RunCLI([]string{"pin", "pinned-fd", "--cwd", repo}); err != nil {
		t.Fatalf("pin profile failed: %v", err)
	}

	nested := filepath.Join(repo, "nested", "dir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	// Clear PATH so any git subprocess invocation fails.
	t.Setenv("PATH", "")

	for _, dir := range []string{repo, nested, wt} {
		got := ResolveEffectiveMode(dir)
		if got.Mode != ModeFullDelegation || got.Profile != "pinned-fd" || got.Source != "profile:pinned-fd" {
			t.Fatalf("ResolveEffectiveMode(%q) without PATH = %+v, want Mode=%q Profile=%q Source=%q", dir, got, ModeFullDelegation, "pinned-fd", "profile:pinned-fd")
		}
	}

	// Repo-local mode override also resolves with PATH="" across repo and linked worktree.
	if err := SetRepoMode(wt, ModeOrganic); err != nil {
		t.Fatalf("SetRepoMode(%q) without PATH failed: %v", wt, err)
	}
	for _, dir := range []string{repo, nested, wt} {
		got := ResolveEffectiveMode(dir)
		if got.Mode != ModeOrganic || got.Profile != "pinned-fd" || got.Source != "repo" {
			t.Fatalf("ResolveEffectiveMode(%q) with repo mode override and no PATH = %+v, want Mode=%q Profile=%q Source=%q", dir, got, ModeOrganic, "pinned-fd", "repo")
		}
	}
}
