# TapWire

**Sub-millisecond Android automation engine for AI agents, scrapers, and scripts.**  
Zero APK. Zero root. Zero third-party dependencies.

TapWire replaces slow, polling-heavy `adb shell` and AccessibilityService APK wrappers with a **21 KB** on-device `app_process` daemon connected to a resident Go host daemon over a persistent binary TCP tunnel. UI accessibility trees and live JPEG frames are pushed continuously into host RAM—giving CLI scripts and MCP-powered AI agents **< 1 ms** reads.

---

## Benchmarks

Measured on **Samsung SM-A576B (Android 17 / SDK 37)** over **Wi-Fi ADB** (`n = 20` iterations):

| Operation | TapWire p50 | TapWire min | Mobilerun Portal | Handsets | DroidPath |
| :--- | ---: | ---: | ---: | ---: | ---: |
| **UI Tree (RAM Shadow Tree, event-pushed)** | **0.72 ms** | **0.40 ms** | 23.7 ms | 32.1 ms | 37.6 ms |
| **Live Frame Grab (RAM Ring Buffer, 768px JPEG)** | **0.67 ms** | **0.49 ms** | 509.0 ms | 34.1 ms | — |
| **UI Tree (Fresh on-device dump)** | **19.23 ms** | **13.51 ms** | — | — | — |
| **Binary TCP Ping** | **7.52 ms** | **5.28 ms** | — | — | — |
| **On-demand 768px JPEG Screenshot** | **97.29 ms** | **55.58 ms** | — | — | — |

### Footprint & Compatibility
- **21 KB** single DEX JAR pushed to `/data/local/tmp/tapwire.jar` with `chmod 0400` (Android 14–17 read-only DCL compliant).
- Runs via `app_process` under `adb shell` privileges—no APK install, no root required.
- Coexists cleanly with existing AccessibilityServices (`FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES`).
- Zero third-party Go or Java runtime dependencies (pure Go stdlib + Android framework APIs).

---

## Architecture

```text
+-----------------------------------+
|  Host CLI / MCP Server (stdio)    |
+-----------------+-----------------+
                  |  Unix Domain Socket (/tmp/tapwire-<serial>.sock)
                  v
+-----------------------------------+
|       Resident Go Daemon          |
|  - Shadow Tree (in-RAM UI cache)  |
|  - 4-Frame JPEG Ring Buffer (RAM) |
+-----------------+-----------------+
                  |  Persistent Binary TCP (adb forward tcp:29180)
                  v
+-----------------------------------+
|  21 KB app_process Java Daemon    |
|  - UiAutomation                   |
|  - OnAccessibilityEventListener   |
|  - FrameStreamer (live JPEG push) |
|  - On-Device Macro Runner         |
+-----------------------------------+
```

1. **Event-Pushed Shadow Tree**: Accessibility events on the device debounce and push compact JSON tree snapshots to the host daemon over the persistent TCP socket. `tapwire tree` reads straight from host RAM in **~0.7 ms**.
2. **Live Frame Ring Buffer**: When streaming is active, `FrameStreamer` pushes scaled JPEG frames into a lock-safe 4-frame ring buffer on the host. `tapwire frame` grabs the latest frame from RAM in **~0.7 ms**.
3. **Single-RTT Macros**: Multi-step sequences (`tap_wait`, `scroll_collect`, etc.) execute entirely inside the device daemon without host round-trips between steps.

---

## Quick Start

```bash
# 1. Build tapwire binary + 21 KB device JAR
./build.sh

# 2. Start the resident host + on-device daemon
./dist/tapwire up -s <serial>

# 3. Read the UI tree from host RAM (< 1 ms)
./dist/tapwire tree -s <serial>

# 4. Start live frame streaming and grab a frame from RAM (< 1 ms)
./dist/tapwire stream start -s <serial> --size 768 --quality 75 --fps 15
./dist/tapwire frame -s <serial> out.jpg

# 5. Interact with UI elements by text, description, or #id
./dist/tapwire tap-text -s <serial> "Search"

# 6. Run the built-in latency benchmark suite
./dist/tapwire bench -s <serial> -n 20

# 7. Shut down both host and device daemons cleanly
./dist/tapwire down -s <serial>
```

> **Tip**: `<serial>` is any serial shown by `adb devices` (USB serial, emulator ID, or Wi-Fi `host:port`).

---

## On-Device Macro DSL

Run multi-step workflows completely on-device in **one round-trip** with `tapwire macro -s <serial> <json-or-file>` (or via the `tapwire_macro` MCP tool).

Supported ops: `tap_text`, `tap_xy`, `tap_wait`, `wait_text`, `swipe`, `scroll_collect`, `key`, `text`, `dump`, `sleep`.

### Example 1: `tap_wait` (Tap & Zero-Polling Wait)

Taps `"Settings"`, waits via `OnAccessibilityEventListener` (zero polling) for `"Network & internet"` to appear, and returns the resulting UI tree:

```json
[
  {
    "op": "tap_wait",
    "q": "Settings",
    "wait": "Network & internet",
    "timeout": 4000
  }
]
```

### Example 2: `scroll_collect` (Scrape a Feed in One Call)

Scrolls a list 5 times on-device, deduplicating visible text/content descriptions matching an optional substring filter:

```json
[
  {
    "op": "scroll_collect",
    "swipes": 5,
    "x1": 540,
    "y1": 1800,
    "x2": 540,
    "y2": 600,
    "ms": 250,
    "settle_ms": 250,
    "filter": "$"
  }
]
```

---

## MCP Server (AI Agents)

TapWire ships with a built-in **Model Context Protocol (MCP)** stdio server (`tapwire mcp -s <serial>`) compatible with **Claude Desktop**, **Hermes**, **Cursor**, and any MCP client.

### Client Configuration

```json
{
  "mcpServers": {
    "tapwire": {
      "command": "/path/to/tapwire/dist/tapwire",
      "args": ["mcp", "-s", "<device-serial>"]
    }
  }
}
```

### Available MCP Tools (11)

| Tool | Description |
| :--- | :--- |
| `tapwire_tree` | Return the Android UI accessibility tree (from RAM Shadow Tree by default, or `fresh: true`). |
| `tapwire_tap` | Tap at screen coordinates `(x, y)`. |
| `tapwire_tap_text` | Find a UI node by text, content description, or `#shortId` and tap its center. |
| `tapwire_swipe` | Swipe from `(x1, y1)` to `(x2, y2)` over `ms` milliseconds. |
| `tapwire_text` | Set UTF-8 text on the currently focused (or first editable) UI node. |
| `tapwire_key` | Send an Android `KeyEvent` keycode (e.g. `4` = BACK, `3` = HOME, `66` = ENTER). |
| `tapwire_wait` | Zero-polling, event-driven wait until a UI node matching `query` appears. |
| `tapwire_screenshot` | Capture an on-demand scaled JPEG screenshot from the device. |
| `tapwire_macro` | Execute a multi-step JSON macro completely on-device in a single round-trip. |
| `tapwire_stream` | Start or stop live on-device JPEG frame streaming into the host RAM ring buffer. |
| `tapwire_frame` | Grab the latest live JPEG frame from the host RAM ring buffer in `< 1 ms`. |

---

## Build from Source

### Prerequisites
- **JDK 17+** (`JAVA_HOME` set, or Homebrew OpenJDK 17 on macOS)
- **Android `d8`** (from Android SDK Build-Tools or `brew install android-commandlinetools` / `d8`)
- **`android.jar`** (API 34 or 35, placed at `.sdk/android.jar` or pointed to via `ANDROID_JAR=/path/to/android.jar`)
- **Go 1.22+**

### Build & Test

```bash
# Build dist/tapwire.jar and dist/tapwire
./build.sh

# Run host unit tests
(cd host && go test -v ./...)
```

---

## License

MIT License — see [LICENSE](LICENSE).
