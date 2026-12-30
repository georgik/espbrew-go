## Development

```bash
# Initialize submodules (required for build)
git submodule update --init --recursive

# Update submodules to latest versions
git submodule update --remote

# Format code
gofmt -w .

# Run linter
go vet ./...

# Run tests
go test ./...

# Run tests with coverage
go test -cover ./...

# Build all
go build ./...

# Run E2E tests (requires hardware)
make e2e

# Run E2E tests in short mode (skip flash)
make e2e-short
```

### Linting

The project uses [golangci-lint](https://golangci-lint.run/) for code quality checks. CI runs linter automatically on all pull requests.

**Install golangci-lint:**
```bash
# Via install script (recommended)
curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b $(go env GOPATH)/bin

# Or via package manager
go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest
```

**Run linter locally:**
```bash
# Basic run
golangci-lint run

# Run with specific config
golangci-lint run --config .golangci.yml

# Run only specific linters
golangci-lint run --disable-all --enable errcheck,govet

# Fix issues automatically
golangci-lint run --fix
```

**Common Issues and Fixes:**

1. **errcheck (unchecked error returns)**
   ```go
   // Bad: defer port.Close()
   // Good:
   defer func() { _ = port.Close() }()
   
   // Bad: _ = fmt.Scanf(...)
   // Good (scanf returns 2 values):
   _, _ = fmt.Scanf(...)
   
   // Bad: conn.WriteMessage(...)
   // Good:
   _ = conn.WriteMessage(...)
   ```

2. **govet (structural issues)**
   ```go
   // Bad: if v.Kind() == reflect.Ptr
   // Good (inline constant):
   const ptrKind = reflect.Ptr
   if v.Kind() == ptrKind
   ```

3. **ineffassign (ineffectual assignments)**
   ```go
   // Bad: assignment before return
   if oldState != nil {
       term.Restore(int(os.Stdin.Fd()), oldState)
       oldState = nil  // Useless, function returns
   }
   return nil
   
   // Good: remove useless assignment
   if oldState != nil {
       term.Restore(int(os.Stdin.Fd()), oldState)
   }
   return nil
   ```

**CI Configuration:** `.github/workflows/ci.yml` runs linter with latest version.

### End-to-End Tests

E2E tests validate the complete snap workflow against a real cluster server with actual hardware:

```bash
# Via Makefile (recommended)
make e2e              # Full E2E test with flash
make e2e-short        # Skip flash, faster testing

# Via go test
go test -tags=e2e -v -run TestE2E_SnapWithCluster ./cmd/espbrew
go test -tags=e2e -short -v ./cmd/espbrew
```

**Prerequisites:**
- ESP32-S3-Box-3 device connected via USB
- Project firmware built (from test project or your own)
- Device available at `/dev/ttyACM0` or `/dev/ttyUSB0`

**Test Coverage:**
- Server startup with dev mode enabled
- Health check endpoint validation
- Device discovery and selection
- Snap with skip-flash (5s duration)
- Optional snap with flash (full workflow)
- Response validation (snap_id, status, duration)
- Server shutdown via API

**Test Project:** Resolved from the `EB_E2E_PROJECT_DIR` environment variable (see `e2eProjectDir` in `cmd/espbrew/snap_e2e_test.go`). The project lives in a sibling example repo and is only present on the developer's machine; leave it unset to skip the E2E test, or point it at any built esp32-s3-box-3 project directory.

### Stub Loaders

ESP stub loaders are tracked via git submodule from esp-rs/espflash repository. The stubs enable advanced flashing features (MD5 verification, compressed flashing, region erase).

**Update stubs from upstream:**
```bash
# Checkout specific version in submodule
cd vendor/espflash && git checkout v3.1.0 && cd ../..

# Copy stubs to local directory
go run tools/update-stubs.go
```

**Stub location:** `internal/espflash/stubs/` (embedded in binary via go:embed)

### Test Data

**No binary fixtures live in version control.** Tests that need ELF/image inputs
build them in code or gate them behind an environment variable, so the suite is
machine-independent and CI never depends on committed binaries.

- **Synthetic in-code fixtures.** `internal/flash/testutil.SyntheticELF` renders
  minimal ELF32-LE files (sections + optional symbol table) from Go structs, so
  the TinyGo image converter and chip-detection tests assert exact byte layouts
  without any fixture file. See `internal/flash/tinygo_test.go`.
- **Env-gated ground-truth tests.** Tests that compare against real toolchain or
  hardware output skip unless an env var points at the input:

  | Env var | Enables | Needs |
  | --- | --- | --- |
  | `ESPBREW_TEST_ELF` | flash-conversion / ELF-structure tests (`internal/flash`) | a real ESP32-S3 ELF |
  | `EB_PROBE_ELF` | the convert size-probe test | a real ESP32 ELF |
  | `ESPBREW_TINYGO_GROUNDTRUTH=1` | the TinyGo ground-truth test (builds a blinky in a temp dir and byte-compares `ConvertELFToTinyGoImage` against `tinygo build -o out.bin`) | the `tinygo` toolchain on `PATH` |

  Each test skips gracefully when its env var is unset or the input is missing, so
  a plain `go test ./...` passes on any machine. To run the gated tests locally:

  ```bash
  export ESPBREW_TEST_ELF="/path/to/your/esp32s3-binary"
  export ESPBREW_TINYGO_GROUNDTRUTH=1   # optional; needs tinygo on PATH
  go test ./internal/flash/... -v
  ```

