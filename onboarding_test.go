package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"titen/internal/app"
	"titen/internal/audio"
)

func TestOnboardingGatesAppUntilPermissionsReady(t *testing.T) {
	d := &desktop{
		settings:             app.Settings{ServerEndpoint: "http://localhost:3000", CaptureMode: "Both", Language: "en"},
		page:                 "Record",
		onboardingOpen:       true,
		audioPhase:           audioFailed,
		audioPermissionGated: true,
		audioPermissions: audio.PermissionStatus{
			Microphone:        false,
			SystemAudio:       false,
			MicrophoneStatus:  "notDetermined",
			SystemAudioStatus: "notAuthorized",
		},
		audioPermissionsKnown: true,
		audioCheck:            "Titen cannot access Microphone and Screen & System Audio Recording.",
		snapshot:              app.Snapshot{State: app.Idle},
		microphone:            "System default",
	}
	tt := ui.NewTester(testView(d), 1000, 760)
	if !tt.HasText("Set up Titen") || !tt.HasText("Microphone access") || !tt.HasText("Screen & System Audio Recording") {
		t.Fatalf("onboarding controls missing: %v", tt.Texts())
	}
	if !tt.HasText("Not requested") || !tt.HasText("Not granted") {
		t.Fatalf("permission status badges missing: %v", tt.Texts())
	}
	if tt.HasText("Start recording") || tt.HasText("Sign in to record") {
		t.Fatalf("main record controls leaked during onboarding: %v", tt.Texts())
	}

	if err := tt.Click("Settings"); err != nil {
		t.Fatal(err)
	}
	if !d.onboardingOpen || d.page != "Record" {
		t.Fatalf("sidebar navigation escaped onboarding: open=%v page=%q", d.onboardingOpen, d.page)
	}

	if err := tt.Click("Enter Titen"); err != nil {
		t.Fatal(err)
	}
	if !d.onboardingOpen {
		t.Fatal("disabled Enter Titen button dismissed onboarding before permissions passed")
	}

	d.audioPhase = audioReady
	d.audioPermissions = audio.PermissionStatus{
		Microphone:        true,
		SystemAudio:       true,
		MicrophoneStatus:  "authorized",
		SystemAudioStatus: "authorized",
	}
	tt.Frame()
	if !tt.HasText("Granted") {
		t.Fatalf("granted status badge missing: %v", tt.Texts())
	}
	if err := tt.Click("Enter Titen"); err != nil {
		t.Fatal(err)
	}
	if d.onboardingOpen || !d.settings.OnboardingCompleted {
		t.Fatalf("onboarding did not complete: open=%v completed=%v", d.onboardingOpen, d.settings.OnboardingCompleted)
	}
	if !tt.HasText("Start recording") && !tt.HasText("Sign in to record") {
		t.Fatalf("main record view did not appear after onboarding: %v", tt.Texts())
	}
}

func TestOnboardingSettingsPersistence(t *testing.T) {
	dir := t.TempDir()
	cfg := app.Settings{
		ServerEndpoint:      "https://titen.nggalek.co",
		CaptureMode:         "Both",
		Language:            "en",
		OnboardingCompleted: true,
	}
	if err := app.SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := app.LoadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.OnboardingCompleted {
		t.Fatal("OnboardingCompleted did not persist in settings.json")
	}
}

func TestOnboardingShowsIndividualAudioAvailability(t *testing.T) {
	d := &desktop{
		settings: app.Settings{CaptureMode: "Microphone only", Language: "en"},
		page:     "Record", onboardingOpen: true, audioPhase: audioReady,
		audioPermissionsKnown: true,
		audioPermissions: audio.PermissionStatus{
			Microphone: true, MicrophoneStatus: "authorized", SystemAudioStatus: "unavailable",
		},
	}
	tt := ui.NewTester(testView(d), 1000, 760)
	if !tt.HasText("Granted") || !tt.HasText("Unavailable") || !tt.HasText("System audio") {
		t.Fatalf("individual audio status missing: %v", tt.Texts())
	}
	if !d.canFinishOnboarding() {
		t.Fatal("available microphone should satisfy microphone-only mode")
	}
}
