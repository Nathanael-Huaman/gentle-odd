package tui

import (
	"strings"
	"testing"
)

func TestTUIVersionRenderingAndHelpExitsNil(t *testing.T) {
	if Version != "1.5.5" {
		t.Fatalf("tui.Version = %q, want %q", Version, "1.5.5")
	}

	app, _ := newTUIApp(t, []string{"model-a"})
	rendered := app.Render()
	if !strings.Contains(rendered, "gentle-odd v1.5.5") {
		t.Fatalf("expected TUI header to render gentle-odd v1.5.5, got:\n%s", rendered)
	}

	orig := Version
	Version = "9.9.9-test"
	defer func() { Version = orig }()
	if got := app.Render(); !strings.Contains(got, "gentle-odd v9.9.9-test") {
		t.Fatalf("expected TUI header to reflect Version override, got:\n%s", got)
	}

	for _, helpArg := range []string{"-h", "--help"} {
		if err := RunCLI([]string{helpArg}); err != nil {
			t.Errorf("tui.RunCLI(%q) returned %v, want nil", helpArg, err)
		}
	}
}
