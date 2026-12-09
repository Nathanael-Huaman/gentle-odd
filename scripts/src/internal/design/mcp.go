package design

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

const (
	defaultMCPProtocolVersion = "2024-11-05"
	maxMCPLineBytes           = 10 * 1024 * 1024

	rpcCodeParseError     = -32700
	rpcCodeInvalidRequest = -32600
	rpcCodeMethodNotFound = -32601
	rpcCodeInvalidParams  = -32602
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallToolResult struct {
	Content           []mcpTextContent `json:"content"`
	StructuredContent map[string]any   `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError"`
}

type mcpToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ServeMCP runs the pure-Go JSON-RPC 2.0 stdio MCP server for gentle-design.
// It reads newline-delimited requests from in, writes single-line responses to out,
// and always stops any active Design Canvas server before returning.
func ServeMCP(ctx context.Context, in io.Reader, out io.Writer, defaultCwd string, version string) error {
	return ServeMCPWithService(ctx, in, out, NewService(), defaultCwd, version)
}

type mcpLineResult struct {
	line    []byte
	tooLong bool
	err     error
}

// ServeMCPWithService runs ServeMCP using the provided Service instance.
func ServeMCPWithService(ctx context.Context, in io.Reader, out io.Writer, svc *Service, defaultCwd string, version string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if svc == nil {
		svc = NewService()
	}
	defer svc.Stop()

	if version == "" {
		version = "0.0.0"
	}

	reader := bufio.NewReaderSize(in, 64*1024)
	var writeMu sync.Mutex
	writeResp := func(resp rpcResponse) error {
		line, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		line = append(line, '\n')
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = out.Write(line)
		return err
	}

	linesCh := make(chan mcpLineResult, 1)
	stopRead := make(chan struct{})
	defer close(stopRead)

	go func() {
		defer close(linesCh)
		for {
			line, tooLong, err := readMCPLine(reader, maxMCPLineBytes)
			res := mcpLineResult{line: line, tooLong: tooLong, err: err}
			select {
			case linesCh <- res:
			case <-stopRead:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		var res mcpLineResult
		var ok bool
		select {
		case <-ctx.Done():
			return nil
		case res, ok = <-linesCh:
			if !ok {
				return nil
			}
		}
		if ctx.Err() != nil {
			return nil
		}

		if res.tooLong {
			if werr := writeResp(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: rpcCodeInvalidRequest, Message: "request line exceeds 10 MiB limit"},
			}); werr != nil {
				return werr
			}
			if errors.Is(res.err, io.EOF) {
				return nil
			}
			continue
		}
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			return res.err
		}

		trimmed := bytes.TrimSpace(res.line)
		if len(trimmed) > 0 {
			resp := handleMCPMessage(ctx, svc, defaultCwd, version, trimmed)
			if resp != nil {
				if werr := writeResp(*resp); werr != nil {
					return werr
				}
			}
		}

		if errors.Is(res.err, io.EOF) {
			return nil
		}
	}
}

func readMCPLine(r *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var buf []byte
	exceeded := false
	for {
		frag, err := r.ReadSlice('\n')
		if !exceeded {
			if len(buf)+len(frag) > maxBytes {
				exceeded = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if err == nil {
			if exceeded {
				return nil, true, nil
			}
			return bytes.TrimRight(buf, "\r\n"), false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if exceeded {
				return nil, true, io.EOF
			}
			return bytes.TrimRight(buf, "\r\n"), false, io.EOF
		}
		return nil, false, err
	}
}

func handleMCPMessage(ctx context.Context, svc *Service, defaultCwd, version string, raw []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: rpcCodeParseError, Message: "Parse error"},
		}
	}

	id := bytes.TrimSpace(req.ID)
	hasID := len(id) > 0

	if (req.JSONRPC != "" && req.JSONRPC != "2.0") || req.Method == "" {
		if !hasID {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: rpcCodeInvalidRequest, Message: "Invalid Request"},
		}
	}

	// JSON-RPC notifications carry no id and expect no response.
	if !hasID {
		return nil
	}

	switch req.Method {
	case "initialize":
		proto := defaultMCPProtocolVersion
		if len(bytes.TrimSpace(req.Params)) > 0 && !bytes.Equal(bytes.TrimSpace(req.Params), []byte("null")) {
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return &rpcResponse{
					JSONRPC: "2.0",
					ID:      id,
					Error:   &rpcError{Code: rpcCodeInvalidParams, Message: "invalid initialize params"},
				}
			}
			if strings.TrimSpace(p.ProtocolVersion) != "" {
				proto = strings.TrimSpace(p.ProtocolVersion)
			}
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{
					"name":    "gentle-design",
					"version": version,
				},
			},
		}

	case "ping":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result:  map[string]any{},
		}

	case "tools/list":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: map[string]any{
				"tools": mcpToolDefinitions(),
			},
		}

	case "tools/call":
		return handleMCPToolCall(ctx, svc, defaultCwd, id, req.Params)

	default:
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: rpcCodeMethodNotFound, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected trailing JSON token")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}

func handleMCPToolCall(ctx context.Context, svc *Service, defaultCwd string, id, rawParams json.RawMessage) *rpcResponse {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &call); err != nil || call.Name == "" {
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: rpcCodeInvalidParams, Message: "invalid tools/call params"},
		}
	}

	argsBytes := bytes.TrimSpace(call.Arguments)
	if len(argsBytes) == 0 || bytes.Equal(argsBytes, []byte("null")) {
		argsBytes = []byte("{}")
	}

	var (
		res *ToolResult
		err error
	)
	switch call.Name {
	case DesignToolName:
		var params DesignToolParams
		if uerr := decodeStrictJSON(argsBytes, &params); uerr != nil {
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &rpcError{Code: rpcCodeInvalidParams, Message: fmt.Sprintf("invalid %s arguments: %v", DesignToolName, uerr)},
			}
		}
		res, err = svc.RunDesignTool(ctx, defaultCwd, params)

	case DesignCommentsToolName:
		var params CommentsToolParams
		if uerr := decodeStrictJSON(argsBytes, &params); uerr != nil {
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &rpcError{Code: rpcCodeInvalidParams, Message: fmt.Sprintf("invalid %s arguments: %v", DesignCommentsToolName, uerr)},
			}
		}
		res, err = svc.RunCommentsTool(defaultCwd, params)

	default:
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: rpcCodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", call.Name)},
		}
	}

	if err != nil {
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: mcpCallToolResult{
				Content: []mcpTextContent{{Type: "text", Text: err.Error()}},
				IsError: true,
			},
		}
	}

	content := make([]mcpTextContent, 0, len(res.Texts))
	for _, t := range res.Texts {
		content = append(content, mcpTextContent{Type: "text", Text: t})
	}
	if len(content) == 0 {
		content = []mcpTextContent{{Type: "text", Text: ""}}
	}
	return &rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: mcpCallToolResult{
			Content:           content,
			StructuredContent: res.Details,
			IsError:           false,
		},
	}
}

func mcpToolDefinitions() []mcpToolDefinition {
	return []mcpToolDefinition{
		{
			Name:        DesignToolName,
			Description: `Drive the gentle-design canvas. Call list before designing: it reports the project's design sources and whether design/system.md is missing or older than them (sync first, or offer to sync again). list also gives the designs under design/ (artboards, system board, whether the canvas runs and its URL); open a design on the local canvas (optional slug, default the most recent) or refresh it after writing or changing artboards, returning the URL; stop the canvas; implement one artboard (target <slug>/<artboard>), which returns the handoff instructions to follow and records it as the design's chosen artboard; handoff reports your progress on that artboard (status in_progress when you start, implemented when done, with previewUrl of the running app on localhost, 127.0.0.1 or [::1] when there is one), which the canvas shows live; with part (the id an "Implement only one part" message names) it reports on that part alone and chooses nothing. Write briefs and run the design-system sync by following the gentle-design skill, not this tool.`,
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"action"},
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"list", "open", "stop", "implement", "handoff"},
						"description": "list: designs, artboards, chosen artboards and handoff states, design sources, design/system.md state and canvas state; open: show a design on the canvas; stop: close the canvas; implement: get the handoff for one artboard; handoff: report progress on a handed-off artboard",
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional workspace directory override (defaults to the MCP server working directory)",
					},
					"slug": map[string]any{
						"type":        "string",
						"description": "Design slug for open (directory under design/); defaults to the most recent design",
					},
					"target": map[string]any{
						"type":        "string",
						"description": "Artboard for implement or handoff, as <slug>/<artboard>, such as login/01-split.html",
					},
					"status": map[string]any{
						"type":        "string",
						"enum":        []string{"in_progress", "implemented"},
						"description": "handoff only: in_progress when you start implementing, implemented when it is done",
					},
					"note": map[string]any{
						"type":        "string",
						"maxLength":   1000,
						"description": "handoff only: a short note shown on the canvas",
					},
					"previewUrl": map[string]any{
						"type":        "string",
						"maxLength":   2048,
						"description": "handoff only: the running app's loopback URL (http or https on localhost, 127.0.0.1 or [::1], any port), so the canvas can compare it with the artboard",
					},
					"part": map[string]any{
						"type":        "string",
						"maxLength":   32,
						"description": "handoff only: the part id from an \"Implement only one part\" message; reports on that part alone, without choosing the artboard",
					},
				},
			},
		},
		{
			Name:        DesignCommentsToolName,
			Description: "List the open canvas comments stored in design/<slug>/comments.json, or mark comments resolved once you have applied them, with a one-line note on what you changed (shown on the canvas next to the comment).",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"action"},
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"list", "resolve"},
						"description": "list: open comments; resolve: mark comments resolved after applying them",
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional workspace directory override (defaults to the MCP server working directory)",
					},
					"slug": map[string]any{
						"type":        "string",
						"description": "Design slug (directory under design/); required for resolve",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Artboard file within the design, such as 01-calm.html (list only)",
					},
					"ids": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"maxItems":    MaxComments,
						"description": "Comment ids to resolve",
					},
					"note": map[string]any{
						"type":        "string",
						"maxLength":   MaxNoteLength,
						"description": "resolve only: one line on what you changed, at most 500 characters; shown next to the comment in the canvas",
					},
				},
			},
		},
	}
}
