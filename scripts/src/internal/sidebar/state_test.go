package sidebar

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gentle-odd/internal/rdd"
	"gentle-odd/internal/telemetry"
)

func TestParseTaskLineCheckboxAndODDFormats(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantOK     bool
		wantID     string
		wantTitle  string
		wantStatus string
	}{
		{
			name:       "checkbox_done_pipe",
			line:       "- [x] T1 | S1 | delegated | Live state + usage | done",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Live state + usage",
			wantStatus: "done",
		},
		{
			name:       "checkbox_uppercase_X",
			line:       "- [X] T2: Uppercase checked",
			wantOK:     true,
			wantID:     "T2",
			wantTitle:  "Uppercase checked",
			wantStatus: "done",
		},
		{
			name:       "checkbox_unchecked_in_progress",
			line:       "- [ ] T3 | S2 | inline | Build renderer | status: in_progress",
			wantOK:     true,
			wantID:     "T3",
			wantTitle:  "Build renderer",
			wantStatus: "in_progress",
		},
		{
			name:       "checkbox_unchecked_skipped",
			line:       "- [ ] T4 [skipped]: Skipped checkbox task",
			wantOK:     true,
			wantID:     "T4",
			wantTitle:  "Skipped checkbox task",
			wantStatus: "skipped",
		},
		{
			name:       "checkbox_unchecked_failed",
			line:       "- [ ] T5 | S1 | failed | Failed checkbox task",
			wantOK:     true,
			wantID:     "T5",
			wantTitle:  "Failed checkbox task",
			wantStatus: "failed",
		},
		{
			name:       "odd_bracket_done",
			line:       "- T1 [S1, S2] [delegated] [done]: Description of task one",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Description of task one",
			wantStatus: "done",
		},
		{
			name:       "odd_bracket_in_progress",
			line:       "- T2 [S1] [inline] [in_progress]: Active task description",
			wantOK:     true,
			wantID:     "T2",
			wantTitle:  "Active task description",
			wantStatus: "in_progress",
		},
		{
			name:       "odd_bracket_in_progress_hyphenated",
			line:       "- T2 [S1] [in-progress]: Hyphenated progress status",
			wantOK:     true,
			wantID:     "T2",
			wantTitle:  "Hyphenated progress status",
			wantStatus: "in_progress",
		},
		{
			name:       "odd_bracket_pending",
			line:       "- T3 [S1] [pending]: Pending task description",
			wantOK:     true,
			wantID:     "T3",
			wantTitle:  "Pending task description",
			wantStatus: "pending",
		},
		{
			name:       "odd_bracket_skipped",
			line:       "- T4 [skipped]: Optional cleanup skipped",
			wantOK:     true,
			wantID:     "T4",
			wantTitle:  "Optional cleanup skipped",
			wantStatus: "skipped",
		},
		{
			name:       "odd_bracket_failed",
			line:       "- T5 [failed]: Build verification failed",
			wantOK:     true,
			wantID:     "T5",
			wantTitle:  "Build verification failed",
			wantStatus: "failed",
		},
		{
			name:       "odd_bracket_unknown_maps_to_pending",
			line:       "- T6 [S1] [queued]: Unknown status maps to pending",
			wantOK:     true,
			wantID:     "T6",
			wantTitle:  "Unknown status maps to pending",
			wantStatus: "pending",
		},
		{
			name:       "odd_missing_status_maps_to_pending",
			line:       "- T7: Plain task without status",
			wantOK:     true,
			wantID:     "T7",
			wantTitle:  "Plain task without status",
			wantStatus: "pending",
		},
		{
			name:       "odd_status_words_inside_title_do_not_override",
			line:       "- T8 [S1] [pending]: Fix failed login when done or skipped",
			wantOK:     true,
			wantID:     "T8",
			wantTitle:  "Fix failed login when done or skipped",
			wantStatus: "pending",
		},
		{
			name:       "odd_preserves_title_brackets_after_colon",
			line:       "- T9 [S1] [done]: [UI] Align sidebar header",
			wantOK:     true,
			wantID:     "T9",
			wantTitle:  "[UI] Align sidebar header",
			wantStatus: "done",
		},
		{
			name:       "odd_pipe_done",
			line:       "- T1 | S1 | done | Pipe separated done task",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Pipe separated done task",
			wantStatus: "done",
		},
		{
			name:       "odd_pipe_in_progress",
			line:       "- T2 | S1, S2 | delegated | in_progress | Pipe separated active task",
			wantOK:     true,
			wantID:     "T2",
			wantTitle:  "Pipe separated active task",
			wantStatus: "in_progress",
		},
		{
			name:       "odd_pipe_skipped",
			line:       "- T3 | S1 | skipped | Pipe separated skipped task",
			wantOK:     true,
			wantID:     "T3",
			wantTitle:  "Pipe separated skipped task",
			wantStatus: "skipped",
		},
		{
			name:       "odd_pipe_failed",
			line:       "- T4 | S1 | failed | Pipe separated failed task",
			wantOK:     true,
			wantID:     "T4",
			wantTitle:  "Pipe separated failed task",
			wantStatus: "failed",
		},
		{
			name:       "odd_pipe_missing_status",
			line:       "- T5 | S1 | Pipe without explicit status",
			wantOK:     true,
			wantID:     "T5",
			wantTitle:  "Pipe without explicit status",
			wantStatus: "pending",
		},
		{
			name:   "non_task_note_bullet_ignored",
			line:   "- Note: remember to run vet",
			wantOK: false,
		},
		{
			name:   "non_task_spec_bullet_ignored",
			line:   "- S1: spec reference is not a task",
			wantOK: false,
		},
		{
			name:   "plain_prose_ignored",
			line:   "Some explanatory paragraph under Tasks.",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseTaskLine(tc.line)
			if ok != tc.wantOK {
				t.Fatalf("parseTaskLine(%q) ok=%v, want %v (got=%+v)", tc.line, ok, tc.wantOK, got)
			}
			if !tc.wantOK {
				return
			}
			if got.ID != tc.wantID || got.Title != tc.wantTitle || got.Status != tc.wantStatus {
				t.Fatalf("parseTaskLine(%q) = %+v, want {ID:%q Title:%q Status:%q}", tc.line, got, tc.wantID, tc.wantTitle, tc.wantStatus)
			}
		})
	}
}

func TestParseTaskLineParenthesizedAndBareStatusFormats(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantOK     bool
		wantID     string
		wantTitle  string
		wantStatus string
	}{
		{
			name:       "paren_delegated_bare_done_emdash_backtick",
			line:       "- T1 [S3, S1] (delegated) done — `8abb54b` Fix transcript meter",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Fix transcript meter",
			wantStatus: "done",
		},
		{
			name:       "paren_inline_plus_verify_bare_done_emdash",
			line:       "- T3 [S1, S2, S3] (inline+verify) done — Separate work-unit commits",
			wantOK:     true,
			wantID:     "T3",
			wantTitle:  "Separate work-unit commits",
			wantStatus: "done",
		},
		{
			name:       "paren_inline_bare_in_progress_emdash",
			line:       "- T4 [S1, S2] (inline) in_progress — Run rdd assess",
			wantOK:     true,
			wantID:     "T4",
			wantTitle:  "Run rdd assess",
			wantStatus: "in_progress",
		},
		{
			name:       "paren_delegated_bare_pending_hyphen",
			line:       "- T5 (delegated) pending - Wait for user",
			wantOK:     true,
			wantID:     "T5",
			wantTitle:  "Wait for user",
			wantStatus: "pending",
		},
		{
			name:       "paren_combined_delegated_done_emdash",
			line:       "- T6 (delegated, done) — Completed slice",
			wantOK:     true,
			wantID:     "T6",
			wantTitle:  "Completed slice",
			wantStatus: "done",
		},
		{
			name:       "paren_inline_bare_skipped_colon",
			line:       "- T7 [S1] (inline) skipped: Not needed",
			wantOK:     true,
			wantID:     "T7",
			wantTitle:  "Not needed",
			wantStatus: "skipped",
		},
		{
			name:       "paren_delegated_bare_failed_emdash",
			line:       "- T8 [S1] (delegated) failed — Worker blocked",
			wantOK:     true,
			wantID:     "T8",
			wantTitle:  "Worker blocked",
			wantStatus: "failed",
		},
		{
			name:       "paren_delegated_plus_verify_hyphenated_in_progress_endash",
			line:       "- T9 [S1] (delegated+verify) in-progress – En-dash separator",
			wantOK:     true,
			wantID:     "T9",
			wantTitle:  "En-dash separator",
			wantStatus: "in_progress",
		},
		{
			name:       "paren_delegated_bare_done_pipe",
			line:       "- T10 (delegated) done | Pipe separated title",
			wantOK:     true,
			wantID:     "T10",
			wantTitle:  "Pipe separated title",
			wantStatus: "done",
		},
		{
			name:       "checkbox_paren_inline_bare_in_progress",
			line:       "- [ ] T11 (inline) in_progress — Checkbox with parens and bare status",
			wantOK:     true,
			wantID:     "T11",
			wantTitle:  "Checkbox with parens and bare status",
			wantStatus: "in_progress",
		},
		{
			name:       "safety_arbitrary_paren_wip_feature_preserved",
			line:       "- T1 (WIP feature name) Build foo",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "(WIP feature name) Build foo",
			wantStatus: "pending",
		},
		{
			name:       "safety_arbitrary_paren_macos_preserved",
			line:       "- T1 (macOS) Fix launch",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "(macOS) Fix launch",
			wantStatus: "pending",
		},
		{
			name:       "safety_arbitrary_paren_after_spec_tag_preserved",
			line:       "- T1 [S1] (macOS) Fix launch",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "(macOS) Fix launch",
			wantStatus: "pending",
		},
		{
			name:       "safety_bare_done_starting_sentence_not_stripped",
			line:       "- T1 [S1] Done right away fix",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Done right away fix",
			wantStatus: "pending",
		},
		{
			name:       "safety_bare_failed_starting_sentence_not_stripped",
			line:       "- T1 [S1] Failed login screen redesign",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Failed login screen redesign",
			wantStatus: "pending",
		},
		{
			name:       "safety_bare_done_without_metadata_tag_not_stripped",
			line:       "- T1 Done — Not preceded by metadata tag",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Done — Not preceded by metadata tag",
			wantStatus: "pending",
		},
		{
			name:       "safety_mixed_known_and_unknown_paren_preserved",
			line:       "- T1 (done, custom note) — Mixed unknown paren phrase preserved",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "(done, custom note) — Mixed unknown paren phrase preserved",
			wantStatus: "pending",
		},
		{
			name:       "explicit_bracket_status_not_overwritten_by_bare_status_in_title",
			line:       "- T1 [S1] [done] failed: handle timeout",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "failed: handle timeout",
			wantStatus: "done",
		},
		{
			name:       "explicit_paren_status_not_overwritten_by_bare_status_in_title",
			line:       "- T1 (delegated, done) failed: handle timeout",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "failed: handle timeout",
			wantStatus: "done",
		},
		{
			name:       "nested_balanced_parens_in_status_tag",
			line:       "- T1 (done (verified)) — Fix bug",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Fix bug",
			wantStatus: "done",
		},
		{
			name:       "unbalanced_open_parens_degrades_gracefully",
			line:       "- T1 (done (verified — Fix bug",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "(done (verified — Fix bug",
			wantStatus: "pending",
		},
		{
			name:       "partially_unbalanced_nested_parens_not_misstripped",
			line:       "- T1 (done (verified) — Fix bug",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "(done (verified) — Fix bug",
			wantStatus: "pending",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseTaskLine(tc.line)
			if ok != tc.wantOK {
				t.Fatalf("parseTaskLine(%q) ok=%v, want %v (got=%+v)", tc.line, ok, tc.wantOK, got)
			}
			if !tc.wantOK {
				return
			}
			if got.ID != tc.wantID || got.Title != tc.wantTitle || got.Status != tc.wantStatus {
				t.Fatalf("parseTaskLine(%q) = %+v, want {ID:%q Title:%q Status:%q}", tc.line, got, tc.wantID, tc.wantTitle, tc.wantStatus)
			}
		})
	}
}

func TestParseFeatureTasksMixedFormats(t *testing.T) {
	root := t.TempDir()
	tasksDir := filepath.Join(root, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `# Feature X

## Specs
- S1: something

## Tasks
- T1 [S1] [delegated] [done]: First task
- T2 [S1] [inline] [in_progress]: Second task
- [x] T3 | S1 | Third task | done
- T4 [skipped]: Fourth task
- T5 [failed]: Fifth task
- Note: ignored bullet

## Log
- L1: ignored log entry
`
	if err := os.WriteFile(filepath.Join(tasksDir, "mixed.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ft := ParseFeatureTasks(root)
	if ft == nil {
		t.Fatal("ParseFeatureTasks returned nil")
	}
	if ft.Done != 2 || ft.Total != 5 || len(ft.Items) != 5 {
		t.Fatalf("got done=%d total=%d items=%+v, want done=2 total=5", ft.Done, ft.Total, ft.Items)
	}
	wantStatuses := []string{"done", "in_progress", "done", "skipped", "failed"}
	for i, want := range wantStatuses {
		if ft.Items[i].Status != want {
			t.Errorf("item[%d].Status = %q, want %q", i, ft.Items[i].Status, want)
		}
	}
}

func TestParseFeatureTasksParenthesizedFormats(t *testing.T) {
	root := t.TempDir()
	tasksDir := filepath.Join(root, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `# Feature Parenthesized

## Specs
- S1: spec one

## Tasks
- T1 [S3, S1] (delegated) done — ` + "`8abb54b`" + ` Fix transcript meter
- T2 [S1] (inline+verify) done — Separate work-unit commits
- T3 [S1] (inline) in_progress — Run rdd assess
- T4 (delegated) pending - Wait for user
- T5 (macOS) Fix launch

## Log
- L1: created
`
	if err := os.WriteFile(filepath.Join(tasksDir, "paren.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ft := ParseFeatureTasks(root)
	if ft == nil {
		t.Fatal("ParseFeatureTasks returned nil")
	}
	if ft.Done != 2 || ft.Total != 5 || len(ft.Items) != 5 {
		t.Fatalf("got done=%d total=%d items=%+v, want done=2 total=5", ft.Done, ft.Total, ft.Items)
	}
	want := []TaskItem{
		{ID: "T1", Status: "done", Title: "Fix transcript meter"},
		{ID: "T2", Status: "done", Title: "Separate work-unit commits"},
		{ID: "T3", Status: "in_progress", Title: "Run rdd assess"},
		{ID: "T4", Status: "pending", Title: "Wait for user"},
		{ID: "T5", Status: "pending", Title: "(macOS) Fix launch"},
	}
	for i, w := range want {
		if ft.Items[i] != w {
			t.Errorf("item[%d] = %+v, want %+v", i, ft.Items[i], w)
		}
	}
}

func TestParseTaskLineRealWorldMarkdownAndTableFormats(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantOK     bool
		wantID     string
		wantTitle  string
		wantStatus string
	}{
		// Format A (audit-v163-improvements.md style)
		{
			name:       "format_a_backtick_id_surfaces_fallback_commit_sha",
			line:       "- `T1` (`S1`, `S2`) | route: `delegated` | status: `done` | surfaces: `runner/runner.go`, `runner/runner_test.go` | commit: `05e0f1b`",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "`runner/runner.go`, `runner/runner_test.go`",
			wantStatus: "done",
		},
		{
			name:       "format_a_backtick_spec_range_in_progress",
			line:       "- `T3` (`S1`–`S3`) | route: `inline + delegated (gentle-ai-verify)` | status: `in_progress` | full `-race` suite, `CGO_ENABLED=0` build | evidence: pending",
			wantOK:     true,
			wantID:     "T3",
			wantTitle:  "full `-race` suite, `CGO_ENABLED=0` build",
			wantStatus: "in_progress",
		},
		{
			name:       "format_a_finding_ranges_done",
			line:       "- `T5` (`R1-001`–`R1-003`, `R3-001`–`R3-002`) | route: `delegated` | status: `done` | closed all 5 RDD 4R findings | commit: `a1b8bfb`",
			wantOK:     true,
			wantID:     "T5",
			wantTitle:  "closed all 5 RDD 4R findings",
			wantStatus: "done",
		},
		{
			name:       "format_a_parenthesized_release_label_pending",
			line:       "- `T7` (Release `v1.6.4`) | route: `inline + delegated (bump & verify)` | status: `pending` | `rdd ack`, ff-merge to `main` | evidence: pending",
			wantOK:     true,
			wantID:     "T7",
			wantTitle:  "(Release `v1.6.4`)",
			wantStatus: "pending",
		},

		// Format B (cad-fullscreen-ux-fixes.md style)
		{
			name:       "format_b_middle_dot_done_with_sha",
			line:       "- `T1` (`S1, S2, S3`) · `delegated` · `done` · `96ee446` · Fullscreen shell, horizontal-scroll top pills",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Fullscreen shell, horizontal-scroll top pills",
			wantStatus: "done",
		},
		{
			name:       "format_b_middle_dot_alphanumeric_id_in_progress",
			line:       "- `T2a` (`S1, S4`) · `delegated` · `in_progress` · `e597e9b` · Block 3D perspective raycast camera sync",
			wantOK:     true,
			wantID:     "T2a",
			wantTitle:  "Block 3D perspective raycast camera sync",
			wantStatus: "in_progress",
		},
		{
			name:       "format_b_middle_dot_alphanumeric_finding_refs_pending",
			line:       "- `T6c` (`R2-006, R3-001`) · `delegated` · `pending` · Shared E2E fixture helper",
			wantOK:     true,
			wantID:     "T6c",
			wantTitle:  "Shared E2E fixture helper",
			wantStatus: "pending",
		},

		// Format C (emahusa-joints-assembly.md style)
		{
			name:       "format_c_t0_backticked_pipe_sha_plus_note",
			line:       "- `T0` | S3 | delegated | done | `8dab583` (UX Gate 4 artboards)",
			wantOK:     true,
			wantID:     "T0",
			wantTitle:  "(UX Gate 4 artboards)",
			wantStatus: "done",
		},
		{
			name:       "format_c_spec_range_endash",
			line:       "- `T4` | S1–S5 | delegated | done | Applied 3 polish fixes",
			wantOK:     true,
			wantID:     "T4",
			wantTitle:  "Applied 3 polish fixes",
			wantStatus: "done",
		},

		// Format D (Bold & nested Markdown wrappers)
		{
			name:       "format_d_bold_id_and_status",
			line:       "- **T1** (S1): Build auth | status: **done**",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Build auth",
			wantStatus: "done",
		},
		{
			name:       "format_d_nested_bold_backtick_id_and_status",
			line:       "- **`T2b`** | route: **inline** | status: **`in_progress`** | Wire sidebar",
			wantOK:     true,
			wantID:     "T2b",
			wantTitle:  "Wire sidebar",
			wantStatus: "in_progress",
		},

		// Format E (Markdown table rows)
		{
			name:       "format_e_table_row_done",
			line:       "| `T1` | `S1` | `delegated` | `done` | Parse backtick IDs |",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Parse backtick IDs",
			wantStatus: "done",
		},
		{
			name:       "format_e_table_row_alphanumeric_in_progress",
			line:       "| `T2a` | `S2` | `inline` | `in_progress` | Support table rows |",
			wantOK:     true,
			wantID:     "T2a",
			wantTitle:  "Support table rows",
			wantStatus: "in_progress",
		},

		// Negative / safety boundaries
		{
			name:   "safety_non_task_total_bullet_ignored",
			line:   "- Total: 5 items",
			wantOK: false,
		},
		{
			name:   "safety_non_task_the_bullet_ignored",
			line:   "- The parser skips prose",
			wantOK: false,
		},
		{
			name:   "safety_non_task_todo_backtick_ignored",
			line:   "- `TODO` not a task ID",
			wantOK: false,
		},
		{
			name:   "safety_table_header_ignored",
			line:   "| ID | Status |",
			wantOK: false,
		},
		{
			name:   "safety_table_separator_ignored",
			line:   "| --- | --- |",
			wantOK: false,
		},
		{
			name:       "safety_checkbox_without_task_id_done",
			line:       "- [x] Fix login bug",
			wantOK:     true,
			wantID:     "Fix",
			wantTitle:  "login bug",
			wantStatus: "done",
		},
		{
			name:       "safety_checkbox_without_task_id_pending",
			line:       "- [ ] Add docs",
			wantOK:     true,
			wantID:     "Add",
			wantTitle:  "docs",
			wantStatus: "pending",
		},
		{
			name:       "alphanumeric_dotted_and_hyphenated_task_ids",
			line:       "- `T1.1a` (`B1`–`B3`, `F1`–`F4`) | `delegated` | `in_progress` | Subtask parsing",
			wantOK:     true,
			wantID:     "T1.1a",
			wantTitle:  "Subtask parsing",
			wantStatus: "in_progress",
		},
		{
			name:       "bold_colon_inside_and_evidence_fallback",
			line:       "- **T2-1:** | route: **inline** | status: `_in_progress_` | commit: `abc1234` | evidence: 12 tests pass",
			wantOK:     true,
			wantID:     "T2-1",
			wantTitle:  "12 tests pass",
			wantStatus: "in_progress",
		},
		{
			name:       "only_pending_evidence_and_sha_falls_back_to_id",
			line:       "- `T9` | `delegated` | `done` | commit: `05e0f1b` | evidence: pending",
			wantOK:     true,
			wantID:     "T9",
			wantTitle:  "T9",
			wantStatus: "done",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseTaskLine(tc.line)
			if ok != tc.wantOK {
				t.Fatalf("parseTaskLine(%q) ok=%v, want %v (got=%+v)", tc.line, ok, tc.wantOK, got)
			}
			if !tc.wantOK {
				return
			}
			if got.ID != tc.wantID || got.Title != tc.wantTitle || got.Status != tc.wantStatus {
				t.Fatalf("parseTaskLine(%q) = %+v, want {ID:%q Title:%q Status:%q}", tc.line, got, tc.wantID, tc.wantTitle, tc.wantStatus)
			}
		})
	}
}

func TestParseTaskLineCompoundRoutesAndCommitSHAs(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantOK     bool
		wantID     string
		wantTitle  string
		wantStatus string
	}{
		// Exact real lines from v3-auto-large-batch.md
		{
			name:       "real_v3_auto_large_batch_t1_backtick_sha",
			line:       "- T1 | S1, S2, S3, S5 | delegated | done | `346ae43` Backend domain model...",
			wantOK:     true,
			wantID:     "T1",
			wantTitle:  "Backend domain model...",
			wantStatus: "done",
		},
		{
			name:       "real_v3_auto_large_batch_t5_inline_plus_delegated",
			line:       "- T5 | S1–S5 | inline+delegated | done | `5c4454c` Playwright E2E...",
			wantOK:     true,
			wantID:     "T5",
			wantTitle:  "Playwright E2E...",
			wantStatus: "done",
		},
		// Compound +-joined route metadata tokens
		{
			name:       "compound_route_delegated_plus_inline",
			line:       "- T2 | S1 | delegated+inline | in_progress | Split worker and check",
			wantOK:     true,
			wantID:     "T2",
			wantTitle:  "Split worker and check",
			wantStatus: "in_progress",
		},
		{
			name:       "compound_route_inline_space_plus_delegated",
			line:       "- T3 | S1 | inline + delegated | done | Spaced route combo",
			wantOK:     true,
			wantID:     "T3",
			wantTitle:  "Spaced route combo",
			wantStatus: "done",
		},
		{
			name:       "compound_route_three_tokens_with_verify",
			line:       "- T4 | S1–S3 | inline+delegated+verify | done | Three-way route combo",
			wantOK:     true,
			wantID:     "T4",
			wantTitle:  "Three-way route combo",
			wantStatus: "done",
		},
		{
			name:       "compound_route_verify_plus_delegated_with_spaces",
			line:       "- T6 | S2 | verify + delegated | pending | Verify first combo",
			wantOK:     true,
			wantID:     "T6",
			wantTitle:  "Verify first combo",
			wantStatus: "pending",
		},
		{
			name:       "compound_route_paren_inline_plus_delegated",
			line:       "- T7 [S1] (inline+delegated) done — Paren compound route",
			wantOK:     true,
			wantID:     "T7",
			wantTitle:  "Paren compound route",
			wantStatus: "done",
		},
		{
			name:       "compound_route_paren_three_tokens",
			line:       "- T8 [S1] (inline + delegated + verify) in_progress — Paren three-way route",
			wantOK:     true,
			wantID:     "T8",
			wantTitle:  "Paren three-way route",
			wantStatus: "in_progress",
		},
		{
			name:       "safety_standalone_verify_segment_not_skipped_as_route",
			line:       "- T9 | S1 | Verify user login",
			wantOK:     true,
			wantID:     "T9",
			wantTitle:  "Verify user login",
			wantStatus: "pending",
		},
		{
			name:       "safety_invalid_plus_route_not_skipped",
			line:       "- T10 | S1 | inline+custom | done | inline+custom",
			wantOK:     true,
			wantID:     "T10",
			wantTitle:  "inline+custom",
			wantStatus: "done",
		},
		// Leading commit SHA stripping variants
		{
			name:       "sha_bare_space_prose",
			line:       "- T11 | S1 | delegated | done | 346ae43 Backend domain model...",
			wantOK:     true,
			wantID:     "T11",
			wantTitle:  "Backend domain model...",
			wantStatus: "done",
		},
		{
			name:       "sha_bold_space_prose",
			line:       "- T12 | S1 | delegated | done | **346ae43** Backend domain model",
			wantOK:     true,
			wantID:     "T12",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "sha_bold_backtick_space_prose",
			line:       "- T13 | S1 | delegated | done | **`346ae43`** Backend domain model",
			wantOK:     true,
			wantID:     "T13",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "sha_colon_prose",
			line:       "- T14 | S1 | delegated | done | 346ae43: Backend domain model",
			wantOK:     true,
			wantID:     "T14",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "sha_backtick_colon_prose",
			line:       "- T15 | S1 | delegated | done | `346ae43`: Backend domain model",
			wantOK:     true,
			wantID:     "T15",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "sha_emdash_prose",
			line:       "- T16 | S1 | delegated | done | 346ae43 — Backend domain model",
			wantOK:     true,
			wantID:     "T16",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "sha_endash_prose",
			line:       "- T17 | S1 | delegated | done | 346ae43 – Backend domain model",
			wantOK:     true,
			wantID:     "T17",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "sha_hyphen_prose",
			line:       "- T18 | S1 | delegated | done | 346ae43 - Backend domain model",
			wantOK:     true,
			wantID:     "T18",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "sha_40_chars_prose",
			line:       "- T19 | S1 | delegated | done | 0123456789abcdef0123456789abcdef01234567 Full SHA commit",
			wantOK:     true,
			wantID:     "T19",
			wantTitle:  "Full SHA commit",
			wantStatus: "done",
		},
		{
			name:       "sha_with_double_dash_flag_preserved",
			line:       "- T20 | S1 | delegated | done | `346ae43` --dry-run mode",
			wantOK:     true,
			wantID:     "T20",
			wantTitle:  "--dry-run mode",
			wantStatus: "done",
		},
		// SHA-only string untouched when no trailing title text
		{
			name:       "sha_only_in_bracket_header_untouched",
			line:       "- T21 (done) — `346ae43`",
			wantOK:     true,
			wantID:     "T21",
			wantTitle:  "`346ae43`",
			wantStatus: "done",
		},
		{
			name:       "bare_sha_only_in_bracket_header_untouched",
			line:       "- T22 (done) — 346ae43",
			wantOK:     true,
			wantID:     "T22",
			wantTitle:  "346ae43",
			wantStatus: "done",
		},
		// Safety: never strip English hex-like words <7 chars or non-hex / invalid tokens
		{
			name:       "safety_short_hex_word_decade_untouched",
			line:       "- T23 | S1 | done | decade Backend cleanup",
			wantOK:     true,
			wantID:     "T23",
			wantTitle:  "decade Backend cleanup",
			wantStatus: "done",
		},
		{
			name:       "safety_short_hex_word_facade_untouched",
			line:       "- T24 | S1 | done | facade Redesign login",
			wantOK:     true,
			wantID:     "T24",
			wantTitle:  "facade Redesign login",
			wantStatus: "done",
		},
		{
			name:       "safety_short_hex_word_deface_untouched",
			line:       "- T25 | S1 | done | deface Guard check",
			wantOK:     true,
			wantID:     "T25",
			wantTitle:  "deface Guard check",
			wantStatus: "done",
		},
		{
			name:       "safety_non_hex_7char_untouched",
			line:       "- T26 | S1 | done | 346ag43 Non-hex prefix",
			wantOK:     true,
			wantID:     "T26",
			wantTitle:  "346ag43 Non-hex prefix",
			wantStatus: "done",
		},
		{
			name:       "safety_uppercase_hex_untouched",
			line:       "- T27 | S1 | done | 346AE43 Uppercase hex prefix",
			wantOK:     true,
			wantID:     "T27",
			wantTitle:  "346AE43 Uppercase hex prefix",
			wantStatus: "done",
		},
		{
			name:       "safety_41char_hex_untouched",
			line:       "- T28 | S1 | done | 0123456789abcdef0123456789abcdef012345678 Too long hex",
			wantOK:     true,
			wantID:     "T28",
			wantTitle:  "0123456789abcdef0123456789abcdef012345678 Too long hex",
			wantStatus: "done",
		},
		{
			name:       "safety_sha_range_untouched",
			line:       "- T29 | S1 | done | 346ae43..5c4454c Range preserved",
			wantOK:     true,
			wantID:     "T29",
			wantTitle:  "346ae43..5c4454c Range preserved",
			wantStatus: "done",
		},
		// Bare non-mixed hex-like words and numeric counts preserved; markdown-wrapped or mixed SHAs stripped
		{
			name:       "safety_bare_all_letter_defaced_untouched",
			line:       "- T34 | S1 | done | defaced banner",
			wantOK:     true,
			wantID:     "T34",
			wantTitle:  "defaced banner",
			wantStatus: "done",
		},
		{
			name:       "safety_bare_all_letter_effaced_untouched",
			line:       "- T35 | S1 | done | effaced note",
			wantOK:     true,
			wantID:     "T35",
			wantTitle:  "effaced note",
			wantStatus: "done",
		},
		{
			name:       "safety_bare_all_letter_deadbeef_untouched",
			line:       "- T36 | S1 | done | deadbeef Fix parser",
			wantOK:     true,
			wantID:     "T36",
			wantTitle:  "deadbeef Fix parser",
			wantStatus: "done",
		},
		{
			name:       "safety_bare_all_digit_1234567_untouched",
			line:       "- T37 | S1 | done | 1234567 users",
			wantOK:     true,
			wantID:     "T37",
			wantTitle:  "1234567 users",
			wantStatus: "done",
		},
		{
			name:       "safety_bare_all_letter_deadbeef_colon_untouched",
			line:       "- T38 | S1 | done | deadbeef: Fix parser",
			wantOK:     true,
			wantID:     "T38",
			wantTitle:  "deadbeef: Fix parser",
			wantStatus: "done",
		},
		{
			name:       "safety_bare_all_digit_1234567_colon_untouched",
			line:       "- T39 | S1 | done | 1234567: users",
			wantOK:     true,
			wantID:     "T39",
			wantTitle:  "1234567: users",
			wantStatus: "done",
		},
		{
			name:       "sha_backtick_all_letter_deadbeef_stripped",
			line:       "- T40 | S1 | done | `deadbeef` Fix parser",
			wantOK:     true,
			wantID:     "T40",
			wantTitle:  "Fix parser",
			wantStatus: "done",
		},
		{
			name:       "sha_backtick_all_digit_1234567_stripped",
			line:       "- T41 | S1 | done | `1234567` Fix parser",
			wantOK:     true,
			wantID:     "T41",
			wantTitle:  "Fix parser",
			wantStatus: "done",
		},
		{
			name:       "sha_bare_mixed_e9b9b14_colon_stripped",
			line:       "- T42 | S1 | done | e9b9b14: Fix parser",
			wantOK:     true,
			wantID:     "T42",
			wantTitle:  "Fix parser",
			wantStatus: "done",
		},
		// Bare git SHAs inside parenthetical metadata tags
		{
			name:       "paren_metadata_tag_with_bare_sha_and_route",
			line:       "- T30 [S1] (delegated, 346ae43) done — Backend domain model",
			wantOK:     true,
			wantID:     "T30",
			wantTitle:  "Backend domain model",
			wantStatus: "done",
		},
		{
			name:       "paren_metadata_tag_with_backtick_sha_and_status",
			line:       "- T31 [S2] (inline, `5c4454c`, done) — Playwright E2E",
			wantOK:     true,
			wantID:     "T31",
			wantTitle:  "Playwright E2E",
			wantStatus: "done",
		},
		{
			name:       "paren_metadata_tag_bare_sha_only",
			line:       "- T32 (346ae43) — Bare SHA paren tag",
			wantOK:     true,
			wantID:     "T32",
			wantTitle:  "Bare SHA paren tag",
			wantStatus: "pending",
		},
		{
			name:       "safety_paren_short_hex_word_preserved",
			line:       "- T33 (decade) — Six-char English word in parens preserved",
			wantOK:     true,
			wantID:     "T33",
			wantTitle:  "(decade) — Six-char English word in parens preserved",
			wantStatus: "pending",
		},
		// Paren bare non-mixed hex words/digits preserved; commit:/markdown/mixed stripped
		{
			name:       "safety_paren_bare_all_digit_1234567_preserved",
			line:       "- T43 (1234567) Users migrated",
			wantOK:     true,
			wantID:     "T43",
			wantTitle:  "(1234567) Users migrated",
			wantStatus: "pending",
		},
		{
			name:       "safety_paren_bare_all_letter_defaced_preserved",
			line:       "- T44 (defaced) Banner fix",
			wantOK:     true,
			wantID:     "T44",
			wantTitle:  "(defaced) Banner fix",
			wantStatus: "pending",
		},
		{
			name:       "safety_paren_bare_all_letter_deadbeef_preserved",
			line:       "- T45 (deadbeef) Fix parser",
			wantOK:     true,
			wantID:     "T45",
			wantTitle:  "(deadbeef) Fix parser",
			wantStatus: "pending",
		},
		{
			name:       "safety_paren_combo_with_bare_all_digit_preserved",
			line:       "- T46 [S1] (delegated, 1234567) Users migrated",
			wantOK:     true,
			wantID:     "T46",
			wantTitle:  "(delegated, 1234567) Users migrated",
			wantStatus: "pending",
		},
		{
			name:       "paren_bare_mixed_sha_346ae43_stripped",
			line:       "- T47 (346ae43) Backend model",
			wantOK:     true,
			wantID:     "T47",
			wantTitle:  "Backend model",
			wantStatus: "pending",
		},
		{
			name:       "paren_commit_prefix_deadbeef_stripped",
			line:       "- T48 (commit:deadbeef) Fix parser",
			wantOK:     true,
			wantID:     "T48",
			wantTitle:  "Fix parser",
			wantStatus: "pending",
		},
		{
			name:       "paren_backtick_all_digit_1234567_stripped",
			line:       "- T49 (`1234567`) Fix parser",
			wantOK:     true,
			wantID:     "T49",
			wantTitle:  "Fix parser",
			wantStatus: "pending",
		},
		{
			name:       "paren_commit_prefix_1234567_stripped",
			line:       "- T50 (commit:1234567) Fix parser",
			wantOK:     true,
			wantID:     "T50",
			wantTitle:  "Fix parser",
			wantStatus: "pending",
		},
		{
			name:       "paren_bold_mixed_sha_stripped",
			line:       "- T51 (**346ae43**) Fix parser",
			wantOK:     true,
			wantID:     "T51",
			wantTitle:  "Fix parser",
			wantStatus: "pending",
		},
		{
			name:       "paren_backtick_all_letter_deadbeef_stripped",
			line:       "- T52 (`deadbeef`) Fix parser",
			wantOK:     true,
			wantID:     "T52",
			wantTitle:  "Fix parser",
			wantStatus: "pending",
		},
		{
			name:       "paren_combo_backtick_all_digit_stripped",
			line:       "- T53 (delegated, `1234567`, done) Fix parser",
			wantOK:     true,
			wantID:     "T53",
			wantTitle:  "Fix parser",
			wantStatus: "done",
		},
		{
			name:       "paren_outer_backtick_combo_all_digit_stripped",
			line:       "- T54 (`delegated, 1234567`) Fix parser",
			wantOK:     true,
			wantID:     "T54",
			wantTitle:  "Fix parser",
			wantStatus: "pending",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseTaskLine(tc.line)
			if ok != tc.wantOK {
				t.Fatalf("parseTaskLine(%q) ok=%v, want %v (got=%+v)", tc.line, ok, tc.wantOK, got)
			}
			if !tc.wantOK {
				return
			}
			if got.ID != tc.wantID || got.Title != tc.wantTitle || got.Status != tc.wantStatus {
				t.Fatalf("parseTaskLine(%q) = %+v, want {ID:%q Title:%q Status:%q}", tc.line, got, tc.wantID, tc.wantTitle, tc.wantStatus)
			}
		})
	}
}

func TestIsParenGitSHAToken(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{raw: "commit:deadbeef", want: true},
		{raw: "commit:1234567", want: true},
		{raw: "commit:346ae43", want: true},
		{raw: "COMMIT:deadbeef", want: true},
		{raw: "commit:`1234567`", want: true},
		{raw: "`deadbeef`", want: true},
		{raw: "`1234567`", want: true},
		{raw: "**346ae43**", want: true},
		{raw: "346ae43", want: true},
		{raw: "1234567", want: false},
		{raw: "defaced", want: false},
		{raw: "deadbeef", want: false},
		{raw: "commit:decade", want: false},
		{raw: "commit:notasha", want: false},
	}
	for _, tc := range cases {
		if got := isParenGitSHAToken(tc.raw); got != tc.want {
			t.Errorf("isParenGitSHAToken(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestParseFeatureTasksTableFormat(t *testing.T) {
	root := t.TempDir()
	tasksDir := filepath.Join(root, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `# Feature Table

## Specs
- S1: table parsing

## Tasks

| ID | Specs | Route | Status | Description |
| --- | --- | --- | --- | --- |
| ` + "`T1`" + ` | ` + "`S1`" + ` | ` + "`delegated`" + ` | ` + "`done`" + ` | Parse backtick IDs |
| ` + "`T2a`" + ` | ` + "`S2`" + ` | ` + "`inline`" + ` | ` + "`in_progress`" + ` | Support table rows |

## Log
- L1: created
`
	if err := os.WriteFile(filepath.Join(tasksDir, "table.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ft := ParseFeatureTasks(root)
	if ft == nil {
		t.Fatal("ParseFeatureTasks returned nil")
	}
	if ft.Done != 1 || ft.Total != 2 || len(ft.Items) != 2 {
		t.Fatalf("got done=%d total=%d items=%+v, want done=1 total=2", ft.Done, ft.Total, ft.Items)
	}
	want := []TaskItem{
		{ID: "T1", Title: "Parse backtick IDs", Status: "done"},
		{ID: "T2a", Title: "Support table rows", Status: "in_progress"},
	}
	for i, w := range want {
		if ft.Items[i] != w {
			t.Errorf("item[%d] = %+v, want %+v", i, ft.Items[i], w)
		}
	}
}

func TestSidebarCommandsHelpReturnsNil(t *testing.T) {
	for _, helpArg := range []string{"-h", "--help"} {
		if err := RunCLI([]string{helpArg}); err != nil {
			t.Errorf("sidebar.RunCLI(%q) returned %v, want nil", helpArg, err)
		}
		if err := RunStatusline([]string{helpArg}); err != nil {
			t.Errorf("sidebar.RunStatusline(%q) returned %v, want nil", helpArg, err)
		}
		if err := RunSplit([]string{helpArg}); err != nil {
			t.Errorf("sidebar.RunSplit(%q) returned %v, want nil", helpArg, err)
		}
	}
}

func TestResolveRDDStatus(t *testing.T) {
	cases := []struct {
		name          string
		rep           *rdd.StatusReport
		statusErr     error
		ass           *rdd.Assessment
		assessErr     error
		committedOnly bool
		wantStatus    string
		wantLineage   string
		wantReviewDue bool
		wantTier      string
	}{
		{
			name: "post_merge_main_ack_matching_head_sha",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID:       "review-main-ack",
					Status:          "acknowledged",
					HeadSHA:         "DeadBeef01234567",
					CandidateSHA256: "old-candidate-sha",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:         "  deadbeef01234567 ",
				CandidateSHA256: "different-range-hash",
				Tier:            "high_risk",
				ReviewDue:       true,
				ReviewDueReason: "high_risk",
			},
			committedOnly: true,
			wantStatus:    "acknowledged",
			wantLineage:   "review-main-ack",
			wantReviewDue: false,
			wantTier:      "high_risk",
		},
		{
			name: "working_tree_ack_matching_candidate_sha",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID:       "review-wt-ack",
					Status:          "acknowledged",
					HeadSHA:         "aaaa1111",
					CandidateSHA256: "CafeBabe9988",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:         "aaaa1111",
				CandidateSHA256: " cafebabe9988 ",
				Tier:            "high_risk",
				ReviewDue:       true,
				ReviewDueReason: "high_risk",
			},
			committedOnly: false,
			wantStatus:    "acknowledged",
			wantLineage:   "review-wt-ack",
			wantReviewDue: false,
			wantTier:      "high_risk",
		},
		{
			name: "working_tree_changed_after_ack_high_risk",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID:       "review-wt-stale",
					Status:          "acknowledged",
					HeadSHA:         "aaaa1111",
					CandidateSHA256: "cafebabe9988",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:         "aaaa1111",
				CandidateSHA256: "new-dirty-sha",
				Tier:            "high_risk",
				ReviewDue:       true,
				ReviewDueReason: "high_risk",
			},
			committedOnly: false,
			wantStatus:    "review_due",
			wantLineage:   "review-wt-stale",
			wantReviewDue: true,
			wantTier:      "high_risk",
		},
		{
			name: "newer_high_risk_commit_after_older_ack",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID:       "review-old-ack",
					Status:          "acknowledged",
					HeadSHA:         "1111aaaa",
					CandidateSHA256: "hash1",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:         "2222bbbb",
				CandidateSHA256: "hash2",
				Tier:            "high_risk",
				ReviewDue:       true,
				ReviewDueReason: "high_risk",
			},
			committedOnly: true,
			wantStatus:    "review_due",
			wantLineage:   "review-old-ack",
			wantReviewDue: true,
			wantTier:      "high_risk",
		},
		{
			name: "newer_low_risk_commit_after_older_ack",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID:       "review-old-ack",
					Status:          "acknowledged",
					HeadSHA:         "1111aaaa",
					CandidateSHA256: "hash1",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:         "2222bbbb",
				CandidateSHA256: "hash2",
				Tier:            "medium",
				ReviewDue:       false,
				ReviewDueReason: "under_budget",
			},
			committedOnly: true,
			wantStatus:    "up to date",
			wantLineage:   "",
			wantReviewDue: false,
			wantTier:      "medium",
		},
		{
			name: "acknowledged_without_head_sha_preserved_when_not_review_due",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID: "review-no-head",
					Status:    "acknowledged",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:   "2222bbbb",
				Tier:      "passive",
				ReviewDue: false,
			},
			committedOnly: true,
			wantStatus:    "acknowledged",
			wantLineage:   "review-no-head",
			wantReviewDue: false,
			wantTier:      "passive",
		},
		{
			name: "active_frozen_receipt_takes_precedence",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID: "review-frozen",
					Status:    "frozen",
					HeadSHA:   "1111aaaa",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:   "1111aaaa",
				Tier:      "high_risk",
				ReviewDue: true,
			},
			committedOnly: true,
			wantStatus:    "frozen",
			wantLineage:   "review-frozen",
			wantReviewDue: true,
			wantTier:      "high_risk",
		},
		{
			name: "active_approved_receipt_takes_precedence",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID: "review-approved",
					Status:    "approved",
					HeadSHA:   "1111aaaa",
				},
			},
			ass: &rdd.Assessment{
				HeadSHA:   "1111aaaa",
				Tier:      "high_risk",
				ReviewDue: true,
			},
			committedOnly: true,
			wantStatus:    "approved",
			wantLineage:   "review-approved",
			wantReviewDue: true,
			wantTier:      "high_risk",
		},
		{
			name: "active_correction_required_takes_precedence",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID: "review-corr",
					Status:    "correction_required",
				},
			},
			ass: &rdd.Assessment{
				Tier:      "high_risk",
				ReviewDue: true,
			},
			committedOnly: true,
			wantStatus:    "correction_required",
			wantLineage:   "review-corr",
			wantReviewDue: true,
			wantTier:      "high_risk",
		},
		{
			name: "active_escalated_takes_precedence",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID: "review-esc",
					Status:    "escalated",
				},
			},
			ass: &rdd.Assessment{
				Tier:      "high_risk",
				ReviewDue: true,
			},
			committedOnly: true,
			wantStatus:    "escalated",
			wantLineage:   "review-esc",
			wantReviewDue: true,
			wantTier:      "high_risk",
		},
		{
			name:          "partial_assess_error_without_receipt_returns_unavailable",
			rep:           &rdd.StatusReport{},
			assessErr:     errors.New("not inside a git repository"),
			committedOnly: true,
			wantStatus:    "unavailable",
			wantLineage:   "",
			wantReviewDue: false,
			wantTier:      "",
		},
		{
			name: "partial_assess_error_with_acknowledged_receipt_keeps_acknowledged",
			rep: &rdd.StatusReport{
				LatestReceipt: &rdd.Receipt{
					LineageID: "review-keep",
					Status:    "acknowledged",
				},
			},
			assessErr:     errors.New("assess failed"),
			committedOnly: true,
			wantStatus:    "acknowledged",
			wantLineage:   "review-keep",
			wantReviewDue: false,
			wantTier:      "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRDDStatus(tc.rep, tc.statusErr, tc.ass, tc.assessErr, tc.committedOnly)
			if got.Status != tc.wantStatus || got.Lineage != tc.wantLineage || got.ReviewDue != tc.wantReviewDue || got.Tier != tc.wantTier {
				t.Fatalf("resolveRDDStatus() = (%q, %q, %v, %q), want (%q, %q, %v, %q)",
					got.Status, got.Lineage, got.ReviewDue, got.Tier,
					tc.wantStatus, tc.wantLineage, tc.wantReviewDue, tc.wantTier)
			}
		})
	}
}

func TestCollectRDDStatusAckPreservedOnDetachedAndWorkingTree(t *testing.T) {
	setupAuthRepo := func(t *testing.T) string {
		t.Helper()
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())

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

		if err := os.MkdirAll(filepath.Join(repo, "auth"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "auth", "guard.go"), []byte("package auth\n\nfunc Allow() bool { return true }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "auth/guard.go")
		runGit("commit", "-m", "feat: add auth guard")
		return repo
	}

	cleanPayload := []byte(`{"review_result":{"lens_results":[{"lens":"review-risk","findings":[],"evidence":["auth/guard.go:3 verified"]}]}}`)

	t.Run("detached_head_committed_ack", func(t *testing.T) {
		repo := setupAuthRepo(t)
		cmd := exec.Command("git", "checkout", "--detach", "HEAD")
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git checkout --detach HEAD failed: %v (%s)", err, string(out))
		}

		rec, err := rdd.Freeze(repo, "", true, []string{"review-risk"}, "security change")
		if err != nil {
			t.Fatalf("rdd.Freeze(committed): %v", err)
		}
		if _, err := rdd.RecordLens(repo, rec.LineageID, "review-risk", cleanPayload); err != nil {
			t.Fatalf("rdd.RecordLens(committed): %v", err)
		}
		if _, err := rdd.Acknowledge(repo, rec.LineageID); err != nil {
			t.Fatalf("rdd.Acknowledge(committed): %v", err)
		}

		got := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 0})
		if got.Status != "acknowledged" || got.Lineage != rec.LineageID || got.ReviewDue || got.Tier != "high_risk" {
			t.Fatalf("committed detached ack: collectRDDStatus = (%q, %q, %v, %q), want (%q, %q, false, %q)",
				got.Status, got.Lineage, got.ReviewDue, got.Tier, "acknowledged", rec.LineageID, "high_risk")
		}
	})

	t.Run("working_tree_ack", func(t *testing.T) {
		repo := setupAuthRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "auth", "guard.go"), []byte("package auth\n\nfunc Allow() bool { return false }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wtRec, err := rdd.Freeze(repo, "", false, []string{"review-risk"}, "working tree security change")
		if err != nil {
			t.Fatalf("rdd.Freeze(wt): %v", err)
		}
		if _, err := rdd.RecordLens(repo, wtRec.LineageID, "review-risk", cleanPayload); err != nil {
			t.Fatalf("rdd.RecordLens(wt): %v", err)
		}
		if _, err := rdd.Acknowledge(repo, wtRec.LineageID); err != nil {
			t.Fatalf("rdd.Acknowledge(wt): %v", err)
		}

		wtGot := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 1})
		if wtGot.Status != "acknowledged" || wtGot.Lineage != wtRec.LineageID || wtGot.ReviewDue || wtGot.Tier != "high_risk" {
			t.Fatalf("working-tree ack: collectRDDStatus = (%q, %q, %v, %q), want (%q, %q, false, %q)",
				wtGot.Status, wtGot.Lineage, wtGot.ReviewDue, wtGot.Tier, "acknowledged", wtRec.LineageID, "high_risk")
		}
	})
}

func TestParseTaskLineTrailingDashStatuses(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantID     string
		wantTitle  string
		wantStatus string
	}{
		// Exact lines from odd/tasks/audit-v1610-improvements.md
		{
			name:       "audit_t0_emdash_backtick_done",
			line:       "- **T0** (`S5`, `inline`): Clean `1,016` orphaned `brain/` directories on disk (`651.3 MB`) — `done` (`1,016` deleted, `651.3 MB` freed, `77` active `.db` conversations intact, `brain/` `1.7G -> 1.0G`).",
			wantID:     "T0",
			wantTitle:  "Clean `1,016` orphaned `brain/` directories on disk (`651.3 MB`)",
			wantStatus: "done",
		},
		{
			name:       "audit_t1_emdash_backtick_done",
			line:       "- **T1** (`S1`, `delegated`): Implement fail-closed child `brain/<convID>` cleanup + TDD tests in `runner.go`/`runner_test.go` — `done` (`4e88e1f`, `+328/-2`, `internal/runner` `-race` `39.027s` `PASS`)",
			wantID:     "T1",
			wantTitle:  "Implement fail-closed child `brain/<convID>` cleanup + TDD tests in `runner.go`/`runner_test.go`",
			wantStatus: "done",
		},
		{
			name:       "audit_t2_emdash_backtick_done",
			line:       "- **T2** (`S2`, `delegated`): Implement `Receipt.ChangedPaths`, `candidate-created-path:` normalization, out-of-scope diagnostics, and 6 reviewer/skill contract updates + TDD tests — `done` (`3256243` `+95/-24`, `55124ce` `+426/-23`, `internal/rdd` `-race` `85.018s` `PASS`, `9/9` `bash -n` `PASS`)",
			wantID:     "T2",
			wantTitle:  "Implement `Receipt.ChangedPaths`, `candidate-created-path:` normalization, out-of-scope diagnostics, and 6 reviewer/skill contract updates + TDD tests",
			wantStatus: "done",
		},
		{
			name:       "audit_t3_emdash_backtick_done",
			line:       "- **T3** (`S3`, `delegated`): Implement repo-scoped `organic` mode hints in `hooks/handlers.go` + tests + `rules/AGENTS.md` / `skills/` hygiene docs — `done` (`2e405be`, `+103/-5`, `internal/hooks` `-race` `34.071s` `PASS`)",
			wantID:     "T3",
			wantTitle:  "Implement repo-scoped `organic` mode hints in `hooks/handlers.go` + tests + `rules/AGENTS.md` / `skills/` hygiene docs",
			wantStatus: "done",
		},
		{
			name:       "audit_t4_emdash_backtick_done",
			line:       "- **T4** (`S4`, `delegated`): Raise `defaultFailoverCooldownSec` `300 -> 900` + update `cooldown_test.go` — `done` (`a8e373d`, `+3/-3`, `internal/runner` `-race` `37.793s` `PASS`)",
			wantID:     "T4",
			wantTitle:  "Raise `defaultFailoverCooldownSec` `300 -> 900` + update `cooldown_test.go`",
			wantStatus: "done",
		},
		{
			name:       "audit_t5_emdash_backtick_done",
			line:       "- **T5** (`S1-S4`, `delegated` + `inline`): Full Go `-race` + `go vet`, `bash -n`, differential check vs `main`, and independent `gentle-ai-verify --scratch` — `done` (`12/12` packages `-race` `PASS`, `go vet` `PASS`, `BASE_MAIN_TESTS=PASS`, `gentle-ai-verify` `PASS` with `0` blocking defects)",
			wantID:     "T5",
			wantTitle:  "Full Go `-race` + `go vet`, `bash -n`, differential check vs `main`, and independent `gentle-ai-verify --scratch`",
			wantStatus: "done",
		},
		{
			name:       "audit_t6_emdash_backtick_done",
			line:       "- **T6** (`S1-S4`, `inline` + `delegated`): Run `gentle-odd rdd assess`, obtain user consent, run 4R RDD review slices, and confirm `rdd ack` (no ack without explicit human confirmation) — `done` (`S1` `review-8a49bbaa6edb73db` `ACK`, `S2` `review-a31e4656fdec1b39` `ACK`, `S3` `review-5bdbe86abfcd33b6` slice-boundary superseded by `S4`/`S6`, `S4` `review-2af91f6853b0affd` `ACK`, `S5` `0a8bb03` `review-2d2ac49d9088346b` `ACK`, `S6` `1493df8` `review-c9f15c6490bb019b` `ACK`; R2 `gentle-ai-verify --scratch` `PASS`; review scratch removed)",
			wantID:     "T6",
			wantTitle:  "Run `gentle-odd rdd assess`, obtain user consent, run 4R RDD review slices, and confirm `rdd ack` (no ack without explicit human confirmation)",
			wantStatus: "done",
		},
		{
			name:       "audit_t7_emdash_backtick_done",
			line:       "- **T7** (`S1-S4`, `delegated` + `inline`): Release `v1.6.11` & atomic local binary/plugin sync (only after explicit confirmation) — `done` (`ed60c72`, tag `v1.6.11`, CI run `52021355361` `success`, `5` assets published, local binaries & `11` plugin files atomically synced, `agy plugin validate --strict` `PASS`)",
			wantID:     "T7",
			wantTitle:  "Release `v1.6.11` & atomic local binary/plugin sync (only after explicit confirmation)",
			wantStatus: "done",
		},
		// All statuses, separators, markdown wrappers, and trailing delimiters
		{
			name:       "emdash_in_progress_underscore",
			line:       "- **T1** (`S1`, `inline`): Build parser — `in_progress`",
			wantID:     "T1",
			wantTitle:  "Build parser",
			wantStatus: "in_progress",
		},
		{
			name:       "endash_in_progress_hyphenated",
			line:       "- T2: Fix repo-scoped S1-S4 fail-closed guard – in-progress",
			wantID:     "T2",
			wantTitle:  "Fix repo-scoped S1-S4 fail-closed guard",
			wantStatus: "in_progress",
		},
		{
			name:       "hyphen_pending_with_dot",
			line:       "- T3: Wait for CI - pending.",
			wantID:     "T3",
			wantTitle:  "Wait for CI",
			wantStatus: "pending",
		},
		{
			name:       "emdash_skipped_italic_comma",
			line:       "- T4: Optional step — *skipped*, not needed",
			wantID:     "T4",
			wantTitle:  "Optional step",
			wantStatus: "skipped",
		},
		{
			name:       "endash_failed_colon",
			line:       "- T5: Verify build – failed: exit 1",
			wantID:     "T5",
			wantTitle:  "Verify build",
			wantStatus: "failed",
		},
		{
			name:       "emdash_bold_done_semicolon",
			line:       "- T6: Wire UI — **done**; verified locally",
			wantID:     "T6",
			wantTitle:  "Wire UI",
			wantStatus: "done",
		},
		{
			name:       "emdash_double_underscore_done",
			line:       "- T7: Cleanup — __done__",
			wantID:     "T7",
			wantTitle:  "Cleanup",
			wantStatus: "done",
		},
		{
			name:       "emdash_single_underscore_in_progress",
			line:       "- T8: Migrate — _in_progress_ (phase 2)",
			wantID:     "T8",
			wantTitle:  "Migrate",
			wantStatus: "in_progress",
		},
		{
			name:       "emdash_done_no_space_before_paren",
			line:       "- T9: Compact note — done(4e88e1f)",
			wantID:     "T9",
			wantTitle:  "Compact note",
			wantStatus: "done",
		},
		{
			name:       "emdash_inside_trailing_parens",
			line:       "- T10: Handle nested em-dash — `done` (a — b)",
			wantID:     "T10",
			wantTitle:  "Handle nested em-dash",
			wantStatus: "done",
		},
		{
			name:       "emdash_with_status_prefix_and_case_insensitive",
			line:       "- T11: Uppercase marker — status: DONE (verified)",
			wantID:     "T11",
			wantTitle:  "Uppercase marker",
			wantStatus: "done",
		},
		{
			name:       "emdash_with_backtick_wrapped_status_prefix",
			line:       "- T12: Backtick status prefix — `status: skipped` (deferred)",
			wantID:     "T12",
			wantTitle:  "Backtick status prefix",
			wantStatus: "skipped",
		},
		{
			name:       "checkbox_checked_strips_trailing_done_suffix",
			line:       "- [x] T13: Checked task — `done` (`4e88e1f`, verified)",
			wantID:     "T13",
			wantTitle:  "Checked task",
			wantStatus: "done",
		},
		{
			name:       "checkbox_unchecked_picks_up_trailing_in_progress",
			line:       "- [ ] T14: Unchecked task — `in_progress`",
			wantID:     "T14",
			wantTitle:  "Unchecked task",
			wantStatus: "in_progress",
		},
		// Anti-false-positive regressions
		{
			name:       "anti_fp_ordinary_prose_after_done",
			line:       "- T15: Fix bug — done properly by caller",
			wantID:     "T15",
			wantTitle:  "Fix bug — done properly by caller",
			wantStatus: "pending",
		},
		{
			name:       "anti_fp_status_words_without_trailing_dash",
			line:       "- T16 [S1] [pending]: Fix failed login when done or skipped",
			wantID:     "T16",
			wantTitle:  "Fix failed login when done or skipped",
			wantStatus: "pending",
		},
		{
			name:       "anti_fp_hyphenated_words_not_split",
			line:       "- T17: Make repo-scoped S1-S4 fail-closed",
			wantID:     "T17",
			wantTitle:  "Make repo-scoped S1-S4 fail-closed",
			wantStatus: "pending",
		},
		{
			name:       "anti_fp_prose_after_dot",
			line:       "- T18: Check step — done. Next check pending",
			wantID:     "T18",
			wantTitle:  "Check step — done. Next check pending",
			wantStatus: "pending",
		},
		{
			name:       "anti_fp_word_ending_with_paren",
			line:       "- T19: Check step — note (done)",
			wantID:     "T19",
			wantTitle:  "Check step — note (done)",
			wantStatus: "pending",
		},
		{
			name:       "anti_fp_unbalanced_markdown_tick",
			line:       "- T20: Check step — `done",
			wantID:     "T20",
			wantTitle:  "Check step — `done",
			wantStatus: "pending",
		},
		// R3-001: top-level dash scanning ignores dashes inside parens and inline code spans
		{
			name:       "r3_001_ignore_dash_status_inside_parens",
			line:       "- T21: Fix bug — `done` (prev — failed: timeout)",
			wantID:     "T21",
			wantTitle:  "Fix bug",
			wantStatus: "done",
		},
		{
			name:       "r3_001_ignore_backtick_dash_status_inside_parens",
			line:       "- T22: Audit — `done` (`S1` — `skipped`: superseded)",
			wantID:     "T22",
			wantTitle:  "Audit",
			wantStatus: "done",
		},
		{
			name:       "r3_001_ignore_dash_status_inside_backticks",
			line:       "- T23: Handle `foo — done: bar`",
			wantID:     "T23",
			wantTitle:  "Handle `foo — done: bar`",
			wantStatus: "pending",
		},
		// R3-002: explicit status markers (including pending) are never overwritten by trailing dash status
		{
			name:       "r3_002_explicit_bracket_pending_not_overwritten",
			line:       "- T1 [S1] [pending]: Re-check — done",
			wantID:     "T1",
			wantTitle:  "Re-check — done",
			wantStatus: "pending",
		},
		{
			name:       "r3_002_explicit_inline_status_pending_not_overwritten",
			line:       "- T2: Re-check (status: pending) — failed: timeout",
			wantID:     "T2",
			wantTitle:  "Re-check (status: pending) — failed: timeout",
			wantStatus: "pending",
		},
		{
			name:       "r3_002_explicit_table_pending_not_overwritten",
			line:       "| T3 | S1 | pending | Re-check — skipped |",
			wantID:     "T3",
			wantTitle:  "Re-check — skipped",
			wantStatus: "pending",
		},
		{
			name:       "r3_002_checked_box_not_overwritten_by_trailing_failed",
			line:       "- [x] T4: Shipped — failed",
			wantID:     "T4",
			wantTitle:  "Shipped — failed",
			wantStatus: "done",
		},
		{
			name:       "r3_002_explicit_paren_pending_not_overwritten",
			line:       "- T5 (delegated, pending): Re-check — done",
			wantID:     "T5",
			wantTitle:  "Re-check — done",
			wantStatus: "pending",
		},
		{
			name:       "r3_002_explicit_pipe_pending_not_overwritten",
			line:       "- T6 | S1 | pending | Re-check — done",
			wantID:     "T6",
			wantTitle:  "Re-check — done",
			wantStatus: "pending",
		},
		{
			name:       "r3_002_redundant_explicit_status_still_stripped",
			line:       "- T7 [S1] [done]: Re-check — `done`",
			wantID:     "T7",
			wantTitle:  "Re-check",
			wantStatus: "done",
		},
		{
			name:       "emdash_separate_backtick_status_label_and_value",
			line:       "- T24: Separate label — `status:` `done`",
			wantID:     "T24",
			wantTitle:  "Separate label",
			wantStatus: "done",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseTaskLine(tc.line)
			if !ok {
				t.Fatalf("parseTaskLine(%q) ok=false, want true", tc.line)
			}
			if got.ID != tc.wantID || got.Title != tc.wantTitle || got.Status != tc.wantStatus {
				t.Fatalf("parseTaskLine(%q) = %+v, want {ID:%q Title:%q Status:%q}", tc.line, got, tc.wantID, tc.wantTitle, tc.wantStatus)
			}
		})
	}

	t.Run("empty_clean_title_from_leading_dash", func(t *testing.T) {
		st, clean, ok := parseTrailingDashStatus(" — `done`")
		if !ok || st != "done" || clean != "" {
			t.Fatalf("parseTrailingDashStatus() = (%q, %q, %v), want (\"done\", \"\", true)", st, clean, ok)
		}
	})
}

func TestParseFeatureTasksAuditV1610Fixture(t *testing.T) {
	root := t.TempDir()
	tasksDir := filepath.Join(root, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `# Audit v1.6.10 Improvements

## Tasks
- **T0** (` + "`S5`" + `, ` + "`inline`" + `): Clean orphaned dirs — ` + "`done`" + ` (ok).
- **T1** (` + "`S1`" + `, ` + "`delegated`" + `): Cleanup — ` + "`done`" + ` (` + "`4e88e1f`" + `)
- **T2** (` + "`S2`" + `, ` + "`delegated`" + `): ChangedPaths — ` + "`done`" + ` (` + "`3256243`" + `)
- **T3** (` + "`S3`" + `, ` + "`delegated`" + `): Mode hints — ` + "`done`" + ` (` + "`2e405be`" + `)
- **T4** (` + "`S4`" + `, ` + "`delegated`" + `): Cooldown — ` + "`done`" + ` (` + "`a8e373d`" + `)
- **T5** (` + "`S1-S4`" + `, ` + "`delegated`" + ` + ` + "`inline`" + `): Full suite — ` + "`done`" + ` (pass)
- **T6** (` + "`S1-S4`" + `, ` + "`inline`" + ` + ` + "`delegated`" + `): RDD review — ` + "`done`" + ` (ack)
- **T7** (` + "`S1-S4`" + `, ` + "`delegated`" + ` + ` + "`inline`" + `): Release v1.6.11 — ` + "`done`" + ` (` + "`ed60c72`" + `)

## Log
- L1: done
`
	if err := os.WriteFile(filepath.Join(tasksDir, "audit-v1610-improvements.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ft := ParseFeatureTasks(root)
	if ft == nil {
		t.Fatal("ParseFeatureTasks returned nil")
	}
	if ft.Done != 8 || ft.Total != 8 {
		t.Fatalf("got done=%d total=%d items=%+v, want 8/8", ft.Done, ft.Total, ft.Items)
	}
}

func TestHasRunningEngramMCPProcess(t *testing.T) {
	cases := []struct {
		name string
		ps   string
		want bool
	}{
		{
			name: "bare_engram_mcp",
			ps:   "engram mcp --tools=agent\n",
			want: true,
		},
		{
			name: "homebrew_absolute_path_engram_mcp",
			ps:   "/usr/sbin/syslogd\n/opt/homebrew/bin/engram mcp --tools=agent\n",
			want: true,
		},
		{
			name: "engram_exe_mcp",
			ps:   "/tmp/engram.exe mcp\n",
			want: true,
		},
		{
			name: "reject_zsh_grep_wrapper",
			ps:   "zsh -c ps -axo args= | grep engram mcp\n",
			want: false,
		},
		{
			name: "reject_grep_bracket_pattern",
			ps:   "grep -i [e]ngram mcp\n",
			want: false,
		},
		{
			name: "reject_engram_serve",
			ps:   "/opt/homebrew/bin/engram serve\n",
			want: false,
		},
		{
			name: "reject_empty_output",
			ps:   "",
			want: false,
		},
		// R3-003: strict token boundaries, Windows separators, and spaced executable paths
		{
			name: "reject_my_engram_mcp",
			ps:   "my-engram mcp\n",
			want: false,
		},
		{
			name: "reject_engram2_mcp",
			ps:   "engram2 mcp\n",
			want: false,
		},
		{
			name: "reject_engram_mcp_server",
			ps:   "engram mcp-server\n",
			want: false,
		},
		{
			name: "reject_single_token_engram",
			ps:   "engram\n",
			want: false,
		},
		{
			name: "windows_engram_exe_mcp",
			ps:   `C:\bin\engram.exe mcp` + "\n",
			want: true,
		},
		{
			name: "windows_spaced_path_engram_exe_mcp",
			ps:   `C:\Program Files\My Tools\engram.exe mcp --tools=agent` + "\n",
			want: true,
		},
		{
			name: "posix_spaced_path_engram_mcp",
			ps:   "/Applications/My Tools/engram mcp\n",
			want: true,
		},
		{
			name: "reject_shell_wrapper_with_spaced_engram_path",
			ps:   "zsh -c /Applications/My Tools/engram mcp\n",
			want: false,
		},
		{
			name: "reject_spaced_path_engram_mcp_server",
			ps:   "/Applications/My Tools/engram mcp-server\n",
			want: false,
		},
		{
			name: "reject_spaced_path_my_engram_mcp",
			ps:   "/Applications/My Tools/my-engram mcp\n",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasRunningEngramMCPProcess(tc.ps); got != tc.want {
				t.Fatalf("hasRunningEngramMCPProcess(%q) = %v, want %v", tc.ps, got, tc.want)
			}
		})
	}
}

func newEngramHTTPStub(fn roundTripFunc) *http.Client {
	return &http.Client{
		Timeout:   400 * time.Millisecond,
		Transport: fn,
	}
}

func setEngramMCPProcessProbe(fn func(context.Context) bool) {
	engramProbeMu.Lock()
	engramMCPProcessProbe = fn
	engramProbeMu.Unlock()
}

func TestProbeEngramModesAndFallback(t *testing.T) {
	origClient := engramHTTPClient
	origProbe := currentEngramMCPProcessProbe()
	t.Cleanup(func() {
		engramHTTPClient = origClient
		setEngramMCPProcessProbe(origProbe)
	})

	t.Run("http_200_returns_http_mode", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
		mcpCalled := false
		setEngramMCPProcessProbe(func(context.Context) bool {
			mcpCalled = true
			return true
		})
		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"version":"2.3.4"}`)),
				Header:     make(http.Header),
			}, nil
		})
		ok, ver, mode := probeEngram(context.Background())
		if !ok || ver != "2.3.4" || mode != EngramModeHTTP {
			t.Fatalf("probeEngram() = (%v, %q, %q), want (true, \"2.3.4\", %q)", ok, ver, mode, EngramModeHTTP)
		}
		if mcpCalled {
			t.Fatal("MCP fallback must not be called when HTTP returns 200")
		}
	})

	t.Run("http_fails_with_custom_url_skips_mcp_fallback", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "http://127.0.0.1:1/health")
		mcpCalled := false
		setEngramMCPProcessProbe(func(context.Context) bool {
			mcpCalled = true
			return true
		})
		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})
		ok, ver, mode := probeEngram(context.Background())
		if ok || ver != "" || mode != "" {
			t.Fatalf("probeEngram() = (%v, %q, %q), want (false, \"\", \"\")", ok, ver, mode)
		}
		if mcpCalled {
			t.Fatal("MCP fallback must not be called when GENTLE_ODD_ENGRAM_HEALTH_URL is explicitly set")
		}
	})

	t.Run("http_fails_no_custom_url_mcp_running", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
		setEngramMCPProcessProbe(func(context.Context) bool { return true })
		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})
		ok, ver, mode := probeEngram(context.Background())
		if !ok || ver != "" || mode != EngramModeMCP {
			t.Fatalf("probeEngram() = (%v, %q, %q), want (true, \"\", %q)", ok, ver, mode, EngramModeMCP)
		}
	})

	t.Run("http_500_no_custom_url_falls_back_to_mcp", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
		setEngramMCPProcessProbe(func(context.Context) bool { return true })
		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(http.NoBody),
				Header:     make(http.Header),
			}, nil
		})
		ok, ver, mode := probeEngram(context.Background())
		if !ok || ver != "" || mode != EngramModeMCP {
			t.Fatalf("probeEngram() = (%v, %q, %q), want (true, \"\", %q)", ok, ver, mode, EngramModeMCP)
		}
	})

	t.Run("http_fails_no_custom_url_mcp_not_running", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
		setEngramMCPProcessProbe(func(context.Context) bool { return false })
		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Body:       io.NopCloser(http.NoBody),
				Header:     make(http.Header),
			}, nil
		})
		ok, ver, mode := probeEngram(context.Background())
		if ok || ver != "" || mode != "" {
			t.Fatalf("probeEngram() = (%v, %q, %q), want (false, \"\", \"\")", ok, ver, mode)
		}
	})

	t.Run("canceled_ctx_skips_mcp_fallback", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
		mcpCalled := false
		setEngramMCPProcessProbe(func(context.Context) bool {
			mcpCalled = true
			return true
		})
		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ok, ver, mode := probeEngram(ctx)
		if ok || ver != "" || mode != "" {
			t.Fatalf("probeEngram(canceled) = (%v, %q, %q), want (false, \"\", \"\")", ok, ver, mode)
		}
		if mcpCalled {
			t.Fatal("MCP fallback must not be called when ctx is canceled")
		}
	})

	t.Run("nil_mcp_probe_returns_false_without_panic", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
		setEngramMCPProcessProbe(nil)
		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})
		ok, ver, mode := probeEngram(context.Background())
		if ok || ver != "" || mode != "" {
			t.Fatalf("probeEngram(nil probe) = (%v, %q, %q), want (false, \"\", \"\")", ok, ver, mode)
		}
	})

	t.Run("collect_slow_snapshot_propagates_engram_mode", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")
		repo := t.TempDir()

		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"version":"3.0.0"}`)),
				Header:     make(http.Header),
			}, nil
		})
		setEngramMCPProcessProbe(func(context.Context) bool { return false })
		slowHTTP := CollectSlowSnapshot(context.Background(), repo, time.Now().UTC())
		if !slowHTTP.EngramOK || slowHTTP.EngramMode != EngramModeHTTP || slowHTTP.EngramVersion != "3.0.0" {
			t.Fatalf("CollectSlowSnapshot(http) = (%v, %q, %q)", slowHTTP.EngramOK, slowHTTP.EngramMode, slowHTTP.EngramVersion)
		}

		engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		})
		setEngramMCPProcessProbe(func(context.Context) bool { return true })
		slowMCP := CollectSlowSnapshot(context.Background(), repo, time.Now().UTC())
		if !slowMCP.EngramOK || slowMCP.EngramMode != EngramModeMCP || slowMCP.EngramVersion != "" {
			t.Fatalf("CollectSlowSnapshot(mcp) = (%v, %q, %q)", slowMCP.EngramOK, slowMCP.EngramMode, slowMCP.EngramVersion)
		}
	})
}

func TestCanonicalMemoryAndTrackingTaskSchema(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "..", "skills", "gentle-ai", "references", "memory-and-tracking.md")
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read %s: %v", schemaPath, err)
	}

	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(raw, "\n")

	inCodeBlock := false
	inTasks := false
	var taskLines []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if inCodeBlock && inTasks {
				break
			}
			inCodeBlock = !inCodeBlock
			continue
		}
		if !inCodeBlock {
			continue
		}
		if strings.HasPrefix(trimmed, "## ") {
			heading := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
			if heading == "tasks" {
				inTasks = true
				continue
			}
			if inTasks {
				break
			}
			continue
		}
		if inTasks && trimmed != "" {
			taskLines = append(taskLines, trimmed)
		}
	}

	if len(taskLines) < 2 {
		t.Fatalf("expected at least 2 task lines in ## Tasks schema of %s, got %d (%v)", schemaPath, len(taskLines), taskLines)
	}

	var parsed []TaskItem
	for _, line := range taskLines {
		item, ok := parseTaskLine(line)
		if !ok {
			t.Fatalf("parseTaskLine(%q) returned ok=false", line)
		}
		parsed = append(parsed, item)
	}

	const wantTitle = "Short imperative task title"
	wantIDs := []string{"T1", "T2"}
	for i, wantID := range wantIDs {
		if parsed[i].ID != wantID {
			t.Errorf("parsed[%d].ID = %q, want %q", i, parsed[i].ID, wantID)
		}
	}

	for _, item := range parsed {
		if item.Title == "" || item.Title == item.ID || item.Title == "-" {
			t.Errorf("schema task %s parsed without human-readable title: %+v", item.ID, item)
		}
		if item.Title != wantTitle {
			t.Errorf("schema task %s parsed Title = %q, want %q", item.ID, item.Title, wantTitle)
		}
	}

	agentsPath := filepath.Join("..", "..", "..", "..", "rules", "AGENTS.md")
	agentsData, err := os.ReadFile(agentsPath)
	if err != nil {
		t.Fatalf("read %s: %v", agentsPath, err)
	}
	var agentsTaskExample string
	for _, line := range strings.Split(strings.ReplaceAll(string(agentsData), "\r\n", "\n"), "\n") {
		if !strings.Contains(line, "## Tasks") {
			continue
		}
		start := strings.Index(line, "`- [ ] T1 |")
		if start < 0 {
			continue
		}
		rest := line[start+1:]
		if end := strings.Index(rest, "`"); end >= 0 {
			agentsTaskExample = rest[:end]
		}
		break
	}
	if agentsTaskExample == "" {
		t.Fatalf("could not find inline backticked `- [ ] T1 | ...` example in ## Tasks bullet of %s", agentsPath)
	}
	if agentsTaskExample != taskLines[0] {
		t.Errorf("AGENTS.md T1 example = %q, want %q (from %s)", agentsTaskExample, taskLines[0], schemaPath)
	}
	agentsItem, ok := parseTaskLine(agentsTaskExample)
	if !ok {
		t.Fatalf("parseTaskLine(%q) from %s returned ok=false", agentsTaskExample, agentsPath)
	}
	if agentsItem.ID != "T1" || agentsItem.Title != wantTitle || agentsItem.Status != "pending" {
		t.Errorf("AGENTS.md T1 example parsed as %+v, want {ID:\"T1\" Title:%q Status:\"pending\"}", agentsItem, wantTitle)
	}

	if t.Failed() {
		return
	}

	baseLine := taskLines[0]
	const sampleEvidence = "c245600, vitest PASS"
	variants := []struct {
		name       string
		checkbox   string
		status     string
		evidence   string
		wantStatus string
	}{
		{name: "in_progress_with_evidence", checkbox: "- [ ] ", status: "in_progress", evidence: sampleEvidence, wantStatus: "in_progress"},
		{name: "done_status_with_evidence", checkbox: "- [ ] ", status: "done", evidence: sampleEvidence, wantStatus: "done"},
		{name: "checked_box_with_evidence", checkbox: "- [x] ", status: "pending", evidence: sampleEvidence, wantStatus: "done"},
		{name: "checked_box_done_status_with_evidence", checkbox: "- [x] ", status: "done", evidence: sampleEvidence, wantStatus: "done"},
	}

	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			line := strings.NewReplacer(
				"- [ ] ", tc.checkbox,
				"status: pending", "status: "+tc.status,
				"evidence: -", "evidence: "+tc.evidence,
			).Replace(baseLine)
			got, ok := parseTaskLine(line)
			if !ok {
				t.Fatalf("parseTaskLine(%q) returned ok=false", line)
			}
			if got.Status != tc.wantStatus {
				t.Errorf("parseTaskLine(%q).Status = %q, want %q", line, got.Status, tc.wantStatus)
			}
			if got.Title != wantTitle {
				t.Errorf("parseTaskLine(%q).Title = %q, want %q", line, got.Title, wantTitle)
			}
			if strings.Contains(got.Title, "c245600") || strings.Contains(got.Title, "vitest") {
				t.Errorf("parseTaskLine(%q).Title unexpectedly used evidence text: %q", line, got.Title)
			}
		})
	}
}

func TestResolveRDDStatusHeadDriftAndStale(t *testing.T) {
	t.Run("old_frozen_receipt_on_earlier_head_reports_review_due", func(t *testing.T) {
		rep := &rdd.StatusReport{
			LatestReceipt: &rdd.Receipt{
				LineageID: "review-old-frozen",
				Status:    "frozen",
				HeadSHA:   "1111aaaa",
			},
		}
		ass := &rdd.Assessment{
			HeadSHA:   "2222bbbb",
			Tier:      "high_risk",
			ReviewDue: true,
		}
		got := resolveRDDStatus(rep, nil, ass, nil, true)
		if got.Status != "review_due" || got.Lineage != "review-old-frozen" || !got.ReviewDue {
			t.Fatalf("resolveRDDStatus(old frozen) = %+v, want status=review_due lineage=review-old-frozen reviewDue=true", got)
		}
	})

	t.Run("old_approved_receipt_on_earlier_head_reports_review_due", func(t *testing.T) {
		rep := &rdd.StatusReport{
			LatestReceipt: &rdd.Receipt{
				LineageID: "review-old-approved",
				Status:    "approved",
				HeadSHA:   "1111aaaa",
			},
		}
		ass := &rdd.Assessment{
			HeadSHA:   "2222bbbb",
			Tier:      "high_risk",
			ReviewDue: true,
		}
		got := resolveRDDStatus(rep, nil, ass, nil, true)
		if got.Status != "review_due" || got.Lineage != "review-old-approved" || !got.ReviewDue {
			t.Fatalf("resolveRDDStatus(old approved) = %+v, want status=review_due lineage=review-old-approved reviewDue=true", got)
		}
	})

	t.Run("assess_err_with_head_drift_reports_stale_instead_of_acknowledged", func(t *testing.T) {
		rep := &rdd.StatusReport{
			LatestReceipt: &rdd.Receipt{
				LineageID: "review-ack-drifted",
				Status:    "acknowledged",
				HeadSHA:   "1111aaaa",
			},
		}
		got := resolveRDDStatusWithHead(rep, nil, nil, errors.New("untracked files present; pass --committed-only"), false, "2222bbbb")
		if got.Status != "stale" || got.Lineage != "review-ack-drifted" || !got.ReviewDue {
			t.Fatalf("resolveRDDStatusWithHead(drifted ack + assessErr) = %+v, want status=stale lineage=review-ack-drifted reviewDue=true", got)
		}
	})

	t.Run("assess_err_with_approved_head_drift_reports_stale", func(t *testing.T) {
		rep := &rdd.StatusReport{
			LatestReceipt: &rdd.Receipt{
				LineageID: "review-app-drifted",
				Status:    "approved",
				HeadSHA:   "1111aaaa",
			},
		}
		got := resolveRDDStatusWithHead(rep, nil, nil, errors.New("assess failed"), true, "2222bbbb")
		if got.Status != "stale" || got.Lineage != "review-app-drifted" || !got.ReviewDue {
			t.Fatalf("resolveRDDStatusWithHead(drifted approved + assessErr) = %+v, want status=stale lineage=review-app-drifted reviewDue=true", got)
		}
	})
}

func TestCollectRDDStatusRetriesCommittedOnlyOnUntrackedError(t *testing.T) {
	origStatus := rddStatusFn
	origAssess := rddAssessFn
	t.Cleanup(func() {
		rddStatusFn = origStatus
		rddAssessFn = origAssess
	})

	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())

	var calls []bool
	rddStatusFn = func(cwd, lineageID string) (*rdd.StatusReport, error) {
		return &rdd.StatusReport{
			LatestReceipt: &rdd.Receipt{
				LineageID:       "review-prev-ack",
				Status:          "acknowledged",
				HeadSHA:         "1111aaaa",
				CandidateSHA256: "oldhash",
			},
		}, nil
	}
	rddAssessFn = func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
		calls = append(calls, opts.CommittedOnly)
		if !opts.CommittedOnly {
			return nil, errors.New("cannot assess working tree with untracked files; re-run with --committed-only")
		}
		return &rdd.Assessment{
			HeadSHA:         "2222bbbb",
			CandidateSHA256: "newhash",
			Tier:            "high_risk",
			ReviewDue:       true,
			ReviewDueReason: "high_risk",
		}, nil
	}

	got := collectRDDStatus(t.TempDir(), GitSummary{IsRepo: true, DirtyCount: 1, HeadSHA: "2222bbbb"})
	if len(calls) != 2 || calls[0] != false || calls[1] != true {
		t.Fatalf("expected assess calls [false, true], got %v", calls)
	}
	if got.Status != "review_due" || !got.ReviewDue || got.Lineage != "review-prev-ack" {
		t.Fatalf("collectRDDStatus after retry = %+v, want review_due with ReviewDue=true", got)
	}
}

func TestCollectRDDStatusUsesAcknowledgedAncestorAsBaseRef(t *testing.T) {
	rddProbeMu.Lock()
	origStatus := rddStatusFn
	origAssess := rddAssessFn
	origAncestor := gitAncestorFn
	rddProbeMu.Unlock()
	t.Cleanup(func() {
		rddProbeMu.Lock()
		rddStatusFn = origStatus
		rddAssessFn = origAssess
		gitAncestorFn = origAncestor
		rddProbeMu.Unlock()
	})

	setProbes := func(anc func(string, string, string) bool, st func(string, string) (*rdd.StatusReport, error), as func(rdd.AssessOptions) (*rdd.Assessment, error)) {
		rddProbeMu.Lock()
		gitAncestorFn = anc
		rddStatusFn = st
		rddAssessFn = as
		rddProbeMu.Unlock()
	}

	t.Run("ancestor_true_passes_base_ref_and_up_to_date_persists_verdict", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		var seenOpts []rdd.AssessOptions
		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool {
				return ancestorSHA == "c53bee1" && headSHA == "74cd965"
			},
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return &rdd.StatusReport{
					LatestReceipt: &rdd.Receipt{
						LineageID:       "review-ack-base",
						Status:          "acknowledged",
						HeadSHA:         "c53bee1",
						CommittedOnly:   true,
						CandidateSHA256: "oldhash",
					},
				}, nil
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				seenOpts = append(seenOpts, opts)
				if !opts.CommittedOnly {
					return nil, errors.New("cannot assess working tree with untracked files; re-run with --committed-only")
				}
				return &rdd.Assessment{
					HeadSHA:         "74cd965",
					CandidateSHA256: "newhash",
					Tier:            "low",
					ReviewDue:       false,
				}, nil
			},
		)

		got := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 1, HeadSHA: "74cd965"})
		if len(seenOpts) != 2 {
			t.Fatalf("expected 2 assess calls (initial + untracked retry), got %d", len(seenOpts))
		}
		if seenOpts[0].BaseRef != "c53bee1" || seenOpts[1].BaseRef != "c53bee1" {
			t.Fatalf("expected BaseRef=c53bee1 on both calls, got %+v", seenOpts)
		}
		if seenOpts[0].CommittedOnly || !seenOpts[1].CommittedOnly {
			t.Fatalf("expected CommittedOnly [false, true], got %+v", seenOpts)
		}
		if got.Status != "up to date" || got.ReviewDue {
			t.Fatalf("got = %+v, want status='up to date' ReviewDue=false", got)
		}

		cached, ok := telemetry.LoadRDDVerdict(repo)
		if !ok {
			t.Fatalf("expected RDD verdict persisted for %q", repo)
		}
		if cached.HeadSHA != "74cd965" || cached.Status != "up to date" || cached.ReviewDue {
			t.Fatalf("unexpected persisted verdict: %+v", cached)
		}
	})

	t.Run("ancestor_true_delta_review_due_reports_review_due", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		var seenBaseRef string
		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool { return true },
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return &rdd.StatusReport{
					LatestReceipt: &rdd.Receipt{
						LineageID:     "review-ack-base",
						Status:        "acknowledged",
						HeadSHA:       "c53bee1",
						CommittedOnly: true,
					},
				}, nil
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				seenBaseRef = opts.BaseRef
				return &rdd.Assessment{
					HeadSHA:   "74cd965",
					Tier:      "high_risk",
					ReviewDue: true,
				}, nil
			},
		)

		got := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 0, HeadSHA: "74cd965"})
		if seenBaseRef != "c53bee1" {
			t.Fatalf("expected BaseRef=c53bee1, got %q", seenBaseRef)
		}
		if got.Status != "review_due" || !got.ReviewDue || got.Tier != "high_risk" {
			t.Fatalf("got = %+v, want review_due high_risk", got)
		}

		cached, ok := telemetry.LoadRDDVerdict(repo)
		if !ok || cached.Status != "review_due" || !cached.ReviewDue || cached.Tier != "high_risk" {
			t.Fatalf("unexpected persisted review_due verdict: ok=%v %+v", ok, cached)
		}
	})

	t.Run("ancestor_false_falls_back_to_empty_base_ref", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		var seenBaseRef string
		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool { return false },
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return &rdd.StatusReport{
					LatestReceipt: &rdd.Receipt{
						LineageID:     "review-rebased",
						Status:        "acknowledged",
						HeadSHA:       "deadbee",
						CommittedOnly: true,
					},
				}, nil
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				seenBaseRef = opts.BaseRef
				return &rdd.Assessment{
					HeadSHA:   "74cd965",
					Tier:      "high_risk",
					ReviewDue: true,
				}, nil
			},
		)

		got := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 0, HeadSHA: "74cd965"})
		if seenBaseRef != "" {
			t.Fatalf("expected empty BaseRef when ackHead is not ancestor, got %q", seenBaseRef)
		}
		if got.Status != "review_due" {
			t.Fatalf("got = %+v, want review_due", got)
		}
	})

	t.Run("symbolic_head_rejected_as_base_ref", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		var seenBaseRef string
		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool { return true },
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return &rdd.StatusReport{
					LatestReceipt: &rdd.Receipt{
						LineageID:     "review-sym-head",
						Status:        "acknowledged",
						HeadSHA:       "HEAD",
						CommittedOnly: true,
					},
				}, nil
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				seenBaseRef = opts.BaseRef
				return &rdd.Assessment{
					HeadSHA:   "74cd965",
					Tier:      "low",
					ReviewDue: false,
				}, nil
			},
		)

		_ = collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 0, HeadSHA: "74cd965"})
		if seenBaseRef != "" {
			t.Fatalf("expected empty BaseRef for symbolic HEAD, got %q", seenBaseRef)
		}
	})

	t.Run("non_committed_only_ack_rejected_as_base_ref", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		var seenBaseRef string
		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool { return true },
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return &rdd.StatusReport{
					LatestReceipt: &rdd.Receipt{
						LineageID:     "review-wt-ack",
						Status:        "acknowledged",
						HeadSHA:       "c53bee1",
						CommittedOnly: false,
					},
				}, nil
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				seenBaseRef = opts.BaseRef
				return &rdd.Assessment{
					HeadSHA:   "74cd965",
					Tier:      "low",
					ReviewDue: false,
				}, nil
			},
		)

		_ = collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 0, HeadSHA: "74cd965"})
		if seenBaseRef != "" {
			t.Fatalf("expected empty BaseRef for CommittedOnly=false ack receipt, got %q", seenBaseRef)
		}
	})

	t.Run("tracked_dirty_skips_verdict_persistence", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool { return true },
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return &rdd.StatusReport{
					LatestReceipt: &rdd.Receipt{
						LineageID:     "review-ack-dirty",
						Status:        "acknowledged",
						HeadSHA:       "c53bee1",
						CommittedOnly: true,
					},
				}, nil
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				if !opts.CommittedOnly {
					return nil, errors.New("cannot assess working tree with untracked files; re-run with --committed-only")
				}
				return &rdd.Assessment{
					HeadSHA:   "74cd965",
					Tier:      "low",
					ReviewDue: false,
				}, nil
			},
		)

		got := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 1, HasTrackedDirty: true, HeadSHA: "74cd965"})
		if got.Status != "up to date" {
			t.Fatalf("got.Status = %q, want up to date", got.Status)
		}
		if _, ok := telemetry.LoadRDDVerdict(repo); ok {
			t.Fatalf("verdict must not be persisted when HasTrackedDirty is true")
		}
	})

	t.Run("assess_err_stale_status_not_persisted", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool { return true },
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return &rdd.StatusReport{
					LatestReceipt: &rdd.Receipt{
						LineageID:     "review-ack-stale",
						Status:        "acknowledged",
						HeadSHA:       "c53bee1",
						CommittedOnly: true,
					},
				}, nil
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				return nil, errors.New("assess transient failure")
			},
		)

		got := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 0, HeadSHA: "74cd965"})
		if got.Status != "stale" {
			t.Fatalf("got.Status = %q, want stale", got.Status)
		}
		if _, ok := telemetry.LoadRDDVerdict(repo); ok {
			t.Fatalf("stale/error-derived verdict must not be persisted")
		}
	})

	t.Run("unavailable_status_not_persisted", func(t *testing.T) {
		t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
		t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
		repo := t.TempDir()

		setProbes(
			func(repoRoot, ancestorSHA, headSHA string) bool { return false },
			func(cwd, lineageID string) (*rdd.StatusReport, error) {
				return nil, errors.New("status boom")
			},
			func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
				return nil, errors.New("assess boom")
			},
		)

		got := collectRDDStatus(repo, GitSummary{IsRepo: true, DirtyCount: 0, HeadSHA: "74cd965"})
		if got.Status != "unavailable" {
			t.Fatalf("got.Status = %q, want unavailable", got.Status)
		}
		if _, ok := telemetry.LoadRDDVerdict(repo); ok {
			t.Fatalf("unavailable verdict must not be persisted")
		}
	})
}

func TestParseFeatureTasksPrefersNewestIncomplete(t *testing.T) {
	root := t.TempDir()
	tasksDir := filepath.Join(root, "odd", "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}

	activeFile := filepath.Join(tasksDir, "active-feature.md")
	if err := os.WriteFile(activeFile, []byte("## Tasks\n- [x] T1 | Done task | done\n- [/] T2 | Active task | in_progress\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	older := time.Now().Add(-30 * time.Minute)
	_ = os.Chtimes(activeFile, older, older)

	doneFile := filepath.Join(tasksDir, "newer-all-done.md")
	if err := os.WriteFile(doneFile, []byte("## Tasks\n- [x] T1 | Shipped | done\n- [-] T2 | Dropped | skipped\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ft := ParseFeatureTasks(root)
	if ft == nil {
		t.Fatal("ParseFeatureTasks returned nil")
	}
	if ft.Feature != "active-feature" {
		t.Fatalf("ParseFeatureTasks picked %q, want newest incomplete %q", ft.Feature, "active-feature")
	}
	if ft.Done != 1 || ft.Total != 2 {
		t.Fatalf("got done=%d total=%d, want 1/2", ft.Done, ft.Total)
	}
	if ft.Items[1].Status != "in_progress" {
		t.Fatalf("item[1].Status = %q, want in_progress for [/]", ft.Items[1].Status)
	}

	// Verify [-] parses as skipped.
	skippedItem, ok := parseTaskLine("- [-] T9 | S1 | Optional item")
	if !ok || skippedItem.Status != "skipped" {
		t.Fatalf("parseTaskLine([-]) = (%+v, %v), want status=skipped", skippedItem, ok)
	}
	inProgItem, ok := parseTaskLine("* [/] T10: Working item")
	if !ok || inProgItem.Status != "in_progress" {
		t.Fatalf("parseTaskLine([/]) = (%+v, %v), want status=in_progress", inProgItem, ok)
	}
}

func TestParseTasksMarkdownFlexibleHeadings(t *testing.T) {
	cases := []struct {
		name string
		md   string
		want int
	}{
		{
			name: "h3_tasks",
			md:   "# Feat\n\n### Tasks\n- [ ] T1 | One\n- [x] T2 | Two\n\n### Log\n- L1: ignored\n",
			want: 2,
		},
		{
			name: "h2_task_list",
			md:   "# Feat\n\n## Task List\n- [ ] T1 | One\n\n## Notes\n- T2 | Ignored\n",
			want: 1,
		},
		{
			name: "h2_tasks_with_paren_suffix",
			md:   "# Feat\n\n## Tasks (Wave 2)\n- [/] T1 | Active\n- [-] T2 | Skipped\n\n## Log\n- T3 | Ignored\n",
			want: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items := parseTasksMarkdown(tc.md)
			if len(items) != tc.want {
				t.Fatalf("parseTasksMarkdown(%s) got %d items (%+v), want %d", tc.name, len(items), items, tc.want)
			}
		})
	}
}

func TestCollectGitSummaryUnbornHEADNoDoubleCount(t *testing.T) {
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
	p := filepath.Join(repo, "app.go")
	if err := os.WriteFile(p, []byte("package main\n\nfunc A() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	// Modify same file after staging so both staged and unstaged diffs contain app.go.
	if err := os.WriteFile(p, []byte("package main\n\nfunc A() {}\nfunc B() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sum := collectGitSummary(context.Background(), repo)
	if sum.AddedLines != 4 || sum.DeletedLines != 0 {
		t.Fatalf("unborn HEAD diff = (+%d, -%d), want (+4, -0)", sum.AddedLines, sum.DeletedLines)
	}
	if sum.HeadSHA != "" {
		t.Fatalf("unborn HEAD HeadSHA = %q, want empty", sum.HeadSHA)
	}

	files, added, deleted := parseNumstatStats("3\t0\tapp.go\n1\t0\tapp.go\n")
	if files != 1 || added != 4 || deleted != 0 {
		t.Fatalf("parseNumstatStats(dup path) = (%d, %d, %d), want (1, 4, 0)", files, added, deleted)
	}
}

func TestCollectSlowSnapshotConcurrentProbes(t *testing.T) {
	t.Setenv("GENTLE_ODD_GENTLE_AI_BIN", "none")
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_ENGRAM_HEALTH_URL", "")

	origClient := engramHTTPClient
	origProbe := currentEngramMCPProcessProbe()
	origStatus := rddStatusFn
	origAssess := rddAssessFn
	t.Cleanup(func() {
		engramHTTPClient = origClient
		setEngramMCPProcessProbe(origProbe)
		rddStatusFn = origStatus
		rddAssessFn = origAssess
	})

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
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	rddEntered := make(chan struct{}, 1)
	engramEntered := make(chan struct{}, 1)
	release := make(chan struct{})

	rddStatusFn = func(cwd, lineageID string) (*rdd.StatusReport, error) {
		select {
		case rddEntered <- struct{}{}:
		default:
		}
		select {
		case <-engramEntered:
			close(release)
		case <-time.After(1 * time.Second):
		}
		return &rdd.StatusReport{}, nil
	}
	rddAssessFn = func(opts rdd.AssessOptions) (*rdd.Assessment, error) {
		return &rdd.Assessment{HeadSHA: "abc", Tier: "passive"}, nil
	}
	setEngramMCPProcessProbe(func(context.Context) bool { return false })
	engramHTTPClient = newEngramHTTPStub(func(*http.Request) (*http.Response, error) {
		select {
		case engramEntered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-time.After(1 * time.Second):
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"version":"4.0.0"}`)),
			Header:     make(http.Header),
		}, nil
	})

	start := time.Now()
	slow := CollectSlowSnapshot(context.Background(), repo, start)
	elapsed := time.Since(start)
	if !slow.EngramOK || slow.EngramVersion != "4.0.0" {
		t.Fatalf("expected Engram OK 4.0.0, got ok=%v ver=%q", slow.EngramOK, slow.EngramVersion)
	}
	if !slow.Git.IsRepo || slow.Git.HeadSHA == "" {
		t.Fatalf("expected Git.IsRepo and HeadSHA populated, got %+v", slow.Git)
	}
	if elapsed >= 900*time.Millisecond {
		t.Fatalf("CollectSlowSnapshot probes ran sequentially (elapsed=%v), expected concurrent execution", elapsed)
	}
}

func TestDefaultIsGitAncestor(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Tester")

	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "child")
	childSHA := runGit("rev-parse", "HEAD")

	// Create a diverged branch from baseSHA so divergedSHA is not an ancestor of childSHA.
	runGit("checkout", "-b", "diverged", baseSHA)
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("div\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "b.txt")
	runGit("commit", "-m", "diverged")
	divergedSHA := runGit("rev-parse", "HEAD")

	cases := []struct {
		name     string
		ancestor string
		head     string
		want     bool
	}{
		{name: "strict_ancestor", ancestor: baseSHA, head: childSHA, want: true},
		{name: "diverged_commit", ancestor: divergedSHA, head: childSHA, want: false},
		{name: "option_injection_ancestor", ancestor: "--help", head: childSHA, want: false},
		{name: "option_injection_head", ancestor: baseSHA, head: "--help", want: false},
		{name: "empty_ancestor", ancestor: "", head: childSHA, want: false},
		{name: "empty_head", ancestor: baseSHA, head: "", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultIsGitAncestor(repo, tc.ancestor, tc.head); got != tc.want {
				t.Fatalf("defaultIsGitAncestor(%q, %q) = %v, want %v", tc.ancestor, tc.head, got, tc.want)
			}
		})
	}
}

func TestCollectGitSummaryHasTrackedDirty(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}

	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	// Clean repo
	sum := collectGitSummary(context.Background(), repo)
	if sum.DirtyCount != 0 || sum.HasTrackedDirty {
		t.Fatalf("clean repo: DirtyCount=%d HasTrackedDirty=%v, want 0/false", sum.DirtyCount, sum.HasTrackedDirty)
	}

	// Untracked odd/ file only
	if err := os.MkdirAll(filepath.Join(repo, "odd", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "odd", "tasks", "t.md"), []byte("notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum = collectGitSummary(context.Background(), repo)
	if sum.DirtyCount != 0 || sum.HasTrackedDirty {
		t.Fatalf("untracked odd only: DirtyCount=%d HasTrackedDirty=%v, want 0/false", sum.DirtyCount, sum.HasTrackedDirty)
	}

	// Untracked non-odd file only
	if err := os.MkdirAll(filepath.Join(repo, ".playwright-mcp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".playwright-mcp", "trace.zip"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum = collectGitSummary(context.Background(), repo)
	if sum.DirtyCount != 1 || sum.HasTrackedDirty {
		t.Fatalf("untracked non-odd only: DirtyCount=%d HasTrackedDirty=%v, want 1/false", sum.DirtyCount, sum.HasTrackedDirty)
	}

	// Tracked modified file
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum = collectGitSummary(context.Background(), repo)
	if !sum.HasTrackedDirty || sum.DirtyCount != 2 {
		t.Fatalf("tracked modified: DirtyCount=%d HasTrackedDirty=%v, want 2/true", sum.DirtyCount, sum.HasTrackedDirty)
	}

	// Reset modification, add staged new file -> HasTrackedDirty must be true
	runGit("checkout", "--", "README.md")
	if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "staged.txt")
	sum = collectGitSummary(context.Background(), repo)
	if !sum.HasTrackedDirty {
		t.Fatalf("staged new file: HasTrackedDirty=%v, want true", sum.HasTrackedDirty)
	}
}
