package sidebar

import (
	"os"
	"path/filepath"
	"testing"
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
