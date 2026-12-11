package cluster

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/georgik/espbrew-go/internal/config"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"
)

const (
	defaultMaxRetries  = 3
	defaultRetryDelay  = 1 * time.Second
	defaultHTTPTimeout = 10 * time.Second
	// resetTargetTimeout bounds a target-reset (restart) request.  The node
	// hardware-resets the espbrew-target and waits for it to re-enumerate, which
	// can take a few seconds; this is deliberately generous and one-shot (no retry).
	resetTargetTimeout = 20 * time.Second
)

type Client struct {
	baseURL    string
	httpClient *http.Client
	wsDialer   *websocket.Dialer
	maxRetries int
	retryDelay time.Duration
}

func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
		wsDialer:   &websocket.Dialer{HandshakeTimeout: defaultHTTPTimeout},
		maxRetries: defaultMaxRetries,
		retryDelay: defaultRetryDelay,
	}
}

func (c *Client) SetRetryPolicy(maxRetries int, retryDelay time.Duration) {
	c.maxRetries = maxRetries
	c.retryDelay = retryDelay
}

func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) SetTimeout(timeout time.Duration) {
	c.httpClient.Timeout = timeout
	c.wsDialer.HandshakeTimeout = timeout
}

type RetryableError struct {
	Err error
}

func (r *RetryableError) Error() string {
	return r.Err.Error()
}

func (r *RetryableError) Unwrap() error {
	return r.Err
}

func isRetryable(statusCode int) bool {
	return statusCode >= 500 || statusCode == http.StatusTooManyRequests
}

func (c *Client) doWithRetry(req *http.Request) (*http.Response, error) {
	var lastErr error
	var resp *http.Response

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			// Rewind the request body before resending. net/http only auto-rewinds
			// for its own internal connection reuse, not for a custom retry loop
			// like this one, so without this a retried POST would send
			// "ContentLength=N with Body length 0".
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err == nil {
					req.Body = body
				}
			}
			log.Debug().Int("attempt", attempt).Int("max_retries", c.maxRetries).
				Str("url", req.URL.String()).Msg("Retrying request")
			time.Sleep(c.retryDelay * time.Duration(attempt))
		}

		var err error
		resp, err = c.httpClient.Do(req)
		if err != nil {
			lastErr = &RetryableError{Err: err}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}

		// Drain the response body before (potentially) retrying so the
		// connection can be reused, and keep it so the final error is actionable.
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if !isRetryable(resp.StatusCode) {
			return resp, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
		}

		lastErr = fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	return nil, fmt.Errorf("max retries exceeded: %w", lastErr)
}

type DeviceInfo struct {
	DeviceID   string      `json:"device_id"`
	Path       string      `json:"path"`
	RealPath   string      `json:"real_path,omitempty"`
	VID        string      `json:"vid,omitempty"`
	PID        string      `json:"pid,omitempty"`
	State      DeviceState `json:"status"`
	Connected  bool        `json:"connected,omitempty"`
	NodeID     string      `json:"node_id,omitempty"`
	ChipType   string      `json:"chip_type,omitempty"`
	BoardModel string      `json:"board_model,omitempty"`
	Tags       []string    `json:"tags,omitempty"`
	Aliases    []string    `json:"aliases,omitempty"`
	ReservedBy string      `json:"reserved_by,omitempty"`
}

func (c *Client) ListDevices() ([]DeviceInfo, error) {
	req, err := http.NewRequest("GET", c.baseURL+"/api/v1/devices", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	var devices []DeviceInfo
	if err := json.NewDecoder(resp.Body).Decode(&devices); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return devices, nil
}

func (c *Client) DeleteDevice(deviceID string) error {
	req, err := http.NewRequest("DELETE", c.baseURL+"/api/v1/devices/"+deviceID, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}

	return nil
}

func (c *Client) ProbeDevice(path string) (*DeviceInfo, error) {
	req, err := http.NewRequest("POST", c.baseURL+"/api/v1/devices/probe", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	body, err := json.Marshal(struct {
		Path string `json:"path"`
	}{Path: path})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	var probe struct {
		Status   string `json:"status"`
		DeviceID string `json:"device_id"`
		ChipType string `json:"chip_type"`
		Path     string `json:"path"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&probe); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	if probe.DeviceID == "" && probe.Path == "" {
		return nil, fmt.Errorf("probe: empty response")
	}

	return &DeviceInfo{
		Path:     probe.Path,
		DeviceID: probe.DeviceID,
		ChipType: probe.ChipType,
		NodeID:   probe.DeviceID,
	}, nil
}

func (c *Client) DiscoverDevices(timeout time.Duration, paths []string, save bool) ([]DiscoveredDevice, error) {
	req, err := http.NewRequest("POST", c.baseURL+"/api/v1/devices/discover", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	body, err := json.Marshal(struct {
		Timeout float64  `json:"timeout"`
		Paths   []string `json:"paths"`
		Save    bool     `json:"save"`
	}{Timeout: timeout.Seconds(), Paths: paths, Save: save})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	var respBody struct {
		Status  string             `json:"status"`
		Count   int                `json:"count"`
		Devices []DiscoveredDevice `json:"devices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&respBody); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return respBody.Devices, nil
}

func (c *Client) AddDevice(cfg config.DeviceConfig) (string, error) {
	req, err := http.NewRequest("POST", c.baseURL+"/api/v1/devices/config", nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	body, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))

	resp, err := c.doWithRetry(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}

	var respBody struct {
		DeviceID string `json:"device_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&respBody)
	return respBody.DeviceID, nil
}

func (c *Client) RemoveDevice(match string) error {
	req, err := http.NewRequest("POST", c.baseURL+"/api/v1/devices/remove", nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	body, err := json.Marshal(struct {
		Match string `json:"match"`
	}{Match: match})
	if err != nil {
		return err
	}
	req.Body = io.NopCloser(bytes.NewReader(body))

	resp, err := c.doWithRetry(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("status %d", resp.StatusCode)
	}

	return nil
}

func (c *Client) GetStatus() (*ClusterStatus, error) {
	req, err := http.NewRequest("GET", c.baseURL+"/api/v1/status", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var status ClusterStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &status, nil
}

type ClusterStatus struct {
	NodesCount   int    `json:"nodes_count"`
	DevicesCount int    `json:"devices_count"`
	JobsCount    int    `json:"jobs_count"`
	Role         string `json:"role,omitempty"`
	QueueSize    int    `json:"queue_size,omitempty"`
}

type FlashUploadResponse struct {
	FileID string `json:"file_id"`
	Size   int64  `json:"size"`
}

type FlashSubmitRequest struct {
	DevicePath  string                 `json:"device_path"`
	DeviceAlias string                 `json:"device_alias,omitempty"`
	FileID      string                 `json:"file_id"`
	FirmwareURL string                 `json:"firmware_url,omitempty"`
	Options     map[string]interface{} `json:"options,omitempty"`
	ClientID    string                 `json:"client_id,omitempty"`
	Offset      int                    `json:"offset,omitempty"`
	Erase       bool                   `json:"erase,omitempty"`
	// Diagram is an optional Wokwi diagram.json (board + peripherals) supplied
	// by the flashing project. It overrides the device default for Wokwi sims.
	Diagram string `json:"diagram,omitempty"`
}

type FlashSubmitResponse struct {
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	DevicePath string `json:"device_path"`
}

// EraseSubmitRequest represents a request to erase flash memory
type EraseSubmitRequest struct {
	DevicePath  string `json:"device_path"`
	DeviceAlias string `json:"device_alias,omitempty"`
	Address     uint32 `json:"address,omitempty"`
	Size        uint32 `json:"size,omitempty"`
	EraseAll    bool   `json:"erase_all"`
	ClientID    string `json:"client_id,omitempty"`
}

// EraseSubmitResponse represents the response from an erase job submission
type EraseSubmitResponse struct {
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	DevicePath string `json:"device_path"`
}

// PowerDeviceRequest requests a manual power up/down of a power-managed board.
type PowerDeviceRequest struct {
	DeviceAlias string `json:"device_alias,omitempty"`
	State       string `json:"state"` // "on" or "off"
}

// PowerDeviceResponse reports the outcome of a manual power request.
type PowerDeviceResponse struct {
	Device   string `json:"device"`
	Path     string `json:"path"`
	Power    bool   `json:"power"`    // true = powered on, false = powered off
	Sleeping bool   `json:"sleeping"` // current power state on the leader
}

// ResetTargetResponse reports the outcome of a target-reset (restart) request.
// The espbrew-node hardware-resets the espbrew-target attached to its USB host
// port and returns synchronously.
type ResetTargetResponse struct {
	Status  string `json:"status"`  // "ok" on success
	Message string `json:"message"` // human-readable detail
	Error   string `json:"error,omitempty"`
}

// ReadFlashRequest represents a request to read flash memory
type ReadFlashRequest struct {
	DevicePath string `json:"device_path"`
	Address    uint32 `json:"address"`
	Size       uint32 `json:"size"`
	ClientID   string `json:"client_id,omitempty"`
}

// ReadFlashResponse represents the response from a read flash request
type ReadFlashResponse struct {
	JobID       string `json:"job_id"`
	Status      string `json:"status"` // pending, running, completed, failed
	Size        int64  `json:"size"`
	DownloadURL string `json:"download_url,omitempty"`
	Error       string `json:"error,omitempty"`
}

func (c *Client) UploadFirmware(filePath string) (*FlashUploadResponse, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open file: %w", err)
	}
	defer file.Close()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("firmware", filePath)
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}

	_, err = io.Copy(part, file)
	if err != nil {
		return nil, fmt.Errorf("copy file: %w", err)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close writer: %w", err)
	}

	req, err := http.NewRequest("POST", c.baseURL+"/api/v1/flash/upload", &body)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var uploadResp FlashUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&uploadResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &uploadResp, nil
}

// UploadFirmwareBytes uploads an in-memory firmware blob to the cluster's flash
// upload endpoint. It is the byte-level counterpart to UploadFirmware and lets
// callers (e.g. the ELF path in runFlashRemote) convert a file on the fly and
// upload the converted bytes instead of the raw file. `name` is the form-field
// filename reported to the server.
func (c *Client) UploadFirmwareBytes(name string, data []byte) (*FlashUploadResponse, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("firmware", name)
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}

	if _, err := part.Write(data); err != nil {
		return nil, fmt.Errorf("copy firmware: %w", err)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close writer: %w", err)
	}

	req, err := http.NewRequest("POST", c.baseURL+"/api/v1/flash/upload", &body)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var uploadResp FlashUploadResponse
	if err := json.NewDecoder(resp.Body).Decode(&uploadResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &uploadResp, nil
}

func (c *Client) SubmitFlash(req FlashSubmitRequest) (*FlashSubmitResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequest("POST", c.baseURL+"/api/v1/flash", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doWithRetry(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var flashResp FlashSubmitResponse
	if err := json.NewDecoder(resp.Body).Decode(&flashResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &flashResp, nil
}

func (c *Client) SubmitErase(req EraseSubmitRequest) (*EraseSubmitResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequest("POST", c.baseURL+"/api/v1/flash/erase", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doWithRetry(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var eraseResp EraseSubmitResponse
	if err := json.NewDecoder(resp.Body).Decode(&eraseResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &eraseResp, nil
}

// PowerDevice requests the leader to switch a power-managed board's hub port on
// or off. The client sends only the alias; the leader resolves it server-side.
func (c *Client) PowerDevice(alias string, on bool) (*PowerDeviceResponse, error) {
	state := "off"
	if on {
		state = "on"
	}
	body, err := json.Marshal(PowerDeviceRequest{DeviceAlias: alias, State: state})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequest("POST", c.baseURL+"/api/v1/devices/"+url.PathEscape(alias)+"/power", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doWithRetry(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var powerResp PowerDeviceResponse
	if err := json.NewDecoder(resp.Body).Decode(&powerResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &powerResp, nil
}

// ResetTarget hardware-resets (restarts) the espbrew-target attached to an
// espbrew-node.  The node performs the reset synchronously and returns the
// outcome, so this call blocks until the target has been reset (or it fails).
//
// This deliberately does NOT use doWithRetry: a reset is a one-shot action, and
// retrying a failed reset (e.g. "no target connected") would just re-trigger it
// pointlessly.  The node can take a few seconds to reset + re-enumerate the
// target, so the request carries a generous context deadline.
func (c *Client) ResetTarget() (*ResetTargetResponse, error) {
	httpReq, err := http.NewRequest("POST", c.baseURL+"/api/v1/target/reset", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	// Reset is a one-shot, potentially slow operation (the node hardware-resets
	// the target and waits for it to re-enumerate).  Use a dedicated client with
	// a generous timeout rather than the shared default, and do NOT retry.
	resetClient := &http.Client{Timeout: resetTargetTimeout}
	resp, err := resetClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(resp.Body)
	var resetResp ResetTargetResponse
	_ = json.Unmarshal(bodyBytes, &resetResp)

	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(resetResp.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(bodyBytes))
		}
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, msg)
	}

	return &resetResp, nil
}

// ReadFlash submits a flash read job to the cluster
func (c *Client) ReadFlash(req ReadFlashRequest) (*ReadFlashResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequest("POST", c.baseURL+"/api/v1/flash/read", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doWithRetry(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var readResp ReadFlashResponse
	if err := json.NewDecoder(resp.Body).Decode(&readResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &readResp, nil
}

// GetReadFlashStatus retrieves the status of a read flash job
func (c *Client) GetReadFlashStatus(jobID string) (*ReadFlashResponse, error) {
	req, err := http.NewRequest("GET", c.baseURL+"/api/v1/flash/read/"+jobID, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var statusResp ReadFlashResponse
	if err := json.NewDecoder(resp.Body).Decode(&statusResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &statusResp, nil
}

// DownloadReadFlash downloads the flash read data
func (c *Client) DownloadReadFlash(jobID string) ([]byte, error) {
	req, err := http.NewRequest("GET", c.baseURL+"/api/v1/flash/download/"+jobID, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	return io.ReadAll(resp.Body)
}

// ClientJobStatus is the pollable status of a cluster job, returned by GetJob. It is
// a lightweight projection of the internal Job used by the batch/manifest flash
// flow to wait for submitted jobs without streaming the progress WebSocket.
type ClientJobStatus struct {
	JobID    string
	Status   string
	Progress int
	Error    string
}

// GetJob fetches the current status of a job via GET /api/v1/jobs/{id}. The
// leader exposes each queued/running/completed job this way, so the batch
// command can poll until a job reaches a terminal state (completed/failed).
func (c *Client) GetJob(jobID string) (*ClientJobStatus, error) {
	req, err := http.NewRequest("GET", c.baseURL+"/api/v1/jobs/"+jobID, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	var statusResp struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Progress int    `json:"progress"`
		Error    string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&statusResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &ClientJobStatus{
		JobID:    statusResp.ID,
		Status:   statusResp.Status,
		Progress: statusResp.Progress,
		Error:    statusResp.Error,
	}, nil
}

func (c *Client) CancelJob(jobID string) error {
	req, err := http.NewRequest("DELETE", c.baseURL+"/api/v1/jobs/"+jobID, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

type ProgressMessage struct {
	Type     string `json:"type"`
	JobID    string `json:"job_id,omitempty"`
	Progress int    `json:"progress,omitempty"`
	Status   string `json:"status,omitempty"`
	Error    string `json:"error,omitempty"`
	// Line carries a slice of the S31 node's own log output (its `[flash]`
	// trace), streamed over the same progress WebSocket so the operator sees
	// both the espbrew client and the S31 in one console.
	Line string `json:"line,omitempty"`
}

type ProgressClient struct {
	conn      *websocket.Conn
	url       string
	jobID     string
	mu        sync.Mutex
	closeChan chan struct{}
}

func (c *Client) ConnectProgress(jobID string) (*ProgressClient, error) {
	return c.ConnectProgressWithContext(context.Background(), jobID)
}

func (c *Client) ConnectProgressWithContext(ctx context.Context, jobID string) (*ProgressClient, error) {
	wsURL := c.baseURL
	if len(wsURL) >= 4 && wsURL[:4] == "http" {
		wsURL = "ws" + wsURL[4:]
	}
	wsURL += fmt.Sprintf("/api/v1/flash/%s/progress", jobID)

	var conn *websocket.Conn
	var err error

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			log.Debug().Int("attempt", attempt).Str("url", wsURL).Msg("Retrying WebSocket connection")
			time.Sleep(c.retryDelay * time.Duration(attempt))
		}

		conn, _, err = c.wsDialer.DialContext(ctx, wsURL, nil)
		if err == nil {
			break
		}
	}

	if err != nil {
		return nil, fmt.Errorf("dial websocket: %w", err)
	}

	return &ProgressClient{
		conn:      conn,
		url:       wsURL,
		jobID:     jobID,
		closeChan: make(chan struct{}),
	}, nil
}

func (p *ProgressClient) Stream(callback func(ProgressMessage)) error {
	defer close(p.closeChan)
	defer p.conn.Close()

	for {
		p.mu.Lock()
		msg := ProgressMessage{}
		err := p.conn.ReadJSON(&msg)
		p.mu.Unlock()

		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				return nil
			}
			return fmt.Errorf("read message: %w", err)
		}

		if callback != nil {
			callback(msg)
		}

		if msg.Type == "complete" {
			if msg.Status == "failed" {
				return fmt.Errorf("job failed: %s", msg.Error)
			}
			return nil
		}
	}
}

func (p *ProgressClient) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.conn != nil {
		return p.conn.Close()
	}
	return nil
}

// SnapRequest represents a request to execute a device snapshot via cluster API.
type SnapRequest struct {
	DeviceID    string `json:"device_id"`    // Device identifier (device_id, MAC, or path)
	Duration    int    `json:"duration"`     // Monitor duration in seconds
	CameraID    string `json:"camera_id"`    // Camera device identifier (optional)
	Firmware    string `json:"firmware"`     // Firmware path on server (or file_id reference)
	ForceFlash  bool   `json:"force_flash"`  // Force flash even if hash matches
	SkipFlash   bool   `json:"skip_flash"`   // Skip flashing entirely
	Framebuffer bool   `json:"framebuffer"`  // Watch the log for the esp_lcd_screenshot dump
	SkipCapture bool   `json:"skip_capture"` // Skip camera capture (framebuffer/log only)
	SkipMonitor bool   `json:"skip_monitor"` // Skip serial monitoring
}

// SnapResponse represents the response from a cluster snap operation.
type SnapResponse struct {
	SnapID          string           `json:"snap_id"`  // Unique snapshot identifier
	Status          string           `json:"status"`   // Operation status (success, partial, failed)
	Error           string           `json:"error"`    // Error message if failed
	ImageData       []byte           `json:"-"`        // Raw image data (not in JSON)
	FramebufferData []byte           `json:"-"`        // Extracted framebuffer PNG (not in JSON)
	Metadata        *SnapMetadata    `json:"metadata"` // Snapshot metadata
	Logs            []SerialLogEntry `json:"-"`        // Serial log entries (not in JSON)
}

// SerialLogEntry represents a single line from the serial monitor.
type SerialLogEntry struct {
	Timestamp time.Time `json:"timestamp"`        // When the log entry was received
	Message   string    `json:"message"`          // The log message content
	Level     string    `json:"level,omitempty"`  // Log level (info, warn, error, debug)
	Source    string    `json:"source,omitempty"` // Source of the log entry
}

// SnapMetadata contains descriptive information about a cluster snapshot.
type SnapMetadata struct {
	Timestamp      time.Time `json:"timestamp"`       // When the snapshot was created
	Duration       int64     `json:"duration_ms"`     // How long the snapshot took (milliseconds)
	DevicePath     string    `json:"device_path"`     // Serial port path
	DeviceNode     string    `json:"device_node"`     // Cluster node that owns the device
	FlashEnabled   bool      `json:"flash_enabled"`   // Whether flashing was performed
	MonitorEnabled bool      `json:"monitor_enabled"` // Whether serial monitoring was enabled
	CaptureEnabled bool      `json:"capture_enabled"` // Whether camera capture was enabled
	LogEntryCount  int       `json:"log_entry_count"` // Number of log lines captured
	ImageSize      int       `json:"image_size"`      // Size of captured image in bytes

	FramebufferWidth  int    `json:"framebuffer_width,omitempty"`  // Framebuffer width in pixels (0 if none captured)
	FramebufferHeight int    `json:"framebuffer_height,omitempty"` // Framebuffer height in pixels
	FramebufferFourcc string `json:"framebuffer_fourcc,omitempty"` // Pixel format (e.g. RGBL)
	FramebufferPNG    int    `json:"framebuffer_png_size"`         // Size of the encoded PNG in bytes
}

// ExecuteSnap submits a snap request to the cluster and returns the response.
func (c *Client) ExecuteSnap(req SnapRequest) (*SnapResponse, error) {
	// Build request URL with device ID as query parameter (avoids URL encoding issues with device paths)
	url := fmt.Sprintf("%s/api/v1/devices/snap?device_id=%s", c.baseURL, url.QueryEscape(req.DeviceID))

	// Marshal request body (keep for retries)
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	// Execute with retry - recreate request body each time
	var lastErr error
	var resp *http.Response
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			log.Debug().Int("attempt", attempt).Int("max_retries", c.maxRetries).
				Str("url", url).Msg("Retrying snap request")
			time.Sleep(c.retryDelay * time.Duration(attempt))
		}

		// Create fresh request with new body for each attempt
		httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err = c.httpClient.Do(httpReq)
		if err != nil {
			lastErr = &RetryableError{Err: err}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// Success - check status code
			if resp.StatusCode != http.StatusOK {
				bodyBytes, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(bodyBytes))
			}

			// Read entire response body to ensure connection is properly closed
			bodyBytes, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				resp.Body.Close()
				return nil, fmt.Errorf("read response body: %w", readErr)
			}
			resp.Body.Close()

			// Decode response
			var snapResp struct {
				SnapID string                 `json:"snap_id"`
				Status string                 `json:"status"`
				Error  string                 `json:"error,omitempty"`
				Result map[string]interface{} `json:"result,omitempty"`
			}
			if err := json.Unmarshal(bodyBytes, &snapResp); err != nil {
				return nil, fmt.Errorf("decode response: %w", err)
			}

			// Build response
			response := &SnapResponse{
				SnapID: snapResp.SnapID,
				Status: snapResp.Status,
				Error:  snapResp.Error,
			}

			// Extract metadata, image data, and logs from result if available
			if snapResp.Result != nil {
				response.Metadata = extractSnapMetadata(snapResp.Result)
				response.ImageData = extractSnapImageData(snapResp.Result)
				response.FramebufferData = extractSnapFramebufferData(snapResp.Result)
				response.Logs = extractSnapLogs(snapResp.Result)
			}

			return response, nil
		}

		if !isRetryable(resp.StatusCode) {
			bodyBytes, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(bodyBytes))
		}

		resp.Body.Close()
		lastErr = fmt.Errorf("status %d", resp.StatusCode)
	}

	return nil, fmt.Errorf("request failed: %w", lastErr)
}

// extractSnapMetadata extracts snap metadata from the result map.
func extractSnapMetadata(result map[string]interface{}) *SnapMetadata {
	metadata := &SnapMetadata{}

	if m, ok := result["metadata"].(map[string]interface{}); ok {
		// Extract timestamp
		if ts, ok := m["timestamp"].(string); ok {
			metadata.Timestamp, _ = time.Parse(time.RFC3339, ts)
		}

		// Extract duration
		if dur, ok := m["duration_ms"].(float64); ok {
			metadata.Duration = int64(dur)
		}

		// Extract device path
		if dp, ok := m["device_path"].(string); ok {
			metadata.DevicePath = dp
		}

		// Extract device node
		if dn, ok := m["device_node"].(string); ok {
			metadata.DeviceNode = dn
		}

		// Extract flash enabled
		if fe, ok := m["flash_enabled"].(bool); ok {
			metadata.FlashEnabled = fe
		}

		// Extract monitor enabled
		if me, ok := m["monitor_enabled"].(bool); ok {
			metadata.MonitorEnabled = me
		}

		// Extract capture enabled
		if ce, ok := m["capture_enabled"].(bool); ok {
			metadata.CaptureEnabled = ce
		}

		// Extract log entry count
		if lec, ok := m["log_entry_count"].(float64); ok {
			metadata.LogEntryCount = int(lec)
		}

		// Extract image size
		if is, ok := m["image_size"].(float64); ok {
			metadata.ImageSize = int(is)
		}

		// Extract framebuffer info
		if fw, ok := m["framebuffer_width"].(float64); ok {
			metadata.FramebufferWidth = int(fw)
		}
		if fh, ok := m["framebuffer_height"].(float64); ok {
			metadata.FramebufferHeight = int(fh)
		}
		if ff, ok := m["framebuffer_fourcc"].(string); ok {
			metadata.FramebufferFourcc = ff
		}
		if fs, ok := m["framebuffer_png_size"].(float64); ok {
			metadata.FramebufferPNG = int(fs)
		}
	}

	return metadata
}

// extractSnapImageData extracts and decodes base64 image data from result map.
func extractSnapImageData(result map[string]interface{}) []byte {
	if imgB64, ok := result["image_base64"].(string); ok && imgB64 != "" {
		// Decode base64 image data
		data, err := base64.StdEncoding.DecodeString(imgB64)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to decode base64 image data")
			return nil
		}
		return data
	}
	return nil
}

// extractSnapFramebufferData extracts and decodes the framebuffer PNG from the
// result map (produced from the esp_lcd_screenshot serial dump).
func extractSnapFramebufferData(result map[string]interface{}) []byte {
	fb, ok := result["framebuffer"].(map[string]interface{})
	if !ok {
		return nil
	}
	fbB64, ok := fb["framebuffer_base64"].(string)
	if !ok || fbB64 == "" {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(fbB64)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to decode base64 framebuffer data")
		return nil
	}
	return data
}

// extractSnapLogs extracts serial log entries from result map.
func extractSnapLogs(result map[string]interface{}) []SerialLogEntry {
	if logsRaw, ok := result["logs"].([]interface{}); ok && logsRaw != nil {
		logs := make([]SerialLogEntry, 0, len(logsRaw))
		for _, logEntry := range logsRaw {
			if entryMap, ok := logEntry.(map[string]interface{}); ok {
				entry := SerialLogEntry{}

				// Extract timestamp
				if ts, ok := entryMap["timestamp"].(string); ok {
					entry.Timestamp, _ = time.Parse(time.RFC3339, ts)
				}

				// Extract message
				if msg, ok := entryMap["message"].(string); ok {
					entry.Message = msg
				}

				// Extract optional fields
				if level, ok := entryMap["level"].(string); ok {
					entry.Level = level
				}
				if source, ok := entryMap["source"].(string); ok {
					entry.Source = source
				}

				logs = append(logs, entry)
			}
		}
		return logs
	}
	return nil
}

// FlashHashCheckRequest represents a flash hash check request.
type FlashHashCheckRequest struct {
	Firmware string `json:"firmware"` // Firmware path to check
	Chip     string `json:"chip"`     // Chip type (optional, default: esp32s3)
}

// FlashHashCheckResponse represents the response from a flash hash check.
type FlashHashCheckResponse struct {
	DeviceID      string `json:"device_id"`
	Match         bool   `json:"match"`
	DeviceHash    string `json:"device_hash,omitempty"`
	FirmwareHash  string `json:"firmware_hash,omitempty"`
	FlashRequired bool   `json:"flash_required"`
	Status        string `json:"status"` // "checked", "error"
	Error         string `json:"error,omitempty"`
}

// CheckFlashHash checks if the device flash matches the firmware hash.
func (c *Client) CheckFlashHash(deviceID string, req FlashHashCheckRequest) (*FlashHashCheckResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/devices/%s/flash-hash", c.baseURL, url.PathEscape(deviceID))
	httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doWithRetry(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var hashResp FlashHashCheckResponse
	if err := json.NewDecoder(resp.Body).Decode(&hashResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &hashResp, nil
}

// CameraInfo represents camera information from the cluster.
type CameraInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Backend     string `json:"backend"`
	Status      string `json:"status"`
	DevicePath  string `json:"device_path"`
	Description string `json:"description"`
}

// ListCameras retrieves available cameras from the cluster.
func (c *Client) ListCameras() ([]CameraInfo, error) {
	url := fmt.Sprintf("%s/api/v1/cameras", c.baseURL)
	httpReq, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.doWithRetry(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var result struct {
		Cameras []CameraInfo `json:"cameras"`
		Count   int          `json:"count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return result.Cameras, nil
}

// CameraCaptureRequest represents a request to capture an image from a camera.
type CameraCaptureRequest struct {
	CameraID string `json:"camera_id"`
	Width    uint32 `json:"width"`
	Height   uint32 `json:"height"`
	Format   string `json:"format"`
	Quality  int    `json:"quality"`
	Preview  bool   `json:"preview"`
}

// CameraCaptureResult represents the result of a camera capture.
type CameraCaptureResult struct {
	Path      string    `json:"path"`
	Data      []byte    `json:"data"`
	Format    string    `json:"format"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Size      int       `json:"size"`
	Timestamp time.Time `json:"timestamp"`
}

// CaptureImage captures an image from a camera on the cluster.
func (c *Client) CaptureImage(req CameraCaptureRequest) (*CameraCaptureResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/cameras/capture", c.baseURL)
	httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doWithRetry(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var result struct {
		Path      string      `json:"path"`
		Data      []byte      `json:"data"`
		Format    string      `json:"format"`
		Width     int         `json:"width"`
		Height    int         `json:"height"`
		Size      int         `json:"size"`
		Timestamp interface{} `json:"timestamp"` // Can be string (RFC3339) or number (unix timestamp)
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	var timestamp time.Time
	switch v := result.Timestamp.(type) {
	case string:
		timestamp, _ = time.Parse(time.RFC3339, v)
		if timestamp.IsZero() {
			timestamp = time.Now()
		}
	case float64:
		timestamp = time.Unix(int64(v), 0)
	case int64:
		timestamp = time.Unix(v, 0)
	default:
		timestamp = time.Now()
	}

	return &CameraCaptureResult{
		Path:      result.Path,
		Data:      result.Data,
		Format:    result.Format,
		Width:     result.Width,
		Height:    result.Height,
		Size:      result.Size,
		Timestamp: timestamp,
	}, nil
}

// DownloadCapture downloads a capture file from the cluster by path.
// The path should be relative to the cluster's captures directory.
func (c *Client) DownloadCapture(capturePath string) ([]byte, error) {
	// Build full URL for the capture file
	url := c.baseURL + capturePath

	httpReq, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("download failed: status %d: %s", resp.StatusCode, string(body))
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	return data, nil
}
