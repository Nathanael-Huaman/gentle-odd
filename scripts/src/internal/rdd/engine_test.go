package rdd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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

func TestReceiptFallbackFreshness_JDA007(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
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
