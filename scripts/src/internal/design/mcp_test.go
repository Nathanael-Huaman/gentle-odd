package design

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServeMCPEndToEndStdioPipe(t *testing.T) {
	t.Setenv("GENTLE_DESIGN_OPEN_BROWSER", "0")
	ws := createServiceTestWorkspace(t)
	c, err := NewCommentStore(filepath.Join(ws, "design")).Add("alpha", CommentInput{
		File:     "01-main.html",
		Selector: "h1",
		Excerpt:  "Hello",
		Comment:  "Adjust font size",
	})
	if err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	svc := NewService()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		defer func() { _ = outW.Close() }()
		done <- ServeMCPWithService(ctx, inR, outW, svc, ws, "1.7.0")
	}()

	scan := bufio.NewScanner(outR)
	scan.Buffer(make([]byte, 64*1024), 10*1024*1024)

	send := func(line string) {
		t.Helper()
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatalf("write stdin failed: %v", err)
		}
	}
	recv := func() map[string]any {
		t.Helper()
		if !scan.Scan() {
			t.Fatalf("expected JSON-RPC response line, got EOF (err=%v)", scan.Err())
		}
		raw := scan.Bytes()
		if bytes.Contains(raw, []byte("\n")) {
			t.Fatalf("expected single-line JSON-RPC framing, got %q", raw)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("response line is not valid JSON: %v\nline: %s", err, raw)
		}
		return obj
	}

	// 1. initialize
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test"}}}`)
	resp := recv()
	resObj := resp["result"].(map[string]any)
	if resObj["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v, want 2025-03-26", resObj["protocolVersion"])
	}
	info := resObj["serverInfo"].(map[string]any)
	if info["name"] != "gentle-design" || info["version"] != "1.7.0" {
		t.Fatalf("unexpected serverInfo: %+v", info)
	}

	// 2. notifications/initialized (no response expected) + ping (id=2 must arrive next!)
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	resp = recv()
	if int(resp["id"].(float64)) != 2 {
		t.Fatalf("expected ping response id=2 (notification must produce no output), got %+v", resp)
	}

	// 3. tools/list
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	resp = recv()
	tools := resp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	names := map[string]bool{}
	for _, rawTool := range tools {
		tool := rawTool.(map[string]any)
		names[tool["name"].(string)] = true
		schema := tool["inputSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		if _, ok := props["cwd"]; !ok {
			t.Fatalf("tool %v schema missing optional cwd property", tool["name"])
		}
	}
	if !names[DesignToolName] || !names[DesignCommentsToolName] {
		t.Fatalf("missing expected tools: %+v", names)
	}

	// 4. tools/call gentle_design list
	send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"list"}}}`)
	resp = recv()
	callRes := resp["result"].(map[string]any)
	if callRes["isError"] != false {
		t.Fatalf("list returned isError=true: %+v", callRes)
	}
	if _, ok := callRes["structuredContent"].(map[string]any); !ok {
		t.Fatalf("expected structuredContent on list: %+v", callRes)
	}

	// 5. tools/call gentle_design_comments list + resolve
	send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"gentle_design_comments","arguments":{"action":"list","slug":"alpha"}}}`)
	resp = recv()
	callRes = resp["result"].(map[string]any)
	text := callRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, c.ID) {
		t.Fatalf("expected comment id %s in list response: %s", c.ID, text)
	}

	resolveReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "gentle_design_comments",
			"arguments": map[string]any{
				"action": "resolve",
				"slug":   "alpha",
				"ids":    []string{c.ID},
				"note":   "Updated font size",
			},
		},
	})
	send(string(resolveReq))
	resp = recv()
	callRes = resp["result"].(map[string]any)
	if callRes["isError"] != false {
		t.Fatalf("resolve returned isError=true: %+v", callRes)
	}

	// 6. Error handling: bad JSON (-32700), unknown method (-32601), unknown tool (-32602), invalid action (isError=true)
	send(`{bad json`)
	resp = recv()
	if int(resp["error"].(map[string]any)["code"].(float64)) != -32700 {
		t.Fatalf("expected -32700 parse error, got %+v", resp)
	}

	send(`{"jsonrpc":"2.0","id":7,"method":"unknown/method"}`)
	resp = recv()
	if int(resp["error"].(map[string]any)["code"].(float64)) != -32601 {
		t.Fatalf("expected -32601 method not found, got %+v", resp)
	}

	send(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	resp = recv()
	if int(resp["error"].(map[string]any)["code"].(float64)) != -32602 {
		t.Fatalf("expected -32602 unknown tool, got %+v", resp)
	}

	send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"bogus"}}}`)
	resp = recv()
	callRes = resp["result"].(map[string]any)
	if callRes["isError"] != true {
		t.Fatalf("expected isError=true for invalid action, got %+v", callRes)
	}

	// 7. Large (> 64 KiB) single-line request via bufio.Reader
	bigNote := strings.Repeat("a", 120*1024)
	bigReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "gentle_design",
			"arguments": map[string]any{
				"action": "handoff",
				"target": "alpha/01-main.html",
				"status": "in_progress",
				"note":   bigNote,
			},
		},
	})
	send(string(bigReq))
	resp = recv()
	if resp["result"].(map[string]any)["isError"] != true {
		t.Fatalf("expected validation error for >1000 note, got %+v", resp)
	}

	// 8. Open canvas if socket bind allowed, then close stdin and verify defer svc.Stop() cleans up server.
	send(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"open"}}}`)
	resp = recv()
	openRes := resp["result"].(map[string]any)
	if openRes["isError"] == true {
		errTxt := openRes["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(strings.ToLower(errTxt), "operation not permitted") {
			t.Fatalf("unexpected open error: %s", errTxt)
		}
	} else if !svc.Status().Running {
		t.Fatal("expected svc.Status().Running=true after open")
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("ServeMCP returned error: %v", err)
	}
	if svc.Status().Running {
		t.Fatal("expected ServeMCP exit to stop active canvas server")
	}
}

func TestServeMCPDefaultProtocolAndImplementHandoff(t *testing.T) {
	ws := createServiceTestWorkspace(t)
	in := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"implement","target":"alpha/01-main.html"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"handoff","target":"alpha/01-main.html","status":"implemented","previewUrl":"http://127.0.0.1:8080"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"stop"}}}`,
	}, "\n") + "\n")
	var out bytes.Buffer
	if err := ServeMCP(context.Background(), in, &out, ws, "1.7.0"); err != nil {
		t.Fatalf("ServeMCP failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 response lines, got %d:\n%s", len(lines), out.String())
	}
	var r1 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil {
		t.Fatal(err)
	}
	if r1["result"].(map[string]any)["protocolVersion"] != "2024-11-05" {
		t.Fatalf("expected default protocolVersion 2024-11-05, got %v", r1["result"])
	}
	for i := 1; i < 4; i++ {
		var r map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &r); err != nil {
			t.Fatal(err)
		}
		if r["result"].(map[string]any)["isError"] != false {
			t.Fatalf("line %d returned isError=true: %s", i+1, lines[i])
		}
	}
}

func TestServeMCPStrictArgumentsValidationAndPartHandoff(t *testing.T) {
	t.Parallel()
	ws := createServiceTestWorkspace(t)
	designRoot := filepath.Join(ws, "design")
	part, err := NewPartsStore(designRoot).Add("alpha", PartInput{
		File:     "01-main.html",
		Selector: "section.hero",
		Excerpt:  "Hero",
	})
	if err != nil {
		t.Fatal(err)
	}

	in := strings.Join([]string{
		// 1. Invalid jsonrpc version (-32600)
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`,
		// 2. Malformed initialize params (-32602)
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":"bad"}`,
		// 3. Unknown argument on gentle_design (-32602)
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"list","extra":true}}}`,
		// 4. Unknown argument on gentle_design_comments (-32602)
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"gentle_design_comments","arguments":{"action":"list","bogus":1}}}`,
		// 5. Trailing JSON token in arguments (-32602)
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"list"}}}`,
		// 6. arguments: null normalization -> isError: true from tool action validation
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"gentle_design","arguments":null}}`,
		// 7. tools/call gentle_design handoff with part
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"handoff","target":"alpha/01-main.html","status":"in_progress","part":"` + part.ID + `","note":"Working on hero"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeMCP(context.Background(), strings.NewReader(in), &out, ws, "1.7.0"); err != nil {
		t.Fatalf("ServeMCP failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 responses, got %d:\n%s", len(lines), out.String())
	}

	assertErrCode := func(idx int, wantCode int) {
		t.Helper()
		var r map[string]any
		if err := json.Unmarshal([]byte(lines[idx]), &r); err != nil {
			t.Fatalf("line %d invalid JSON: %v", idx+1, err)
		}
		errObj, ok := r["error"].(map[string]any)
		if !ok {
			t.Fatalf("line %d expected error %d, got: %s", idx+1, wantCode, lines[idx])
		}
		if got := int(errObj["code"].(float64)); got != wantCode {
			t.Fatalf("line %d error code = %d, want %d (%s)", idx+1, got, wantCode, lines[idx])
		}
	}

	assertErrCode(0, rpcCodeInvalidRequest)
	assertErrCode(1, rpcCodeInvalidParams)
	assertErrCode(2, rpcCodeInvalidParams)
	assertErrCode(3, rpcCodeInvalidParams)

	// Verify line 5 (id=5) succeeded cleanly and test trailing token via handleMCPMessage directly
	var r5 map[string]any
	if err := json.Unmarshal([]byte(lines[4]), &r5); err != nil {
		t.Fatal(err)
	}
	if r5["result"].(map[string]any)["isError"] != false {
		t.Fatalf("expected id=5 valid list to succeed, got: %s", lines[4])
	}
	if err := decodeStrictJSON([]byte(`{"action":"list"}{"action":"stop"}`), &DesignToolParams{}); err == nil {
		t.Fatal("expected trailing JSON value to be rejected by decodeStrictJSON")
	}

	// Verify line 6: arguments: null normalized to {} -> tool validation error (isError: true)
	var r6 map[string]any
	if err := json.Unmarshal([]byte(lines[5]), &r6); err != nil {
		t.Fatal(err)
	}
	if r6["error"] != nil {
		t.Fatalf("expected arguments: null not to return JSON-RPC protocol error, got: %s", lines[5])
	}
	if r6["result"].(map[string]any)["isError"] != true {
		t.Fatalf("expected arguments: null to produce isError=true, got: %s", lines[5])
	}

	// Verify line 7: part handoff succeeded and did not choose an artboard
	var r7 map[string]any
	if err := json.Unmarshal([]byte(lines[6]), &r7); err != nil {
		t.Fatal(err)
	}
	res7 := r7["result"].(map[string]any)
	if res7["isError"] != false {
		t.Fatalf("expected part handoff isError=false, got: %s", lines[6])
	}
	txt7 := res7["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(txt7, part.ID) || !strings.Contains(txt7, "No direction is chosen by it.") {
		t.Fatalf("unexpected part handoff response: %s", txt7)
	}
	hdoc, err := NewHandoffStore(designRoot).Read("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if hdoc.Chosen != nil {
		t.Fatalf("part handoff must not set chosen artboard, got %v", *hdoc.Chosen)
	}
}

func TestServeMCPLineLimitRejection(t *testing.T) {
	t.Parallel()
	ws := createServiceTestWorkspace(t)

	oversized := strings.Repeat("x", maxMCPLineBytes+128)
	in := oversized + "\n" + `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n"
	var out bytes.Buffer
	if err := ServeMCP(context.Background(), strings.NewReader(in), &out, ws, "1.7.0"); err != nil {
		t.Fatalf("ServeMCP failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d:\n%s", len(lines), out.String())
	}
	var r1, r2 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil {
		t.Fatal(err)
	}
	if int(r1["error"].(map[string]any)["code"].(float64)) != rpcCodeInvalidRequest {
		t.Fatalf("expected -32600 for >10 MiB line, got: %s", lines[0])
	}
	if err := json.Unmarshal([]byte(lines[1]), &r2); err != nil {
		t.Fatal(err)
	}
	if int(r2["id"].(float64)) != 2 || r2["error"] != nil {
		t.Fatalf("expected subsequent ping to succeed after oversized line, got: %s", lines[1])
	}
}

func TestServeMCPContextCancelWhileStdinOpen(t *testing.T) {
	t.Setenv("GENTLE_DESIGN_OPEN_BROWSER", "0")
	ws := createServiceTestWorkspace(t)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outR.Close()
		_ = outW.Close()
	}()

	svc := NewService()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		defer func() { _ = outW.Close() }()
		done <- ServeMCPWithService(ctx, inR, outW, svc, ws, "1.7.0")
	}()

	// Drain stdout asynchronously and trigger open so svc holds an active server (when bind is allowed).
	scan := bufio.NewScanner(outR)
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gentle_design","arguments":{"action":"open"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if !scan.Scan() {
		t.Fatalf("expected open response before cancel, err=%v", scan.Err())
	}

	// Cancel ctx while inW stays open and idle; ServeMCPWithService must exit within 1s and stop svc.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeMCPWithService returned error on cancel: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("ServeMCPWithService did not exit within 1s after context cancellation while stdin was open")
	}

	if svc.Status().Running {
		t.Fatal("expected ServeMCPWithService cancel to stop active canvas server")
	}
}

func TestServeMCPPinnedWorkspaceRejectsEscape(t *testing.T) {
	t.Parallel()
	ws := createServiceTestWorkspace(t)
	outside := t.TempDir()
	sub := filepath.Join(ws, "subws")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(ws, "escape-link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	svc := NewServiceWithOptions(ServiceOptions{
		PinnedCwd:    ws,
		PinWorkspace: true,
	})

	req := func(id int, cwd string) string {
		args := map[string]any{"action": "list"}
		if cwd != "" {
			args["cwd"] = cwd
		}
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "gentle_design",
				"arguments": args,
			},
		})
		return string(b)
	}

	in := strings.Join([]string{
		req(1, ""),
		req(2, sub),
		req(3, outside),
		req(4, escapeLink),
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeMCPWithService(context.Background(), strings.NewReader(in), &out, svc, ws, "1.7.0"); err != nil {
		t.Fatalf("ServeMCPWithService failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses, got %d:\n%s", len(lines), out.String())
	}
	for i, wantErr := range []bool{false, false, true, true} {
		var r map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &r); err != nil {
			t.Fatal(err)
		}
		gotErr := r["result"].(map[string]any)["isError"].(bool)
		if gotErr != wantErr {
			t.Fatalf("line %d isError = %v, want %v: %s", i+1, gotErr, wantErr, lines[i])
		}
	}
}
