package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/georgik/espbrew-go/internal/backend/wokwi"
	"github.com/georgik/espbrew-go/internal/camera"
	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/config"
	"github.com/georgik/espbrew-go/internal/device"
	"github.com/georgik/espbrew-go/internal/devicesleep"
	"github.com/georgik/espbrew-go/internal/flashhash"
	"github.com/georgik/espbrew-go/internal/inventory"
	"github.com/georgik/espbrew-go/internal/inventory/rom"
	"github.com/georgik/espbrew-go/internal/persistence"
	"github.com/georgik/espbrew-go/pkg/protocol"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

// LeaderNode coordinates the cluster, discovers local devices, and aggregates state from peers.
type LeaderNode struct {
	id        string
	config    *LeaderConfig
	state     *ClusterState
	queue     *JobQueue
	executor  *JobExecutor
	devices   *DeviceRegistry
	store     *persistence.Store
	mu        sync.RWMutex
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	mdns      *mDNSService
	watcher   *device.Watcher
	sleeper   *devicesleep.Manager   // powers idle power-managed boards off; nil if none
	powerCtrl devicesleep.Controller // injected power controller (tests); nil => real hub
	// wokwiSessions runs and reuses APIMonitor instances for Wokwi devices so
	// that `flash` starts the simulation and `monitor` attaches to it.
	wokwiSessions *wokwi.SessionManager
	mode          protocol.OperationMode
	modeTimer     *time.Timer
	modeCancel    context.CancelFunc
	staticPeers   *StaticPeerRegistry

	// deviceConfigs is the working copy of the espbrew.toml mapping. It is the
	// explicit source of truth for device identity (auto-discovery stays off);
	// it is only mutated by AddDevice/RemoveDevice, never by the watcher.
	deviceConfigs []config.DeviceConfig
	// configPath is the espbrew.toml file the mapping is loaded from / written to.
	configPath string
}

type LeaderConfig struct {
	HeartbeatInterval  time.Duration
	NodeTimeout        time.Duration
	HTTPPort           int
	DisablemDNS        bool                      // For testing
	DisableWatcher     bool                      // For testing
	DisableMaintenance bool                      // For testing - skips maintenance loop
	DisableVirtual     bool                      // For testing - skips virtual device registration
	DiscoveryDuration  time.Duration             // How long to stay in discovery mode (default 5s)
	StaticPeers        []config.StaticPeerConfig // Static peer configuration
	InitialMode        string                    // Starting mode (default "discovery")
	Devices            []config.DeviceConfig     // Explicit espbrew.toml device mapping
	ConfigPath         string                    // espbrew.toml file (load + write target)
	// PowerMode selects how hub port power is switched: "direct" (default) uses
	// the in-process controller (local sysfs, needs a privileged pod); "remote"
	// (or "external") drives the power by calling the dedicated, privileged
	// hub-power pod over the cluster network, so the leader stays non-privileged.
	PowerMode string
	// PowerRemoteURL is the base URL of the remote hub-power service, used when
	// PowerMode is "remote"/"external". Defaults to the espbrew-hub-power
	// Service when empty.
	PowerRemoteURL string
	// SleepConfig overrides the sleep manager tunables (for tests). Nil =>
	// devicesleep.DefaultConfig().
	SleepConfig *devicesleep.Config
}

func (c *LeaderConfig) DeviceByPath(path string) *config.DeviceConfig {
	for i := range c.Devices {
		if c.Devices[i].Path == path {
			return &c.Devices[i]
		}
	}
	return nil
}

// DeviceConfigsByPath returns every device config registered for a given port,
// in file order. A single physical port can be exposed under several aliases
// (see config.ClusterConfig.DeviceConfigsByPath); each entry's alias is stamped
// onto the device record so the board is addressable by any of them.
func (c *LeaderConfig) DeviceConfigsByPath(path string) []config.DeviceConfig {
	var out []config.DeviceConfig
	for i := range c.Devices {
		if c.Devices[i].Path == path {
			out = append(out, c.Devices[i])
		}
	}
	return out
}

func NewLeaderNode(id string, cfg *LeaderConfig, store *persistence.Store) *LeaderNode {
	initialMode := protocol.ModeDiscovery
	if cfg.InitialMode == "operational" {
		initialMode = protocol.ModeOperational
	}

	deviceConfigs := make([]config.DeviceConfig, len(cfg.Devices))
	copy(deviceConfigs, cfg.Devices)

	l := &LeaderNode{
		id:            id,
		config:        cfg,
		state:         NewClusterState(),
		queue:         NewJobQueue(),
		devices:       NewDeviceRegistry(),
		store:         store,
		mode:          initialMode,
		deviceConfigs: deviceConfigs,
		configPath:    cfg.ConfigPath,
		wokwiSessions: wokwi.NewSessionManager(),
	}

	// Keep the API-facing device status derived from the reservation so every
	// consumer (flash job, monitor session, read-flash) reports a consistent
	// "busy"/"available" state. Without this a reserved device still reported
	// "available" and a concurrent operation could race the open (the
	// "port still busy" read-flash failure).
	l.devices.SetStatusHooks(
		func(path, owner string) { l.setDeviceStatus(path, "busy") },
		func(path, owner string) { l.setDeviceStatus(path, "available") },
	)

	return l
}

// setDeviceStatus stamps the API-facing status onto the live device record. It
// is wired as the DeviceRegistry reserve/release hook so the reservation is the
// single source of truth for whether a board is busy. Safe to call before any
// device is registered (it is a no-op when the path is unknown).
func (l *LeaderNode) setDeviceStatus(path, status string) {
	l.mu.Lock()
	if dev, exists := l.state.Devices[path]; exists {
		dev.Status = status
		l.state.Devices[path] = dev
	}
	l.mu.Unlock()
}

// reserveDeviceForJob claims the reservation for a flash/erase job and returns
// true on success. On failure it completes the job with an error that reports
// which job currently holds the board and for how long, so the client can
// surface "blocked by <owner> for <duration>" instead of a bare
// "device not available". The device status is kept in sync by the reserve hook.
func (l *LeaderNode) reserveDeviceForJob(job *Job) bool {
	if l.devices.Reserve(job.DevicePath, job.ID) {
		return true
	}

	owner, held, locked := l.devices.Info(job.DevicePath)
	msg := fmt.Sprintf("device not available: %s", job.DevicePath)
	if locked {
		msg = fmt.Sprintf("device busy: reserved by %s for %s", owner, held.Round(time.Second))
		// Surface the blocked state so the client can display it (and the
		// blocking owner/duration) instead of a bare "device not available".
		job.mu.Lock()
		job.Phase = PhaseBlocked
		job.mu.Unlock()
	}

	l.queue.Complete(job.ID, fmt.Errorf("%s", msg))
	log.Warn().Str("job_id", job.ID).Str("device", job.DevicePath).
		Str("owner", owner).Dur("held", held).Bool("locked", locked).
		Msg("Device reservation failed")
	return false
}

func (l *LeaderNode) Start(ctx context.Context) error {
	l.ctx, l.cancel = context.WithCancel(ctx)

	log.Info().Str("node_id", l.id).Msg("Starting leader node")

	// Load the espbrew.toml device mapping FIRST. It is authoritative for
	// device identity; persistence only augments it with soft attributes
	// (operator-added aliases, tags, protected/disabled state). Loading it
	// before the watcher starts means the mapping is in place before any
	// device event is processed.
	if len(l.config.Devices) > 0 {
		log.Info().Int("count", len(l.config.Devices)).
			Str("path", l.configPath).
			Msg("Loaded espbrew.toml device mapping (authoritative)")
		for _, d := range l.config.Devices {
			log.Debug().Str("path", d.Path).Str("alias", d.Alias).Str("chip", d.ChipType).
				Msg("Configured device from espbrew.toml")
		}
	} else {
		log.Warn().Msg("No devices configured in espbrew.toml - only auto-detected/unknown ports will appear. If you expected devices here, check that the section is spelled [[devices]] (not [[device]]) — see espbrew-example.toml for the full schema")
	}

	// Set up the power-managed device sleep manager. Boards registered with a
	// USB hub location (config.DeviceConfig.USBLocation) are powered off when
	// idle and powered on before an operation. The controller is a no-op (with
	// ErrNotSupported) on platforms without power-controllable hubs, so this is
	// safe everywhere; it only takes effect where a real hub is present.
	sleepCfg := devicesleep.DefaultConfig()
	if l.config.SleepConfig != nil {
		sleepCfg = *l.config.SleepConfig
	}
	l.sleeper = devicesleep.New(l.sleepController(), sleepCfg)
	numPowerManaged := l.countPowerManagedDevices()
	l.registerPowerManagedDevices()
	if numPowerManaged > 0 {
		// The leader runs the idle sweeper loop itself (not the manager's
		// internal one) so it can update device records when a board is
		// powered down.
		l.wg.Add(1)
		go l.runDeviceSleepLoop()
		log.Info().Int("count", numPowerManaged).Msg("Device sleep manager started")
	}

	// Start mDNS (skip in test mode)
	if !l.config.DisablemDNS {
		l.mdns = NewmDNSService(l.id, "leader", l.config.HTTPPort)
		if err := l.mdns.Start(); err != nil {
			log.Warn().Err(err).Msg("mDNS failed to start")
		}
	}

	// Start device watcher (skip in test mode)
	if !l.config.DisableWatcher {
		l.watcher = device.NewWatcher()
		l.wg.Add(1)
		go l.watchDevices()
	}

	l.wg.Add(1)
	go l.runCleanupLoop()

	l.wg.Add(1)
	go l.runJobDispatcher()

	if !l.config.DisableMaintenance {
		l.wg.Add(1)
		go l.runMaintenanceLoop()
	}

	// Start static peer registry if configured
	if len(l.config.StaticPeers) > 0 {
		l.staticPeers = NewStaticPeerRegistry(l.config.StaticPeers, l)
		if err := l.staticPeers.Start(ctx); err != nil {
			log.Warn().Err(err).Msg("Static peer registry failed to start")
		}
	}

	// Start camera registry (handles discovery and watching)
	camera.GetRegistry().Start()

	// Wait for the initial camera scan to complete before discovering cameras,
	// so discoverCameras() sees freshly-discovered devices. We wait on the
	// registry's completion signal (returning as soon as the scan finishes)
	// rather than a fixed delay, keeping 500ms as a safety timeout so a scan
	// that never completes can't block startup indefinitely.
	if !camera.GetRegistry().WaitForInitialScan(500 * time.Millisecond) {
		log.Warn().Msg("Initial camera scan did not complete within timeout")
	}

	// Discover cameras on startup
	l.discoverCameras()

	// Persist device→camera bounding-box mappings declared in espbrew.toml so
	// 'snap' crops to the configured device without UI calibration. Runs after
	// camera discovery (the mappings key on the discovered camera ID) and is
	// idempotent, so it can be re-run on later device events too.
	l.syncConfiguredCameraMappings()

	// Load persisted devices from store. Persistence only augments the
	// espbrew.toml mapping (soft attributes) - the mapping itself was loaded
	// above, before the watcher started.
	l.loadPersistedDevices()

	// Report espbrew.toml device mapping presence (auto-discovery stays off)
	l.logConfiguredDevices()

	// Register virtual devices
	l.registerVirtualDevices()

	// Mark power-managed boards that are not present in the live USB tree as
	// sleeping (and create records for them) so they can still be addressed by
	// alias and woken on demand. Runs after the watcher has scanned.
	l.reconcilePowerManagedDevices()

	// Initialize operational mode
	l.mu.Lock()
	l.state.Nodes[l.id] = &protocol.NodeInfo{
		ID:       l.id,
		Role:     "leader",
		Mode:     l.mode,
		LastSeen: time.Now(),
	}
	l.mu.Unlock()

	// Start discovery timer if in discovery mode
	if l.mode == protocol.ModeDiscovery {
		duration := l.config.DiscoveryDuration
		if duration == 0 {
			duration = 5 * time.Second // Default 5s
		}
		l.startDiscoveryTimer(duration)
	}

	log.Info().Str("mode", string(l.mode)).Msg("Leader node operational mode set")

	return nil
}

func (l *LeaderNode) Stop() error {
	if l.cancel != nil {
		l.cancel()
	}
	if l.staticPeers != nil {
		l.staticPeers.Stop()
	}
	if l.watcher != nil {
		l.watcher.Close()
	}
	if l.mdns != nil {
		l.mdns.Stop()
	}
	camera.GetRegistry().Stop()
	l.wg.Wait()
	return nil
}

func (l *LeaderNode) State() *ClusterState {
	l.mu.RLock()
	defer l.mu.RUnlock()

	// Return a deep copy to avoid data races
	state := &ClusterState{
		Nodes:   make(map[string]*protocol.NodeInfo),
		Devices: make(map[string]*protocol.DeviceInfo),
		Cameras: make(map[string]*protocol.CameraInfo),
		Jobs:    make(map[string]*protocol.JobInfo),
	}

	// Copy nodes
	for k, v := range l.state.Nodes {
		state.Nodes[k] = v
	}

	// Copy devices
	for k, v := range l.state.Devices {
		state.Devices[k] = v
	}

	// Copy cameras
	for k, v := range l.state.Cameras {
		state.Cameras[k] = v
	}

	// Copy jobs
	for k, v := range l.state.Jobs {
		state.Jobs[k] = v
	}

	return state
}

// DeviceExists checks if a device exists in the cluster state (thread-safe)
func (l *LeaderNode) DeviceExists(path string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	_, exists := l.state.Devices[path]
	return exists
}

// DeviceExistsByID checks if a device with given ID exists (thread-safe)
func (l *LeaderNode) DeviceExistsByID(deviceID string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, dev := range l.state.Devices {
		if dev.DeviceID == deviceID {
			return true
		}
	}
	return false
}

// SetDeviceInState sets or updates a device in the cluster state (thread-safe)
// This is primarily used for testing
func (l *LeaderNode) SetDeviceInState(path string, device *protocol.DeviceInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state.Devices[path] = device
}

// GetDeviceFromState retrieves a device from the cluster state by path (thread-safe)
func (l *LeaderNode) GetDeviceFromState(path string) (*protocol.DeviceInfo, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	dev, exists := l.state.Devices[path]
	return dev, exists
}

// WokwiSessions returns the leader's Wokwi session manager. Flash and monitor
// handlers use it so a Wokwi device runs a single simulation that both commands
// share (flash starts it, monitor attaches to it).
func (l *LeaderNode) WokwiSessions() *wokwi.SessionManager {
	return l.wokwiSessions
}

// IsDeviceDisabledInState checks if a device is disabled (thread-safe)
func (l *LeaderNode) IsDeviceDisabledInState(path string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	dev, exists := l.state.Devices[path]
	if !exists {
		return false
	}
	return dev.Disabled
}

// DeleteDeviceFromState removes a device from the cluster state (thread-safe)
func (l *LeaderNode) DeleteDeviceFromState(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.state.Devices, path)
}

func (l *LeaderNode) ID() string {
	return l.id
}

func (l *LeaderNode) RegisterNode(node *protocol.NodeInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()

	node.LastSeen = time.Now()
	l.state.Nodes[node.ID] = node
	log.Info().Str("node_id", node.ID).Msg("Node registered")

	// Record metrics
	// SetNodeUp(node.ID, node.Role, 1)
	// SetNodeCount(float64(len(l.state.Nodes)))
	// RecordHeartbeatSuccess(node.ID, "receive")
}

func (l *LeaderNode) UnregisterNode(nodeID string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.state.Nodes, nodeID)

	for path, dev := range l.state.Devices {
		if dev.NodeID == nodeID {
			delete(l.state.Devices, path)
		}
	}

	log.Info().Str("node_id", nodeID).Msg("Node unregistered")
}

func (l *LeaderNode) UpdateHeartbeat(nodeID string, payload *protocol.HeartbeatPayload) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if node, exists := l.state.Nodes[nodeID]; exists {
		node.LastSeen = time.Now()
		if payload.HTTPPort > 0 {
			node.Port = payload.HTTPPort
		}
		log.Debug().Str("node_id", nodeID).Time("last_seen", node.LastSeen).
			Msg("Heartbeat received, LastSeen updated")
		// RecordHeartbeatSuccess(nodeID, "receive")
	} else {
		log.Warn().Str("node_id", nodeID).
			Msg("Heartbeat received from unknown node - not registered")
	}

	// Aggregate devices from peer
	if payload.Devices != nil {
		for _, dev := range payload.Devices {
			// Ensure node_id is set correctly
			dev.NodeID = nodeID
			l.state.Devices[dev.Path] = dev

			// Register device in local registry (idempotent)
			l.devices.Register(dev.Path)

			// Process and store flash hash data if present
			if dev.FlashHashes != nil && dev.DeviceID != "" {
				l.processDeviceFlashHashes(dev.DeviceID, dev.FlashHashes)
			}
		}

		// Remove devices from this node that are no longer in heartbeat
		currentPaths := make(map[string]bool)
		for _, dev := range payload.Devices {
			currentPaths[dev.Path] = true
		}

		for path, dev := range l.state.Devices {
			if dev.NodeID == nodeID && !currentPaths[path] {
				delete(l.state.Devices, path)
				log.Info().Str("path", path).Str("node_id", nodeID).
					Msg("Device removed from peer")
			}
		}

		log.Debug().
			Str("node_id", nodeID).
			Int("devices", len(payload.Devices)).
			Msg("Peer devices aggregated")
	}

	// Aggregate cameras from peer
	if payload.Cameras != nil {
		for _, cam := range payload.Cameras {
			// Ensure node_id is set correctly
			cam.NodeID = nodeID
			l.state.Cameras[cam.ID] = cam
		}

		// Remove cameras from this node that are no longer in heartbeat
		currentIDs := make(map[string]bool)
		for _, cam := range payload.Cameras {
			currentIDs[cam.ID] = true
		}

		for id, cam := range l.state.Cameras {
			if cam.NodeID == nodeID && !currentIDs[id] {
				delete(l.state.Cameras, id)
				log.Info().Str("camera_id", id).Str("node_id", nodeID).
					Msg("Camera removed from peer")
			}
		}

		log.Debug().
			Str("node_id", nodeID).
			Int("cameras", len(payload.Cameras)).
			Msg("Peer cameras aggregated")
	}
}

func (l *LeaderNode) RegisterDevice(device *protocol.DeviceInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()

	device.NodeID = l.id

	// Auto-detect backend type from path if not set
	if device.Backend == "" {
		device.Backend = protocol.BackendTypeFromPath(device.Path)
	}

	// Set FirstSeen for truly new devices (not in persistence)
	if device.FirstSeen.IsZero() {
		// Check if device exists in persistence by path
		persisted, err := l.store.GetDeviceByPath(device.Path)
		if err != nil || persisted == nil {
			// New device - set FirstSeen to now
			device.FirstSeen = time.Now()
		}
	}

	// Use DeviceID for virtual devices, Path for physical
	key := device.Path
	if device.Backend == protocol.BackendWokwi || device.Backend == protocol.BackendQEMU {
		key = device.DeviceID
	}

	l.state.Devices[key] = device
	l.devices.Register(key)

	log.Info().
		Str("device_id", device.DeviceID).
		Str("path", device.Path).
		Str("backend", string(device.Backend)).
		Str("key", key).
		Msg("Device registered on leader")
}

// RegisterCamera registers a camera on the leader node
func (l *LeaderNode) RegisterCamera(camera *protocol.CameraInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()

	camera.NodeID = l.id
	l.state.Cameras[camera.ID] = camera
	log.Info().Str("camera_id", camera.ID).Str("name", camera.Name).Str("path", camera.Path).Msg("Camera registered on leader")
}

// GetCameras returns all registered cameras
func (l *LeaderNode) GetCameras() []*protocol.CameraInfo {
	l.mu.RLock()
	defer l.mu.RUnlock()

	cameras := make([]*protocol.CameraInfo, 0, len(l.state.Cameras))
	for _, cam := range l.state.Cameras {
		cameras = append(cameras, cam)
	}
	return cameras
}

func (l *LeaderNode) EnqueueJob(firmwarePath, devicePath string) (*Job, error) {
	return l.EnqueueJobWithOffset(firmwarePath, devicePath, 0)
}

func (l *LeaderNode) EnqueueJobWithOffset(firmwarePath, devicePath string, offset int) (*Job, error) {
	return l.EnqueueJobWithOffsetAndErase(firmwarePath, devicePath, offset, false, "", 0)
}

func (l *LeaderNode) EnqueueJobWithOffsetAndErase(firmwarePath, devicePath string, offset int, erase bool, diagram string, flashBaud int) (*Job, error) {
	// Check operational mode - flashing not allowed in discovery mode
	if l.GetMode() == protocol.ModeDiscovery {
		return nil, fmt.Errorf("flashing not allowed in discovery mode - switch to operational mode first")
	}

	l.mu.RLock()
	dev, exists := l.state.Devices[devicePath]
	l.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("device not found: %s", devicePath)
	}

	if dev.Disabled {
		return nil, fmt.Errorf("device is disabled: %s", devicePath)
	}

	// Wake a sleeping power-managed board before it is used. This powers its
	// hub port on and waits for enumeration; it is a no-op otherwise. For a
	// power-managed board on a controllable hub this first cold-boots it
	// (PowerCycle) so the DTR/RTS bootloader reset lands on a fresh chip.
	l.wakeDeviceForFlash(devicePath)

	job := l.queue.EnqueueFlash(firmwarePath, devicePath, offset, erase, diagram)

	// Apply the client/device-supplied flash baud override up front, before the
	// job is handed to the executor, so there is no window in which the executor
	// could read a stale/zero value. Zero keeps the flasher default (460800).
	if flashBaud > 0 {
		job.FlashBaud = flashBaud
	}

	// Derive the target chip from the device registry so the ELF->image
	// conversion uses the correct chip id and address map. Without this the
	// flasher falls back to ESP32-S3, which produces images other chips reject
	// (e.g. ESP32-C3 boards boot with "Invalid chip id. Expected 5 read 9").
	// The registry is the authoritative source for chip identity, so this
	// matches whatever alias/selector the client used to pick the device.
	persisted, _ := l.store.GetDeviceByPath(devicePath)
	log.Info().Str("device", devicePath).Str("state_chip", dev.ChipType).Str("persisted_chip", func() string {
		if persisted != nil {
			return persisted.ChipType
		}
		return ""
	}()).Msg("Flash job chip resolution")
	if chip, ok := chips.ParseChip(dev.ChipType); ok {
		job.Chip = chip
		log.Debug().Str("device", devicePath).Str("chip", chip.String()).Msg("Flash job chip resolved from device")
	} else if persisted != nil && persisted.ChipType != "" {
		if chip, ok := chips.ParseChip(persisted.ChipType); ok {
			job.Chip = chip
			log.Info().Str("device", devicePath).Str("chip", chip.String()).Msg("Flash job chip resolved from persisted record")
		}
	}

	// Reserve device for this job. The reserve hook keeps the API-facing
	// status in sync, so the manual "busy" stamp below is no longer needed.
	if !l.reserveDeviceForJob(job) {
		return nil, fmt.Errorf("%s", job.Error)
	}

	// Keep the idle sweeper from powering the board off while this job runs.
	if l.sleeper != nil {
		l.sleeper.SetBusy(devicePath, true)
	}

	return job, nil
}

func (l *LeaderNode) EnqueueEraseJob(devicePath string, eraseAll bool, address, size uint32) (*Job, error) {
	// Check operational mode - flashing not allowed in discovery mode
	if l.GetMode() == protocol.ModeDiscovery {
		return nil, fmt.Errorf("flashing not allowed in discovery mode - switch to operational mode first")
	}

	l.mu.RLock()
	dev, exists := l.state.Devices[devicePath]
	l.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("device not found: %s", devicePath)
	}

	if dev.Disabled {
		return nil, fmt.Errorf("device is disabled: %s", devicePath)
	}

	// Wake a sleeping power-managed board before it is used. For a
	// power-managed board on a controllable hub this first cold-boots it
	// (PowerCycle) so the DTR/RTS bootloader reset lands on a fresh chip.
	l.wakeDeviceForFlash(devicePath)

	job := l.queue.EnqueueErase(devicePath, eraseAll, address, size)

	// Reserve device for this job. The reserve hook keeps the API-facing
	// status in sync, so the manual "busy" stamp below is no longer needed.
	if !l.reserveDeviceForJob(job) {
		return nil, fmt.Errorf("%s", job.Error)
	}

	// Keep the idle sweeper from powering the board off while this job runs.
	if l.sleeper != nil {
		l.sleeper.SetBusy(devicePath, true)
	}

	return job, nil
}

func (l *LeaderNode) GetJobQueue() *JobQueue {
	return l.queue
}

func (l *LeaderNode) GetDevices() *DeviceRegistry {
	return l.devices
}

func (l *LeaderNode) GetPeers() []*PeerInfo {
	if l.mdns == nil {
		return nil
	}
	return l.mdns.Peers()
}

func (l *LeaderNode) watchDevices() {
	defer l.wg.Done()

	for {
		select {
		case <-l.ctx.Done():
			return
		case event, ok := <-l.watcher.Events():
			if !ok {
				return
			}
			l.handleDeviceEvent(event)
		}
	}
}

func (l *LeaderNode) handleDeviceEvent(event device.DeviceEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()

	switch event.Type {
	case device.DeviceAdded:
		// espbrew.toml mapping for this port, computed up front so we can
		// recognize ports the operator intentionally disabled. A disabled port
		// never gets a usable identity, so it must not log a "not found"
		// warning when there is no persisted record.
		cfg := l.config.DeviceByPath(event.Path)
		disabledInConfig := cfg != nil && cfg.Disabled

		// Load any persisted record (soft attributes: aliases, tags, state).
		persisted, err := l.store.GetDeviceByPath(event.Path)
		if err != nil {
			if !disabledInConfig {
				log.Warn().Err(err).Str("path", event.Path).Msg("Failed to load persisted device")
			}
		}

		// A port espbrew.toml explicitly disables (e.g. a companion USB-UART
		// console on the board) is not flashable and is not given a usable
		// identity. It is logged here and otherwise ignored - espbrew.toml
		// re-applies the disabled flag on every device event, so it needs no
		// store record.
		if disabledInConfig {
			log.Info().Str("path", event.Path).Msg(
				"Device disabled in espbrew.toml - not flashable")
			return
		}

		// Build the in-memory device. Seed from memory or persistence when
		// present so soft attributes survive; identity is then overridden by
		// espbrew.toml when a mapping is present.
		existingDev, existsInMem := l.state.Devices[event.Path]
		var record *persistence.DeviceRecord
		dev := &protocol.DeviceInfo{
			Path:     event.Path,
			RealPath: event.RealPath,
			NodeID:   l.id,
			VID:      event.VID,
			PID:      event.PID,
			Status:   "available",
		}
		if existingDev != nil {
			// Reconnect: preserve identity + soft attributes, refresh status.
			copySoftAttributes(dev, existingDev)
		}
		if persisted != nil {
			record = persisted
			// Seed identity from persistence (overridden by espbrew.toml below).
			seedFromRecord(dev, record)
		}
		if record == nil {
			record = &persistence.DeviceRecord{FirstSeen: time.Now()}
			if dev.SerialNumber == "" {
				dev.SerialNumber = event.Serial
			}
		}

		// espbrew.toml is authoritative for identity. It wins over any
		// persisted identity, and the merged record is persisted so the API
		// reflects the configured alias/chip. Soft attributes on the record
		// (operator-added aliases, tags, protected/disabled state) are kept.
		if cfg != nil {
			if cfg.ID != "" {
				dev.DeviceID = cfg.ID
				record.DeviceID = cfg.ID
			}
			if cfg.ChipType != "" {
				dev.ChipType = cfg.ChipType
				record.ChipType = cfg.ChipType
			}
			// A single physical port can be registered under several aliases in
			// espbrew.toml (e.g. "waveshare-...-1.28" and its "_" form). Stamp
			// every configured alias onto the record so the board is
			// addressable by any of them. The API reads aliases from
			// persistence, so they must be stamped here. protocol.DeviceInfo
			// carries no Aliases field. Iterate the matches in reverse so the
			// first config entry stays authoritative (first) in the alias list.
			cfgs := l.config.DeviceConfigsByPath(event.Path)
			for i := len(cfgs) - 1; i >= 0; i-- {
				if cfgs[i].Alias != "" {
					record.Aliases = prependAlias(cfgs[i].Alias, record.Aliases)
				}
			}
			if cfg.Description != "" {
				record.Description = cfg.Description
			}
		}

		// Persist known ports (configured via espbrew.toml or previously seen)
		// so their identity/aliases survive a restart. Unknown ports are only
		// reported via discovery and never get a store record.
		if cfg != nil || persisted != nil {
			record.LastPath = dev.Path
			record.NodeID = l.id
			record.LastSeen = time.Now()
			if dev.VID != 0 {
				record.VID = dev.VID
			}
			if dev.PID != 0 {
				record.PID = dev.PID
			}
			if dev.SerialNumber != "" {
				record.SerialNumber = dev.SerialNumber
			}
			if record.FirstSeen.IsZero() {
				record.FirstSeen = time.Now()
			}
			if err := l.store.SaveDevice(record); err != nil {
				log.Warn().Err(err).Str("device_id", dev.DeviceID).Msg("Failed to persist device")
			}
		}

		// Reconnect bookkeeping: a reconnect can race with a monitor that
		// released (or whose release was shadowed by a route bug) and leave a
		// stale reserved lock behind. Register is idempotent and would not
		// clear it, so reset the lock to match.
		if existsInMem {
			l.state.Devices[event.Path] = dev
			l.devices.ForceRelease(event.Path)
		} else {
			l.state.Devices[event.Path] = dev
			l.devices.Register(event.Path)
		}

		// A power-managed board present in the live tree is awake: mirror that
		// onto the sleep manager so a board that re-appears after being woken
		// (or that was already up) is not treated as sleeping.
		if isPowerManagedPath(l, event.Path) {
			dev.Sleeping = false
			if l.sleeper != nil {
				l.sleeper.SetSleeping(event.Path, false)
			}
		}

		switch {
		case cfg != nil:
			log.Info().Str("path", dev.Path).Str("device_id", dev.DeviceID).
				Str("alias", cfg.Alias).Str("chip", dev.ChipType).
				Msg("Device configured from espbrew.toml")
		case existsInMem:
			log.Info().Str("path", dev.Path).Str("device_id", dev.DeviceID).
				Msg("Device re-connected, preserving identity")
		default:
			log.Info().Str("path", event.Path).Msg(
				"Device present, unconfigured - run 'espbrew device probe <port>' or add it to espbrew.toml")
		}

	case device.DeviceRemoved:
		// Power-managed boards keep their record (so they stay addressable by
		// alias) but are marked sleeping while they are absent from the live
		// USB tree. Plain devices are simply removed.
		if isPowerManagedPath(l, event.Path) {
			if dev, ok := l.state.Devices[event.Path]; ok {
				dev.Sleeping = true
				dev.Status = "sleeping"
				l.state.Devices[event.Path] = dev
			}
			if l.sleeper != nil {
				l.sleeper.SetSleeping(event.Path, true)
			}
			log.Info().Str("path", event.Path).Msg(
				"Device left live USB tree - marked sleeping (wakes before use)")
		} else {
			delete(l.state.Devices, event.Path)
			log.Info().Str("path", event.Path).Msg("Device removed from leader")
		}
	}
}

// copySoftAttributes copies the identity + soft attributes from one in-memory
// device to another, leaving the caller's VID/PID/Status/RealPath untouched.
func copySoftAttributes(dst, src *protocol.DeviceInfo) {
	if src == nil {
		return
	}
	dst.DeviceID = src.DeviceID
	dst.ChipType = src.ChipType
	dst.SerialNumber = src.SerialNumber
	dst.Name = src.Name
	dst.Disabled = src.Disabled
	dst.DisabledReason = src.DisabledReason
	dst.DisabledBy = src.DisabledBy
	dst.DisabledAt = src.DisabledAt
	dst.Protected = src.Protected
	dst.ProtectedReason = src.ProtectedReason
	dst.ProtectedBy = src.ProtectedBy
	dst.ProtectedAt = src.ProtectedAt
	dst.AccessError = src.AccessError
	dst.Backend = src.Backend
	dst.BackendConfig = src.BackendConfig
}

// seedFromRecord seeds identity + soft attributes on dev from a persisted
// record. Identity is intentionally NOT authoritative here - espbrew.toml
// overrides it afterwards when a mapping is present.
func seedFromRecord(dev *protocol.DeviceInfo, record *persistence.DeviceRecord) {
	if record == nil {
		return
	}
	if dev.DeviceID == "" {
		dev.DeviceID = record.DeviceID
	}
	if dev.ChipType == "" {
		dev.ChipType = record.ChipType
	}
	if dev.SerialNumber == "" {
		dev.SerialNumber = record.MACAddress
	}
	if dev.Name == "" {
		dev.Name = record.Name
	}
	dev.Disabled = record.Disabled
	if record.Disabled {
		dev.Status = "disabled"
	}
}

// prependAlias puts the espbrew.toml alias first (authoritative) while
// preserving any additional aliases the operator added, deduplicated.
func prependAlias(primary string, existing []string) []string {
	out := make([]string, 0, len(existing)+1)
	out = append(out, primary)
	seen := map[string]bool{primary: true}
	for _, a := range existing {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// applyDeviceConfig stamps the identity from espbrew.toml onto a freshly
// detected port. Because the mapping is authoritative, no probing is required:
// the port simply adopts the configured id/chip, keeping discovery
// non-blocking and deterministic across restarts.
func (l *LeaderNode) applyDeviceConfig(dev *protocol.DeviceInfo) {
	if dev == nil {
		return
	}

	cfg := l.config.DeviceByPath(dev.Path)
	if cfg == nil {
		return
	}

	if cfg.ID != "" {
		dev.DeviceID = cfg.ID
	}
	if cfg.ChipType != "" {
		dev.ChipType = cfg.ChipType
	}
	if cfg.Alias != "" {
		if dev.Status == "available" {
			log.Debug().Str("path", dev.Path).Str("alias", cfg.Alias).
				Msg("Applied configured device alias")
		}
	}
}

// syncConfiguredCameraMappings persists, into the bounding-box store, every
// device→camera mapping declared in espbrew.toml (a [[devices]] entry that sets
// both Camera and a non-zero CameraBox). It is the config-driven counterpart of
// the HTTP "create bounding box" API: it makes 'snap' crop to the configured
// device without any UI calibration, and it is idempotent (an existing mapping
// for the same device+camera is updated in place), so it is safe to call on
// startup and again on later device events.
//
// The mapping is keyed on the device id from espbrew.toml (cfg.ID) and the
// discovered camera id resolved from cfg.Camera, so it does not depend on the
// board being physically present — the identity comes from the config itself.
func (l *LeaderNode) syncConfiguredCameraMappings() {
	if l.store == nil {
		return
	}

	for i := range l.config.Devices {
		cfg := l.config.Devices[i]
		if cfg.ID == "" || cfg.Camera == "" || !cfg.CameraBox.Bounded() {
			continue
		}

		camID, camName, ok := l.resolveCameraRef(cfg.Camera)
		if !ok {
			log.Warn().
				Str("device_id", cfg.ID).
				Str("camera", cfg.Camera).
				Msg("Configured camera not found - skipping bounding-box mapping")
			continue
		}

		if err := l.persistCameraMapping(cfg.ID, camID, camName, cfg.CameraBox); err != nil {
			log.Warn().
				Str("device_id", cfg.ID).
				Str("camera_id", camID).
				Err(err).
				Msg("Failed to persist configured bounding box")
		}
	}
}

// resolveCameraRef matches the configured camera reference against the currently
// discovered cameras. It tries the discovered camera ID first, then the stable
// camera Name, both case-insensitively, and returns the camera id the store
// keys on together with the camera's stable name.
func (l *LeaderNode) resolveCameraRef(ref string) (id, name string, ok bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", false
	}

	for _, cam := range l.GetCameras() {
		if cam.ID != "" && strings.EqualFold(cam.ID, ref) {
			return cam.ID, cam.Name, true
		}
	}
	for _, cam := range l.GetCameras() {
		if cam.Name != "" && strings.EqualFold(cam.Name, ref) {
			return cam.ID, cam.Name, true
		}
	}
	return "", "", false
}

// persistCameraMapping writes (or updates in place) the device→camera bounding
// box mapping for a single configured device. It mirrors the update-or-create
// behaviour of the HTTP API so a config-driven mapping and an API-created one
// never diverge or duplicate.
func (l *LeaderNode) persistCameraMapping(deviceID, cameraID, cameraName string, box config.CameraBoxConfig) error {
	now := time.Now()

	// Update-or-create keyed on device+camera, exactly like handleCreateBox, so
	// re-running sync never leaves duplicate mappings behind.
	existing, err := l.store.GetBoundingBoxForDeviceAndCamera(deviceID, cameraID)
	if err != nil {
		return fmt.Errorf("lookup existing mapping: %w", err)
	}
	if existing != nil {
		existing.Bounds = box.ToPersistence()
		if cameraName != "" {
			existing.CameraName = cameraName
		}
		existing.UpdatedAt = now
		log.Info().
			Str("mapping_id", existing.ID).
			Str("device_id", deviceID).
			Str("camera_id", cameraID).
			Msg("Updating configured bounding box mapping")
		return l.store.SaveBoundingBox(existing)
	}

	// No mapping yet: create one, mirroring handleCreateBox (calibration version
	// falls back to 0 when the camera has no calibration record).
	calibVersion := 0
	if calib, err := l.store.GetCalibration(cameraID); err == nil && calib != nil {
		calibVersion = calib.Version
	}
	mapping := &persistence.DeviceBoundingBoxMapping{
		ID:                 uuid.New().String(),
		DeviceID:           deviceID,
		CameraID:           cameraID,
		CameraName:         cameraName,
		Bounds:             box.ToPersistence(),
		CalibrationVersion: calibVersion,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	log.Info().
		Str("mapping_id", mapping.ID).
		Str("device_id", deviceID).
		Str("camera_id", cameraID).
		Msg("Saving configured bounding box mapping")
	return l.store.SaveBoundingBox(mapping)
}

// logConfiguredDevices reports, at startup, whether each espbrew.toml device is
// currently present on the host. Absent ports are visible to the operator
// without being auto-probed or resurrected from hidden persistence.
func (l *LeaderNode) logConfiguredDevices() {
	if len(l.config.Devices) == 0 {
		return
	}

	for _, cfg := range l.config.Devices {
		if cfg.Path == "" {
			continue
		}

		// Ports espbrew.toml disables are reported on connect (see
		// handleDeviceEvent), not here.
		if cfg.Disabled {
			continue
		}

		if _, err := os.Stat(cfg.Path); err != nil {
			log.Warn().Str("path", cfg.Path).Str("id", cfg.ID).
				Msg("Configured device not present on host - it will be registered when connected")
			continue
		}

		log.Info().Str("path", cfg.Path).Str("id", cfg.ID).
			Msg("Configured device present - registered from espbrew.toml")
	}
}

// probeDeviceQuickAsync probes device using boot log (no bootloader entry required)
func (l *LeaderNode) probeDeviceQuickAsync(dev *protocol.DeviceInfo) {
	defer l.wg.Done()

	// Update LastProbeAttempt before probing
	l.mu.Lock()
	dev.LastProbeAttempt = time.Now()
	l.mu.Unlock()

	// Use boot log monitoring (works even if device is running app)
	identity, err := inventory.ProbeFromBootLog(dev.Path)
	if err != nil {
		log.Debug().Str("path", dev.Path).Err(err).Msg("Boot log probe failed (device may not be ESP or not responding)")

		// Check for permission/access errors
		errStr := err.Error()
		if isAccessError(errStr) {
			l.mu.Lock()
			dev.AccessError = "Permission denied: cannot access device. Check user permissions."
			l.mu.Unlock()
			log.Warn().Str("path", dev.Path).Msg("Device access denied (permission issue)")
			return
		}

		// Generate fallback ID using serial (from /dev/by-id) for uniqueness
		// VID:PID alone is not unique - multiple devices can share same chip
		var fallbackID string
		if dev.SerialNumber != "" {
			// Serial is the unique identifier from by-id (e.g. "14:C1:9F:D4:22:F0")
			fallbackID = fmt.Sprintf("unprobed-%s", strings.ReplaceAll(dev.SerialNumber, ":", "_"))
		} else {
			// Fallback to VID:PID if serial unavailable (not ideal, may collide)
			fallbackID = fmt.Sprintf("unprobed-%04x:%04x", dev.VID, dev.PID)
		}

		l.mu.Lock()
		dev.DeviceID = fallbackID
		dev.ChipType = "Unknown"
		l.mu.Unlock()

		// Save to persistence with minimal info
		now := time.Now()
		record := &persistence.DeviceRecord{
			DeviceID:     fallbackID,
			ChipType:     "",
			VID:          dev.VID,
			PID:          dev.PID,
			SerialNumber: dev.SerialNumber,
			FirstSeen:    now,
			LastSeen:     now,
			LastPath:     dev.Path,
			NodeID:       l.id,
		}
		if err := l.store.SaveDevice(record); err != nil {
			log.Warn().Err(err).Msg("Failed to save unprobed device to persistence")
		}

		log.Warn().
			Str("path", dev.Path).
			Str("fallback_id", fallbackID).
			Msg("Device probe failed, created fallback ID for manual configuration")
		return
	}

	deviceID := rom.DeviceID(identity.MAC)

	l.mu.Lock()
	dev.DeviceID = deviceID
	dev.ChipType = identity.Chip
	dev.SerialNumber = identity.MAC
	l.mu.Unlock()

	// Store in persistence - load existing to preserve FirstSeen
	now := time.Now()
	existing, err := l.store.GetDevice(deviceID)
	var record *persistence.DeviceRecord
	if err == nil && existing != nil {
		// Update existing record
		record = existing
		record.MACAddress = identity.MAC
		record.ChipType = identity.Chip
		record.ChipRev = fmt.Sprintf("%d.%d", identity.ChipMajor, identity.ChipMinor)
		record.FlashSize = identity.FlashSize
		record.PSRAMSize = identity.PSRAMSize
		record.LastSeen = now
		record.LastPath = dev.Path
		record.NodeID = l.id
		record.VID = dev.VID
		record.PID = dev.PID
		if dev.SerialNumber != "" {
			record.SerialNumber = dev.SerialNumber
		}
	} else {
		// New record
		record = &persistence.DeviceRecord{
			DeviceID:     deviceID,
			MACAddress:   identity.MAC,
			ChipType:     identity.Chip,
			ChipRev:      fmt.Sprintf("%d.%d", identity.ChipMajor, identity.ChipMinor),
			FlashSize:    identity.FlashSize,
			PSRAMSize:    identity.PSRAMSize,
			VID:          dev.VID,
			PID:          dev.PID,
			SerialNumber: dev.SerialNumber,
			FirstSeen:    now,
			LastSeen:     now,
			LastPath:     dev.Path,
			NodeID:       l.id,
		}
	}

	if err := l.store.SaveDevice(record); err != nil {
		log.Warn().Err(err).Msg("Failed to save device to persistence")
		return
	}

	log.Info().
		Str("path", dev.Path).
		Str("device_id", deviceID).
		Str("chip", identity.Chip).
		Msg("Device identified from boot log")
}

// isAccessError checks if an error string indicates a permission/access issue
func isAccessError(errStr string) bool {
	lower := strings.ToLower(errStr)
	accessKeywords := []string{
		"permission denied",
		"access denied",
		"cannot access",
		"failed to open",
		"no such file",
		"i/o error",
		"operation not permitted",
	}
	for _, keyword := range accessKeywords {
		if strings.Contains(lower, keyword) {
			return true
		}
	}
	return false
}

// ProbeDevice manually probes a device using boot log monitoring
func (l *LeaderNode) ProbeDevice(path string) (*protocol.DeviceInfo, error) {
	log.Info().Str("path", path).Msg("Initiating device probe")

	// Use boot log monitoring - resets device and reads boot messages
	identity, err := inventory.ProbeFromBootLog(path)
	if err != nil {
		log.Error().Str("path", path).Err(err).Msg("Device probe failed")
		return nil, fmt.Errorf("boot log probe failed: %w", err)
	}

	deviceID := rom.DeviceID(identity.MAC)

	l.mu.Lock()
	dev, exists := l.state.Devices[path]
	if !exists {
		dev = &protocol.DeviceInfo{
			Path:   path,
			NodeID: l.id,
			Status: "available",
		}
		l.state.Devices[path] = dev
		l.devices.Register(path)
	}
	dev.DeviceID = deviceID
	dev.ChipType = identity.Chip
	dev.SerialNumber = identity.MAC
	l.mu.Unlock()

	// Store in persistence - load existing to preserve FirstSeen
	now := time.Now()
	existing, err := l.store.GetDevice(deviceID)
	var record *persistence.DeviceRecord
	if err == nil && existing != nil {
		// Update existing record
		record = existing
		record.MACAddress = identity.MAC
		record.ChipType = identity.Chip
		record.ChipRev = fmt.Sprintf("%d.%d", identity.ChipMajor, identity.ChipMinor)
		record.FlashSize = identity.FlashSize
		record.PSRAMSize = identity.PSRAMSize
		record.LastSeen = now
		record.LastPath = path
		record.NodeID = l.id
	} else {
		// New record
		record = &persistence.DeviceRecord{
			DeviceID:   deviceID,
			MACAddress: identity.MAC,
			ChipType:   identity.Chip,
			ChipRev:    fmt.Sprintf("%d.%d", identity.ChipMajor, identity.ChipMinor),
			FlashSize:  identity.FlashSize,
			PSRAMSize:  identity.PSRAMSize,
			FirstSeen:  now,
			LastSeen:   now,
			LastPath:   path,
			NodeID:     l.id,
		}
	}

	if err := l.store.SaveDevice(record); err != nil {
		log.Warn().Err(err).Msg("Failed to save device to persistence")
	}

	log.Info().
		Str("path", path).
		Str("device_id", deviceID).
		Str("chip", identity.Chip).
		Msg("Manual probe successful")

	return dev, nil
}

// DiscoveredDevice is the result of identifying a single port during a
// discovery pass.
type DiscoveredDevice struct {
	Path     string `json:"path"`
	DeviceID string `json:"device_id"`
	Chip     string `json:"chip"`
	MAC      string `json:"mac"`
}

// Discover runs one bounded, non-blocking discovery pass over the given ports.
// It is invoked on demand (CLI/UI) rather than on every device connection, so
// the serial port is never contended with flashing. Each port is probed with a
// strict timeout and the whole pass is bounded by timeout, so a board that
// never logs cannot hold the port. When paths is empty, all currently known
// unconfigured ports are scanned.
func (l *LeaderNode) Discover(timeout time.Duration, paths ...string) []DiscoveredDevice {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	// Collect the ports to scan.
	targets := append([]string(nil), paths...)
	if len(targets) == 0 {
		l.mu.RLock()
		targets = make([]string, 0, len(l.state.Devices))
		for p, d := range l.state.Devices {
			if d.DeviceID == "" { // only scan unconfigured ports
				targets = append(targets, p)
			}
		}
		l.mu.RUnlock()
	}
	if len(targets) == 0 {
		return nil
	}

	// Bound the whole pass by timeout. Even if some ports finish later, the
	// caller stops collecting once this fires.
	ctx, cancel := context.WithTimeout(l.ctx, timeout)
	defer cancel()

	type result struct {
		path     string
		identity *inventory.DeviceIdentity
		err      error
	}
	results := make(chan result, len(targets))

	for _, path := range targets {
		go func(p string) {
			identity, err := inventory.ProbeFromBootLogWithTimeout(p, timeout)
			results <- result{path: p, identity: identity, err: err}
		}(path)
	}

	discovered := []DiscoveredDevice{}
	done := make(chan struct{})
	go func() {
		for i := 0; i < len(targets); i++ {
			r := <-results
			if r.err != nil {
				log.Debug().Str("path", r.path).Err(r.err).Msg("Discovery: port not identified")
				continue
			}
			discovered = append(discovered, DiscoveredDevice{
				Path:     r.path,
				DeviceID: rom.DeviceID(r.identity.MAC),
				Chip:     r.identity.Chip,
				MAC:      r.identity.MAC,
			})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}

	if len(discovered) > 0 {
		log.Info().Int("count", len(discovered)).Msg("Discovery complete")
	}
	return discovered
}

// DiscoverAndSave runs a discovery pass, then (when save is true) persists each
// discovered port into espbrew.toml as an explicit mapping. This is the on-demand
// bootstrap path: discover unconfigured ports, turn discovery back off, and record
// the ones the operator wants.
func (l *LeaderNode) DiscoverAndSave(timeout time.Duration, save bool, paths ...string) []DiscoveredDevice {
	discovered := l.Discover(timeout, paths...)

	if save {
		for i := range discovered {
			cfg := config.DeviceConfig{
				Path:     discovered[i].Path,
				ID:       discovered[i].DeviceID,
				ChipType: discovered[i].Chip,
			}
			if _, err := l.AddDevice(cfg); err != nil {
				log.Warn().Err(err).Str("path", discovered[i].Path).Msg("Discovery: failed to persist device")
			} else {
				log.Info().Str("path", discovered[i].Path).Str("device_id", cfg.ID).
					Msg("Device added to espbrew.toml")
			}
		}
	}

	return discovered
}

// AddDevice writes an explicit device mapping to espbrew.toml and, if the port
// is currently present, stamps it onto cluster state. It is the canonical way
// to register a discovered or manually-chosen device so the identity survives
// restarts via the config file rather than hidden persistence.
func (l *LeaderNode) AddDevice(cfg config.DeviceConfig) (string, error) {
	if cfg.Path == "" {
		return "", fmt.Errorf("device path is required")
	}

	if cfg.ID == "" {
		cfg.ID = "unprobed-" + filepath.Base(cfg.Path)
	}

	l.mu.Lock()
	devices := make([]config.DeviceConfig, len(l.deviceConfigs))
	copy(devices, l.deviceConfigs)
	for i := range devices {
		if devices[i].Path == cfg.Path {
			devices[i] = cfg
			l.mu.Unlock()
			l.applyDeviceState(cfg.Path)
			return cfg.ID, config.WriteDevices(l.configPath, devices)
		}
	}
	devices = append(devices, cfg)
	l.mu.Unlock()

	l.applyDeviceState(cfg.Path)
	return cfg.ID, config.WriteDevices(l.configPath, devices)
}

// RemoveDevice drops a device mapping from espbrew.toml (by path, alias, or id)
// and clears it from cluster state.
func (l *LeaderNode) RemoveDevice(match string) error {
	if match == "" {
		return fmt.Errorf("match (path, alias, or id) is required")
	}

	l.mu.Lock()
	idx := -1
	for i := range l.deviceConfigs {
		d := l.deviceConfigs[i]
		if d.Path == match || d.Alias == match || d.ID == match {
			idx = i
			break
		}
	}
	if idx == -1 {
		l.mu.Unlock()
		return fmt.Errorf("no configured device matching %q", match)
	}
	devices := make([]config.DeviceConfig, len(l.deviceConfigs))
	copy(devices, l.deviceConfigs)
	devices = append(devices[:idx], devices[idx+1:]...)
	l.mu.Unlock()

	return config.WriteDevices(l.configPath, devices)
}

// applyDeviceState stamps the espbrew.toml mapping onto a currently present port,
// if any.
func (l *LeaderNode) applyDeviceState(path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if dev, ok := l.state.Devices[path]; ok {
		l.applyDeviceConfig(dev)
	}
}

func (l *LeaderNode) registerVirtualDevices() {
	if l.config.DisableVirtual {
		return
	}
	if l.store == nil {
		return
	}

	// Create default virtual devices if they don't exist
	l.createDefaultVirtualDevices()

	devices, err := l.store.ListDevices()
	if err != nil {
		log.Error().Err(err).Msg("Failed to list devices for virtual device registration")
		return
	}

	for _, dev := range devices {
		// Only register virtual devices (wokwi, qemu)
		if dev.Backend != "wokwi" && dev.Backend != "qemu" {
			continue
		}

		deviceInfo := dev.ToDeviceInfo()
		deviceInfo.NodeID = l.id

		// Use DeviceID as key for virtual devices
		key := deviceInfo.DeviceID

		l.mu.Lock()
		l.state.Devices[key] = deviceInfo
		l.devices.Register(key)
		l.mu.Unlock()

		log.Info().
			Str("device_id", deviceInfo.DeviceID).
			Str("backend", dev.Backend).
			Str("chip", dev.ChipType).
			Msg("Virtual device registered")
	}
}

// createDefaultVirtualDevices creates default virtual devices if they don't exist
func (l *LeaderNode) createDefaultVirtualDevices() {
	// Default wokwi devices to create
	defaultDevices := []struct {
		deviceID string
		chipType string
		desc     string
	}{
		{"wokwi:esp32-s3", "ESP32-S3", "Wokwi ESP32-S3 simulator"},
		{"wokwi:esp32-c3", "ESP32-C3", "Wokwi ESP32-C3 simulator"},
		{"wokwi:esp32-c6", "ESP32-C6", "Wokwi ESP32-C6 simulator"},
		{"wokwi:esp32", "ESP32", "Wokwi ESP32 simulator"},
	}

	for _, def := range defaultDevices {
		// Check if device already exists
		existing, err := l.store.GetDevice(def.deviceID)
		created := false

		if err != nil {
			// Device doesn't exist, create new
			created = true
			existing = &persistence.DeviceRecord{
				DeviceID: def.deviceID,
				ChipType: def.chipType,
			}
		}

		// Stamp the default alias (== device ID) unless the operator already
		// set one. This keeps the device addressable via `--filter-alias`
		// (e.g. `espbrew ... flash --filter-alias wokwi:esp32-s3`) even though
		// the Wokwi board has no real serial port. The alias index is rebuilt
		// by SaveDevice below.
		hasAlias := len(existing.Aliases) > 0
		if !hasAlias {
			existing.Aliases = []string{def.deviceID}
		}

		// Skip devices that are already fully configured and carry their alias.
		if !created && existing.Backend != "" && existing.LastPath != "" && hasAlias {
			continue
		}

		// Update/create device with proper backend config
		existing.ChipType = def.chipType
		existing.Description = def.desc
		existing.LastPath = def.deviceID
		existing.Backend = "wokwi"

		if existing.BackendConfig == nil {
			existing.BackendConfig = &persistence.BackendConfigData{}
		}

		if existing.BackendConfig.Wokwi == nil {
			existing.BackendConfig.Wokwi = &persistence.WokwiConfigData{
				ChipType:    def.chipType,
				DiagramJSON: generateDefaultWokwiDiagram(def.chipType),
			}
		}

		if err := l.store.SaveDevice(existing); err != nil {
			log.Error().Err(err).Str("device_id", def.deviceID).Msg("Failed to save default virtual device")
			continue
		}

		log.Info().
			Str("device_id", def.deviceID).
			Str("chip", def.chipType).
			Str("path", existing.LastPath).
			Msg("Created/updated default virtual device")
	}
}

// generateDefaultWokwiDiagram generates a default Wokwi diagram for a chip type
func generateDefaultWokwiDiagram(chipType string) string {
	boardType := boardTypeForChip(chipType)

	diagram := map[string]interface{}{
		"version": 1,
		"parts": []map[string]interface{}{
			{
				"type":     boardType,
				"id":       "chip",
				"position": map[string]float64{"x": 0, "y": 0},
			},
		},
	}

	data, _ := json.Marshal(diagram)
	return string(data)
}

// boardTypeForChip maps chip type to Wokwi board type
func boardTypeForChip(chipType string) string {
	switch chipType {
	case "ESP32":
		return "esp32-devkitC"
	case "ESP32-S2":
		return "esp32-s2-kaluga-1"
	case "ESP32-S3":
		return "esp32-s3-devkitc-1"
	case "ESP32-C3":
		return "esp32-c3-devkitm-1"
	case "ESP32-C6":
		return "esp32-c6-devkitc-1"
	default:
		return "esp32-devkitC"
	}
}

func (l *LeaderNode) runCleanupLoop() {
	defer l.wg.Done()

	ticker := time.NewTicker(l.config.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			l.cleanupStaleNodes()
		}
	}
}

func (l *LeaderNode) cleanupStaleNodes() {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	// Collect stale node IDs first
	var staleNodeIDs []string
	for id, node := range l.state.Nodes {
		// Skip the leader node itself - it should never be cleaned up
		if id == l.id {
			continue
		}
		if now.Sub(node.LastSeen) > l.config.NodeTimeout {
			log.Warn().Str("node_id", id).Msg("Node timed out")
			staleNodeIDs = append(staleNodeIDs, id)
			// RecordPeerTimeout(id)
		}
	}

	// Remove stale nodes
	for _, id := range staleNodeIDs {
		delete(l.state.Nodes, id)
		// SetNodeUp(id, "peer", 0)
	}

	// SetNodeCount(float64(len(l.state.Nodes)))

	// Remove devices belonging to stale nodes (collect paths first, then delete)
	var pathsToDelete []string
	for path, dev := range l.state.Devices {
		stale := false
		for _, id := range staleNodeIDs {
			if dev.NodeID == id {
				stale = true
				break
			}
		}
		if stale {
			pathsToDelete = append(pathsToDelete, path)
		}
	}

	for _, path := range pathsToDelete {
		delete(l.state.Devices, path)
	}
}

func (l *LeaderNode) runJobDispatcher() {
	defer l.wg.Done()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			l.dispatchJobs()
		}
	}
}

func (l *LeaderNode) dispatchJobs() {
	if l.queue.PendingCount() == 0 {
		return
	}

	// Find available devices
	l.mu.RLock()
	available := make([]string, 0)
	for path, dev := range l.state.Devices {
		if dev.Status == "available" {
			available = append(available, path)
		}
	}
	l.mu.RUnlock()

	if len(available) == 0 {
		return
	}

	// Assign job to device
	job := l.queue.Dequeue("")
	if job == nil {
		return
	}

	// Determine device ownership
	ownerNodeID, isLocal := l.getDeviceOwner(job.DevicePath)

	l.mu.Lock()
	dev := l.state.Devices[job.DevicePath]
	dev.Status = "busy"
	l.state.Devices[job.DevicePath] = dev
	l.mu.Unlock()

	log.Info().
		Str("job_id", job.ID).
		Str("device", job.DevicePath).
		Str("owner", ownerNodeID).
		Bool("local", isLocal).
		Msg("Job assigned to device")

	if isLocal {
		// Local execution
		if l.executor != nil {
			l.executor.Submit(job)
		} else {
			// No executor, mark as running (for testing)
			l.queue.UpdateProgress(job.ID, 50)
		}
	} else {
		// Remote execution on peer
		l.dispatchJobToPeer(job, ownerNodeID)
	}
}

// getDeviceOwner returns the node ID that owns the device and whether it's local.
func (l *LeaderNode) getDeviceOwner(devicePath string) (nodeID string, isLocal bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()

	dev, exists := l.state.Devices[devicePath]
	if !exists {
		return l.id, true // Unknown device, treat as local
	}

	if dev.NodeID == "" || dev.NodeID == l.id {
		return l.id, true
	}

	return dev.NodeID, false
}

// dispatchJobToPeer sends a job to a peer node for execution.
func (l *LeaderNode) dispatchJobToPeer(job *Job, peerNodeID string) {
	l.mu.RLock()
	nodeInfo, exists := l.state.Nodes[peerNodeID]
	l.mu.RUnlock()

	if !exists {
		log.Error().Str("peer_id", peerNodeID).Msg("Peer node not found")
		l.queue.Complete(job.ID, fmt.Errorf("peer not found"))
		l.ReleaseDevice(job.DevicePath)
		return
	}

	// Build peer URL
	peerURL := fmt.Sprintf("http://%s:%d", nodeInfo.Address, nodeInfo.Port)
	client := NewPeerJobClient(peerURL, peerNodeID)

	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Minute)
	defer cancel()

	resp, err := client.AssignJob(ctx, job)
	if err != nil {
		log.Error().Err(err).Str("peer_id", peerNodeID).Str("job_id", job.ID).
			Msg("Failed to dispatch job to peer")
		l.queue.Complete(job.ID, err)
		l.ReleaseDevice(job.DevicePath)
		return
	}

	if resp != nil && resp.Status == "accepted" {
		log.Info().Str("peer_id", peerNodeID).Str("job_id", job.ID).
			Msg("Job accepted by peer")
	} else {
		log.Warn().Str("peer_id", peerNodeID).Str("job_id", job.ID).
			Str("status", resp.Status).Msg("Job rejected by peer")
		l.queue.Complete(job.ID, fmt.Errorf("job rejected by peer"))
		l.ReleaseDevice(job.DevicePath)
	}
}

// ReleaseDevice marks a device as available again.
func (l *LeaderNode) ReleaseDevice(devicePath string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if dev, exists := l.state.Devices[devicePath]; exists {
		dev.Status = "available"
		l.state.Devices[devicePath] = dev
	}
}

func (l *LeaderNode) releaseDevice(devicePath string) {
	l.ReleaseDevice(devicePath)
}

func (l *LeaderNode) runMaintenanceLoop() {
	defer l.wg.Done()

	// Run maintenance every minute
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	// Also run once on startup after a short delay
	time.Sleep(10 * time.Second)
	l.performMaintenance()

	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			l.performMaintenance()
		}
	}
}

func (l *LeaderNode) performMaintenance() {
	// Clean up stale device reservations (older than 30 minutes)
	staleReservations := l.devices.CleanupStaleReservations(30 * time.Minute)

	// Clean up old jobs (older than 24 hours)
	oldJobs := l.queue.CleanupOld(DefaultJobTTL)

	// Release devices for cancelled/timeout jobs
	l.cleanupOrphanedDevices()

	// Clean up unidentified devices that haven't been successfully probed
	cleanupUnidentified := l.cleanupUnidentifiedDevices()

	if staleReservations > 0 || oldJobs > 0 || cleanupUnidentified > 0 {
		log.Info().
			Int("stale_reservations", staleReservations).
			Int("old_jobs", oldJobs).
			Int("unidentified_cleaned", cleanupUnidentified).
			Msg("Maintenance completed")
	}
}

func (l *LeaderNode) cleanupOrphanedDevices() {
	jobs := l.queue.List()

	// Track active job devices
	activeDevices := make(map[string]string)
	for _, job := range jobs {
		job.RLock()
		if job.Status == JobPending || job.Status == JobAssigned || job.Status == JobRunning {
			activeDevices[job.DevicePath] = job.ID
		}
		job.RUnlock()
	}

	// Find devices marked busy but no active job
	l.mu.Lock()
	for path, dev := range l.state.Devices {
		if dev.Status == "busy" {
			if _, isActive := activeDevices[path]; !isActive {
				log.Warn().Str("path", path).Msg("Releasing orphaned busy device")
				dev.Status = "available"
				l.state.Devices[path] = dev
				// The lock may be owned by a client that failed to release
				// (e.g. a monitor whose release was shadowed by a route bug).
				// Release(path, "") is denied for a non-empty owner, so clear
				// the stale lock directly to keep the reported status truthful.
				l.devices.ForceRelease(path)
			}
		}
	}
	l.mu.Unlock()
}

// cleanupUnidentifiedDevices removes devices that have never been successfully identified
// and have been in memory for too long (unidentified for more than 1 hour)
func (l *LeaderNode) cleanupUnidentifiedDevices() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	cleanupCount := 0

	// Timeout for unidentified devices - devices without device_id for too long
	const unidentifiedTimeout = 1 * time.Hour

	for path, dev := range l.state.Devices {
		// Only clean up unidentified devices (no device_id)
		// Skip if device has been identified (has device_id) or is virtual
		if dev.DeviceID != "" {
			continue
		}
		if dev.Backend == protocol.BackendWokwi || dev.Backend == protocol.BackendQEMU {
			continue
		}

		// Check if device has been unidentified for too long
		if !dev.FirstSeen.IsZero() && now.Sub(dev.FirstSeen) > unidentifiedTimeout {
			log.Info().
				Str("path", path).
				Time("first_seen", dev.FirstSeen).
				Dur("age", now.Sub(dev.FirstSeen)).
				Msg("Removing unidentified device (timeout)")

			delete(l.state.Devices, path)
			l.devices.Unregister(path)
			cleanupCount++
		}
	}

	return cleanupCount
}

// discoverCameras scans for available cameras and registers them
func (l *LeaderNode) discoverCameras() {
	registry := camera.GetRegistry()
	cameras := registry.List()

	// Filter to keep only index0 (primary interface) per physical camera
	// Most USB cameras expose video-index0 (main) and video-index1 (metadata)
	cameras = filterPrimaryCameras(cameras)

	// Sort cameras alphabetically by name for consistent ordering
	sortCamerasByName(cameras)

	for _, cam := range cameras {
		// Check if camera has custom settings in persistence
		customName := cam.Name // Default to hardware name
		if l.store != nil {
			if settings, err := l.store.GetCameraSettings(cam.ID); err == nil && settings != nil && settings.Name != "" {
				customName = settings.Name
				log.Debug().Str("camera_id", cam.ID).Str("custom_name", customName).Msg("Loaded custom camera name from persistence")
			}
		}

		protoCam := &protocol.CameraInfo{
			ID:      cam.ID,
			Name:    customName,
			Path:    cam.Path,
			Backend: string(cam.Backend),
			NodeID:  l.id,
			Status:  "available",
		}
		l.RegisterCamera(protoCam)
	}

	log.Info().Int("count", len(cameras)).Msg("Cameras discovered")
}

// filterPrimaryCameras keeps only video-index0 (primary interface) per physical camera.
// This filters out video-index1 which is often used for metadata/controls.
func filterPrimaryCameras(cameras []*camera.CameraInfo) []*camera.CameraInfo {
	seen := make(map[string]bool) // base camera name -> already seen
	filtered := make([]*camera.CameraInfo, 0, len(cameras))

	for _, cam := range cameras {
		// Extract base camera name (remove -video-indexN suffix)
		baseName := cam.Name
		if idx := strings.Index(cam.Name, "-video-index"); idx > 0 {
			baseName = cam.Name[:idx]
		}

		// Prefer index0 over index1
		if strings.Contains(cam.Name, "-video-index1") {
			continue
		}

		// Skip if we already have this camera (index0)
		if seen[baseName] {
			continue
		}

		seen[baseName] = true
		filtered = append(filtered, cam)
	}

	return filtered
}

// sortCamerasByName sorts cameras alphabetically by name.
func sortCamerasByName(cameras []*camera.CameraInfo) {
	sort.Slice(cameras, func(i, j int) bool {
		return cameras[i].Name < cameras[j].Name
	})
}

// UpdateDeviceInfo updates device info in cluster state (for manual entry)
func (l *LeaderNode) UpdateDeviceInfo(path, deviceID, chipType, serialNumber string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if dev, exists := l.state.Devices[path]; exists {
		dev.DeviceID = deviceID
		dev.ChipType = chipType
		dev.SerialNumber = serialNumber
		l.state.Devices[path] = dev

		// Persist to store - load existing first to preserve fields
		var record *persistence.DeviceRecord
		existing, err := l.store.GetDevice(deviceID)
		if err == nil && existing != nil {
			// Update existing record, preserving FirstSeen and other fields
			record = existing
			record.DeviceID = deviceID
			record.MACAddress = serialNumber
			record.ChipType = chipType
			record.LastSeen = time.Now()
			record.LastPath = path
			record.NodeID = l.id
			// Preserve VID/PID/SerialNumber from in-memory device
			if record.VID == 0 && dev.VID != 0 {
				record.VID = dev.VID
			}
			if record.PID == 0 && dev.PID != 0 {
				record.PID = dev.PID
			}
			if record.SerialNumber == "" && dev.SerialNumber != "" {
				record.SerialNumber = dev.SerialNumber
			}
		} else {
			// New record
			now := time.Now()
			record = &persistence.DeviceRecord{
				DeviceID:     deviceID,
				MACAddress:   serialNumber,
				ChipType:     chipType,
				VID:          dev.VID,
				PID:          dev.PID,
				SerialNumber: dev.SerialNumber,
				FirstSeen:    now,
				LastSeen:     now,
				LastPath:     path,
				NodeID:       l.id,
			}
		}

		if err := l.store.SaveDevice(record); err != nil {
			log.Warn().Err(err).Msg("Failed to persist device info update")
		}

		log.Info().
			Str("path", path).
			Str("device_id", deviceID).
			Str("chip", chipType).
			Msg("Device info updated in cluster state")
	}
}

// loadPersistedDevices restores devices from persistence store on startup
func (l *LeaderNode) loadPersistedDevices() {
	devices, err := l.store.ListDevices()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list devices from store")
		return
	}

	loaded := 0
	for _, record := range devices {
		// For now, only restore devices that were last seen on this node
		// Using LastPath as the device identifier (user's approach for early phase)
		if record.NodeID != l.id {
			continue
		}
		if record.LastPath == "" {
			continue
		}

		l.mu.Lock()
		dev := &protocol.DeviceInfo{
			Path:            record.LastPath,
			DeviceID:        record.DeviceID,
			ChipType:        record.ChipType,
			SerialNumber:    record.MACAddress,
			NodeID:          l.id,
			Status:          "available", // Assume available on restart
			Disabled:        record.Disabled,
			DisabledReason:  record.DisabledReason,
			DisabledBy:      record.DisabledBy,
			DisabledAt:      record.DisabledAt,
			Protected:       record.Protected,
			ProtectedReason: record.ProtectedReason,
			ProtectedBy:     record.ProtectedBy,
			ProtectedAt:     record.ProtectedAt,
		}
		if record.Disabled {
			dev.Status = "disabled"
		}
		l.state.Devices[record.LastPath] = dev
		l.devices.Register(record.LastPath)
		l.mu.Unlock()

		loaded++
	}

	log.Info().Int("count", loaded).Msg("Devices loaded from persistence")
}

// UpdateDeviceStatus updates the status of a device in the cluster state
func (l *LeaderNode) UpdateDeviceStatus(deviceID string, status string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for path, dev := range l.state.Devices {
		if dev.DeviceID == deviceID || dev.Path == deviceID {
			dev.Status = status
			l.state.Devices[path] = dev
			log.Debug().Str("device_id", deviceID).Str("status", status).Msg("Device status updated")
			return
		}
	}
}

// UpdateDeviceDisabled updates the disabled state of a device
func (l *LeaderNode) UpdateDeviceDisabled(deviceID string, disabled bool, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for path, dev := range l.state.Devices {
		if dev.DeviceID == deviceID || dev.Path == deviceID {
			dev.Disabled = disabled
			dev.DisabledReason = reason
			if disabled {
				dev.Status = "disabled"
			} else {
				dev.Status = "available"
			}
			l.state.Devices[path] = dev
			log.Info().Str("device_id", deviceID).Bool("disabled", disabled).Str("reason", reason).Msg("Device disabled state updated")
			return
		}
	}
}

// UpdateDeviceProtected updates the protected state of a device
func (l *LeaderNode) UpdateDeviceProtected(deviceID string, protected bool, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for path, dev := range l.state.Devices {
		if dev.DeviceID == deviceID || dev.Path == deviceID {
			dev.Protected = protected
			dev.ProtectedReason = reason
			l.state.Devices[path] = dev
			log.Info().Str("device_id", deviceID).Bool("protected", protected).Str("reason", reason).Msg("Device protected state updated")
			return
		}
	}
}

// processDeviceFlashHashes stores flash hash data for a device from peer heartbeat
func (l *LeaderNode) processDeviceFlashHashes(deviceID string, hashes *protocol.DeviceFlashHashes) {
	// Create a job hash record for storage
	// Use device ID as job ID for the "latest" device hashes
	jobHashes := &flashhash.JobFlashHashes{
		JobID:     "device-" + deviceID,
		DeviceID:  deviceID,
		Regions:   hashes.Regions,
		CreatedAt: hashes.UpdatedAt,
	}

	if err := l.store.SaveFlashHashes(jobHashes); err != nil {
		log.Warn().Err(err).Str("device_id", deviceID).Msg("Failed to save device flash hashes")
		return
	}

	log.Debug().
		Str("device_id", deviceID).
		Int("regions", len(hashes.Regions)).
		Msg("Device flash hashes stored from heartbeat")
}

// GetDeviceFlashHashes retrieves the latest flash hashes for a device
func (l *LeaderNode) GetDeviceFlashHashes(deviceID string) (*flashhash.JobFlashHashes, error) {
	// Try to get the device-specific hashes first
	jobID := "device-" + deviceID
	hashes, err := l.store.GetFlashHashes(jobID)
	if err == nil {
		return hashes, nil
	}

	// Fall back to listing hashes for device (may have job-specific hashes)
	hashList, err := l.store.ListFlashHashesForDevice(deviceID)
	if err != nil || len(hashList) == 0 {
		return nil, err
	}

	// Return most recent
	return hashList[0], nil
}

// StoreJobFlashHashes stores flash hashes for a specific job
func (l *LeaderNode) StoreJobFlashHashes(jobID, deviceID string, regions []flashhash.FlashRegionInfo) error {
	hashes := &flashhash.JobFlashHashes{
		JobID:     jobID,
		DeviceID:  deviceID,
		Regions:   regions,
		CreatedAt: time.Now().Format(time.RFC3339),
	}

	return l.store.SaveFlashHashes(hashes)
}

// GetMode returns the current operational mode
func (l *LeaderNode) GetMode() protocol.OperationMode {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.mode
}

// SetMode sets the operational mode and updates discovery state
func (l *LeaderNode) SetMode(mode protocol.OperationMode) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.mode == mode {
		return nil // Already in this mode
	}

	log.Info().Str("mode", string(mode)).Str("node_id", l.id).Msg("Switching operational mode")

	oldMode := l.mode
	l.mode = mode

	// Stop existing mode timer if running
	if l.modeTimer != nil {
		l.modeTimer.Stop()
		l.modeTimer = nil
	}
	if l.modeCancel != nil {
		l.modeCancel()
		l.modeCancel = nil
	}

	switch mode {
	case protocol.ModeDiscovery:
		// Enable discovery
		if l.watcher != nil {
			l.watcher.Resume()
		}
		camera.GetRegistry().Resume()

		// Set timer to auto-switch to operational mode
		duration := l.config.DiscoveryDuration
		if duration == 0 {
			duration = 5 * time.Second // Default 5s
		}
		l.startDiscoveryTimer(duration)

	case protocol.ModeOperational:
		// Disable discovery
		if l.watcher != nil {
			l.watcher.Pause()
		}
		camera.GetRegistry().Pause()

	default:
		log.Warn().Str("mode", string(mode)).Msg("Unknown mode")
		l.mode = oldMode // Revert
		return fmt.Errorf("unknown mode: %s", mode)
	}

	// Update node info in state
	l.state.Nodes[l.id].Mode = mode

	return nil
}

// startDiscoveryTimer starts the timer to auto-switch from discovery to operational mode
func (l *LeaderNode) startDiscoveryTimer(duration time.Duration) {
	ctx, cancel := context.WithCancel(l.ctx)
	l.modeCancel = cancel

	l.modeTimer = time.AfterFunc(duration, func() {
		select {
		case <-ctx.Done():
			return
		default:
			log.Info().Dur("duration", duration).Msg("Discovery duration expired, switching to operational mode")
			l.SetMode(protocol.ModeOperational)
		}
	})

	log.Info().Dur("duration", duration).Msg("Discovery timer started")
}
