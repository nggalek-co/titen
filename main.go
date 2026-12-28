package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/updater"
	updaternative "github.com/egoist/mygo/plugins/updater/native"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/oneo-me/onevra/source/shells/sidebar"
	xdraw "golang.org/x/image/draw"
	"titen/internal/app"
	"titen/internal/audio"
	"titen/internal/auth"
	"titen/internal/branding"
	"titen/internal/platform"
	"titen/internal/saas"
	"titen/internal/storage"
	"titen/internal/transcript"
	"titen/internal/transcription"
	"titen/internal/update"
	"titen/locales"
)

type endpointHealth int

const (
	endpointUnknown endpointHealth = iota
	endpointReady
	endpointAttention
	endpointDown
)

type endpointStatus struct {
	health      endpointHealth
	detailKey   string
	minutesLeft int
}

type audioCheckPhase int

const (
	audioUnchecked audioCheckPhase = iota
	audioChecking
	audioReady
	audioFailed
)

type noticeLevel int

const (
	noticeInfo noticeLevel = iota
	noticeWarning
	noticeError
)

type notice struct {
	level  noticeLevel
	text   string
	action *noticeAction // optional; nil renders no action button
}

type noticeAction struct {
	label string
	fn    func()
}

type desktop struct {
	audioCheck                             string
	audioPhase                             audioCheckPhase
	audioPermissions                       audio.PermissionStatus
	audioPermissionsKnown                  bool
	audioPermissionGated                   bool
	audioCheckGeneration                   uint64
	endpointGeneration                     uint64
	onboardingOpen                         bool
	win                                    *mygo.Window
	shell                                  *sidebar.Shell
	tray                                   *mygo.Tray
	trayMenu                               *mygo.Menu
	trayCanRecord                          bool
	trayState                              app.State
	service                                *app.Service
	store                                  *storage.Store
	dir                                    string
	settings                               app.Settings
	page                                   string
	title, search                          string
	endpointInput, deviceCode, deviceToken string
	endpoint                               endpointStatus
	notice                                 notice
	errorAck                               string
	snapshot                               app.Snapshot
	meetings                               []storage.Meeting
	detail                                 []transcript.Segment
	selected                               string
	devices                                []audio.Device
	microphone                             string
	tasks                                  sync.WaitGroup
	liveList                               ui.ListState
	root                                   context.Context
	cancel                                 context.CancelFunc
	busy, quitting, quitRequested          bool
	probing                                bool
	microphoneTesting                      bool
	microphoneTestLevel                    float64
	microphoneTestStatus                   string
	microphoneTestCancel                   context.CancelFunc
	update                                 *update.Release
	updateOpen                             bool
}

func (d *desktop) async(work func() error) {
	if d.busy {
		return
	}
	d.busy = true
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		err := work()
		d.win.Update(func() {
			d.busy = false
			if err != nil {
				d.fail(err)
			} else {
				d.note("done")
			}
		})
	}()
}

func (d *desktop) post(n notice)        { d.notice = n }
func (d *desktop) note(key string)      { d.post(notice{level: noticeInfo, text: locales.T(key)}) }
func (d *desktop) warn(key string)      { d.post(notice{level: noticeWarning, text: locales.T(key)}) }
func (d *desktop) fail(err error)       { d.post(notice{level: noticeError, text: err.Error()}) }
func (d *desktop) failText(text string) { d.post(notice{level: noticeError, text: text}) }

// tr formats a catalog message for the frame's locale.
func (d *desktop) tr(c *ui.Context, key string) string {
	return locales.Catalog.Format(c.Locale(), key, nil)
}
func (d *desktop) trf(c *ui.Context, key string, args map[string]any) string {
	return locales.Catalog.Format(c.Locale(), key, args)
}
func (d *desktop) t(key string) string { return locales.T(key) }

func (d *desktop) stateLabel(c *ui.Context, s app.State) string {
	return d.tr(c, "state."+string(s))
}

func (d *desktop) captureLabel(c *ui.Context, mode string) string {
	switch mode {
	case "Microphone only":
		return d.tr(c, "captureMic")
	case "System audio only":
		return d.tr(c, "captureSystem")
	}
	return d.tr(c, "captureBoth")
}

func (d *desktop) connectAccount() {
	endpoint := d.settings.ServerEndpoint
	d.async(func() error {
		client := &saas.Client{BaseURL: endpoint}
		code, err := client.BeginDevice(d.root, "Titen desktop")
		if err != nil {
			return err
		}
		if err = mygo.Shell.OpenExternal(code.VerifyURL); err != nil {
			return fmt.Errorf("open sign-in page: %w", err)
		}
		d.win.Update(func() {
			d.deviceCode = code.Code
			d.note("approveInBrowser")
		})
		ctx, cancel := context.WithDeadline(d.root, code.ExpiresAt)
		defer cancel()
		token, err := client.WaitDevice(ctx, code)
		if err != nil {
			return err
		}
		key := saas.TokenKey(endpoint)
		if key == "" {
			return errors.New(locales.T("invalidEndpoint"))
		}
		if err = auth.SetSecret(key, token); err != nil {
			return err
		}
		d.win.Update(func() { d.deviceToken = token; d.deviceCode = ""; d.probe() })
		return nil
	})
}

// signOut revokes the device session on the server, then drops the token this
// machine holds. A revocation that fails still signs out locally, and says so.
func (d *desktop) signOut() {
	if d.snapshot.State != app.Idle {
		return
	}
	endpoint, token := d.settings.ServerEndpoint, d.deviceToken
	d.async(func() error {
		var revokeErr error
		if token != "" {
			ctx, cancel := context.WithTimeout(d.root, 10*time.Second)
			revokeErr = (&saas.Client{BaseURL: endpoint, Token: token}).Logout(ctx)
			cancel()
		}
		var deleteErr error
		if key := saas.TokenKey(endpoint); key != "" {
			deleteErr = auth.DeleteSecret(key)
		}
		d.win.Update(func() { d.deviceToken = ""; d.deviceCode = ""; d.probe() })
		if deleteErr != nil {
			return deleteErr
		}
		if revokeErr != nil {
			return errors.New(locales.Tf("signOutNotRevoked", map[string]any{"detail": revokeErr.Error()}))
		}
		return nil
	})
}
func (d *desktop) canRecord() bool {
	return !d.busy && !d.microphoneTesting && d.audioPhase == audioReady && (d.endpoint.health == endpointReady || (d.endpoint.health == endpointDown && d.deviceToken != "" && (d.endpoint.detailKey == "serverUnreachable" || d.endpoint.detailKey == "serverError")))
}
func (d *desktop) needsSignIn() bool {
	return d.deviceToken == "" || d.endpoint.detailKey == "signInRequired"
}

func (d *desktop) resume() {
	if !d.canRecord() || d.snapshot.State != app.Paused {
		d.warn("checkupRequired")
		return
	}
	d.async(func() error { return d.service.Resume(d.root) })
}

func (d *desktop) start() {
	if !d.canRecord() || d.snapshot.State != app.Idle {
		d.warn("checkupRequired")
		return
	}
	cfg, title := d.settings, d.title
	key := d.deviceToken
	if key == "" {
		var err error
		key, err = auth.GetSecret(saas.TokenKey(cfg.ServerEndpoint))
		if err != nil || key == "" {
			d.post(notice{level: noticeWarning, text: d.t("signInFirst"), action: &noticeAction{label: locales.T("navSettings"), fn: func() { d.page = "Settings" }}})
			return
		}
	}
	d.async(func() error {
		if strings.TrimSpace(title) == "" {
			title = "Meeting " + time.Now().Format("2006-01-02 15:04")
		}
		return d.service.Start(d.root, cfg, key, title)
	})
}
func (d *desktop) stop() {
	if d.microphoneTesting {
		d.microphoneTestCancel()
		return
	}
	d.async(func() error { return d.service.Stop(d.root) })
}

func (d *desktop) setCaptureInputs(microphone, system bool) {
	if !microphone && !system || d.busy || d.snapshot.State != app.Idle && d.snapshot.State != app.Paused {
		return
	}
	mode := "Both"
	if !microphone {
		mode = "System audio only"
	} else if !system {
		mode = "Microphone only"
	}
	cfg := d.settings
	cfg.CaptureMode = mode
	d.async(func() error {
		if err := d.service.ConfigureCapture(cfg); err != nil {
			return err
		}
		if err := app.SaveSettings(d.dir, cfg); err != nil {
			return err
		}
		d.win.Update(func() { d.settings = cfg; d.checkAudio() })
		return nil
	})
}
func (d *desktop) history() {
	d.page = "History"
	if d.store == nil {
		return
	}
	search := d.search
	d.async(func() error {
		items, err := d.store.Meetings(d.root, search)
		d.win.Update(func() { d.meetings = items })
		return err
	})
}
func (d *desktop) openMeeting(id string) {
	d.async(func() error {
		segments, err := d.store.Segments(d.root, id)
		d.win.Update(func() { d.selected = id; d.detail = segments })
		return err
	})
}
func (d *desktop) refreshDevices() {
	helper := d.settings.HelperPath
	d.async(func() error {
		devices, err := audio.ListDevices(d.root, helper)
		if err != nil {
			slog.Warn("microphone discovery failed", "error", err)
		} else {
			slog.Info("microphones discovered", "count", len(devices))
		}
		d.win.Update(func() {
			d.devices = devices
			for _, device := range devices {
				if device.ID == d.settings.MicrophoneID {
					d.microphone = deviceLabel(device)
				}
			}
		})
		return err
	})
}
func (d *desktop) save() {
	cfg := d.settings
	for _, device := range d.devices {
		if deviceLabel(device) == d.microphone {
			cfg.MicrophoneID = device.ID
		}
	}
	if d.microphone == "System default" {
		cfg.MicrophoneID = ""
	}
	endpoint, err := saas.NormalizeEndpoint(d.endpointInput)
	if err != nil {
		d.fail(err)
		return
	}
	cfg.ServerEndpoint = endpoint
	if endpoint != d.settings.ServerEndpoint {
		cfg.ServerEndpointCustom = true
	}
	old := d.settings.ServerEndpoint
	d.async(func() error {
		if err := d.service.ConfigureCapture(cfg); err != nil {
			return err
		}
		if err := app.SaveSettings(d.dir, cfg); err != nil {
			return err
		}
		if old != cfg.ServerEndpoint {
			_ = auth.DeleteSecret(saas.TokenKey(old))
		}
		d.win.Update(func() {
			d.settings = cfg
			d.endpointInput = cfg.ServerEndpoint
			if old != cfg.ServerEndpoint {
				d.deviceToken = ""
			}
			d.applyLanguage()
			d.refreshLocale()
			d.note("settingsSaved")
			d.probe()
		})
		return nil
	})
}

// applyLanguage makes MyGo, Onevra and the app's own strings follow the saved
// choice; "system" follows the user's languages again.
func (d *desktop) applyLanguage() {
	mygo.App.SetLocale(locales.Tag(d.settings.Language))
}

// refreshLocale re-applies localized chrome after the language changes.
func (d *desktop) refreshLocale() {
	if d.win != nil {
		d.win.SetTitle(locales.T("appTitle"))
	}
	if d.tray != nil {
		d.trayMenu = d.menu()
		d.syncTrayMenu()
		d.tray.SetMenu(d.trayMenu)
	}
	if d.win != nil {
		d.win.Invalidate()
	}
}

func classifyBudget(b saas.Budget, err error) endpointStatus {
	if err == nil {
		if b.MinutesLeft <= 0 {
			return endpointStatus{health: endpointAttention, detailKey: "outOfCredit"}
		}
		if b.MinutesLeft < 10 {
			return endpointStatus{health: endpointAttention, detailKey: "minimumCredit"}
		}
		return endpointStatus{health: endpointReady, minutesLeft: b.MinutesLeft}
	}
	var api *saas.APIError
	if errors.As(err, &api) {
		switch api.Status {
		case 401, 403:
			return endpointStatus{health: endpointAttention, detailKey: "signInRequired"}
		case 402:
			return endpointStatus{health: endpointAttention, detailKey: "outOfCredit"}
		}
		return endpointStatus{health: endpointDown, detailKey: "serverError"}
	}
	return endpointStatus{health: endpointDown, detailKey: "serverUnreachable"}
}

// purgeRejectedToken deletes the stored credential only when it still holds
// the value the server rejected, so a newer sign-in's token survives.
func purgeRejectedToken(key, token string) {
	if cur, err := auth.GetSecret(key); err == nil && cur == token {
		_ = auth.DeleteSecret(key)
	}
}

// probe refreshes the audio check and the endpoint status pill.
func (d *desktop) probe() {
	d.checkAudio()
	d.checkAccount()
}

// checkAccount refreshes the endpoint status pill and credit balance. Read
// desktop fields on the UI thread; the network call runs in a task goroutine.
func (d *desktop) checkAccount() {
	d.endpointGeneration++
	generation := d.endpointGeneration
	d.endpoint = endpointStatus{health: endpointUnknown}
	d.probing = true
	endpoint := d.settings.ServerEndpoint
	token := d.deviceToken
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		if token == "" {
			var err error
			token, err = auth.GetSecret(saas.TokenKey(endpoint))
			if err == nil && token != "" {
				d.win.Update(func() {
					if generation == d.endpointGeneration && d.deviceToken == "" {
						d.deviceToken = token
					}
				})
			}
		}
		if token == "" {
			d.win.Update(func() {
				if generation == d.endpointGeneration {
					d.endpoint = endpointStatus{health: endpointAttention, detailKey: "notSignedIn"}
					d.probing = false
				}
			})
			return
		}
		ctx, cancel := context.WithTimeout(d.root, 10*time.Second)
		defer cancel()
		budget, err := (&saas.Client{BaseURL: endpoint, Token: token}).Budget(ctx)
		status := classifyBudget(budget, err)
		if status.detailKey == "signInRequired" {
			purgeRejectedToken(saas.TokenKey(endpoint), token)
		}
		slog.Info("account check completed", "health", status.health, "minutes_left", status.minutesLeft, "error", err)
		d.win.Update(func() {
			if generation == d.endpointGeneration {
				if status.detailKey == "signInRequired" {
					d.deviceToken = ""
					d.deviceCode = ""
				}
				d.endpoint = status
				d.probing = false
			}
		})
	}()
}

func (d *desktop) requestAudioAccess() {
	d.requestAudioPermission(d.settings.CaptureMode)
}

func (d *desktop) requestAudioPermission(mode string) {
	if d.audioPhase == audioChecking {
		return
	}
	d.audioCheckGeneration++
	generation := d.audioCheckGeneration
	d.audioPhase = audioChecking
	d.audioCheck = locales.T("checkupRunning")
	cfg := audio.CaptureConfig{HelperPath: d.settings.HelperPath, MicrophoneID: d.settings.MicrophoneID, Mode: mode}
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		ctx, cancel := context.WithTimeout(d.root, time.Minute)
		defer cancel()
		perms, err := audio.RequestPermissionsStatus(ctx, cfg)
		slog.Info("audio permission request completed", "mode", cfg.Mode, "error", err)
		d.win.Update(func() {
			if generation != d.audioCheckGeneration {
				return
			}
			d.audioPermissions = perms
			d.audioPermissionsKnown = perms.MicrophoneStatus != "" || perms.SystemAudioStatus != ""
			if mode != d.settings.CaptureMode {
				d.checkAudio()
				return
			}
			if err != nil {
				d.audioPhase = audioFailed
				d.audioCheck = err.Error()
				return
			}
			d.probe()
		})
	}()
}

func (d *desktop) checkAudio() {
	d.audioCheckGeneration++
	generation := d.audioCheckGeneration
	d.audioPhase = audioChecking
	d.audioCheck = locales.T("checkupRunning")
	cfg := audio.CaptureConfig{HelperPath: d.settings.HelperPath, MicrophoneID: d.settings.MicrophoneID, Mode: d.settings.CaptureMode}
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		ctx, cancel := context.WithTimeout(d.root, 10*time.Second)
		defer cancel()
		perms, err := audio.InspectPermissions(ctx, cfg)
		slog.Info("audio startup check completed", "mode", cfg.Mode, "error", err)
		d.win.Update(func() {
			if generation != d.audioCheckGeneration {
				return
			}
			d.audioPermissions = perms
			d.audioPermissionsKnown = perms.MicrophoneStatus != "" || perms.SystemAudioStatus != ""
			d.audioPhase = audioReady
			d.audioCheck = locales.T("checkupAudioReady")
			if err != nil {
				d.audioPhase = audioFailed
				d.audioCheck = err.Error()
			}
		})
	}()
}

func (d *desktop) canFinishOnboarding() bool {
	return d.audioPhase == audioReady
}

func (d *desktop) finishOnboarding() {
	if !d.canFinishOnboarding() {
		d.warn("onboardingRequirementsHint")
		return
	}
	cfg := d.settings
	cfg.OnboardingCompleted = true
	if d.dir == "" {
		d.settings = cfg
		d.onboardingOpen = false
		return
	}
	d.async(func() error {
		if err := app.SaveSettings(d.dir, cfg); err != nil {
			return err
		}
		d.win.Update(func() {
			d.settings = cfg
			d.onboardingOpen = false
		})
		return nil
	})
}

func formatMinutes(min int) string {
	if min >= 60 {
		return fmt.Sprintf("%dh %dm", min/60, min%60)
	}
	return fmt.Sprintf("%d min", min)
}

// balanceLabel mirrors the titlebar's remaining-credit text for the account
// card so a refresh shows its result next to the button.
func (d *desktop) balanceLabel(c *ui.Context) string {
	switch d.endpoint.health {
	case endpointReady:
		mins := d.endpoint.minutesLeft
		if d.snapshot.MinutesKnown {
			mins = d.snapshot.MinutesLeft
		}
		return d.trf(c, "creditBalance", map[string]any{"left": formatMinutes(mins)})
	case endpointAttention, endpointDown:
		return d.tr(c, d.endpoint.detailKey)
	}
	return d.tr(c, "checkingServer")
}

// titlebar builds the floating header area: the recording state and the
// endpoint status pills.
func (d *desktop) titlebar(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Row(c).Padding(4, 10).Gap(7).Radius(999).Border(1, t.Border).AlignItems(ui.Center).Children(func() {
			dot := t.TextMuted
			label := d.tr(c, "checkingServer")
			switch d.endpoint.health {
			case endpointReady:
				dot = t.Success
				mins := d.endpoint.minutesLeft
				if d.snapshot.MinutesKnown {
					mins = d.snapshot.MinutesLeft
				}
				label = d.trf(c, "readyLeft", map[string]any{"left": formatMinutes(mins)})
			case endpointAttention:
				dot = t.Warning
				label = d.tr(c, d.endpoint.detailKey)
			case endpointDown:
				dot = t.Danger
				label = d.tr(c, d.endpoint.detailKey)
			}
			ui.Box(c).Size(6, 6).Radius(999).Background(dot)
			components.Text(c, label).FontSize(11).FontWeight(600)
		})
		ui.Row(c).Padding(4, 10).Gap(7).Radius(999).Border(1, t.Border).AlignItems(ui.Center).Children(func() {
			dot := t.TextMuted
			if d.snapshot.State == app.Recording {
				dot = t.Danger
			}
			ui.Box(c).Size(6, 6).Radius(999).Background(dot)
			components.Text(c, d.stateLabel(c, d.snapshot.State)).FontSize(11).FontWeight(600)
		})
	})
}

// nav builds the sidebar: app identity and the page items.
func (d *desktop) nav(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().Padding(sidebar.HeaderHeight(c), 0, 0, 0).Children(func() {
		ui.Row(c).Padding(2, 16, 12, 16).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Size(28, 28).Radius(t.Radius).Border(1, t.Border).Center().Children(func() {
				components.Icon(c, lucide.Mic()).Size(15, 15)
			})
			ui.Column(c).Gap(1).Children(func() {
				components.Text(c, "Titen").FontSize(15).Bold()
				components.Text(c, d.tr(c, "appSubtitle")).FontSize(10).TextColor(t.TextMuted)
			})
		})
		components.Sidebar(c).Children(func() {
			components.SidebarSection(c, d.tr(c, "navWorkspace"), func() {
				items := []struct {
					key   string
					label string
					icon  *ui.SVG
				}{
					{"Record", d.tr(c, "navRecord"), lucide.Mic()},
					{"History", d.tr(c, "navHistory"), lucide.Clock()},
					{"Settings", d.tr(c, "navSettings"), lucide.Settings()},
				}
				active := d.page
				if active == "" {
					active = "Record"
				}
				for _, item := range items {
					it := item
					if components.SidebarItem(c, it.label, it.icon, !d.onboardingOpen && active == it.key).Clicked() && !d.onboardingOpen {
						if it.key == "History" {
							d.history()
						} else {
							d.page = it.key
						}
					}
				}
			})
		})
	})
}

// view builds the main content area: test banner, the active page and the
// footer with status messages.
func (d *desktop) view(c *ui.Context) {
	c.OnShortcut(ui.Cmd, ui.KeyW, d.win.Hide)
	t := c.Theme()
	ui.Column(c).Fill().Padding(sidebar.HeaderHeight(c), 0, 0, 0).Children(func() {
		if d.onboardingOpen {
			d.onboardingView(c)
			return
		}
		if d.microphoneTesting {
			ui.Row(c).Padding(10, 24).Gap(10).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
				ui.Box(c).Size(8, 8).Radius(999).Background(t.Warning)
				components.Text(c, d.tr(c, "micTestActive")).FontSize(12).FontWeight(600)
				components.Text(c, d.microphoneTestStatus).FontSize(12).TextColor(t.TextMuted).Grow(1).SingleLine()
				if components.Button(c, d.tr(c, "stopTest"), components.ButtonSecondary).Clicked() {
					d.microphoneTestCancel()
				}
			})
		}
		ui.Column(c).Grow(1).MinHeight(0).Padding(20, 24).Gap(16).Children(func() {
			if d.audioPhase != audioReady {
				checkColor := t.Warning
				checkIcon := lucide.LoaderCircle()
				if d.audioPhase == audioFailed {
					checkColor = t.Danger
					checkIcon = lucide.TriangleAlert()
				}
				ui.Column(c).FillWidth().Padding(12).Gap(8).Radius(t.Radius).Border(1, checkColor).Background(checkColor.Alpha(0.08)).Children(func() {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						components.Icon(c, checkIcon).Size(16, 16).TextColor(checkColor)
						components.Text(c, d.tr(c, "checkupTitle")).FontSize(13).FontWeight(600).TextColor(checkColor)
					})
					components.Text(c, d.audioCheck).FontSize(12)
					ui.Row(c).Gap(8).Children(func() {
						components.Button(c, d.tr(c, "checkupAgain"), components.ButtonSecondary).Disabled(d.audioPhase == audioChecking).OnClick(d.probe)
						if d.audioPermissionGated {
							components.Button(c, d.tr(c, "checkupRequestAccess"), components.ButtonSecondary).Disabled(d.audioPhase == audioChecking).OnClick(d.requestAudioAccess)
						}
						system := d.settings.CaptureMode == "System audio only" || (d.audioPermissionsKnown && d.audioPermissions.Microphone && d.settings.CaptureMode != "Microphone only")
						if url := d.audioSettingsLink(system); url != "" {
							components.Button(c, d.tr(c, "checkupPermissions"), components.ButtonSecondary).OnClick(func() {
								_ = mygo.Shell.OpenExternal(url)
							})
						}
					})
				})
			}
			d.alertBand(c)
			switch d.page {
			case "History":
				d.historyView(c)
			case "Settings":
				d.settingsView(c)
			default:
				d.recordView(c)
			}
		})
		ui.Row(c).Padding(10, 24).Gap(12).AlignItems(ui.Center).BorderWidth(1, 0, 0, 0).BorderColor(t.Border).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				components.Icon(c, lucide.Cloud()).Size(13, 13).TextColor(t.TextMuted)
				components.Text(c, d.tr(c, "localTranscriptSaved")).FontSize(11).TextColor(t.TextMuted)
			})
			ui.Spacer(c)
			switch d.snapshot.TranscriptionStatus {
			case transcription.ConnectionBatch:
				components.Text(c, d.tr(c, "batchTranscription")).FontSize(11).FontWeight(500).TextColor(t.Success).SingleLine()
			case transcription.ConnectionConnecting:
				ui.Row(c).Padding(3, 10).Radius(999).Border(1, t.Warning).Children(func() {
					components.Text(c, d.tr(c, "transcriptionConnecting")).FontSize(11).FontWeight(500).TextColor(t.Warning).SingleLine()
				})
			case transcription.ConnectionConnected:
				ui.Row(c).Padding(3, 10).Radius(999).Border(1, t.Success).Children(func() {
					components.Text(c, d.tr(c, "transcriptionConnected")).FontSize(11).FontWeight(500).TextColor(t.Success).SingleLine()
				})
			case transcription.ConnectionReconnecting:
				ui.Row(c).Padding(3, 10).Radius(999).Border(1, t.Warning).Children(func() {
					components.Text(c, d.tr(c, "transcriptionReconnecting")).FontSize(11).FontWeight(500).TextColor(t.Warning).SingleLine()
				})
			}
			if d.notice.level == noticeInfo && d.notice.text != "" {
				ui.Row(c).Padding(3, 10).Radius(999).Border(1, t.Border).Children(func() {
					components.Text(c, d.notice.text).FontSize(11).FontWeight(500).SingleLine()
				})
			}
		})
	})
	if d.update != nil {
		ui.Modal(c, &d.updateOpen, func() { d.updateDialog(c) })
	}
}

func (d *desktop) audioSettingsLink(system bool) string {
	switch runtime.GOOS {
	case "darwin":
		if system {
			return "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"
		}
		return "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone"
	case "windows":
		if system {
			return "ms-settings:sound"
		}
		return "ms-settings:privacy-microphone"
	}
	return ""
}

func (d *desktop) permissionStatusLabel(c *ui.Context, granted bool, status string) string {
	if d.audioPhase == audioChecking {
		return d.tr(c, "onboardingStatusChecking")
	}
	if granted {
		return d.tr(c, "onboardingStatusGranted")
	}
	switch status {
	case "notDetermined":
		return d.tr(c, "onboardingStatusNotRequested")
	case "denied":
		return d.tr(c, "onboardingStatusDenied")
	case "restricted":
		return d.tr(c, "onboardingStatusRestricted")
	case "unavailable":
		return d.tr(c, "onboardingStatusUnavailable")
	case "notChecked", "":
		return d.tr(c, "onboardingStatusUnchecked")
	default:
		return d.tr(c, "onboardingStatusMissing")
	}
}

func (d *desktop) onboardingView(c *ui.Context) {
	t := c.Theme()
	micGranted := d.audioPermissionsKnown && d.audioPermissions.Microphone
	sysGranted := d.audioPermissionsKnown && d.audioPermissions.SystemAudio
	micStatus := d.audioPermissions.MicrophoneStatus
	sysStatus := d.audioPermissions.SystemAudioStatus

	ui.Scroll(c.Key("onboarding")).Grow(1).FillWidth().Padding(28, 32).Gap(16).Children(func() {
		ui.Column(c).FillWidth().Gap(6).Children(func() {
			components.Text(c, d.tr(c, "onboardingTitle")).FontSize(22).Bold()
			components.Text(c, d.tr(c, "onboardingSubtitle")).FontSize(13).TextColor(t.TextMuted)
		})

		d.alertBand(c)

		surfaceCard(c, func() {
			ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Size(32, 32).Radius(t.Radius).Border(1, t.Border).Center().Children(func() {
					components.Icon(c, lucide.Mic()).Size(16, 16)
				})
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					components.Text(c, d.tr(c, "onboardingMicTitle")).FontSize(14).FontWeight(600)
					components.Text(c, d.tr(c, "onboardingMicDesc")).FontSize(12).TextColor(t.TextMuted)
				})
				badgeColor := t.Warning
				if micGranted {
					badgeColor = t.Success
				} else if micStatus == "denied" || micStatus == "restricted" {
					badgeColor = t.Danger
				}
				ui.Row(c).Padding(4, 10).Radius(999).Border(1, badgeColor).Children(func() {
					components.Text(c, d.permissionStatusLabel(c, micGranted, micStatus)).FontSize(11).FontWeight(600).TextColor(badgeColor)
				})
			})
			if d.audioPermissionGated || d.audioSettingsLink(false) != "" {
				ui.Row(c).Gap(8).Wrap().Children(func() {
					if d.audioPermissionGated {
						components.Button(c.Key("onboard-req-mic"), d.tr(c, "onboardingRequestMic"), components.ButtonSecondary).
							Disabled(d.audioPhase == audioChecking).
							OnClick(func() { d.requestAudioPermission("Microphone only") })
					}
					if url := d.audioSettingsLink(false); url != "" {
						components.Button(c.Key("onboard-open-mic"), d.tr(c, "onboardingOpenSettings"), components.ButtonSecondary).
							OnClick(func() {
								_ = mygo.Shell.OpenExternal(url)
							})
					}
				})
			}
		})

		surfaceCard(c, func() {
			ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Size(32, 32).Radius(t.Radius).Border(1, t.Border).Center().Children(func() {
					components.Icon(c, lucide.Volume2()).Size(16, 16)
				})
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					title, description := "onboardingSystemTitle", "onboardingSystemDesc"
					if !d.audioPermissionGated {
						title, description = "onboardingPlaybackTitle", "onboardingPlaybackDesc"
					}
					components.Text(c, d.tr(c, title)).FontSize(14).FontWeight(600)
					components.Text(c, d.tr(c, description)).FontSize(12).TextColor(t.TextMuted)
				})
				badgeColor := t.Warning
				if sysGranted {
					badgeColor = t.Success
				} else if d.audioPermissionsKnown && !sysGranted && d.audioPhase == audioFailed {
					badgeColor = t.Danger
				}
				ui.Row(c).Padding(4, 10).Radius(999).Border(1, badgeColor).Children(func() {
					components.Text(c, d.permissionStatusLabel(c, sysGranted, sysStatus)).FontSize(11).FontWeight(600).TextColor(badgeColor)
				})
			})
			if d.audioPermissionGated {
				components.Text(c, d.tr(c, "onboardingRestartNote")).FontSize(11).TextColor(t.TextMuted)
			}
			if d.audioPermissionGated || d.audioSettingsLink(true) != "" {
				ui.Row(c).Gap(8).Wrap().Children(func() {
					if d.audioPermissionGated {
						components.Button(c.Key("onboard-req-sys"), d.tr(c, "onboardingRequestSystem"), components.ButtonSecondary).
							Disabled(d.audioPhase == audioChecking).
							OnClick(func() { d.requestAudioPermission("System audio only") })
					}
					if url := d.audioSettingsLink(true); url != "" {
						components.Button(c.Key("onboard-open-sys"), d.tr(c, "onboardingOpenSettings"), components.ButtonSecondary).
							OnClick(func() {
								_ = mygo.Shell.OpenExternal(url)
							})
					}
				})
			}
		})

		surfaceCard(c, func() {
			ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Size(32, 32).Radius(t.Radius).Border(1, t.Border).Center().Children(func() {
					components.Icon(c, lucide.KeyRound()).Size(16, 16)
				})
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					components.Text(c, d.tr(c, "onboardingAccountTitle")).FontSize(14).FontWeight(600)
					components.Text(c, d.tr(c, "onboardingAccountDesc")).FontSize(12).TextColor(t.TextMuted)
				})
				statusText := d.tr(c, "notSignedIn")
				badgeColor := t.TextMuted
				if d.deviceToken != "" {
					statusText = d.tr(c, "signedIn")
					badgeColor = t.Success
				}
				ui.Row(c).Padding(4, 10).Radius(999).Border(1, badgeColor).Children(func() {
					components.Text(c, statusText).FontSize(11).FontWeight(600).TextColor(badgeColor)
				})
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				components.Button(c.Key("onboard-signin"), d.tr(c, "signInBrowser"), components.ButtonSecondary).
					Disabled(d.busy || d.deviceToken != "").
					OnClick(d.connectAccount)
				if d.deviceCode != "" {
					components.Text(c, d.trf(c, "approveCode", map[string]any{"code": d.deviceCode})).FontSize(12).FontWeight(600)
				}
			})
		})

		if d.audioPhase == audioFailed && d.audioCheck != "" {
			components.Text(c, d.audioCheck).FontSize(12).TextColor(t.Danger)
		} else if !d.canFinishOnboarding() {
			components.Text(c, d.tr(c, "onboardingRequirementsHint")).FontSize(12).TextColor(t.TextMuted)
		}

		ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Justify(ui.End).Wrap().Children(func() {
			components.Button(c.Key("onboard-recheck"), d.tr(c, "onboardingRecheck"), components.ButtonSecondary).
				Disabled(d.audioPhase == audioChecking).
				OnClick(d.probe)
			components.Button(c.Key("onboard-continue"), d.tr(c, "onboardingContinue"), components.ButtonPrimary).
				Disabled(!d.canFinishOnboarding() || d.busy).
				OnClick(d.finishOnboarding)
		})
	})
}

// updateDialog offers the release the startup check found: the build for this
// platform, or the release page when it has none.
func (d *desktop) updateDialog(c *ui.Context) {
	release := d.update
	if release == nil {
		return
	}
	t := c.Theme()
	ui.Column(c).Width(380).Gap(10).Children(func() {
		components.Text(c, d.tr(c, "updateTitle")).FontSize(16).FontWeight(600)
		components.Text(c, d.trf(c, "updateBody", map[string]any{"version": release.Version, "current": currentVersion()})).FontSize(13).TextColor(t.TextMuted)
		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			components.Button(c, d.tr(c, "updateLater"), components.ButtonSecondary).OnClick(func() { d.updateOpen = false })
			components.Button(c, d.tr(c, "updateDownload"), components.ButtonPrimary).OnClick(func() {
				d.updateOpen = false
				if err := mygo.Shell.OpenExternal(release.URL(runtime.GOOS, runtime.GOARCH)); err != nil {
					d.fail(err)
				}
			})
		})
	})
}

// alertBand surfaces errors above the page: an unacknowledged snapshot error
// and warning/error notices. Info notices stay in the footer pill.
func (d *desktop) alertBand(c *ui.Context) {
	t := c.Theme()
	card := func(color ui.Color, icon *ui.SVG, text string, buttons func()) {
		ui.Column(c).FillWidth().Padding(12).Gap(8).Radius(t.Radius).Border(1, color).Background(color.Alpha(0.08)).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				components.Icon(c, icon).Size(16, 16).TextColor(color)
				components.Text(c, text).FontSize(13).FontWeight(600).TextColor(color)
			})
			ui.Row(c).Gap(8).Children(buttons)
		})
	}
	if d.snapshot.Error != "" && d.snapshot.Error != d.errorAck {
		card(t.Danger, lucide.CircleX(), d.snapshot.Error, func() {
			components.IconButton(c, lucide.X(), d.tr(c, "dismiss"), components.IconButtonCompact).
				OnClick(func() { d.errorAck = d.snapshot.Error })
		})
	}
	if d.notice.text != "" && d.notice.level != noticeInfo {
		color, icon := t.Warning, lucide.TriangleAlert()
		if d.notice.level == noticeError {
			color, icon = t.Danger, lucide.CircleX()
		}
		card(color, icon, d.notice.text, func() {
			if d.notice.action != nil {
				components.Button(c, d.notice.action.label, components.ButtonSecondary).OnClick(d.notice.action.fn)
			}
			components.IconButton(c, lucide.X(), d.tr(c, "dismiss"), components.IconButtonCompact).
				OnClick(func() { d.notice = notice{} })
		})
	}
}

func (d *desktop) recordView(c *ui.Context) {
	t := c.Theme()
	s := d.snapshot
	levels := &ui.MeterLevels{Warning: 0.75, Critical: 0.92}
	surfaceCard(c, func() {
		ui.Row(c).Gap(16).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Row(c).Gap(14).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Size(46, 46).Radius(t.Radius).Border(1, t.Border).Center().Children(func() {
					components.Icon(c, lucide.Mic()).Size(20, 20)
				})
				ui.Column(c).Gap(2).Children(func() {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						components.Text(c, d.stateLabel(c, s.State)).FontSize(13).FontWeight(600)
						components.Badge(c, d.captureLabel(c, d.settings.CaptureMode))
					})
					components.Text(c, fmt.Sprintf("%02d:%02d:%02d", int(s.Duration.Hours()), int(s.Duration.Minutes())%60, int(s.Duration.Seconds())%60)).
						Font("monospace").FontFeatures("tnum").FontSize(30).Bold()
				})
			})
			ui.Spacer(c)
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if s.State == app.Idle {
					if d.needsSignIn() {
						components.Button(c, d.tr(c, "signInToRecord"), components.ButtonPrimary).Disabled(d.busy).OnClick(d.connectAccount)
						if d.deviceCode != "" {
							components.Text(c, d.trf(c, "approveCode", map[string]any{"code": d.deviceCode})).FontSize(12).FontWeight(600)
						}
					} else {
						// Set disabled on the parent before constructing the styled button,
						// so Onevra applies its disabled appearance as well as semantics.
						ui.Row(c).Disabled(!d.canRecord()).Children(func() {
							components.Button(c, d.tr(c, "startRecording"), components.ButtonPrimary).
								Label(d.tr(c, "startRecording")).
								OnClick(d.start)
						})
					}
				} else {
					if s.State == app.Recording {
						components.Button(c, d.tr(c, "pause"), components.ButtonSecondary).
							Disabled(d.busy).
							OnClick(func() { d.async(d.service.Pause) })
					}
					if s.State == app.Paused {
						components.Button(c, d.tr(c, "resume"), components.ButtonPrimary).
							Disabled(!d.canRecord()).
							OnClick(d.resume)
					}
					components.Button(c, d.tr(c, "stopRecording"), components.ButtonSecondary).
						Disabled(d.busy || s.State == app.Stopping).
						OnClick(d.stop)
				}
			})
		})
		components.Text(c, d.tr(c, "batchTranscriptionHint")).FontSize(11).TextColor(t.TextMuted)
		ui.Divider(c)
		microphone := d.settings.CaptureMode != "System audio only"
		system := d.settings.CaptureMode != "Microphone only"
		ui.Row(c).Gap(12).Wrap().Children(func() {
			ui.Column(c).Grow(2).MinWidth(240).Gap(5).Children(func() {
				components.Text(c, d.tr(c, "sessionTitle")).FontSize(11).FontWeight(600).TextColor(t.TextMuted)
				components.TextBox(c.Key("title"), &d.title, components.TextBoxOptions{}).
					Placeholder(d.tr(c, "meetingTitle")).Disabled(s.State != app.Idle)
			})
		})
		ui.Row(c).Gap(14).Wrap().Children(func() {
			ui.Column(c).Grow(1).MinWidth(220).Padding(10, 14).Gap(8).Radius(t.Radius).Border(1, t.Border).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Children(func() {
					mic := components.Checkbox(c.Key("capture-microphone"), &microphone, "").Label(d.tr(c, "microphone")).Disabled(d.busy || s.State != app.Idle && s.State != app.Paused || microphone && !system)
					if mic.Changed() {
						d.setCaptureInputs(microphone, system)
					}
					components.Icon(c, lucide.Mic()).Size(13, 13).MarginStart(10)
					components.Text(c, d.tr(c, "microphone")).FontSize(12).FontWeight(600).MarginStart(6)
					ui.Spacer(c)
					components.Text(c, fmt.Sprintf("%d%%", int(audio.MeterLevel(s.MicrophoneLevel)*100+0.5))).Font("monospace").FontFeatures("tnum").FontSize(11).TextColor(t.TextMuted)
				})
				ui.Meter(c, audio.MeterLevel(s.MicrophoneLevel), 0, 1, levels).FillWidth().Label(d.tr(c, "microphone"))
			})
			ui.Column(c).Grow(1).MinWidth(220).Padding(10, 14).Gap(8).Radius(t.Radius).Border(1, t.Border).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Children(func() {
					sys := components.Checkbox(c.Key("capture-system"), &system, "").Label(d.tr(c, "systemAudio")).Disabled(d.busy || s.State != app.Idle && s.State != app.Paused || system && !microphone)
					if sys.Changed() {
						d.setCaptureInputs(microphone, system)
					}
					components.Icon(c, lucide.Volume2()).Size(13, 13).MarginStart(10)
					components.Text(c, d.tr(c, "systemAudio")).FontSize(12).FontWeight(600).MarginStart(6)
					ui.Spacer(c)
					components.Text(c, fmt.Sprintf("%d%%", int(audio.MeterLevel(s.SystemLevel)*100+0.5))).Font("monospace").FontFeatures("tnum").FontSize(11).TextColor(t.TextMuted)
				})
				ui.Meter(c, audio.MeterLevel(s.SystemLevel), 0, 1, levels).FillWidth().Label(d.tr(c, "systemAudio"))
			})
		})
	})
	ui.Column(c).Grow(1).MinHeight(0).Padding(18, 20).Gap(12).Radius(t.Radius).Border(1, t.Border).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			components.Text(c, d.tr(c, "liveTranscript")).FontSize(16).Bold()
			ui.Spacer(c)
			components.Badge(c, d.trf(c, "segmentsBadge", map[string]any{"count": len(s.Segments)}))
		})
		if len(s.Segments) == 0 && s.Partial == "" {
			ui.Column(c).Grow(1).Center().Gap(8).Padding(24).Radius(t.Radius).Border(1, t.Border).Children(func() {
				ui.Box(c).Size(36, 36).Radius(t.Radius).Border(1, t.Border).Center().Children(func() {
					components.Icon(c, lucide.FileText()).Size(16, 16)
				})
				components.Text(c, d.tr(c, "waitingForSpeech")).FontSize(14).FontWeight(600)
				components.Text(c, d.tr(c, "waitingDesc")).FontSize(12).TextColor(t.TextMuted).TextAlign(ui.Center)
			})
		}
		rows := transcriptRows(s.Segments)
		d.liveList.Key = func(i int) any {
			if i < len(rows) {
				return rows[i].ID
			}
			return "partial"
		}
		list := ui.List(c.Key("live"), &d.liveList, len(rows)+1, func(i int) {
			if i < len(rows) {
				ui.Box(c).FillWidth().Padding(3, 0).Children(func() {
					renderSegmentRow(c, rows[i], d.trf(c, "speaker", map[string]any{"who": speakerOf(rows[i])}))
				})
			} else if s.Partial != "" {
				ui.Row(c).FillWidth().Padding(10, 12).Gap(10).Radius(t.Radius).Border(1, t.Border).AlignItems(ui.Center).Children(func() {
					components.Badge(c, d.tr(c, "liveBadge"))
					components.Text(c, s.Partial).Grow(1).FontSize(13).Italic().TextColor(t.TextMuted)
				})
			} else {
				ui.Box(c).Height(1)
			}
		}).Grow(1).FillWidth()
		if len(s.Segments) == 0 && s.Partial == "" {
			list.Grow(0).Height(1)
		}
	})
}
func speakerOf(s transcript.Segment) string {
	who := strings.TrimSpace(s.Speaker)
	if who == "" {
		who = "1"
	}
	return who
}

func transcriptRows(segments []transcript.Segment) []transcript.Segment {
	rows := make([]transcript.Segment, 0, len(segments))
	for _, segment := range segments {
		if len(rows) > 0 {
			last := &rows[len(rows)-1]
			gap := segment.StartMS - last.EndMS
			if speakerOf(*last) == speakerOf(segment) && gap <= 20_000 {
				if gap > 2000 && endsSentence(last.Text) {
					last.Text = strings.TrimSpace(last.Text) + "\n\n"
					segment.Text = strings.TrimLeft(segment.Text, " \t")
				}
				last.Text += segment.Text
				last.EndMS = segment.EndMS
				continue
			}
		}
		rows = append(rows, segment)
	}
	for i := range rows {
		rows[i].Text = splitLongParagraphs(strings.TrimSpace(rows[i].Text))
	}
	return rows
}

func endsSentence(text string) bool {
	text = strings.TrimSpace(text)
	text = strings.TrimRight(text, "\"'”’)]")
	return strings.HasSuffix(text, ".") || strings.HasSuffix(text, "!") || strings.HasSuffix(text, "?") || strings.HasSuffix(text, "…")
}

func splitLongParagraphs(text string) string {
	var parts []string
	for _, part := range strings.Split(text, "\n\n") {
		for len(part) > 900 {
			cut := strings.LastIndexAny(part[:500], ".!?…") + 1
			if cut == 0 {
				cut = strings.IndexAny(part[500:], ".!?…") + 501
				if cut < 500 || cut > 750 {
					cut = strings.LastIndex(part[:500], " ")
				}
			}
			if cut <= 0 || cut >= len(part) {
				break
			}
			parts = append(parts, strings.TrimSpace(part[:cut]))
			part = strings.TrimSpace(part[cut:])
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "\n\n")
}
func (d *desktop) segmentLabel(c *ui.Context, s transcript.Segment) string {
	return fmt.Sprintf("[%02d:%02d] %s  %s", s.StartMS/60000, s.StartMS/1000%60, d.trf(c, "speaker", map[string]any{"who": speakerOf(s)}), s.Text)
}
func (d *desktop) historyView(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).Grow(1).MinHeight(0).Gap(16).AlignItems(ui.Stretch).Children(func() {
		ui.Column(c).Width(330).Shrink(0).Padding(16).Gap(12).Radius(t.Radius).Border(1, t.Border).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				components.Text(c, d.tr(c, "meetings")).FontSize(15).Bold()
				ui.Spacer(c)
				components.Badge(c, fmt.Sprintf("%d", len(d.meetings)))
			})
			ui.Row(c).Gap(6).Children(func() {
				components.TextBox(c, &d.search, components.TextBoxOptions{}).
					Placeholder(d.tr(c, "searchPlaceholder")).Grow(1)
				components.Button(c, d.tr(c, "search"), components.ButtonSecondary).Disabled(d.busy).OnClick(d.history)
			})
			ui.Scroll(c.Key("meetings")).Grow(1).Gap(6).Children(func() {
				if len(d.meetings) == 0 {
					ui.Column(c).Padding(20, 12).Gap(4).Center().Children(func() {
						components.Text(c, d.tr(c, "noMeetings")).FontSize(13).FontWeight(600)
						components.Text(c, d.tr(c, "noMeetingsDesc")).FontSize(11).TextColor(t.TextMuted).TextAlign(ui.Center)
					})
				}
				for _, m := range d.meetings {
					selected := d.selected == m.ID
					row := ui.ButtonBase(c.Key(m.ID)).FillWidth().Padding(10, 12).Radius(t.Radius).Border(1, t.Border).AlignItems(ui.Start)
					if selected {
						row.Background(t.SurfacePressed)
					} else if row.Hovered() {
						row.Background(t.SurfaceHover)
					}
					row.Label(m.Title).Children(func() {
						ui.Column(c).Grow(1).Gap(4).AlignItems(ui.Start).Children(func() {
							components.Text(c, m.Title).FontSize(13).FontWeight(600).SingleLine()
							meta := m.CreatedAt.Format("Jan 2, 2006 · 15:04")
							if m.CreatedAt.IsZero() {
								meta = d.tr(c, "savedLocally")
							}
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								components.Text(c, meta).FontSize(11).TextColor(t.TextMuted)
								if m.InterruptedAt != nil && !m.TranscriptComplete {
									components.Badge(c, d.tr(c, "interruptedMeeting"))
								}
								if m.BatchPending {
									components.Badge(c, d.tr(c, "transcriptionPending"))
								} else if m.RecoveryFailed {
									components.Badge(c, d.tr(c, "transcriptionRecoveryFailed"))
								}
								if m.DocumentID != "" {
									components.Badge(c, d.tr(c, "synced"))
								}
							})
						})
					}).OnClick(func() { d.openMeeting(m.ID) })
				}
			})
		})
		ui.Column(c).Grow(1).MinWidth(0).Padding(18, 20).Gap(14).Radius(t.Radius).Border(1, t.Border).Children(func() {
			var activeMeeting *storage.Meeting
			for i := range d.meetings {
				if d.meetings[i].ID == d.selected {
					activeMeeting = &d.meetings[i]
					break
				}
			}
			ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					heading := d.tr(c, "transcriptReader")
					sub := d.tr(c, "selectMeeting")
					if activeMeeting != nil {
						heading = activeMeeting.Title
						sub = d.trf(c, "finalizedSegments", map[string]any{"count": len(d.detail)})
					} else if d.selected != "" {
						sub = d.trf(c, "meetingSegments", map[string]any{"id": d.selected, "count": len(d.detail)})
					}
					components.Text(c, heading).FontSize(16).Bold().SingleLine()
					components.Text(c, sub).FontSize(12).TextColor(t.TextMuted)
				})
				components.Button(c, d.tr(c, "copyTranscript"), components.ButtonSecondary).Disabled(d.selected == "").OnClick(func() {
					var b strings.Builder
					for _, s := range transcriptRows(d.detail) {
						b.WriteString(d.segmentLabel(c, s) + "\n")
					}
					c.Services().WriteClipboard(b.String())
				})
				components.Button(c, d.tr(c, "openTitenMeeting"), components.ButtonSecondary).Disabled(activeMeeting == nil || activeMeeting.CloudMeetingID == "").OnClick(func() {
					if activeMeeting != nil {
						_ = mygo.Shell.OpenExternal(activeMeeting.CloudEndpoint + "/meetings/" + activeMeeting.CloudMeetingID)
					}
				})
			})
			ui.Divider(c)
			if activeMeeting != nil && activeMeeting.InterruptedAt != nil {
				lastFinalMS := int64(-1)
				for _, segment := range d.detail {
					if segment.EndMS > lastFinalMS {
						lastFinalMS = segment.EndMS
					}
				}
				message := d.tr(c, "interruptedTranscript")
				if lastFinalMS >= 0 {
					stamp := fmt.Sprintf("%02d:%02d", lastFinalMS/60000, lastFinalMS/1000%60)
					message = d.trf(c, "interruptedTranscriptAfter", map[string]any{"time": stamp})
				}
				components.Text(c, message).FontSize(12).TextColor(t.TextMuted)
			}
			if activeMeeting != nil && activeMeeting.BatchPending {
				components.Text(c, d.tr(c, "transcriptionPendingDetail")).FontSize(12).TextColor(t.TextMuted)
			} else if activeMeeting != nil && activeMeeting.RecoveryFailed {
				components.Text(c, d.tr(c, "transcriptionRecoveryFailedDetail")).FontSize(12).TextColor(t.TextMuted)
			}
			ui.Scroll(c.Key("detail")).Grow(1).FillWidth().Gap(8).Children(func() {
				if len(d.detail) == 0 {
					ui.Column(c).Grow(1).Padding(32, 16).Center().Gap(6).Radius(t.Radius).Border(1, t.Border).Children(func() {
						components.Icon(c, lucide.FileText()).Size(20, 20).TextColor(t.TextMuted)
						components.Text(c, d.tr(c, "noSegments")).FontSize(13).FontWeight(600)
						components.Text(c, d.tr(c, "noSegmentsDesc")).FontSize(12).TextColor(t.TextMuted)
					})
				}
				for _, s := range transcriptRows(d.detail) {
					renderSegmentRow(c, s, d.trf(c, "speaker", map[string]any{"who": speakerOf(s)}))
				}
			})

		})
	})
}
func (d *desktop) settingsView(c *ui.Context) {
	t := c.Theme()
	ui.Scroll(c.Key("settings")).Grow(1).FillWidth().Gap(16).Children(func() {
		ui.Row(c).Padding(12, 16).Gap(12).Radius(t.Radius).Border(1, t.Border).AlignItems(ui.Center).Children(func() {
			components.Icon(c, lucide.KeyRound()).Size(16, 16).TextColor(t.TextMuted)
			components.Text(c, d.trf(c, "tokenNote", map[string]any{"store": platform.CredentialStore(runtime.GOOS)})).FontSize(12).FontWeight(500).Grow(1)
			components.Button(c, d.tr(c, "openLogs"), components.ButtonSecondary).OnClick(func() {
				mygo.Shell.ShowItemInFolder(filepath.Join(d.dir, "logs", "titen.log"))
			})
		})
		ui.Row(c).Gap(16).AlignItems(ui.Stretch).Wrap().Children(func() {
			surfaceCard(c, func() {
				cardHeader(c, lucide.KeyRound(), d.tr(c, "accountTitle"), d.tr(c, "accountDesc"))
				ui.Divider(c)
				ui.Column(c).Gap(5).Children(func() {
					components.Text(c, d.tr(c, "serverEndpoint")).FontSize(12).FontWeight(600)
					components.TextBox(c.Key("server-endpoint"), &d.endpointInput, components.TextBoxOptions{}).Placeholder(saas.ProductionEndpoint)
					components.Text(c, d.tr(c, "endpointHint")).FontSize(11).TextColor(t.TextMuted)
				})
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
					components.Button(c, d.tr(c, "signInBrowser"), components.ButtonSecondary).Disabled(d.busy || d.snapshot.State != app.Idle).OnClick(d.connectAccount)
					components.Button(c, d.tr(c, "signOut"), components.ButtonSecondary).Disabled(d.busy || d.snapshot.State != app.Idle || d.deviceToken == "").OnClick(d.signOut)
					status := d.tr(c, "notSignedIn")
					if d.deviceToken != "" {
						status = d.tr(c, "signedIn")
					}
					components.Text(c, status).FontSize(12).TextColor(t.TextMuted)
				})
				if d.deviceCode != "" {
					components.Text(c, d.trf(c, "approveCode", map[string]any{"code": d.deviceCode})).FontSize(13).FontWeight(600)
				}
				ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
					components.Button(c, d.tr(c, "openBilling"), components.ButtonSecondary).OnClick(func() { _ = mygo.Shell.OpenExternal(d.settings.ServerEndpoint + "/billing") })
					components.Button(c, d.tr(c, "refreshBalance"), components.ButtonSecondary).Disabled(d.probing).OnClick(d.checkAccount)
					components.Text(c, d.balanceLabel(c)).FontSize(12).TextColor(t.TextMuted)
				})
				components.Button(c, d.tr(c, "googleSettings"), components.ButtonSecondary).OnClick(func() { _ = mygo.Shell.OpenExternal(d.settings.ServerEndpoint + "/settings") })
				ui.Column(c).Gap(5).Children(func() {
					components.Text(c, d.tr(c, "language")).FontSize(12).FontWeight(600)
					sel := components.NativeSelect(c, &d.settings.Language, []components.NativeSelectOption[string]{
						{Value: locales.System, Label: d.tr(c, "langSystem")},
						{Value: locales.English, Label: "English"},
						{Value: locales.Indonesian, Label: "Bahasa Indonesia"},
					})
					sel.Trigger.FillWidth().Label(d.tr(c, "language"))
					if sel.Changed() {
						d.applyLanguage()
						d.refreshLocale()
						cfg := d.settings
						d.tasks.Add(1)
						go func() {
							defer d.tasks.Done()
							if err := app.SaveSettings(d.dir, cfg); err != nil {
								d.win.Update(func() { d.fail(err) })
							}
						}()
					}
				})
			}).Grow(1).Basis(380).MinWidth(320)

			surfaceCard(c, func() {
				cardHeader(c, lucide.Mic(), d.tr(c, "audioTitle"), d.tr(c, "audioDesc"))
				ui.Divider(c)
				ui.Column(c).Gap(6).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Children(func() {
						components.Text(c, d.tr(c, "microphone")).FontSize(12).FontWeight(600)
						ui.Spacer(c)
						components.Button(c, d.tr(c, "refreshMics"), components.ButtonSecondary).Disabled(d.busy || d.microphoneTesting).OnClick(d.refreshDevices)
					})
					options := []components.NativeSelectOption[string]{
						{Value: "System default", Label: d.tr(c, "systemDefault")},
					}
					for _, device := range d.devices {
						options = append(options, components.NativeSelectOption[string]{Value: deviceLabel(device), Label: deviceLabel(device)})
					}
					components.NativeSelect(c.Key("microphone"), &d.microphone, options).Trigger.FillWidth().Label(d.tr(c, "microphone"))
				})
				ui.Column(c).Padding(12).Gap(8).Radius(t.Radius).Border(1, t.Border).Children(func() {
					ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
						if d.microphoneTesting {
							components.Button(c, d.tr(c, "stopMicTest"), components.ButtonSecondary).OnClick(func() { d.microphoneTestCancel() })
						} else {
							components.Button(c, d.tr(c, "testMic"), components.ButtonSecondary).Disabled(d.busy || d.snapshot.State != app.Idle).OnClick(d.testMicrophone)
						}
						ui.Meter(c, d.microphoneTestLevel, 0, 1, &ui.MeterLevels{Warning: 0.75, Critical: 0.92}).Grow(1).MinWidth(140).Label(d.tr(c, "testMic"))
					})
					if d.microphoneTestStatus != "" {
						components.Text(c, d.microphoneTestStatus).FontSize(12).FontWeight(500)
					}
					components.Text(c, d.tr(c, "micTestNote")).FontSize(11).TextColor(t.TextMuted)
					if runtime.GOOS == "windows" {
						components.Button(c, d.tr(c, "micPrivacySettings"), components.ButtonSecondary).OnClick(func() {
							if err := mygo.Shell.OpenExternal("ms-settings:privacy-microphone"); err != nil {
								d.fail(err)
							}
						})
					}
				})
				ui.Column(c).Gap(5).Children(func() {
					components.Text(c, d.tr(c, "audioSources")).FontSize(12).FontWeight(600)
					components.NativeSelect(c.Key("capture-mode"), &d.settings.CaptureMode, []components.NativeSelectOption[string]{
						{Value: "Both", Label: d.tr(c, "captureBoth")},
						{Value: "Microphone only", Label: d.tr(c, "captureMic")},
						{Value: "System audio only", Label: d.tr(c, "captureSystem")},
					}).Trigger.FillWidth().Label(d.tr(c, "audioSources"))
				})
				ui.Column(c).Gap(4).Children(func() {
					components.Checkbox(c.Key("batch-only"), &d.settings.BatchOnly, "").Label(d.tr(c, "batchOnly")).Disabled(d.busy || d.snapshot.State != app.Idle)
					components.Text(c, d.tr(c, "batchTranscriptionHint")).FontSize(11).TextColor(t.TextMuted)
					components.Checkbox(c.Key("retain-audio"), &d.settings.RetainFullAudio, "").Label(d.tr(c, "retainFullAudio")).Disabled(d.busy || d.snapshot.State != app.Idle && d.snapshot.State != app.Paused)
					components.Text(c, d.tr(c, "retainFullAudioHint")).FontSize(11).TextColor(t.TextMuted)
					components.Checkbox(c.Key("drive-archive"), &d.settings.ArchiveToDrive, "").Label(d.tr(c, "driveArchive")).Disabled(d.busy || d.snapshot.State != app.Idle)
					components.Text(c, d.tr(c, "driveArchiveHint")).FontSize(11).TextColor(t.TextMuted)
				})
				ui.Column(c).Gap(5).Children(func() {
					components.Text(c, d.tr(c, "helperExe")).FontSize(12).FontWeight(600)
					components.TextBox(c.Key("helper"), &d.settings.HelperPath, components.TextBoxOptions{}).Label(d.tr(c, "helperExe"))
				})
				components.Text(c, d.tr(c, "headphonesNote")).FontSize(11).TextColor(t.TextMuted)
			}).Grow(1).Basis(380).MinWidth(320)
		})
		ui.Row(c).FillWidth().Children(func() {
			ui.Spacer(c)
			components.Button(c, d.tr(c, "saveSettings"), components.ButtonPrimary).Disabled(d.busy || d.microphoneTesting || d.snapshot.State != app.Idle && d.snapshot.State != app.Paused).OnClick(d.save)
		})
	})
}

func (d *desktop) menu() *mygo.Menu {
	items := []*mygo.MenuItem{
		{Label: locales.T("menuOpen"), Click: func(*mygo.MenuItem, *mygo.Window) { d.win.Show(); d.win.Focus() }},
		{ID: "start", Label: locales.T("menuStart"), Click: func(*mygo.MenuItem, *mygo.Window) { d.start() }},
		{ID: "pause", Label: locales.T("menuPause"), Click: func(*mygo.MenuItem, *mygo.Window) { d.async(d.service.Pause) }},
		{ID: "resume", Label: locales.T("menuResume"), Click: func(*mygo.MenuItem, *mygo.Window) { d.resume() }},
		{ID: "stop", Label: locales.T("menuStop"), Click: func(*mygo.MenuItem, *mygo.Window) { d.stop() }},
	}
	if runtime.GOOS == "windows" {
		items = append(items, mygo.Separator(), updater.MenuItem())
	}
	items = append(items, mygo.Separator(), &mygo.MenuItem{Label: locales.T("menuQuit"), Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }})
	return mygo.NewMenu(items)
}

func (d *desktop) syncTrayMenu() {
	if d.trayMenu == nil {
		return
	}
	d.trayMenu.ItemByID("start").SetEnabled(d.canRecord() && d.snapshot.State == app.Idle)
	d.trayMenu.ItemByID("pause").SetEnabled(!d.busy && d.snapshot.State == app.Recording)
	d.trayMenu.ItemByID("resume").SetEnabled(d.canRecord() && d.snapshot.State == app.Paused)
	d.trayMenu.ItemByID("stop").SetEnabled(!d.busy && (d.snapshot.State == app.Recording || d.snapshot.State == app.Paused))
}

func (d *desktop) ready() {
	d.shell = sidebar.NewShell(sidebar.ShellOptions{
		Title:    locales.T("appTitle"),
		Width:    1000,
		Height:   760,
		MinWidth: 720, MinHeight: 560,
		StateKey:     "main",
		LeftWidth:    220,
		Left:         d.nav,
		Content:      d.view,
		ContentTitle: d.titlebar,
	})
	d.win = d.shell.Window()
	if runtime.GOOS == "windows" {
		if err := d.win.SetIcon(appIcon); err != nil {
			slog.Error("set window icon", "error", err)
		}
	}
	d.win.OnClose(func(e *mygo.CloseEvent) {
		if !d.quitting {
			e.PreventDefault()
			d.win.Hide()
		}
	})
	var err error
	d.trayMenu = d.menu()
	d.syncTrayMenu()
	if runtime.GOOS == "darwin" {
		dockIcon, iconErr := branding.Icon(appIcon)
		if iconErr != nil {
			slog.Error("prepare dock icon", "error", iconErr)
			dockIcon = appIcon
		}
		if err := mygo.App.Dock.SetIcon(dockIcon); err != nil {
			slog.Error("set Dock icon", "error", err)
		}
	}
	d.tray, err = mygo.NewTray(mygo.TrayOptions{Icon: trayIcon(), ToolTip: locales.Tf("tipPrefix", map[string]any{"state": locales.T("state.Ready")}), Menu: d.trayMenu})
	if err != nil {
		d.failText(d.t("menuBarUnavailable") + " " + err.Error())
	}
	d.probe()
	d.refreshDevices()
	d.checkUpdateOnStart()
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		beat := time.NewTicker(5 * time.Minute)
		defer beat.Stop()
		for {
			select {
			case <-d.root.Done():
				return
			case <-beat.C:
				d.win.Update(d.probe)
			}
		}
	}()
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-d.root.Done():
				return
			case <-ticker.C:
				s := d.service.Snapshot()
				d.win.Update(func() {
					d.snapshot = s
					if d.tray != nil {
						if ready := d.canRecord(); ready != d.trayCanRecord || s.State != d.trayState {
							d.trayCanRecord, d.trayState = ready, s.State
							d.syncTrayMenu()
						}
						if d.microphoneTesting {
							d.tray.SetToolTip(locales.T("tipMicTest"))
						} else {
							d.tray.SetToolTip(locales.Tf("tipPrefix", map[string]any{"state": locales.T("state." + string(s.State))}))
						}
					}
				})
			}
		}
	}()
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		if d.quitting {
			return
		}
		e.PreventDefault()
		if d.quitRequested {
			return
		}
		d.quitRequested = true
		if d.microphoneTestCancel != nil {
			d.microphoneTestCancel()
		}
		if d.busy {
			d.warn("waitBeforeQuit")
			d.win.Show()
		}
		d.busy = true
		d.cancel()
		go d.drainAndQuit()
		// A wedged main thread cannot run the posted quit either.
		time.AfterFunc(30*time.Second, func() { os.Exit(0) })
	})
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		if d.tray != nil {
			d.tray.Destroy()
		}
		d.cancel()
	})
}

const quitDrainTimeout = 15 * time.Second

// drainAndQuit stops background work and the meeting, then re-invokes the
// quit the listener prevented. A task wedged in an uncancellable call gets
// at most quitDrainTimeout before quit proceeds anyway.
func (d *desktop) drainAndQuit() {
	drained := make(chan struct{})
	go func() {
		d.tasks.Wait()
		_ = d.service.Stop(context.Background())
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(quitDrainTimeout):
	}
	d.win.Update(func() { d.quitting = true; mygo.App.Quit() })
}

//go:embed resources/icon.png
var appIcon []byte

func trayIcon() []byte {
	icon, err := branding.Icon(appIcon)
	if err != nil {
		return appIcon
	}
	src, err := png.Decode(bytes.NewReader(icon))
	if err != nil {
		return appIcon
	}
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	xdraw.ApproxBiLinear.Scale(img, img.Bounds(), src, src.Bounds(), draw.Over, nil)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		return appIcon
	}
	return b.Bytes()
}

var version = "dev"

func currentVersion() string {
	if packaged := mygo.App.Version(); packaged != "" {
		return packaged
	}
	return version
}

// checkUpdateOnStart asks the web app which release is current and opens the
// update dialog when this build is behind it. Builds that install their own
// updates, as the signed Windows installer does, keep their own prompt.
func (d *desktop) checkUpdateOnStart() {
	endpoint := d.settings.ServerEndpoint
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		if mygo.Updater.Enabled() {
			return
		}
		ctx, cancel := context.WithTimeout(d.root, 20*time.Second)
		defer cancel()
		release, err := update.Fetch(ctx, endpoint)
		if err != nil {
			slog.Warn("update check", "error", err)
			return
		}
		if !update.Newer(currentVersion(), release.Version) {
			return
		}
		d.win.Update(func() {
			d.update = release
			d.updateOpen = true
		})
	}()
}

func defaultServerEndpoint() string {
	if mygo.IsDev() {
		return saas.DefaultEndpoint
	}
	return saas.ProductionEndpoint
}

func main() {
	dir, err := os.UserConfigDir()
	if err != nil {
		slog.Error("config directory", "error", err)
		os.Exit(1)
	}
	dir = filepath.Join(dir, "Titen")
	if err = os.MkdirAll(dir, 0700); err != nil {
		slog.Error("create config directory", "error", err)
		os.Exit(1)
	}
	logDir := filepath.Join(dir, "logs")
	if err = os.MkdirAll(logDir, 0700); err != nil {
		slog.Error("create log directory", "error", err)
	} else {
		logPath := filepath.Join(logDir, "titen.log")
		logFile, logErr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if logErr != nil {
			slog.Error("open log file", "error", logErr)
		} else {
			defer logFile.Close()
			slog.SetDefault(slog.New(slog.NewJSONHandler(io.MultiWriter(os.Stderr, logFile), nil)))
			slog.Info("logging initialized", "path", logPath)
		}
	}
	cfg, err := app.LoadSettingsWithDefaultEndpoint(dir, defaultServerEndpoint())
	if err != nil {
		slog.Error("settings", "error", err)
		os.Exit(1)
	}
	if cfg.HelperPath == "" {
		exe, _ := os.Executable()
		cwd, _ := os.Getwd()
		cfg.HelperPath = platform.HelperPath(runtime.GOOS, exe, cwd)
	}

	store, err := storage.Open(filepath.Join(dir, "titen.sqlite3"))
	if err != nil {
		slog.Error("open database", "error", err)
		os.Exit(1)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := store.RecoverInterruptedMeetings(ctx); err != nil {
		slog.Error("recover interrupted meetings", "error", err)
		os.Exit(1)
	}
	endpoint := cfg.ServerEndpoint
	d := &desktop{service: app.NewService(store), store: store, dir: dir, settings: cfg, endpointInput: endpoint, page: "Record", onboardingOpen: !cfg.OnboardingCompleted, root: ctx, cancel: cancel, microphone: "System default", audioPermissionGated: runtime.GOOS == "darwin"}
	d.service.RecordingsDir = filepath.Join(dir, "recordings")
	// Keychain calls never run on the main thread: a stalled securityd reply
	// would freeze startup before the window opens and block every quit.
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		token, err := auth.GetSecret(saas.TokenKey(endpoint))
		if err != nil || token == "" {
			return
		}
		client := &saas.Client{BaseURL: endpoint, Token: token}
		d.service.ResumeAudioUploads(ctx, client)
		d.service.ResumeDriveArchives(ctx, client)
	}()
	d.liveList.FollowEnd = true
	if cfg.MicrophoneID != "" {
		d.microphone = cfg.MicrophoneID
	}
	d.applyLanguage()
	mygo.App.SetName("Titen")
	if runtime.GOOS == "windows" {
		mygo.Use(updaternative.Plugin)
	}
	slog.Info("starting Titen", "version", currentVersion(), "os", runtime.GOOS, "arch", runtime.GOARCH)
	mygo.App.OnWindowAllClosed(func() {})
	mygo.App.WhenReady(d.ready)
	err = mygo.App.Run()
	cancel()
	d.tasks.Wait()
	if err != nil {
		slog.Error("desktop", "error", err)
		os.Exit(1)
	}
}

func surfaceCard(c *ui.Context, body func()) ui.Element {
	t := c.Theme()
	return ui.Column(c).Padding(20).Gap(14).Radius(t.Radius).Border(1, t.Border).Children(body)
}

func cardHeader(c *ui.Context, icon *ui.SVG, title, subtitle string) {
	t := c.Theme()
	ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
		if icon != nil {
			ui.Box(c).Size(30, 30).Radius(t.Radius).Border(1, t.Border).Center().Children(func() {
				components.Icon(c, icon).Size(15, 15)
			})
		}
		ui.Column(c).Grow(1).Gap(2).Children(func() {
			components.Text(c, title).FontSize(15).FontWeight(600)
			if subtitle != "" {
				components.Text(c, subtitle).FontSize(12).TextColor(t.TextMuted)
			}
		})
	})
}

func renderSegmentRow(c *ui.Context, s transcript.Segment, speaker string) {
	t := c.Theme()
	stamp := fmt.Sprintf("%02d:%02d", s.StartMS/60000, s.StartMS/1000%60)
	ui.Row(c).FillWidth().Padding(10, 12).Gap(12).Radius(t.Radius).Border(1, t.Border).AlignItems(ui.Start).Children(func() {
		ui.Box(c).Padding(2, 7).Radius(t.Radius-2).Border(1, t.Border).Shrink(0).Children(func() {
			components.Text(c, stamp).Font("monospace").FontFeatures("tnum").FontSize(11).TextColor(t.TextMuted)
		})
		components.Badge(c, speaker)
		components.Text(c, s.Text).Grow(1).FontSize(13).LineHeight(1.45).
			Label(stamp + " " + speaker)
	})
}

func deviceLabel(device audio.Device) string { return device.Name + " [" + device.ID + "]" }

func (d *desktop) testMicrophone() {
	if d.busy || d.microphoneTesting || d.service.Snapshot().State != app.Idle {
		return
	}
	cfg := audio.CaptureConfig{HelperPath: d.settings.HelperPath, MicrophoneID: d.settings.MicrophoneID}
	if d.microphone == "System default" {
		cfg.MicrophoneID = ""
	} else {
		for _, device := range d.devices {
			if deviceLabel(device) == d.microphone {
				cfg.MicrophoneID = device.ID
			}
		}
	}
	ctx, cancel := context.WithTimeout(d.root, 10*time.Second)
	d.microphoneTestCancel = cancel
	d.microphoneTesting = true
	d.microphoneTestLevel = 0
	d.microphoneTestStatus = locales.T("micTestSpeak")
	d.tasks.Add(1)
	go func() {
		defer d.tasks.Done()
		defer cancel()
		result, err := audio.TestMicrophone(ctx, cfg, func(level float64) { d.win.Update(func() { d.microphoneTestLevel = level }) })
		d.win.Update(func() {
			d.microphoneTesting = false
			d.microphoneTestLevel = 0
			d.microphoneTestCancel = nil
			switch {
			case err != nil:
				d.microphoneTestStatus = err.Error()
			case result.Peak < 0.01:
				d.microphoneTestStatus = locales.T("micTestNoSignal")
			default:
				d.microphoneTestStatus = locales.T("micTestSignal")
			}
		})
	}()
}
