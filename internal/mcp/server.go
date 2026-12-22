// Package mcp implements a minimal stdio MCP server exposing the cc commands.
package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

const maxLine = 4 << 20

// Server handles newline-delimited JSON-RPC 2.0 messages.
type Server struct {
	readonly bool
}

// NewServer returns a ready MCP server with the full tool catalogue.
func NewServer() *Server { return &Server{} }

// NewServerWithReadonly returns a server that exposes only read-only discovery tools when readonly is true.
func NewServerWithReadonly(readonly bool) *Server { return &Server{readonly: readonly} }

func (s *Server) toolList() []ToolDef {
	if s.readonly {
		return ReadonlyTools
	}
	out := make([]ToolDef, 0, len(Tools)+len(ReadonlyTools))
	out = append(out, Tools...)
	out = append(out, ReadonlyTools...)
	return out
}

func (s *Server) knownTool(name string) bool {
	for _, t := range s.toolList() {
		if t.Name == name {
			return true
		}
	}
	return false
}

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

func errorResponse(id json.RawMessage, code int, msg string) *rpcResponse {
	if id == nil {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

func resultResponse(id json.RawMessage, result any) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: id, Result: result}
}

var supportedProtocolVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18"}

const latestProtocolVersion = "2025-06-18"

func rawID(obj map[string]any) json.RawMessage {
	v, ok := obj["id"]
	if !ok {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

func negotiateVersion(params json.RawMessage) string {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &p)
	}
	for _, v := range supportedProtocolVersions {
		if p.ProtocolVersion == v {
			return v
		}
	}
	return latestProtocolVersion
}

// HandleLine parses and handles one JSON-RPC message. It returns nil for
// notifications, which must not produce a response.
func (s *Server) HandleLine(line []byte) any {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}

	var probe any
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	if err := dec.Decode(&probe); err != nil {
		return errorResponse(nil, -32700, "parse error")
	}
	obj, ok := probe.(map[string]any)
	if !ok {
		return errorResponse(nil, -32600, "invalid request: not an object")
	}
	id := rawID(obj)
	if len(id) == 0 {
		return nil
	}
	if v, ok := obj["jsonrpc"]; !ok || v != "2.0" {
		return errorResponse(id, -32600, `invalid request: jsonrpc must be "2.0"`)
	}
	method, ok := obj["method"].(string)
	if !ok || method == "" {
		return errorResponse(id, -32600, "invalid request: missing method")
	}
	var params json.RawMessage
	if p, ok := obj["params"]; ok {
		if b, err := json.Marshal(p); err == nil {
			params = b
		}
	}
	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}

	switch method {
	case "initialize":
		return resultResponse(req.ID, map[string]any{
			"protocolVersion": negotiateVersion(req.Params),
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cc", "version": "v1"},
		})
	case "ping":
		return resultResponse(req.ID, map[string]any{})
	case "tools/list":
		return resultResponse(req.ID, map[string]any{"tools": s.toolList()})
	case "tools/call":
		return s.call(req)
	default:
		return errorResponse(req.ID, -32601, fmt.Sprintf("method not found: %s", method))
	}
}

func (s *Server) call(req rpcRequest) any {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return errorResponse(req.ID, -32602, "invalid params")
	}
	if params.Name == "" {
		return errorResponse(req.ID, -32602, "missing tool name")
	}
	if !s.knownTool(params.Name) {
		return errorResponse(req.ID, -32602, fmt.Sprintf("unknown tool: %s", params.Name))
	}

	var stdout, stderr bytes.Buffer
	if code := callTool(params.Name, params.Arguments, &stdout, &stderr); code != 0 {
		msg := stderr.String()
		if msg == "" {
			msg = fmt.Sprintf("tool %s failed with exit %d", params.Name, code)
		}
		return resultResponse(req.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": msg}},
			"isError": true,
		})
	}
	text := stdout.String()
	if isReadonlyTool(params.Name) {
		text = capReadonlyOutput(text)
	}
	return resultResponse(req.ID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
	})
}

// Serve reads newline-delimited JSON-RPC messages and writes one JSON response
// line per request.
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLine)
	for sc.Scan() {
		resp := s.HandleLine(sc.Bytes())
		if resp == nil {
			continue
		}
		b, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	return sc.Err()
}
