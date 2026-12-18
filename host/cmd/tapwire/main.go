package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tapwire/internal/daemon"
	"tapwire/internal/mcp"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "up":
		err = cmdUp(args)
	case "down":
		err = cmdDown(args)
	case "daemon":
		err = cmdDaemon(args)
	case "ping":
		err = cmdPing(args)
	case "tree":
		err = cmdTree(args)
	case "tap":
		err = cmdTap(args)
	case "tap-text":
		err = cmdTapText(args)
	case "swipe":
		err = cmdSwipe(args)
	case "key":
		err = cmdKey(args)
	case "text":
		err = cmdText(args)
	case "wait":
		err = cmdWait(args)
	case "screenshot":
		err = cmdScreenshot(args)
	case "stream":
		err = cmdStream(args)
	case "frame":
		err = cmdFrame(args)
	case "macro":
		err = cmdMacro(args)
	case "bench":
		err = cmdBench(args)
	case "mcp":
		err = cmdMCP(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", sub)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `TapWire CLI

Usage:
  tapwire up -s <serial> [--jar path]
  tapwire down -s <serial>
  tapwire daemon -s <serial> [--jar path]
  tapwire ping -s <serial>
  tapwire tree -s <serial> [--fresh]
  tapwire tap -s <serial> <x> <y>
  tapwire tap-text -s <serial> <query>
  tapwire swipe -s <serial> <x1> <y1> <x2> <y2> [ms]
  tapwire key -s <serial> <keycode>
  tapwire text -s <serial> <string>
  tapwire wait -s <serial> <query> [--timeout 5000]
  tapwire screenshot -s <serial> <out.jpg> [--size 768] [--quality 80]
  tapwire stream start -s <serial> [--size 768] [--quality 75] [--fps 15]
  tapwire stream stop -s <serial>
  tapwire frame -s <serial> <out.jpg> [--auto]
  tapwire macro -s <serial> <json-or-file>
  tapwire bench -s <serial> [-n 20]
  tapwire mcp -s <serial>`)
}

func defaultJarPath() string {
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "tapwire.jar")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "dist/tapwire.jar"
}

// reorderFlags moves flags before positional arguments so Go's flag.FlagSet
// accepts flags both before and after positional args (e.g. "wait -s SER foo --timeout 3000").
func reorderFlags(args []string, boolFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 && !isNegativeNumber(a) {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if strings.Contains(name, "=") || boolFlags[name] {
				continue
			}
			if i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}

func isNegativeNumber(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func requireSerial(serial string) error {
	if strings.TrimSpace(serial) == "" {
		return fmt.Errorf("-s <serial> is required")
	}
	return nil
}

func cmdUp(args []string) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	jar := fs.String("jar", defaultJarPath(), "path to tapwire.jar")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}

	absJar, err := filepath.Abs(*jar)
	if err != nil {
		return err
	}
	if _, err := os.Stat(absJar); err != nil {
		return fmt.Errorf("jar not found at %s: %w", absJar, err)
	}

	client := daemon.NewClient(*serial)
	if _, err := client.Call("ping", nil); err == nil {
		fmt.Printf("tapwire daemon already running for %s (%s)\n", *serial, daemon.SocketPath(*serial))
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}

	logPath := fmt.Sprintf("/tmp/tapwire-%s.log", daemon.SanitizeSerial(*serial))
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(exe, "daemon", "-s", *serial, "--jar", absJar)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn daemon: %w", err)
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := client.Call("ping", nil); err == nil {
			fmt.Printf("tapwire up: serial=%s sock=%s\n", *serial, daemon.SocketPath(*serial))
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}

	logBytes, _ := os.ReadFile(logPath)
	return fmt.Errorf("daemon failed to become ready within 10s (log: %s)", strings.TrimSpace(string(logBytes)))
}

func cmdDown(args []string) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if err := daemon.Down(*serial); err != nil {
		return err
	}
	fmt.Printf("tapwire down: serial=%s\n", *serial)
	return nil
}

func cmdDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	jar := fs.String("jar", defaultJarPath(), "path to tapwire.jar")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}

	d := daemon.New(*serial, *jar)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		d.Stop()
	}()

	return d.Run()
}

func cmdPing(args []string) error {
	fs := flag.NewFlagSet("ping", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	start := time.Now()
	out, err := daemon.NewClient(*serial).Call("ping", nil)
	if err != nil {
		return err
	}
	fmt.Printf("%s (%.2fms)\n", string(out), float64(time.Since(start).Microseconds())/1000.0)
	return nil
}

func cmdTree(args []string) error {
	fs := flag.NewFlagSet("tree", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	fresh := fs.Bool("fresh", false, "force fresh dump from device")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"fresh": true})); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	out, err := daemon.NewClient(*serial).Call("tree", map[string]any{"fresh": *fresh})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdTap(args []string) error {
	fs := flag.NewFlagSet("tap", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: tapwire tap -s <serial> <x> <y>")
	}
	x, err := strconv.Atoi(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("invalid x: %w", err)
	}
	y, err := strconv.Atoi(fs.Arg(1))
	if err != nil {
		return fmt.Errorf("invalid y: %w", err)
	}
	out, err := daemon.NewClient(*serial).Call("tap", map[string]any{"x": x, "y": y})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdTapText(args []string) error {
	fs := flag.NewFlagSet("tap-text", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: tapwire tap-text -s <serial> <query>")
	}
	query := strings.Join(fs.Args(), " ")
	out, err := daemon.NewClient(*serial).Call("tap_text", map[string]any{"query": query})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdSwipe(args []string) error {
	fs := flag.NewFlagSet("swipe", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 4 {
		return fmt.Errorf("usage: tapwire swipe -s <serial> <x1> <y1> <x2> <y2> [ms]")
	}
	x1, err := strconv.Atoi(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("invalid x1: %w", err)
	}
	y1, err := strconv.Atoi(fs.Arg(1))
	if err != nil {
		return fmt.Errorf("invalid y1: %w", err)
	}
	x2, err := strconv.Atoi(fs.Arg(2))
	if err != nil {
		return fmt.Errorf("invalid x2: %w", err)
	}
	y2, err := strconv.Atoi(fs.Arg(3))
	if err != nil {
		return fmt.Errorf("invalid y2: %w", err)
	}
	ms := 200
	if fs.NArg() >= 5 {
		ms, err = strconv.Atoi(fs.Arg(4))
		if err != nil {
			return fmt.Errorf("invalid ms: %w", err)
		}
	}
	out, err := daemon.NewClient(*serial).Call("swipe", map[string]any{
		"x1": x1, "y1": y1, "x2": x2, "y2": y2, "ms": ms,
	})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdKey(args []string) error {
	fs := flag.NewFlagSet("key", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: tapwire key -s <serial> <keycode>")
	}
	code, err := strconv.Atoi(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("invalid keycode: %w", err)
	}
	out, err := daemon.NewClient(*serial).Call("key", map[string]any{"code": code})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdText(args []string) error {
	fs := flag.NewFlagSet("text", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: tapwire text -s <serial> <string>")
	}
	text := strings.Join(fs.Args(), " ")
	out, err := daemon.NewClient(*serial).Call("text", map[string]any{"text": text})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdWait(args []string) error {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	timeout := fs.Int("timeout", 5000, "timeout in milliseconds")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: tapwire wait -s <serial> <query> [--timeout 5000]")
	}
	query := strings.Join(fs.Args(), " ")
	out, err := daemon.NewClient(*serial).Call("wait", map[string]any{
		"query":   query,
		"timeout": *timeout,
	})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdScreenshot(args []string) error {
	fs := flag.NewFlagSet("screenshot", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	size := fs.Int("size", 768, "max dimension in pixels")
	quality := fs.Int("quality", 80, "JPEG quality 1-100")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: tapwire screenshot -s <serial> <out.jpg> [--size 768] [--quality 80]")
	}
	outPath := fs.Arg(0)

	raw, err := daemon.NewClient(*serial).Call("screenshot", map[string]any{
		"size":    *size,
		"quality": *quality,
	})
	if err != nil {
		return err
	}
	var resp struct {
		JPEGBase64 string `json:"jpeg_base64"`
		Bytes      int    `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	jpegBytes, err := base64.StdEncoding.DecodeString(resp.JPEGBase64)
	if err != nil {
		return err
	}
	if err := os.WriteFile(outPath, jpegBytes, 0644); err != nil {
		return err
	}
	fmt.Printf("wrote %s (%d bytes)\n", outPath, len(jpegBytes))
	return nil
}

func cmdStream(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: tapwire stream <start|stop> -s <serial> [--size 768] [--quality 75] [--fps 15]")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "start":
		fs := flag.NewFlagSet("stream start", flag.ContinueOnError)
		serial := fs.String("s", "", "device serial")
		size := fs.Int("size", 768, "max dimension in pixels")
		quality := fs.Int("quality", 75, "JPEG quality 1-100")
		fps := fs.Int("fps", 15, "max frames per second")
		if err := fs.Parse(reorderFlags(rest, nil)); err != nil {
			return err
		}
		if err := requireSerial(*serial); err != nil {
			return err
		}
		out, err := daemon.NewClient(*serial).Call("stream_start", map[string]any{
			"size":    *size,
			"quality": *quality,
			"fps":     *fps,
		})
		if err != nil {
			return err
		}
		fmt.Println(string(out))
		return nil

	case "stop":
		fs := flag.NewFlagSet("stream stop", flag.ContinueOnError)
		serial := fs.String("s", "", "device serial")
		if err := fs.Parse(reorderFlags(rest, nil)); err != nil {
			return err
		}
		if err := requireSerial(*serial); err != nil {
			return err
		}
		out, err := daemon.NewClient(*serial).Call("stream_stop", nil)
		if err != nil {
			return err
		}
		fmt.Println(string(out))
		return nil

	default:
		return fmt.Errorf("unknown stream action %q (expected start or stop)", action)
	}
}

func cmdFrame(args []string) error {
	fs := flag.NewFlagSet("frame", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	autoStart := fs.Bool("auto", false, "auto-start stream if not running")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"auto": true})); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: tapwire frame -s <serial> <out.jpg> [--auto]")
	}
	outPath := fs.Arg(0)

	client := daemon.NewClient(*serial)
	t0 := time.Now()
	raw, err := client.Call("frame", nil)
	if err != nil {
		if *autoStart {
			if _, startErr := client.Call("stream_start", map[string]any{
				"size":    768,
				"quality": 75,
				"fps":     15,
			}); startErr != nil {
				return fmt.Errorf("auto-start stream failed: %w", startErr)
			}
			t0 = time.Now()
			raw, err = client.Call("frame", nil)
		}
		if err != nil {
			return fmt.Errorf("%w (run 'tapwire stream start -s %s' or pass --auto)", err, *serial)
		}
	}
	elapsedMs := float64(time.Since(t0).Microseconds()) / 1000.0

	var resp struct {
		Seq        uint32 `json:"seq"`
		TsMs       uint64 `json:"ts_ms"`
		AgeMs      int64  `json:"age_ms"`
		Width      uint16 `json:"width"`
		Height     uint16 `json:"height"`
		Bytes      int    `json:"bytes"`
		JPEGBase64 string `json:"jpeg_base64"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	jpegBytes, err := base64.StdEncoding.DecodeString(resp.JPEGBase64)
	if err != nil {
		return err
	}
	if err := os.WriteFile(outPath, jpegBytes, 0644); err != nil {
		return err
	}
	fmt.Printf("wrote %s (%d bytes, %dx%d, seq=%d, age=%dms, fetch=%.2fms)\n",
		outPath, len(jpegBytes), resp.Width, resp.Height, resp.Seq, resp.AgeMs, elapsedMs)
	return nil
}

func cmdMacro(args []string) error {
	fs := flag.NewFlagSet("macro", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: tapwire macro -s <serial> <json-or-file>")
	}
	spec := fs.Arg(0)
	if _, err := os.Stat(spec); err == nil {
		b, err := os.ReadFile(spec)
		if err != nil {
			return err
		}
		spec = string(b)
	}
	out, err := daemon.NewClient(*serial).Call("macro", map[string]any{"steps": spec})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

func cmdBench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	n := fs.Int("n", 20, "iterations per benchmark")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	if *n < 1 {
		*n = 1
	}

	client := daemon.NewClient(*serial)

	// Warm up Shadow Tree.
	if _, err := client.Call("tree", map[string]any{"fresh": true}); err != nil {
		return fmt.Errorf("warmup failed: %w", err)
	}

	// Ensure live frame stream is running for frame_ram_ring benchmark.
	wasStreaming := false
	if _, err := client.Call("frame", nil); err == nil {
		wasStreaming = true
	}
	streamBackend := "unknown"
	startRaw, err := client.Call("stream_start", map[string]any{
		"size":    768,
		"quality": 75,
		"fps":     15,
	})
	if err != nil {
		return fmt.Errorf("stream start failed: %w", err)
	}
	var startInfo struct {
		Backend string `json:"backend"`
		W       int    `json:"w"`
		H       int    `json:"h"`
		FPS     int    `json:"fps"`
	}
	if err := json.Unmarshal(startRaw, &startInfo); err == nil && startInfo.Backend != "" {
		streamBackend = startInfo.Backend
	}
	if !wasStreaming {
		defer func() {
			_, _ = client.Call("stream_stop", nil)
		}()
	}

	type benchCase struct {
		name string
		fn   func() error
	}
	cases := []benchCase{
		{
			name: "shadow_tree_ram",
			fn: func() error {
				_, err := client.Call("tree", map[string]any{"fresh": false})
				return err
			},
		},
		{
			name: "frame_ram_ring",
			fn: func() error {
				_, err := client.Call("frame", nil)
				return err
			},
		},
		{
			name: "fresh_dump",
			fn: func() error {
				_, err := client.Call("tree", map[string]any{"fresh": true})
				return err
			},
		},
		{
			name: "ping",
			fn: func() error {
				_, err := client.Call("ping", nil)
				return err
			},
		},
		{
			name: "screenshot_768_jpg",
			fn: func() error {
				_, err := client.Call("screenshot", map[string]any{"size": 768, "quality": 80})
				return err
			},
		},
	}

	fmt.Printf("TapWire Benchmark (serial=%s, n=%d, stream_backend=%s)\n", *serial, *n, streamBackend)
	fmt.Printf("%-22s %10s %10s %10s\n", "operation", "min (ms)", "p50 (ms)", "mean (ms)")
	fmt.Println(strings.Repeat("-", 56))

	for _, bc := range cases {
		samples := make([]float64, 0, *n)
		for i := 0; i < *n; i++ {
			t0 := time.Now()
			if err := bc.fn(); err != nil {
				return fmt.Errorf("bench %s iter %d: %w", bc.name, i, err)
			}
			samples = append(samples, float64(time.Since(t0).Microseconds())/1000.0)
		}
		minMs, p50Ms, meanMs := statsMs(samples)
		fmt.Printf("%-22s %10.2f %10.2f %10.2f\n", bc.name, minMs, p50Ms, meanMs)
	}
	return nil
}

func statsMs(samples []float64) (minVal, p50Val, meanVal float64) {
	sorted := make([]float64, len(samples))
	copy(sorted, samples)
	sort.Float64s(sorted)

	sum := 0.0
	for _, v := range sorted {
		sum += v
	}
	minVal = sorted[0]
	meanVal = sum / float64(len(sorted))
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		p50Val = sorted[mid]
	} else {
		p50Val = (sorted[mid-1] + sorted[mid]) / 2.0
	}
	if math.IsNaN(meanVal) {
		meanVal = 0
	}
	return minVal, p50Val, meanVal
}

func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	serial := fs.String("s", "", "device serial")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}
	if err := requireSerial(*serial); err != nil {
		return err
	}
	srv := mcp.NewServer(daemon.NewClient(*serial))
	return srv.Serve(os.Stdin, os.Stdout)
}
