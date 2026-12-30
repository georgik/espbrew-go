# ESPBrew

A cluster flashing tool for ESP32, written in Go. Flash and monitor boards
attached to your own machine, or to any node of a cluster — one CLI, one job
queue, one web dashboard.

- Runs on Windows, Linux, and macOS
- Flashes ESP-IDF, TinyGo, and Rust (esp-hal) projects with a single command:
  project type, build directory, and flash offsets are auto-detected
- [Live WASM demo](https://georgik.github.io/espbrew-go/?demo=true) — try the
  dashboard with mock data, no installation needed

## Quick Start

### Build

```bash
git clone https://github.com/georgik/espbrew-go.git
cd espbrew-go
git submodule update --init --recursive   # ESP stub loaders
go build -o espbrew ./cmd/espbrew         # Windows: espbrew.exe
```

### Flash a board attached to this machine

Plug in a board, build its firmware, and from the project directory run:

```bash
cd /path/to/your/esp-idf-project
idf.py build
espbrew flash
```

No arguments needed. espbrew detects the project (ESP-IDF, TinyGo, Rust
no_std), reads `flash_args` from the build directory, and flashes the
bootloader, partition table, and app at their real offsets. Use
`espbrew flash --dry-run` to print the resolved plan without writing anything.

### Flash through a cluster

Start a node on the machine the boards are attached to:

```bash
espbrew cluster --role standalone --port 8080
```

Flash from anywhere else on the network:

```bash
espbrew --cluster http://<node>:8080 flash firmware.bin
```

Set `ESPBREW_CLUSTER` once and every command routes through that node by
default; `espbrew flash --local` forces local flashing. The dashboard is at
`http://<node>:8080`.

## Configuration

Device identity — port to id, chip, alias, tags, camera crop, USB hub power
control — is declared in `espbrew.toml`. A fully commented example of every
field is [espbrew-example.toml](espbrew-example.toml).

## What else it can do

- Live serial monitoring (local or through the cluster), boot-log capture,
  exit-on-pattern matching
- `snap`: flash, monitor, and capture a camera frame in one step
- Camera discovery and capture — USB cameras, or boards with an onboard camera
- Wokwi simulator backends: flash, monitor, and snap without hardware
  ([simulator.md](docs/simulator.md))
- Client mode: drive a board reachable over HTTP directly from `espbrew.toml`
  ([cli-commands.md](docs/cli-commands.md))
- Pre-flash image validation: corrupt ESP-IDF-format artifacts (bad checksum)
  are rejected before upload instead of flashing "successfully" into a
  boot-loop — `--verify-images=error|warn|off`
  ([cli-commands.md](docs/cli-commands.md#pre-flash-image-validation))
- Agent- and CI-friendly progress output: an adaptive `--progress` mode renders
  the animated bar on a terminal and clean one-line-per-state output (or JSON
  events) through a pipe, in CI, or for AI agents — no log-flooding redraws
  ([cli-commands.md](docs/cli-commands.md#progress-output))
- Container image on GHCR ([container.md](docs/container.md))

## macOS build note

The build uses cgo (camera support) and needs Apple's clang with the macOS SDK
headers. If a bundled toolchain shadows `/usr/bin/clang` on your `PATH`, the
build fails with `'stdlib.h' file not found`. Fix your `PATH`, or build with:

```bash
CC=/usr/bin/clang go build -o espbrew ./cmd/espbrew
```

## Documentation

| File | Description |
|------|-------------|
| [installation.md](docs/installation.md) | Build, install, environment variables |
| [cli-commands.md](docs/cli-commands.md) | Full CLI reference |
| [cluster.md](docs/cluster.md) | Multi-node cluster setup and remote operations |
| [hardware-support.md](docs/hardware-support.md) | Chips, file types, project detection, bootloader management |
| [platform-support.md](docs/platform-support.md) | Windows/Linux specifics: COM ports, stable paths, permissions |
| [container.md](docs/container.md) | Container image, device mounting, host permissions |
| [simulator.md](docs/simulator.md) | Wokwi backends for testing without hardware |
| [web-interface.md](docs/web-interface.md) | WASM dashboard and web serial monitor |
| [camera-support.md](docs/camera-support.md) | Camera discovery, capture, image mapping |
| [snap.md](docs/snap.md) | Flash + monitor + capture workflow |
| [power-control.md](docs/power-control.md) | USB hub power control |
| [api.md](docs/api.md) | REST and WebSocket API reference |
| [development.md](docs/development.md) | Building, linting, testing |

Additional references:
[image-mapping.md](docs/image-mapping.md),
[hash-based-flash.md](docs/hash-based-flash.md),
[flashing-implementation.md](docs/flashing-implementation.md),
[error-handling.md](docs/error-handling.md),
[ci-setup.md](docs/ci-setup.md),
[camera-controls.md](docs/camera-controls.md),
[camera-identification.md](docs/camera-identification.md).

## License

MIT