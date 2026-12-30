package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// Progress output modes for flash/erase operations.
//
// espbrew renders progress differently depending on who is watching:
//
//	bar    — an animated \r progress bar (human at a terminal)
//	lines  — one plain line per state change, no redraw ticks
//	json   — one JSON object per event on stdout (agents / CI parsers)
//	off    — no progress output at all
//
// Resolution order (resolveProgressMode), mirroring how terraform/gh/docker
// resolve output style — an explicit knob always wins, then auto-detection:
//
//  1. explicit --progress flag
//  2. ESPBREW_PROGRESS environment variable
//  3. CI mode (--ci / CI env / --quiet) -> lines
//  4. stdout is a TTY -> bar
//  5. otherwise (pipe / agent / CI harness) -> lines
//
// The auto-default (step 5) is the point of the whole feature: an agent or CI
// job driving espbrew through a pipe gets clean, structured output without
// changing its invocation, while a human at a console keeps the bar.
const (
	ProgressAuto  = "auto"
	ProgressBars  = "bar"
	ProgressJSON  = "json"
	ProgressLines = "lines"
	ProgressOff   = "off"
)

// progressOpts holds the resolved --progress flag value. Bound to a persistent
// flag on rootCmd in main.go so every subcommand honours it.
var progressOpts struct {
	mode string
}

// isStdoutTTY reports whether stdout is a terminal. It is a package var so
// tests can inject a fake; production code calls term.IsTerminal.
var isStdoutTTY = func() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}

// progressWriter is the destination for progress events. It defaults to
// os.Stdout (machine-readable events belong on stdout; human/agent logs stay
// on stderr via zerolog). Tests replace it with a buffer.
var progressWriter io.Writer = os.Stdout

// progressMu serializes writes to progressWriter: batch flashing runs boards
// in parallel goroutines, and without it concurrent writes could interleave
// mid-line.
var progressMu sync.Mutex

// validProgressMode reports whether s is a recognised progress mode (other
// than "auto", which is the default sentinel).
func validProgressMode(s string) bool {
	switch s {
	case ProgressBars, ProgressJSON, ProgressLines, ProgressOff:
		return true
	}
	return false
}

// resolveProgressMode computes the effective progress output mode from the
// flag, environment, CI detection and TTY state (see the precedence list on
// the mode constants above).
func resolveProgressMode() string {
	if validProgressMode(progressOpts.mode) {
		return progressOpts.mode
	}
	if env := strings.TrimSpace(os.Getenv("ESPBREW_PROGRESS")); validProgressMode(env) {
		return env
	}
	if ciModeEnabled() {
		return ProgressLines
	}
	if isStdoutTTY() {
		return ProgressBars
	}
	return ProgressLines
}

// progressEvent is one machine-readable progress event. The JSON field names
// match the schema requested in wiki/agent-friendly-progress-output.md.
type progressEvent struct {
	Event      string `json:"event"`
	Image      string `json:"image,omitempty"`
	Target     string `json:"target,omitempty"`
	Index      int    `json:"index,omitempty"`
	Total      int    `json:"total,omitempty"`
	Percent    int    `json:"percent,omitempty"`
	State      string `json:"state,omitempty"`
	JobID      string `json:"job_id,omitempty"`
	OK         *bool  `json:"ok,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Error      string `json:"error,omitempty"`
	Images     int    `json:"images,omitempty"`
}

// progressLineState remembers the last line emitted for an image so lines mode
// only prints on a real state change (or every 10%), never on every redraw
// tick. Reset by resetProgressThrottle at the start of each flash operation.
type progressLineState struct {
	state   string
	bucket  int // percent / 10
	printed bool
}

var progressThrottle = map[string]*progressLineState{}

// resetProgressThrottle clears per-image line throttling state. Called at the
// start of a flash/erase operation so a repeated run re-emits from scratch.
func resetProgressThrottle() {
	progressMu.Lock()
	defer progressMu.Unlock()
	progressThrottle = map[string]*progressLineState{}
}

// emitProgress renders one event according to the resolved mode. It is the
// single funnel for all progress output.
func emitProgress(ev progressEvent) {
	mode := resolveProgressMode()
	if mode == ProgressOff {
		return
	}

	progressMu.Lock()
	defer progressMu.Unlock()

	switch mode {
	case ProgressJSON:
		emitProgressJSON(ev)
	case ProgressLines:
		emitProgressLines(ev)
	case ProgressBars:
		emitProgressBars(ev)
	}
}

func emitProgressJSON(ev progressEvent) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	fmt.Fprintln(progressWriter, string(data))
}

// emitProgressLines prints one plain line per state change. Progress ticks are
// throttled (state change or every 10%); terminal events always print.
func emitProgressLines(ev progressEvent) {
	switch ev.Event {
	case "image_progress":
		key := ev.Image
		if key == "" {
			key = ev.Target
		}
		st := progressThrottle[key]
		if st == nil {
			st = &progressLineState{}
			progressThrottle[key] = st
		}
		bucket := ev.Percent / 10
		changed := st.state != ev.State
		if st.printed && !changed && bucket == st.bucket {
			return // no state change and same 10% bucket: suppress the tick
		}
		st.state = ev.State
		st.bucket = bucket
		st.printed = true
		label := ev.Image
		if ev.Target != "" && ev.Image != "" {
			label = ev.Target + "/" + ev.Image
		} else if ev.Target != "" {
			label = ev.Target
		}
		fmt.Fprintf(progressWriter, "%s: %d%% %s\n", label, ev.Percent, ev.State)
	case "image_done":
		label := ev.Image
		if ev.Target != "" && ev.Image != "" {
			label = ev.Target + "/" + ev.Image
		} else if ev.Target != "" {
			label = ev.Target
		}
		if ev.OK != nil && *ev.OK {
			fmt.Fprintf(progressWriter, "✓ %s: flashed in %s\n", label, (time.Duration(ev.DurationMS) * time.Millisecond).Round(time.Millisecond))
		} else {
			fmt.Fprintf(progressWriter, "✗ %s: flash failed: %s\n", label, ev.Error)
		}
	case "flash_error":
		fmt.Fprintf(progressWriter, "✗ %s: %s\n", ev.Image, ev.Error)
	}
	// job_submitted / flash_complete carry no extra line in lines mode: the
	// per-image lines already tell the story, and zerolog logs the job id.
	// (flash_complete is emitted as a JSON event for agents that want a single
	// terminal marker.)
}

// emitProgressBars renders the animated bar for progress ticks and a newline +
// result line for terminal events, reproducing the pre-feature interactive
// experience exactly.
func emitProgressBars(ev progressEvent) {
	switch ev.Event {
	case "image_progress":
		const barWidth = 40
		filled := int(float64(ev.Percent) / 100.0 * float64(barWidth))
		if filled > barWidth {
			filled = barWidth
		}
		bar := strings.Repeat("=", filled) + strings.Repeat(" ", barWidth-filled)
		status := ev.Image
		if ev.State != "" {
			if status != "" {
				status += ": "
			}
			status += ev.State
		}
		fmt.Fprintf(progressWriter, "\r[%s] %d%% %s", bar, ev.Percent, status)
	case "image_done":
		label := ev.Image
		if ev.Target != "" && ev.Image != "" {
			label = ev.Target + "/" + ev.Image
		} else if ev.Target != "" {
			label = ev.Target
		}
		if ev.OK != nil && *ev.OK {
			fmt.Fprintf(progressWriter, "\n✓ %s flashed successfully\n", label)
		} else {
			fmt.Fprintf(progressWriter, "\n✗ %s flash failed: %s\n", label, ev.Error)
		}
	}
	// flash_complete is intentionally silent in bar mode: the per-image
	// image_done lines already carry the result, and an extra "All N images"
	// line would be redundant. It is still emitted as a JSON event (and is a
	// no-op in lines mode) so agents get a single terminal marker.
}

// --- High-level event helpers used by the flash/erase call sites ---

// progressJobSubmitted announces that a flash job was submitted for an image.
func progressJobSubmitted(image, target string, index, total int, jobID string) {
	emitProgress(progressEvent{
		Event: "job_submitted", Image: image, Target: target,
		Index: index, Total: total, JobID: jobID,
	})
}

// progressImage reports a progress tick for an image.
func progressImage(image, target string, index, total, percent int, state string) {
	emitProgress(progressEvent{
		Event: "image_progress", Image: image, Target: target,
		Index: index, Total: total, Percent: percent, State: state,
	})
}

// progressImageDone reports the terminal state of a single image.
func progressImageDone(image, target string, index, total int, ok bool, d time.Duration, errMsg string) {
	emitProgress(progressEvent{
		Event: "image_done", Image: image, Target: target,
		Index: index, Total: total, OK: &ok,
		DurationMS: d.Milliseconds(), Error: errMsg,
	})
}

// progressFlashComplete reports that a whole flash operation finished.
func progressFlashComplete(images int, ok bool) {
	emitProgress(progressEvent{Event: "flash_complete", Images: images, OK: &ok})
}

// progressFlashError reports a fatal error for an image.
func progressFlashError(image, target string, errMsg string) {
	emitProgress(progressEvent{Event: "flash_error", Image: image, Target: target, Error: errMsg})
}
