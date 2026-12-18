package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type fakeExec struct {
	lastOp   string
	lastArgs map[string]any
	resp     json.RawMessage
	err      error
}

func (f *fakeExec) Call(op string, args map[string]any) (json.RawMessage, error) {
	f.lastOp = op
	f.lastArgs = args
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

func TestMCPHandshakeAndToolsList(t *testing.T) {
	exec := &fakeExec{}
	srv := NewServer(exec)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses (notification ignored), got %d: %s", len(lines), out.String())
	}

	var initResp struct {
		ID     int `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("unmarshal init response: %v", err)
	}
	if initResp.ID != 1 || initResp.Result.ServerInfo.Name != "tapwire" {
		t.Fatalf("unexpected init response: %+v", initResp)
	}

	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []toolDef `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list response: %v", err)
	}
	if len(listResp.Result.Tools) != 11 {
		t.Fatalf("expected 11 MCP tools, got %d", len(listResp.Result.Tools))
	}
}

func TestMCPToolCalls(t *testing.T) {
	exec := &fakeExec{
		resp: json.RawMessage(`{"x":100,"y":200}`),
	}
	srv := NewServer(exec)

	req := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"tapwire_tap","arguments":{"x":100,"y":200}}}` + "\n"
	var out bytes.Buffer
	if err := srv.Serve(strings.NewReader(req), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	if exec.lastOp != "tap" {
		t.Fatalf("expected op=tap, got %q", exec.lastOp)
	}

	var resp struct {
		Result toolCallResult `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Result.IsError || len(resp.Result.Content) != 1 || resp.Result.Content[0].Text != `{"x":100,"y":200}` {
		t.Fatalf("unexpected tool result: %+v", resp.Result)
	}
}

func TestMCPScreenshotImageBlock(t *testing.T) {
	exec := &fakeExec{
		resp: json.RawMessage(`{"jpeg_base64":"/9j/4AAQ","bytes":6}`),
	}
	srv := NewServer(exec)

	req := `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"tapwire_screenshot","arguments":{"size":768}}}` + "\n"
	var out bytes.Buffer
	if err := srv.Serve(strings.NewReader(req), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	var resp struct {
		Result toolCallResult `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Result.IsError || len(resp.Result.Content) != 2 {
		t.Fatalf("unexpected screenshot result: %+v", resp.Result)
	}
	if resp.Result.Content[0].Type != "image" || resp.Result.Content[0].MimeType != "image/jpeg" || resp.Result.Content[0].Data != "/9j/4AAQ" {
		t.Fatalf("unexpected image content block: %+v", resp.Result.Content[0])
	}
}

func TestMCPToolErrorAndUnknownMethod(t *testing.T) {
	exec := &fakeExec{err: errors.New("node not found")}
	srv := NewServer(exec)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tapwire_tap_text","arguments":{"query":"Missing"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"unknown/method"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}

	var callResp struct {
		Result toolCallResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &callResp); err != nil {
		t.Fatalf("unmarshal callResp: %v", err)
	}
	if !callResp.Result.IsError || !strings.Contains(callResp.Result.Content[0].Text, "node not found") {
		t.Fatalf("expected IsError with message, got %+v", callResp.Result)
	}

	var errResp rpcResponse
	if err := json.Unmarshal([]byte(lines[1]), &errResp); err != nil {
		t.Fatalf("unmarshal errResp: %v", err)
	}
	if errResp.Error == nil || errResp.Error.Code != -32601 {
		t.Fatalf("expected -32601 method not found, got %+v", errResp.Error)
	}
}

func TestMCPStreamAndFrame(t *testing.T) {
	exec := &fakeExec{
		resp: json.RawMessage(`{"backend":"uiautomation","w":360,"h":768,"fps":15,"streaming":true,"seq":1}`),
	}
	srv := NewServer(exec)

	// Start stream
	reqStart := `{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"tapwire_stream","arguments":{"action":"start","size":768,"quality":75,"fps":15}}}` + "\n"
	var out bytes.Buffer
	if err := srv.Serve(strings.NewReader(reqStart), &out); err != nil {
		t.Fatalf("Serve start failed: %v", err)
	}
	if exec.lastOp != "stream_start" {
		t.Fatalf("expected op=stream_start, got %q", exec.lastOp)
	}

	// Grab frame from RAM ring buffer
	exec.resp = json.RawMessage(`{"seq":5,"ts_ms":1700000000000,"age_ms":12,"width":360,"height":768,"bytes":1234,"jpeg_base64":"/9j/4AAQ"}`)
	out.Reset()
	reqFrame := `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"tapwire_frame","arguments":{}}}` + "\n"
	if err := srv.Serve(strings.NewReader(reqFrame), &out); err != nil {
		t.Fatalf("Serve frame failed: %v", err)
	}
	if exec.lastOp != "frame" {
		t.Fatalf("expected op=frame, got %q", exec.lastOp)
	}
	var frameResp struct {
		Result toolCallResult `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &frameResp); err != nil {
		t.Fatalf("unmarshal frame response: %v", err)
	}
	if frameResp.Result.IsError || len(frameResp.Result.Content) != 2 {
		t.Fatalf("unexpected frame result: %+v", frameResp.Result)
	}
	if frameResp.Result.Content[0].Type != "image" || frameResp.Result.Content[0].MimeType != "image/jpeg" || frameResp.Result.Content[0].Data != "/9j/4AAQ" {
		t.Fatalf("unexpected frame image block: %+v", frameResp.Result.Content[0])
	}

	// Stop stream
	exec.resp = json.RawMessage(`{"streaming":false}`)
	out.Reset()
	reqStop := `{"jsonrpc":"2.0","id":22,"method":"tools/call","params":{"name":"tapwire_stream","arguments":{"action":"stop"}}}` + "\n"
	if err := srv.Serve(strings.NewReader(reqStop), &out); err != nil {
		t.Fatalf("Serve stop failed: %v", err)
	}
	if exec.lastOp != "stream_stop" {
		t.Fatalf("expected op=stream_stop, got %q", exec.lastOp)
	}

	// Invalid stream action
	out.Reset()
	reqBad := `{"jsonrpc":"2.0","id":23,"method":"tools/call","params":{"name":"tapwire_stream","arguments":{"action":"pause"}}}` + "\n"
	if err := srv.Serve(strings.NewReader(reqBad), &out); err != nil {
		t.Fatalf("Serve invalid action failed: %v", err)
	}
	var badResp struct {
		Result toolCallResult `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &badResp); err != nil {
		t.Fatalf("unmarshal badResp: %v", err)
	}
	if !badResp.Result.IsError {
		t.Fatalf("expected IsError for invalid stream action, got %+v", badResp.Result)
	}
}
