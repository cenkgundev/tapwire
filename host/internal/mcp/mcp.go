package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// Executor abstracts the TapWire daemon RPC client for MCP tool execution.
type Executor interface {
	Call(op string, args map[string]any) (json.RawMessage, error)
}

// Server implements a JSON-RPC 2.0 MCP server over stdio.
type Server struct {
	exec Executor
}

// NewServer creates a new MCP server backed by exec.
func NewServer(exec Executor) *Server {
	return &Server{exec: exec}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

type contentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type toolCallResult struct {
	Content []contentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

// Serve reads newline-delimited JSON-RPC 2.0 requests from r and writes responses to w.
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	bw := bufio.NewWriterSize(w, 64*1024)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			resp := rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			}
			if err := writeLine(bw, resp); err != nil {
				return err
			}
			continue
		}

		resp := s.handleRequest(&req)
		if resp == nil {
			// Notification: no response expected.
			continue
		}
		if err := writeLine(bw, resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func writeLine(w *bufio.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	if err := w.WriteByte('\n'); err != nil {
		return err
	}
	return w.Flush()
}

func (s *Server) handleRequest(req *rpcRequest) *rpcResponse {
	isNotification := len(bytes.TrimSpace(req.ID)) == 0 || bytes.Equal(bytes.TrimSpace(req.ID), []byte("null"))

	switch req.Method {
	case "initialize":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "tapwire",
					"version": "2.0.0",
				},
			},
		}

	case "notifications/initialized":
		return nil

	case "ping":
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}

	case "tools/list":
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": toolDefinitions(),
			},
		}

	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		res := s.callTool(params.Name, params.Arguments)
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		}

	default:
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *Server) callTool(name string, args map[string]any) toolCallResult {
	if args == nil {
		args = map[string]any{}
	}

	var (
		op  string
		err error
		out json.RawMessage
	)

	switch name {
	case "tapwire_tree":
		op = "tree"
	case "tapwire_tap":
		op = "tap"
	case "tapwire_tap_text":
		op = "tap_text"
	case "tapwire_swipe":
		op = "swipe"
	case "tapwire_text":
		op = "text"
	case "tapwire_key":
		op = "key"
	case "tapwire_wait":
		op = "wait"
	case "tapwire_screenshot":
		op = "screenshot"
	case "tapwire_macro":
		op = "macro"
	case "tapwire_stream":
		action, _ := args["action"].(string)
		switch action {
		case "start":
			op = "stream_start"
		case "stop":
			op = "stream_stop"
		default:
			return toolCallResult{
				Content: []contentBlock{{Type: "text", Text: "action must be 'start' or 'stop'"}},
				IsError: true,
			}
		}
	case "tapwire_frame":
		op = "frame"
	default:
		return toolCallResult{
			Content: []contentBlock{{Type: "text", Text: "unknown tool: " + name}},
			IsError: true,
		}
	}

	out, err = s.exec.Call(op, args)
	if err != nil {
		return toolCallResult{
			Content: []contentBlock{{Type: "text", Text: err.Error()}},
			IsError: true,
		}
	}

	if name == "tapwire_screenshot" {
		var img struct {
			JPEGBase64 string `json:"jpeg_base64"`
			Bytes      int    `json:"bytes"`
		}
		if err := json.Unmarshal(out, &img); err == nil && img.JPEGBase64 != "" {
			return toolCallResult{
				Content: []contentBlock{
					{Type: "image", Data: img.JPEGBase64, MimeType: "image/jpeg"},
					{Type: "text", Text: fmt.Sprintf("captured JPEG screenshot (%d bytes)", img.Bytes)},
				},
			}
		}
	}

	if name == "tapwire_frame" {
		var frame struct {
			Seq        uint32 `json:"seq"`
			TsMs       uint64 `json:"ts_ms"`
			AgeMs      int64  `json:"age_ms"`
			Width      uint16 `json:"width"`
			Height     uint16 `json:"height"`
			Bytes      int    `json:"bytes"`
			JPEGBase64 string `json:"jpeg_base64"`
		}
		if err := json.Unmarshal(out, &frame); err == nil && frame.JPEGBase64 != "" {
			return toolCallResult{
				Content: []contentBlock{
					{Type: "image", Data: frame.JPEGBase64, MimeType: "image/jpeg"},
					{Type: "text", Text: fmt.Sprintf("RAM ring frame seq=%d (%dx%d, %d bytes, age=%dms)", frame.Seq, frame.Width, frame.Height, frame.Bytes, frame.AgeMs)},
				},
			}
		}
	}

	return toolCallResult{
		Content: []contentBlock{{Type: "text", Text: string(out)}},
	}
}

func toolDefinitions() []toolDef {
	return []toolDef{
		{
			Name:        "tapwire_tree",
			Description: "Return the current Android UI accessibility tree (from host RAM Shadow Tree by default, or fresh from device).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"fresh": map[string]any{"type": "boolean", "description": "Force a fresh dump from device instead of reading cached Shadow Tree."},
				},
			},
		},
		{
			Name:        "tapwire_tap",
			Description: "Tap at screen coordinates (x, y).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x": map[string]any{"type": "integer", "description": "X coordinate in pixels."},
					"y": map[string]any{"type": "integer", "description": "Y coordinate in pixels."},
				},
				"required": []string{"x", "y"},
			},
		},
		{
			Name:        "tapwire_tap_text",
			Description: "Find a UI node by text, content description, or #id and tap its center.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Text, content description, or #shortId to match."},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "tapwire_swipe",
			Description: "Swipe from (x1, y1) to (x2, y2) over ms milliseconds.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x1": map[string]any{"type": "integer"},
					"y1": map[string]any{"type": "integer"},
					"x2": map[string]any{"type": "integer"},
					"y2": map[string]any{"type": "integer"},
					"ms": map[string]any{"type": "integer", "description": "Duration in milliseconds (default 200)."},
				},
				"required": []string{"x1", "y1", "x2", "y2"},
			},
		},
		{
			Name:        "tapwire_text",
			Description: "Set text on the currently focused (or first editable) UI node.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{"type": "string", "description": "UTF-8 text to enter."},
				},
				"required": []string{"text"},
			},
		},
		{
			Name:        "tapwire_key",
			Description: "Send an Android KeyEvent keycode (e.g. 4=BACK, 3=HOME, 66=ENTER).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code": map[string]any{"type": "integer", "description": "Android KeyEvent keycode."},
				},
				"required": []string{"code"},
			},
		},
		{
			Name:        "tapwire_wait",
			Description: "Zero-polling event-driven wait until a UI node matching query appears.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":   map[string]any{"type": "string", "description": "Text, content description, or #shortId to wait for."},
					"timeout": map[string]any{"type": "integer", "description": "Timeout in milliseconds (default 5000)."},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "tapwire_screenshot",
			Description: "Capture a scaled JPEG screenshot from the device.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"size":    map[string]any{"type": "integer", "description": "Max dimension in pixels (default 768, 0 for native)."},
					"quality": map[string]any{"type": "integer", "description": "JPEG quality 1-100 (default 80)."},
				},
			},
		},
		{
			Name:        "tapwire_macro",
			Description: "Execute a sequence of UI steps completely on-device in a single round-trip.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"steps": map[string]any{
						"type":        "array",
						"description": "Array of step objects (tap_text, tap_xy, tap_wait, wait_text, swipe, scroll_collect, key, text, dump, sleep).",
						"items":       map[string]any{"type": "object"},
					},
				},
				"required": []string{"steps"},
			},
		},
		{
			Name:        "tapwire_stream",
			Description: "Start or stop live on-device JPEG frame streaming into the host RAM ring buffer.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":  map[string]any{"type": "string", "enum": []string{"start", "stop"}, "description": "Whether to start or stop streaming."},
					"size":    map[string]any{"type": "integer", "description": "Max dimension in pixels (default 768)."},
					"quality": map[string]any{"type": "integer", "description": "JPEG quality 1-100 (default 75)."},
					"fps":     map[string]any{"type": "integer", "description": "Max frames per second (default 15)."},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "tapwire_frame",
			Description: "Grab the latest live JPEG frame from the host RAM ring buffer in <1ms.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}
