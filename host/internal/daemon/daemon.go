package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tapwire/internal/proto"
)

const (
	DevicePort       = 29180
	DeviceJarPath    = "/data/local/tmp/tapwire.jar"
	DeviceShaPath    = "/data/local/tmp/tapwire.jar.sha256"
	DeviceLogPath    = "/data/local/tmp/tapwire.log"
	MaxRPCMessageLen = 64 * 1024 * 1024
)

// RPCRequest is a newline-delimited JSON request over the Unix domain socket.
type RPCRequest struct {
	Op   string         `json:"op"`
	Args map[string]any `json:"args,omitempty"`
}

// RPCResponse is a newline-delimited JSON response over the Unix domain socket.
type RPCResponse struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

// shadowSnapshot holds both the raw JSON bytes and parsed Tree in RAM.
type shadowSnapshot struct {
	Raw  json.RawMessage
	Tree *Tree
}

// SanitizeSerial converts a device serial into a safe filename token.
func SanitizeSerial(serial string) string {
	var b strings.Builder
	for _, r := range serial {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

// SocketPath returns the Unix domain socket path for a device serial.
func SocketPath(serial string) string {
	return fmt.Sprintf("/tmp/tapwire-%s.sock", SanitizeSerial(serial))
}

// Daemon is the resident host-side daemon for a single Android device.
type Daemon struct {
	serial    string
	jarPath   string
	sockPath  string
	localPort int

	ctx    context.Context
	cancel context.CancelFunc

	shadow       atomic.Pointer[shadowSnapshot]
	frames       *FrameRing
	streamActive atomic.Bool

	connMu   sync.Mutex
	devConn  net.Conn
	writeMu  sync.Mutex
	nextReq  atomic.Uint32
	pendMu   sync.Mutex
	pending  map[uint32]chan *proto.Frame
	listener net.Listener
}

// New creates a new host Daemon instance for the given device serial and jar path.
func New(serial, jarPath string) *Daemon {
	ctx, cancel := context.WithCancel(context.Background())
	return &Daemon{
		serial:   serial,
		jarPath:  jarPath,
		sockPath: SocketPath(serial),
		ctx:      ctx,
		cancel:   cancel,
		frames:   NewFrameRing(4),
		pending:  make(map[uint32]chan *proto.Frame),
	}
}

// Run prepares the device daemon, establishes the persistent TCP link,
// and serves the Unix domain socket until cancelled or shut down.
func (d *Daemon) Run() error {
	if d.serial == "" {
		return errors.New("device serial (-s) is required")
	}

	pushed, err := d.syncJar()
	if err != nil {
		return fmt.Errorf("sync jar: %w", err)
	}

	localPort, err := pickFreePort()
	if err != nil {
		return fmt.Errorf("pick local port: %w", err)
	}
	d.localPort = localPort

	if pushed {
		// Kill any existing daemon so the newly pushed jar takes effect.
		_, _ = d.adb("shell", "pkill -f '[d]ev.tapwire.Daemon' 2>/dev/null || true")
		time.Sleep(150 * time.Millisecond)
	}

	if err := d.setupForward(); err != nil {
		return fmt.Errorf("adb forward: %w", err)
	}
	defer d.removeForward()

	if err := d.ensureDeviceDaemon(pushed); err != nil {
		return fmt.Errorf("start device daemon: %w", err)
	}

	// Start background reconnect/reader loop.
	go d.deviceConnLoop()

	// Remove stale socket file if any.
	_ = os.Remove(d.sockPath)
	ln, err := net.Listen("unix", d.sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", d.sockPath, err)
	}
	_ = os.Chmod(d.sockPath, 0600)
	d.listener = ln
	defer func() {
		_ = ln.Close()
		_ = os.Remove(d.sockPath)
	}()

	go func() {
		<-d.ctx.Done()
		d.stopStreamBestEffort()
		_ = ln.Close()
		d.closeDevConn()
	}()

	for {
		c, err := ln.Accept()
		if err != nil {
			if d.ctx.Err() != nil {
				return nil
			}
			continue
		}
		go d.handleUnixClient(c)
	}
}

// Stop triggers a graceful shutdown of the host daemon.
func (d *Daemon) Stop() {
	d.cancel()
}

func (d *Daemon) adb(args ...string) (string, error) {
	full := append([]string{"-s", d.serial}, args...)
	cmd := exec.Command("adb", full...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("adb %s: %w (%s)", strings.Join(full, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func (d *Daemon) syncJar() (bool, error) {
	if d.jarPath == "" {
		return false, errors.New("jar path is empty")
	}
	data, err := os.ReadFile(d.jarPath)
	if err != nil {
		return false, fmt.Errorf("read local jar %s: %w", d.jarPath, err)
	}
	sum := sha256.Sum256(data)
	localSha := hex.EncodeToString(sum[:])

	remoteSha, err := d.adb("shell", fmt.Sprintf("cat %s 2>/dev/null || true", DeviceShaPath))
	if err == nil && strings.TrimSpace(remoteSha) == localSha {
		return false, nil
	}

	if _, err := d.adb("push", d.jarPath, DeviceJarPath); err != nil {
		return false, err
	}
	shellCmd := fmt.Sprintf("chmod 0400 %s && printf '%%s' '%s' > %s", DeviceJarPath, localSha, DeviceShaPath)
	if _, err := d.adb("shell", shellCmd); err != nil {
		return false, err
	}
	return true, nil
}

func (d *Daemon) setupForward() error {
	_, err := d.adb("forward", fmt.Sprintf("tcp:%d", d.localPort), fmt.Sprintf("tcp:%d", DevicePort))
	return err
}

func (d *Daemon) removeForward() {
	if d.localPort > 0 {
		_, _ = d.adb("forward", "--remove", fmt.Sprintf("tcp:%d", d.localPort))
	}
}

func (d *Daemon) launchDeviceDaemon() error {
	launchCmd := fmt.Sprintf(
		"nohup env CLASSPATH=%s app_process / dev.tapwire.Daemon %d >%s 2>&1 </dev/null &",
		DeviceJarPath, DevicePort, DeviceLogPath,
	)
	_, err := d.adb("shell", launchCmd)
	return err
}

func (d *Daemon) ensureDeviceDaemon(justPushed bool) error {
	if !justPushed {
		if err := d.connectAndPing(600 * time.Millisecond); err == nil {
			return nil
		}
	}

	if err := d.launchDeviceDaemon(); err != nil {
		return err
	}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if err := d.connectAndPing(800 * time.Millisecond); err == nil {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	logOut, _ := d.adb("shell", fmt.Sprintf("tail -n 20 %s 2>/dev/null || true", DeviceLogPath))
	return fmt.Errorf("device daemon did not respond on port %d (log: %s)", DevicePort, strings.TrimSpace(logOut))
}

func (d *Daemon) connectAndPing(timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", d.localPort), timeout)
	if err != nil {
		return err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	reqID := d.nextReq.Add(1)
	if err := proto.WriteFrame(conn, proto.MsgPing, reqID, nil); err != nil {
		_ = conn.Close()
		return err
	}

	// Read frames until we see our PONG (skipping initial TREE_PUSH if it arrives first).
	for {
		fr, err := proto.ReadFrame(conn)
		if err != nil {
			_ = conn.Close()
			return err
		}
		if fr.Type == proto.MsgTreePush {
			d.storeShadow(fr.Payload)
			continue
		}
		if fr.Type == proto.MsgFramePush {
			if fp, err := proto.DecodeFramePush(fr.Payload); err == nil {
				d.frames.Push(fp)
			}
			continue
		}
		if fr.Type == proto.MsgPong && fr.ReqID == reqID {
			break
		}
	}

	_ = conn.SetDeadline(time.Time{})
	d.setDevConn(conn)
	return nil
}

func (d *Daemon) setDevConn(c net.Conn) {
	d.connMu.Lock()
	old := d.devConn
	d.devConn = c
	d.connMu.Unlock()
	if old != nil && old != c {
		_ = old.Close()
	}
}

func (d *Daemon) getDevConn() net.Conn {
	d.connMu.Lock()
	c := d.devConn
	d.connMu.Unlock()
	return c
}

func (d *Daemon) closeDevConn() {
	d.connMu.Lock()
	c := d.devConn
	d.devConn = nil
	d.connMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (d *Daemon) deviceConnLoop() {
	for d.ctx.Err() == nil {
		conn := d.getDevConn()
		if conn == nil {
			if err := d.connectAndPing(2 * time.Second); err != nil {
				time.Sleep(300 * time.Millisecond)
				continue
			}
			conn = d.getDevConn()
		}

		reader := bufio.NewReaderSize(conn, 64*1024)
		for d.ctx.Err() == nil {
			fr, err := proto.ReadFrame(reader)
			if err != nil {
				break
			}
			switch fr.Type {
			case proto.MsgTreePush:
				d.storeShadow(fr.Payload)
			case proto.MsgFramePush:
				if fp, err := proto.DecodeFramePush(fr.Payload); err == nil {
					d.frames.Push(fp)
				}
			case proto.MsgTreeResp:
				d.storeShadow(fr.Payload)
				d.deliverPending(fr)
			default:
				d.deliverPending(fr)
			}
		}

		d.closeDevConn()
		d.failAllPending("device connection lost")
		if d.ctx.Err() != nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (d *Daemon) storeShadow(raw []byte) {
	if len(raw) == 0 {
		return
	}
	tree, err := ParseTree(raw)
	if err != nil {
		return
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	d.shadow.Store(&shadowSnapshot{
		Raw:  json.RawMessage(cp),
		Tree: tree,
	})
}

func (d *Daemon) deliverPending(fr *proto.Frame) {
	d.pendMu.Lock()
	ch, ok := d.pending[fr.ReqID]
	if ok {
		delete(d.pending, fr.ReqID)
	}
	d.pendMu.Unlock()
	if ok {
		select {
		case ch <- fr:
		default:
		}
	}
}

func (d *Daemon) failAllPending(reason string) {
	d.pendMu.Lock()
	all := d.pending
	d.pending = make(map[uint32]chan *proto.Frame)
	d.pendMu.Unlock()
	for reqID, ch := range all {
		select {
		case ch <- &proto.Frame{Type: proto.MsgErr, ReqID: reqID, Payload: []byte(reason)}:
		default:
		}
	}
}

func (d *Daemon) sendDeviceReq(msgType byte, payload []byte, timeout time.Duration) (*proto.Frame, error) {
	conn := d.getDevConn()
	if conn == nil {
		return nil, errors.New("not connected to device daemon")
	}
	reqID := d.nextReq.Add(1)
	ch := make(chan *proto.Frame, 1)

	d.pendMu.Lock()
	d.pending[reqID] = ch
	d.pendMu.Unlock()

	d.writeMu.Lock()
	err := proto.WriteFrame(conn, msgType, reqID, payload)
	d.writeMu.Unlock()
	if err != nil {
		d.pendMu.Lock()
		delete(d.pending, reqID)
		d.pendMu.Unlock()
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case fr := <-ch:
		if fr.Type == proto.MsgErr {
			return nil, errors.New(string(fr.Payload))
		}
		return fr, nil
	case <-timer.C:
		d.pendMu.Lock()
		delete(d.pending, reqID)
		d.pendMu.Unlock()
		return nil, fmt.Errorf("request 0x%02x timed out after %s", msgType, timeout)
	case <-d.ctx.Done():
		return nil, errors.New("daemon shutting down")
	}
}

func (d *Daemon) handleUnixClient(c net.Conn) {
	defer c.Close()
	scanner := bufio.NewScanner(c)
	scanner.Buffer(make([]byte, 64*1024), MaxRPCMessageLen)
	writer := bufio.NewWriterSize(c, 64*1024)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req RPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			writeRPCResp(writer, RPCResponse{OK: false, Error: "invalid json: " + err.Error()})
			continue
		}

		resp, shouldShutdown := d.dispatchRPC(&req)
		writeRPCResp(writer, resp)
		if shouldShutdown {
			go func() {
				time.Sleep(20 * time.Millisecond)
				d.Stop()
			}()
			return
		}
	}
}

func writeRPCResp(w *bufio.Writer, resp RPCResponse) {
	b, err := json.Marshal(resp)
	if err != nil {
		b = []byte(`{"ok":false,"error":"marshal response failed"}`)
	}
	_, _ = w.Write(b)
	_ = w.WriteByte('\n')
	_ = w.Flush()
}

func (d *Daemon) dispatchRPC(req *RPCRequest) (RPCResponse, bool) {
	args := req.Args
	if args == nil {
		args = map[string]any{}
	}

	switch req.Op {
	case "ping":
		if _, err := d.sendDeviceReq(proto.MsgPing, nil, 5*time.Second); err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		return RPCResponse{OK: true, Data: json.RawMessage(`{"pong":true}`)}, false

	case "tree":
		fresh := argBool(args, "fresh", false)
		if !fresh {
			if snap := d.shadow.Load(); snap != nil {
				return RPCResponse{OK: true, Data: snap.Raw}, false
			}
		}
		fr, err := d.sendDeviceReq(proto.MsgDump, nil, 10*time.Second)
		if err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		return RPCResponse{OK: true, Data: json.RawMessage(fr.Payload)}, false

	case "tap":
		x := int32(argInt(args, "x", 0))
		y := int32(argInt(args, "y", 0))
		if _, err := d.sendDeviceReq(proto.MsgTap, proto.EncodeTap(x, y), 5*time.Second); err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		data, _ := json.Marshal(map[string]any{"x": x, "y": y})
		return RPCResponse{OK: true, Data: data}, false

	case "tap_text":
		query := argString(args, "query", "")
		if query == "" {
			return RPCResponse{OK: false, Error: "query is required"}, false
		}
		var node *Node
		if snap := d.shadow.Load(); snap != nil {
			if n, ok := FindNode(snap.Tree, query); ok {
				node = n
			}
		}
		if node == nil {
			// Fallback to one fresh dump before giving up.
			fr, err := d.sendDeviceReq(proto.MsgDump, nil, 10*time.Second)
			if err != nil {
				return RPCResponse{OK: false, Error: err.Error()}, false
			}
			if tree, err := ParseTree(fr.Payload); err == nil {
				if n, ok := FindNode(tree, query); ok {
					node = n
				}
			}
		}
		if node == nil {
			return RPCResponse{OK: false, Error: "node not found: " + query}, false
		}
		if _, err := d.sendDeviceReq(proto.MsgTap, proto.EncodeTap(int32(node.CX), int32(node.CY)), 5*time.Second); err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		data, _ := json.Marshal(map[string]any{
			"x":    node.CX,
			"y":    node.CY,
			"node": node,
		})
		return RPCResponse{OK: true, Data: data}, false

	case "swipe":
		x1 := int32(argInt(args, "x1", 0))
		y1 := int32(argInt(args, "y1", 0))
		x2 := int32(argInt(args, "x2", 0))
		y2 := int32(argInt(args, "y2", 0))
		ms := int32(argInt(args, "ms", 200))
		timeout := time.Duration(ms)*time.Millisecond + 5*time.Second
		if _, err := d.sendDeviceReq(proto.MsgSwipe, proto.EncodeSwipe(x1, y1, x2, y2, ms), timeout); err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		return RPCResponse{OK: true, Data: json.RawMessage(`{"swiped":true}`)}, false

	case "key":
		code := int32(argInt(args, "code", 0))
		if _, err := d.sendDeviceReq(proto.MsgKey, proto.EncodeKey(code), 5*time.Second); err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		data, _ := json.Marshal(map[string]any{"code": code})
		return RPCResponse{OK: true, Data: data}, false

	case "text":
		text := argString(args, "text", "")
		if _, err := d.sendDeviceReq(proto.MsgText, proto.EncodeText(text), 5*time.Second); err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		return RPCResponse{OK: true, Data: json.RawMessage(`{"typed":true}`)}, false

	case "wait":
		query := argString(args, "query", "")
		if query == "" {
			return RPCResponse{OK: false, Error: "query is required"}, false
		}
		timeoutMs := int32(argInt(args, "timeout", 5000))
		if timeoutMs <= 0 {
			timeoutMs = 5000
		}
		reqTimeout := time.Duration(timeoutMs)*time.Millisecond + 3*time.Second
		fr, err := d.sendDeviceReq(proto.MsgWaitFor, proto.EncodeWaitFor(timeoutMs, query), reqTimeout)
		if err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		return RPCResponse{OK: true, Data: json.RawMessage(fr.Payload)}, false

	case "screenshot":
		size := int32(argInt(args, "size", 768))
		quality := int32(argInt(args, "quality", 80))
		fr, err := d.sendDeviceReq(proto.MsgScreenshot, proto.EncodeScreenshot(size, quality), 15*time.Second)
		if err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		b64 := base64.StdEncoding.EncodeToString(fr.Payload)
		data, _ := json.Marshal(map[string]any{
			"jpeg_base64": b64,
			"bytes":       len(fr.Payload),
		})
		return RPCResponse{OK: true, Data: data}, false

	case "macro":
		stepsRaw, ok := args["steps"]
		if !ok {
			return RPCResponse{OK: false, Error: "steps is required"}, false
		}
		var stepsJSON string
		switch v := stepsRaw.(type) {
		case string:
			stepsJSON = v
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return RPCResponse{OK: false, Error: "invalid steps: " + err.Error()}, false
			}
			stepsJSON = string(b)
		}
		fr, err := d.sendDeviceReq(proto.MsgMacro, proto.EncodeMacro(stepsJSON), 60*time.Second)
		if err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		return RPCResponse{OK: true, Data: json.RawMessage(fr.Payload)}, false

	case "stream_start":
		size := int32(argInt(args, "size", 768))
		quality := int32(argInt(args, "quality", 75))
		fps := int32(argInt(args, "fps", 15))
		var prevSeq uint32
		if latest, err := d.frames.Latest(); err == nil {
			prevSeq = latest.Seq
		}
		fr, err := d.sendDeviceReq(proto.MsgStreamStart, proto.EncodeStreamStart(size, quality, fps), 10*time.Second)
		if err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		d.streamActive.Store(true)

		respMap := map[string]any{}
		if len(fr.Payload) > 0 {
			_ = json.Unmarshal(fr.Payload, &respMap)
		}
		respMap["streaming"] = true
		if entry, ok := d.frames.WaitForFrame(prevSeq, 2*time.Second); ok && entry != nil {
			respMap["seq"] = entry.Seq
		} else if latest, err := d.frames.Latest(); err == nil {
			respMap["seq"] = latest.Seq
		}
		data, _ := json.Marshal(respMap)
		return RPCResponse{OK: true, Data: data}, false

	case "stream_stop":
		if _, err := d.sendDeviceReq(proto.MsgStreamStop, nil, 5*time.Second); err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		d.streamActive.Store(false)
		d.frames.Clear()
		return RPCResponse{OK: true, Data: json.RawMessage(`{"streaming":false}`)}, false

	case "frame":
		entry, err := d.frames.Latest()
		if err != nil {
			return RPCResponse{OK: false, Error: err.Error()}, false
		}
		ageMs := time.Since(entry.ReceivedAt).Milliseconds()
		if ageMs < 0 {
			ageMs = 0
		}
		data, _ := json.Marshal(map[string]any{
			"seq":         entry.Seq,
			"ts_ms":       entry.TsMs,
			"age_ms":      ageMs,
			"width":       entry.Width,
			"height":      entry.Height,
			"bytes":       len(entry.JPEG),
			"jpeg_base64": base64.StdEncoding.EncodeToString(entry.JPEG),
		})
		return RPCResponse{OK: true, Data: data}, false

	case "shutdown":
		d.stopStreamBestEffort()
		return RPCResponse{OK: true, Data: json.RawMessage(`{"shutting_down":true}`)}, true

	default:
		return RPCResponse{OK: false, Error: "unknown op: " + req.Op}, false
	}
}

func (d *Daemon) stopStreamBestEffort() {
	d.frames.Clear()
	if !d.streamActive.Swap(false) {
		return
	}
	conn := d.getDevConn()
	if conn == nil {
		return
	}
	reqID := d.nextReq.Add(1)
	d.writeMu.Lock()
	_ = conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	_ = proto.WriteFrame(conn, proto.MsgStreamStop, reqID, nil)
	_ = conn.SetWriteDeadline(time.Time{})
	d.writeMu.Unlock()
}

// Client talks to a running host daemon over its Unix domain socket.
type Client struct {
	sockPath string
}

// NewClient creates a Unix socket RPC client for the given device serial.
func NewClient(serial string) *Client {
	return &Client{sockPath: SocketPath(serial)}
}

// Call executes a single RPC operation on the host daemon.
func (c *Client) Call(op string, args map[string]any) (json.RawMessage, error) {
	conn, err := net.DialTimeout("unix", c.sockPath, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connect daemon socket %s: %w", c.sockPath, err)
	}
	defer conn.Close()

	reqBytes, err := json.Marshal(RPCRequest{Op: op, Args: args})
	if err != nil {
		return nil, err
	}
	reqBytes = append(reqBytes, '\n')
	if _, err := conn.Write(reqBytes); err != nil {
		return nil, err
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := reader.ReadBytes('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
		return nil, fmt.Errorf("read daemon response: %w", err)
	}

	var resp RPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
		return nil, fmt.Errorf("decode daemon response: %w", err)
	}
	if !resp.OK {
		return nil, errors.New(resp.Error)
	}
	return resp.Data, nil
}

// Down stops the host daemon, kills the on-device daemon, and removes adb port forwards.
func Down(serial string) error {
	if serial == "" {
		return errors.New("device serial (-s) is required")
	}

	client := NewClient(serial)
	_, _ = client.Call("shutdown", nil)
	_ = os.Remove(SocketPath(serial))

	// Kill on-device daemon.
	killCmd := exec.Command("adb", "-s", serial, "shell", "pkill -f '[d]ev.tapwire.Daemon' 2>/dev/null || true")
	_ = killCmd.Run()

	// Remove any adb forward targeting tcp:29180 for this serial.
	listCmd := exec.Command("adb", "-s", serial, "forward", "--list")
	if out, err := listCmd.Output(); err == nil {
		target := fmt.Sprintf("tcp:%d", DevicePort)
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[0] == serial && fields[2] == target {
				rmCmd := exec.Command("adb", "-s", serial, "forward", "--remove", fields[1])
				_ = rmCmd.Run()
			}
		}
	}
	return nil
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected listener address type")
	}
	return addr.Port, nil
}

func argString(m map[string]any, key, def string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func argBool(m map[string]any, key string, def bool) bool {
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
}

func argInt(m map[string]any, key string, def int) int {
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return def
}
