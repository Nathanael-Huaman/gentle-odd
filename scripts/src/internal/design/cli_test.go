package design

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunCLIUsageAndUnknownSubcommand(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	if err := runCLIWithIO(nil, "1.7.0", strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("empty args returned error: %v", err)
	}
	if !strings.Contains(out.String(), "gentle-odd design") {
		t.Fatalf("expected usage output for empty args, got:\n%s", out.String())
	}

	for _, helpArg := range []string{"-h", "--help", "help"} {
		out.Reset()
		errOut.Reset()
		if err := runCLIWithIO([]string{helpArg}, "1.7.0", strings.NewReader(""), &out, &errOut); err != nil {
			t.Fatalf("%s returned error: %v", helpArg, err)
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Fatalf("%s missing usage output:\n%s", helpArg, out.String())
		}
	}

	err := RunCLI([]string{"unknown-cmd"}, "1.7.0")
	if err == nil || !strings.Contains(err.Error(), "unknown design subcommand") {
		t.Fatalf("expected unknown subcommand error, got: %v", err)
	}

	if err := RunCLI([]string{"--help"}, "1.7.0"); err != nil {
		t.Fatalf("RunCLI --help failed: %v", err)
	}
}

func TestListCLI(t *testing.T) {
	t.Parallel()
	ws := createServiceTestWorkspace(t)

	// Text output
	var out, errOut bytes.Buffer
	if err := runCLIWithIO([]string{"list", "--cwd", ws}, "1.7.0", strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("list text failed: %v", err)
	}
	if !strings.Contains(out.String(), "Designs in design/ (1):") || !strings.Contains(out.String(), "alpha: Alpha Design") {
		t.Fatalf("unexpected list text output:\n%s", out.String())
	}

	// JSON output
	out.Reset()
	errOut.Reset()
	if err := runCLIWithIO([]string{"list", "--cwd", ws, "--json"}, "1.7.0", strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("list --json failed: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
		t.Fatalf("list --json invalid JSON: %v\n%s", err, out.String())
	}
	designs, ok := payload["designs"].([]any)
	if !ok || len(designs) != 1 {
		t.Fatalf("expected 1 design in JSON output, got %#v", payload["designs"])
	}
	if _, ok := payload["canvas"].(map[string]any); !ok {
		t.Fatalf("missing canvas details in JSON output: %#v", payload)
	}

	// Positional arg rejection
	out.Reset()
	errOut.Reset()
	err := runListCLIWithWriter([]string{"extra-arg"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "no positional arguments") {
		t.Fatalf("expected positional arg rejection, got: %v", err)
	}

	// Missing --cwd error
	err = runListCLIWithWriter([]string{"--cwd", filepath.Join(ws, "does-not-exist")}, &out, &errOut)
	if err == nil {
		t.Fatal("expected error for nonexistent --cwd")
	}

	// --help exits cleanly
	if err := runListCLIWithWriter([]string{"--help"}, &out, &errOut); err != nil {
		t.Fatalf("list --help failed: %v", err)
	}
}

func TestStatusCLI(t *testing.T) {
	t.Parallel()

	// Empty workspace without design/
	emptyWS := t.TempDir()
	var out, errOut bytes.Buffer
	if err := runCLIWithIO([]string{"status", "--cwd", emptyWS}, "1.7.0", strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("status on empty workspace failed: %v", err)
	}
	emptyOut := out.String()
	if !strings.Contains(emptyOut, "Designs: 0") ||
		!strings.Contains(emptyOut, "System board: missing") ||
		!strings.Contains(emptyOut, "System tokens: design/system.md missing") ||
		!strings.Contains(emptyOut, "Open comments: 0") {
		t.Fatalf("unexpected status output for empty workspace:\n%s", emptyOut)
	}

	// Populated workspace with system.html, stale system.md, open comments, and corrupt comments.json
	ws := createServiceTestWorkspace(t)
	designRoot := filepath.Join(ws, "design")
	if err := os.WriteFile(filepath.Join(designRoot, "system.html"), []byte("<!doctype html><html><body>Sys</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	sysMD := filepath.Join(designRoot, "system.md")
	if err := os.WriteFile(sysMD, []byte("# Tokens\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcDir := filepath.Join(ws, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "tokens.css"), []byte(":root{--a:1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCommentStore(designRoot).Add("alpha", CommentInput{
		File:     "01-main.html",
		Selector: "h1",
		Excerpt:  "Hi",
		Comment:  "Adjust spacing",
	}); err != nil {
		t.Fatal(err)
	}

	// Up-to-date system.md first (touch system.md after tokens.css)
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(sysMD, future, future); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runStatusCLIWithWriter([]string{"--cwd", ws}, &out, &errOut); err != nil {
		t.Fatalf("status up-to-date failed: %v", err)
	}
	upOut := out.String()
	if !strings.Contains(upOut, "Designs: 1") ||
		!strings.Contains(upOut, "System board: design/system.html (present)") ||
		!strings.Contains(upOut, "System tokens: design/system.md up to date") ||
		!strings.Contains(upOut, "Open comments: 1") {
		t.Fatalf("unexpected up-to-date status output:\n%s", upOut)
	}

	// Make system.md stale and add corrupt beta comments.json for warning line
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(sysMD, past, past); err != nil {
		t.Fatal(err)
	}
	betaDir := filepath.Join(designRoot, "beta")
	if err := os.MkdirAll(betaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(betaDir, "design.json"), []byte(`{"title":"Beta","artboards":[{"file":"01-b.html","title":"B","width":1200,"height":800}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(betaDir, "comments.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := runStatusCLIWithWriter([]string{"--cwd", ws}, &out, &errOut); err != nil {
		t.Fatalf("status stale failed: %v", err)
	}
	staleOut := out.String()
	if !strings.Contains(staleOut, "System tokens: design/system.md stale") ||
		!strings.Contains(staleOut, "Warning:") {
		t.Fatalf("unexpected stale status output:\n%s", staleOut)
	}

	// Positional arg rejection & missing --cwd
	if err := runStatusCLIWithWriter([]string{"extra"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "no positional arguments") {
		t.Fatalf("expected positional arg error, got: %v", err)
	}
	if err := runStatusCLIWithWriter([]string{"--cwd", filepath.Join(ws, "missing")}, &out, &errOut); err == nil {
		t.Fatal("expected error for missing --cwd")
	}
	if err := runStatusCLIWithWriter([]string{"--help"}, &out, &errOut); err != nil {
		t.Fatalf("status --help failed: %v", err)
	}
}

func TestServeCLIFlagValidationAndNoOpen(t *testing.T) {
	t.Parallel()
	ws := createServiceTestWorkspace(t)
	var out, errOut bytes.Buffer

	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "negative port", args: []string{"--cwd", ws, "--port", "-1"}, want: "must be between 0 and 65535"},
		{name: "port too high", args: []string{"--cwd", ws, "--port", "65536"}, want: "must be between 0 and 65535"},
		{name: "slug conflict", args: []string{"--cwd", ws, "--slug", "alpha", "alpha"}, want: "not both"},
		{name: "too many positional", args: []string{"--cwd", ws, "alpha", "beta"}, want: "at most one positional slug"},
		{name: "invalid slug", args: []string{"--cwd", ws, "--slug", "../evil"}, want: `No design "../evil"`},
		{name: "unknown slug", args: []string{"--cwd", ws, "nonexistent"}, want: `No design "nonexistent"`},
		{name: "missing cwd", args: []string{"--cwd", filepath.Join(ws, "missing")}, want: "not accessible"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var o, eo bytes.Buffer
			err := runServeCLIWithIO(context.Background(), tc.args, &o, &eo)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	if err := runServeCLIWithIO(context.Background(), []string{"--help"}, &out, &errOut); err != nil {
		t.Fatalf("serve --help failed: %v", err)
	}

	// Valid --no-open serve starts and exits cleanly on context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var serveOut, serveErr syncBuffer
	go func() {
		done <- runServeCLIWithIO(ctx, []string{"--cwd", ws, "--slug", "alpha", "--port", "0", "--no-open"}, &serveOut, &serveErr)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(serveOut.String(), "Design canvas: http://127.0.0.1:") {
			break
		}
		select {
		case err := <-done:
			skipIfBindBlocked(t, err)
			t.Fatalf("serve exited unexpectedly early: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		skipIfBindBlocked(t, err)
		if err != nil {
			t.Fatalf("serve --no-open returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not exit after context cancellation")
	}
	if !strings.Contains(serveOut.String(), "/d/alpha/") {
		t.Fatalf("expected alpha canvas URL in output, got:\n%s", serveOut.String())
	}
}

func TestMCPCLIFlagsAndPinnedWorkspace(t *testing.T) {
	t.Parallel()
	ws := createServiceTestWorkspace(t)
	outside := t.TempDir()

	var out, errOut bytes.Buffer
	// Positional arg rejection
	err := runMCPCLIWithIO(context.Background(), []string{"unexpected"}, "1.7.0", strings.NewReader(""), &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "takes no positional arguments") {
		t.Fatalf("expected positional arg rejection, got: %v", err)
	}

	// Missing --cwd rejection
	err = runMCPCLIWithIO(context.Background(), []string{"--cwd", filepath.Join(ws, "missing")}, "1.7.0", strings.NewReader(""), &out, &errOut)
	if err == nil {
		t.Fatal("expected error for missing --cwd")
	}

	// --help exits cleanly
	if err := runMCPCLIWithIO(context.Background(), []string{"--help"}, "1.7.0", strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("mcp --help failed: %v", err)
	}

	// Explicit --cwd pins the workspace so escaping cwd overrides are rejected over MCP.
	reqIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"list"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"list","cwd":` + mustJSONString(t, outside) + `}}}`,
	}, "\n") + "\n"

	out.Reset()
	errOut.Reset()
	if err := runCLIWithIO([]string{"mcp", "--cwd", ws}, "1.7.0", strings.NewReader(reqIn), &out, &errOut); err != nil {
		t.Fatalf("mcp --cwd failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON-RPC responses, got %d:\n%s", len(lines), out.String())
	}
	var resp1, resp2 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &resp1); err != nil {
		t.Fatal(err)
	}
	if resp1["result"].(map[string]any)["isError"] != false {
		t.Fatalf("expected pinned workspace list to succeed, got: %s", lines[0])
	}
	if err := json.Unmarshal([]byte(lines[1]), &resp2); err != nil {
		t.Fatal(err)
	}
	res2 := resp2["result"].(map[string]any)
	if res2["isError"] != true {
		t.Fatalf("expected escaping cwd override to fail under --cwd pinning, got: %s", lines[1])
	}
	errText := res2["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(errText, "escapes pinned workspace root") {
		t.Fatalf("unexpected error text for escaping cwd: %q", errText)
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
