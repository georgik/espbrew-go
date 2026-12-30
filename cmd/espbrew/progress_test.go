package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetProgressState restores every global the progress emitter touches to a
// known zero state, so tests are hermetic and machine-independent (no real
// TTY, no ambient CI env, no leaked writer).
func resetProgressState(t *testing.T) *bytes.Buffer {
	t.Helper()
	resetCIOpts()

	savedMode := progressOpts.mode
	savedTTY := isStdoutTTY
	savedWriter := progressWriter
	savedThrottle := progressThrottle
	savedEnv, hadEnv := os.LookupEnv("ESPBREW_PROGRESS")

	t.Cleanup(func() {
		progressOpts.mode = savedMode
		isStdoutTTY = savedTTY
		progressWriter = savedWriter
		progressThrottle = savedThrottle
		if hadEnv {
			os.Setenv("ESPBREW_PROGRESS", savedEnv)
		} else {
			os.Unsetenv("ESPBREW_PROGRESS")
		}
	})

	// Clear the ambient env var so each test controls it explicitly.
	os.Unsetenv("ESPBREW_PROGRESS")
	progressOpts.mode = ProgressAuto
	progressThrottle = map[string]*progressLineState{}
	buf := &bytes.Buffer{}
	progressWriter = buf
	return buf
}

func TestResolveProgressMode(t *testing.T) {
	cases := []struct {
		name   string
		flag   string
		env    string
		ci     bool
		tty    bool
		want   string
		setEnv bool
		setCI  bool
		setTTY bool
	}{
		{name: "explicit bar wins", flag: ProgressBars, tty: false, want: ProgressBars, setTTY: true},
		{name: "explicit json wins", flag: ProgressJSON, tty: true, want: ProgressJSON, setTTY: true},
		{name: "explicit lines wins", flag: ProgressLines, tty: true, want: ProgressLines, setTTY: true},
		{name: "explicit off wins", flag: ProgressOff, tty: true, want: ProgressOff, setTTY: true},
		{name: "invalid flag falls through to tty bar", flag: "bogus", tty: true, want: ProgressBars, setTTY: true},
		{name: "env var used when flag is auto", flag: ProgressAuto, env: ProgressJSON, want: ProgressJSON, setEnv: true},
		{name: "flag beats env var", flag: ProgressLines, env: ProgressJSON, want: ProgressLines, setEnv: true},
		{name: "invalid env falls through", flag: ProgressAuto, env: "nope", want: ProgressLines, setEnv: true, tty: false, setTTY: true},
		{name: "CI mode -> lines", ci: true, tty: true, want: ProgressLines, setCI: true, setTTY: true},
		{name: "TTY -> bar", tty: true, want: ProgressBars, setTTY: true},
		{name: "non-TTY -> lines", tty: false, want: ProgressLines, setTTY: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := resetProgressState(t)
			_ = buf
			progressOpts.mode = tc.flag
			if tc.setEnv {
				os.Setenv("ESPBREW_PROGRESS", tc.env)
			}
			// Every case runs inside withCIEnv, which snapshots and clears all
			// known CI env keys first: without it, the ambient CI environment
			// (GITHUB_ACTIONS/CI on a runner) leaks into ciModeEnabled() and
			// breaks the TTY->bar cases when the suite runs inside a pipeline.
			env := map[string]string(nil)
			if tc.setCI {
				env = map[string]string{"CI": "true"}
			}
			withCIEnv(t, env, func() {
				if tc.setTTY {
					isStdoutTTY = func() bool { return tc.tty }
				}
				assert.Equal(t, tc.want, resolveProgressMode())
			})
		})
	}
}

func TestEmitProgress_JSON(t *testing.T) {
	buf := resetProgressState(t)
	progressOpts.mode = ProgressJSON

	ok := true
	emitProgress(progressEvent{Event: "job_submitted", Image: "app.bin", Target: "dev", Index: 3, Total: 3, JobID: "j1"})
	emitProgress(progressEvent{Event: "image_progress", Image: "app.bin", Target: "dev", Index: 3, Total: 3, Percent: 100, State: "done"})
	emitProgress(progressEvent{Event: "image_done", Image: "app.bin", Target: "dev", Index: 3, Total: 3, OK: &ok, DurationMS: 7213})
	emitProgress(progressEvent{Event: "flash_complete", Images: 3, OK: &ok})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 4, "one JSON object per event")

	var ev0 progressEvent
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &ev0))
	assert.Equal(t, "job_submitted", ev0.Event)
	assert.Equal(t, "app.bin", ev0.Image)
	assert.Equal(t, "j1", ev0.JobID)

	var ev1 progressEvent
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &ev1))
	assert.Equal(t, "image_progress", ev1.Event)
	assert.Equal(t, 100, ev1.Percent)
	assert.Equal(t, "done", ev1.State)

	var ev2 progressEvent
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &ev2))
	assert.Equal(t, "image_done", ev2.Event)
	require.NotNil(t, ev2.OK)
	assert.True(t, *ev2.OK)
	assert.Equal(t, int64(7213), ev2.DurationMS)

	var ev3 progressEvent
	require.NoError(t, json.Unmarshal([]byte(lines[3]), &ev3))
	assert.Equal(t, "flash_complete", ev3.Event)
	assert.Equal(t, 3, ev3.Images)
}

func TestEmitProgress_LinesThrottle(t *testing.T) {
	buf := resetProgressState(t)
	progressOpts.mode = ProgressLines

	// A burst of ticks within the same 10% bucket and state must collapse to
	// one line — this is the core "no redraw flood" guarantee.
	progressImage("app.bin", "dev", 1, 1, 0, "running")
	progressImage("app.bin", "dev", 1, 1, 1, "running")
	progressImage("app.bin", "dev", 1, 1, 5, "running")
	progressImage("app.bin", "dev", 1, 1, 9, "running")
	assert.Equal(t, "dev/app.bin: 0% running\n", buf.String())

	// Crossing into the next 10% bucket emits again.
	buf.Reset()
	progressImage("app.bin", "dev", 1, 1, 10, "running")
	assert.Equal(t, "dev/app.bin: 10% running\n", buf.String())

	// A state change emits even within the same bucket.
	buf.Reset()
	progressImage("app.bin", "dev", 1, 1, 12, "done")
	assert.Equal(t, "dev/app.bin: 12% done\n", buf.String())

	// Terminal events always print.
	buf.Reset()
	ok := true
	progressImageDone("app.bin", "dev", 1, 1, true, 7213000000, "")
	assert.Contains(t, buf.String(), "✓ dev/app.bin: flashed in")

	buf.Reset()
	progressImageDone("app.bin", "dev", 1, 1, false, 0, "sync failed")
	assert.Equal(t, "✗ dev/app.bin: flash failed: sync failed\n", buf.String())
	_ = ok
}

func TestEmitProgress_Bars(t *testing.T) {
	buf := resetProgressState(t)
	progressOpts.mode = ProgressBars

	progressImage("app.bin", "dev", 1, 1, 50, "running")
	out := buf.String()
	assert.True(t, strings.HasPrefix(out, "\r["), "bar starts with a carriage return")
	assert.Contains(t, out, "50%")
	assert.Contains(t, out, "app.bin: running")
	// 50% of a 40-wide bar is 20 '=' characters.
	assert.Contains(t, out, strings.Repeat("=", 20))

	buf.Reset()
	progressImageDone("app.bin", "dev", 1, 1, true, 7213000000, "")
	assert.Equal(t, "\n✓ dev/app.bin flashed successfully\n", buf.String())

	// flash_complete is silent in bar mode (per-image lines carry the result).
	buf.Reset()
	ok := true
	progressFlashComplete(3, ok)
	assert.Equal(t, "", buf.String())
}

func TestEmitProgress_Off(t *testing.T) {
	buf := resetProgressState(t)
	progressOpts.mode = ProgressOff

	progressImage("app.bin", "dev", 1, 1, 50, "running")
	progressImageDone("app.bin", "dev", 1, 1, true, 0, "")
	progressFlashComplete(1, true)
	progressJobSubmitted("app.bin", "dev", 1, 1, "j1")
	progressFlashError("app.bin", "dev", "boom")
	assert.Equal(t, "", buf.String(), "off mode emits nothing")
}

func TestProgressHelpers_EmitExpectedEvents(t *testing.T) {
	buf := resetProgressState(t)
	progressOpts.mode = ProgressJSON

	progressJobSubmitted("app.bin", "dev", 2, 3, "job-42")
	progressImage("app.bin", "dev", 2, 3, 45, "running")
	progressFlashError("boot.bin", "dev", "upload failed")
	progressFlashComplete(3, false)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 4)

	events := make([]string, 0, 4)
	for _, l := range lines {
		var ev progressEvent
		require.NoError(t, json.Unmarshal([]byte(l), &ev))
		events = append(events, ev.Event)
	}
	assert.Equal(t, []string{"job_submitted", "image_progress", "flash_error", "flash_complete"}, events)
}

func TestResetProgressThrottle_ClearsState(t *testing.T) {
	buf := resetProgressState(t)
	progressOpts.mode = ProgressLines

	progressImage("app.bin", "dev", 1, 1, 0, "running")
	require.NotEmpty(t, buf.String())

	buf.Reset()
	resetProgressThrottle()
	// After a reset the same tick emits again (state was cleared).
	progressImage("app.bin", "dev", 1, 1, 0, "running")
	assert.Equal(t, "dev/app.bin: 0% running\n", buf.String())
}
