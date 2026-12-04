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
type Server struct{}

// NewServer returns a ready MCP server.
func NewServer() *Server { return &Server{} }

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

// HandleLine parses and handles one JSON-RPC message. It returns nil for
// notifications, which must not produce a response.
func (s *Server) HandleLine(line []byte) any {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}

	var probe any
	if err := json.Unmarshal(line, &probe); err != nil {
		return errorResponse(nil, -32700, "parse error")
	}
	if _, ok := probe.(map[string]any); !ok {
		return errorResponse(nil, -32600, "invalid request: not an object")
	}

	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return errorResponse(nil, -32700, "parse error")
	}
	if len(req.ID) == 0 {
		return nil
	}
	if req.Method == "" {
		return errorResponse(req.ID, -32600, "invalid request: missing method")
	}

	switch req.Method {
	case "initialize":
		return resultResponse(req.ID, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cc", "version": "v1"},
		})
	case "tools/list":
		return resultResponse(req.ID, map[string]any{"tools": Tools})
	case "tools/call":
		return s.call(req)
	default:
		return errorResponse(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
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
	if !knownTool(params.Name) {
		return errorResponse(req.ID, -32602, fmt.Sprintf("unknown tool: %s", params.Name))
	}

	var stdout, stderr bytes.Buffer
	if code := callTool(params.Name, params.Arguments, &stdout, &stderr); code != 0 {
		msg := stderr.String()
		if msg == "" {
			msg = fmt.Sprintf("tool %s failed with exit %d", params.Name, code)
		}
		return errorResponse(req.ID, -32603, msg)
	}
	return resultResponse(req.ID, map[string]any{
		"content": []map[string]any{{"type": "text", "text": stdout.String()}},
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
