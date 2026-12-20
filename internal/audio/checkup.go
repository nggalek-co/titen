package audio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// PermissionStatus captures structured OS audio permission state.
type PermissionStatus struct {
	Microphone        bool   `json:"microphone"`
	SystemAudio       bool   `json:"systemAudio"`
	MicrophoneStatus  string `json:"microphoneStatus"`
	SystemAudioStatus string `json:"systemAudioStatus"`
	SystemAudioError  string `json:"systemAudioError"`
}

// CheckPermissions inspects access without starting capture. ScreenCaptureKit may
// show a macOS consent prompt when system audio access has not been granted.
func CheckPermissions(ctx context.Context, cfg CaptureConfig) error {
	_, err := inspectPermissions(ctx, cfg, false)
	return err
}

// RequestPermissions asks macOS for consent after an explicit user action.
func RequestPermissions(ctx context.Context, cfg CaptureConfig) error {
	_, err := inspectPermissions(ctx, cfg, true)
	return err
}

// InspectPermissions returns structured permission state without prompting where supported.
func InspectPermissions(ctx context.Context, cfg CaptureConfig) (PermissionStatus, error) {
	return inspectPermissions(ctx, cfg, false)
}

// RequestPermissionsStatus asks macOS for consent after an explicit user action
// and returns the resulting structured permission state.
func RequestPermissionsStatus(ctx context.Context, cfg CaptureConfig) (PermissionStatus, error) {
	return inspectPermissions(ctx, cfg, true)
}

func inspectPermissions(ctx context.Context, cfg CaptureConfig, request bool) (PermissionStatus, error) {
	if _, err := os.Stat(cfg.HelperPath); err != nil {
		return PermissionStatus{}, fmt.Errorf("audio helper unavailable: %w", err)
	}
	argument := "--check-permissions"
	if request && runtime.GOOS == "darwin" {
		argument = "--request-permissions"
	}
	args := []string{argument}
	if cfg.Mode == "Microphone only" {
		args = append(args, "--microphone-only")
	} else if cfg.Mode == "System audio only" {
		args = append(args, "--system-only")
	}
	if cfg.MicrophoneID != "" {
		args = append(args, "--microphone", cfg.MicrophoneID)
	}
	cmd := exec.CommandContext(ctx, cfg.HelperPath, args...)
	configureHelperCommand(cmd)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) > 0 {
			return PermissionStatus{}, fmt.Errorf("%s", strings.TrimSpace(string(exit.Stderr)))
		}
		return PermissionStatus{}, fmt.Errorf("audio permission check failed: %w", err)
	}
	var permissions PermissionStatus
	if err := json.Unmarshal(out, &permissions); err != nil {
		return PermissionStatus{}, fmt.Errorf("invalid audio permission response: %w", err)
	}
	slog.Info("audio permissions checked", "requested", request, "mode", cfg.Mode, "microphone", permissions.MicrophoneStatus, "system_audio", permissions.SystemAudioStatus, "system_audio_error", permissions.SystemAudioError)
	var missing []string
	if cfg.Mode != "System audio only" && !permissions.Microphone {
		if permissions.MicrophoneStatus == "notDetermined" {
			missing = append(missing, "Microphone (access not requested yet)")
		} else if permissions.MicrophoneStatus == "unavailable" {
			missing = append(missing, "Selected microphone (unavailable)")
		} else {
			missing = append(missing, "Microphone")
		}
	}
	if cfg.Mode != "Microphone only" && !permissions.SystemAudio {
		if runtime.GOOS == "darwin" {
			missing = append(missing, "Screen & System Audio Recording")
		} else {
			missing = append(missing, "System audio")
		}
	}
	if len(missing) > 0 {
		message := fmt.Sprintf("Titen cannot access %s. %s", strings.Join(missing, " and "), accessHint())
		if permissions.SystemAudioError != "" {
			message += " " + permissions.SystemAudioError
		}
		return permissions, errors.New(message)
	}
	return permissions, nil
}

func accessHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "Request access or enable this Titen build in System Settings > Privacy & Security. If already enabled, restart this build and recheck. Rebuilt apps may need permission approval again"
	case "windows":
		return "Check enabled audio devices in Windows Settings > System > Sound. For microphone access, check Privacy & security > Microphone."
	default:
		return "Check that the audio server is running and the devices are enabled."
	}
}
