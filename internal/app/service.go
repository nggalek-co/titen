package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"titen/internal/audio"
	"titen/internal/saas"
	"titen/internal/storage"
	"titen/internal/transcript"
	"titen/internal/transcription"
)

type State string

const (
	Idle      State = "Ready"
	Starting  State = "Starting"
	Recording State = "Recording"
	Paused    State = "Paused"
	Stopping  State = "Finishing"
)

const preAuthorizationAudioChunks = 1250

// Local retained audio is bounded: about five hours of WAV before the
// writer stops the meeting with a clear message.
const audioRecordingLimitBytes = 600 << 20

type Snapshot struct {
	State                        State
	MeetingID                    string
	Partial                      string
	Segments                     []transcript.Segment
	Duration                     time.Duration
	MicrophoneLevel, SystemLevel float64
	MinutesLeft                  int
	MinutesKnown                 bool
	TranscriptionStatus          transcription.ConnectionStatus
	Error                        string
}

type Service struct {
	Store           *storage.Store
	RecordingsDir   string
	op              sync.Mutex
	mu              sync.Mutex
	state           Snapshot
	settings        Settings
	recorder        *transcription.Recorder
	client          *saas.Client
	batch           atomic.Bool
	liveGap         atomic.Bool
	networkCancel   context.CancelFunc
	recoveryCtx     context.Context
	recorderMu      sync.Mutex
	batchWorkers    map[string]bool
	uploadMu        sync.Mutex
	driveWorkers    sync.Map
	capture         *audio.Capture
	captureDone     chan struct{}
	chunks          chan []byte
	networkDone     chan struct{}
	cancel          context.CancelFunc
	began           time.Time
	elapsed         time.Duration
	run             func(context.Context, <-chan []byte, func(transcription.Update)) error
	authorize       func(context.Context, *saas.Client, string) (saas.Session, error)
	beat            func(context.Context, string) (saas.Heartbeat, error)
	beatInterval    time.Duration
	sessionID       string
	incomplete      bool
	finishTimeout   time.Duration
	seen            map[string]bool
	captureRestarts int
}

func NewService(store *storage.Store) *Service {
	return &Service{Store: store, state: Snapshot{State: Idle}}
}
func (s *Service) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.state
	v.Segments = append([]transcript.Segment(nil), v.Segments...)
	v.Duration = s.elapsed
	if v.State == Recording {
		v.Duration += time.Since(s.began)
	}
	return v
}
func (s *Service) fail(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.state.Error = err.Error()
	id, state := s.state.MeetingID, s.state.State
	s.mu.Unlock()
	slog.Warn("meeting issue", "meeting_id", id, "state", state, "error", err)
}

func (s *Service) failIncomplete(err error) {
	s.mu.Lock()
	s.incomplete = true
	s.mu.Unlock()
	s.fail(err)
}

func (s *Service) Start(ctx context.Context, cfg Settings, key, title string) error {
	s.op.Lock()
	defer s.op.Unlock()
	if s.Snapshot().State != Idle {
		return errors.New("a meeting is already active")
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("sign in to your Titen account in Settings first")
	}
	s.mu.Lock()
	s.state = Snapshot{State: Starting, TranscriptionStatus: transcription.ConnectionConnecting}
	s.mu.Unlock()
	client := &saas.Client{BaseURL: cfg.ServerEndpoint, Token: key}
	s.client = client
	var session saas.Session
	meeting, err := s.Store.CreateMeeting(ctx, title)
	if err != nil {
		s.setIdle()
		return err
	}
	s.mu.Lock()
	s.state = Snapshot{State: Starting, MeetingID: meeting.ID, TranscriptionStatus: transcription.ConnectionConnecting}
	s.state.MinutesKnown = false
	s.elapsed = 0
	s.settings = cfg
	s.batch.Store(false)
	s.liveGap.Store(false)
	s.seen = make(map[string]bool)
	s.sessionID = ""
	s.captureRestarts = 0
	s.incomplete = false
	s.mu.Unlock()
	streamCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	networkCtx, networkCancel := context.WithCancel(streamCtx)
	s.networkCancel = networkCancel
	s.recoveryCtx = ctx
	s.chunks = make(chan []byte, preAuthorizationAudioChunks)
	chunks := s.chunks
	finishFailedStart := func(cause error) error {
		if s.capture != nil {
			s.endCapture()
		}
		if s.recorder != nil {
			s.recorder.Close()
			s.recorder = nil
		}
		close(chunks)
		networkCancel()
		cancel()
		s.failIncomplete(cause)
		markErr := s.Store.MarkMeetingInterrupted(context.Background(), meeting.ID)
		finishErr := s.Store.FinishMeeting(context.Background(), meeting.ID)
		s.setIdle()
		return errors.Join(cause, markErr, finishErr)
	}
	// Save local audio before authorization so a network failure cannot lose it.
	if s.RecordingsDir != "" {
		recorder, err := transcription.NewRecorder(
			filepath.Join(s.RecordingsDir, meeting.ID), meeting.ID, audioRecordingLimitBytes,
			func(meta transcription.ChunkMeta) {
				state := "archived"
				if s.batch.Load() || cfg.RetainFullAudio {
					state = "local_ready"
				}
				if err := s.Store.AddAudioChunk(context.Background(), storage.AudioChunk{
					ID: meta.ID, MeetingID: meta.MeetingID, Index: meta.Index,
					StartMS: meta.StartMS, DurationMS: meta.DurationMS, Checksum: meta.Checksum,
					Path: meta.Path, SizeBytes: meta.SizeBytes, State: state,
				}); err != nil {
					s.failIncomplete(err)
				} else {
					_ = os.Remove(meta.Path + ".start")
				}
			},
			func(err error) { s.failIncomplete(err) },
			storage.NewID,
		)
		if err != nil {
			return finishFailedStart(err)
		}
		s.recorder = recorder
		if err := s.Store.PrepareRecordingRecovery(ctx, meeting.ID, cfg.ServerEndpoint, batchDeviceFingerprint(client)); err != nil {
			return finishFailedStart(err)
		}
		// Keep minute-sized local chunks ready for a seamless switch to async.
		if err := recorder.EnableBatch(); err != nil {
			return finishFailedStart(err)
		}

	}
	if err := s.beginCapture(streamCtx); err != nil {
		return finishFailedStart(err)
	}

	if cfg.BatchOnly && s.recorder != nil {
		if err := s.activateBatch(ctx, client, meeting.ID, 0); err != nil {
			return finishFailedStart(err)
		}
		s.networkDone = make(chan struct{})
		close(s.networkDone)
		return nil
	}

	authorize := s.authorize
	if authorize == nil && s.run == nil {
		authorize = func(ctx context.Context, client *saas.Client, title string) (saas.Session, error) {
			return client.Authorize(ctx, title)
		}
	}
	if authorize != nil {
		session, err = authorize(ctx, client, title)
		if err != nil {
			if s.recorder == nil || !saas.CanFallbackToBatch(err) {
				return finishFailedStart(err)
			}
			if err := s.activateBatch(ctx, client, meeting.ID, 0); err != nil {
				return finishFailedStart(err)
			}
			s.networkDone = make(chan struct{})
			close(s.networkDone)
			return nil
		}
	}
	cleanupSession := func() {
		if session.SessionID != "" {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			_ = client.End(cleanupCtx, session)
		}
	}
	if session.MeetingID != "" {
		if err = s.Store.SetCloudMeeting(ctx, meeting.ID, cfg.ServerEndpoint, session.MeetingID); err != nil {
			cleanupSession()
			return finishFailedStart(err)
		}
	}
	s.mu.Lock()
	s.sessionID = session.SessionID
	s.mu.Unlock()

	s.networkDone = make(chan struct{})
	done := s.networkDone
	beatCtx, cancelBeat := context.WithCancel(networkCtx)
	client.FallbackToBatch = s.recorder != nil
	if beat := s.beat; beat != nil || session.SessionID != "" {
		if beat == nil {
			beat = client.Beat
		}
		interval := s.beatInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		go s.heartbeat(beatCtx, cancel, meeting.ID, beat, interval)
	}
	go func() {
		defer close(done)
		defer cancelBeat()
		// Save-for-later keeps recording without a session or stream; an
		// injected runner (tests) still runs even with an empty session.
		if session.SessionID == "" && s.run == nil {
			return
		}
		run := s.run
		if run == nil {
			run = func(ctx context.Context, chunks <-chan []byte, notify func(transcription.Update)) error {
				return client.StreamMeeting(ctx, session, chunks, notify, func(id string) {
					s.mu.Lock()
					if s.state.MeetingID == meeting.ID {
						s.sessionID = id
					}
					s.mu.Unlock()
				})
			}
		}
		err := run(networkCtx, chunks, func(update transcription.Update) {
			s.mu.Lock()
			active := s.state.MeetingID == meeting.ID && s.state.State != Idle
			if active && update.ConnectionStatus != transcription.ConnectionUnknown {
				s.state.TranscriptionStatus = update.ConnectionStatus
			}
			s.mu.Unlock()
			if !active {
				return
			}
			if update.Err != nil {
				s.fail(update.Err)
			}
			for i := range update.Finals {
				update.Finals[i].MeetingID = meeting.ID
			}
			if update.ConfirmedAudioMS != nil && !s.liveGap.Load() && networkCtx.Err() == nil {
				if err := s.Store.ConfirmAudioThrough(context.Background(), meeting.ID, *update.ConfirmedAudioMS); err != nil {
					s.failIncomplete(err)
					networkCancel()
					return
				}
			}
			if len(update.Finals) > 0 {
				if err := s.Store.AddSegments(context.Background(), update.Finals); err != nil {
					s.fail(fmt.Errorf("save transcript: %w", err))
					cancel()
					return
				}
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.state.MeetingID != meeting.ID || s.state.State == Idle {
				return
			}
			s.state.Partial = update.Partial
			for _, segment := range update.Finals {
				if !s.seen[segment.Key()] {
					s.seen[segment.Key()] = true
					s.state.Segments = append(s.state.Segments, segment)
				}
			}
		})
		if err != nil && streamCtx.Err() == nil && client.FallbackToBatch && (saas.CanFallbackToBatch(err) || s.liveGap.Load()) {
			cancelBeat()
			through := saas.BatchFallbackStartMS(err)
			if s.liveGap.Load() {
				if saved, readErr := s.Store.Meeting(ctx, meeting.ID); readErr == nil {
					through = saved.ConfirmedAudioMS
				}
			}
			if batchErr := s.activateBatch(ctx, client, meeting.ID, through); batchErr == nil {
				return
			} else {
				err = errors.Join(err, batchErr)
			}
		}
		if err != nil && streamCtx.Err() == nil {
			s.failIncomplete(err)
		}
		go func() {
			s.op.Lock()
			defer s.op.Unlock()
			snap := s.Snapshot()
			if snap.MeetingID != meeting.ID || snap.State == Idle {
				return
			}
			if err == nil {
				if snap.Error == "" {
					s.failIncomplete(errors.New("transcription stream ended; meeting was stopped"))
				} else {
					s.mu.Lock()
					s.incomplete = true
					s.mu.Unlock()
				}
			}
			_ = s.stop(context.Background())
		}()
	}()
	slog.Info("meeting started", "meeting_id", meeting.ID)
	return nil
}

func (s *Service) heartbeat(ctx context.Context, cancel context.CancelFunc, meetingID string, beat func(context.Context, string) (saas.Heartbeat, error), interval time.Duration) {
	timer := time.NewTicker(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.mu.Lock()
		sessionID := s.sessionID
		s.mu.Unlock()
		res, err := beat(ctx, sessionID)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("transcription heartbeat failed", "error", err)
			}
			continue
		}
		s.mu.Lock()
		if s.state.MeetingID == meetingID && s.state.State != Idle {
			s.state.MinutesLeft = res.MinutesLeft
			s.state.MinutesKnown = true
		}
		s.mu.Unlock()
		if ctx.Err() != nil || s.batch.Load() {
			return
		}
		if res.OK {
			continue
		}
		if res.Reason == "insufficient_funds" {
			s.failIncomplete(errors.New("Titen credit exhausted; top up your account on the website"))
		} else {
			s.failIncomplete(errors.New("Titen session ended on the server"))
		}
		cancel()
		return
	}
}
func (s *Service) beginCapture(ctx context.Context) error {
	cap, err := audio.StartCapture(ctx, audio.CaptureConfig{HelperPath: s.settings.HelperPath, MicrophoneID: s.settings.MicrophoneID, Mode: s.settings.CaptureMode})
	if err != nil {
		return err
	}
	s.capture = cap
	s.captureDone = make(chan struct{})
	done := s.captureDone
	chunks := s.chunks
	s.mu.Lock()
	s.state.State = Recording
	s.began = time.Now()
	s.mu.Unlock()
	go func() {
		defer close(done)
		diagnosticsDone := make(chan struct{})
		go func() {
			defer close(diagnosticsDone)
			diagnostics, warnings := cap.Errors, cap.Warnings
			for diagnostics != nil || warnings != nil {
				select {
				case err, ok := <-diagnostics:
					if !ok {
						diagnostics = nil
					} else if err != nil {
						s.fail(err)
					}
				case warning, ok := <-warnings:
					if !ok {
						warnings = nil
					} else if warning != nil {
						slog.Warn("audio capture warning", "warning", warning)
					}
				}
			}
		}()
		err := (audio.Pipeline{}).Run(ctx, cap.Frames, func(chunk audio.Chunk) error {
			s.mu.Lock()
			s.state.MicrophoneLevel = chunk.MicrophoneLevel
			s.state.SystemLevel = chunk.SystemLevel
			s.mu.Unlock()
			s.recorderMu.Lock()
			if s.recorder != nil {
				s.recorder.Write(chunk.PCM)
			}
			s.recorderMu.Unlock()
			if s.batch.Load() {
				return nil
			}
			select {
			case chunks <- chunk.PCM:
			default:
				if s.recorder != nil {
					s.liveGap.Store(true)
					s.networkCancel()
				} else {
					s.failIncomplete(errors.New("transcription is behind; audio was dropped from the bounded buffer"))
				}
			}
			return nil
		})
		if err != nil && ctx.Err() == nil {
			s.fail(err)
		}
		<-diagnosticsDone
		go s.recoverCapture(ctx, cap, s.Snapshot().MeetingID)
	}()
	return nil
}

func (s *Service) recoverCapture(ctx context.Context, failed *audio.Capture, meetingID string) {
	s.op.Lock()
	if s.capture != failed || s.Snapshot().State != Recording || ctx.Err() != nil {
		s.op.Unlock()
		return
	}
	issue := s.Snapshot().Error
	s.capture = nil
	if requiresCapturePermissionFix(issue) {
		s.mu.Lock()
		s.incomplete = true
		s.mu.Unlock()
		_ = failed.Close()
		s.op.Unlock()
		_ = s.Stop(context.Background())
		return
	}
	s.captureRestarts++
	retry := time.Second
	for n := 1; n < s.captureRestarts && retry < 30*time.Second; n++ {
		retry = min(retry*2, 30*time.Second)
	}
	s.mu.Lock()
	s.elapsed += time.Since(s.began)
	s.began = time.Now()
	s.incomplete = true
	s.state.Error = "Audio capture was interrupted; retrying automatically"
	s.mu.Unlock()
	_ = failed.Close()
	s.op.Unlock()

	for ctx.Err() == nil {
		timer := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		s.op.Lock()
		snap := s.Snapshot()
		if snap.MeetingID != meetingID || snap.State != Recording || s.capture != nil || ctx.Err() != nil {
			s.op.Unlock()
			return
		}
		s.mu.Lock()
		s.elapsed += time.Since(s.began)
		s.began = time.Now()
		s.mu.Unlock()
		if err := s.beginCapture(ctx); err == nil {
			s.mu.Lock()
			if strings.HasPrefix(s.state.Error, "Audio capture was interrupted;") || strings.HasPrefix(s.state.Error, "Audio capture unavailable;") {
				s.state.Error = ""
			}
			s.mu.Unlock()
			attempt := s.captureRestarts
			s.op.Unlock()
			slog.Info("audio capture recovered", "meeting_id", meetingID, "attempt", attempt)
			return
		} else {
			s.captureRestarts++
			s.mu.Lock()
			s.state.Error = fmt.Sprintf("Audio capture unavailable; retrying automatically: %v", err)
			s.mu.Unlock()
			s.op.Unlock()
			retry = min(retry*2, 30*time.Second)
		}
	}
}

func requiresCapturePermissionFix(message string) bool {
	message = strings.ToLower(message)
	for _, marker := range []string{"permission denied", "access denied", "not authorized", "tcc"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (s *Service) Pause() error {
	s.op.Lock()
	defer s.op.Unlock()
	if s.Snapshot().State != Recording {
		return errors.New("recording is not active")
	}
	s.endCapture()
	s.mu.Lock()
	s.elapsed += time.Since(s.began)
	s.state.State = Paused
	s.mu.Unlock()
	slog.Info("meeting paused", "meeting_id", s.Snapshot().MeetingID)
	return nil
}
func (s *Service) Resume(ctx context.Context) error {
	s.op.Lock()
	defer s.op.Unlock()
	if s.Snapshot().State != Paused {
		return errors.New("meeting is not paused")
	}
	return s.beginCapture(ctx)
}
func (s *Service) endCapture() {
	if s.capture != nil {
		_ = s.capture.Close()
		<-s.captureDone
		s.capture = nil
	}
	s.mu.Lock()
	s.state.MicrophoneLevel = 0
	s.state.SystemLevel = 0
	s.mu.Unlock()
}
func (s *Service) Stop(ctx context.Context) error {
	s.op.Lock()
	defer s.op.Unlock()
	return s.stop(ctx)
}
func (s *Service) stop(ctx context.Context) error {
	snap := s.Snapshot()
	if snap.State == Idle {
		return nil
	}
	s.mu.Lock()
	if s.state.State == Recording {
		s.elapsed += time.Since(s.began)
	}
	s.state.State = Stopping
	s.mu.Unlock()
	s.endCapture()
	close(s.chunks)
	s.waitNetwork(ctx, s.networkDone)
	s.cancel()
	s.recorderMu.Lock()
	if s.recorder != nil {
		s.recorder.Close()
		s.recorder = nil
	}
	s.recorderMu.Unlock()
	s.mu.Lock()
	incomplete := s.incomplete
	s.mu.Unlock()
	saved, reconcileErr := s.Store.ReconcileRecording(ctx, snap.MeetingID)
	if reconcileErr != nil {
		s.failIncomplete(reconcileErr)
		incomplete = true
	}
	if !s.batch.Load() {
		if reconcileErr == nil && saved.RecoveryEnabled && saved.RecordedAudioMS > saved.ConfirmedAudioMS && s.client != nil {
			if err := s.Store.BeginBatchRecovery(ctx, snap.MeetingID, s.client.BaseURL, batchDeviceFingerprint(s.client), saved.ConfirmedAudioMS); err == nil {
				s.batch.Store(true)
				s.startBatchWorker(s.recoveryCtx, s.client, snap.MeetingID)
			} else {
				s.failIncomplete(err)
				incomplete = true
			}
		} else {
			s.retainOrUpload(context.Background(), snap.MeetingID, incomplete && s.settings.RetainFullAudio)
		}
	}
	if incomplete {
		if err := s.Store.MarkMeetingInterrupted(context.Background(), snap.MeetingID); err != nil {
			s.fail(fmt.Errorf("mark interrupted meeting: %w", err))
		}
	}
	archive := s.settings.ArchiveToDrive && reconcileErr == nil && saved.RecordedAudioMS > 0
	err := s.Store.FinishRecording(snap.MeetingID, archive)
	if err == nil && archive {
		s.startDriveArchive(s.recoveryCtx, s.client, snap.MeetingID)
	}
	s.setIdle()
	slog.Info("meeting stopped", "meeting_id", snap.MeetingID)
	return err
}
func (s *Service) setIdle() {
	s.mu.Lock()
	s.state.State = Idle
	s.state.Partial = ""
	s.state.TranscriptionStatus = transcription.ConnectionUnknown
	s.mu.Unlock()
}

func (s *Service) waitNetwork(ctx context.Context, done <-chan struct{}) {
	timeout := s.finishTimeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.failIncomplete(errors.New("Server finalization timed out; unfinalized speech may be missing"))
	case <-ctx.Done():
		s.failIncomplete(ctx.Err())
	}
}

func (s *Service) ConfigureCapture(cfg Settings) error {
	s.op.Lock()
	defer s.op.Unlock()
	state := s.Snapshot().State
	if state != Idle && state != Paused {
		return errors.New("pause recording before changing capture settings")
	}
	s.settings.MicrophoneID = cfg.MicrophoneID
	s.settings.HelperPath = cfg.HelperPath
	s.settings.CaptureMode = cfg.CaptureMode
	return nil
}
