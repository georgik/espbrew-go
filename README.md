# ESPBrew Cluster

ESP32 cluster flashing tool written in Go. Manages multiple ESP32 devices across multiple machines with web-based dashboard and CLI tools.

## Demo

Try ESPBrew in your browser without installation:

**[Live Demo](https://georgik.github.io/espbrew-go/?demo=true)** - WebAssembly interface running in demo mode

The demo showcases the full WASM UI with mock data for devices, cameras, captures, and serial monitoring.

## Features

ESPBrew is a cluster flashing tool for ESP32. A leader node runs a web dashboard and a job queue; peer nodes report the devices attached to their machines; and the CLI flashes and monitors from anywhere on the network. It runs on Windows, Linux, and macOS.

**Cluster flashing.** Run a single standalone node, or a leader with peers spread across machines. Devices from every node feed one job queue, so you flash to a device without tracking which machine it is on. Node discovery is automatic over mDNS, progress streams in real time over WebSocket, and serial ports are locked so two jobs never collide.

**Flexible flashing.** Flash a single image or a full multi-image (bootloader + partitions + app) in one command. ESP-IDF, TinyGo, and Rust no_std projects are auto-detected and their flash paths filled in; `flash_args` is read straight from an ESP-IDF build directory. Chip-aware offsets handle the rest, and the flasher tolerates a busy port — it retries the brief window when the boot-log probe or a USB re-enumeration holds the node — so a flash is never blocked by that overlap.

**Client mode.** A board that speaks the espbrew API over the network — for example a standalone S31 flasher node hosting a target — can be described in `espbrew.toml` and driven directly by the CLI, without that board being registered on a cluster leader. See [cli-commands.md](docs/cli-commands.md).

**Device management.** Device identity is defined explicitly in an `espbrew.toml` mapping (path to `device_id`, chip, alias, and description) rather than left to automatic probing, so a board is never probed behind a flash job and a busy port never stalls flashing. A fully commented example of every `espbrew.toml` field is [espbrew-example.toml](espbrew-example.toml). On-device USB serial is still discovered, but auto-probe stays off; instead an on-demand, non-blocking discovery pass (`device discover`, the `discover` endpoint) identifies unconfigured ports within a fixed timeout, records the ones you choose, and turns itself off again. Records persist across restarts and can be viewed, edited, aliased, tagged, or deleted from the CLI or dashboard. A device can be administratively disabled, or marked read-only (protected) so it can still be monitored.

**Monitoring and cameras.** Live serial monitoring works locally or over the cluster, with exit-on-pattern matching and boot-log capture. Connected cameras are discoverable and capturable, and the `snap` command flashes, monitors serial, and captures a camera frame in a single step. A board fixed under a camera can have its view cropped to just the board via an `espbrew.toml` bounding box, so `snap` returns the board image instead of the full frame. `snap` also watches the serial log for the [`esp_lcd_screenshot`](https://components.espressif.com/components/espressif/esp_lcd_screenshot) framebuffer protocol (emitted by the Rust [`embedded-screenshot`](https://crates.io/crates/embedded-screenshot) crate): the dump is extracted into a PNG without storing the bulky base64 lines, and monitoring stops as soon as the frame is complete. Native USB-hub power control cycles ports for cold-boot resets.

**Web dashboard and simulation.** The WASM dashboard shows real-time device and job status and manages devices, with a browser-only demo mode. Wokwi simulator backends let you flash, monitor, and snap against virtual devices with no hardware attached.

## Quick Start

```bash
# Clone repository
git clone https://github.com/georgik/espbrew-go.git
cd espbrew-go

# Initialize submodules (contains ESP stub loaders)
git submodule update --init --recursive

# Build
go build -o espbrew ./cmd/espbrew

# Windows users: add .exe extension
go build -o espbrew.exe ./cmd/espbrew

# Flash a project you are standing in — no arguments, no cluster, no flags.
# espbrew recognises the project (ESP-IDF, TinyGo, Rust no_std), finds the
# build directory, reads flash_args, and fills in the bootloader, partition
# table, and app with their offsets. With a board plugged into this machine,
# that is the whole workflow.
cd /path/to/your/esp-idf-project
idf.py build
./espbrew flash

# Start standalone cluster (single machine with devices)
./espbrew cluster --role standalone --port 8080
# On Windows:
./espbrew.exe cluster --role standalone --port 8080

# In another terminal - flash firmware
./espbrew flash firmware.bin
# On Windows:
./espbrew.exe flash firmware.bin

# Or access the dashboard
# Linux/macOS: open http://localhost:8080
# Windows: Navigate to http://localhost:8080 in your browser
```

### macOS: cgo and C compiler on PATH

The server uses cgo (via `pion/mediadevices` for the camera feature), so building on macOS requires a working C toolchain with the macOS SDK headers. Go resolves its C compiler (`clang`) from `PATH`. If another tool shadows Apple's `/usr/bin/clang`, the build fails with errors like:

```
# runtime/cgo
fatal error: 'stdlib.h' file not found
```

This commonly happens when [Swiftly](https://swiftly.dev) (or any bundled compiler) is installed and its `bin` directory appears before `/usr/bin` in `PATH`. Its clang lacks the macOS SDK headers. Fix by ensuring Apple's clang is used:

```bash
command -v clang   # should print /usr/bin/clang, not ~/.swiftly/bin/clang
```

If it points elsewhere, either remove that toolchain from `PATH` (check `.zshrc`/`.zprofile`) or override the compiler for a single build:

```bash
CC=/usr/bin/clang go build -o espbrew ./cmd/espbrew
```

## Container Image

A ready-to-use container image is published to the GitHub Container Registry. It
bundles the pre-built release binary and runs espbrew in cluster leader mode,
exposing port 8080. Without a device the image default (root) is fine, but to
mount a serial device you must run the container as your **host user** via
`--userns=keep-id` — see below.

```bash
# Bare cluster only — no hardware attached inside the container:
podman run --rm -p 8080:8080 ghcr.io/georgik/espbrew-go:latest
docker run --rm -p 8080:8080 ghcr.io/georgik/espbrew-go:latest
```

### Running with a serial device attached

To let espbrew see and flash an ESP32 connected to your host, run the container as
your host user via `--userns=keep-id` and mount the device node. This is the same
recipe `orchestrion shell` produces:

```bash
# Linux — device node is usually /dev/ttyACM0 (USB CDC) or /dev/ttyUSB0 (FTDI/CH340/CP210x)
# NOTE: `-e HOME=/tmp` is required under keep-id (see the "State directory" note
# below) until the image is rebuilt with a writable state dir.
podman run --rm -p 8081:8080 --userns=keep-id --group-add=keep-groups --device=/dev/ttyACM0:rwm -e HOME=/tmp ghcr.io/georgik/espbrew-go:latest
docker run --rm -p 8081:8080 --userns=keep-id --group-add=keep-groups --device=/dev/ttyACM0:rwm -e HOME=/tmp ghcr.io/georgik/espbrew-go:latest
```

- `--userns=keep-id` runs the container as your current host user so file
  ownership is preserved. Do **not** hard-code `--user=1000:1000` unless your
  uid/gid are exactly 1000; `keep-id` maps to whatever your user actually is.
- `--group-add=keep-groups` carries your host user's supplementary groups
  (harmless and recommended, but see the critical note below).
- `--device=/dev/ttyACM0:rwm` injects the node at the same path inside the
  container; `:rwm` grants read/write/mmap for flashing.

**Host prerequisite — the device must be world-accessible.** Because the
container runs in a rootless user namespace, the host `dialout` group cannot be
represented inside it, so the node is remapped to `nobody:nogroup` and its group
permission bits are **not** honoured. `--group-add=keep-groups` alone does **not**
let espbrew open the device. On Linux you must make the node world-readable /
writable (`0666`) with a small `udev` rule (for example
`SUBSYSTEM=="tty", MODE="0666"`). See
[container.md](docs/container.md) for the exact rule and why.

**The board must be in its normal operational state (not rebooting) when the container
starts.** `--device` snapshots the host node's permission bits **once, at container start**
into a separate inode, so if the ESP32 is rebooting / re-enumerating over USB at that moment
the container can inherit a `mode 000` or missing node and espbrew gets "Permission denied" —
even with a `0666` node on the host and correct keep-id / `udev` setup. This is
intermittent and timing-dependent. Fix the board (flash stable firmware / check the USB
connection), or restart the container until the node is `0666`. See
[container.md](docs/container.md).

For diagnostics you can run an interactive `/bin/sh` shell instead of espbrew —
add `-it --entrypoint /bin/sh` to the command above.

For full details, the host `udev` prerequisite, verification, and troubleshooting,
see [container.md](docs/container.md).

See [docs/ci-setup.md](docs/ci-setup.md) for details on how the image is built
and published (including the manual workflow trigger).

## Camera capture and device cropping

ESPBrew can capture images from a USB camera attached to a cluster node and, for a
board fixed under that camera, automatically crop the capture to just the board.
This is the workflow used by a fixed test rig: one overhead camera watches several
boards, and each board's `espbrew.toml` entry maps it to the sub-image that frames
it.

### Local capture

```bash
espbrew cameras                       # list available cameras (id, name, backend)
espbrew capture                       # capture with defaults (1280x720, JPEG 85%)
espbrew capture --camera-id <ID>      # specific camera
espbrew capture out.jpg               # custom output path
```

- **macOS** uses AVFoundation (built in). **Linux** uses V4L2 for discovery and
  [`fswebcam`](https://pyv4l.readthedocs.io/) for capture — install it
  (`sudo apt install fswebcam`). **Windows** DirectShow is planned.
- Captures are written to `~/.espbrew/captures/YYYY-MM-DD/` with a `metadata.json`.

### Board capture (a board that *is* the camera)

A board that speaks the espbrew camera API over HTTP — e.g. an ESP32-S3 board
with an onboard DVP camera served by its own camera component — is captured
directly, with no USB camera or cluster leader in between:

```bash
espbrew cameras --board http://<board-ip>          # list the board's cameras
espbrew capture --board http://<board-ip> out.jpg  # capture a single JPEG
```

Such a board exposes exactly one (auto-associated) camera, so there is nothing to
select. The board returns the JPEG base64-encoded inside the JSON payload; the CLI
decodes it and writes the file. See `docs/camera-support.md` for detail.

### Cropping a board via `espbrew.toml`

For a board sitting under a fixed camera, declare the camera and a normalized
bounding box in `espbrew.toml`. On startup the leader persists this mapping, and
`snap` crops the frame to it automatically — no UI calibration needed.

```toml
[[devices]]
path  = "/dev/serial/by-id/usb-…-if00"
id    = "esp-30:30:F9:5A:8F:D4-if00"   # identity the crop mapping is keyed on
alias = "esp32-s3-box-3"
chip  = "ESP32-S3"

camera = "cam-usb-046d_Brio_100_2437APG0Y788"   # from `espbrew cameras`
[devices.camera_box]
x      = 0.3671875      # top-left corner, fraction of image width/height
y      = 0.26634114583333335
width  = 0.2453125      # 0.0–1.0, resolution-independent
height = 0.2375
```

Then:

```bash
espbrew snap --cluster http://leader:8080 --filter-alias esp32-s3-box-3
```

The crop is keyed on the device `id` and the camera, so the `id` here must match
the identity the leader assigns to the board (the same `id` the CLI resolves from
`--filter-alias`). For a 640×480 camera, the box above yields a 157×114 JPEG
cropped to the board instead of the full 640×480 frame.

To find the region, draw a box around the board in the dashboard's bounding-box
editor (or with `espbrew mapping set`) — it reports the normalized `x, y, width,
height`. Full details and the REST API are in [docs/camera-support.md](docs/camera-support.md)
and [docs/image-mapping.md](docs/image-mapping.md).

It's possible to specify leader by environment variable:

```bash
export ESPBREW_CLUSTER="http://leader:8080"
espbrew snap --filter-alias esp32-s3-box-3
```

### Cameras on a k3s node

To capture a camera from a pod, the node must advertise the camera resource and
the pod must request it — a plain `/dev` mount makes the node visible but does not
grant `open()`. See [deploy/README.md](deploy/README.md) for the k3s device-plugin
setup, or [docs/container.md](docs/container.md) for the bare-container case.

### Client mode: flash a board over the network

Normally espbrew drives a target through a cluster node (see [cluster.md](docs/cluster.md)). A board that speaks the espbrew API over the network — for example a standalone S31 flasher node hosting a target — can also be described in `espbrew.toml` and driven directly by the CLI, without that board being registered on a cluster leader.

```toml
[[devices]]
endpoint = "http://<board-ip>"
chip     = "ESP32-S3"
board_model = "ESP32-S3-BOX-3"
alias    = "lab-board"
tags     = ["s3-box-3", "network"]
```

```bash
espbrew devices --config espbrew.toml --filter-tag s3-box-3   # list network devices
espbrew flash  --config espbrew.toml --filter-tag s3-box-3 firmware.bin
```

- `--config` selects the network devices from espbrew.toml that match the filter (`--filter-*`). A device is a network device when it has an `endpoint` (`http://` / `https://`), or its `path` is itself an http(s) URL.
- Each device's `endpoint` becomes the cluster URL, so the shared remote-flash path (project autodetect, client-side ELF conversion, device selection, progress streaming) runs unchanged against the board.
- `espbrew devices --config` is read-only: it reports what the config says is reachable, but does not contact the board.
- The `--config` flag is checked before `--cluster` in `flash`, because `ESPBREW_CLUSTER` is often set in the environment and an explicit `--config` must win.

See [docs/cli-commands.md](docs/cli-commands.md) for the full command reference.

## Documentation

Detailed documentation lives in the [docs/](docs) directory.

| File | Description |
|------|-------------|
| [installation.md](docs/installation.md) | Build and install espbrew, configure environment variables |
| [platform-support.md](docs/platform-support.md) | Windows and Linux specifics: COM ports, stable device paths, permissions, USB hub power control |
| [container.md](docs/container.md) | Running the image: device mounting (`--device …:rwm`), host permissions, verification |
| [simulator.md](docs/simulator.md) | Simulator backends for testing without physical hardware |
| [web-interface.md](docs/web-interface.md) | WASM dashboard, web serial monitor, technical details |
| [cli-commands.md](docs/cli-commands.md) | Reference for all CLI commands |
| [hardware-support.md](docs/hardware-support.md) | Supported chips, file type detection, project detection, ESP-IDF integration, bootloader management |
| [camera-support.md](docs/camera-support.md) | Camera discovery, capture, and image mapping |
| [development.md](docs/development.md) | Building, linting, testing, and end-to-end tests |

Additional reference documents:

- [cluster.md](docs/cluster.md) - Multi-node cluster setup and remote operations
- [snap.md](docs/snap.md) - Flash, monitor, and capture workflow
- [api.md](docs/api.md) - REST and WebSocket API reference
- [power-control.md](docs/power-control.md) - USB hub power control details
- [image-mapping.md](docs/image-mapping.md) - Device-to-camera mapping

## Project Structure

```
esp-ci-cluster/
├── cmd/
│   └── espbrew/           # CLI tool (flash, monitor, devices, cluster)
├── internal/
│   ├── boardcam/          # HTTP client for a board that speaks the espbrew camera API
│   ├── camera/            # Camera discovery and capture
│   ├── chips/             # Common chip type definitions
│   ├── cluster/           # Leader/peer, job queue, mDNS
│   ├── device/            # Device discovery, serial scanning
│   ├── flash/             # Flash operations, ELF parsing
│   │   ├── bootloaders/   # Bootloader cache manager
│   │   └── espfmt/        # ESP-IDF image format builder
│   ├── http/              # HTTP API, WebSocket, dashboard
│   ├── monitor/           # Serial stream multiplexing
│   ├── project/           # Project detection (ESP-IDF, Rust ESP)
│   ├── dashboard/         # Embedded dashboard files
│   └── config/            # Configuration management
├── pkg/protocol/          # Cluster message types
├── docs/                  # Documentation
└── go.mod
```

## License

MIT
