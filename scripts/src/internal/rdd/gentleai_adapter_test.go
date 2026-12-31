package rdd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTranslateCompactV2ToGentleAI(t *testing.T) {
	t.Run("normal findings and inspected paths", func(t *testing.T) {
		lr := LensResult{
			Lens:     "review-risk",
			Evidence: []string{"Reviewed internal/auth/guard.go:10-25 against token validation invariants."},
			Findings: []LensFinding{
				{
					ID:                "R1-001",
					Lens:              "review-risk",
					Location:          "internal/auth/guard.go:15",
					Severity:          "CRITICAL",
					Claim:             "Unchecked bearer token allows bypass when header is empty.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/auth/guard.go:15"},
				},
			},
		}
		out, err := TranslateCompactV2ToGentleAI(lr, "review-risk", []string{"internal/auth/guard.go"})
		if err != nil {
			t.Fatalf("unexpected translation error: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("invalid translated JSON: %v\n%s", err, string(out))
		}
		findings, ok := doc["findings"].([]any)
		if !ok || len(findings) != 1 {
			t.Fatalf("expected 1 finding, got %#v", doc["findings"])
		}
		f0 := findings[0].(map[string]any)
		if f0["id"] != "R1-001" {
			t.Errorf("expected R1-001 preserved, got %v", f0["id"])
		}
		if f0["severity"] != "CRITICAL" || f0["location"] != "internal/auth/guard.go:15" {
			t.Errorf("unexpected finding fields: %#v", f0)
		}
		insp, ok := doc["inspection"].(map[string]any)
		if !ok || insp["status"] != "completed" {
			t.Fatalf("expected completed inspection block, got %#v", doc["inspection"])
		}
		paths, ok := insp["paths"].([]any)
		if !ok || len(paths) != 1 || paths[0] != "internal/auth/guard.go" {
			t.Fatalf("expected inspection.paths=[internal/auth/guard.go], got %#v", insp["paths"])
		}
	})

	t.Run("bad or foreign ID prefix omitted", func(t *testing.T) {
		lr := LensResult{
			Lens:     "review-reliability",
			Evidence: []string{"Verified retry backoff unit tests in internal/worker/pool_test.go:12."},
			Findings: []LensFinding{
				{
					ID:                "R1-002", // foreign prefix for review-reliability (expects R3-)
					Lens:              "review-reliability",
					Location:          "internal/worker/pool.go:40",
					Severity:          "WARNING",
					Claim:             "Missing jitter on retry loop.",
					EvidenceClass:     "inferential",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/worker/pool.go:40"},
				},
				{
					ID:                "bad id!",
					Lens:              "review-reliability",
					Location:          "internal/worker/pool.go:55",
					Severity:          "SUGGESTION",
					Claim:             "Consider extracting backoff helper.",
					EvidenceClass:     "inferential",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/worker/pool.go:55"},
				},
				{
					ID:                "R3-007", // matching prefix for review-reliability
					Lens:              "review-reliability",
					Location:          "internal/worker/pool.go:60",
					Severity:          "CRITICAL",
					Claim:             "Nil dereference when channel closes.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/worker/pool.go:60"},
				},
			},
		}
		out, err := TranslateCompactV2ToGentleAI(lr, "review-reliability", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		findings := doc["findings"].([]any)
		if len(findings) != 3 {
			t.Fatalf("expected 3 findings, got %d", len(findings))
		}
		if _, hasID := findings[0].(map[string]any)["id"]; hasID {
			t.Errorf("expected foreign prefix R1-002 to be omitted for review-reliability, got %v", findings[0])
		}
		if _, hasID := findings[1].(map[string]any)["id"]; hasID {
			t.Errorf("expected malformed id to be omitted, got %v", findings[1])
		}
		if findings[2].(map[string]any)["id"] != "R3-007" {
			t.Errorf("expected matching prefix R3-007 preserved, got %v", findings[2])
		}
		// Fallback inspection paths extracted from findings when inspectedPaths is empty
		insp := doc["inspection"].(map[string]any)
		paths := insp["paths"].([]any)
		if len(paths) != 1 || paths[0] != "internal/worker/pool.go" {
			t.Errorf("expected fallback inspection path internal/worker/pool.go, got %#v", paths)
		}
	})

	t.Run("multi-file findings populate all inspection paths when inspectedPaths empty", func(t *testing.T) {
		lr := LensResult{
			Lens:     "review-risk",
			Evidence: []string{"Inspected guard.go, backend.go, and state.go."},
			Findings: []LensFinding{
				{
					ID:                "R1-001",
					Lens:              "review-risk",
					Location:          "internal/auth/guard.go:15",
					Severity:          "CRITICAL",
					Claim:             "First file issue.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/auth/guard.go:15"},
				},
				{
					ID:                "R1-002",
					Lens:              "review-risk",
					Location:          "internal/rdd/backend.go:42",
					Severity:          "WARNING",
					Claim:             "Second file issue.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/rdd/backend.go:42"},
				},
				{
					ID:                "R1-003",
					Lens:              "review-risk",
					Location:          "internal/auth/guard.go:30",
					Severity:          "WARNING",
					Claim:             "Duplicate file path should deduplicate.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/auth/guard.go:30"},
				},
				{
					ID:                "R1-004",
					Lens:              "review-risk",
					Location:          "internal/rdd/state.go",
					Severity:          "SUGGESTION",
					Claim:             "File path without line number.",
					EvidenceClass:     "inferential",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"changed-hunk:internal/rdd/state.go"},
				},
			},
		}
		out, err := TranslateCompactV2ToGentleAI(lr, "review-risk", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		insp := doc["inspection"].(map[string]any)
		paths := insp["paths"].([]any)
		want := []string{"internal/auth/guard.go", "internal/rdd/backend.go", "internal/rdd/state.go"}
		if len(paths) != len(want) {
			t.Fatalf("expected %d inspection paths %v, got %#v", len(want), want, paths)
		}
		for i, w := range want {
			if paths[i] != w {
				t.Errorf("paths[%d] = %v, want %q", i, paths[i], w)
			}
		}
	})

	t.Run("placeholder evidence rejected", func(t *testing.T) {
		for _, ev := range [][]string{
			{},
			{""},
			{"   "},
			{"ok"},
			{"none"},
			{"N/A"},
			{"clean"},
			{"TBD"},
			{"placeholder"},
			{"no issues"},
		} {
			lr := LensResult{
				Lens:     "review-risk",
				Evidence: ev,
				Findings: nil,
			}
			if _, err := TranslateCompactV2ToGentleAI(lr, "review-risk", []string{"auth.go"}); err == nil {
				t.Errorf("expected placeholder evidence %v to be rejected", ev)
			}
		}
	})
}

func TestGentleAISandboxEPERMGuard(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	binDir := t.TempDir()
	epermBin := filepath.Join(binDir, "gentle-ai-eperm")
	script := `#!/bin/sh
echo "open /Users/test/.gentle-ai/state.json: operation not permitted" >&2
exit 1
`
	if err := os.WriteFile(epermBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := gentleAIResolveMode(epermBin, repo); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected ErrGentleAISandboxBlocked from gentleAIResolveMode, got %v", err)
	}
	if _, err := gentleAIAssess(epermBin, AssessOptions{Cwd: repo}); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected ErrGentleAISandboxBlocked from gentleAIAssess, got %v", err)
	}
	if _, err := gentleAIFreeze(epermBin, repo, "", false, []string{"review-risk"}, "test", 0, ""); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected ErrGentleAISandboxBlocked from gentleAIFreeze, got %v", err)
	}
	if _, err := gentleAIStatus(epermBin, repo, ""); !errors.Is(err, ErrGentleAISandboxBlocked) {
		t.Fatalf("expected ErrGentleAISandboxBlocked from gentleAIStatus, got %v", err)
	}

	// Ensure no native fallback receipt was created
	if _, err := os.Stat(filepath.Join(repo, ".git", "gentle-odd", "receipts")); !os.IsNotExist(err) {
		t.Fatalf("fail-closed guard must not create native receipts dir, got err=%v", err)
	}
}

func TestGentleAISessionPersistenceAndValidation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	badIDs := []string{
		"",
		"../outside",
		"../../etc/passwd",
		"lin-1234",
		"review-0123456789ABCDEF",
		"lin-0123456789abcdef/../other",
		"review-0123456789abcdef\n",
		"other-0123456789abcdef",
	}
	for _, id := range badIDs {
		if err := validateGentleAILineageID(id); err == nil {
			t.Errorf("expected invalid lineage ID %q to be rejected", id)
		}
		if _, _, err := loadGentleAISession(repo, id); err == nil {
			t.Errorf("expected loadGentleAISession(%q) to fail", id)
		}
		if _, err := saveGentleAISession(repo, &gentleAISession{LineageID: id}); err == nil {
			t.Errorf("expected saveGentleAISession(%q) to fail", id)
		}
	}

	// Valid review- and lin- IDs persist with 0600 perms
	for _, validID := range []string{"review-0123456789abcdef", "lin-fedcba9876543210"} {
		sess := &gentleAISession{
			LineageID:      validID,
			TargetIdentity: "sha256:abc",
			Status:         "frozen",
			CreatedAt:      "2026-12-10T15:00:00Z",
			Lenses:         []string{"review-risk"},
			RecordedLenses: map[string]LensResult{},
		}
		p, err := saveGentleAISession(repo, sess)
		if err != nil {
			t.Fatalf("saveGentleAISession(%s): %v", validID, err)
		}
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 perms on %s, got mode=%v err=%v", p, info.Mode().Perm(), err)
		}
		loaded, _, err := loadGentleAISession(repo, validID)
		if err != nil || loaded.LineageID != validID {
			t.Fatalf("loadGentleAISession(%s): %+v err=%v", validID, loaded, err)
		}
	}
}

func TestGentleAIMockLifecycleAndNativePassthrough(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	gitExec(t, repo, "checkout", "-b", "feat/mock")
	_ = os.WriteFile(filepath.Join(repo, "auth.go"), []byte("package main\nfunc Auth() {}\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "feat: auth")

	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "invocations.log")
	mockBin := writeFullMockGentleAI(t, binDir, logFile)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)

	// 1. Mode status & set
	m, err := gentleAIResolveMode(mockBin, repo)
	if err != nil || m.Mode != "on" || m.Source != "default" {
		t.Fatalf("unexpected mode status: %+v err=%v", m, err)
	}
	m, err = gentleAISetMode(mockBin, repo, "repo", "off")
	if err != nil || m.Mode != "off" || m.Source != "repo" {
		t.Fatalf("unexpected setMode repo off: %+v err=%v", m, err)
	}
	// Assess when mode is off returns passive without calling review assess
	aOff, err := gentleAIAssess(mockBin, AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil || aOff.RDDMode != "off" || aOff.Tier != "passive" || aOff.ReviewDue || aOff.Backend != BackendGentleAI {
		t.Fatalf("expected passive off assessment, got %+v err=%v", aOff, err)
	}

	// Re-enable mode
	if _, err := gentleAISetMode(mockBin, repo, "repo", "on"); err != nil {
		t.Fatal(err)
	}

	// 2. Assess high risk
	a, err := gentleAIAssess(mockBin, AssessOptions{Cwd: repo, CommittedOnly: true})
	if err != nil {
		t.Fatalf("gentleAIAssess failed: %v", err)
	}
	if a.Backend != BackendGentleAI || a.Tier != "high_risk" || !a.ReviewDue || a.ReviewDueReason != "high_risk" || a.AuthoredLines != 2 {
		t.Fatalf("unexpected high-risk assessment: %+v", a)
	}
	if len(a.RecommendedLenses) == 0 || len(a.MatchedRiskItems) == 0 {
		t.Fatalf("expected recommended lenses and matched risk items, got %+v", a)
	}

	// 3. Freeze
	rec, err := gentleAIFreeze(mockBin, repo, a.BaseRef, true, []string{"review-risk", "review-reliability"}, "auth change", 0, "")
	if err != nil {
		t.Fatalf("gentleAIFreeze failed: %v", err)
	}
	if rec.Backend != BackendGentleAI || rec.Status != "frozen" || rec.LineageID != "review-1122334455667788" {
		t.Fatalf("unexpected freeze receipt: %+v", rec)
	}

	// 4. RecordLens: intermediate compact-v2 + final native gentle-ai JSON -> approved
	riskCompact := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Checked auth.go:1-2; no hardcoded secrets."]}]}}`)
	rec, err = gentleAIRecordLens(mockBin, repo, rec.LineageID, "review-risk", riskCompact)
	if err != nil || rec.Status != "frozen" {
		t.Fatalf("expected frozen after first lens, got %+v err=%v", rec, err)
	}

	// Native gentle-ai reviewer JSON passthrough on second lens
	nativeRel := []byte(`{"evidence":["Verified auth.go:2 behavior and tests."],"findings":[],"inspection":{"paths":["auth.go"],"status":"completed"}}`)
	rec, err = gentleAIRecordLens(mockBin, repo, rec.LineageID, "review-reliability", nativeRel)
	if err != nil || rec.Status != "approved" {
		t.Fatalf("expected approved after final lens, got %+v err=%v", rec, err)
	}

	// 5. Status before ack
	st, err := gentleAIStatus(mockBin, repo, rec.LineageID)
	if err != nil || st.Backend != BackendGentleAI || st.LatestReceipt == nil || st.LatestReceipt.Status != "approved" {
		t.Fatalf("unexpected status before ack: %+v err=%v", st, err)
	}

	// 6. Acknowledge
	acked, err := gentleAIAcknowledge(mockBin, repo, rec.LineageID)
	if err != nil || acked.Status != "acknowledged" {
		t.Fatalf("expected acknowledged, got %+v err=%v", acked, err)
	}

	// Re-ack must fail
	if _, err := gentleAIAcknowledge(mockBin, repo, rec.LineageID); err == nil {
		t.Fatal("expected re-ack to fail")
	}

	// Verify revision & repository-context from start were passed consistently across capture-result calls
	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, "capture-result") || !strings.Contains(logStr, "--expected-revision rev-init-001") {
		t.Fatalf("expected capture-result to reuse start revision rev-init-001, log:\n%s", logStr)
	}

	// 7. Correction required flow on a second mock lineage
	t.Setenv("MOCK_CLOSURE_STATE", "correction_required")
	rec2, err := gentleAIFreeze(mockBin, repo, a.BaseRef, true, []string{"review-risk"}, "re-check", 0, "")
	if err != nil {
		t.Fatalf("second freeze failed: %v", err)
	}
	critCompact := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"auth.go:2","severity":"CRITICAL","claim":"Auth check is empty","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["changed-hunk:auth.go:2"]}],"evidence":["Inspected auth.go:2"]}]}}`)
	rec2, err = gentleAIRecordLens(mockBin, repo, rec2.LineageID, "review-risk", critCompact)
	if err != nil || rec2.Status != "correction_required" {
		t.Fatalf("expected correction_required, got %+v err=%v", rec2, err)
	}
	if _, err := gentleAIAcknowledge(mockBin, repo, rec2.LineageID); err == nil {
		t.Fatal("expected acknowledge on correction_required to fail")
	}
}

func writeFullMockGentleAI(t *testing.T, dir, logFile string) string {
	t.Helper()
	stateFile := filepath.Join(dir, "mock-mode")
	_ = os.WriteFile(stateFile, []byte("on:default"), 0o600)

	p := filepath.Join(dir, "gentle-ai")
	script := `#!/bin/sh
set -eu
LOG=` + shellSingleQuote(logFile) + `
MODE_FILE=` + shellSingleQuote(stateFile) + `
printf '%s\n' "$*" >> "$LOG"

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
    printf '%s\n' '{"schema":"gentle-ai.review-assessment/v1","risk":"high","review_due":true,"review_due_reason":"high_risk","changed_paths":["auth.go"],"changed_lines":2,"reasons":[{"code":"security_path","path":"auth.go","detail":"security sensitive file auth.go"}],"candidate":{"kind":"committed","base_ref":"HEAD~1","consumed":false,"target_identity":"target-auth-001"}}'
    ;;
  status)
    printf '%s\n' '{"action":"proceed","next_transition":{"action":"review.start","reason_code":"ready","execute":{"arguments":{"target":"target-auth-001","target-evidence":"ev-001","projection":"committed_range","base-ref":"HEAD~1","lineage":"review-1122334455667788"}}}}'
    ;;
  start)
    lenses=""
    while [ $# -gt 0 ]; do
      case "$1" in
        --lenses) lenses="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    if [ "$lenses" = "risk" ]; then
      printf '%s\n' '{"schema":"gentle-ai.review-start/v4","lineage_id":"review-aabbccddeeff0011","selected_lenses":["risk"],"artifact_subjects":[{"lens":"risk","selected_order":1,"subject_hash":"sub-risk-1"}],"changed_path_manifest":["auth.go"],"repository_context":{"handle":"rctx2:repo","revision":"rev-init-002","target_identity":"target-auth-001"}}'
    else
      printf '%s\n' '{"schema":"gentle-ai.review-start/v4","lineage_id":"review-1122334455667788","selected_lenses":["risk","reliability"],"artifact_subjects":[{"lens":"risk","selected_order":1,"subject_hash":"sub-risk-1"},{"lens":"reliability","selected_order":2,"subject_hash":"sub-rel-2"}],"changed_path_manifest":["auth.go"],"repository_context":{"handle":"rctx2:repo","revision":"rev-init-001","target_identity":"target-auth-001"}}'
    fi
    ;;
  capture-result)
    stdin_payload=$(cat)
    if [ -z "$stdin_payload" ]; then
      echo "empty stdin" >&2
      exit 1
    fi
    lens=""
    lineage=""
    while [ $# -gt 0 ]; do
      case "$1" in
        --lens) lens="$2"; shift 2 ;;
        --lineage) lineage="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    closure="${MOCK_CLOSURE_STATE:-approved}"
    if [ "$lineage" = "review-1122334455667788" ] && [ "$lens" = "risk" ]; then
      printf '%s\n' '{"schema":"gentle-ai.review-result-artifact/v2","lens":"risk","recorded":true}'
    elif [ "$closure" = "approved" ]; then
      printf '%s\n' '{"schema":"gentle-ai.review-last-event-closure/v1","state":"approved","acknowledgement":{"arguments":{"target":"target-auth-001","expected-revision":"rev-final-001","token":"tok-ack-999"}}}'
    else
      printf '%s\n' '{"schema":"gentle-ai.review-last-event-closure/v1","state":"correction_required"}'
    fi
    ;;
  acknowledge-approved)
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

func findRealGentleAIBinary(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("gentle-ai"); err == nil {
		return p
	}
	fallback := "/Users/xrigelv2/go/bin/gentle-ai"
	if info, err := os.Stat(fallback); err == nil && !info.IsDir() {
		return fallback
	}
	t.Skip("gentle-ai binary not installed; skipping real E2E test")
	return ""
}

func TestGentleAIBidirectionalE2E(t *testing.T) {
	bin := findRealGentleAIBinary(t)
	clearProbeCacheForTest()

	// Isolate HOME and GENTLE_ODD_STATE_DIR outside the git repo t.TempDir()
	isoHome := t.TempDir()
	isoState := t.TempDir()
	t.Setenv("HOME", isoHome)
	t.Setenv("GENTLE_ODD_STATE_DIR", isoState)
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", bin)

	// --- Direction 1: gentle-odd -> gentle-ai ---
	repo1 := t.TempDir()
	gitExec(t, repo1, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo1, "README.md"), []byte("# demo\n"), 0o644)
	gitExec(t, repo1, "add", ".")
	gitExec(t, repo1, "commit", "-m", "chore: init")

	gitExec(t, repo1, "checkout", "-b", "feat/e2e-dir1")
	_ = os.WriteFile(filepath.Join(repo1, "auth.go"), []byte("package main\n\nfunc VerifyToken(tok string) bool {\n\treturn tok != \"\"\n}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo1, "auth_test.go"), []byte("package main\n\nimport \"testing\"\n\nfunc TestVerifyToken(t *testing.T) {\n\tif !VerifyToken(\"x\") {\n\t\tt.Fatal(\"fail\")\n\t}\n}\n"), 0o644)
	gitExec(t, repo1, "add", ".")
	gitExec(t, repo1, "commit", "-m", "feat(auth): add token check")

	// Untracked file alongside committed range tests intended_untracked_selection_required path!
	_ = os.MkdirAll(filepath.Join(repo1, "odd"), 0o755)
	_ = os.WriteFile(filepath.Join(repo1, "odd", "notes.md"), []byte("scratch note\n"), 0o644)

	// Test real gentle-ai mode status / setMode / off-assess / status
	mode0, err := gentleAIResolveMode(bin, repo1)
	if err != nil || mode0.Mode != "on" {
		t.Fatalf("Dir1 gentleAIResolveMode failed: %+v err=%v", mode0, err)
	}
	modeOff, err := gentleAISetMode(bin, repo1, "repo", "off")
	if err != nil || modeOff.Mode != "off" || modeOff.Source != "repo" {
		t.Fatalf("Dir1 gentleAISetMode(repo, off) failed: %+v err=%v", modeOff, err)
	}
	assessOff, err := gentleAIAssess(bin, AssessOptions{Cwd: repo1, CommittedOnly: true})
	if err != nil || assessOff.RDDMode != "off" || assessOff.Tier != "passive" || assessOff.ReviewDue {
		t.Fatalf("Dir1 expected off assessment, got %+v err=%v", assessOff, err)
	}
	modeOn, err := gentleAISetMode(bin, repo1, "repo", "on")
	if err != nil || modeOn.Mode != "on" {
		t.Fatalf("Dir1 gentleAISetMode(repo, on) failed: %+v err=%v", modeOn, err)
	}

	assess1, err := gentleAIAssess(bin, AssessOptions{Cwd: repo1, CommittedOnly: true})
	if err != nil {
		t.Fatalf("Dir1 gentleAIAssess failed: %v", err)
	}
	if !assess1.ReviewDue || assess1.Backend != BackendGentleAI {
		t.Fatalf("Dir1 expected ReviewDue=true and Backend=gentle-ai, got %+v", assess1)
	}

	rec1, err := gentleAIFreeze(bin, repo1, assess1.BaseRef, true, []string{"review-risk", "review-reliability"}, "E2E high-risk auth change", 0, "")
	if err != nil {
		t.Fatalf("Dir1 gentleAIFreeze failed: %v", err)
	}
	if rec1.Status != "frozen" || rec1.Backend != BackendGentleAI {
		t.Fatalf("Dir1 expected frozen receipt, got %+v", rec1)
	}

	riskPayload := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected auth.go:1-5; token validation checks non-empty token without hardcoded secrets."]}]}}`)
	rec1, err = gentleAIRecordLens(bin, repo1, rec1.LineageID, "review-risk", riskPayload)
	if err != nil {
		t.Fatalf("Dir1 gentleAIRecordLens(review-risk) failed: %v", err)
	}
	if rec1.Status != "frozen" {
		t.Fatalf("Dir1 expected frozen after 1/2 lenses, got %+v", rec1)
	}

	relPayload := []byte(`{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected auth_test.go:1-9; unit test covers VerifyToken positive case."]}]}}`)
	rec1, err = gentleAIRecordLens(bin, repo1, rec1.LineageID, "review-reliability", relPayload)
	if err != nil {
		t.Fatalf("Dir1 gentleAIRecordLens(review-reliability) failed: %v", err)
	}
	if rec1.Status != "approved" {
		t.Fatalf("Dir1 expected approved after 2/2 lenses, got %+v", rec1)
	}

	acked1, err := gentleAIAcknowledge(bin, repo1, rec1.LineageID)
	if err != nil {
		t.Fatalf("Dir1 gentleAIAcknowledge failed: %v", err)
	}
	if acked1.Status != "acknowledged" {
		t.Fatalf("Dir1 expected acknowledged, got %+v", acked1)
	}

	st1, err := gentleAIStatus(bin, repo1, rec1.LineageID)
	if err != nil || st1.Backend != BackendGentleAI || st1.LatestReceipt == nil || st1.LatestReceipt.Status != "acknowledged" {
		t.Fatalf("Dir1 gentleAIStatus failed: %+v err=%v", st1, err)
	}

	// Adapter assess with untracked odd/notes.md still present must see already_reviewed
	assess1After, err := gentleAIAssess(bin, AssessOptions{Cwd: repo1, CommittedOnly: true})
	if err != nil {
		t.Fatalf("Dir1 post-ack gentleAIAssess failed: %v", err)
	}
	if assess1After.ReviewDue || assess1After.ReviewDueReason != "already_reviewed" {
		t.Fatalf("Dir1 expected post-ack ReviewDue=false & already_reviewed, got %+v", assess1After)
	}

	// Remove untracked scratch file so raw gentle-ai review assess runs cleanly without untracked declaration flags
	if err := os.Remove(filepath.Join(repo1, "odd", "notes.md")); err != nil {
		t.Fatal(err)
	}

	// Raw gentle-ai review assess must now report candidate.consumed == true && review_due == false && review_due_reason == "already_reviewed"
	rawCmd := exec.Command(bin, "review", "assess", "--cwd", repo1, "--base-ref", "HEAD~1", "--committed-only", "--json")
	var rawOut, rawErr bytes.Buffer
	rawCmd.Stdout = &rawOut
	rawCmd.Stderr = &rawErr
	if err := rawCmd.Run(); err != nil {
		t.Fatalf("Dir1 raw gentle-ai review assess failed: %v\nstdout:%s\nstderr:%s", err, rawOut.String(), rawErr.String())
	}
	var rawAssess struct {
		ReviewDue       bool   `json:"review_due"`
		ReviewDueReason string `json:"review_due_reason"`
		Candidate       struct {
			Consumed bool `json:"consumed"`
		} `json:"candidate"`
	}
	if err := json.Unmarshal(rawOut.Bytes(), &rawAssess); err != nil {
		t.Fatalf("Dir1 parse raw assess: %v\n%s", err, rawOut.String())
	}
	if !rawAssess.Candidate.Consumed || rawAssess.ReviewDue || rawAssess.ReviewDueReason != "already_reviewed" {
		t.Fatalf("Dir1 expected raw gentle-ai assess consumed=true, review_due=false, already_reviewed, got: %s", rawOut.String())
	}

	// Test real gentle-ai correction_required flow with translated foreign finding ID prefix (R2-001 on review-risk)
	_ = os.WriteFile(filepath.Join(repo1, "auth_v2.go"), []byte("package main\nfunc AdminBypass() bool { return true }\n"), 0o644)
	gitExec(t, repo1, "add", "auth_v2.go")
	gitExec(t, repo1, "commit", "-m", "feat(auth): add admin bypass")
	recCorr, err := gentleAIFreeze(bin, repo1, "HEAD~1", true, []string{"review-risk"}, "E2E finding translation check", 0, "")
	if err != nil {
		t.Fatalf("Dir1 correction freeze failed: %v", err)
	}
	critForeignID := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R2-001","lens":"review-risk","location":"auth_v2.go:2","severity":"CRITICAL","claim":"AdminBypass returns true unconditionally","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["changed-hunk:auth_v2.go"]}],"evidence":["Inspected auth_v2.go:1-2 directly."]}]}}`)
	recCorr, err = gentleAIRecordLens(bin, repo1, recCorr.LineageID, "review-risk", critForeignID)
	if err != nil {
		t.Fatalf("Dir1 gentleAIRecordLens(correction_required) failed: %v", err)
	}
	if recCorr.Status != "correction_required" {
		t.Fatalf("Dir1 expected correction_required, got %+v", recCorr)
	}

	// Test real gentle-ai non-blocking WARNING finding with bare <path>:<line[-end]> proof_refs -> approved + ack
	_ = os.WriteFile(filepath.Join(repo1, "auth_v3.go"), []byte("package main\nfunc CheckSession(id string) bool { return len(id) > 0 }\n"), 0o644)
	gitExec(t, repo1, "add", "auth_v3.go")
	gitExec(t, repo1, "commit", "-m", "feat(auth): add session check")
	recWarn, err := gentleAIFreeze(bin, repo1, "HEAD~1", true, []string{"review-risk"}, "E2E bare proof_refs warning check", 0, "")
	if err != nil {
		t.Fatalf("Dir1 warning freeze failed: %v", err)
	}
	warnBareProof := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"auth_v3.go:2","severity":"WARNING","claim":"CheckSession accepts any non-empty session identifier without length or format bounds","evidence_class":"inferential","causal_disposition":"introduced","proof_refs":["auth_v3.go:2","auth_v3.go:1-2"]}],"evidence":["Inspected auth_v3.go:1-2 directly."]}]}}`)
	recWarn, err = gentleAIRecordLens(bin, repo1, recWarn.LineageID, "review-risk", warnBareProof)
	if err != nil {
		t.Fatalf("Dir1 gentleAIRecordLens(WARNING with bare proof_refs) failed: %v", err)
	}
	if recWarn.Status != "approved" {
		t.Fatalf("Dir1 expected approved for non-blocking WARNING with bare proof_refs, got %+v", recWarn)
	}
	ackedWarn, err := gentleAIAcknowledge(bin, repo1, recWarn.LineageID)
	if err != nil || ackedWarn.Status != "acknowledged" {
		t.Fatalf("Dir1 expected acknowledged after non-blocking WARNING, got %+v err=%v", ackedWarn, err)
	}

	// --- Direction 2: gentle-ai (Pi / gentle-shell) -> gentle-odd ---
	repo2 := t.TempDir()
	gitExec(t, repo2, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo2, "README.md"), []byte("# demo2\n"), 0o644)
	gitExec(t, repo2, "add", ".")
	gitExec(t, repo2, "commit", "-m", "chore: init")

	gitExec(t, repo2, "checkout", "-b", "feat/e2e-dir2")
	_ = os.WriteFile(filepath.Join(repo2, "security.go"), []byte("package main\n\nfunc Guard() bool { return true }\n"), 0o644)
	gitExec(t, repo2, "add", ".")
	gitExec(t, repo2, "commit", "-m", "feat(security): add guard")

	// Drive raw gentle-ai CLI end-to-end (simulating Pi / gentle-shell)
	statusRaw := runRawGentleAI(t, bin, nil, "review", "status", "--cwd", repo2, "--base-ref", "HEAD~1", "--committed-only", "--contract", "gentle-ai.review-integration/v2", "--next-transition")
	var statusResp gentleAIStatusResponse
	if err := json.Unmarshal(statusRaw, &statusResp); err != nil {
		t.Fatalf("Dir2 parse status: %v\n%s", err, string(statusRaw))
	}
	argsMap := statusResp.NextTransition.Execute.Arguments
	startRaw := runRawGentleAI(t, bin, nil,
		"review", "start",
		"--cwd", repo2,
		"--contract", "gentle-ai.review-integration/v2",
		"--target", argsMap["target"],
		"--target-evidence", argsMap["target-evidence"],
		"--projection", argsMap["projection"],
		"--base-ref", argsMap["base-ref"],
		"--committed-only",
		"--lineage", argsMap["lineage"],
		"--lenses", "risk",
		"--lenses-reason", "Pi security review",
		"--consent", "granted",
	)
	var startResp gentleAIStartResponse
	if err := json.Unmarshal(startRaw, &startResp); err != nil {
		t.Fatalf("Dir2 parse start: %v\n%s", err, string(startRaw))
	}
	if len(startResp.ArtifactSubjects) == 0 {
		t.Fatalf("Dir2 expected artifact_subjects in start response: %s", string(startRaw))
	}
	subj := startResp.ArtifactSubjects[0]
	nativePayload := []byte(`{"evidence":["Inspected security.go:1-3 directly; Guard returns true without credential exposure."],"findings":[],"inspection":{"paths":["security.go"],"status":"completed"}}`)
	captureRaw := runRawGentleAI(t, bin, nativePayload,
		"review", "capture-result",
		"--cwd", repo2,
		"--lineage", startResp.LineageID,
		"--target", startResp.RepositoryContext.TargetIdentity,
		"--expected-revision", startResp.RepositoryContext.Revision,
		"--repository-context", startResp.RepositoryContext.Handle,
		"--lens", subj.Lens,
		"--order", itoa(subj.SelectedOrder),
		"--subject-hash", subj.SubjectHash,
		"--input", "-",
	)
	var closureResp gentleAICaptureResponse
	if err := json.Unmarshal(captureRaw, &closureResp); err != nil {
		t.Fatalf("Dir2 parse capture-result: %v\n%s", err, string(captureRaw))
	}
	if closureResp.State != "approved" || closureResp.Acknowledgement == nil {
		t.Fatalf("Dir2 expected approved with acknowledgement args, got: %s", string(captureRaw))
	}
	ackArgs := closureResp.Acknowledgement.Arguments
	_ = runRawGentleAI(t, bin, nil,
		"review", "acknowledge-approved",
		"--cwd", repo2,
		"--lineage", startResp.LineageID,
		"--target", ackArgs["target"],
		"--expected-revision", ackArgs["expected-revision"],
		"--token", ackArgs["token"],
	)

	// Now gentle-odd gentleAIAssess must immediately recognize the candidate as already_reviewed!
	assess2, err := gentleAIAssess(bin, AssessOptions{Cwd: repo2, CommittedOnly: true})
	if err != nil {
		t.Fatalf("Dir2 gentleAIAssess failed: %v", err)
	}
	if assess2.ReviewDue || assess2.ReviewDueReason != "already_reviewed" {
		t.Fatalf("Dir2 expected ReviewDue=false and ReviewDueReason=already_reviewed, got %+v", assess2)
	}
}

func TestGentleAIStrictAckValidation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	binDir := t.TempDir()
	mockAckBin := filepath.Join(binDir, "gentle-ai-ack")
	script := `#!/bin/sh
if [ -z "${MOCK_ACK_JSON:-}" ]; then
  printf '{}\n'
else
  printf '%s\n' "$MOCK_ACK_JSON"
fi
`
	if err := os.WriteFile(mockAckBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	writeApprovedSession := func(lineageID string) {
		sess := &gentleAISession{
			LineageID:           lineageID,
			TargetIdentity:      "target-1",
			Status:              "approved",
			CreatedAt:           "2026-12-10T15:00:00Z",
			Lenses:              []string{"review-risk"},
			RecordedLenses:      map[string]LensResult{},
			AckTarget:           "target-1",
			AckExpectedRevision: "rev-1",
			AckToken:            "tok-1",
		}
		if _, err := saveGentleAISession(repo, sess); err != nil {
			t.Fatal(err)
		}
	}

	// Wrong action even with authority=burned must fail
	writeApprovedSession("review-1111111111111111")
	t.Setenv("MOCK_ACK_JSON", `{"action":"rejected","authority":"burned"}`)
	if _, err := gentleAIAcknowledge(mockAckBin, repo, "review-1111111111111111"); err == nil {
		t.Fatal("expected ack with action=rejected and authority=burned to fail")
	}

	// Wrong authority (non-empty and not burned) even with action=acknowledged must fail
	writeApprovedSession("review-2222222222222222")
	t.Setenv("MOCK_ACK_JSON", `{"action":"acknowledged","authority":"active"}`)
	if _, err := gentleAIAcknowledge(mockAckBin, repo, "review-2222222222222222"); err == nil {
		t.Fatal("expected ack with action=acknowledged and authority=active to fail")
	}

	// action=acknowledged with empty authority is accepted
	writeApprovedSession("review-3333333333333333")
	t.Setenv("MOCK_ACK_JSON", `{"action":"acknowledged","authority":""}`)
	if rec, err := gentleAIAcknowledge(mockAckBin, repo, "review-3333333333333333"); err != nil || rec.Status != "acknowledged" {
		t.Fatalf("expected ack with action=acknowledged and empty authority to succeed, got %+v err=%v", rec, err)
	}

	// action=acknowledged with authority=burned is accepted
	writeApprovedSession("review-4444444444444444")
	t.Setenv("MOCK_ACK_JSON", `{"action":"acknowledged","authority":"burned"}`)
	if rec, err := gentleAIAcknowledge(mockAckBin, repo, "review-4444444444444444"); err != nil || rec.Status != "acknowledged" {
		t.Fatalf("expected ack with action=acknowledged and authority=burned to succeed, got %+v err=%v", rec, err)
	}
}

func TestGentleAIUntrackedRequiresCommittedOnly(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "untracked.log")
	mockBin := filepath.Join(binDir, "gentle-ai-untracked")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> ` + shellSingleQuote(logFile) + `
sub="${1:-}"
action="${2:-}"
case "$sub:$action" in
  review:mode)
    printf '{"status":{"effective":"on","source":"default"}}\n'
    ;;
  review:assess)
    for a in "$@"; do
      if [ "$a" = "--untracked-scope" ]; then
        printf '{"schema":"gentle-ai.review-assessment/v1","risk":"low","review_due":false,"review_due_reason":"low","changed_paths":[],"changed_lines":0,"reasons":[],"candidate":{"kind":"committed","consumed":false,"target_identity":"t1"}}\n'
        exit 0
      fi
    done
    echo "error: intended_untracked_selection_required: untracked files require an explicit declaration" >&2
    exit 1
    ;;
  review:status)
    for a in "$@"; do
      if [ "$a" = "--untracked-scope" ]; then
        printf '{"action":"proceed","next_transition":{"action":"review.start","reason_code":"ready","execute":{"arguments":{"target":"t1","target-evidence":"ev1","projection":"committed_range","base-ref":"HEAD","lineage":"review-1122334455667788"}}}}\n'
        exit 0
      fi
    done
    printf '{"action":"stop","eligible_untracked_inventory":"inv-abc123","next_transition":{"action":"stop","reason_code":"intended_untracked_selection_required","eligible_untracked_inventory":"inv-abc123"}}\n'
    ;;
  review:start)
    printf '{"schema":"gentle-ai.review-start/v4","lineage_id":"review-1122334455667788","selected_lenses":["risk"],"artifact_subjects":[{"lens":"risk","selected_order":1,"subject_hash":"sub-1"}],"changed_path_manifest":[],"repository_context":{"handle":"rctx","revision":"rev1","target_identity":"t1"}}\n'
    ;;
  *)
    exit 1
    ;;
esac
`
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// committedOnly=false must NOT silently exclude untracked files
	_, err := gentleAIAssess(mockBin, AssessOptions{Cwd: repo, CommittedOnly: false})
	if err == nil || !strings.Contains(err.Error(), "--committed-only") {
		t.Fatalf("expected gentleAIAssess(CommittedOnly=false) to reject untracked auto-exclusion with --committed-only hint, got %v", err)
	}
	_, err = gentleAIFreeze(mockBin, repo, "", false, []string{"review-risk"}, "test untracked", 0, "")
	if err == nil || !strings.Contains(err.Error(), "--committed-only") {
		t.Fatalf("expected gentleAIFreeze(committedOnly=false) to reject untracked auto-exclusion with --committed-only hint, got %v", err)
	}
	logRaw, _ := os.ReadFile(logFile)
	if strings.Contains(string(logRaw), "--untracked-scope") {
		t.Fatalf("expected no --untracked-scope exclude call when committedOnly=false, log:\n%s", string(logRaw))
	}

	// committedOnly=true still auto-excludes untracked files as expected
	if _, err := gentleAIAssess(mockBin, AssessOptions{Cwd: repo, CommittedOnly: true}); err != nil {
		t.Fatalf("expected gentleAIAssess(CommittedOnly=true) to auto-exclude untracked files, got %v", err)
	}
	if _, err := gentleAIFreeze(mockBin, repo, "", true, []string{"review-risk"}, "test untracked committed", 0, ""); err != nil {
		t.Fatalf("expected gentleAIFreeze(committedOnly=true) to auto-exclude untracked files, got %v", err)
	}
}

func TestGentleAISessionFilenameMismatchIgnored(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	sdir, err := gentleAISessionsDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Valid matching session
	matching := &gentleAISession{
		LineageID:      "review-1111111111111111",
		Status:         "frozen",
		CreatedAt:      "2026-12-10T15:00:00Z",
		Lenses:         []string{"review-risk"},
		RecordedLenses: map[string]LensResult{},
	}
	if _, err := saveGentleAISession(repo, matching); err != nil {
		t.Fatal(err)
	}

	// Mismatched file: filename stem != JSON lineage_id
	mismatched := &gentleAISession{
		LineageID:      "review-2222222222222222",
		Status:         "acknowledged",
		CreatedAt:      "2026-12-10T16:00:00Z",
		Lenses:         []string{"review-risk"},
		RecordedLenses: map[string]LensResult{},
	}
	raw, _ := json.Marshal(mismatched)
	if err := os.WriteFile(filepath.Join(sdir, "review-9999999999999999.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	sessions := loadAllGentleAISessions(repo)
	if len(sessions) != 1 || sessions[0].LineageID != "review-1111111111111111" {
		t.Fatalf("expected only matching session to be admitted, got %+v", sessions)
	}
}

func TestBaseRefOptionInjectionRejected(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	clearProbeCacheForTest()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	if _, err := SetBackend(repo, "repo", BackendNative); err != nil {
		t.Fatal(err)
	}

	badRefs := []string{"-n", "--output=/tmp/pwn", " --exec=sh"}
	for _, ref := range badRefs {
		if _, err := Assess(AssessOptions{Cwd: repo, BaseRef: ref}); err == nil {
			t.Errorf("expected native Assess to reject baseRef %q", ref)
		}
		if _, _, _, _, _, err := computeCandidateSnapshot(repo, ref, false); err == nil {
			t.Errorf("expected computeCandidateSnapshot to reject baseRef %q", ref)
		}
		if _, err := Freeze(repo, ref, false, []string{"review-risk"}, "test"); err == nil {
			t.Errorf("expected Freeze to reject baseRef %q", ref)
		}
	}

	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "baseref.log")
	mockBin := writeFullMockGentleAI(t, binDir, logFile)
	for _, ref := range badRefs {
		if _, err := gentleAIAssess(mockBin, AssessOptions{Cwd: repo, BaseRef: ref}); err == nil {
			t.Errorf("expected gentleAIAssess to reject baseRef %q", ref)
		}
		if _, err := gentleAIFreeze(mockBin, repo, ref, false, []string{"review-risk"}, "test", 0, ""); err == nil {
			t.Errorf("expected gentleAIFreeze to reject baseRef %q", ref)
		}
	}
}

func TestGentleAIResolveModeBoundedTimeout(t *testing.T) {
	if gentleAIModeTimeout != 5*time.Second {
		t.Fatalf("expected gentleAIModeTimeout to default to 5s, got %s", gentleAIModeTimeout)
	}

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")

	binDir := t.TempDir()
	hangBin := filepath.Join(binDir, "gentle-ai-hang")
	// Trailing command prevents /bin/sh from exec-optimizing away the forked sleep child.
	if err := os.WriteFile(hangBin, []byte("#!/bin/sh\nsleep 2; echo done\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	prev := gentleAIModeTimeout
	gentleAIModeTimeout = 80 * time.Millisecond
	t.Cleanup(func() { gentleAIModeTimeout = prev })

	start := time.Now()
	_, err := gentleAIResolveMode(hangBin, repo)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected gentleAIResolveMode to time out, got %v", err)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("expected bounded timeout under 1.5s, took %s", elapsed)
	}
}

func TestProbeBinaryCapabilitiesBoundedTimeout(t *testing.T) {
	if gentleAIProbeTimout != 5*time.Second {
		t.Fatalf("expected gentleAIProbeTimout to default to 5s, got %s", gentleAIProbeTimout)
	}

	binDir := t.TempDir()
	hangBin := filepath.Join(binDir, "gentle-ai-probe-hang")
	// Trailing command prevents /bin/sh from exec-optimizing away the forked sleep child.
	if err := os.WriteFile(hangBin, []byte("#!/bin/sh\nsleep 2; echo done\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	prev := gentleAIProbeTimout
	gentleAIProbeTimout = 80 * time.Millisecond
	t.Cleanup(func() { gentleAIProbeTimout = prev })

	start := time.Now()
	res, cacheable := probeBinaryCapabilities(hangBin)
	elapsed := time.Since(start)
	if res.Available || cacheable || !strings.Contains(res.Reason, "timed out") {
		t.Fatalf("expected probeBinaryCapabilities timeout result, got %+v cacheable=%v", res, cacheable)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("expected bounded probe timeout under 1.5s, took %s", elapsed)
	}
}

func TestGentleAIAssessEscalateForcesHighRiskEvenWhenConsumed(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	binDir := t.TempDir()
	mockBin := filepath.Join(binDir, "gentle-ai-consumed")
	script := `#!/bin/sh
set -eu
sub="${1:-}"
action="${2:-}"
case "$sub:$action" in
  review:mode)
    printf '{"status":{"effective":"on","source":"default"}}\n'
    ;;
  review:assess)
    printf '{"schema":"gentle-ai.review-assessment/v1","risk":"low","review_due":false,"review_due_reason":"already_reviewed","changed_paths":["README.md"],"changed_lines":1,"reasons":[],"candidate":{"kind":"committed","base_ref":"HEAD~1","consumed":true,"target_identity":"target-readme"}}\n'
    ;;
  *)
    exit 1
    ;;
esac
`
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	a, err := gentleAIAssess(mockBin, AssessOptions{
		Cwd:            repo,
		CommittedOnly:  true,
		EscalateItem:   2,
		EscalateReason: "manual security escalation",
	})
	if err != nil {
		t.Fatalf("gentleAIAssess failed: %v", err)
	}
	if !a.ReviewDue || a.Tier != "high_risk" || a.ReviewDueReason != "high_risk" {
		t.Fatalf("expected EscalateItem=2 to force ReviewDue=true, Tier=high_risk, ReviewDueReason=high_risk, got %+v", a)
	}
	if len(a.RecommendedLenses) == 0 {
		t.Fatalf("expected non-empty RecommendedLenses on escalation, got %+v", a)
	}
	hasRiskLens := false
	for _, l := range a.RecommendedLenses {
		if l == "review-risk" {
			hasRiskLens = true
			break
		}
	}
	if !hasRiskLens {
		t.Fatalf("expected review-risk in RecommendedLenses, got %v", a.RecommendedLenses)
	}
	wantEsc := "item 2 (escalated: manual security escalation)"
	if !strings.Contains(a.LensesReason, wantEsc) {
		t.Fatalf("expected LensesReason to contain %q, got %q", wantEsc, a.LensesReason)
	}
	foundMatched := false
	for _, m := range a.MatchedRiskItems {
		if m == wantEsc {
			foundMatched = true
			break
		}
	}
	if !foundMatched {
		t.Fatalf("expected MatchedRiskItems to contain %q, got %v", wantEsc, a.MatchedRiskItems)
	}
}

func TestGentleAIRecordLensConcurrentRaceAndClosurePreservation(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	const lineageID = "review-1122334455667788"
	sess := &gentleAISession{
		LineageID:         lineageID,
		TargetIdentity:    "target-1",
		RepositoryContext: "rctx:1",
		Revision:          "rev-1",
		HeadSHA:           "abc123",
		Lenses:            []string{"review-risk", "review-reliability"},
		LensesReason:      "concurrency check",
		ChangedPaths:      []string{"app.go"},
		Subjects: []gentleAIArtifactSubject{
			{Lens: "risk", SelectedOrder: 1, SubjectHash: "sub-risk"},
			{Lens: "reliability", SelectedOrder: 2, SubjectHash: "sub-rel"},
		},
		RecordedLenses: map[string]LensResult{},
		Status:         "frozen",
		CreatedAt:      "2026-12-10T15:00:00Z",
	}
	if _, err := saveGentleAISession(repo, sess); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	mockBin := filepath.Join(binDir, "gentle-ai-race")
	// risk sleeps longer and returns non-closure frozen state;
	// reliability finishes quickly and returns closure approved + acknowledgement token.
	script := `#!/bin/sh
set -eu
cat >/dev/null
lens=""
while [ $# -gt 0 ]; do
  case "$1" in
    --lens) lens="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ "$lens" = "risk" ]; then
  sleep 0.15
  printf '{"schema":"gentle-ai.review-result-artifact/v2","lens":"risk","state":"frozen","recorded":true}\n'
elif [ "$lens" = "reliability" ]; then
  sleep 0.02
  printf '{"schema":"gentle-ai.review-last-event-closure/v1","state":"approved","acknowledgement":{"arguments":{"target":"target-1","expected-revision":"rev-final","token":"tok-closure-xyz"}}}\n'
else
  exit 1
fi
`
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	riskPayload := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["Inspected app.go:1; no secrets."]}]}}`)
	relPayload := []byte(`{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected app.go:1; deterministic."]}]}}`)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = gentleAIRecordLens(mockBin, repo, lineageID, "review-risk", riskPayload)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = gentleAIRecordLens(mockBin, repo, lineageID, "review-reliability", relPayload)
	}()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d failed: %v", i, err)
		}
	}

	got, _, err := loadGentleAISession(repo, lineageID)
	if err != nil {
		t.Fatalf("loadGentleAISession failed: %v", err)
	}
	if len(got.RecordedLenses) != 2 {
		t.Fatalf("expected both lenses recorded, got %d (%v)", len(got.RecordedLenses), got.RecordedLenses)
	}
	if _, ok := got.RecordedLenses["review-risk"]; !ok {
		t.Fatalf("missing review-risk in RecordedLenses: %+v", got.RecordedLenses)
	}
	if _, ok := got.RecordedLenses["review-reliability"]; !ok {
		t.Fatalf("missing review-reliability in RecordedLenses: %+v", got.RecordedLenses)
	}
	if got.Status != "approved" {
		t.Fatalf("expected Status=approved preserved, got %q", got.Status)
	}
	if got.AckTarget != "target-1" || got.AckExpectedRevision != "rev-final" || got.AckToken != "tok-closure-xyz" {
		t.Fatalf("expected closure Ack fields preserved, got target=%q rev=%q token=%q", got.AckTarget, got.AckExpectedRevision, got.AckToken)
	}
}

func TestGentleAISessionPrimaryWinsOverNewerFallback(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	const lineageID = "review-abcdef0123456789"
	primarySess := &gentleAISession{
		LineageID:      lineageID,
		Status:         "frozen",
		CreatedAt:      "2026-12-10T15:00:00Z",
		Lenses:         []string{"review-risk"},
		RecordedLenses: map[string]LensResult{},
	}
	primaryPath, err := saveGentleAISession(repo, primarySess)
	if err != nil {
		t.Fatal(err)
	}

	// Plant a newer/higher-rank fallback session in $TMPDIR
	fbDir := fallbackGentleAISessionsDir(repo)
	t.Cleanup(func() { _ = os.RemoveAll(fallbackRepoDir(repo)) })
	fbPath := filepath.Join(fbDir, lineageID+".json")
	fbSess := &gentleAISession{
		LineageID:      lineageID,
		Status:         "acknowledged",
		CreatedAt:      "2026-12-10T16:00:00Z",
		Lenses:         []string{"review-risk"},
		RecordedLenses: map[string]LensResult{},
	}
	if err := writePrivateJSON(fbPath, fbSess); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(fbPath, future, future)

	got, gotPath, err := loadGentleAISession(repo, lineageID)
	if err != nil {
		t.Fatalf("loadGentleAISession failed: %v", err)
	}
	if gotPath != primaryPath || got.Status != "frozen" {
		t.Fatalf("expected primary session (%s, status=frozen) to win over fallback, got (%s, status=%q)", primaryPath, gotPath, got.Status)
	}
	all := loadAllGentleAISessions(repo)
	if len(all) != 1 || all[0].Status != "frozen" {
		t.Fatalf("expected loadAllGentleAISessions to prefer primary frozen session, got %+v", all)
	}
}

func TestGentleAIRoleCaptureRoutingS3(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	const lineageID = "review-1122334455667788"
	sess := &gentleAISession{
		LineageID: lineageID, TargetIdentity: "target-1", RepositoryContext: "rctx-1", Revision: "rev-1",
		HeadSHA: "abc123", Lenses: []string{"review-risk"}, ChangedPaths: []string{"app.go"},
		Subjects:       []gentleAIArtifactSubject{{Lens: "risk", SelectedOrder: 0, SubjectHash: "sub-risk"}},
		RecordedLenses: map[string]LensResult{}, Status: "frozen", CreatedAt: "2026-12-10T15:00:00Z",
	}
	if _, err := saveGentleAISession(repo, sess); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "role.log")
	mockBin := filepath.Join(binDir, "gentle-ai")
	script := "#!/bin/sh\nset -eu\n" +
		"printf '%s\\n' \"$*\" >> " + shellSingleQuote(logFile) + "\n" +
		"cat >/dev/null\n" +
		"verb=\"${2:-}\"\n" +
		"case \"$verb\" in\n" +
		"  capture-refuter) printf '%s\\n' '{\"schema\":\"gentle-ai.review-provider-role-capture/v1\",\"lineage_id\":\"" + lineageID + "\",\"target_identity\":\"target-1\",\"role\":\"refuter\",\"captured\":true}' ;;\n" +
		"  capture-validation) printf '%s\\n' '{\"schema\":\"gentle-ai.review-last-event-closure/v1\",\"operation\":\"review/capture-validation\",\"state\":\"approved\",\"acknowledgement\":{\"arguments\":{\"target\":\"target-1\",\"expected-revision\":\"rev-final\",\"token\":\"tok-role\"}}}' ;;\n" +
		"  capture-result) printf '%s\\n' '{\"schema\":\"gentle-ai.review-result-artifact/v2\",\"recorded\":true}' ;;\n" +
		"  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	refuterPayload := []byte(`{"refuter_request_hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000","results":[{"finding_id":"R1-001","outcome":"refuted","proof_refs":["changed-hunk:app.go:1"]}]}`)
	rec, err := gentleAIRecordRole(mockBin, repo, lineageID, "refuter", "target-1", "rev-1", "rctx-1", "", refuterPayload)
	if err != nil {
		t.Fatalf("refuter capture failed: %v", err)
	}
	if rec == nil {
		t.Fatal("refuter capture returned nil receipt")
	}
	validatorPayload := []byte(`{"targeted_validation_request_hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000","correction_target_identity":"target-1","original_criteria":[],"correction_regression":{"passed":true,"evidence":["checked app.go:1"]},"follow_ups":[]}`)
	rec2, err := gentleAIRecordRole(mockBin, repo, lineageID, "targeted-validator", "target-1", "rev-1", "rctx-1", "sha256:0000000000000000000000000000000000000000000000000000000000000000", validatorPayload)
	if err != nil {
		t.Fatalf("validator capture failed: %v", err)
	}
	if rec2.Status != "approved" {
		t.Fatalf("validator closure should approve lineage, got %+v", rec2)
	}
	gone, _, lErr := loadGentleAISession(repo, lineageID)
	if lErr != nil {
		t.Fatal(lErr)
	}
	if gone.AckToken != "tok-role" {
		t.Fatalf("expected ack token captured from role closure, got %+v", gone)
	}
	logRaw, _ := os.ReadFile(logFile)
	logStr := string(logRaw)
	if !strings.Contains(logStr, "capture-refuter") || !strings.Contains(logStr, "capture-validation") {
		t.Fatalf("expected role capture verbs in log:\n%s", logStr)
	}
	if strings.Contains(logStr, "capture-result") {
		t.Fatalf("role captures must not route via capture-result:\n%s", logStr)
	}
	// Invalid role / empty payloads fail closed without invoking the binary.
	if _, err := gentleAIRecordRole(mockBin, repo, lineageID, "bogus", "target-1", "rev-1", "rctx-1", "", refuterPayload); err == nil {
		t.Fatal("expected invalid role to fail closed")
	}
	if _, err := gentleAIRecordRole(mockBin, repo, lineageID, "refuter", "", "rev-1", "rctx-1", "", refuterPayload); err == nil {
		t.Fatal("expected missing target to fail closed")
	}
	if _, err := gentleAIRecordRole(mockBin, repo, lineageID, "refuter", "target-1", "rev-1", "rctx-1", "", []byte(`{}`)); err == nil {
		t.Fatal("expected empty refuter payload to fail closed")
	}
	if _, err := gentleAIRecordRole(mockBin, repo, lineageID, "refuter", "--evil", "rev-1", "rctx-1", "", refuterPayload); err == nil {
		t.Fatal("expected option-injection target to fail closed")
	}
}

func TestRDDMaintenanceCLIbindingAndFailClosedS3(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "maint.log")
	mockBin := filepath.Join(binDir, "gentle-ai")
	script := "#!/bin/sh\nset -eu\n" +
		"printf '%s\\n' \"$*\" >> " + shellSingleQuote(logFile) + "\n" +
		"verb=\"${2:-}\"\n" +
		"case \"$verb\" in\n" +
		"  mode) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\n" +
		"  capabilities) printf '%s\\n' '{\"package\":{\"name\":\"gentle-ai\",\"version\":\"5.2.0\"},\"operations\":[\"review.start\"],\"features\":{\"mandatory\":[{\"name\":\"compact_v2_authority\",\"supported\":true}]}}' ;;\n" +
		"  reclaim) printf '%s\\n' '{\"schema\":\"reclaimed\",\"lineage\":\"review-1122334455667788\"}' ;;\n" +
		"  recover) printf '%s\\n' '{\"schema\":\"recovered\",\"lineage_id\":\"review-aabbccddeeff0011\"}' ;;\n" +
		"  abandon) printf '%s\\n' '{\"schema\":\"abandoned\",\"lineage\":\"review-1122334455667788\"}' ;;\n" +
		"  status) printf '%s\\n' '{\"schema\":\"gentle-ai.review-integration.status/v9\",\"action\":\"recover\",\"action_disposition\":\"scope_changed\",\"target_identity\":\"sha256:3d78d68db05c6c03e22358db64d44ff4a00471cc12b782d31e90812dea40c300\",\"authority\":{\"lineage_id\":\"review-1122334455667788\",\"revision\":\"rev-1\"},\"next_transition\":{\"kind\":\"stop\",\"reason_code\":\"recover_required\"}}' ;;\n" +
		"  *) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\nesac\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)
	clearProbeCacheForTest()
	// Prime the probe cache so auto-resolution sees this mock as compatible.
	if pr := ProbeGentleAI(); !pr.Available {
		t.Fatalf("mock gentle-ai not probed available: %+v", pr)
	}
	// Missing --confirm / missing lineage / option injection all fail closed BEFORE any binary call for the mutation.
	failCases := [][]string{
		{"reset", "--lineage", "review-1122334455667788", "--actor", "op", "--reason", "stale"},
		{"reset", "--actor", "op", "--reason", "stale", "--confirm"},
		{"reset", "--lineage", "--evil", "--actor", "op", "--reason", "stale", "--confirm"},
		{"recover", "--lineage", "review-1122334455667788", "--reason", "r", "--confirm"},
		{"abandon", "--lineage", "review-1122334455667788", "--reason", "operator_disposition", "--confirm"},
	}
	for _, args := range failCases {
		full := append([]string{args[0], "--cwd", repo}, args[1:]...)
		if err := RunCLI(full); err == nil {
			t.Errorf("expected fail-closed for %v", full)
		}
	}
	// Happy paths.
	out, err := captureStdout(t, func() error {
		return RunMaintenanceCLI(repo, "reset", MaintenanceOptions{Lineage: "review-1122334455667788", Actor: "op", Reason: "stale", Confirm: true})
	})
	if err != nil || !strings.Contains(out, "reclaimed") {
		t.Fatalf("reset happy path: out=%q err=%v", out, err)
	}
	out, err = captureStdout(t, func() error {
		return RunMaintenanceCLI(repo, "recover", MaintenanceOptions{Lineage: "review-1122334455667788", ExpectedPredecessorRevision: "rev-1", SuccessorLineage: "review-aabbccddeeff0011", Actor: "op", Reason: "scope changed", Confirm: true})
	})
	if err != nil || !strings.Contains(out, "recovered") {
		t.Fatalf("recover happy path: out=%q err=%v", out, err)
	}
	out, err = captureStdout(t, func() error {
		return RunMaintenanceCLI(repo, "abandon", MaintenanceOptions{Lineage: "review-1122334455667788", ExpectedRevision: "rev-1", SnapshotIdentity: "sha256:3d78d68db05c6c03e22358db64d44ff4a00471cc12b782d31e90812dea40c300", Actor: "op", Reason: "operator_disposition", Confirm: true})
	})
	if err != nil || !strings.Contains(out, "abandoned") {
		t.Fatalf("abandon happy path: out=%q err=%v", out, err)
	}
	logRaw, _ := os.ReadFile(logFile)
	logStr := string(logRaw)
	for _, want := range []string{"reclaim", "recover"} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("expected %q in maintenance log:\n%s", want, logStr)
		}
	}
	if strings.Contains(logStr, "--evil") {
		t.Fatalf("option injection reached binary:\n%s", logStr)
	}
	// Native backend: reset/recover/abandon fail closed with backend named (no silent success).
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	clearProbeCacheForTest()
	if _, err := SetBackend(repo, "repo", BackendNative); err != nil {
		t.Fatal(err)
	}
	if err := RunCLI([]string{"reset", "--cwd", repo, "--lineage", "review-1122334455667788", "--actor", "op", "--reason", "stale", "--confirm"}); err == nil || !strings.Contains(err.Error(), "native") {
		t.Fatalf("expected native reset fail-closed naming backend, got %v", err)
	}
}

func TestRDDRecordLensRoleFlagS3(t *testing.T) {
	if r, err := normalizeRoleSlot("review-refuter"); err != nil || r != "refuter" {
		t.Fatalf("normalize review-refuter = %q err=%v", r, err)
	}
	if r, err := normalizeRoleSlot("review-validator"); err != nil || r != "targeted-validator" {
		t.Fatalf("normalize review-validator = %q err=%v", r, err)
	}
	if r, err := normalizeRoleSlot("targeted-validator"); err != nil || r != "targeted-validator" {
		t.Fatalf("normalize targeted-validator = %q err=%v", r, err)
	}
	if _, err := normalizeRoleSlot("risk"); err == nil {
		t.Fatal("expected 4R lens name rejected as role slot")
	}
}

func TestRDDS3CorrectionFlagsetIsolationCommittedOnlyAndRoleLens(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	const lineageID = "review-1122334455667788"
	sess := &gentleAISession{LineageID: lineageID, TargetIdentity: "target-1", RepositoryContext: "rctx-1", Revision: "rev-1", Lenses: []string{"review-risk"}, Subjects: []gentleAIArtifactSubject{{Lens: "risk", SubjectHash: "sub-risk"}}, RecordedLenses: map[string]LensResult{}, Status: "frozen", CreatedAt: "2026-12-10T15:00:00Z"}
	if _, err := saveGentleAISession(repo, sess); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "corr.log")
	mockBin := filepath.Join(binDir, "gentle-ai")
	script := "#!/bin/sh\nset -eu\n" +
		"printf '%s\\n' \"$*\" >> " + shellSingleQuote(logFile) + "\n" +
		"verb=\"${2:-}\"\n" +
		"case \"$verb\" in\n" +
		"  capabilities) printf '%s\\n' '{\"package\":{\"name\":\"gentle-ai\",\"version\":\"5.2.0\"},\"operations\":[\"review.start\"],\"features\":{\"mandatory\":[{\"name\":\"compact_v2_authority\",\"supported\":true}]}}' ;;\n" +
		"  mode) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\n" +
		"  status) printf '%s\\n' '{\"schema\":\"gentle-ai.review-integration.status/v9\",\"action\":\"recover\",\"action_disposition\":\"scope_changed\",\"target_identity\":\"sha256:3d78d68db05c6c03e22358db64d44ff4a00471cc12b782d31e90812dea40c300\"}' ;;\n" +
		"  recover) printf '%s\\n' '{\"schema\":\"recovered\"}' ;;\n" +
		"  capture-refuter) cat >/dev/null; printf '%s\\n' '{\"schema\":\"gentle-ai.review-provider-role-capture/v1\",\"captured\":true}' ;;\n" +
		"  capture-validation) cat >/dev/null; printf '%s\\n' '{\"schema\":\"gentle-ai.review-last-event-closure/v1\",\"operation\":\"review/capture-validation\",\"state\":\"approved\"}' ;;\n" +
		"  capture-result) cat >/dev/null; printf '%s\\n' '{\"schema\":\"gentle-ai.review-result-artifact/v2\",\"recorded\":true}' ;;\n" +
		"  *) printf '{\"status\":{\"effective\":\"on\",\"source\":\"default\"}}\\n' ;;\nesac\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)
	clearProbeCacheForTest()
	if pr := ProbeGentleAI(); !pr.Available {
		t.Fatalf("mock not available: %+v", pr)
	}
	// 1. Per-subcommand flag sets: inapplicable flags fail closed at parse time.
	for _, args := range [][]string{
		{"reset", "--cwd", repo, "--lineage", lineageID, "--actor", "op", "--reason", "r", "--confirm", "--expected-revision", "rev-1"},
		{"reset", "--cwd", repo, "--lineage", lineageID, "--actor", "op", "--reason", "r", "--confirm", "--snapshot-identity", "snap"},
		{"abandon", "--cwd", repo, "--lineage", lineageID, "--actor", "op", "--reason", "operator_disposition", "--confirm", "--base-ref", "HEAD"},
		{"abandon", "--cwd", repo, "--lineage", lineageID, "--actor", "op", "--reason", "operator_disposition", "--confirm", "--committed-only"},
		{"abandon", "--cwd", repo, "--lineage", lineageID, "--actor", "op", "--reason", "operator_disposition", "--confirm", "--disposition", "scope_changed"},
		{"recover", "--cwd", repo, "--lineage", lineageID, "--actor", "op", "--reason", "r", "--confirm", "--captured-lens-results", "x"},
	} {
		if _, err := captureStdout(t, func() error { return RunCLI(args) }); err == nil {
			t.Errorf("expected fail-closed inapplicable flag for %v", args)
		}
	}
	// 2. recover --base-ref/--committed-only pairing (adapter-level, no binary).
	base := MaintenanceOptions{Lineage: lineageID, ExpectedPredecessorRevision: "rev-1", SuccessorLineage: "review-aabbccddeeff0011", Actor: "op", Reason: "r", Confirm: true}
	for name, mutate := range map[string]func(*MaintenanceOptions){"base-ref only": func(o *MaintenanceOptions) { o.BaseRef = "HEAD" }, "committed-only only": func(o *MaintenanceOptions) { o.CommittedOnly = true }} {
		opts := base
		mutate(&opts)
		if _, err := gentleAIRecover(mockBin, repo, opts); err == nil {
			t.Errorf("expected %s to fail closed", name)
		}
	}
	good := base
	good.BaseRef, good.CommittedOnly = "HEAD", true
	if _, err := gentleAIRecover(mockBin, repo, good); err != nil {
		t.Fatalf("expected base-ref+committed-only recover to succeed: %v", err)
	}
	// 3. record-lens --lens <role-lens> routes to the role capture verbs.
	refuterPath := filepath.Join(t.TempDir(), "refuter.json")
	_ = os.WriteFile(refuterPath, []byte(`{"refuter_request_hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000","results":[{"finding_id":"R1-001","outcome":"refuted","proof_refs":["changed-hunk:app.go:1"]}]}`), 0o600)
	validatorPath := filepath.Join(t.TempDir(), "validator.json")
	_ = os.WriteFile(validatorPath, []byte(`{"targeted_validation_request_hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000","correction_target_identity":"target-1","original_criteria":[],"correction_regression":{"passed":true,"evidence":["checked app.go:1"]},"follow_ups":[]}`), 0o600)
	hash := "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	for lensName, path := range map[string]string{"review-refuter": refuterPath, "review-validator": validatorPath} {
		if _, err := captureStdout(t, func() error {
			return RunCLI([]string{"record-lens", "--cwd", repo, "--lineage", lineageID, "--lens", lensName, "--input", path, "--request-hash", hash})
		}); err != nil {
			t.Fatalf("%s --lens routing failed: %v", lensName, err)
		}
	}
	logRaw, _ := os.ReadFile(logFile)
	if !strings.Contains(string(logRaw), "capture-refuter") || !strings.Contains(string(logRaw), "capture-validation") {
		t.Fatalf("expected role verbs via --lens routing:\n%s", logRaw)
	}
}

// R1-AUTH-ENVELOPE-NEWLINE-INJECTION: raw CR/LF/NUL anywhere in a validated
// value (including leading/trailing, which TrimSpace would silently strip)
// must fail closed, and abandon must validate/trim every field interpolated
// into the newline-delimited maintainer-authorization payload.
func TestRDDS7AuthEnvelopeNewlineInjection(t *testing.T) {
	for _, tc := range []struct{ name, field, value string }{
		{"leading newline actor", "actor", "\nop"},
		{"trailing CR reason", "reason", "operator_disposition\r"},
		{"leading CR expected-revision", "expected-revision", "\rrev-1"},
		{"trailing LF snapshot-identity", "snapshot-identity", "snap-1\n"},
		{"embedded NUL target", "target", "ta\x00rget"},
		{"embedded LF reason", "reason", "a\nb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateNoOptionInjection(tc.field, tc.value); err == nil {
				t.Fatalf("expected %s=%q to fail closed", tc.field, tc.value)
			}
		})
	}

	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "s7abandon.log")
	mockBin := filepath.Join(binDir, "gentle-ai")
	script := "#!/bin/sh\nset -eu\n" +
		"printf '%s\\n' \"$*\" >> " + shellSingleQuote(logFile) + "\n" +
		"verb=\"${2:-}\"\n" +
		"case \"$verb\" in\n" +
		"  abandon) printf '%s\\n' '{\"schema\":\"abandoned\"}' ;;\n" +
		"  *) printf '%s\\n' '{}' ;;\n" +
		"esac\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	base := MaintenanceOptions{Lineage: "review-1122334455667788", Actor: "op", Reason: "operator_disposition", Confirm: true, ExpectedRevision: "rev-1", SnapshotIdentity: "snap-1"}
	for name, mutate := range map[string]func(*MaintenanceOptions){
		"embedded newline captured lens result": func(o *MaintenanceOptions) { o.CapturedLensResults = []string{"ok", "bad\ninjected=1"} },
		"empty captured lens result":             func(o *MaintenanceOptions) { o.CapturedLensResults = []string{""} },
		"option-like captured lens result":       func(o *MaintenanceOptions) { o.CapturedLensResults = []string{"--evil"} },
		"leading newline expected-revision":      func(o *MaintenanceOptions) { o.ExpectedRevision = "\nrev-1" },
		"trailing CR snapshot-identity":          func(o *MaintenanceOptions) { o.SnapshotIdentity = "snap-1\r" },
		"embedded NUL snapshot-identity":         func(o *MaintenanceOptions) { o.SnapshotIdentity = "snap\x001" },
	} {
		t.Run(name, func(t *testing.T) {
			opts := base
			mutate(&opts)
			if _, err := gentleAIAbandon(mockBin, repo, opts); err == nil {
				t.Fatalf("expected abandon with %s to fail closed", name)
			}
		})
	}
	if logRaw, _ := os.ReadFile(logFile); len(logRaw) > 0 {
		t.Fatalf("gentle-ai must not be invoked for rejected abandon inputs:\n%s", logRaw)
	}
	// PRESERVE: clean abandon still succeeds.
	if _, err := gentleAIAbandon(mockBin, repo, base); err != nil {
		t.Fatalf("clean abandon should succeed: %v", err)
	}
}

// R3-STATUS-SURFACE-V9-STOP-REASON: a v9 stop payload that leaves
// next_transition.reason_code empty but carries forecast.steps[0].reason_code
// must still surface StopReason via the Visible() fallback.
func TestRDDS7StatusSurfaceV9StopReason(t *testing.T) {
	var resp gentleAIStatusResponse
	wire := `{"schema":"gentle-ai.review-integration.status/v9","action":"stop","forecast":{"horizon":"1 step","steps":[{"step":1,"kind":"stop","reason_code":"managed_assets_outdated","description":"sync assets"}]},"next_transition":{"kind":"stop","action":"stop","reason_code":""}}`
	if err := json.Unmarshal([]byte(wire), &resp); err != nil {
		t.Fatal(err)
	}
	_, stopReason, _, _ := statusSurface(&resp)
	if stopReason != "managed_assets_outdated" {
		t.Fatalf("expected stop_reason surfaced from forecast steps, got %q", stopReason)
	}
}

// R3-ROLE-RECEIPT-MISSING-SURFACE: gentleAIRecordRole must attach the refreshed
// status surface (forecast, pending slots) to the returned receipt, exactly
// like gentleAIRecordLens does.
func TestRDDS7RoleReceiptSurfacesForecastAndPendingSlots(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	const lineageID = "review-1122334455667788"
	sess := &gentleAISession{LineageID: lineageID, TargetIdentity: "target-1", RepositoryContext: "rctx-1", Revision: "rev-1", HeadSHA: "abc123", Lenses: []string{"review-risk"}, ChangedPaths: []string{"app.go"}, Subjects: []gentleAIArtifactSubject{{Lens: "risk", SelectedOrder: 0, SubjectHash: "sub-risk"}}, RecordedLenses: map[string]LensResult{}, Status: "frozen", CreatedAt: "2026-12-10T15:00:00Z"}
	if _, err := saveGentleAISession(repo, sess); err != nil {
		t.Fatal(err)
	}
	mockBin := filepath.Join(t.TempDir(), "gentle-ai")
	script := "#!/bin/sh\nset -eu\n" +
		"verb=\"${2:-}\"\n" +
		"case \"$verb\" in\n" +
		"  capture-refuter) cat >/dev/null; printf '%s\\n' '{\"schema\":\"gentle-ai.review-provider-role-capture/v1\",\"captured\":true}' ;;\n" +
		"  status) printf '%s\\n' '{\"schema\":\"gentle-ai.review-integration.status/v9\",\"action\":\"collect\",\"forecast\":{\"horizon\":\"2 steps\",\"steps\":[{\"step\":1,\"kind\":\"capture\",\"reason_code\":\"await_validator\"}]},\"cost_forecast\":{\"transport\":\"host\",\"model_runs\":2},\"next_transition\":{\"kind\":\"collect\",\"collect\":{\"inputs\":[{\"name\":\"targeted-validator\",\"capture_operation\":\"review.capture-validation\",\"arguments\":[{\"name\":\"target\",\"value\":\"target-1\"}]}]}}}' ;;\n" +
		"  *) exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"refuter_request_hash":"sha256:0000000000000000000000000000000000000000000000000000000000000000","results":[]}`)
	rec, err := gentleAIRecordRole(mockBin, repo, lineageID, "refuter", "target-1", "rev-1", "rctx-1", "", payload)
	if err != nil {
		t.Fatalf("refuter capture failed: %v", err)
	}
	if rec.Forecast == nil || rec.Forecast.Horizon != "2 steps" {
		t.Fatalf("expected refreshed forecast on role receipt, got %+v", rec.Forecast)
	}
	if rec.CostForecast == nil || rec.CostForecast.ModelRuns != 2 {
		t.Fatalf("expected cost_forecast on role receipt, got %+v", rec.CostForecast)
	}
	if len(rec.PendingSlots) != 1 || rec.PendingSlots[0].Role != "targeted-validator" {
		t.Fatalf("expected targeted-validator pending slot on role receipt, got %+v", rec.PendingSlots)
	}
}

func runRawGentleAI(t *testing.T, bin string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(bin, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("raw gentle-ai %v failed: %v\nstdout:%s\nstderr:%s", args, err, stdout.String(), stderr.String())
	}
	return stdout.Bytes()
}

func TestParseOrTranslateLensPayloadS3ResilientAndStrict(t *testing.T) {
	validFinding := `{"id":"R3-001","lens":"review-reliability","location":"internal/rdd/engine.go:250","severity":"WARNING","claim":"Missing edge case test for trailing prose","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["internal/rdd/engine.go:250"]}`
	validCompact := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[],"evidence":["Inspected internal/rdd/engine.go:248-287"]}]}}`
	validCompactFinding := `{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[` + validFinding + `],"evidence":["Inspected internal/rdd/engine.go:248-287"]}]}}`
	validNativeClean := `{"evidence":["Inspected internal/rdd/engine.go:248-287"],"findings":[],"inspection":{"paths":["internal/rdd/engine.go"],"status":"completed"}}`
	validNativeFinding := `{"evidence":["Inspected internal/rdd/engine.go:248-287"],"findings":[` + validFinding + `],"inspection":{"paths":["internal/rdd/engine.go"],"status":"completed"}}`

	t.Run("accepted shapes", func(t *testing.T) {
		cases := []struct {
			name         string
			raw          []byte
			wantFindings int
		}{
			{
				name: "compact-v2 with trailing prose",
				raw:  []byte(validCompact + "\nAll checks verified."),
			},
			{
				name:         "compact-v2 in json markdown fence with UTF-8 BOM",
				raw:          append([]byte("\xef\xbb\xbf```json\n"), []byte(validCompactFinding+"\n```")...),
				wantFindings: 1,
			},
			{
				name: "unwrapped clean payload",
				raw:  []byte(`{"lens":"review-reliability","findings":[],"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name:         "unwrapped finding payload",
				raw:          []byte(`{"lens":"review-reliability","findings":[` + validFinding + `],"evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
				wantFindings: 1,
			},
			{
				name: "native payload clean with BOM and trailing prose",
				raw:  append([]byte("\xef\xbb\xbf"), []byte(validNativeClean+"\nTrailing summary.")...),
			},
			{
				name:         "native payload with valid finding",
				raw:          []byte(validNativeFinding),
				wantFindings: 1,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lr, out, err := parseOrTranslateLensPayload("review-reliability", tc.raw, []string{"internal/rdd/engine.go"})
				if err != nil {
					t.Fatalf("expected parseOrTranslateLensPayload to succeed, got %v", err)
				}
				if lr.Lens != "review-reliability" || len(lr.Findings) != tc.wantFindings {
					t.Fatalf("unexpected LensResult: %+v", lr)
				}
				var parsed gentleAIReviewerPayload
				if err := json.Unmarshal(out, &parsed); err != nil {
					t.Fatalf("translated/extracted output must be pure valid JSON, got %v\nraw:\n%s", err, string(out))
				}
				if parsed.Inspection.Status != "completed" || len(parsed.Evidence) == 0 {
					t.Fatalf("unexpected translated payload: %+v", parsed)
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
				name: "unwrapped missing findings",
				raw:  []byte(`{"lens":"review-reliability","evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name: "unwrapped non-array findings",
				raw:  []byte(`{"lens":"review-reliability","findings":"none","evidence":["Inspected internal/rdd/engine.go:248-287"]}`),
			},
			{
				name:    "ambiguous 2-line NDJSON",
				raw:     []byte(`{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"","claim":"c","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"evidence":["a"]}]}}` + "\n" + validCompact),
				wantErr: "ambiguous multi-object lens payload",
			},
			{
				name: "compact-v2 empty severity",
				raw:  []byte(`{"review_result":{"lens_results":[{"lens":"review-reliability","findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"","claim":"missing test","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"evidence":["Inspected engine.go:1"]}]}}`),
			},
			{
				name: "native empty severity",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"","claim":"missing test","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native invalid severity",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"LOW","claim":"missing test","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native invalid evidence_class",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"WARNING","claim":"missing test","evidence_class":"guess","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native invalid causal_disposition",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"WARNING","claim":"missing test","evidence_class":"deterministic","causal_disposition":"unrelated","proof_refs":["engine.go:1"]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native missing location",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"   ","severity":"WARNING","claim":"missing test","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native missing claim",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"WARNING","claim":"","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["engine.go:1"]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native empty proof_refs",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"WARNING","claim":"missing test","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":[]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native invalid proof_ref",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"findings":[{"id":"R3-001","lens":"review-reliability","location":"engine.go:1","severity":"WARNING","claim":"missing test","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["prose without line"]}],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "native missing findings array",
				raw:  []byte(`{"evidence":["Inspected engine.go:1"],"inspection":{"paths":["engine.go"],"status":"completed"}}`),
			},
			{
				name: "non-lens empty object",
				raw:  []byte(`{}`),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, err := parseOrTranslateLensPayload("review-reliability", tc.raw, []string{"internal/rdd/engine.go"}); err == nil {
					t.Fatalf("expected payload %q to be rejected", string(tc.raw))
				} else if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
			})
		}
	})
}

func TestGentleAIRecordLensProofPathOutOfScopeDiagnostic(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	const lineageID = "review-1122334455667788"
	sess := &gentleAISession{
		LineageID:         lineageID,
		TargetIdentity:    "target-1",
		RepositoryContext: "rctx-1",
		Revision:          "rev-1",
		HeadSHA:           "abc123",
		Lenses:            []string{"review-risk"},
		ChangedPaths:      []string{"app.go"},
		Subjects:          []gentleAIArtifactSubject{{Lens: "risk", SelectedOrder: 1, SubjectHash: "sub-risk"}},
		RecordedLenses:    map[string]LensResult{},
		Status:            "frozen",
		CreatedAt:         "2026-12-20T15:00:00Z",
	}
	if _, err := saveGentleAISession(repo, sess); err != nil {
		t.Fatal(err)
	}

	payload := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"src/outside.go:14","severity":"WARNING","claim":"Out of scope path reference","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["changed-hunk:src/outside.go:14"]},{"id":"R1-002","lens":"review-risk","location":"app.go:1","severity":"SUGGESTION","claim":"Secondary valid finding","evidence_class":"inferential","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"evidence":["Inspected app.go:1"]}]}}`)

	t.Run("with finding_id in admission diagnostic", func(t *testing.T) {
		mockBin := filepath.Join(t.TempDir(), "gentle-ai")
		script := `#!/bin/sh
cat >/dev/null
echo 'admission_diagnostic={"code":"proof_path_out_of_scope","finding_id":"R1-001","reason":"unknown_or_malformed_repository_path"}' >&2
exit 1
`
		if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := gentleAIRecordLens(mockBin, repo, lineageID, "review-risk", payload)
		if err == nil {
			t.Fatal("expected proof_path_out_of_scope error")
		}
		msg := err.Error()
		for _, want := range []string{
			`admission_diagnostic={"code":"proof_path_out_of_scope","finding_id":"R1-001","reason":"unknown_or_malformed_repository_path"}`,
			"R1-001",
			"src/outside.go:14",
			"changed-hunk:src/outside.go:14",
			"<repo-relative-path>:<line[-end]>",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("error missing %q:\n%s", want, msg)
			}
		}
		if strings.Contains(msg, "R1-002") {
			t.Errorf("error should focus on offending finding R1-001, not R1-002:\n%s", msg)
		}
	})

	t.Run("fallback when finding_id absent in error", func(t *testing.T) {
		mockBin := filepath.Join(t.TempDir(), "gentle-ai")
		script := `#!/bin/sh
cat >/dev/null
echo 'review capture rejected: proof_path_out_of_scope' >&2
exit 1
`
		if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := gentleAIRecordLens(mockBin, repo, lineageID, "review-risk", payload)
		if err == nil {
			t.Fatal("expected proof_path_out_of_scope error")
		}
		msg := err.Error()
		for _, want := range []string{
			"proof_path_out_of_scope",
			"R1-001",
			"src/outside.go:14",
			"changed-hunk:src/outside.go:14",
			"R1-002",
			"app.go:1",
			"<repo-relative-path>:<line[-end]>",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("fallback error missing %q:\n%s", want, msg)
			}
		}
	})

	t.Run("enrichCaptureResultError preserves wrapping and narrows matching", func(t *testing.T) {
		lr := LensResult{
			Lens: "review-risk",
			Findings: []LensFinding{
				{ID: "R1-001", Location: "src/a.go:1", ProofRefs: []string{"src/a.go:1"}},
				{ID: "R1-002", Location: "src/b.go:2", ProofRefs: []string{"src/b.go:2"}},
				{ID: "R1-003", Location: "src/c.go:3", ProofRefs: []string{"src/c.go:3"}},
			},
		}

		// errors.Is / errors.Unwrap preserved
		baseErr := errors.New(`admission_diagnostic={"code":"proof_path_out_of_scope","finding_id":"R1-001"}`)
		enriched := enrichCaptureResultError(baseErr, lr, nil)
		if !errors.Is(enriched, baseErr) {
			t.Errorf("expected errors.Is(enriched, baseErr) to be true, got %v", enriched)
		}
		if unwrapped := errors.Unwrap(enriched); unwrapped != baseErr {
			t.Errorf("expected errors.Unwrap(enriched) == baseErr, got %v", unwrapped)
		}

		// Non-matching error pass-through (including target_out_of_scope and workspace_out_of_scope)
		for _, rawMsg := range []string{
			"target_out_of_scope: ref moved",
			"workspace_out_of_scope: dirty file outside repo",
			"some unrelated capture error",
		} {
			orig := errors.New(rawMsg)
			got := enrichCaptureResultError(orig, lr, nil)
			if got != orig {
				t.Errorf("non-matching error %q should pass through untouched, got %v", rawMsg, got)
			}
		}

		// Matches "reviewer artifact admission out_of_scope"
		admErr := errors.New("reviewer artifact admission out_of_scope: bad path")
		admGot := enrichCaptureResultError(admErr, lr, nil)
		if !errors.Is(admGot, admErr) || !strings.Contains(admGot.Error(), "<repo-relative-path>:<line[-end]>") {
			t.Errorf("expected reviewer artifact admission out_of_scope to be enriched, got %v", admGot)
		}

		// Multiple unique finding_id matches (order preserved, deduplicated)
		multiErr := errors.New(`proof_path_out_of_scope: [{"finding_id":"R1-003"},{"finding_id":"R1-001"},{"finding_id":"R1-003"}]`)
		multiGot := enrichCaptureResultError(multiErr, lr, nil)
		msg := multiGot.Error()
		idx3 := strings.Index(msg, "id=R1-003")
		idx1 := strings.Index(msg, "id=R1-001")
		if idx3 == -1 || idx1 == -1 {
			t.Fatalf("expected both R1-003 and R1-001 in error:\n%s", msg)
		}
		if idx3 > idx1 {
			t.Errorf("expected R1-003 before R1-001 (error order preserved):\n%s", msg)
		}
		if strings.Count(msg, "id=R1-003") != 1 {
			t.Errorf("expected duplicate finding_id R1-003 deduplicated:\n%s", msg)
		}
		if strings.Contains(msg, "id=R1-002") {
			t.Errorf("expected non-offending finding R1-002 omitted:\n%s", msg)
		}

		// finding_id mismatch fallback to all findings
		mismatchErr := errors.New(`proof_path_out_of_scope: {"finding_id":"R1-999"}`)
		mismatchGot := enrichCaptureResultError(mismatchErr, lr, nil)
		for _, wantID := range []string{"id=R1-001", "id=R1-002", "id=R1-003"} {
			if !strings.Contains(mismatchGot.Error(), wantID) {
				t.Errorf("mismatch fallback missing %s:\n%s", wantID, mismatchGot.Error())
			}
		}

		// Empty lr.Findings still appends formatHint
		emptyGot := enrichCaptureResultError(baseErr, LensResult{Lens: "review-risk"}, nil)
		if !errors.Is(emptyGot, baseErr) {
			t.Errorf("expected errors.Is on empty findings error")
		}
		if !strings.Contains(emptyGot.Error(), "<repo-relative-path>:<line[-end]>") {
			t.Errorf("expected format hint on empty findings error:\n%s", emptyGot.Error())
		}
		if strings.Contains(emptyGot.Error(), "submitted finding(s):") {
			t.Errorf("unexpected submitted finding(s) label for empty findings:\n%s", emptyGot.Error())
		}
	})

	t.Run("enrichCaptureResultError formatHint forbids synthetic prefixes and reports out-of-scope locations", func(t *testing.T) {
		baseErr := errors.New(`admission_diagnostic={"code":"proof_path_out_of_scope","finding_id":"R1-001"}`)
		lr := LensResult{
			Lens: "review-risk",
			Findings: []LensFinding{
				{ID: "R1-001", Location: "src/untouched.go:10-20", ProofRefs: []string{"src/untouched.go:10-20"}},
				{ID: "R1-002", Location: "candidate-created-path:./src/also_out.go:5", ProofRefs: []string{"src/also_out.go:5"}},
				{ID: "R1-003", Location: "src/in_scope.go:3", ProofRefs: []string{"src/in_scope.go:3"}},
			},
		}
		got := enrichCaptureResultError(baseErr, lr, []string{"src/in_scope.go", "src/other.go"}).Error()
		wantHint := "expected format: <repo-relative-path>:<line[-end]> (bare repo-relative path; never use synthetic prefixes like candidate-created-path:, changed-hunk:, or ./)"
		if !strings.Contains(got, wantHint) {
			t.Errorf("missing updated formatHint\nwant: %s\ngot:  %s", wantHint, got)
		}
		if strings.Contains(got, "or candidate-created-path:") {
			t.Errorf("formatHint must no longer recommend candidate-created-path:\n%s", got)
		}
		for _, want := range []string{
			"out_of_scope_locations=[R1-001=src/untouched.go, R1-002=src/also_out.go]",
			"frozen_changed_paths=[src/in_scope.go, src/other.go]",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in error:\n%s", want, got)
			}
		}

		// Bounded frozen_changed_paths (at most 20 paths + ... (+N more))
		manyPaths := make([]string, 25)
		for i := range manyPaths {
			manyPaths[i] = "pkg/f" + string(rune('a'+(i%26))) + itoa(i) + ".go"
		}
		boundedMsg := enrichCaptureResultError(baseErr, LensResult{
			Lens: "review-risk",
			Findings: []LensFinding{
				{ID: "R1-001", Location: "outside.go:1", ProofRefs: []string{"outside.go:1"}},
			},
		}, manyPaths).Error()
		if !strings.Contains(boundedMsg, "... (+5 more)") {
			t.Errorf("expected bounded frozen_changed_paths with '... (+5 more)', got:\n%s", boundedMsg)
		}
		if strings.Contains(boundedMsg, manyPaths[20]) {
			t.Errorf("expected path index 20 (%s) to be truncated from frozen_changed_paths:\n%s", manyPaths[20], boundedMsg)
		}

		// All findings in scope -> no out_of_scope_locations label
		inScopeOnly := enrichCaptureResultError(baseErr, LensResult{
			Lens: "review-risk",
			Findings: []LensFinding{
				{ID: "R1-003", Location: "./src/in_scope.go:3", ProofRefs: []string{"src/in_scope.go:3"}},
			},
		}, []string{"src/in_scope.go"}).Error()
		if strings.Contains(inScopeOnly, "out_of_scope_locations=") {
			t.Errorf("did not expect out_of_scope_locations when all findings are in scope:\n%s", inScopeOnly)
		}
		if strings.Contains(inScopeOnly, "out_of_scope_proof_refs=") {
			t.Errorf("did not expect out_of_scope_proof_refs when all proof_refs are in scope:\n%s", inScopeOnly)
		}
	})

	t.Run("enrichCaptureResultError reports out_of_scope_proof_refs and sorted unique frozen_changed_paths", func(t *testing.T) {
		baseErr := errors.New(`admission_diagnostic={"code":"proof_path_out_of_scope","finding_id":"R1-001"}`)
		lr := LensResult{
			Lens: "review-risk",
			Findings: []LensFinding{
				{
					ID:        "R1-001",
					Location:  "src/in_scope.go:10",
					ProofRefs: []string{"src/in_scope.go:10", "src/outside_ref.go:22", "candidate-created-path:./src/outside_ref.go:25"},
				},
			},
		}
		got := enrichCaptureResultError(baseErr, lr, []string{"./src/z.go", "src/in_scope.go", "src/a.go", "src/z.go"}).Error()
		if strings.Contains(got, "out_of_scope_locations=") {
			t.Errorf("did not expect out_of_scope_locations when location is in scope:\n%s", got)
		}
		for _, want := range []string{
			"out_of_scope_proof_refs=[R1-001=src/outside_ref.go]",
			"frozen_changed_paths=[src/a.go, src/in_scope.go, src/z.go]",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in error:\n%s", want, got)
			}
		}

		// Both out_of_scope_locations and out_of_scope_proof_refs reported together
		bothLR := LensResult{
			Lens: "review-risk",
			Findings: []LensFinding{
				{
					ID:        "R1-002",
					Location:  "src/bad_loc.go:4",
					ProofRefs: []string{"src/bad_ref.go:9"},
				},
			},
		}
		bothGot := enrichCaptureResultError(baseErr, bothLR, []string{"src/z.go", "src/a.go"}).Error()
		for _, want := range []string{
			"out_of_scope_locations=[R1-002=src/bad_loc.go]",
			"out_of_scope_proof_refs=[R1-002=src/bad_ref.go]",
			"frozen_changed_paths=[src/a.go, src/z.go]",
		} {
			if !strings.Contains(bothGot, want) {
				t.Errorf("missing %q in combined error:\n%s", want, bothGot)
			}
		}
	})
}

func TestGentleAISessionToReceiptExposesChangedPaths(t *testing.T) {
	sess := &gentleAISession{
		LineageID:      "review-0123456789abcdef",
		Status:         "frozen",
		ChangedPaths:   []string{"b.go", "a.go", "b.go", ""},
		Lenses:         []string{"review-risk"},
		RecordedLenses: map[string]LensResult{},
	}
	rec := sess.toReceipt()
	want := []string{"a.go", "b.go"}
	if len(rec.ChangedPaths) != len(want) || rec.ChangedPaths[0] != want[0] || rec.ChangedPaths[1] != want[1] {
		t.Fatalf("Receipt.ChangedPaths = %v, want %v", rec.ChangedPaths, want)
	}
	// Mutating receipt slice must not mutate session slice.
	rec.ChangedPaths[0] = "mutated.go"
	if sess.ChangedPaths[1] == "mutated.go" {
		t.Fatalf("Receipt.ChangedPaths aliases session slice: %v", sess.ChangedPaths)
	}
	// JSON serialization includes changed_paths.
	raw, err := json.Marshal(sess.toReceipt())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"changed_paths":["a.go","b.go"]`) {
		t.Fatalf("expected changed_paths in receipt JSON, got %s", string(raw))
	}
}

func TestNormalizeGentleAIPathRefAndPayloadNormalization(t *testing.T) {
	t.Run("normalizeGentleAIPathRef safe and unsafe cases", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"candidate-created-path:path/to/new.go:10-20", "path/to/new.go:10-20"},
			{"candidate-created-path:./path/to/new.go:10-20", "path/to/new.go:10-20"},
			{"candidate-created-path:new.go:1", "new.go:1"},
			{"./path/to/file.go:12", "path/to/file.go:12"},
			{"path/to/file.go:12", "path/to/file.go:12"},
			// Unsafe or malformed inputs MUST remain untouched (fail-closed)
			{"candidate-created-path:../escape.go:1", "candidate-created-path:../escape.go:1"},
			{"candidate-created-path:./../escape.go:1", "candidate-created-path:./../escape.go:1"},
			{"candidate-created-path:a/../b.go:1", "candidate-created-path:a/../b.go:1"},
			{"candidate-created-path:/abs/path.go:1", "candidate-created-path:/abs/path.go:1"},
			{"candidate-created-path:././new.go:1", "candidate-created-path:././new.go:1"},
			{`candidate-created-path:dir\new.go:1`, `candidate-created-path:dir\new.go:1`},
			{"candidate-created-path:dir/with space.go:1", "candidate-created-path:dir/with space.go:1"},
			{"candidate-created-path:path/to/new.go", "candidate-created-path:path/to/new.go"},
			{"candidate-created-path:path/to/new.go:0", "candidate-created-path:path/to/new.go:0"},
			{"candidate-created-path:path/to/new.go:20-10", "candidate-created-path:path/to/new.go:20-10"},
			{"candidate-created-path:path/to/new.go:1,2", "candidate-created-path:path/to/new.go:1,2"},
			{"../escape.go:1", "../escape.go:1"},
			{"./../escape.go:1", "./../escape.go:1"},
			{"changed-hunk:path/to/file.go:1", "changed-hunk:path/to/file.go:1"},
		}
		for _, tc := range cases {
			if got := normalizeGentleAIPathRef(tc.in); got != tc.want {
				t.Errorf("normalizeGentleAIPathRef(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("TranslateCompactV2ToGentleAI normalizes safe candidate-created-path and keeps unsafe untouched", func(t *testing.T) {
		lr := LensResult{
			Lens:     "review-risk",
			Evidence: []string{"Inspected path/to/new.go:10-20."},
			Findings: []LensFinding{
				{
					ID:                "R1-001",
					Lens:              "review-risk",
					Location:          "candidate-created-path:path/to/new.go:10-20",
					Severity:          "WARNING",
					Claim:             "Missing validation on new file.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"candidate-created-path:path/to/new.go:10-20", "candidate-created-path:./path/to/other.go:5"},
				},
			},
		}
		out, err := TranslateCompactV2ToGentleAI(lr, "review-risk", nil)
		if err != nil {
			t.Fatalf("TranslateCompactV2ToGentleAI failed: %v", err)
		}
		var doc gentleAIReviewerPayload
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if doc.Findings[0].Location != "path/to/new.go:10-20" {
			t.Errorf("location = %q, want path/to/new.go:10-20", doc.Findings[0].Location)
		}
		if len(doc.Findings[0].ProofRefs) != 2 || doc.Findings[0].ProofRefs[0] != "path/to/new.go:10-20" || doc.Findings[0].ProofRefs[1] != "path/to/other.go:5" {
			t.Errorf("proof_refs = %v", doc.Findings[0].ProofRefs)
		}
		if len(doc.Inspection.Paths) != 1 || doc.Inspection.Paths[0] != "path/to/new.go" {
			t.Errorf("inspection.paths = %v, want [path/to/new.go]", doc.Inspection.Paths)
		}

		// Unsafe string must NOT be stripped in TranslateCompactV2ToGentleAI.
		unsafeLR := LensResult{
			Lens:     "review-risk",
			Evidence: []string{"Inspected path/to/new.go:1."},
			Findings: []LensFinding{
				{
					ID:                "R1-002",
					Lens:              "review-risk",
					Location:          "candidate-created-path:../escape.go:1",
					Severity:          "WARNING",
					Claim:             "Unsafe path test.",
					EvidenceClass:     "deterministic",
					CausalDisposition: "introduced",
					ProofRefs:         []string{"candidate-created-path:/abs/path.go:1"},
				},
			},
		}
		unsafeOut, err := TranslateCompactV2ToGentleAI(unsafeLR, "review-risk", []string{"path/to/new.go"})
		if err != nil {
			t.Fatalf("TranslateCompactV2ToGentleAI unsafe failed: %v", err)
		}
		var unsafeDoc gentleAIReviewerPayload
		if err := json.Unmarshal(unsafeOut, &unsafeDoc); err != nil {
			t.Fatal(err)
		}
		if unsafeDoc.Findings[0].Location != "candidate-created-path:../escape.go:1" {
			t.Errorf("unsafe location was modified: %q", unsafeDoc.Findings[0].Location)
		}
		if unsafeDoc.Findings[0].ProofRefs[0] != "candidate-created-path:/abs/path.go:1" {
			t.Errorf("unsafe proof_ref was modified: %q", unsafeDoc.Findings[0].ProofRefs[0])
		}
	})

	t.Run("parseOrTranslateLensPayload normalizes compact-v2 and native payloads preserving unknown fields", func(t *testing.T) {
		compact := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"candidate-created-path:path/to/new.go:10-20","severity":"WARNING","claim":"New file check","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["candidate-created-path:path/to/new.go:10-20"]}],"evidence":["Inspected path/to/new.go:10-20"]}]}}`)
		lrC, outC, err := parseOrTranslateLensPayload("review-risk", compact, []string{"path/to/new.go"})
		if err != nil {
			t.Fatalf("compact parseOrTranslateLensPayload failed: %v", err)
		}
		if lrC.Findings[0].Location != "path/to/new.go:10-20" || lrC.Findings[0].ProofRefs[0] != "path/to/new.go:10-20" {
			t.Errorf("compact LensResult not normalized: %+v", lrC.Findings[0])
		}
		var docC gentleAIReviewerPayload
		if err := json.Unmarshal(outC, &docC); err != nil {
			t.Fatal(err)
		}
		if docC.Findings[0].Location != "path/to/new.go:10-20" || docC.Findings[0].ProofRefs[0] != "path/to/new.go:10-20" {
			t.Errorf("compact translated payload not normalized: %+v", docC.Findings[0])
		}

		native := []byte(`{"evidence":["Inspected path/to/new.go:10-20"],"findings":[{"id":"R1-001","lens":"review-risk","location":"candidate-created-path:path/to/new.go:10-20","severity":"WARNING","claim":"New file check","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["candidate-created-path:path/to/new.go:10-20"],"extra_finding_field":"keep-me"}],"inspection":{"paths":["path/to/new.go"],"status":"completed"},"extra_top_field":"preserve-me"}`)
		lrN, outN, err := parseOrTranslateLensPayload("review-risk", native, []string{"path/to/new.go"})
		if err != nil {
			t.Fatalf("native parseOrTranslateLensPayload failed: %v", err)
		}
		if lrN.Findings[0].Location != "path/to/new.go:10-20" || lrN.Findings[0].ProofRefs[0] != "path/to/new.go:10-20" {
			t.Errorf("native LensResult not normalized: %+v", lrN.Findings[0])
		}
		var rawDoc map[string]any
		if err := json.Unmarshal(outN, &rawDoc); err != nil {
			t.Fatal(err)
		}
		if rawDoc["extra_top_field"] != "preserve-me" {
			t.Errorf("unknown top-level field dropped: %#v", rawDoc)
		}
		f0 := rawDoc["findings"].([]any)[0].(map[string]any)
		if f0["extra_finding_field"] != "keep-me" {
			t.Errorf("unknown finding field dropped: %#v", f0)
		}
		if f0["location"] != "path/to/new.go:10-20" || f0["proof_refs"].([]any)[0] != "path/to/new.go:10-20" {
			t.Errorf("native normalized payload mismatch: %#v", f0)
		}

		// Fail-closed: unsafe candidate-created-path or bare unsafe paths in location or proof_refs are rejected.
		unsafeCases := []struct {
			name string
			raw  []byte
		}{
			{"compact unsafe location traversal", []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"candidate-created-path:../escape.go:1","severity":"WARNING","claim":"Escape","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"evidence":["Inspected app.go:1"]}]}}`)},
			{"compact unsafe location absolute", []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"candidate-created-path:/abs/path.go:1","severity":"WARNING","claim":"Abs","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"evidence":["Inspected app.go:1"]}]}}`)},
			{"compact bare location traversal", []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"../escape.go:1","severity":"WARNING","claim":"Escape","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"evidence":["Inspected app.go:1"]}]}}`)},
			{"compact bare location absolute", []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"/abs/path.go:1","severity":"WARNING","claim":"Abs","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"evidence":["Inspected app.go:1"]}]}}`)},
			{"compact bare proof_ref traversal", []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"app.go:1","severity":"WARNING","claim":"Escape","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["../escape.go:1"]}],"evidence":["Inspected app.go:1"]}]}}`)},
			{"compact bare proof_ref absolute", []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"app.go:1","severity":"WARNING","claim":"Abs","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["/abs/path.go:1"]}],"evidence":["Inspected app.go:1"]}]}}`)},
			{"native unsafe location traversal", []byte(`{"evidence":["Inspected app.go:1"],"findings":[{"id":"R1-001","lens":"review-risk","location":"candidate-created-path:../escape.go:1","severity":"WARNING","claim":"Escape","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"inspection":{"paths":["app.go"],"status":"completed"}}`)},
			{"native unsafe proof_ref absolute", []byte(`{"evidence":["Inspected app.go:1"],"findings":[{"id":"R1-001","lens":"review-risk","location":"app.go:1","severity":"WARNING","claim":"Abs","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["candidate-created-path:/abs/path.go:1"]}],"inspection":{"paths":["app.go"],"status":"completed"}}`)},
			{"native bare location traversal", []byte(`{"evidence":["Inspected app.go:1"],"findings":[{"id":"R1-001","lens":"review-risk","location":"../escape.go:1","severity":"WARNING","claim":"Escape","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"inspection":{"paths":["app.go"],"status":"completed"}}`)},
			{"native bare location absolute", []byte(`{"evidence":["Inspected app.go:1"],"findings":[{"id":"R1-001","lens":"review-risk","location":"/abs/path.go:1","severity":"WARNING","claim":"Abs","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["app.go:1"]}],"inspection":{"paths":["app.go"],"status":"completed"}}`)},
			{"native bare proof_ref traversal", []byte(`{"evidence":["Inspected app.go:1"],"findings":[{"id":"R1-001","lens":"review-risk","location":"app.go:1","severity":"WARNING","claim":"Escape","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["../escape.go:1"]}],"inspection":{"paths":["app.go"],"status":"completed"}}`)},
			{"native bare proof_ref absolute", []byte(`{"evidence":["Inspected app.go:1"],"findings":[{"id":"R1-001","lens":"review-risk","location":"app.go:1","severity":"WARNING","claim":"Abs","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["/abs/path.go:1"]}],"inspection":{"paths":["app.go"],"status":"completed"}}`)},
		}
		for _, tc := range unsafeCases {
			t.Run("fail_closed/"+tc.name, func(t *testing.T) {
				if _, _, err := parseOrTranslateLensPayload("review-risk", tc.raw, []string{"app.go"}); err == nil {
					t.Fatalf("expected unsafe payload %s to be rejected fail-closed", tc.name)
				}
			})
		}
	})

	t.Run("parseOrTranslateLensPayload accepts and normalizes leading dot-slash before validation", func(t *testing.T) {
		compactDot := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"./pkg/foo.go:10","severity":"WARNING","claim":"Dot-slash location","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["./pkg/foo.go:10","candidate-created-path:./pkg/new.go:10-20"]}],"evidence":["Inspected ./pkg/foo.go:10"]}]}}`)
		lrC, outC, err := parseOrTranslateLensPayload("review-risk", compactDot, []string{"pkg/foo.go", "pkg/new.go"})
		if err != nil {
			t.Fatalf("compact dot-slash payload rejected: %v", err)
		}
		if lrC.Findings[0].Location != "pkg/foo.go:10" {
			t.Errorf("compact lr location = %q, want pkg/foo.go:10", lrC.Findings[0].Location)
		}
		if len(lrC.Findings[0].ProofRefs) != 2 || lrC.Findings[0].ProofRefs[0] != "pkg/foo.go:10" || lrC.Findings[0].ProofRefs[1] != "pkg/new.go:10-20" {
			t.Errorf("compact lr proof_refs = %v, want [pkg/foo.go:10 pkg/new.go:10-20]", lrC.Findings[0].ProofRefs)
		}
		var docC gentleAIReviewerPayload
		if err := json.Unmarshal(outC, &docC); err != nil {
			t.Fatal(err)
		}
		if docC.Findings[0].Location != "pkg/foo.go:10" || docC.Findings[0].ProofRefs[0] != "pkg/foo.go:10" || docC.Findings[0].ProofRefs[1] != "pkg/new.go:10-20" {
			t.Errorf("compact out payload not normalized: %+v", docC.Findings[0])
		}

		nativeDot := []byte(`{"evidence":["Inspected pkg/new.go:10-20"],"findings":[{"id":"R1-001","lens":"review-risk","location":"candidate-created-path:./pkg/new.go:10-20","severity":"WARNING","claim":"Dot-slash native","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["./pkg/foo.go:10","candidate-created-path:./pkg/new.go:10-20"],"extra_finding_field":"keep-me"}],"inspection":{"paths":["pkg/foo.go","pkg/new.go"],"status":"completed"},"extra_top_field":"preserve-me"}`)
		lrN, outN, err := parseOrTranslateLensPayload("review-risk", nativeDot, []string{"pkg/foo.go", "pkg/new.go"})
		if err != nil {
			t.Fatalf("native dot-slash payload rejected: %v", err)
		}
		if lrN.Findings[0].Location != "pkg/new.go:10-20" {
			t.Errorf("native lr location = %q, want pkg/new.go:10-20", lrN.Findings[0].Location)
		}
		if len(lrN.Findings[0].ProofRefs) != 2 || lrN.Findings[0].ProofRefs[0] != "pkg/foo.go:10" || lrN.Findings[0].ProofRefs[1] != "pkg/new.go:10-20" {
			t.Errorf("native lr proof_refs = %v, want [pkg/foo.go:10 pkg/new.go:10-20]", lrN.Findings[0].ProofRefs)
		}
		var rawDoc map[string]any
		if err := json.Unmarshal(outN, &rawDoc); err != nil {
			t.Fatal(err)
		}
		if rawDoc["extra_top_field"] != "preserve-me" {
			t.Errorf("unknown top-level field dropped: %#v", rawDoc)
		}
		f0 := rawDoc["findings"].([]any)[0].(map[string]any)
		if f0["extra_finding_field"] != "keep-me" {
			t.Errorf("unknown finding field dropped: %#v", f0)
		}
		prs := f0["proof_refs"].([]any)
		if f0["location"] != "pkg/new.go:10-20" || prs[0] != "pkg/foo.go:10" || prs[1] != "pkg/new.go:10-20" {
			t.Errorf("native out payload not normalized: %#v", f0)
		}
	})
}

func TestGentleAIRecordLensTransmitsNormalizedPathsOnStdin(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.MkdirAll(filepath.Join(repo, "pkg"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "pkg", "foo.go"), []byte("package pkg\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "pkg", "new.go"), []byte("package pkg\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")

	cases := []struct {
		name    string
		lineage string
		payload []byte
	}{
		{
			name:    "compact-v2",
			lineage: "review-1111222233334444",
			payload: []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[{"id":"R1-001","lens":"review-risk","location":"./pkg/foo.go:10","severity":"WARNING","claim":"Check dot-slash normalization","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["./pkg/foo.go:10","candidate-created-path:./pkg/new.go:10-20"]}],"evidence":["Inspected pkg/foo.go:10 and pkg/new.go:10-20"]}]}}`),
		},
		{
			name:    "native",
			lineage: "review-5555666677778888",
			payload: []byte(`{"evidence":["Inspected pkg/foo.go:10 and pkg/new.go:10-20"],"findings":[{"id":"R1-001","lens":"review-risk","location":"candidate-created-path:./pkg/new.go:10-20","severity":"WARNING","claim":"Check native dot-slash normalization","evidence_class":"deterministic","causal_disposition":"introduced","proof_refs":["./pkg/foo.go:10","candidate-created-path:./pkg/new.go:10-20"]}],"inspection":{"paths":["pkg/foo.go","pkg/new.go"],"status":"completed"}}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &gentleAISession{
				LineageID:         tc.lineage,
				TargetIdentity:    "target-norm",
				RepositoryContext: "rctx-norm",
				Revision:          "rev-norm",
				HeadSHA:           "abc123",
				Lenses:            []string{"review-risk"},
				ChangedPaths:      []string{"pkg/foo.go", "pkg/new.go"},
				Subjects:          []gentleAIArtifactSubject{{Lens: "risk", SelectedOrder: 1, SubjectHash: "sub-risk"}},
				RecordedLenses:    map[string]LensResult{},
				Status:            "frozen",
				CreatedAt:         "2026-12-26T17:00:00Z",
			}
			if _, err := saveGentleAISession(repo, sess); err != nil {
				t.Fatal(err)
			}

			binDir := t.TempDir()
			capturedFile := filepath.Join(binDir, "stdin.json")
			mockBin := filepath.Join(binDir, "gentle-ai")
			script := "#!/bin/sh\nset -eu\n" +
				"verb=\"${2:-}\"\n" +
				"case \"$verb\" in\n" +
				"  capture-result)\n" +
				"    cat > " + shellSingleQuote(capturedFile) + "\n" +
				"    printf '%s\\n' '{\"schema\":\"gentle-ai.review-result-artifact/v2\",\"lens\":\"risk\",\"recorded\":true}'\n" +
				"    ;;\n" +
				"  *)\n" +
				"    printf '%s\\n' '{}'\n" +
				"    ;;\n" +
				"esac\n"
			if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			if _, err := gentleAIRecordLens(mockBin, repo, tc.lineage, "review-risk", tc.payload); err != nil {
				t.Fatalf("gentleAIRecordLens(%s) failed: %v", tc.name, err)
			}

			stdinBytes, err := os.ReadFile(capturedFile)
			if err != nil {
				t.Fatalf("read captured stdin: %v", err)
			}
			stdinStr := string(stdinBytes)
			if strings.Contains(stdinStr, "candidate-created-path:") {
				t.Errorf("transmitted stdin still contains candidate-created-path:\n%s", stdinStr)
			}
			if strings.Contains(stdinStr, `"./`) {
				t.Errorf("transmitted stdin still contains leading ./:\n%s", stdinStr)
			}
			var doc gentleAIReviewerPayload
			if err := json.Unmarshal(stdinBytes, &doc); err != nil {
				t.Fatalf("unmarshal captured stdin: %v\n%s", err, stdinStr)
			}
			if len(doc.Findings) != 1 {
				t.Fatalf("expected 1 finding, got %d", len(doc.Findings))
			}
			f := doc.Findings[0]
			if strings.HasPrefix(f.Location, "./") || strings.HasPrefix(f.Location, "candidate-created-path:") {
				t.Errorf("location not normalized: %q", f.Location)
			}
			if len(f.ProofRefs) != 2 || f.ProofRefs[0] != "pkg/foo.go:10" || f.ProofRefs[1] != "pkg/new.go:10-20" {
				t.Errorf("proof_refs not normalized: %v", f.ProofRefs)
			}
		})
	}
}

func TestGentleAIFreezeLensContextBudgetExceededHint(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# init\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	gitExec(t, repo, "checkout", "-b", "feat/big-diff")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "feat: app")

	mockBin := filepath.Join(t.TempDir(), "gentle-ai")
	script := `#!/bin/sh
set -eu
verb="${2:-}"
case "$verb" in
  status)
    printf '%s\n' '{"action":"proceed","next_transition":{"action":"review.start","reason_code":"ready","execute":{"arguments":{"target":"target-big-001","target-evidence":"ev-001","projection":"committed_range","base-ref":"HEAD~1","lineage":"review-1122334455667788"}}}}'
    ;;
  start)
    echo 'lens_context_budget_exceeded: candidate diff exceeds per-lens context budget' >&2
    exit 1
    ;;
  *)
    exit 1
    ;;
esac
`
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := gentleAIFreeze(mockBin, repo, "HEAD~1", true, []string{"review-risk"}, "large candidate", 0, "")
	if err == nil {
		t.Fatal("expected lens_context_budget_exceeded error")
	}
	msg := err.Error()
	for _, want := range []string{
		"lens_context_budget_exceeded",
		"~400",
		"chronological",
		"slice branch",
		"delete",
	} {
		if !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
}

func TestGentleAIAcknowledgeStaleHeadWarning(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	ResetProbeCache()

	repo := t.TempDir()
	gitExec(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644)
	gitExec(t, repo, "add", ".")
	gitExec(t, repo, "commit", "-m", "chore: init")
	headCmd1 := exec.Command("git", "rev-parse", "HEAD")
	headCmd1.Dir = repo
	head1Bytes, err := headCmd1.Output()
	if err != nil {
		t.Fatal(err)
	}
	head1 := strings.TrimSpace(string(head1Bytes))

	binDir := t.TempDir()
	mockBin := filepath.Join(binDir, "gentle-ai")
	script := `#!/bin/sh
set -eu
verb="${2:-}"
case "$verb" in
  capabilities)
    printf '%s\n' '{"package":{"name":"gentle-ai","version":"5.2.0"},"operations":["review.assess","review.start","review.ack"],"features":{"mandatory":[{"name":"compact_v2_authority","supported":true}]}}'
    ;;
  mode)
    printf '{"status":{"effective":"on","source":"default"}}\n'
    ;;
  acknowledge-approved)
    printf '{"action":"acknowledged","authority":"burned"}\n'
    ;;
  *)
    printf '{}\n'
    ;;
esac
`
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", mockBin)

	// 1. Matching HEAD -> no stale warning.
	sessMatch := &gentleAISession{
		LineageID:           "review-aaaaaaaaaaaaaaaa",
		TargetIdentity:      "target-1",
		Status:              "approved",
		HeadSHA:             head1,
		CreatedAt:           "2026-12-31T10:00:00Z",
		Lenses:              []string{"review-risk"},
		RecordedLenses:      map[string]LensResult{},
		AckTarget:           "target-1",
		AckExpectedRevision: "rev-1",
		AckToken:            "tok-1",
	}
	if _, err := saveGentleAISession(repo, sessMatch); err != nil {
		t.Fatal(err)
	}
	ackedMatch, err := gentleAIAcknowledge(mockBin, repo, sessMatch.LineageID)
	if err != nil {
		t.Fatalf("gentleAIAcknowledge matching HEAD failed: %v", err)
	}
	if ackedMatch.StaleHeadWarning != "" {
		t.Fatalf("expected empty StaleHeadWarning when HEAD == HeadSHA, got %q", ackedMatch.StaleHeadWarning)
	}

	// 2. Advance HEAD after freeze -> StaleHeadWarning names both short SHAs (direct + RunCLI JSON + pretty).
	_ = os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc v2() {}\n"), 0o644)
	gitExec(t, repo, "add", "app.go")
	gitExec(t, repo, "commit", "-m", "feat: unreviewed commit")
	headCmd2 := exec.Command("git", "rev-parse", "HEAD")
	headCmd2.Dir = repo
	head2Bytes, err := headCmd2.Output()
	if err != nil {
		t.Fatal(err)
	}
	head2 := strings.TrimSpace(string(head2Bytes))

	sessDrift := &gentleAISession{
		LineageID:           "review-bbbbbbbbbbbbbbbb",
		TargetIdentity:      "target-2",
		Status:              "approved",
		HeadSHA:             head1,
		CreatedAt:           "2026-12-31T10:01:00Z",
		Lenses:              []string{"review-risk"},
		RecordedLenses:      map[string]LensResult{},
		AckTarget:           "target-2",
		AckExpectedRevision: "rev-2",
		AckToken:            "tok-2",
	}
	if _, err := saveGentleAISession(repo, sessDrift); err != nil {
		t.Fatal(err)
	}
	ackedDrift := runCLIJSON[Receipt](t, "ack", "--cwd", repo, "--lineage", sessDrift.LineageID, "--json")
	if ackedDrift.Status != "acknowledged" {
		t.Fatalf("expected acknowledged status, got %+v", ackedDrift)
	}
	if !strings.Contains(ackedDrift.StaleHeadWarning, shortRef(head2)) || !strings.Contains(ackedDrift.StaleHeadWarning, shortRef(head1)) {
		t.Fatalf("expected StaleHeadWarning to name %s and %s, got %q", shortRef(head2), shortRef(head1), ackedDrift.StaleHeadWarning)
	}

	// FastStatus must report "stale" (not "acknowledged") when gentle-ai session HeadSHA lags HEAD.
	if got := FastStatus(repo); got != "stale" {
		t.Fatalf("FastStatus on drifted gentle-ai acknowledged session = %q, want stale", got)
	}

	// Pretty output of ack must surface Warning row.
	t.Setenv("NO_COLOR", "1")
	sessPretty := &gentleAISession{
		LineageID:           "review-cccccccccccccccc",
		TargetIdentity:      "target-3",
		Status:              "approved",
		HeadSHA:             head1,
		CreatedAt:           "2026-12-31T10:02:00Z",
		Lenses:              []string{"review-risk"},
		RecordedLenses:      map[string]LensResult{},
		AckTarget:           "target-3",
		AckExpectedRevision: "rev-3",
		AckToken:            "tok-3",
	}
	if _, err := saveGentleAISession(repo, sessPretty); err != nil {
		t.Fatal(err)
	}
	prettyOut, err := captureStdoutRDD(t, func() error {
		return RunCLI([]string{"ack", "--cwd", repo, "--lineage", sessPretty.LineageID, "--pretty"})
	})
	if err != nil {
		t.Fatalf("RunCLI ack --pretty failed: %v", err)
	}
	if !strings.Contains(prettyOut, "Warning") || !strings.Contains(prettyOut, shortRef(head2)) || !strings.Contains(prettyOut, shortRef(head1)) {
		t.Fatalf("expected pretty ack output to contain Warning and both short SHAs, got:\n%s", prettyOut)
	}
}
