//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"titen/internal/audio"
)

func TestEncodeFrameMatchesCaptureProtocol(t *testing.T) {
	frame, err := audio.ReadFrame(bytes.NewReader(encodeFrame(systemSource, 2*time.Second, []int16{7, -8, 9})))
	if err != nil {
		t.Fatal(err)
	}
	if frame.Source != audio.System || frame.Timestamp != 2*time.Second || frame.SampleRate != sampleRate || frame.Channels != channels {
		t.Fatalf("unexpected frame %+v", frame)
	}
	if len(frame.Samples) != 3 || frame.Samples[0] != 7 || frame.Samples[1] != -8 || frame.Samples[2] != 9 {
		t.Fatalf("unexpected samples %v", frame.Samples)
	}
}

func TestParseSourcesSkipsMonitorsAndFallsBackToName(t *testing.T) {
	devices := parseSources([]pactlSource{
		{Name: "alsa_output.hdmi.monitor", Description: "Monitor of HDMI", MonitorSource: "alsa_output.hdmi"},
		{Name: "alsa_input.usb", Description: "USB Microphone"},
		{Name: "alsa_input.aux"},
	})
	if len(devices) != 2 {
		t.Fatalf("unexpected devices %+v", devices)
	}
	if devices[0] != (device{ID: "alsa_input.usb", Name: "USB Microphone"}) {
		t.Fatalf("unexpected first device %+v", devices[0])
	}
	if devices[1] != (device{ID: "alsa_input.aux", Name: "alsa_input.aux"}) {
		t.Fatalf("unexpected fallback device %+v", devices[1])
	}
}

func TestHasDevice(t *testing.T) {
	devices := []device{{ID: "alsa_input.usb"}, {ID: "alsa_input.aux"}}
	if !hasDevice(devices, "alsa_input.aux") || hasDevice(devices, "alsa_input.missing") {
		t.Fatal("device lookup did not match the source list")
	}
}

func TestSelfTest(t *testing.T) {
	if err := selfTest(); err != nil {
		t.Fatal(err)
	}
}

func TestInspectPermissionsUsesCaptureDevices(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	pactl := `#!/bin/sh
case "$*" in
  'get-default-source') echo missing-mic ;;
  'get-default-sink') echo default-sink ;;
  '-f json list sources') echo '[{"name":"usb-mic"},{"name":"other-sink.monitor"}]' ;;
  '-f json list sinks') echo '[{"name":"default-sink","monitor_source":"default-sink.monitor"},{"name":"other-sink","monitor_source":"other-sink.monitor"}]' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "pactl"), []byte(pactl), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "parec"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	defaults := inspectPermissions("")
	if defaults.Microphone || defaults.SystemAudio {
		t.Fatalf("unrelated devices passed default check: %+v", defaults)
	}
	selected := inspectPermissions("usb-mic")
	if !selected.Microphone || selected.SystemAudio {
		t.Fatalf("selected microphone and default monitor checks disagree: %+v", selected)
	}
}
