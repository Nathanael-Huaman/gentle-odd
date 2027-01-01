package rdd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gentle-odd/internal/cliout"
)

func gitExec(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestRDDModePrecedenceAndReadOnlyStatus(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	// Default is ON without writing files
	st := ResolveMode(repo)
	if st.Mode != "on" || st.Source != "default" {
		t.Fatalf("expected default on, got %+v", st)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "rdd-mode.json")); !os.IsNotExist(err) {
		t.Error("status check must not create rdd-mode.json")
	}

	// Repo disable
	st, err := SetMode(repo, "repo", "off")
	if err != nil || st.Mode != "off" || st.Source != "repo" {
		t.Fatalf("expected repo off, got %+v err=%v", st, err)
	}

	// Global off overrides repo enable
	if _, err := SetMode(repo, "global", "off"); err != nil {
		t.Fatal(err)
	}
	st, err = SetMode(repo, "repo", "on")
	if err != nil || st.Mode != "off" || st.Source != "global" {
		t.Fatalf("expected global off to win over repo enable, got %+v err=%v", st, err)
	}
}

func TestRDDLifecycleAssessFreezeRecordAck(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// Passive docs commit
	gitExec(t, repo, "checkout", "-b", "feat/rdd-test")
	_ = os.WriteFile(filepath.Join(repo, "docs.md"), []byte("hello\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "docs: add docs")

	a1, err := Assess(AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if a1.Tier != "passive" || a1.ReviewDue {
		t.Fatalf("expected passive, got %+v", a1)
	}

	// Security file commit -> high_risk + review-risk lens
	_ = os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "src", "auth", "guard.go"), []byte("package auth\nfunc Check() bool { return true }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "src", "auth", "guard_test.go"), []byte("package auth\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "feat(auth): add guard")

	a2, err := Assess(AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if a2.Tier != "high_risk" || !a2.ReviewDue {
		t.Fatalf("expected high_risk, got %+v", a2)
	}

	// Freeze candidate
	rec, err := Freeze(repo, a2.BaseRef, true, []string{"review-risk"}, "auth guard touched")
	if err != nil {
		t.Fatal(err)
	}
	wantChanged := []string{"docs.md", "src/auth/guard.go", "src/auth/guard_test.go"}
	if len(rec.ChangedPaths) != len(wantChanged) || rec.ChangedPaths[0] != wantChanged[0] || rec.ChangedPaths[1] != wantChanged[1] || rec.ChangedPaths[2] != wantChanged[2] {
		t.Fatalf("native Freeze Receipt.ChangedPaths = %v, want %v", rec.ChangedPaths, wantChanged)
	}
	rawRec, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawRec), `"changed_paths":["docs.md","src/auth/guard.go","src/auth/guard_test.go"]`) {
		t.Fatalf("native Freeze JSON missing changed_paths: %s", string(rawRec))
	}
	rPath := filepath.Join(repo, ".git", "gentle-odd", "receipts", rec.LineageID+".json")
	info, err := os.Stat(rPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("expected 0600 receipt perms, got %o", info.Mode().Perm())
	}

	// Malformed lens output (clean with empty evidence) must fail
	badJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":[]}]}}`)
	if _, err := RecordLens(repo, rec.LineageID, "review-risk", badJSON); err == nil {
		t.Error("expected empty evidence clean result to fail compact-v2 validation")
	}

	// Valid clean compact-v2 output -> status becomes approved
	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Reviewed src/auth/guard.go:1-2; no hardcoded secrets or bypasses."]}]}}`)
	rec, err = RecordLens(repo, rec.LineageID, "review-risk", cleanJSON)
	if err != nil || rec.Status != "approved" {
		t.Fatalf("expected approved after clean lens, got %+v err=%v", rec, err)
	}

	// Acknowledge burns authority and advances boundary
	acked, err := Acknowledge(repo, rec.LineageID)
	if err != nil || acked.Status != "acknowledged" {
		t.Fatalf("expected acknowledged, got %+v err=%v", acked, err)
	}

	// Re-acknowledging burned lineage must fail
	if _, err := Acknowledge(repo, rec.LineageID); err == nil {
		t.Error("expected burned lineage re-ack to fail")
	}

	// Re-assessing same committed HEAD returns already_reviewed
	a3, err := Assess(AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if a3.ReviewDue || a3.ReviewDueReason != "already_reviewed" {
		t.Fatalf("expected already_reviewed, got %+v", a3)
	}

	// Working-tree assess (committedOnly=false) must detect untracked files
	_ = os.WriteFile(filepath.Join(repo, "math.js"), []byte("export const sum = (a, b) => a + b;\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "math.test.js"), []byte("test('sum', () => {});\n"), 0o644)
	a4, err := Assess(AssessOptions{Cwd: repo, CommittedOnly: false})
	if err != nil {
		t.Fatal(err)
	}
	if a4.Tier != "medium" || a4.AuthoredLines != 2 || len(a4.TouchedFiles) != 2 {
		t.Fatalf("expected untracked math.js+math.test.js to assess as medium with 2 lines, got %+v", a4)
	}
}

func TestRDDFallbackWhenGitDirReadOnly(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// Simulate sandbox blocking writes inside .git/gentle-odd/
	blockedDir := filepath.Join(repo, ".git", "gentle-odd")
	if err := os.MkdirAll(blockedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blockedDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(blockedDir, 0o700)
		_ = os.RemoveAll(fallbackRepoDir(repo))
	})

	rec, err := Freeze(repo, "", false, []string{"review-risk"}, "sandbox fallback test")
	if err != nil {
		t.Fatalf("expected Freeze to succeed via fallback dir, got %v", err)
	}
	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Checked app.go:1"]}]}}`)
	rec, err = RecordLens(repo, rec.LineageID, "review-risk", cleanJSON)
	if err != nil || rec.Status != "approved" {
		t.Fatalf("expected RecordLens via fallback to approve, got %+v err=%v", rec, err)
	}
	acked, err := Acknowledge(repo, rec.LineageID)
	if err != nil || acked.Status != "acknowledged" {
		t.Fatalf("expected Acknowledge via fallback to succeed, got %+v err=%v", acked, err)
	}
}

func TestRDDStatusCommand(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// Before any freeze, Status returns mode=on and empty receipts
	st0, err := Status(repo, "")
	if err != nil {
		t.Fatalf("Status before freeze failed: %v", err)
	}
	if st0.Mode.Mode != "on" || len(st0.Receipts) != 0 || st0.LatestReceipt != nil {
		t.Fatalf("unexpected initial status: %+v", st0)
	}

	// Freeze one lineage and query both all and specific lineage
	rec, err := Freeze(repo, "", false, []string{"review-risk"}, "check status")
	if err != nil {
		t.Fatal(err)
	}
	stAll, err := Status(repo, "")
	if err != nil {
		t.Fatalf("Status all failed: %v", err)
	}
	if len(stAll.Receipts) != 1 || stAll.LatestReceipt == nil || stAll.LatestReceipt.LineageID != rec.LineageID {
		t.Fatalf("expected 1 receipt matching %s, got %+v", rec.LineageID, stAll)
	}

	stOne, err := Status(repo, rec.LineageID)
	if err != nil {
		t.Fatalf("Status by lineage failed: %v", err)
	}
	if len(stOne.Receipts) != 1 || stOne.LatestReceipt == nil || stOne.LatestReceipt.Status != "frozen" {
		t.Fatalf("expected frozen receipt %s, got %+v", rec.LineageID, stOne)
	}

	// CLI subcommand `rdd status` must succeed
	if err := RunCLI([]string{"status", "--cwd", repo, "--lineage", rec.LineageID, "--json"}); err != nil {
		t.Fatalf("RunCLI status failed: %v", err)
	}
	if err := RunCLI([]string{"--help"}); err != nil {
		t.Fatalf("RunCLI --help failed: %v", err)
	}
}

func TestRDDS3ForecastStopAndPendingSlotsSurfaced(t *testing.T) {
	type forecastStep struct {
		Step        int    `json:"step"`
		Kind        string `json:"kind"`
		ReasonCode  string `json:"reason_code"`
		Description string `json:"description"`
	}
	cases := []struct {
		name         string
		statusJSON   string
		wantHorizon  string
		wantStepKind string
		wantReason   string
		wantStop     string
		wantCont     string
		wantSlots    int
		wantSlotRole string
		wantSlotOp   string
	}{
		{
			name:         "stop forecast with continuation",
			statusJSON:   `{"schema":"gentle-ai.review-integration.status/v9","action":"stop","forecast":{"horizon":"terminal","steps":[{"step":1,"kind":"stop","reason_code":"managed_assets_outdated","description":"managed assets outdated"}]},"next_transition":{"kind":"stop","reason_code":"managed_assets_outdated","continuation":{"operation":"sync","command":"gentle-ai sync --agent gentle-odd","agent":"gentle-odd","stale_assets":["rules/AGENTS.md"]}}}`,
			wantHorizon:  "terminal",
			wantStepKind: "stop",
			wantReason:   "managed_assets_outdated",
			wantStop:     "managed_assets_outdated",
			wantCont:     "gentle-ai sync --agent gentle-odd",
		},
		{
			name:         "collect with refuter and targeted-validator slots",
			statusJSON:   `{"schema":"gentle-ai.review-integration.status/v9","action":"collect","forecast":{"horizon":"partial","steps":[{"step":1,"kind":"collect","reason_code":"refuter_required","description":"refuter required"}]},"next_transition":{"kind":"collect","reason_code":"reviewer_results_required","collect":{"inputs":[{"name":"reviewer_result","schema":"https://gentle-ai.dev/schema/review/reviewer/v1","capture_operation":"review.capture-result","arguments":[{"name":"lineage","value":"review-1122334455667788"},{"name":"lens","value":"review-risk"}]},{"name":"provider_refuter","schema":"https://gentle-ai.dev/schema/review/refuter/v1","capture_operation":"review.capture-refuter","arguments":[{"name":"lineage","value":"review-1122334455667788"},{"name":"expected-revision","value":"rev-1"},{"name":"target","value":"target-1"},{"name":"repository-context","value":"rctx-1"},{"name":"materialize","value":"true"}],"submission":{"operation_token":"capture-refuter","argument_tokens":["--lineage=review-1122334455667788","--materialize=true"],"values":[]}},{"name":"provider_targeted_validator","schema":"https://gentle-ai.dev/schema/review/validator/v1","capture_operation":"review.capture-validation","arguments":[{"name":"lineage","value":"review-1122334455667788"},{"name":"request-hash","value":"sha256:"},{"name":"materialize","value":"true"}],"submission":{"operation_token":"capture-validation","argument_tokens":["--lineage=review-1122334455667788"],"values":[]}}]}}}`,
			wantHorizon:  "partial",
			wantStepKind: "collect",
			wantReason:   "refuter_required",
			wantSlots:    2,
			wantSlotRole: "refuter",
			wantSlotOp:   "review.capture-refuter",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			gitExec(t, repo, "init", "-b", "main")
			_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
			gitExec(t, repo, "add", ".")
			gitExec(t, repo, "commit", "-m", "chore: init")
			binDir := t.TempDir()
			mockBin := filepath.Join(binDir, "gentle-ai")
			script := "#!/bin/sh\nset -eu\n" +
				"case \"${2:-}\" in\n" +
				"  mode) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\n" +
				"  status) printf '%s\\n' '" + strings.ReplaceAll(tc.statusJSON, "'", "'\\''") + "' ;;\n" +
				"  *) exit 1 ;;\nesac\n"
			if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			rep := mysteriousStatusViaMock(t, mockBin, repo)
			if rep.Forecast == nil || rep.Forecast.Horizon != tc.wantHorizon {
				t.Fatalf("forecast horizon mismatch: %+v", rep.Forecast)
			}
			if len(rep.Forecast.Steps) != 1 || rep.Forecast.Steps[0].Kind != tc.wantStepKind || rep.Forecast.Steps[0].ReasonCode != tc.wantReason {
				t.Fatalf("forecast step mismatch: %+v", rep.Forecast.Steps)
			}
			if tc.wantStop != "" && rep.StopReason != tc.wantStop {
				t.Fatalf("stop_reason = %q, want %q", rep.StopReason, tc.wantStop)
			}
			if tc.wantCont != "" && (rep.StopContinuation == nil || rep.StopContinuation.Command != tc.wantCont) {
				t.Fatalf("stop_continuation = %+v, want command %q", rep.StopContinuation, tc.wantCont)
			}
			if len(rep.PendingSlots) != tc.wantSlots {
				t.Fatalf("pending_slots = %+v, want %d slots", rep.PendingSlots, tc.wantSlots)
			}
			if tc.wantSlots > 0 {
				if rep.PendingSlots[0].Role != tc.wantSlotRole || rep.PendingSlots[0].Lens != tc.wantSlotRole {
					t.Fatalf("slot[0] role/lens = %+v, want %q", rep.PendingSlots[0], tc.wantSlotRole)
				}
				if rep.PendingSlots[0].CaptureOperation != tc.wantSlotOp {
					t.Fatalf("slot[0] capture_operation = %q, want %q", rep.PendingSlots[0].CaptureOperation, tc.wantSlotOp)
				}
				if rep.PendingSlots[0].Binding["lineage"] != "review-1122334455667788" {
					t.Fatalf("slot[0] binding = %+v", rep.PendingSlots[0].Binding)
				}
				if rep.PendingSlots[1].Role != "targeted-validator" && rep.PendingSlots[1].Role != "review-validator" {
					t.Fatalf("slot[1] role = %q, want targeted-validator", rep.PendingSlots[1].Role)
				}
			}
			// JSON must carry the additive fields (backward compat: omitempty only drops empties)
			raw, err := json.Marshal(rep)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{`"forecast"`} {
				if !strings.Contains(string(raw), key) {
					t.Fatalf("status JSON missing %s: %s", key, raw)
				}
			}
		})
	}
	// Legacy forecast shape (action/reason_code without steps) still parses.
	legacy := parseForecastForTest(t, `{"action":"stop","reason_code":"legacy_stop"}`)
	if legacy == nil || legacy.Action != "stop" || legacy.ReasonCode != "legacy_stop" {
		t.Fatalf("legacy forecast parse: %+v", legacy)
	}
	// Cost forecast passthrough on assess-like envelope.
	cf := parseCostForecastForTest(t, `{"transport":"pi_host_relay","model_runs":2,"lenses":["review-risk"],"roles":["refuter"]}`)
	if cf == nil || cf.Transport != "pi_host_relay" || cf.ModelRuns != 2 || len(cf.Lenses) != 1 || len(cf.Roles) != 1 {
		t.Fatalf("cost_forecast parse: %+v", cf)
	}
}

func mysteriousStatusViaMock(t *testing.T, mockBin, repo string) *StatusReport {
	t.Helper()
	rep, err := gentleAIStatus(mockBin, repo, "")
	if err != nil {
		t.Fatalf("gentleAIStatus failed: %v", err)
	}
	return rep
}

func parseForecastForTest(t *testing.T, raw string) *Forecast {
	t.Helper()
	var f Forecast
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatal(err)
	}
	// VisibleForecast normalizes legacy action/reason_code when present.
	return f.Visible()
}

func parseCostForecastForTest(t *testing.T, raw string) *CostForecast {
	t.Helper()
	var c CostForecast
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if c.IsEmpty() {
		return nil
	}
	return &c
}

func TestReceiptFallbackFreshness_JDA007(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// Freeze to primary (.git/gentle-odd/receipts)
	rec, err := Freeze(repo, "", false, []string{"review-risk"}, "primary then fallback")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(repo, ".git", "gentle-odd"), 0o700)
		_ = os.RemoveAll(fallbackRepoDir(repo))
	})

	// Simulate sandbox making .git/gentle-odd read-only before RecordLens
	blockedDir := filepath.Join(repo, ".git", "gentle-odd")
	if err := os.Chmod(blockedDir, 0o500); err != nil {
		t.Fatal(err)
	}

	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Checked app.go:1"]}]}}`)
	updated, err := RecordLens(repo, rec.LineageID, "review-risk", cleanJSON)
	if err != nil || updated.Status != "approved" {
		t.Fatalf("expected fallback RecordLens to approve, got %+v err=%v", updated, err)
	}

	// Status (both targeted and all) must read the fresher fallback copy, not stale frozen primary
	stOne, err := Status(repo, rec.LineageID)
	if err != nil {
		t.Fatal(err)
	}
	if stOne.LatestReceipt == nil || stOne.LatestReceipt.Status != "approved" {
		t.Fatalf("expected Status(lineage) to return approved fallback receipt, got %+v", stOne.LatestReceipt)
	}
	stAll, err := Status(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(stAll.Receipts) != 1 || stAll.Receipts[0].Status != "approved" {
		t.Fatalf("expected Status(all) to return approved fallback receipt, got %+v", stAll.Receipts)
	}

	// Acknowledge must also load the fresher fallback receipt and succeed
	acked, err := Acknowledge(repo, rec.LineageID)
	if err != nil || acked.Status != "acknowledged" {
		t.Fatalf("expected Acknowledge via fresher fallback to succeed, got %+v err=%v", acked, err)
	}
}

func TestLineageIDPathTraversalRejected_JDA008(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// Seed boundary.json so a traversal like ../boundary would touch it if unvalidated
	if err := SaveBoundary(repo, &BoundaryState{Branches: map[string]string{"main": "deadbeef"}}); err != nil {
		t.Fatal(err)
	}

	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["ok"]}]}}`)
	badIDs := []string{
		"",
		"../boundary",
		"../../outside",
		"lin-1234",
		"lin-0123456789ABCDEF",
		"lin-0123456789abcdef/../boundary",
		"lin-0123456789abcdef\n",
	}
	for _, id := range badIDs {
		if _, _, err := loadReceipt(repo, id); err == nil {
			t.Errorf("loadReceipt should reject invalid lineage ID %q", id)
		}
		if _, err := saveReceiptWithFallback(repo, id, &Receipt{LineageID: id}); err == nil {
			t.Errorf("saveReceiptWithFallback should reject invalid lineage ID %q", id)
		}
		if _, err := RecordLens(repo, id, "review-risk", cleanJSON); err == nil {
			t.Errorf("RecordLens should reject invalid lineage ID %q", id)
		}
		if _, err := Acknowledge(repo, id); err == nil {
			t.Errorf("Acknowledge should reject invalid lineage ID %q", id)
		}
	}
	if _, err := Status(repo, "../boundary"); err == nil {
		t.Error("Status should reject traversal lineage ID ../boundary")
	}
}

func TestRecordLensImmutableOnceRecordedOrDecided_JDA009(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// 1. Single-lens correction_required cannot be overwritten with clean JSON
	rec1, err := Freeze(repo, "", false, []string{"review-risk"}, "check immutability")
	if err != nil {
		t.Fatal(err)
	}
	critJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"app.go:1","severity":"CRITICAL","claim":"vuln","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["changed-hunk:app.go:1"]}],"evidence":["app.go:1"]}]}}`)
	rec1, err = RecordLens(repo, rec1.LineageID, "review-risk", critJSON)
	if err != nil || rec1.Status != "correction_required" {
		t.Fatalf("expected correction_required, got %+v err=%v", rec1, err)
	}
	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["clean"]}]}}`)
	if _, err := RecordLens(repo, rec1.LineageID, "review-risk", cleanJSON); err == nil {
		t.Error("expected overwriting correction_required receipt with clean JSON to fail")
	}

	// 2. Multi-lens frozen receipt cannot overwrite an already-recorded lens
	rec2, err := Freeze(repo, "", false, []string{"review-risk", "review-reliability"}, "multi-lens")
	if err != nil {
		t.Fatal(err)
	}
	rec2, err = RecordLens(repo, rec2.LineageID, "review-risk", critJSON)
	if err != nil || rec2.Status != "frozen" {
		t.Fatalf("expected partial multi-lens receipt to stay frozen, got %+v err=%v", rec2, err)
	}
	if _, err := RecordLens(repo, rec2.LineageID, "review-risk", cleanJSON); err == nil {
		t.Error("expected overwriting already-recorded lens on frozen receipt to fail")
	}
}

func TestAcknowledgeBoundaryCommittedOnlyAndErrors_JDA010(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	gitExec(t, repo, "checkout", "-b", "feat/boundary")
	_ = os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "src", "auth", "guard.go"), []byte("package auth\nfunc Check() bool { return true }\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "feat(auth): guard")

	// Working-tree change reviewed with committedOnly=false must NOT mark HEAD commit as reviewed
	_ = os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("wip\n"), 0o644)
	wtRec, err := Freeze(repo, "", false, []string{"review-risk"}, "working tree only")
	if err != nil {
		t.Fatal(err)
	}
	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["ok"]}]}}`)
	if _, err := RecordLens(repo, wtRec.LineageID, "review-risk", cleanJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := Acknowledge(repo, wtRec.LineageID); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(repo, "notes.txt"))

	assessAfterWT, err := Assess(AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if !assessAfterWT.ReviewDue {
		t.Fatalf("expected committed-only assess to still require review after working-tree-only ack, got %+v", assessAfterWT)
	}

	// CommittedOnly=true review advances boundary
	cRec, err := Freeze(repo, assessAfterWT.BaseRef, true, []string{"review-risk"}, "committed review")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordLens(repo, cRec.LineageID, "review-risk", cleanJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := Acknowledge(repo, cRec.LineageID); err != nil {
		t.Fatal(err)
	}
	assessAfterCommit, err := Assess(AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if assessAfterCommit.ReviewDue || assessAfterCommit.ReviewDueReason != "already_reviewed" {
		t.Fatalf("expected already_reviewed after committed-only ack, got %+v", assessAfterCommit)
	}

	// Corrupt boundary.json must surface error from Acknowledge instead of silently discarding
	_ = os.WriteFile(filepath.Join(repo, "src", "auth", "guard2.go"), []byte("package auth\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "feat(auth): guard2")
	cRec2, err := Freeze(repo, "", true, []string{"review-risk"}, "committed review 2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordLens(repo, cRec2.LineageID, "review-risk", cleanJSON); err != nil {
		t.Fatal(err)
	}
	bPath, _ := boundaryPath(repo)
	if err := os.WriteFile(bPath, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Acknowledge(repo, cRec2.LineageID); err == nil {
		t.Error("expected Acknowledge to return error when boundary.json cannot be loaded")
	}
}

func runCLIJSON[T any](t *testing.T, args ...string) T {
	t.Helper()
	out, err := captureStdout(t, func() error {
		return RunCLI(args)
	})
	if err != nil {
		t.Fatalf("RunCLI %v failed: %v\nstdout: %s", args, err, out)
	}
	var res T
	if uErr := json.Unmarshal([]byte(out), &res); uErr != nil {
		t.Fatalf("unmarshal RunCLI %v output: %v\nraw:\n%s", args, uErr, out)
	}
	return res
}

func writeStatefulMockGentleAI(t *testing.T, dir string) string {
	t.Helper()
	modeFile := filepath.Join(dir, "mock-mode")
	ackFile := filepath.Join(dir, "mock-acked")
	_ = os.WriteFile(modeFile, []byte("on:default"), 0o600)

	p := filepath.Join(dir, "gentle-ai")
	script := `#!/bin/sh
set -eu
MODE_FILE=` + shellSingleQuote(modeFile) + `
ACK_FILE=` + shellSingleQuote(ackFile) + `

sub="${1:-}"
shift || true
if [ "$sub" != "review" ]; then
  exit 1
fi
action="${1:-}"
shift || true

case "$action" in
  capabilities)
    printf '%s\n' '{"package":{"name":"gentle-ai","version":"5.2.0"},"operations":["review.assess","review.start","review.ack"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}'
    ;;
  mode)
    op="${1:-status}"
    shift || true
    case "$op" in
      status)
        if [ "${MOCK_EPERM:-}" = "1" ]; then
          echo "open /Users/test/.gentle-ai/state.json: operation not permitted" >&2
          exit 1
        fi
        cur=$(cat "$MODE_FILE")
        eff="${cur%%:*}"
        src="${cur#*:}"
        printf '{"status":{"effective":"%s","source":"%s"}}\n' "$eff" "$src"
        ;;
      enable|disable)
        scope="clone"
        while [ $# -gt 0 ]; do
          if [ "$1" = "--scope" ]; then
            scope="$2"
            shift 2
          else
            shift
          fi
        done
        eff="on"
        if [ "$op" = "disable" ]; then eff="off"; fi
        printf '%s:%s' "$eff" "$scope" > "$MODE_FILE"
        printf '{"status":{"effective":"%s","source":"%s"}}\n' "$eff" "$scope"
        ;;
    esac
    ;;
  assess)
    if [ -f "$ACK_FILE" ]; then
      printf '%s\n' '{"schema":"gentle-ai.review-assessment/v1","risk":"high","review_due":false,"review_due_reason":"already_reviewed","changed_paths":["auth.go"],"changed_lines":2,"reasons":[],"candidate":{"kind":"committed","base_ref":"HEAD~1","consumed":true,"target_identity":"target-auth-001"}}'
    else
      printf '%s\n' '{"schema":"gentle-ai.review-assessment/v1","risk":"high","review_due":true,"review_due_reason":"high_risk","changed_paths":["auth.go"],"changed_lines":2,"reasons":[{"code":"security_path","path":"auth.go","detail":"security sensitive file auth.go"}],"candidate":{"kind":"committed","base_ref":"HEAD~1","consumed":false,"target_identity":"target-auth-001"}}'
    fi
    ;;
  status)
    printf '%s\n' '{"action":"proceed","next_transition":{"action":"review.start","reason_code":"ready","execute":{"arguments":{"target":"target-auth-001","target-evidence":"ev-001","projection":"committed_range","base-ref":"HEAD~1","lineage":"review-1122334455667788"}}}}'
    ;;
  start)
    printf '%s\n' '{"schema":"gentle-ai.review-start/v4","lineage_id":"review-1122334455667788","selected_lenses":["risk","reliability"],"artifact_subjects":[{"lens":"risk","selected_order":1,"subject_hash":"sub-risk-1"},{"lens":"reliability","selected_order":2,"subject_hash":"sub-rel-2"}],"changed_path_manifest":["auth.go"],"repository_context":{"handle":"rctx2:repo","revision":"rev-init-001","target_identity":"target-auth-001"}}'
    ;;
  capture-result)
    cat >/dev/null
    lens=""
    while [ $# -gt 0 ]; do
      case "$1" in
        --lens) lens="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    if [ "$lens" = "risk" ]; then
      printf '%s\n' '{"schema":"gentle-ai.review-result-artifact/v2","lens":"risk","recorded":true}'
    else
      printf '%s\n' '{"schema":"gentle-ai.review-last-event-closure/v1","state":"approved","acknowledgement":{"arguments":{"target":"target-auth-001","expected-revision":"rev-final-001","token":"tok-ack-999"}}}'
    fi
    ;;
  acknowledge-approved)
    printf 'acked\n' > "$ACK_FILE"
    printf '%s\n' '{"action":"acknowledged","authority":"burned"}'
    ;;
  *)
    exit 1
    ;;
esac
`
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func runCLIGentleAILifecycleAssertions(t *testing.T, repo string) {
	t.Helper()

	be := runCLIJSON[RDDBackendState](t, "backend", "status", "--cwd", repo, "--json")
	if be.Effective != BackendGentleAI || !be.Available {
		t.Fatalf("expected effective gentle-ai backend, got %+v", be)
	}

	mode := runCLIJSON[RDDModeState](t, "mode", "status", "--cwd", repo, "--json")
	if mode.Mode != "on" {
		t.Fatalf("expected mode on, got %+v", mode)
	}

	a1 := runCLIJSON[Assessment](t, "assess", "--cwd", repo, "--committed-only", "--json")
	if a1.Backend != BackendGentleAI || !a1.ReviewDue || a1.Tier != "high_risk" {
		t.Fatalf("expected high_risk gentle-ai assessment, got %+v", a1)
	}

	freezeArgs := []string{
		"freeze", "--cwd", repo, "--committed-only",
		"--lenses", "review-risk,review-reliability",
		"--lenses-reason", "auth CLI E2E",
		"--escalate-item", "2",
		"--escalate-reason", "auth guard touched",
		"--json",
	}
	if a1.BaseRef != "" {
		freezeArgs = append(freezeArgs, "--base-ref", a1.BaseRef)
	}
	rec := runCLIJSON[Receipt](t, freezeArgs...)
	if rec.Backend != BackendGentleAI || rec.Status != "frozen" || !strings.HasPrefix(rec.LineageID, "review-") {
		t.Fatalf("expected frozen gentle-ai receipt, got %+v", rec)
	}

	tmpDir := t.TempDir()
	riskPath := filepath.Join(tmpDir, "risk.json")
	relPath := filepath.Join(tmpDir, "rel.json")
	_ = os.WriteFile(riskPath, []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected auth.go:1-5; token validation checks non-empty token."]}]}}`), 0o600)
	_ = os.WriteFile(relPath, []byte(`{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected auth_test.go:1-9; unit test covers positive case."]}]}}`), 0o600)

	rec1 := runCLIJSON[Receipt](t, "record-lens", "--cwd", repo, "--lineage", rec.LineageID, "--lens", "review-risk", "--input", riskPath, "--json")
	if rec1.Status != "frozen" {
		t.Fatalf("expected frozen after first lens, got %+v", rec1)
	}
	rec2 := runCLIJSON[Receipt](t, "record-lens", "--cwd", repo, "--lineage", rec.LineageID, "--lens", "review-reliability", "--input", relPath, "--json")
	if rec2.Status != "approved" {
		t.Fatalf("expected approved after final lens, got %+v", rec2)
	}

	st := runCLIJSON[StatusReport](t, "status", "--cwd", repo, "--lineage", rec.LineageID, "--json")
	if st.Backend != BackendGentleAI || st.BackendState == nil || st.LatestReceipt == nil || st.LatestReceipt.Status != "approved" {
		t.Fatalf("unexpected gentle-ai status report: %+v", st)
	}

	acked := runCLIJSON[Receipt](t, "ack", "--cwd", repo, "--lineage", rec.LineageID, "--json")
	if acked.Status != "acknowledged" || acked.Backend != BackendGentleAI {
		t.Fatalf("expected acknowledged gentle-ai receipt, got %+v", acked)
	}

	aAfter := runCLIJSON[Assessment](t, "assess", "--cwd", repo, "--committed-only", "--json")
	if aAfter.Backend != BackendGentleAI || aAfter.ReviewDue || aAfter.ReviewDueReason != "already_reviewed" {
		t.Fatalf("expected already_reviewed after ack, got %+v", aAfter)
	}

	if _, err := os.Stat(filepath.Join(repo, ".git", "gentle-odd", "receipts")); !os.IsNotExist(err) {
		t.Fatalf("gentle-ai backend must not create native receipts dir, got err=%v", err)
	}
}

func TestRunCLIWithGentleAIBackendEndToEnd(t *testing.T) {
	t.Run("mock", func(t *testing.T) {
		clearProbeCacheForTest()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		mockBin := writeStatefulMockGentleAI(t, t.TempDir())
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)

		repo := t.TempDir()
		gitExec(t, repo, "init", "-b", "main")
		_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o644)
		gitExec(t, repo, "add", ".")
		gitExec(t, repo, "commit", "-m", "chore: init")
		gitExec(t, repo, "checkout", "-b", "feat/cli-mock")
		_ = os.WriteFile(filepath.Join(repo, "auth.go"), []byte("package main\nfunc VerifyToken(tok string) bool { return tok != \"\" }\n"), 0o644)
		_ = os.WriteFile(filepath.Join(repo, "auth_test.go"), []byte("package main\nimport \"testing\"\nfunc TestVerifyToken(t *testing.T) { if !VerifyToken(\"x\") { t.Fatal(\"fail\") } }\n"), 0o644)
		gitExec(t, repo, "add", ".")
		gitExec(t, repo, "commit", "-m", "feat(auth): token check")

		runCLIGentleAILifecycleAssertions(t, repo)

		// Mode disable/enable through CLI delegates to gentle-ai
		mOff := runCLIJSON[RDDModeState](t, "mode", "disable", "--scope", "repo", "--cwd", repo, "--json")
		if mOff.Mode != "off" || mOff.Source != "repo" {
			t.Fatalf("expected repo off via CLI, got %+v", mOff)
		}
		mOn := runCLIJSON[RDDModeState](t, "mode", "enable", "--scope", "repo", "--cwd", repo, "--json")
		if mOn.Mode != "on" {
			t.Fatalf("expected repo on via CLI, got %+v", mOn)
		}

		// Sandbox EPERM on mode status fails closed via RunCLI
		t.Setenv("MOCK_EPERM", "1")
		_, err := captureStdout(t, func() error {
			return RunCLI([]string{"mode", "status", "--cwd", repo, "--json"})
		})
		if !errors.Is(err, ErrGentleAISandboxBlocked) {
			t.Fatalf("expected ErrGentleAISandboxBlocked from RunCLI mode status, got %v", err)
		}
	})

	t.Run("real_gentle_ai", func(t *testing.T) {
		bin := findRealGentleAIBinary(t)
		clearProbeCacheForTest()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", bin)

		repo := t.TempDir()
		gitExec(t, repo, "init", "-b", "main")
		_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o644)
		gitExec(t, repo, "add", ".")
		gitExec(t, repo, "commit", "-m", "chore: init")
		gitExec(t, repo, "checkout", "-b", "feat/cli-real")
		_ = os.WriteFile(filepath.Join(repo, "auth.go"), []byte("package main\n\nfunc VerifyToken(tok string) bool {\n\treturn tok != \"\"\n}\n"), 0o644)
		_ = os.WriteFile(filepath.Join(repo, "auth_test.go"), []byte("package main\n\nimport \"testing\"\n\nfunc TestVerifyToken(t *testing.T) {\n\tif !VerifyToken(\"x\") {\n\t\tt.Fatal(\"fail\")\n\t}\n}\n"), 0o644)
		gitExec(t, repo, "add", ".")
		gitExec(t, repo, "commit", "-m", "feat(auth): token check")

		runCLIGentleAILifecycleAssertions(t, repo)
	})
}

func TestNativeOverrideBeatsInstalledGentleAI(t *testing.T) {
	clearProbeCacheForTest()
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())

	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "invocations.log")
	mockBin := writeFullMockGentleAI(t, binDir, logFile)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	gitExec(t, repo, "checkout", "-b", "feat/native-override")
	_ = os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "src", "auth", "guard.go"), []byte("package auth\nfunc Check() bool { return true }\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "feat(auth): guard")

	be, err := SetBackend(repo, "repo", BackendNative)
	if err != nil {
		t.Fatal(err)
	}
	if be.Effective != BackendNative {
		t.Fatalf("expected native effective backend, got %+v", be)
	}

	a, err := Assess(AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if a.Backend != BackendNative || !a.ReviewDue {
		t.Fatalf("expected native high_risk assessment, got %+v", a)
	}

	rec, err := Freeze(repo, a.BaseRef, true, []string{"review-risk"}, "native override")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Backend != BackendNative || !strings.HasPrefix(rec.LineageID, "lin-") {
		t.Fatalf("expected native lin- receipt, got %+v", rec)
	}

	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Reviewed src/auth/guard.go:1-2"]}]}}`)
	rec, err = RecordLens(repo, rec.LineageID, "review-risk", cleanJSON)
	if err != nil || rec.Status != "approved" {
		t.Fatalf("expected native approved receipt, got %+v err=%v", rec, err)
	}
	acked, err := Acknowledge(repo, rec.LineageID)
	if err != nil || acked.Status != "acknowledged" {
		t.Fatalf("expected native acknowledged receipt, got %+v err=%v", acked, err)
	}
	st, err := Status(repo, rec.LineageID)
	if err != nil || st.Backend != BackendNative || st.LatestReceipt == nil || st.LatestReceipt.LineageID != rec.LineageID {
		t.Fatalf("expected native status report, got %+v err=%v", st, err)
	}

	// Verify gentle-ai was never invoked for mode/assess/status/start/capture-result/acknowledge-approved
	if logBytes, rErr := os.ReadFile(logFile); rErr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(logBytes)), "\n") {
			if line != "" && line != "review capabilities" {
				t.Fatalf("native override should not invoke gentle-ai %q", line)
			}
		}
	}
}

// S7 review-2 findings: record-lens --role/--lens mutual exclusion and
// lineage validation before any provider session/status lookup.
func TestRDDS7RecordLensRoleLensMutuallyExclusiveAndLineage(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "s7role.log")
	mockBin := filepath.Join(binDir, "gentle-ai")
	script := "#!/bin/sh\nset -eu\n" +
		"printf '%s\\n' \"$*\" >> " + shellSingleQuote(logFile) + "\n" +
		"verb=\"${2:-}\"\n" +
		"case \"$verb\" in\n" +
		"  capabilities) printf '%s\\n' '{\"package\":{\"name\":\"gentle-ai\",\"version\":\"5.2.0\"},\"operations\":[\"review.start\"],\"features\":{\"mandatory\":[{\"name\":\"compact_v2_authority\",\"supported\":true}]}}' ;;\n" +
		"  mode) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\n" +
		"  status) printf '%s\\n' '{\"schema\":\"gentle-ai.review-integration.status/v9\",\"action\":\"collect\"}' ;;\n" +
		"  capture-refuter) cat >/dev/null; printf '%s\\n' '{\"schema\":\"gentle-ai.review-provider-role-capture/v1\",\"captured\":true}' ;;\n" +
		"  *) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\n" +
		"esac\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)
	clearProbeCacheForTest()
	if pr := ProbeGentleAI(); !pr.Available {
		t.Fatalf("mock gentle-ai not probed available: %+v", pr)
	}
	refuterPath := filepath.Join(t.TempDir(), "refuter.json")
	_ = os.WriteFile(refuterPath, []byte(`{"refuter_request_hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000","results":[]}`), 0o600)

	// R1-RECORD-LENS-MUTUALLY-EXCLUSIVE-ROLE: --role and --lens together fail closed.
	if err := RunCLI([]string{"record-lens", "--cwd", repo, "--lineage", "review-1122334455667788", "--role", "refuter", "--lens", "review-risk", "--input", refuterPath}); err == nil {
		t.Fatal("expected record-lens with both --role and --lens to fail closed")
	}
	if err := RunCLI([]string{"record-lens", "--cwd", repo, "--lineage", "review-1122334455667788", "--role", "refuter", "--lens", "review-refuter", "--input", refuterPath}); err == nil {
		t.Fatal("expected record-lens with --role and role --lens to fail closed")
	}

	// R1-RECORD-ROLE-UNVALIDATED-LINEAGE: invalid lineages fail closed before
	// any session/status/provider lookup.
	payload := []byte(`{"refuter_request_hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000","results":[]}`)
	for _, bad := range []string{"-evil", "foo/bar", "review-XYZ", "review-1122334455667788\nlineage=inject"} {
		if _, err := RecordRole(repo, bad, "refuter", payload); err == nil {
			t.Fatalf("expected RecordRole lineage %q to fail closed", bad)
		}
		if err := RunCLI([]string{"record-lens", "--cwd", repo, "--lineage", bad, "--role", "refuter", "--input", refuterPath}); err == nil {
			t.Fatalf("expected RunCLI record-lens lineage %q to fail closed", bad)
		}
		if _, err := gentleAIRecordRole(mockBin, repo, bad, "refuter", "target-1", "rev-1", "rctx-1", "", payload); err == nil {
			t.Fatalf("expected gentleAIRecordRole lineage %q to fail closed", bad)
		}
	}
	if logRaw, _ := os.ReadFile(logFile); strings.Contains(string(logRaw), "capture-refuter") || strings.Contains(string(logRaw), "--lineage -evil") || strings.Contains(string(logRaw), "foo/bar") {
		t.Fatalf("gentle-ai must not be invoked for rejected record-role inputs:\n%s", logRaw)
	}
}

func TestExplicitGentleAIFailsClosedWhenMissing(t *testing.T) {
	clearProbeCacheForTest()
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	if _, err := SetBackend(repo, "repo", BackendGentleAI); err != nil {
		t.Fatal(err)
	}

	if _, err := Assess(AssessOptions{Cwd: repo}); err == nil {
		t.Error("Assess should fail closed when explicit gentle-ai is missing")
	}
	if _, err := Freeze(repo, "", false, []string{"review-risk"}, "missing"); err == nil {
		t.Error("Freeze should fail closed when explicit gentle-ai is missing")
	}
	if _, err := FreezeWithEscalation(repo, "", false, []string{"review-risk"}, "missing", 2, "sec"); err == nil {
		t.Error("FreezeWithEscalation should fail closed when explicit gentle-ai is missing")
	}
	if _, err := RecordLens(repo, "review-0123456789abcdef", "review-risk", []byte(`{}`)); err == nil {
		t.Error("RecordLens should fail closed when explicit gentle-ai is missing")
	}
	if _, err := Acknowledge(repo, "review-0123456789abcdef"); err == nil {
		t.Error("Acknowledge should fail closed when explicit gentle-ai is missing")
	}
	if _, err := SetMode(repo, "repo", "off"); err == nil {
		t.Error("SetMode should fail closed when explicit gentle-ai is missing")
	}
	if _, err := Status(repo, ""); err == nil {
		t.Error("Status should fail closed when explicit gentle-ai is missing")
	}
	if _, err := ResolveModeChecked(repo); err == nil {
		t.Error("ResolveModeChecked should fail closed when explicit gentle-ai is missing")
	}

	// Non-fatal ResolveMode for SessionStart must not crash
	if m := ResolveMode(repo); m.Mode != "on" || m.Source != "gentle-ai-unavailable" {
		t.Fatalf("expected non-fatal gentle-ai-unavailable mode, got %+v", m)
	}

	// Must not create native receipts or boundary
	if _, err := os.Stat(filepath.Join(repo, ".git", "gentle-odd", "receipts")); !os.IsNotExist(err) {
		t.Fatalf("fail-closed gentle-ai must not create native receipts dir, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "gentle-odd", "boundary.json")); !os.IsNotExist(err) {
		t.Fatalf("fail-closed gentle-ai must not create native boundary.json, got err=%v", err)
	}

	// Also verify runtime ErrGentleAISandboxBlocked never falls back to native
	epermDir := t.TempDir()
	epermBin := filepath.Join(epermDir, "gentle-ai-eperm")
	epermScript := `#!/bin/sh
if [ "${1:-}" = "review" ] && [ "${2:-}" = "capabilities" ]; then
  printf '%s\n' '{"package":{"name":"gentle-ai","version":"5.2.0"},"operations":["review.assess","review.start","review.ack"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}'
  exit 0
fi
echo "open /Users/test/.gentle-ai/state.json: operation not permitted" >&2
exit 1
`
	if err := os.WriteFile(epermBin, []byte(epermScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", epermBin)

	if _, err := Assess(AssessOptions{Cwd: repo}); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Errorf("Assess should return ErrGentleAISandboxBlocked, got %v", err)
	}
	if _, err := Freeze(repo, "", false, []string{"review-risk"}, "eperm"); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Errorf("Freeze should return ErrGentleAISandboxBlocked, got %v", err)
	}
	if _, err := SetMode(repo, "repo", "off"); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Errorf("SetMode should return ErrGentleAISandboxBlocked, got %v", err)
	}
	if _, err := Status(repo, ""); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Errorf("Status should return ErrGentleAISandboxBlocked, got %v", err)
	}
	if _, err := ResolveModeChecked(repo); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Errorf("ResolveModeChecked should return ErrGentleAISandboxBlocked, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "gentle-odd", "receipts")); !os.IsNotExist(err) {
		t.Fatalf("sandbox-blocked gentle-ai must not fall back to native receipts dir, got err=%v", err)
	}
}

// Verify Blocker #1/#2 (S7): CR/LF/NUL at the edges of abandon
// --captured-lens-results items and recover's expected predecessor revision
// must fail closed BEFORE TrimSpace can silently strip them, and gentle-ai
// must never be invoked for rejected input.
func TestRDDS7CLIMaintenanceRejectsLeadingTrailingCRLF(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "s7crlf.log")
	mockBin := filepath.Join(binDir, "gentle-ai")
	script := "#!/bin/sh\nset -eu\n" +
		"printf '%s\\n' \"$*\" >> " + shellSingleQuote(logFile) + "\n" +
		"verb=\"${2:-}\"\n" +
		"case \"$verb\" in\n" +
		"  capabilities) printf '%s\\n' '{\"package\":{\"name\":\"gentle-ai\",\"version\":\"5.2.0\"},\"operations\":[\"review.start\"],\"features\":{\"mandatory\":[{\"name\":\"compact_v2_authority\",\"supported\":true}]}}' ;;\n" +
		"  abandon) printf '%s\\n' '{\"schema\":\"abandoned\"}' ;;\n" +
		"  recover) printf '%s\\n' '{\"schema\":\"recovered\"}' ;;\n" +
		"  status) printf '%s\\n' '{\"schema\":\"gentle-ai.review-integration.status/v9\",\"action\":\"recover\",\"action_disposition\":\"scope_changed\",\"target_identity\":\"sha256:3d78d68db05c6c03e22358db64d44ff4a00471cc12b782d31e90812dea40c300\"}' ;;\n" +
		"  *) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\nesac\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)
	clearProbeCacheForTest()
	if pr := ProbeGentleAI(); !pr.Available {
		t.Fatalf("mock gentle-ai not probed available: %+v", pr)
	}
	// Blocker #1: abandon --captured-lens-results raw items.
	for _, csv := range []string{"\nrisk", "risk\n", "risk\r", "risk,\nresilience", "\n"} {
		err := RunCLI([]string{"abandon", "--cwd", repo, "--lineage", "review-1122334455667788", "--actor", "op", "--reason", "operator_disposition", "--confirm", "--expected-revision", "rev-1", "--snapshot-identity", "snap-1", "--captured-lens-results", csv})
		if err == nil {
			t.Errorf("abandon --captured-lens-results %q: expected fail-closed, got nil error", csv)
		}
	}
	// Blocker #2: recover --expected-predecessor-revision raw value.
	for _, rev := range []string{"", "   ", "\nrev-1", "rev-1\n", "rev-1\r"} {
		err := RunCLI([]string{"recover", "--cwd", repo, "--lineage", "review-1122334455667788", "--actor", "op", "--reason", "r", "--confirm", "--successor-lineage", "review-aabbccddeeff0011", "--expected-predecessor-revision", rev})
		if err == nil {
			t.Errorf("recover --expected-predecessor-revision %q: expected fail-closed, got nil error", rev)
		}
	}
	// The probe/cache priming above logs a `capabilities` call; only the
	// maintenance mutations (abandon/recover/status) must be absent here.
	if logRaw, _ := os.ReadFile(logFile); strings.Contains(string(logRaw), "abandon") || strings.Contains(string(logRaw), "recover") || strings.Contains(string(logRaw), "status") {
		t.Fatalf("gentle-ai must not be invoked for rejected CRLF maintenance inputs:\n%s", logRaw)
	}
	// PRESERVE: internal whitespace/trimmed-space values still work, and the
	// trimmed values agree between CLI flags and the authorization envelope
	// (R3-ABANDON-FLAG-TRIM-CONSISTENCY).
	if err := RunCLI([]string{"abandon", "--cwd", repo, "--lineage", "review-1122334455667788", "--actor", " op ", "--reason", "operator_disposition", "--confirm", "--expected-revision", "rev-1", "--snapshot-identity", "snap-1", "--captured-lens-results", " risk "}); err != nil {
		t.Fatalf("clean abandon with padded spaces should succeed: %v", err)
	}
	if err := RunCLI([]string{"recover", "--cwd", repo, "--lineage", " review-1122334455667788 ", "--actor", " op ", "--reason", " r ", "--confirm", "--successor-lineage", "review-aabbccddeeff0011", "--expected-predecessor-revision", " rev-1 "}); err != nil {
		t.Fatalf("clean recover with padded spaces should succeed: %v", err)
	}
	logRaw, _ := os.ReadFile(logFile)
	logStr := string(logRaw)
	if !strings.Contains(logStr, "--actor op") || strings.Contains(logStr, "--actor  op") {
		t.Fatalf("recover/abandon --actor must be the trimmed value:\n%s", logStr)
	}
	if !strings.Contains(logStr, "actor=op") {
		t.Fatalf("authorization envelope must carry trimmed actor:\n%s", logStr)
	}
}

func TestValidateCompactV2ProofRefs(t *testing.T) {
	makePayload := func(proofRefs []string) []byte {
		env := CompactV2Envelope{}
		env.ReviewResult.LensResults = []LensResult{
			{
				Lens:     "review-risk",
				Evidence: []string{"Inspected src/auth.js:12 against auth invariants."},
				Findings: []LensFinding{
					{
						ID:                "R1-001",
						Lens:              "review-risk",
						Location:          "src/auth.js:12",
						Severity:          "WARNING",
						Claim:             "Token validation skips expiry check.",
						EvidenceClass:     "deterministic",
						CausalDisposition: "introduced",
						ProofRefs:         proofRefs,
					},
				},
			},
		}
		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	validCases := []struct {
		name string
		ref  string
	}{
		{"bare file line", "src/auth.js:12"},
		{"bare root file single line", "README.md:1"},
		{"bare range", "README.md:34-40"},
		{"bare same start and end", "auth_v2.go:2-2"},
		{"candidate-created-path bare", "candidate-created-path:src/new.go"},
		{"candidate-created-path with line", "candidate-created-path:src/new.go:10"},
		{"candidate-created-path with range", "candidate-created-path:src/new.go:10-25"},
		{"legacy changed-hunk with line", "changed-hunk:src/auth.js:12"},
		{"legacy changed-hunk bare path", "changed-hunk:src/auth.js"},
		{"legacy differential-test", "differential-test:tests/auth_test.go:5"},
		{"legacy before-after", "before-after:metrics.json"},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			lr, err := ValidateCompactV2("review-risk", makePayload([]string{tc.ref}))
			if err != nil {
				t.Fatalf("expected valid proof_ref %q to pass, got error: %v", tc.ref, err)
			}
			if len(lr.Findings) != 1 || len(lr.Findings[0].ProofRefs) != 1 || lr.Findings[0].ProofRefs[0] != tc.ref {
				t.Fatalf("unexpected validated finding: %+v", lr.Findings)
			}
		})
	}

	invalidCases := []struct {
		name string
		ref  string
	}{
		{"empty string", ""},
		{"whitespace only", "   "},
		{"leading space", " src/auth.js:12"},
		{"trailing space", "src/auth.js:12 "},
		{"prose with spaces", "src/auth.js line 12"},
		{"tab char", "src/auth.js\t:12"},
		{"newline control char", "src/auth.js:12\n"},
		{"carriage return control char", "changed-hunk:src/auth.js:12\r"},
		{"nul control char", "changed-hunk:src/auth.js:12\x00"},
		{"comma multi-range", "src/auth.js:12-15,20-25"},
		{"comma in legacy prefix", "changed-hunk:src/auth.js:12,15"},
		{"zero line number", "src/auth.js:0"},
		{"zero start in range", "src/auth.js:0-5"},
		{"leading zero line", "src/auth.js:01"},
		{"negative line number", "src/auth.js:-1"},
		{"plus sign line number", "src/auth.js:+1"},
		{"reversed range", "src/auth.js:20-10"},
		{"non-numeric line", "src/auth.js:abc"},
		{"missing line after colon", "src/auth.js:"},
		{"extra colon in path", "src:auth.js:12"},
		{"multi-dash range", "src/auth.js:1-2-3"},
		{"absolute path", "/etc/passwd:1"},
		{"parent traversal root", "../secret.js:1"},
		{"parent traversal nested", "src/../secret.js:1"},
		{"dot path", ".:1"},
		{"dot slash path", "./src/auth.js:1"},
		{"double slash path", "src//auth.js:1"},
		{"trailing slash path", "src/:1"},
		{"backslash path", `src\auth.js:1`},
		{"windows drive path", "C:auth.js:1"},
		{"windows drive slash path", "C:/auth.js:1"},
		{"bare path without line", "src/auth.js"},
		{"missing path before colon", ":12"},
		{"empty changed-hunk remainder", "changed-hunk:"},
		{"empty differential-test remainder", "differential-test:"},
		{"empty before-after remainder", "before-after:"},
		{"empty candidate-created-path remainder", "candidate-created-path:"},
		{"candidate-created-path absolute", "candidate-created-path:/etc/passwd:1"},
		{"candidate-created-path traversal", "candidate-created-path:../secret.js"},
		{"candidate-created-path dot", "candidate-created-path:."},
		{"candidate-created-path zero line", "candidate-created-path:src/new.go:0"},
		{"candidate-created-path reversed range", "candidate-created-path:src/new.go:20-10"},
		{"candidate-created-path backslash", `candidate-created-path:src\new.go:1`},
	}

	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, err := ValidateCompactV2("review-risk", makePayload([]string{tc.ref})); err == nil {
				t.Fatalf("expected invalid proof_ref %q to be rejected", tc.ref)
			}
		})
	}

	t.Run("invalid/location_candidate_created_path_traversal_and_abs", func(t *testing.T) {
		for _, badLoc := range []string{
			"candidate-created-path:../escape.go:1",
			"candidate-created-path:/abs/path.go:1",
			"candidate-created-path:src/new.go:0",
			"candidate-created-path:src/new.go:20-10",
		} {
			env := CompactV2Envelope{}
			env.ReviewResult.LensResults = []LensResult{{
				Lens:     "review-risk",
				Evidence: []string{"Inspected src/auth.js:12."},
				Findings: []LensFinding{{
					ID:                "R1-001",
					Lens:              "review-risk",
					Location:          badLoc,
					Severity:          "WARNING",
					Claim:             "Bad location prefix.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"src/auth.js:12"},
				}},
			}}
			raw, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ValidateCompactV2("review-risk", raw); err == nil {
				t.Errorf("expected ValidateCompactV2 to reject unsafe location %q", badLoc)
			}
		}
	})
}

func captureStdoutRDD(t *testing.T, fn func() error) (string, error) {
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

func TestRDDCLIOutputFormatting(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_OUTPUT", "")
	t.Setenv("GENTLE_ODD_COLOR", "")
	t.Setenv("NO_COLOR", "1")

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	gitExec(t, repo, "checkout", "-b", "feat/cli-pretty")
	_ = os.MkdirAll(filepath.Join(repo, "src", "auth"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "src", "auth", "guard.go"), []byte("package auth\nfunc Check() bool { return true }\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "feat(auth): add guard")

	// Default piped `rdd status` emits valid JSON.
	rawStatus, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"status", "--cwd", repo})
	})
	if err != nil {
		t.Fatalf("rdd status json failed: %v", err)
	}
	var stRep StatusReport
	if err := json.Unmarshal([]byte(rawStatus), &stRep); err != nil {
		t.Fatalf("expected valid JSON StatusReport, got %v\n%s", err, rawStatus)
	}

	// `rdd status --pretty` renders Design-B box.
	prettyStatus, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"status", "--cwd", repo, "--pretty"})
	})
	if err != nil {
		t.Fatalf("rdd status --pretty failed: %v", err)
	}
	for _, want := range []string{"╭─ Gentle ODD · RDD Status", "feat/cli-pretty", "native"} {
		if !strings.Contains(prettyStatus, want) {
			t.Fatalf("rdd status --pretty missing %q:\n%s", want, prettyStatus)
		}
	}

	// `rdd assess --committed-only --pretty` renders Design-B box.
	prettyAssess, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"assess", "--cwd", repo, "--committed-only", "--pretty"})
	})
	if err != nil {
		t.Fatalf("rdd assess --pretty failed: %v", err)
	}
	for _, want := range []string{"╭─ Gentle ODD · RDD Assess", "review_due", "high_risk", "review-risk"} {
		if !strings.Contains(prettyAssess, want) {
			t.Fatalf("rdd assess --pretty missing %q:\n%s", want, prettyAssess)
		}
	}

	// `rdd freeze --pretty`, `rdd record-lens --pretty`, `rdd ack --pretty`.
	prettyFreeze, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"freeze", "--cwd", repo, "--committed-only", "--lenses", "review-risk", "--lenses-reason", "auth guard", "--pretty"})
	})
	if err != nil || !strings.Contains(prettyFreeze, "╭─ Gentle ODD · RDD Freeze") || !strings.Contains(prettyFreeze, "frozen") {
		t.Fatalf("rdd freeze --pretty unexpected: err=%v\n%s", err, prettyFreeze)
	}

	stAfterFreeze, err := Status(repo, "")
	if err != nil || stAfterFreeze.LatestReceipt == nil {
		t.Fatalf("Status after freeze failed: err=%v rep=%+v", err, stAfterFreeze)
	}
	lid := stAfterFreeze.LatestReceipt.LineageID

	lensFile := filepath.Join(t.TempDir(), "risk.json")
	_ = os.WriteFile(lensFile, []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Checked src/auth/guard.go:1-2"]}]}}`), 0o600)

	prettyRecord, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"record-lens", "--cwd", repo, "--lineage", lid, "--lens", "review-risk", "--input", lensFile, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyRecord, "╭─ Gentle ODD · RDD Record Lens") || !strings.Contains(prettyRecord, "approved") {
		t.Fatalf("rdd record-lens --pretty unexpected: err=%v\n%s", err, prettyRecord)
	}

	prettyAck, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"ack", "--cwd", repo, "--lineage", lid, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyAck, "╭─ Gentle ODD · RDD Ack") || !strings.Contains(prettyAck, "acknowledged") {
		t.Fatalf("rdd ack --pretty unexpected: err=%v\n%s", err, prettyAck)
	}

	// `rdd mode status --pretty` and `rdd backend status --pretty`.
	prettyMode, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"mode", "status", "--cwd", repo, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyMode, "╭─ Gentle ODD · RDD Mode") {
		t.Fatalf("rdd mode status --pretty unexpected: err=%v\n%s", err, prettyMode)
	}
	prettyBackend, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"backend", "status", "--cwd", repo, "--pretty"})
	})
	if err != nil || !strings.Contains(prettyBackend, "╭─ Gentle ODD · RDD Backend") {
		t.Fatalf("rdd backend status --pretty unexpected: err=%v\n%s", err, prettyBackend)
	}

	// Conflict `--json --pretty` fails closed.
	if err := RunCLI([]string{"status", "--cwd", repo, "--json", "--pretty"}); err == nil || !strings.Contains(err.Error(), "cannot combine --json and --pretty") {
		t.Fatalf("expected conflict error on rdd status --json --pretty, got %v", err)
	}

	// Color mode emits ANSI sequences and strips identically to plain output.
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("GENTLE_ODD_COLOR", "always")
	coloredStatus, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"status", "--cwd", repo, "--pretty"})
	})
	if err != nil {
		t.Fatalf("colored rdd status --pretty failed: %v", err)
	}
	if !strings.Contains(coloredStatus, cliout.Pink) || !strings.Contains(coloredStatus, cliout.Cyan) {
		t.Fatalf("expected ANSI palette escapes in colored output: %q", coloredStatus)
	}
	plainStatusAfterAck, err := captureStdoutRDD(t, func() error {
		t.Setenv("NO_COLOR", "1")
		return RunCLI([]string{"status", "--cwd", repo, "--pretty"})
	})
	if err != nil {
		t.Fatalf("plain rdd status --pretty failed: %v", err)
	}
	if cliout.StripANSI(coloredStatus) != plainStatusAfterAck {
		t.Fatalf("StripANSI(coloredStatus) != plainStatusAfterAck\nCOLORED STRIPPED:\n%s\nPLAIN:\n%s", cliout.StripANSI(coloredStatus), plainStatusAfterAck)
	}
}

func TestRDDHelpExitsNil(t *testing.T) {
	for _, args := range [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"mode", "--help"},
		{"mode", "status", "--help"},
		{"mode", "enable", "--help"},
		{"backend", "--help"},
		{"backend", "status", "--help"},
		{"backend", "set", "--help"},
		{"status", "--help"},
		{"assess", "--help"},
		{"freeze", "--help"},
		{"record-lens", "--help"},
		{"ack", "--help"},
		{"recover", "--help"},
		{"reset", "--help"},
		{"abandon", "--help"},
	} {
		if err := RunCLI(args); err != nil {
			t.Errorf("rdd.RunCLI(%v) returned %v, want nil", args, err)
		}
	}
}

func TestValidateCompactV2ExtractionAndNormalizationS3(t *testing.T) {
	validFinding := `{"id":"R3-001","lens":"review-reliability","location":"internal/rdd/engine.go:250","severity":"WARNING","claim":"Missing edge case test for trailing prose","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["internal/rdd/engine.go:250"]}`
	validCompact := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected internal/rdd/engine.go:248-287"]}]}}`
	validCompactWithFinding := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[` + validFinding + `],"evidence":["Inspected internal/rdd/engine.go:248-287"]}]}}`

	t.Run("accepted shapes", func(t *testing.T) {
		cases := []struct {
			name         string
			raw          []byte
			wantFindings int
		}{
			{
				name: "valid compact-v2 with trailing prose",
				raw:  []byte(validCompact + "\n\nSummary: review complete, no blocking issues."),
			},
			{
				name: "valid compact-v2 preceded by non-lens status line and trailing prose",
				raw:  []byte("{\"event\":\"started\"}\n" + validCompact + "\nDone."),
			},
			{
				name: "valid compact-v2 in json markdown fence with UTF-8 BOM",
				raw:  append([]byte("\xef\xbb\xbf```json\n"), []byte(validCompactWithFinding+"\n```\n")...),
				wantFindings: 1,
			},
			{
				name: "valid compact-v2 in plain markdown fence with UTF-8 BOM",
				raw:  append([]byte("\xef\xbb\xbf```\n"), []byte(validCompact+"\n```")...),
			},
			{
				name: "unwrapped clean lens payload normalized",
				raw:  []byte(`{"lens":"review-reliability","findings":[],"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name:         "unwrapped lens payload with valid finding normalized",
				raw:          []byte(`{"lens":"review-reliability","findings":[` + validFinding + `],"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
				wantFindings: 1,
			},
			{
				name: "unwrapped clean payload omitting lens defaults to expectedLens",
				raw:  []byte(`{"findings":[],"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name: "2-line NDJSON with unwrapped draft and trailing canonical compact-v2 object (S2)",
				raw:  []byte(`{"lens":"review-reliability","findings":[],"evidence":["a"]}` + "\n" + validCompact),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lr, err := ValidateCompactV2("review-reliability", tc.raw)
				if err != nil {
					t.Fatalf("expected payload to pass, got error: %v", err)
				}
				if lr.Lens != "review-reliability" {
					t.Fatalf("expected lens review-reliability, got %q", lr.Lens)
				}
				if len(lr.Findings) != tc.wantFindings {
					t.Fatalf("expected %d findings, got %d", tc.wantFindings, len(lr.Findings))
				}
			})
		}
	})

	t.Run("rejected fail-closed shapes", func(t *testing.T) {
		cases := []struct {
			name    string
			raw     []byte
			wantErr string
		}{
			{
				name: "unwrapped mismatched lens",
				raw:  []byte(`{"lens":"review-risk","findings":[],"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name: "unwrapped short R3 lens rejected as mismatch",
				raw:  []byte(`{"lens":"R3","findings":[],"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name: "unwrapped clean without evidence",
				raw:  []byte(`{"lens":"review-reliability","findings":[]}`),
			},
			{
				name: "unwrapped findings not an array",
				raw:  []byte(`{"lens":"review-reliability","findings":{},"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name: "unwrapped findings null",
				raw:  []byte(`{"lens":"review-reliability","findings":null,"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name: "unwrapped missing findings key",
				raw:  []byte(`{"lens":"review-reliability","evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name:    "ambiguous 2-line NDJSON with empty severity on line 1 and valid line 2",
				raw:     []byte(`{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"","claim":"c","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"evidence":["a"]}]}}` + "\n" + validCompact),
				wantErr: "ambiguous multi-object lens payload",
			},
			{
				name: "compact-v2 finding with empty severity",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"","claim":"missing test","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"evidence":["Inspected engine.go:1"]}]}}`),
			},
			{
				name: "non-lens empty object",
				raw:  []byte(`{}`),
			},
			{
				name: "non-lens arbitrary object",
				raw:  []byte(`{"hello":"world"}`),
			},
			{
				name: "empty payload",
				raw:  []byte("   \n\t "),
			},
			{
				name: "prose without JSON",
				raw:  []byte("No findings to report."),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ValidateCompactV2("review-reliability", tc.raw); err == nil {
					t.Fatalf("expected payload %q to be rejected", string(tc.raw))
				} else if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
			})
		}
	})
}

func TestValidateCompactV2DuplicateIdenticalVsConflictingMultiObject(t *testing.T) {
	finding := `{"id":"R1-001","lens":"review-risk","location":"internal/runner/runner.go:1390","severity":"WARNING","claim":"Duplicate output needs normalization","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["internal/runner/runner.go:1390"]}`
	unwrappedClean := `{"lens":"review-risk","findings":[],"evidence":["Inspected internal/runner/runner.go:1385-1395"]}`
	wrappedClean := `{"review_result":{"lens_results":[` + unwrappedClean + `]}}`
	wrappedCleanPretty := "{\n  \"review_result\": {\n    \"lens_results\": [\n      {\n        \"evidence\": [\"Inspected internal/runner/runner.go:1385-1395\"],\n        \"findings\": [],\n        \"lens\": \"review-risk\"\n      }\n    ]\n  }\n}"
	unwrappedFinding := `{"lens":"review-risk","findings":[` + finding + `],"evidence":["Inspected internal/runner/runner.go:1385-1395"]}`
	wrappedFinding := `{"review_result":{"lens_results":[` + unwrappedFinding + `]}}`

	t.Run("accepts identical or equivalent duplicate emissions", func(t *testing.T) {
		cases := []struct {
			name         string
			raw          []byte
			wantFindings int
		}{
			{
				name: "duplicated identical review_result objects",
				raw:  []byte(wrappedClean + "\n" + wrappedClean),
			},
			{
				name:         "duplicated identical review_result objects with findings",
				raw:          []byte(wrappedFinding + "\n" + wrappedFinding),
				wantFindings: 1,
			},
			{
				name: "fenced pretty review_result + compact review_result",
				raw:  []byte("```json\n" + wrappedCleanPretty + "\n```\n" + wrappedClean),
			},
			{
				name: "fenced bare unwrapped + wrapped review_result (review-risk repro)",
				raw:  []byte("```json\n" + unwrappedClean + "\n```\n" + wrappedClean),
			},
			{
				name:         "fenced bare unwrapped with finding + wrapped review_result",
				raw:          []byte("```json\n" + unwrappedFinding + "\n```\n" + wrappedFinding),
				wantFindings: 1,
			},
			{
				name: "bare unwrapped omitting lens + matching wrapped review_result",
				raw:  []byte(`{"findings":[],"evidence":["Inspected internal/runner/runner.go:1385-1395"]}` + "\n" + wrappedClean),
			},
			{
				name: "duplicated identical unwrapped objects",
				raw:  []byte(unwrappedClean + "\n" + unwrappedClean),
			},
			{
				name: "fenced unwrapped draft + trailing canonical wrapped review_result with updated evidence (S2)",
				raw:  []byte("```json\n" + unwrappedClean + "\n```\n" + `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected other.go:1"]}]}}`),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lr, err := ValidateCompactV2("review-risk", tc.raw)
				if err != nil {
					t.Fatalf("expected duplicate identical payload to pass, got %v", err)
				}
				if lr.Lens != "review-risk" || len(lr.Findings) != tc.wantFindings {
					t.Fatalf("unexpected LensResult: %+v", lr)
				}
			})
		}
	})

	t.Run("rejects conflicting multi-object payloads fail-closed", func(t *testing.T) {
		otherWrappedEvidence := `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected other.go:1"]}]}}`
		otherWrappedLens := `{"review_result":{"lens_results":[{"lens":"review-readability","findings":[],"evidence":["Inspected internal/runner/runner.go:1385-1395"]}]}}`
		cases := []struct {
			name string
			raw  []byte
		}{
			{
				name: "conflicting review_result objects (clean vs finding)",
				raw:  []byte(wrappedFinding + "\n" + wrappedClean),
			},
			{
				name: "conflicting review_result objects (different evidence)",
				raw:  []byte(wrappedClean + "\n" + otherWrappedEvidence),
			},
			{
				name: "conflicting review_result objects (different lens)",
				raw:  []byte(wrappedClean + "\n" + otherWrappedLens),
			},
			{
				name: "fenced unwrapped with finding + wrapped clean review_result",
				raw:  []byte("```json\n" + unwrappedFinding + "\n```\n" + wrappedClean),
			},
			{
				name: "fenced unwrapped + wrapped with different lens",
				raw:  []byte("```json\n" + unwrappedClean + "\n```\n" + otherWrappedLens),
			},
			{
				name: "conflicting unwrapped objects",
				raw:  []byte(unwrappedFinding + "\n" + unwrappedClean),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ValidateCompactV2("review-risk", tc.raw)
				if err == nil || !strings.Contains(err.Error(), "ambiguous multi-object lens payload") {
					t.Fatalf("expected ambiguous multi-object lens payload error, got %v", err)
				}
			})
		}
	})
}

func TestExtractLensPayloadTrailingValidAfterDraftStub(t *testing.T) {
	validFinding := `{"id":"R3-001","lens":"review-reliability","location":"internal/rdd/engine.go:380","severity":"WARNING","claim":"Draft stub preceded final report","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["internal/rdd/engine.go:380"]}`
	validWrapped := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[` + validFinding + `],"evidence":["Inspected internal/rdd/engine.go:370-395"]}]}}`
	validWrappedClean := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected internal/rdd/engine.go:370-395"]}]}}`
	unlabelledBareStub := `{"findings":[]}`
	unlabelledWrappedStub := `{"review_result":{"lens_results":[{"lens":"","findings":[]}]}}`
	unlabelledWrappedEmptyAll := `{"review_result":{"lens_results":[{"lens":"","findings":[],"evidence":[]}]}}`

	t.Run("accepts trailing valid wrapped object after unlabelled empty draft stub", func(t *testing.T) {
		cases := []struct {
			name         string
			raw          []byte
			wantFindings int
		}{
			{
				name:         "bare empty findings stub before valid wrapped finding report",
				raw:          []byte(unlabelledBareStub + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name:         "wrapped empty lens and findings stub before valid wrapped finding report (L2223)",
				raw:          []byte(unlabelledWrappedStub + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name: "wrapped empty lens findings evidence stub before valid wrapped clean report",
				raw:  []byte(unlabelledWrappedEmptyAll + "\n" + validWrappedClean),
			},
			{
				name:         "multiple prefix unlabelled empty draft stubs before valid wrapped report",
				raw:          []byte(unlabelledBareStub + "\n" + unlabelledWrappedStub + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name:         "wrapped empty object stub in lens_results before valid wrapped report",
				raw:          []byte(`{"review_result":{"lens_results":[{}]}}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name:         "wrapped empty lens string stub in lens_results before valid wrapped report",
				raw:          []byte(`{"review_result":{"lens_results":[{"lens":""}]}}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name: "wrapped empty evidence slice stub in lens_results before valid wrapped clean report",
				raw:  []byte(`{"review_result":{"lens_results":[{"evidence":[]}]}}` + "\n" + validWrappedClean),
			},
			{
				name:         "wrapped multi-item empty lens_results draft before valid wrapped report",
				raw:          []byte(`{"review_result":{"lens_results":[{},{"lens":"","findings":[]}]}}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name: "wrapped empty lens_results slice before valid wrapped clean report",
				raw:  []byte(`{"review_result":{"lens_results":[]}}` + "\n" + validWrappedClean),
			},
			{
				name:         "bare null-field stub before valid wrapped report",
				raw:          []byte(`{"lens":null,"findings":[],"evidence":null}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name: "wrapped null-field stub before valid wrapped clean report",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":null,"findings":[],"evidence":null}]}}` + "\n" + validWrappedClean),
			},
			{
				name:         "bare null lens and findings stub before valid wrapped report",
				raw:          []byte(`{"lens":null,"findings":null}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name:         "bare null findings stub before valid wrapped report",
				raw:          []byte(`{"findings":null}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name:         "wrapped empty review_result object before valid wrapped report",
				raw:          []byte(`{"review_result":{}}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name: "wrapped null review_result before valid wrapped clean report",
				raw:  []byte(`{"review_result":null}` + "\n" + validWrappedClean),
			},
			{
				name:         "wrapped null lens_results before valid wrapped report",
				raw:          []byte(`{"review_result":{"lens_results":null}}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name: "wrapped lens null and empty findings before valid wrapped clean report",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":null,"findings":[]}]}}` + "\n" + validWrappedClean),
			},
			{
				name:         "stacked empty wrapped stubs before valid wrapped report",
				raw:          []byte(`{"review_result":{}}` + "\n" + `{"review_result":null}` + "\n" + `{"review_result":{"lens_results":null}}` + "\n" + `{"review_result":{"lens_results":[{"lens":null,"findings":[]}]}}` + "\n" + validWrapped),
				wantFindings: 1,
			},
			{
				name:         "bare non-empty evidence draft before valid canonical wrapped report (S2)",
				raw:          []byte(`{"findings":[],"evidence":["Inspected auth.go:10"]}` + "\n" + validWrapped),
				wantFindings: 1,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				extracted, err := extractLensPayloadObject(tc.raw)
				if err != nil {
					t.Fatalf("extractLensPayloadObject failed: %v", err)
				}
				if !strings.Contains(string(extracted), `"review-reliability"`) {
					t.Fatalf("expected trailing valid lens payload, got %s", string(extracted))
				}
				lr, err := ValidateCompactV2("review-reliability", tc.raw)
				if err != nil {
					t.Fatalf("ValidateCompactV2 failed: %v", err)
				}
				if lr.Lens != "review-reliability" || len(lr.Findings) != tc.wantFindings {
					t.Fatalf("unexpected LensResult: %+v", lr)
				}
			})
		}

		// Direct resolveTrailingValidLensCandidate parity with runner.isEmptyLensStubMap
		// for bare zero-information stubs that omit the findings key.
		directStubs := []struct {
			name string
			stub string
		}{
			{"empty object", `{}`},
			{"lens null", `{"lens":null}`},
			{"lens empty string", `{"lens":""}`},
			{"lens whitespace only", `{"lens":"   "}`},
			{"evidence empty slice", `{"evidence":[]}`},
			{"evidence null", `{"evidence":null}`},
			{"review_result empty object", `{"review_result":{}}`},
			{"review_result null", `{"review_result":null}`},
			{"review_result lens_results null", `{"review_result":{"lens_results":null}}`},
			{"review_result lens_results item lens null empty findings", `{"review_result":{"lens_results":[{"lens":null,"findings":[]}]}}`},
		}
		for _, tc := range directStubs {
			t.Run("direct/"+tc.name, func(t *testing.T) {
				got, ok := resolveTrailingValidLensCandidate([][]byte{[]byte(tc.stub), []byte(validWrapped)})
				if !ok || string(got) != validWrapped {
					t.Fatalf("resolveTrailingValidLensCandidate(%s) = (%q, %v), want (%q, true)", tc.stub, string(got), ok, validWrapped)
				}
			})
		}
	})

	t.Run("fails closed when stub trails valid object or conflict exists", func(t *testing.T) {
		otherWrapped := `{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected other.go:1"]}]}}`
		nonEmptyFindingsStub := `{"review_result":{"lens_results":[{"lens":"","findings":[` + validFinding + `]}]}}`
		nonEmptyEvidenceStub := `{"review_result":{"lens_results":[{"lens":"","findings":[],"evidence":["draft note"]}]}}`
		labelledEmptyStub := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":[]}]}}`

		cases := []struct {
			name string
			raw  []byte
		}{
			{
				name: "bare stub after valid wrapped object",
				raw:  []byte(validWrapped + "\n" + unlabelledBareStub),
			},
			{
				name: "wrapped empty stub after valid wrapped object",
				raw:  []byte(validWrapped + "\n" + unlabelledWrappedStub),
			},
			{
				name: "wrapped empty review_result object after valid wrapped object",
				raw:  []byte(validWrapped + "\n" + `{"review_result":{}}`),
			},
			{
				name: "wrapped null review_result after valid wrapped object",
				raw:  []byte(validWrapped + "\n" + `{"review_result":null}`),
			},
			{
				name: "wrapped null lens_results after valid wrapped object",
				raw:  []byte(validWrapped + "\n" + `{"review_result":{"lens_results":null}}`),
			},
			{
				name: "two distinct non-empty lens objects",
				raw:  []byte(otherWrapped + "\n" + validWrapped),
			},
			{
				name: "prefix unlabelled object with non-empty findings",
				raw:  []byte(nonEmptyFindingsStub + "\n" + validWrapped),
			},
			{
				name: "prefix unlabelled object with non-empty evidence",
				raw:  []byte(nonEmptyEvidenceStub + "\n" + validWrapped),
			},
			{
				name: "prefix labelled empty object before valid wrapped object",
				raw:  []byte(labelledEmptyStub + "\n" + validWrapped),
			},
			{
				name: "wrapped multi-item lens_results with non-empty lens before valid wrapped object",
				raw:  []byte(`{"review_result":{"lens_results":[{},{"lens":"review-risk"}]}}` + "\n" + validWrapped),
			},
			{
				name: "incomplete trailing object with empty evidence after empty lens_results",
				raw:  []byte(`{"review_result":{"lens_results":[]}}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":[]}]}}`),
			},
			{
				name: "incomplete trailing object with missing evidence after bare stub",
				raw:  []byte(`{"findings":[]}` + "\n" + `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[]}]}}`),
			},
			{
				name: "bare non-slice string evidence before valid wrapped report",
				raw:  []byte(`{"findings":[],"evidence":"Inspected auth.go:10"}` + "\n" + validWrapped),
			},
			{
				name: "bare non-slice string findings before valid wrapped report",
				raw:  []byte(`{"findings":"bad"}` + "\n" + validWrapped),
			},
			{
				name: "wrapped review_result string before valid wrapped report",
				raw:  []byte(`{"review_result":"bad"}` + "\n" + validWrapped),
			},
			{
				name: "wrapped review_result array before valid wrapped report",
				raw:  []byte(`{"review_result":[]}` + "\n" + validWrapped),
			},
			{
				name: "wrapped review_result null with extra key before valid wrapped report",
				raw:  []byte(`{"review_result":null,"extra":true}` + "\n" + validWrapped),
			},
			{
				name: "wrapped review_result with unknown null key before valid wrapped report",
				raw:  []byte(`{"review_result":{"extra":null}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results null with extra key before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":null,"extra":true}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results non-array string before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":"bad"}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results object before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":{}}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results containing null item before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[null]}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results with non-empty lens before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":"review-risk"}]}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results with null lens and non-empty findings before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":null,"findings":[{"id":"R1-001"}]}]}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results with null lens and non-empty evidence before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":null,"evidence":["a.go:1"]}]}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results with non-array findings before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":null,"findings":"bad"}]}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results with non-array evidence before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":null,"evidence":"bad"}]}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results with inspection key before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[{"inspection":{}}]}}` + "\n" + validWrapped),
			},
			{
				name: "wrapped lens_results with unknown key before valid wrapped report",
				raw:  []byte(`{"review_result":{"lens_results":[{"notes":"draft"}]}}` + "\n" + validWrapped),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := extractLensPayloadObject(tc.raw)
				if err == nil || !strings.Contains(err.Error(), "ambiguous multi-object lens payload") {
					t.Fatalf("expected ambiguous multi-object lens payload error, got %v", err)
				}
				_, vErr := ValidateCompactV2("review-reliability", tc.raw)
				if vErr == nil || !strings.Contains(vErr.Error(), "ambiguous multi-object lens payload") {
					t.Fatalf("expected ValidateCompactV2 ambiguous multi-object lens payload error, got %v", vErr)
				}
			})
		}

		// Direct resolveTrailingValidLensCandidate negative parity checks for bare substantive/malformed stubs.
		directRejected := []struct {
			name string
			stub string
		}{
			{"non-empty lens", `{"lens":"review-risk"}`},
			{"non-string lens", `{"lens":123}`},
			{"non-empty evidence", `{"evidence":["a.go:1"]}`},
			{"non-array evidence", `{"evidence":"bad"}`},
			{"inspection key", `{"inspection":{}}`},
			{"unknown key", `{"notes":"draft"}`},
			{"review_result string", `{"review_result":"bad"}`},
			{"review_result null with extra key", `{"review_result":null,"extra":true}`},
			{"review_result lens_results null with extra key", `{"review_result":{"lens_results":null,"extra":true}}`},
			{"review_result lens_results null item", `{"review_result":{"lens_results":[null]}}`},
		}
		for _, tc := range directRejected {
			t.Run("direct_reject/"+tc.name, func(t *testing.T) {
				if got, ok := resolveTrailingValidLensCandidate([][]byte{[]byte(tc.stub), []byte(validWrapped)}); ok {
					t.Fatalf("resolveTrailingValidLensCandidate(%s) unexpectedly accepted %s", tc.stub, string(got))
				}
			})
		}
	})
}

func TestRepoGitDirsZeroSubprocess(t *testing.T) {
	mainRepo := t.TempDir()
	gitExec(t, mainRepo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("# test\n"), 0o644)
	gitExec(t, mainRepo, "add", ".")
	gitExec(t, mainRepo, "commit", "-m", "chore: init")

	subDir := filepath.Join(mainRepo, "nested", "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	wtParent := t.TempDir()
	wtDir := filepath.Join(wtParent, "wt-1")
	gitExec(t, mainRepo, "worktree", "add", wtDir, "-b", "feat/wt-zero-sub")

	wantMainGit, err := filepath.EvalSymlinks(filepath.Join(mainRepo, ".git"))
	if err != nil {
		t.Fatal(err)
	}

	// Clear PATH so any git subprocess invocation fails.
	t.Setenv("PATH", "")

	for _, dir := range []string{mainRepo, subDir} {
		gd, err := RepoGitDir(dir)
		if err != nil || gd != wantMainGit {
			t.Fatalf("RepoGitDir(%q) with PATH=\"\" = (%q, %v), want (%q, nil)", dir, gd, err, wantMainGit)
		}
		cd, err := RepoGitCommonDir(dir)
		if err != nil || cd != wantMainGit {
			t.Fatalf("RepoGitCommonDir(%q) with PATH=\"\" = (%q, %v), want (%q, nil)", dir, cd, err, wantMainGit)
		}
	}

	wtGitDir, err := RepoGitDir(wtDir)
	if err != nil || !strings.Contains(wtGitDir, filepath.Join(".git", "worktrees", "wt-1")) {
		t.Fatalf("RepoGitDir(worktree) with PATH=\"\" = (%q, %v), want worktrees/wt-1", wtGitDir, err)
	}
	wtCommonDir, err := RepoGitCommonDir(wtDir)
	if err != nil || wtCommonDir != wantMainGit {
		t.Fatalf("RepoGitCommonDir(worktree) with PATH=\"\" = (%q, %v), want (%q, nil)", wtCommonDir, err, wantMainGit)
	}
}

func TestProbeGentleAIDiskCacheAndBypass(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	ResetProbeCache()

	binDir := t.TempDir()
	counterFile := filepath.Join(binDir, "probe-calls.txt")
	stubBin := writeMockGentleAIScript(t, binDir, "gentle-ai", compatibleCapsJSON, 0, counterFile)

	// 1. Disabled/none must strictly bypass disk cache (never read/write).
	cachePath := filepath.Join(stateDir, "gentle-ai-probe-cache.json")
	for _, disabledVal := range []string{"none", "disabled"} {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", disabledVal)
		p := ProbeGentleAI()
		if p.Available {
			t.Fatalf("expected unavailable when %s=%s", envGentleAIBin, disabledVal)
		}
		if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
			t.Fatalf("expected %s=%s not to write disk cache, stat err=%v", envGentleAIBin, disabledVal, err)
		}
	}

	// 2. First call invokes binary once and writes 0600 disk cache.
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", stubBin)
	p1 := ProbeGentleAI()
	if !p1.Available || p1.Version != "5.2.0" {
		t.Fatalf("expected first ProbeGentleAI to succeed, got %+v", p1)
	}
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("expected disk cache at %s: %v", cachePath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 disk cache perms, got %o", info.Mode().Perm())
	}

	// 3. Clearing in-memory cache simulates a fresh CLI process: must hit disk cache with 0 spawns.
	ResetProbeCache()
	p2 := ProbeGentleAI()
	if !p2.Available || p2.Version != "5.2.0" || p2.Binary != stubBin {
		t.Fatalf("expected disk cache hit, got %+v", p2)
	}
	rawCalls, _ := os.ReadFile(counterFile)
	if got := strings.Count(string(rawCalls), "\n"); got != 1 {
		t.Fatalf("expected 1 total binary invocation after disk cache hit, got %d", got)
	}

	// 4. Modifying stub binary (size/mtime) invalidates disk cache.
	ResetProbeCache()
	newCaps := `{"package":{"name":"gentle-ai","version":"5.3.0"},"operations":["review.assess","review.start","review.ack"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}`
	_ = writeMockGentleAIScript(t, binDir, "gentle-ai", newCaps, 0, counterFile)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(stubBin, future, future)

	p3 := ProbeGentleAI()
	if !p3.Available || p3.Version != "5.3.0" {
		t.Fatalf("expected updated stub binary to invalidate disk cache and report 5.3.0, got %+v", p3)
	}
	rawCalls, _ = os.ReadFile(counterFile)
	if got := strings.Count(string(rawCalls), "\n"); got != 2 {
		t.Fatalf("expected 2 total binary invocations after binary update, got %d", got)
	}

	// 5. Symlinked or oversized (>64 KB) or expired or future-timestamped cache must be ignored.
	ResetProbeCache()
	_ = os.Remove(cachePath)
	symTarget := filepath.Join(t.TempDir(), "fake-cache.json")
	_ = os.WriteFile(symTarget, []byte("{}"), 0o600)
	if err := os.Symlink(symTarget, cachePath); err == nil {
		p4 := ProbeGentleAI()
		if !p4.Available {
			t.Fatalf("expected symlinked cache to be ignored and re-probed, got %+v", p4)
		}
		rawCalls, _ = os.ReadFile(counterFile)
		if got := strings.Count(string(rawCalls), "\n"); got != 3 {
			t.Fatalf("expected 3 invocations after symlinked cache ignored, got %d", got)
		}
	}

	// Expired TTL (>=5m) must miss and re-probe.
	ResetProbeCache()
	rawCache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var entry map[string]any
	if err := json.Unmarshal(rawCache, &entry); err != nil {
		t.Fatal(err)
	}
	entry["checked_at"] = time.Now().Add(-6 * time.Minute).UTC().Format(time.RFC3339Nano)
	expiredBytes, _ := json.Marshal(entry)
	_ = os.WriteFile(cachePath, expiredBytes, 0o600)
	p5 := ProbeGentleAI()
	if !p5.Available {
		t.Fatalf("expected expired cache to re-probe cleanly, got %+v", p5)
	}
	rawCalls, _ = os.ReadFile(counterFile)
	if got := strings.Count(string(rawCalls), "\n"); got != 4 {
		t.Fatalf("expected 4 invocations after expired TTL, got %d", got)
	}

	// Future CheckedAt must miss and re-probe.
	ResetProbeCache()
	entry["checked_at"] = time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339Nano)
	futureBytes, _ := json.Marshal(entry)
	_ = os.WriteFile(cachePath, futureBytes, 0o600)
	p6 := ProbeGentleAI()
	if !p6.Available {
		t.Fatalf("expected future-dated cache to re-probe cleanly, got %+v", p6)
	}
	rawCalls, _ = os.ReadFile(counterFile)
	if got := strings.Count(string(rawCalls), "\n"); got != 5 {
		t.Fatalf("expected 5 invocations after future CheckedAt, got %d", got)
	}

	// Oversized (>64 KB) cache file must miss and re-probe.
	ResetProbeCache()
	oversized := append([]byte(`{"pad":"`), make([]byte, 65*1024)...)
	for i := 8; i < len(oversized); i++ {
		oversized[i] = 'a'
	}
	oversized = append(oversized, []byte(`"}`)...)
	_ = os.WriteFile(cachePath, oversized, 0o600)
	p7 := ProbeGentleAI()
	if !p7.Available {
		t.Fatalf("expected oversized cache to re-probe cleanly, got %+v", p7)
	}
	rawCalls, _ = os.ReadFile(counterFile)
	if got := strings.Count(string(rawCalls), "\n"); got != 6 {
		t.Fatalf("expected 6 invocations after oversized cache, got %d", got)
	}
}

func TestFastStatusNativeZeroSubprocess(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	ResetProbeCache()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	// Prepare receipts using git while PATH is intact, then clear PATH for FastStatus assertions.
	recFrozen, err := Freeze(repo, "", false, []string{"review-risk"}, "fast status test")
	if err != nil {
		t.Fatal(err)
	}

	origPath := os.Getenv("PATH")
	withEmptyPATH := func(fn func()) {
		t.Setenv("PATH", "")
		fn()
		t.Setenv("PATH", origPath)
	}

	// 1. Frozen receipt
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "frozen" {
			t.Fatalf("FastStatus frozen = %q, want %q", got, "frozen")
		}
	})

	// 2. Approved receipt
	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Checked app.go:1"]}]}}`)
	if _, err := RecordLens(repo, recFrozen.LineageID, "review-risk", cleanJSON); err != nil {
		t.Fatal(err)
	}
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "approved" {
			t.Fatalf("FastStatus approved = %q, want %q", got, "approved")
		}
	})

	// 3. Acknowledged receipt (Acknowledge uses git to check snapshot drift)
	if _, err := Acknowledge(repo, recFrozen.LineageID); err != nil {
		t.Fatal(err)
	}
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "acknowledged" {
			t.Fatalf("FastStatus acknowledged = %q, want %q", got, "acknowledged")
		}
	})

	// 4. Escalated and correction_required receipts (status rank < acknowledged, so use a fresh repo or clear older receipts)
	rDir, err := receiptsDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(rDir)
	recCorr, err := Freeze(repo, "", false, []string{"review-risk"}, "correction test")
	if err != nil {
		t.Fatal(err)
	}
	critJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"app.go:1","severity":"CRITICAL","claim":"vuln","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["changed-hunk:app.go:1"]}],"evidence":["Checked app.go:1"]}]}}`)
	if _, err := RecordLens(repo, recCorr.LineageID, "review-risk", critJSON); err != nil {
		t.Fatal(err)
	}
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "correction_required" {
			t.Fatalf("FastStatus correction_required = %q, want %q", got, "correction_required")
		}
	})

	_ = os.RemoveAll(rDir)
	recEsc, err := Freeze(repo, "", false, []string{"review-risk"}, "escalation test")
	if err != nil {
		t.Fatal(err)
	}
	escJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-002","lens":"review-risk","location":"app.go:1","severity":"CRITICAL","claim":"uncertain","evidence_class":"insufficient","causal_disposition":"unknown","proof_refs":["changed-hunk:app.go:1"]}],"evidence":["Checked app.go:1"]}]}}`)
	if _, err := RecordLens(repo, recEsc.LineageID, "review-risk", escJSON); err != nil {
		t.Fatal(err)
	}
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "escalated" {
			t.Fatalf("FastStatus escalated = %q, want %q", got, "escalated")
		}
	})

	// 5. Mode off overrides receipts
	withEmptyPATH(func() {
		if _, err := SetMode(repo, "repo", "off"); err != nil {
			t.Fatal(err)
		}
		if got := FastStatus(repo); got != "off" {
			t.Fatalf("FastStatus mode off = %q, want %q", got, "off")
		}

		// 6. Mode on with no receipts returns "on"
		if _, err := SetMode(repo, "repo", "on"); err != nil {
			t.Fatal(err)
		}
		_ = os.RemoveAll(rDir)
		if got := FastStatus(repo); got != "on" {
			t.Fatalf("FastStatus empty receipts = %q, want %q", got, "on")
		}
	})
}

func TestFastStatusGentleAICachingInvalidationAndTimeout(t *testing.T) {
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("HOME", homeDir)
	ResetProbeCache()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	binDir := t.TempDir()
	invLog := filepath.Join(binDir, "invocations.log")
	modeFlag := filepath.Join(binDir, "mode.txt")
	_ = os.WriteFile(modeFlag, []byte("on"), 0o600)

	stubBin := filepath.Join(binDir, "gentle-ai")
	writeStub := func(sleepSec string) {
		script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %s
if [ "%s" != "0" ]; then
  sleep %s
fi
case "${1:-} ${2:-}" in
  "review capabilities")
    printf '%%s\n' %s
    ;;
  "review mode")
    m="$(cat %s)"
    printf '{"status":{"effective":"%%s","source":"default"}}\n' "$m"
    ;;
  "review status")
    echo "FORBIDDEN: review status must never be called by FastStatus" >&2
    exit 99
    ;;
  *)
    exit 1
    ;;
esac
`, shellSingleQuote(invLog), sleepSec, sleepSec, shellSingleQuote(compatibleCapsJSON), shellSingleQuote(modeFlag))
		if err := os.WriteFile(stubBin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeStub("0")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", stubBin)

	// Seed a local gentle-ai session with status "frozen".
	sess := &gentleAISession{
		LineageID:      "review-0123456789abcdef",
		TargetIdentity: "sha256:abc",
		Status:         "frozen",
		CreatedAt:      "2026-12-17T15:00:00Z",
		Lenses:         []string{"review-risk"},
		RecordedLenses: map[string]LensResult{},
	}
	if _, err := saveGentleAISession(repo, sess); err != nil {
		t.Fatal(err)
	}

	// 1. Cold call invokes ONLY review capabilities + review mode status — NEVER review status.
	got1 := FastStatus(repo)
	if got1 != "frozen" {
		t.Fatalf("cold FastStatus = %q, want %q", got1, "frozen")
	}
	rawLog, err := os.ReadFile(invLog)
	if err != nil {
		t.Fatal(err)
	}
	lines1 := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines1) != 2 {
		t.Fatalf("expected exactly 2 subprocess calls on cold FastStatus, got %d:\n%s", len(lines1), string(rawLog))
	}
	if !strings.Contains(lines1[0], "review capabilities") || !strings.Contains(lines1[1], "review mode status") {
		t.Fatalf("unexpected cold subprocess commands:\n%s", string(rawLog))
	}
	if strings.Contains(string(rawLog), "review status") {
		t.Fatalf("FastStatus must NEVER invoke review status:\n%s", string(rawLog))
	}

	// 2. Warm 2nd call (even after clearing in-memory probe cache!) invokes 0 subprocesses.
	ResetProbeCache()
	sess.Status = "approved"
	if _, err := saveGentleAISession(repo, sess); err != nil {
		t.Fatal(err)
	}
	got2 := FastStatus(repo)
	if got2 != "approved" {
		t.Fatalf("warm FastStatus after session update = %q, want %q", got2, "approved")
	}
	rawLog2, _ := os.ReadFile(invLog)
	if string(rawLog2) != string(rawLog) {
		t.Fatalf("expected 0 subprocesses on warm FastStatus, log grew:\n%s", string(rawLog2))
	}

	// 3. Updating rdd-mode.json or rdd-backend.json mtime invalidates mode cache immediately.
	_ = os.WriteFile(modeFlag, []byte("off"), 0o600)
	future := time.Now().Add(2 * time.Second)
	globalMode := filepath.Join(stateDir, "rdd-mode.json")
	_ = os.WriteFile(globalMode, []byte(`{"mode":"on"}`+"\n"), 0o600)
	_ = os.Chtimes(globalMode, future, future)

	got3 := FastStatus(repo)
	if got3 != "off" {
		t.Fatalf("FastStatus after rdd-mode.json mtime update = %q, want %q", got3, "off")
	}
	rawLog3, _ := os.ReadFile(invLog)
	lines3 := strings.Split(strings.TrimSpace(string(rawLog3)), "\n")
	if len(lines3) != 3 || !strings.Contains(lines3[2], "review mode status") {
		t.Fatalf("expected exactly 1 review mode status call after mtime invalidation, got:\n%s", string(rawLog3))
	}

	// Also verify rdd-backend.json mtime invalidates mode cache immediately.
	_ = os.WriteFile(modeFlag, []byte("on"), 0o600)
	globalBackend := filepath.Join(stateDir, "rdd-backend.json")
	_ = os.WriteFile(globalBackend, []byte(`{"backend":"auto"}`+"\n"), 0o600)
	future2 := future.Add(2 * time.Second)
	_ = os.Chtimes(globalBackend, future2, future2)

	got4 := FastStatus(repo)
	if got4 != "approved" {
		t.Fatalf("FastStatus after rdd-backend.json mtime update = %q, want %q", got4, "approved")
	}
	rawLog4, _ := os.ReadFile(invLog)
	lines4 := strings.Split(strings.TrimSpace(string(rawLog4)), "\n")
	if len(lines4) != 4 {
		t.Fatalf("expected 4 total calls after rdd-backend.json mtime invalidation, got %d:\n%s", len(lines4), string(rawLog4))
	}

	// 4. Slow/hanging stub binary (sleep 2) hits the 400ms cap and returns cleanly in <800ms via fallback.
	// 4a: Stale cached mode fallback (invalidate via future mtime, stub sleeps 2s).
	writeStub("2")
	_ = os.Chtimes(stubBin, future2.Add(time.Second), future2.Add(time.Second))
	// First invalidate mode cache with globalMode mtime while probe cache also missed -> cold hang <800ms!
	ResetProbeCache()
	startCold := time.Now()
	gotColdHang := FastStatus(repo)
	elapsedCold := time.Since(startCold)
	if elapsedCold >= 800*time.Millisecond {
		t.Fatalf("cold slow stub took %v, want <800ms", elapsedCold)
	}
	if gotColdHang == "" {
		t.Fatalf("expected non-empty fallback status on cold slow stub, got %q", gotColdHang)
	}

	// 4b: Explicit stale mode cache fallback when probe is warm and mode subprocess hangs.
	writeStub("0")
	_ = os.WriteFile(modeFlag, []byte("off"), 0o600)
	_ = os.Chtimes(stubBin, future2.Add(2*time.Second), future2.Add(2*time.Second))
	ResetProbeCache()
	if gotWarmOff := FastStatus(repo); gotWarmOff != "off" {
		t.Fatalf("expected warm mode off before hang test, got %q", gotWarmOff)
	}
	// Replace mode command with slow sleep 2 while keeping capabilities fast (0s) by writing a selective slow stub.
	slowModeStub := fmt.Sprintf(`#!/bin/sh
set -eu
case "${1:-} ${2:-}" in
  "review capabilities")
    printf '%%s\n' %s
    ;;
  "review mode")
    sleep 2
    printf '{"status":{"effective":"on","source":"default"}}\n'
    ;;
  *)
    exit 1
    ;;
esac
`, shellSingleQuote(compatibleCapsJSON))
	_ = os.WriteFile(stubBin, []byte(slowModeStub), 0o700)
	_ = os.Chtimes(stubBin, future2.Add(3*time.Second), future2.Add(3*time.Second))
	// Invalidate mode cache via globalMode mtime so review mode is invoked and times out at 400ms.
	future3 := future2.Add(4 * time.Second)
	_ = os.Chtimes(globalMode, future3, future3)

	startWarm := time.Now()
	gotStaleFallback := FastStatus(repo)
	elapsedWarm := time.Since(startWarm)
	if elapsedWarm >= 800*time.Millisecond {
		t.Fatalf("slow mode stub took %v, want <800ms", elapsedWarm)
	}
	if gotStaleFallback != "off" {
		t.Fatalf("expected stale cached mode 'off' fallback on mode timeout, got %q", gotStaleFallback)
	}

	// Verify mode cache file has 0600 permissions and repo-local/home invalidation works.
	modeCacheFile := statuslineModeCachePath(repo)
	if mcInfo, sErr := os.Stat(modeCacheFile); sErr != nil || mcInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode cache %s, err=%v", modeCacheFile, sErr)
	}

	// 4c: Without any mode cache file, hanging mode falls back to native mode.
	_ = os.Remove(modeCacheFile)
	_ = os.WriteFile(globalMode, []byte(`{"mode":"off"}`+"\n"), 0o600)
	startNoCache := time.Now()
	gotNativeFallback := FastStatus(repo)
	elapsedNoCache := time.Since(startNoCache)
	if elapsedNoCache >= 800*time.Millisecond {
		t.Fatalf("no-cache slow mode stub took %v, want <800ms", elapsedNoCache)
	}
	if gotNativeFallback != "off" {
		t.Fatalf("expected native mode 'off' fallback without mode cache, got %q", gotNativeFallback)
	}
}

func TestFastStatusTimeoutCooldownAndFullProbeBypass(t *testing.T) {
	stateDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("HOME", homeDir)
	ResetProbeCache()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	binDir := t.TempDir()
	invLog := filepath.Join(binDir, "invocations.log")
	sleepFlag := filepath.Join(binDir, "sleep.txt")
	_ = os.WriteFile(sleepFlag, []byte("2"), 0o600)

	stubBin := filepath.Join(binDir, "gentle-ai")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %s
s="$(cat %s)"
if [ "$s" != "0" ]; then
  sleep "$s"
fi
case "${1:-} ${2:-}" in
  "review capabilities")
    printf '%%s\n' %s
    ;;
  "review mode")
    printf '{"status":{"effective":"on","source":"default"}}\n'
    ;;
  *)
    exit 1
    ;;
esac
`, shellSingleQuote(invLog), shellSingleQuote(sleepFlag), shellSingleQuote(compatibleCapsJSON))
	if err := os.WriteFile(stubBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", stubBin)

	// 1. First FastStatus hits the 400ms cap and writes the short timeout cooldown to disk cache.
	start1 := time.Now()
	got1 := FastStatus(repo)
	elapsed1 := time.Since(start1)
	if elapsed1 >= 800*time.Millisecond {
		t.Fatalf("1st FastStatus took %v, want <800ms", elapsed1)
	}
	if got1 == "" {
		t.Fatalf("expected non-empty fallback status, got %q", got1)
	}
	raw1, err := os.ReadFile(invLog)
	if err != nil {
		t.Fatal(err)
	}
	if count1 := strings.Count(string(raw1), "\n"); count1 != 1 {
		t.Fatalf("expected 1 subprocess call on 1st FastStatus timeout, got %d:\n%s", count1, string(raw1))
	}

	cachePath := filepath.Join(stateDir, probeDiskCacheFilename)
	cacheInfo, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("expected timeout cooldown disk cache at %s: %v", cachePath, err)
	}
	if cacheInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 disk cache perms, got %o", cacheInfo.Mode().Perm())
	}

	// 2. Second FastStatus immediately afterward (even after ResetProbeCache) invokes 0 subprocesses in <50ms.
	ResetProbeCache()
	start2 := time.Now()
	got2 := FastStatus(repo)
	elapsed2 := time.Since(start2)
	if elapsed2 >= 50*time.Millisecond {
		t.Fatalf("2nd FastStatus took %v, want <50ms via timeout cooldown", elapsed2)
	}
	if got2 == "" {
		t.Fatalf("expected non-empty status on 2nd FastStatus, got %q", got2)
	}
	raw2, err := os.ReadFile(invLog)
	if err != nil {
		t.Fatal(err)
	}
	if count2 := strings.Count(string(raw2), "\n"); count2 != 1 {
		t.Fatalf("expected 0 additional subprocess calls on 2nd FastStatus during cooldown, got total %d:\n%s", count2, string(raw2))
	}

	// 3. Full ProbeGentleAI() ignores the timeout-cooldown entry (both in-memory and on disk).
	_ = os.WriteFile(sleepFlag, []byte("0"), 0o600)
	// First test with in-memory cooldown still populated from FastStatus above.
	prMem := ProbeGentleAI()
	if !prMem.Available || prMem.Version != "5.2.0" {
		t.Fatalf("ProbeGentleAI() must ignore in-memory timeout cooldown and probe live binary, got %+v", prMem)
	}
	raw3, _ := os.ReadFile(invLog)
	if count3 := strings.Count(string(raw3), "\n"); count3 != 2 {
		t.Fatalf("expected ProbeGentleAI() to invoke stub binary once, got total %d:\n%s", count3, string(raw3))
	}

	// Also test disk-only timeout cooldown (after ResetProbeCache) is ignored by ProbeGentleAI().
	_ = os.WriteFile(sleepFlag, []byte("2"), 0o600)
	ResetProbeCache()
	_ = os.Remove(cachePath)
	_ = FastStatus(repo) // writes disk timeout cooldown again
	_ = os.WriteFile(sleepFlag, []byte("0"), 0o600)
	ResetProbeCache()
	prDisk := ProbeGentleAI()
	if !prDisk.Available || prDisk.Version != "5.2.0" {
		t.Fatalf("ProbeGentleAI() must ignore disk timeout cooldown and probe live binary, got %+v", prDisk)
	}
	raw4, _ := os.ReadFile(invLog)
	if count4 := strings.Count(string(raw4), "\n"); count4 != 4 {
		t.Fatalf("expected ProbeGentleAI() to bypass disk timeout cooldown, got total %d:\n%s", count4, string(raw4))
	}

	// 4. Expired timeout cooldown (>15s) misses on FastStatus and re-probes.
	ResetProbeCache()
	_ = os.WriteFile(sleepFlag, []byte("2"), 0o600)
	_ = os.Remove(cachePath)
	_ = FastStatus(repo)
	rawCache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var entry map[string]any
	if err := json.Unmarshal(rawCache, &entry); err != nil {
		t.Fatal(err)
	}
	entry["checked_at"] = time.Now().Add(-16 * time.Second).UTC().Format(time.RFC3339Nano)
	expiredBytes, _ := json.Marshal(entry)
	_ = os.WriteFile(cachePath, expiredBytes, 0o600)
	_ = os.WriteFile(sleepFlag, []byte("0"), 0o600)
	ResetProbeCache()
	gotExpired := FastStatus(repo)
	if gotExpired != "on" {
		t.Fatalf("expected expired cooldown FastStatus = %q, want %q", gotExpired, "on")
	}
	raw5, _ := os.ReadFile(invLog)
	lines5 := strings.Split(strings.TrimSpace(string(raw5)), "\n")
	if len(lines5) != 7 || !strings.Contains(lines5[5], "review capabilities") || !strings.Contains(lines5[6], "review mode status") {
		t.Fatalf("expected expired 15s timeout cooldown to re-probe capabilities and mode, got %d calls:\n%s", len(lines5), string(raw5))
	}
}

func TestProbeGentleAIMemoryCacheInvalidatedWhenBinaryRemoved_R3001(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	ResetProbeCache()
	t.Cleanup(ResetProbeCache)

	binDir := t.TempDir()
	counterFile := filepath.Join(binDir, "probe-calls.txt")
	stubBin := writeMockGentleAIScript(t, binDir, "gentle-ai", compatibleCapsJSON, 0, counterFile)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", stubBin)

	// 1. Populate positive in-memory (and disk) probe cache.
	p1 := ProbeGentleAI()
	if !p1.Available || p1.Version != "5.2.0" {
		t.Fatalf("expected initial ProbeGentleAI to succeed, got %+v", p1)
	}

	// 2. Delete the stub binary without calling ResetProbeCache().
	if err := os.Remove(stubBin); err != nil {
		t.Fatalf("remove stub binary: %v", err)
	}

	// 3. ProbeGentleAI() must detect the missing binary instead of returning stale Available=true.
	p2 := ProbeGentleAI()
	if p2.Available {
		t.Fatalf("expected ProbeGentleAI after binary removal to return Available=false, got %+v", p2)
	}

	// 4. lookupPositiveMemoryProbeCacheLocked must also reject/evict a cached positive entry when statErr != nil.
	probeCacheMu.Lock()
	probeCache[stubBin] = probeDiskCacheEntry{
		BinaryPath:      stubBin,
		ModTimeUnixNano: 123456789,
		Size:            42,
		CheckedAt:       time.Now().UTC(),
		Probe: ProbeResult{
			Binary:    stubBin,
			Version:   "5.2.0",
			Available: true,
		},
	}
	if got, ok := lookupPositiveMemoryProbeCacheLocked(stubBin, nil, os.ErrNotExist, time.Now()); ok {
		probeCacheMu.Unlock()
		t.Fatalf("expected lookupPositiveMemoryProbeCacheLocked with statErr!=nil to miss, got %+v", got)
	}
	if _, stillCached := probeCache[stubBin]; stillCached {
		probeCacheMu.Unlock()
		t.Fatalf("expected stale positive cache entry for %s to be evicted on statErr!=nil", stubBin)
	}
	probeCacheMu.Unlock()

	// 5. Negative/timeout-cooldown cache behavior for a binary that never existed stays intact.
	missingBin := filepath.Join(binDir, "never-existed-gentle-ai")
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", missingBin)
	pMiss1 := probeGentleAIWithTimeout(400 * time.Millisecond)
	if pMiss1.Available {
		t.Fatalf("expected missing binary to be unavailable, got %+v", pMiss1)
	}
	probeCacheMu.Lock()
	missEntry, hasMiss := probeCache[missingBin]
	probeCacheMu.Unlock()
	if !hasMiss || !missEntry.TimeoutFallback || missEntry.Probe.Available {
		t.Fatalf("expected negative timeout-cooldown entry to remain cached for missing binary, got has=%v entry=%+v", hasMiss, missEntry)
	}
	pMiss2 := ProbeGentleAI()
	if pMiss2.Available {
		t.Fatalf("expected full ProbeGentleAI for missing binary to return Available=false, got %+v", pMiss2)
	}
}

func TestValidateCompactV2TrailingCanonicalEnvelopeS2(t *testing.T) {
	draftFinding := `{"id":"R3-001","lens":"review-reliability","location":"internal/rdd/engine.go:380","severity":"WARNING","claim":"Draft claim","evidence_class":"inferential","causal_disposition":"introduced","proof_refs":["internal/rdd/engine.go:380"]}`
	refinedFinding := `{"id":"R3-001","lens":"review-reliability","location":"internal/rdd/engine.go:382","severity":"WARNING","claim":"Refined claim with exact line","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["internal/rdd/engine.go:382"]}`
	wrappedRefined := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[` + refinedFinding + `],"evidence":["Inspected internal/rdd/engine.go:370-395"]}]}}`
	wrappedClean := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected internal/rdd/engine.go:370-395"]}]}}`

	t.Run("accepts leading unwrapped draft before trailing canonical envelope", func(t *testing.T) {
		cases := []struct {
			name         string
			raw          []byte
			wantFindings int
			wantClaim    string
			wantEvidence string
		}{
			{
				name:         "draft with findings followed by canonical envelope with refined findings and evidence",
				raw:          []byte(`{"lens":"review-reliability","findings":[` + draftFinding + `]}` + "\n" + wrappedRefined),
				wantFindings: 1,
				wantClaim:    "Refined claim with exact line",
				wantEvidence: "Inspected internal/rdd/engine.go:370-395",
			},
			{
				name:         "draft clean with old evidence followed by canonical envelope with updated evidence",
				raw:          []byte(`{"lens":"review-reliability","findings":[],"evidence":["draft note"]}` + "\n" + wrappedClean),
				wantFindings: 0,
				wantEvidence: "Inspected internal/rdd/engine.go:370-395",
			},
			{
				name:         "draft omitting lens followed by canonical envelope",
				raw:          []byte(`{"findings":[` + draftFinding + `]}` + "\n" + wrappedRefined),
				wantFindings: 1,
				wantClaim:    "Refined claim with exact line",
				wantEvidence: "Inspected internal/rdd/engine.go:370-395",
			},
			{
				name:         "draft with case-insensitive padded matching lens followed by canonical envelope",
				raw:          []byte(`{"lens":"  REVIEW-RELIABILITY  ","findings":[]}` + "\n" + wrappedClean),
				wantFindings: 0,
				wantEvidence: "Inspected internal/rdd/engine.go:370-395",
			},
			{
				name:         "multiple leading drafts of same lens followed by canonical envelope",
				raw:          []byte(`{"findings":[]}` + "\n" + `{"lens":"review-reliability","findings":[` + draftFinding + `]}` + "\n" + wrappedRefined),
				wantFindings: 1,
				wantClaim:    "Refined claim with exact line",
				wantEvidence: "Inspected internal/rdd/engine.go:370-395",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lr, err := ValidateCompactV2("review-reliability", tc.raw)
				if err != nil {
					t.Fatalf("expected trailing canonical envelope to be accepted, got %v", err)
				}
				if lr.Lens != "review-reliability" {
					t.Fatalf("lens = %q, want review-reliability", lr.Lens)
				}
				if len(lr.Findings) != tc.wantFindings {
					t.Fatalf("findings len = %d, want %d", len(lr.Findings), tc.wantFindings)
				}
				if tc.wantClaim != "" && lr.Findings[0].Claim != tc.wantClaim {
					t.Fatalf("claim = %q, want %q", lr.Findings[0].Claim, tc.wantClaim)
				}
				if len(lr.Evidence) == 0 || lr.Evidence[0] != tc.wantEvidence {
					t.Fatalf("evidence = %v, want %q", lr.Evidence, tc.wantEvidence)
				}
			})
		}
	})

	t.Run("rejects ambiguous or conflicting payloads fail-closed", func(t *testing.T) {
		otherWrapped := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["other evidence"]}]}}`
		inspectionLeading := `{"inspection":{"paths":["internal/rdd/engine.go"],"status":"completed"},"findings":[]}`
		cases := []struct {
			name string
			raw  []byte
		}{
			{
				name: "two distinct canonical review_result envelopes",
				raw:  []byte(otherWrapped + "\n" + wrappedRefined),
			},
			{
				name: "leading inspection object before canonical envelope",
				raw:  []byte(inspectionLeading + "\n" + wrappedRefined),
			},
			{
				name: "leading unwrapped draft naming different lens",
				raw:  []byte(`{"lens":"review-risk","findings":[]}` + "\n" + wrappedRefined),
			},
			{
				name: "leading unwrapped draft with non-string lens",
				raw:  []byte(`{"lens":123,"findings":[]}` + "\n" + wrappedRefined),
			},
			{
				name: "leading unwrapped draft with finding before clean canonical envelope",
				raw:  []byte(`{"lens":"review-reliability","findings":[` + draftFinding + `]}` + "\n" + wrappedClean),
			},
			{
				name: "two distinct unwrapped objects without trailing canonical envelope",
				raw:  []byte(`{"lens":"review-reliability","findings":[` + draftFinding + `]}` + "\n" + `{"lens":"review-reliability","findings":[` + refinedFinding + `],"evidence":["ev"]}`),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ValidateCompactV2("review-reliability", tc.raw)
				if err == nil || !strings.Contains(err.Error(), "ambiguous multi-object lens payload") {
					t.Fatalf("expected ambiguous multi-object lens payload error, got %v", err)
				}
			})
		}
	})
}

func TestAcknowledgeStaleHeadWarningNative(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	rec, err := Freeze(repo, "", true, []string{"review-risk"}, "stale warning native")
	if err != nil {
		t.Fatal(err)
	}
	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Checked app.go:1"]}]}}`)
	if _, err := RecordLens(repo, rec.LineageID, "review-risk", cleanJSON); err != nil {
		t.Fatal(err)
	}
	acked, err := Acknowledge(repo, rec.LineageID)
	if err != nil {
		t.Fatal(err)
	}
	if acked.StaleHeadWarning != "" {
		t.Fatalf("expected empty StaleHeadWarning when HEAD == receipt.HeadSHA, got %q", acked.StaleHeadWarning)
	}

	// Verify pretty output includes Warning when StaleHeadWarning is set.
	t.Setenv("NO_COLOR", "1")
	warnCopy := *acked
	warnCopy.StaleHeadWarning = "HEAD (123456789abc) has advanced past acknowledged receipt head (deadbeefcafe); newer commits remain unreviewed — run rdd assess before delivery."
	prettyOut, err := captureStdoutRDD(t, func() error {
		printRDDReceipt("Ack", &warnCopy)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prettyOut, "Warning") || !strings.Contains(prettyOut, "123456789abc") || !strings.Contains(prettyOut, "deadbeefcafe") {
		t.Fatalf("expected printRDDReceipt to display stale head warning, got:\n%s", prettyOut)
	}

	// Advance HEAD with a new commit and verify staleHeadWarningForReceipt flags both short SHAs.
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc v2() {}\n"), 0o644)
	gitExec(t, repo, "add", "app.go")
	gitExec(t, repo, "commit", "-m", "feat: v2")
	newHeadCmd := exec.Command("git", "rev-parse", "HEAD")
	newHeadCmd.Dir = repo
	newHeadBytes, err := newHeadCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	newHead := strings.TrimSpace(string(newHeadBytes))

	warn := staleHeadWarningForReceipt(repo, acked)
	if !strings.Contains(warn, shortRef(newHead)) || !strings.Contains(warn, shortRef(acked.HeadSHA)) {
		t.Fatalf("staleHeadWarningForReceipt = %q, want both %s and %s", warn, shortRef(newHead), shortRef(acked.HeadSHA))
	}
}

func TestFastStatusDetectsHeadDrift(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	ResetProbeCache()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	rec, err := Freeze(repo, "", true, []string{"review-risk"}, "drift check")
	if err != nil {
		t.Fatal(err)
	}
	cleanJSON := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Checked app.go:1"]}]}}`)
	if _, err := RecordLens(repo, rec.LineageID, "review-risk", cleanJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := Acknowledge(repo, rec.LineageID); err != nil {
		t.Fatal(err)
	}

	origPath := os.Getenv("PATH")
	withEmptyPATH := func(fn func()) {
		t.Setenv("PATH", "")
		fn()
		t.Setenv("PATH", origPath)
	}

	// Same HEAD -> acknowledged (zero subprocesses).
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "acknowledged" {
			t.Fatalf("FastStatus on matching HEAD = %q, want acknowledged", got)
		}
	})

	// Advance HEAD (loose ref) -> stale (zero subprocesses).
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc v2() {}\n"), 0o644)
	gitExec(t, repo, "add", "app.go")
	gitExec(t, repo, "commit", "-m", "feat: v2")
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "stale" {
			t.Fatalf("FastStatus after new commit (loose ref) = %q, want stale", got)
		}
	})

	// Packed refs -> still detects drift (zero subprocesses).
	gitExec(t, repo, "pack-refs", "--all")
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "stale" {
			t.Fatalf("FastStatus after pack-refs = %q, want stale", got)
		}
	})

	// Detached HEAD matching vs drifted.
	gitExec(t, repo, "checkout", "--detach", rec.HeadSHA)
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "acknowledged" {
			t.Fatalf("FastStatus on detached matching HEAD = %q, want acknowledged", got)
		}
	})
	gitExec(t, repo, "checkout", "--detach", "main")
	withEmptyPATH(func() {
		if got := FastStatus(repo); got != "stale" {
			t.Fatalf("FastStatus on detached drifted HEAD = %q, want stale", got)
		}
	})

	// Linked worktree drifted HEAD.
	wtDir := filepath.Join(t.TempDir(), "wt-drift")
	gitExec(t, repo, "worktree", "add", wtDir, "main")
	wtRec, err := Freeze(wtDir, "", true, []string{"review-risk"}, "wt drift")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecordLens(wtDir, wtRec.LineageID, "review-risk", cleanJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := Acknowledge(wtDir, wtRec.LineageID); err != nil {
		t.Fatal(err)
	}
	withEmptyPATH(func() {
		if got := FastStatus(wtDir); got != "acknowledged" {
			t.Fatalf("FastStatus on worktree matching HEAD = %q, want acknowledged", got)
		}
	})
	_ = os.WriteFile(filepath.Join(wtDir, "wt.go"), []byte("package main\n"), 0o644)
	gitExec(t, wtDir, "add", "wt.go")
	gitExec(t, wtDir, "commit", "-m", "feat: wt commit")
	withEmptyPATH(func() {
		if got := FastStatus(wtDir); got != "stale" {
			t.Fatalf("FastStatus on worktree drifted HEAD = %q, want stale", got)
		}
	})
}

func TestReadGitHeadSHA(t *testing.T) {
	t.Run("non-repo returns empty string", func(t *testing.T) {
		dir := t.TempDir()
		if got := ReadGitHeadSHA(dir); got != "" {
			t.Fatalf("ReadGitHeadSHA(non-repo) = %q, want empty string", got)
		}
	})

	t.Run("unborn repo returns empty string", func(t *testing.T) {
		repo := t.TempDir()
		gitExec(t, repo, "init", "-b", "main")
		if got := ReadGitHeadSHA(repo); got != "" {
			t.Fatalf("ReadGitHeadSHA(unborn) = %q, want empty string", got)
		}
	})

	t.Run("normal repo returns lowercase HEAD SHA", func(t *testing.T) {
		repo := t.TempDir()
		gitExec(t, repo, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitExec(t, repo, "add", ".")
		gitExec(t, repo, "commit", "-m", "chore: init")

		cmd := exec.Command("git", "rev-parse", "HEAD")
		cmd.Dir = repo
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git rev-parse HEAD failed: %v", err)
		}
		want := strings.ToLower(strings.TrimSpace(string(out)))

		if got := ReadGitHeadSHA(repo); got != want {
			t.Fatalf("ReadGitHeadSHA(repo) = %q, want %q", got, want)
		}
	})
}
