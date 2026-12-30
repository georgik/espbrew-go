## CLI Quick Reference

Note: Windows users should use `espbrew.exe` instead of `./espbrew` in the examples below.

### Devices

```bash
./espbrew devices              # List all serial devices
./espbrew devices --esp        # List only ESP devices
./espbrew devices --json       # Output as JSON
./espbrew devices --config espbrew.toml --filter-tag s3-box-3   # List network devices declared in espbrew.toml
```

### Device Management (Cluster)

```bash
# List all cluster devices with detailed information (includes an ALIASES column)
./espbrew --cluster http://leader:8080 device list

# List cluster devices as JSON (aliases, tags, status) for scripting
./espbrew --cluster http://leader:8080 device list --json

# Delete a device record
./espbrew --cluster http://leader:8080 device delete /dev/serial/by-id/usb-Espressif_...
```

### Device Discovery and Configuration

Device identity is managed through an explicit `espbrew.toml` mapping on the leader, not through automatic probing. Auto-probe is disabled by default; discovery is on-demand, non-blocking, and bounded by a timeout so a board that never logs can never hold the port.

```bash
# Discover devices on unconfigured ports (non-blocking, on-demand)
./espbrew --cluster http://leader:8080 device discover          # scan all unconfigured ports
./espbrew --cluster http://leader:8080 device discover /dev/ttyACM0 /dev/ttyACM1
./espbrew --cluster http://leader:8080 device discover --timeout 10s   # per-port probe timeout
./espbrew --cluster http://leader:8080 device discover --save    # record results in espbrew.toml

# Register a device mapping in espbrew.toml (also probes the port locally if run without --cluster)
./espbrew --cluster http://leader:8080 device add /dev/ttyACM0 --id esp-aa:bb:cc:dd:ee:ff --alias lab-1 --chip esp32-s3
./espbrew device add /dev/ttyACM0 --id esp-aa:bb:cc:dd:ee:ff          # local mode

# Remove a device mapping from espbrew.toml (by path, alias, or id)
./espbrew --cluster http://leader:8080 device remove /dev/ttyACM0
./espbrew --cluster http://leader:8080 device remove lab-1
```

`device discover` returns a table of `PATH / DEVICE_ID / CHIP / MAC`. With `--save`, each discovered port is recorded in the leader's `espbrew.toml` and stamped onto live state; without `--save`, nothing is changed and you can register individual ports with `device add`.

See [Device Configuration](#device-configuration) below for the `espbrew.toml` file format and startup behavior.

### Flash

```bash
./espbrew flash firmware.bin                     # Auto-detect device
./espbrew flash firmware.bin -p /dev/ttyUSB0     # Specific port
./espbrew flash firmware.bin -p /dev/ttyACM0     # USB-JTAG/Serial device
./espbrew flash firmware.bin --chip esp32-s3     # Specify chip
./espbrew flash firmware.bin --monitor           # Flash and monitor
./espbrew flash firmware.bin --offset 0x10000    # Flash at custom offset

# Preset offsets (recommended)
./espbrew flash firmware.bin --preset bootloader # Chip-specific bootloader offset
./espbrew flash firmware.bin --preset partitions # 0x8000
./espbrew flash firmware.bin --preset app        # 0x10000 (default)

# Multi-image mode
./espbrew flash --bootloader bootloader.bin --partitions partitions.bin --app app.bin

# ESP-IDF integration (reads flash_args)
./espbrew flash --build-dir build/

# Project detection — the usual way to flash a project you are standing in.
# Run it inside the project directory and pass no arguments at all. espbrew
# recognises the project type (ESP-IDF, TinyGo, Rust no_std), locates the
# build directory, reads flash_args, and fills in the bootloader, partition
# table, and app images with their offsets. The chip is detected too, and with
# several boards attached espbrew probes each ESP port and picks the one whose
# chip matches the project; a forced chip that meets a different board aborts
# with a "chip mismatch" error instead of flashing the wrong board.
# TinyGo projects are the exception to the split layout: the app is a single
# image flashed at 0x0 (no bootloader/partition table), mirroring `tinygo
# flash`; its chip is inferred from the build artifact. See
# docs/flashing-implementation.md § TinyGo Projects.
cd esp-idf-project
idf.py build
./espbrew flash                # Local mode: flash a board on THIS machine
./espbrew --cluster http://leader:8080 flash    # Same detection, flashed by a cluster node
./espbrew flash --no-detect    # Disable auto-detection

# Local vs cluster is decided by --cluster (or ESPBREW_CLUSTER). With neither
# set, espbrew flashes a board attached to this machine. Set ESPBREW_CLUSTER
# once and every bare `espbrew flash` routes through that node instead.
./espbrew flash                # local: no --cluster, no ESPBREW_CLUSTER
ESPBREW_CLUSTER=http://leader:8080 ./espbrew flash   # routed through the node
./espbrew flash --local        # force local, ignoring ESPBREW_CLUSTER (--cluster "" works too)
./espbrew flash --dry-run      # resolve and print the flash plan; write nothing

# Device selection by identity (shared with `monitor`); no --port needed
./espbrew --cluster http://leader:8080 flash --filter-alias esp32-c3-lcdkit
./espbrew --cluster http://leader:8080 flash --filter-chip ESP32-S3

# Client mode: flash the network devices declared in espbrew.toml (see "Client mode" below)
./espbrew flash --config espbrew.toml --filter-tag s3-box-3 firmware.bin

# Single-attempt mode (see [Flash behaviour](#flash-behaviour) below)
./espbrew --cluster http://leader:8080 flash firmware.bin --single-attempt
```

### ELF & remote-node flashing

`flash` accepts either a **raw `.bin`** (already at its flash offset) or an **ELF**
(`.elf` / unextensioned build output). When the image is an ELF, espbrew converts it
client-side into the contiguous, `0xFF`-padded flash image that the flash target expects:

```
bootloader  @ 0x00000
... 0xFF padding ...
partitions  @ 0x08000
... 0xFF padding ...
app         @ 0x10000
```

The conversion reuses the existing multi-part ESP-image builder and then flattens the parts
into one blob, so the offsets are already absolute. Consequences for the upload:

- The converted image is uploaded as a single **`.bin`** at offset **`0`** (the blob already
  carries its own absolute offsets — do not add `--offset`).
- The target region is **erased first** (`erase: true`), giving a clean slate.
- For multi-image flashes (`--bootloader … --partitions … --app …`) each part is converted the
  same way and uploaded individually.
- **Hash-based flash optimization is skipped for converted ELFs** — it compares raw on-flash
  bytes, which differ from the source ELF after conversion. To force a re-flash of a target
  that already holds the same ELF, use `--single-attempt` or flash the raw `.bin`.

This matters when flashing a **remote node** (e.g. the S31 cluster node relaying to the C3 ROM):
the relay only forwards a byte stream, so the client must do the ELF→flash conversion itself
because it is the side that knows the project type and chip.

### Node log streaming

During a flash/erase the peer node streams its own detailed `[flash]` trace back over the
progress WebSocket. espbrew prints each line **verbatim** (it already carries its level prefix
and newline), interleaved with the progress bar exactly where it happened on the node — so you
see both the espbrew client output and the node's own log in one console.

### Flash behaviour

- `flash-retries` defaults to **3**; each attempt runs its own reset cycle. Use
  **`--single-attempt`** to force a single attempt (`flash-retries 1`), disabling auto-retry so
  you can see the exact failure point when diagnosing a flash.
- `--monitor` attaches the serial monitor after flashing.

### Pre-flash image validation

Every ESP-IDF-format image (magic `0xE9`) is validated before upload: header sanity
(magic, segment bounds) and the ROM/IDF checksum (init `0xEF`, XOR-fold of segment data).
A corrupt artifact — e.g. the arduino-esp32 core 3.3.12 ESP32-S3 bootloader, whose stored
checksum disagrees with its own content — fails the flash immediately, naming the file,
offset, stored vs computed checksum, instead of flashing "successfully" and leaving the
target boot-looping with a ROM checksum failure.

```bash
./espbrew flash firmware.bin                      # default: fail on invalid images
./espbrew flash --verify-images=warn firmware.bin # log a warning, flash anyway
./espbrew flash --verify-images=off firmware.bin  # skip validation
```

`--verify-images` takes `error` (default), `warn` or `off`, and is available on both
`flash` and `flash-batch`. Images that are not ESP-IDF-format (partition tables, raw
data, ELFs converted client-side) carry no checksum and are skipped.

### Flash size

When espbrew converts an ELF (Rust no_std projects, full-image conversion) it generates a
partition table and stamps the image/bootloader headers with a flash size. The target's ROM
seeds its flash-chip size from the bootloader header's `spi_size` field and rejects any partition
table that exceeds it — a table generated for 4MB flashed to a 2MB board boot-loops with
`partition 2 invalid ... exceeds flash chip size 0x200000`. So espbrew resolves the target's
flash size in this order:

1. **`--fs` flag** (explicit): `./espbrew flash --fs 2MB ...` — one of `1MB`, `2MB`, `4MB`,
   `8MB`, `16MB`, `32MB`, `64MB`, `128MB`.
2. **`flash_size` in espbrew.toml** `[[devices]]` (client/network-device mode) — state the
   board's real flash size once instead of passing `--fs` every time.
3. **`CONFIG_ESPTOOLPY_FLASHSIZE`** from the project's flash_args / `sdkconfig` /
   `sdkconfig.defaults` (ESP-IDF builds declare it automatically).
4. **Chip default** (4MB, 16MB on the ESP32-P4) — used with a warning naming the escape hatches
   above, so a wrong assumption is visible instead of silent.

The generated partition table is always sized FROM the resolved value, so it can never exceed
the declared flash.

```toml
# espbrew.toml — per-board flash size (client mode)
[[devices]]
endpoint   = "http://board-ip"
chip       = "ESP32-C3"
board_model = "ESP32-C3-LCDkit"
flash_size = "2MB"
```

### Progress output

`flash` and `erase` render progress in a style that adapts to who is watching, controlled by
the global **`--progress`** flag (also settable via `ESPBREW_PROGRESS`):

| Value | Behaviour |
| --- | --- |
| `auto` (default) | animated bar on a terminal; clean one-line-per-state output through a pipe, in CI, or for agents |
| `bar` | always the animated `\r` progress bar (human at a console) |
| `lines` | one plain line per state change, no redraw ticks (`app.bin: 45% running`) |
| `json` | one JSON object per event on stdout (agents / CI parsers) |
| `off` | no progress output; the final ✓/✗ summary is still printed |

Resolution order: explicit `--progress` → `ESPBREW_PROGRESS` → CI mode (`--ci`/CI env/`--quiet`,
which forces `lines`) → TTY detection (`bar` on a terminal, `lines` otherwise). The auto-default
is the point: an agent or CI job driving espbrew through a pipe gets clean, structured output
**without changing its invocation**, while a human at a console keeps the bar.

In `json` mode each event is a single line on stdout (human/agent logs stay on stderr via the
logger), e.g.:

```json
{"event":"job_submitted","image":"app.bin","target":"device","index":3,"total":3,"job_id":"…"}
{"event":"image_progress","image":"app.bin","target":"device","index":3,"total":3,"percent":45,"state":"running"}
{"event":"image_done","image":"app.bin","target":"device","index":3,"total":3,"ok":true,"duration_ms":7213}
{"event":"flash_complete","images":3,"ok":true}
```

Events: `job_submitted`, `image_progress`, `image_done`, `flash_complete`, `flash_error`.
`lines` mode throttles progress ticks (one line per state change or per 10%), so a flash never
floods the log. See `wiki/agent-friendly-progress-output.md`.

### Flash Batch (multi-board manifest)

Flash and monitor **every board in a manifest** in a single invocation. This is the
CI-friendly entrypoint: the shell no longer loops, backgrounds processes, tracks PID
files, or prints a summary. Each board flashes in its own goroutine (the cluster
leader's worker pool runs them concurrently); within a board, multi-image flashes run
sequentially because the leader reserves the device per job.

```bash
# Manifest-driven: explicit alias -> build_dir mapping (single source of truth)
./espbrew --cluster http://leader:8080 flash-batch --manifest boards.yaml

# Artifact-driven: derive one board per downloaded build/ artifact dir
./espbrew --cluster http://leader:8080 flash-batch --artifacts-dir tmp-artifacts

# Flash + monitor each board (monitor duration in seconds)
./espbrew --cluster http://leader:8080 flash-batch --manifest boards.yaml --monitor-duration 15

# Fail a board if its serial output shows a boot crash
./espbrew --cluster http://leader:8080 flash-batch --manifest boards.yaml --exit-on-error "abort() was called"
```

**Manifest format** (YAML or JSON; a leading `{` selects JSON):

```yaml
boards:
  - alias: esp32-s3-box-3          # must match espbrew.toml / cluster alias
    build_dir: raylib/examples/esp32s3/espressif-esp32-s3-box-3_hello/build
    erase: false                   # optional; erase chip before flashing
    monitor:                       # optional per-board monitor overrides
      duration: 10                 # seconds (overrides --monitor-duration)
      exit_on_error: "abort() was called"
      exit_on: "boot ok"
  - alias: m5stack-core2
    build_dir: ./m5stack-core2/build
    optional: true                 # a failure here skips instead of failing the batch
```

**Behaviour:**
- Each board resolves its device by `alias` (same `--filter-alias` matching as `flash`).
- Images come from the board's `build/flash_args` (real offsets honoured) or ESP-IDF
  project detection — no `--chip` needed.
- Boards flash in parallel; images within a board flash one at a time.
- Each board honours the same `flash` flags, including `--single-attempt` (single attempt,
  no auto-retry) — useful for CI where a retry would mask the real failure.
- Exits **non-zero** if any non-`optional` board fails, so the CI step fails.
- Optional boards (`optional: true`) that fail are skipped and never fail the batch.

**CI output:** when run under GitHub Actions (`GITHUB_ACTIONS=1`) espbrew prints a
concise, annotation-rich report (`::group::`, `::notice::`, `::warning::`, `::error::`)
instead of the interactive progress bar. Override with `--ci`, `--interactive`,
`--quiet`/`-q`, or `--verbose`/`-v`.

### Client mode

Normally espbrew drives a target through a cluster node (see [cluster.md](docs/cluster.md)). A board that speaks the espbrew API over the network — for example a standalone S31 flasher node hosting a target — can also be described in `espbrew.toml` and driven directly by the CLI, without that board being registered on a cluster leader.

```bash
./espbrew devices --config espbrew.toml --filter-tag s3-box-3   # list network devices (read-only)
./espbrew flash  --config espbrew.toml --filter-tag s3-box-3 firmware.bin
```

- A device is a network device when it has an `endpoint` (`http://` / `https://`), or its `path` is itself an http(s) URL.
- `--config` selects those network devices that match the filter (`--filter-alias`, `--filter-tag`, `--filter-chip`, `--filter-board`).
- Each device's `endpoint` becomes the cluster URL, so the shared remote-flash path (project autodetect, client-side ELF conversion, device selection, progress streaming) runs unchanged against the board.
- `espbrew devices --config` is read-only: it reports what the config says is reachable, but does not contact the board.

```toml
[[devices]]
endpoint = "http://<board-ip>"
chip     = "ESP32-S3"
board_model = "ESP32-S3-BOX-3"
alias    = "lab-board"
tags     = ["s3-box-3", "network"]
```

The `--config` flag is checked before `--cluster` in `flash`, because `ESPBREW_CLUSTER` is often set in the environment and an explicit `--config` must win.

### Monitor

```bash
./espbrew monitor                 # Auto-detect device
./espbrew monitor -p /dev/ttyUSB0 # Specific port
./espbrew monitor --reset         # Reset to capture boot logs
./espbrew monitor --exit-on "ready" # Exit on pattern
```

**Cluster device selection:** When running against a cluster (`--cluster`) without `--port`,
the monitor auto-selects the first available device. You can narrow the selection the same way
`flash` does, most commonly by `alias` so a board resolves to the right physical port:

```bash
# Select the board by its espbrew.toml alias (mirrors flash --filter-alias)
./espbrew --cluster http://leader:8080 monitor --filter-alias esp32-c3-lcdkit

# Other selectors, all shared with `flash`
./espbrew --cluster http://leader:8080 monitor --filter-chip ESP32-S3     # all S3 boards
./espbrew --cluster http://leader:8080 monitor --filter-board ESP32-S3-BOX-3
./espbrew --cluster http://leader:8080 monitor --filter-tag bench
```

When `--port` is given, no filtering is applied and that port is used directly.

### Web Serial Monitor

The web-based serial monitor provides real-time serial output with color support and pattern matching:

```
http://localhost:8080/monitor
```

**Features:**
- Real-time serial output via WebSocket
- **Terminal emulator mode**: Type directly to send keystrokes (Enter, Backspace, Ctrl+C, arrows, etc.)
- ANSI color escape sequence rendering (ESP-IDF colored logs)
- Auto-scroll and pause controls
- Pattern matching for automated testing
- Reset device control
- Log download (plain text, ANSI sequences stripped)
- Baud rate selection (9600 - 921600)
- Device pre-selection via URL (`?device=/dev/ttyUSB0`)

**Monitor Button:** Dashboard device list includes "Monitor" button for quick access to each device.

**Terminal Mode:** Click on terminal output to focus, then type normally. Special keys supported:
- Enter, Backspace, Tab, Escape
- Arrow keys, Home, End, Page Up/Down, Delete, Insert
- Ctrl+A through Ctrl+Z, Ctrl+Space

**WebSocket API:** `ws://host/api/v1/monitor/{port}?baud=115200&reset=1&exit_on=pattern`

Send data: `{type: "data", data: "character"}`

### Erase Flash

```bash
./espbrew erase --all                                          # Erase entire flash (auto-detect device)
./espbrew erase -p /dev/ttyUSB0 --all                          # Erase entire flash on specific port
./espbrew erase --address 0x10000 --size 0x1000                # Erase region (hex)
./espbrew erase --address 65536 --size 4096                    # Erase region (decimal)
```

**Cluster Mode:**

```bash
./espbrew --cluster http://leader:8080 erase --device /dev/ttyUSB0 --all
./espbrew --cluster http://leader:8080 erase --device esp-aa:bb:cc:dd:ee:ff --address 0x10000 --size 0x1000
```

### Read Flash

```bash
./espbrew read-flash app.bin                                    # Read to file (auto-detect device)
./espbrew read-flash -p /dev/ttyUSB0 --address 0x10000 app.bin  # Specific port and address
./espbrew read-flash --size 0x100000 app.bin                     # Read 1MB
./espbrew read-flash --chip esp32s3 app.bin                      # Specify chip type
```

**Cluster Mode:**

```bash
./espbrew --cluster http://leader:8080 read-flash --device /dev/ttyUSB0 --address 0x10000 --size 0x100000 app.bin
```

### Camera

The `cameras` command lists available cameras with platform-specific IDs and backend information:

```bash
./espbrew cameras                                  # List available cameras (local)
./espbrew --cluster http://leader:8080 cameras    # List cameras on cluster node
```

The `capture` command provides camera discovery and image capture functionality:

```bash
./espbrew capture --list                          # List available cameras (local)
./espbrew capture                                 # Capture image with defaults
./espbrew capture --width 1920 --height 1080 --quality 90
./espbrew capture my-photo.jpg                    # Save to specific file
```

**Cluster Mode:**

Camera operations can be performed remotely via cluster:

```bash
./espbrew --cluster http://leader:8080 capture --list
./espbrew --cluster http://leader:8080 capture test.jpg
```

**Cluster Capture Features:**
- List cameras connected to cluster nodes
- Capture images from remote cameras
- Automatic download of captured files to local system
- Environment variable support via ESPBREW_CLUSTER

**Camera Selection:**
- `--camera-id`: Specify camera by ID (auto-selects first available if omitted)
- `--width/--height`: Set capture resolution (default: 1280x720)
- `--format`: Output format (default: jpg)
- `--quality`: JPEG quality 1-100 (default: 85)

### Snap

The `snap` command combines flashing, serial monitoring, and camera capture into a single streamlined operation:

```bash
./espbrew snap                                          # Auto-detect device and firmware
./espbrew snap --device esp-aa:bb:cc:dd:ee:ff          # Use device from inventory
./espbrew snap --duration 5                            # Monitor for 5 seconds
./espbrew snap --skip-flash                             # Monitor and capture only
./espbrew snap --no-capture                             # Flash and monitor only
./espbrew snap --cluster http://leader:8080             # Remote snap via cluster
```

**Snap Features:**
- Auto-detects devices and firmware from project directory
- Default 10-second monitoring duration for quick verification
- Hash-based flash optimization skips unchanged regions
- Monitors serial output for boot verification
- Captures camera image for visual confirmation
- Extracts an `esp_lcd_screenshot` framebuffer dump from the serial log into a PNG (`framebuffer-<snap_id>.png`); the dump lines never reach the log and monitoring stops once the frame is complete (disable with `--no-framebuffer`)
- Works in local and cluster modes
- Automatic client timeout calculation based on duration

See [Snap Documentation](docs/snap.md) for complete details.

### Captures Management

```bash
./espbrew captures list                                    # List all captured images
./espbrew captures delete "2026-05-27/*.jpg"              # Delete by pattern
./espbrew captures delete --all                           # Delete all (with confirmation)
./espbrew captures delete --older-than 7d                 # Delete captures older than 7 days
./espbrew captures delete --yes "2026-05-27/*"            # Delete without confirmation
```

### Cluster

```bash
./espbrew cluster --role leader --port 8080                             # Start leader
./espbrew cluster --role peer --leader IP:8080 --node-id "station-1"    # Start named peer
./espbrew --cluster http://IP:8080 flash firmware.bin                   # Remote flash
./espbrew --cluster http://IP:8080 monitor                              # Remote monitor
./espbrew --cluster http://IP:8080 capture                             # Remote camera capture
./espbrew --cluster http://IP:8080 capture test.jpg                      # Capture and download
./espbrew --cluster http://IP:8080 read-flash --device /dev/ttyUSB0 --address 0x10000 --size 0x100000 app.bin  # Remote read flash
```

### Device Management

Device records persist in the embedded database and survive cluster restart. Stable identity is additionally described by an `espbrew.toml` mapping on the leader; see [Device Configuration](#device-configuration). Use the web dashboard to manage devices, or the CLI:

```bash
open http://localhost:8080    # Access dashboard
```

**Device Operations via Web UI:**

- **View Details**: Click on any device to view complete information including MAC address, chip type, flash size, PSRAM, board model, and custom tags
- **Edit Device**: Update chip type, board model, description, aliases, and tags
- **Delete Device**: Remove incorrect device registrations from inventory
- **Manual Addition**: Add devices that cannot be auto-detected

**Device Identification:**

Devices are identified by MAC address when available. The system maintains:
- `device_id`: Unique identifier (ESP-<MAC> format)
- `mac_address`: Hardware MAC address
- `chip_type`: Detected or specified chip variant
- `last_path`: Most recent connection path
- `first_seen` / `last_seen`: Connection timestamps
- `aliases`: Custom names for device identification
- `tags`: User-defined labels for organization

**Device Lookup:**

Devices can be looked up by:
- Device ID (ESP-<MAC>)
- MAC address
- Alias
- Connection path (/dev/ttyUSB0, etc.)

**Device Protection (Read-Only Flash Mode):**

Production devices can be protected from flash operations while remaining accessible for serial monitoring. This prevents accidental firmware overwrites on critical devices.

- **Protection Scope**: Flash and erase operations are blocked
- **Allowed Operations**: Serial monitoring, read operations, device information viewing
- **Persistence**: Protected state survives cluster restarts and device reconnections
- **Management**: Protect/unprotect devices via web dashboard with optional reason tracking
- **Visual Indicators**: Protected devices display "READ-ONLY" badge in device list
- **Use Cases**:
  - Production devices that must retain their firmware
  - Shared workstations where accidental flashing must be prevented
  - Reference devices used for monitoring and testing only

**Device Persistence and Rediscovery:**

Device information persists across cluster restarts and device reconnections. When a device is unplugged and reconnected:

1. **Initial Discovery**: A probe captures the MAC address and chip information and stores it in the embedded database. For stable, probe-free identity prefer the explicit [Device Configuration](#device-configuration) mapping instead — the leader can stamp identity onto the record the moment its port connects, without waiting for a probe.
2. **Unplug Handling**: Device removed from in-memory state, but record remains in database with `last_path` tracking the connection path
3. **Reconnection**: Same device on same path automatically restores identity from persistence:
   - Device ID, MAC address, chip type restored from database
   - No duplicate records created
   - Disabled state preserved
   - Aliases and tags retained
4. **Path Changes**: If device moves to different port (e.g., /dev/ttyUSB0 → /dev/ttyUSB1), treated as new connection until probed

This behavior ensures stable device identity across reconnections, useful for:
- Fixed deployments where devices always use same USB port
- Development boards repeatedly connected/disconnected
- Maintaining aliases and tags across sessions

### Device Configuration

Device identity is driven by an `espbrew.toml` file rather than automatic probing. The leader loads the mapping on startup, stamps each configured device onto cluster state when its port is present, and writes new mappings there on `device add`/`device discover --save`. This keeps identity explicit and reviewable, instead of relying solely on the embedded database.

The file is auto-detected in the leader's working directory as `espbrew.toml`, or set explicitly with `--config <path>`. A fully commented example of every supported field — `by-id` port paths, power-managed devices, camera bounding boxes, network endpoints — lives in [espbrew-example.toml](../espbrew-example.toml) at the repository root.

```toml
[[devices]]
path = "/dev/serial/by-id/usb-Espressif_USB_JTAG_serial_debug_unit_30:30:F9:5A:A3:A0-if00"
id   = "esp-30:30:f9:5a:a3:a0"
alias = "lab-1"
chip  = "ESP32-S3"
description = "Front bench station"
```

**Fields:**

| Field | Required | Description |
|-------|----------|-------------|
| `path` | yes | Device path (stable by-id on Linux, `/dev/ttyACM0`, or a COM port) |
| `id` | no | Device ID; defaults to the MAC-derived ID `esp-<MAC>` after a probe |
| `alias` | no | Human-readable alias (also usable as a lookup match) |
| `chip` | no | Chip type (e.g. `ESP32-S3`) stamped onto the record |
| `description` | no | Free-text description |

**Startup behavior:** On start, the leader reports each configured device as present or absent (via `os.Stat` on the path). Absent ports are not probed or resurrected from hidden persistence; the device is registered automatically the moment it connects.

**Relationship to the dashboard:** The `device add`, `device remove`, and `device discover --save` commands update `espbrew.toml`. Manual edits through the web dashboard still write to the embedded database; prefer the CLI (or the `discover`/`config`/`remove` API endpoints) when you want the change reflected in `espbrew.toml`.

