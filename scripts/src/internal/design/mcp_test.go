package design

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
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
