// Package boardcam talks to a board that speaks the espbrew camera API over
// HTTP — the API served by the camera_server component in
// repos/s31_c3_flasher (GET /api/v1/cameras, POST /api/v1/cameras/capture).
//
// This is deliberately separate from the other two capture paths in espbrew:
//
//   - the local/webcam path (internal/camera) captures from a USB camera
//     attached to the machine the CLI runs on;
//   - the cluster path (internal/cluster) proxies device/flash/snap ops to a
//     leader node that manages USB-attached devices.
//
// Here the board *is* the camera and is reached directly over its own network
// address (e.g. a Korvo-1 board on Wi-Fi). There is no USB hop and no leader in
// between, so the client talks to the board's HTTP API straight on.
package boardcam

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client is a minimal HTTP client for a board's espbrew camera API.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient returns a Client that targets the board camera API at baseURL
// (e.g. "http://<board-ip>"). The trailing slash is normalised away.
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

// Camera mirrors the JSON shape returned by GET /api/v1/cameras.
type Camera struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Backend     string `json:"backend"`
	Status      string `json:"status"`
	DevicePath  string `json:"device_path"`
	Description string `json:"description"`
}

// List returns the cameras the board reports.
func (c *Client) List() ([]Camera, error) {
	resp, err := c.http.Get(c.baseURL + "/api/v1/cameras")
	if err != nil {
		return nil, fmt.Errorf("board camera list request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, readErr(resp, "list cameras")
	}

	var payload struct {
		Cameras []Camera `json:"cameras"`
		Count   int      `json:"count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("board camera list decode: %w", err)
	}
	return payload.Cameras, nil
}

// CaptureRequest is a single-image capture request. Only Quality is actually
// read by the board; the rest is sent for parity with the espbrew camera API.
type CaptureRequest struct {
	CameraID string
	Width    uint32
	Height   uint32
	Format   string
	Quality  int
}

// CaptureResult is the decoded result of a capture. Data holds the raw JPEG
// bytes (the board sends them base64-encoded inside the JSON payload).
type CaptureResult struct {
	Path      string
	Data      []byte
	Format    string
	Width     int
	Height    int
	Size      int
	Timestamp time.Time
}

// Capture requests a single JPEG from the board and decodes it.
func (c *Client) Capture(req CaptureRequest) (*CaptureResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal capture request: %w", err)
	}

	httpReq, err := http.NewRequest(http.MethodPost, c.baseURL+"/api/v1/cameras/capture", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create capture request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("board capture request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, readErr(resp, "capture")
	}

	var payload struct {
		Path      string          `json:"path"`
		Data      string          `json:"data"` // base64-encoded JPEG
		Format    string          `json:"format"`
		Width     int             `json:"width"`
		Height    int             `json:"height"`
		Size      int             `json:"size"`
		Timestamp json.RawMessage `json:"timestamp"` // board sends milliseconds since epoch
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("board capture decode: %w", err)
	}

	data, err := base64.StdEncoding.DecodeString(payload.Data)
	if err != nil {
		return nil, fmt.Errorf("board capture base64 decode: %w", err)
	}

	return &CaptureResult{
		Path:      payload.Path,
		Data:      data,
		Format:    nonEmpty(payload.Format, "jpeg"),
		Width:     payload.Width,
		Height:    payload.Height,
		Size:      payload.Size,
		Timestamp: parseBoardTimestamp(payload.Timestamp),
	}, nil
}

// readErr turns a non-200 board response into a helpful error, surfacing the
// board's own "error" field when it provides one.
func readErr(resp *http.Response, what string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = resp.Status
	}
	return fmt.Errorf("board %s: %s", what, msg)
}

// parseBoardTimestamp decodes the board's timestamp, which it sends as
// milliseconds since the Unix epoch (a JSON number). It tolerates an RFC3339
// string and falls back to now on anything unexpected.
func parseBoardTimestamp(raw json.RawMessage) time.Time {
	if len(raw) == 0 {
		return time.Now()
	}
	var ms int64
	if err := json.Unmarshal(raw, &ms); err == nil {
		return time.Unix(ms/1000, (ms%1000)*int64(time.Millisecond))
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t
		}
	}
	return time.Now()
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
