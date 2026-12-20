package saas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"titen/internal/transcription"
)

type cloudSegment struct {
	Seq     int    `json:"seq"`
	Text    string `json:"text"`
	Speaker string `json:"speaker,omitempty"`
	StartMS int64  `json:"startMs"`
	EndMS   int64  `json:"endMs"`
}

type providerUpdate struct {
	update   transcription.Update
	finished bool
	err      error
}

var errTranscriptSyncDeferred = errors.New("Titen transcript upload will retry")
var errProviderInterrupted = errors.New("Soniox connection interrupted")
var errProviderCapacity = errors.New("Soniox capacity limit reached")

// ErrBatchFallback signals that local capture may continue without a streaming grant.
var ErrBatchFallback = errors.New("live transcription unavailable; switch to batch")

type BatchFallbackError struct{ AcknowledgedMS int64 }

func (e *BatchFallbackError) Error() string { return ErrBatchFallback.Error() }
func (e *BatchFallbackError) Unwrap() error { return ErrBatchFallback }
func BatchFallbackStartMS(err error) int64 {
	var fallback *BatchFallbackError
	if errors.As(err, &fallback) {
		return fallback.AcknowledgedMS
	}
	return 0
}

func CanFallbackToBatch(err error) bool {
	if errors.Is(err, ErrBatchFallback) || errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && (apiErr.Status == 429 || apiErr.Status >= 500)
}

type streamCursor struct {
	sequence       int
	pending        []cloudSegment
	retryAudio     []byte
	audioBytesSent int64
	acknowledgedMS int64
	finalizedMS    int64
}

const pcmBytesPerSecond = 16000 * 2

func (cursor *streamCursor) offsetMs() int64 {
	return cursor.audioBytesSent * 1000 / pcmBytesPerSecond
}

func providerInterrupted(message string) error {
	return fmt.Errorf("%w: %s", errProviderInterrupted, message)
}

func transientBackendError(err error) bool {
	if errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && (apiErr.Status == 429 || apiErr.Status >= 500)
}

func transientRenewalError(err error) bool {
	if transientBackendError(err) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == 409
}

// retryDelay honors the server's Retry-After hint before the default wait,
// so a Titen capacity response paces the fleet instead of fanning retries.
func retryDelay(err error, fallback time.Duration) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > fallback {
		return apiErr.RetryAfter
	}
	return fallback
}

// reportProviderError ships the provider's stable error_type and
// request_id upstream without blocking or failing the stream on telemetry.
func (c *Client) reportProviderError(sessionID string, perr *transcription.Error) {
	go func() {
		reportCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = c.ReportProviderError(reportCtx, sessionID, perr.Kind, perr.RequestID)
	}()
}

// classifyStreamError reports the provider error and decides how the
// meeting continues: typed Soniox error frames get a retry posture, and
// anything else keeps the existing reconnect behavior.
func (c *Client) classifyStreamError(sessionID string, err error) error {
	var perr *transcription.Error
	if !errors.As(err, &perr) {
		return err
	}
	c.reportProviderError(sessionID, perr)
	switch transcription.ClassifyProviderError(perr) {
	case transcription.ErrorFatal:
		return perr
	case transcription.ErrorCapacity:
		return fmt.Errorf("%w: %s", errProviderCapacity, perr.Kind)
	default:
		// Transient failures and grant/stream duration caps all continue the
		// meeting on the next grant; the renewal path fetches a fresh key.
		return providerInterrupted(perr.Kind)
	}
}

func (c *Client) Run(ctx context.Context, audio <-chan []byte, notify func(transcription.Update)) error {
	session, err := c.Authorize(ctx, "")
	if err != nil {
		return err
	}
	return c.Stream(ctx, session, audio, notify)
}

func (c *Client) syncSegments(ctx context.Context, sessionID string, segments []cloudSegment) error {
	var beat Heartbeat
	_, err := c.request(ctx, http.MethodPost, "/api/heartbeat", struct {
		SessionID string         `json:"sessionId"`
		Segments  []cloudSegment `json:"segments"`
	}{sessionID, segments}, &beat, true)
	if err != nil {
		return err
	}
	if !beat.OK {
		return errors.New("Titen session ended; transcript remains saved on this device")
	}
	return nil
}

func (c *Client) Stream(ctx context.Context, session Session, audio <-chan []byte, notify func(transcription.Update)) (result error) {
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := c.End(cleanupCtx, session); err != nil && result == nil {
			result = errors.New("Titen could not finalize the session; transcript remains saved on this device")
		}
	}()
	cursor := &streamCursor{}
	_, result = c.streamGrant(ctx, session, audio, notify, cursor, 0, nil, nil)
	return result
}

// StreamMeeting rotates short provider grants without ending the server meeting.
func (c *Client) StreamMeeting(ctx context.Context, session Session, audio <-chan []byte, notify func(transcription.Update), changed func(string)) (result error) {
	current := session
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := c.End(cleanupCtx, current); err != nil && result == nil {
			result = errors.New("Titen could not finalize the session; transcript remains saved on this device")
		}
	}()
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	spoolFailure := make(chan error, 1)
	spooled, cleanup, err := transcription.Spool(streamCtx, audio, func(err error) {
		select {
		case spoolFailure <- err:
		default:
		}
		cancelStream()
	})
	if err != nil {
		return err
	}
	defer cleanup()
	cursor := &streamCursor{}
	reconnectDelay := 250 * time.Millisecond
	waitReconnect := func() error {
		timer := time.NewTimer(reconnectDelay)
		reconnectDelay = min(reconnectDelay*2, 5*time.Second)
		defer timer.Stop()
		select {
		case err := <-spoolFailure:
			return err
		case <-streamCtx.Done():
			select {
			case err := <-spoolFailure:
				return err
			default:
				return streamCtx.Err()
			}
		case <-timer.C:
			return nil
		}
	}
	for {
		if changed != nil {
			changed(current.SessionID)
		}
		rotate := make(chan Session)
		renewalFailure := make(chan error, 1)
		grantCtx, cancel := context.WithCancel(streamCtx)
		go func(s Session) {
			grantEnd := s.ExpiresAt.Add(time.Duration(s.MaxSessionDurationSeconds) * time.Second)
			// Renew 90–120s early: jitter staggers the fleet's renewal rate
			// instead of synchronizing every meeting on the same lead.
			wait := time.Until(grantEnd.Add(-90*time.Second - time.Duration(rand.Int64N(int64(30*time.Second)))))
			if wait > 0 {
				timer := time.NewTimer(wait)
				defer timer.Stop()
				select {
				case <-grantCtx.Done():
					return
				case <-timer.C:
				}
			}
			for grantCtx.Err() == nil {
				next, err := c.AuthorizeRenewal(grantCtx, s.MeetingID)
				if err == nil {
					select {
					case rotate <- next:
					case <-grantCtx.Done():
						cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
						_ = c.End(cleanupCtx, next)
						cleanupCancel()
					}
					return
				}
				if !transientRenewalError(err) {
					select {
					case renewalFailure <- err:
					case <-grantCtx.Done():
					}
					return
				}
				timer := time.NewTimer(retryDelay(err, 5*time.Second))
				select {
				case <-grantCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}(current)
		next, err := c.streamGrant(streamCtx, current, spooled, notify, cursor, cursor.offsetMs(), rotate, renewalFailure)
		cancel()
		if next != nil {
			current = *next
		}
		if err != nil {
			select {
			case spoolErr := <-spoolFailure:
				return spoolErr
			default:
			}
			if streamCtx.Err() != nil {
				return streamCtx.Err()
			}
			if c.FallbackToBatch && (errors.Is(err, errProviderCapacity) || errors.Is(err, errProviderInterrupted) || CanFallbackToBatch(err)) {
				return &BatchFallbackError{AcknowledgedMS: cursor.acknowledgedMS}
			}
			if errors.Is(err, errProviderCapacity) {
				// The provider's own quota rejected the stream. Retrying in a
				// tight loop only deepens the rejection, so reconnects are
				// spaced tens of seconds apart and still honor Retry-After.
				if notify != nil {
					notify(transcription.Update{ConnectionStatus: transcription.ConnectionReconnecting})
				}
				capacityDelay := 30 * time.Second
				for {
					timer := time.NewTimer(capacityDelay + time.Duration(rand.Int64N(int64(capacityDelay/4))))
					capacityDelay = min(capacityDelay*2, 5*time.Minute)
					select {
					case spoolErr := <-spoolFailure:
						timer.Stop()
						return spoolErr
					case <-streamCtx.Done():
						timer.Stop()
						return streamCtx.Err()
					case <-timer.C:
					}
					replacement, authErr := c.AuthorizeRenewal(streamCtx, current.MeetingID)
					if authErr == nil {
						current = replacement
						break
					}
					if !transientRenewalError(authErr) {
						return authErr
					}
					if wait := retryDelay(authErr, 0); wait > capacityDelay {
						capacityDelay = wait
					}
				}
				continue
			}
			if !errors.Is(err, errProviderInterrupted) {
				return err
			}
			if notify != nil {
				notify(transcription.Update{ConnectionStatus: transcription.ConnectionReconnecting})
			}
			for {
				if err := waitReconnect(); err != nil {
					return err
				}
				if next != nil {
					break
				}
				replacement, err := c.AuthorizeRenewal(streamCtx, current.MeetingID)
				if err == nil {
					current = replacement
					break
				}
				if !transientRenewalError(err) {
					return err
				}
				if wait := retryDelay(err, 0); wait > reconnectDelay {
					reconnectDelay = wait
				}
			}
			continue
		}
		reconnectDelay = 250 * time.Millisecond
		if next == nil {
			return nil
		}
	}
}

func (c *Client) streamGrant(ctx context.Context, session Session, audio <-chan []byte, notify func(transcription.Update), cursor *streamCursor, offsetMs int64, rotate <-chan Session, renewalFailure <-chan error) (next *Session, result error) {
	renewable := rotate != nil
	if c.Token == "" {
		return nil, errors.New("sign in to your Titen account in Settings")
	}
	if session.SessionID == "" {
		return nil, errors.New("Titen transcription session is missing")
	}
	if err := session.validateProvider(); err != nil {
		return nil, err
	}
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 20 * time.Second
	dial := dialer.DialContext
	if c.dialProvider != nil {
		dial = c.dialProvider
	}
	headers := http.Header{"Authorization": []string{"Bearer " + session.TemporaryAPIKey}}
	conn, resp, err := dial(ctx, session.WSURL, headers)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if code == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w: handshake rejected (HTTP 429)", errProviderCapacity)
		}
		return nil, providerInterrupted("Soniox connection failed")
	}
	native := reconnectState{enabled: session.Model == "stt-rt-v6"}
	config := map[string]any{"model": session.Model, "audio_format": "pcm_s16le", "sample_rate": 16000, "num_channels": 1, "enable_speaker_diarization": true, "enable_endpoint_detection": true}
	if native.enabled {
		config["enable_reconnect"] = true
	}
	if session.TranscriptionConfig == nil {
		config["language_hints"] = []string{"id", "en"}
	} else {
		if len(session.TranscriptionConfig.LanguageHints) > 0 {
			config["language_hints"] = session.TranscriptionConfig.LanguageHints
		}
		if len(session.TranscriptionConfig.VocabularyTerms) > 0 {
			config["context"] = map[string]any{"terms": session.TranscriptionConfig.VocabularyTerms}
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err = conn.WriteJSON(config); err != nil {
		_ = conn.Close()
		return nil, providerInterrupted("Soniox stream configuration failed")
	}
	socket := startProviderConnection(conn)
	if notify != nil {
		notify(transcription.Update{ConnectionStatus: transcription.ConnectionConnected})
	}
	var assembler transcription.Assembler
	appendFinals := func(u transcription.Update) {
		for _, seg := range u.Finals {
			cursor.sequence++
			cursor.pending = append(cursor.pending, cloudSegment{cursor.sequence, seg.Text, seg.Speaker, seg.StartMS, seg.EndMS})
		}
	}
	advanceCoverage := func() {
		if len(cursor.pending) == 0 && cursor.finalizedMS > cursor.acknowledgedMS {
			cursor.acknowledgedMS = cursor.finalizedMS
			if notify != nil {
				confirmed := cursor.acknowledgedMS
				notify(transcription.Update{ConfirmedAudioMS: &confirmed})
			}
		}
	}
	flush := func(syncCtx context.Context) error {
		if len(cursor.pending) == 0 {
			advanceCoverage()
			return nil
		}
		count := min(100, len(cursor.pending))
		requestCtx, cancel := context.WithTimeout(syncCtx, 5*time.Second)
		defer cancel()
		if err := c.syncSegments(requestCtx, session.SessionID, cursor.pending[:count]); err != nil {
			if renewable && transientBackendError(err) {
				return errTranscriptSyncDeferred
			}
			return errors.New("Titen transcript sync failed; transcript remains saved on this device")
		}
		cursor.pending = cursor.pending[count:]
		advanceCoverage()
		return nil
	}
	process := func(raw []byte) (bool, error) {
		var event reconnectEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return false, err
		}
		handled, err := native.control(event)
		if err != nil || handled {
			return false, err
		}
		u, finished, err := assembler.Update(raw)
		if err != nil {
			return false, c.classifyStreamError(session.SessionID, err)
		}
		for i := range u.Finals {
			u.Finals[i].StartMS += offsetMs
			u.Finals[i].EndMS += offsetMs
		}
		appendFinals(u)
		// The provider's finalized audio clock covers silence as well as spoken words.
		// Only advance a contiguous prefix, clamped to PCM actually sent.
		if cursor.finalizedMS >= offsetMs {
			progress := int64(0)
			if event.FinalAudioMS != nil {
				progress = *event.FinalAudioMS
			}
			if finished && event.TotalAudioMS != nil {
				progress = max(progress, *event.TotalAudioMS)
			}
			if progress >= 0 {
				cursor.finalizedMS = max(cursor.finalizedMS, min(cursor.offsetMs(), offsetMs+progress))
			}
		}
		if event.Seq != nil && native.available() {
			native.lastSeq = *event.Seq
		}
		if notify != nil {
			notify(u)
		}
		advanceCoverage()
		return finished, nil
	}
	closeSocket := func() {
		if socket != nil {
			socket.close()
			socket = nil
		}
	}
	reconnect := func() error {
		if !native.available() {
			return providerInterrupted("Soniox disconnected")
		}
		if notify != nil {
			notify(transcription.Update{ConnectionStatus: transcription.ConnectionReconnecting})
		}
		closeSocket()
		resumed, err := native.resume(ctx, dial, headers)
		if err != nil {
			return &BatchFallbackError{AcknowledgedMS: cursor.acknowledgedMS}
		}
		socket = resumed
		if notify != nil {
			notify(transcription.Update{ConnectionStatus: transcription.ConnectionConnected})
		}
		return nil
	}
	send := func(kind int, data []byte) error {
		if err := native.remember(providerFrame{kind: kind, data: data}); err != nil {
			return &BatchFallbackError{AcknowledgedMS: cursor.acknowledgedMS}
		}
		if native.enabled && kind == websocket.BinaryMessage {
			cursor.audioBytesSent += int64(len(data))
		}
		_ = socket.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := socket.conn.WriteMessage(kind, data); err != nil {
			if native.available() {
				return reconnect()
			}
			if kind == websocket.BinaryMessage && !native.enabled {
				cursor.retryAudio = data
			}
			return providerInterrupted("Soniox message upload failed")
		}
		if !native.enabled && kind == websocket.BinaryMessage {
			cursor.audioBytesSent += int64(len(data))
		}
		return nil
	}
	defer func() {
		if socket != nil {
			// Finish processing the already-queued responses before the last sync.
			socket.close()
			for message := range socket.messages {
				if message.err == nil {
					_, _ = process(message.data)
				}
			}
			socket = nil
		}
		if renewable && (errors.Is(result, errProviderInterrupted) || (next != nil && result == nil)) && !c.FallbackToBatch {
			return
		}
		syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		for len(cursor.pending) > 0 {
			if err := flush(syncCtx); err != nil {
				if errors.Is(err, errTranscriptSyncDeferred) && syncCtx.Err() == nil {
					select {
					case <-time.After(time.Second):
					case <-syncCtx.Done():
					}
					continue
				}
				if errors.Is(err, errTranscriptSyncDeferred) {
					err = errors.New("Titen transcript sync timed out; transcript remains saved on this device")
				}
				result = errors.Join(result, err)
				break
			}
		}
		advanceCoverage()
	}()
	if len(cursor.retryAudio) > 0 {
		pcm := cursor.retryAudio
		cursor.retryAudio = nil
		if err := send(websocket.BinaryMessage, pcm); err != nil {
			return nil, err
		}
	}
	syncInterval := c.syncInterval
	if syncInterval <= 0 {
		syncInterval = 5 * time.Second
	}
	ticker := time.NewTicker(syncInterval)
	defer ticker.Stop()
	pingInterval := c.keepAliveInterval
	if pingInterval <= 0 {
		pingInterval = 10 * time.Second
	}
	if native.enabled {
		pingInterval = min(pingInterval, 5*time.Second)
	}
	keepAlive := time.NewTicker(pingInterval)
	defer keepAlive.Stop()
	duration := time.NewTimer(time.Duration(session.MaxSessionDurationSeconds) * time.Second)
	defer duration.Stop()
	var finalization <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	finish := func() error {
		audio = nil
		rotate = nil
		if timer == nil {
			timer = time.NewTimer(15 * time.Second)
			finalization = timer.C
		}
		return send(websocket.TextMessage, nil)
	}
	for {
		select {
		case <-ctx.Done():
			return next, ctx.Err()
		case <-duration.C:
			if renewable {
				return next, providerInterrupted("Soniox session duration reached before renewal completed")
			}
			return next, errors.New("Soniox session duration reached before renewal completed")
		case err := <-renewalFailure:
			return next, err
		case replacement := <-rotate:
			next = &replacement
			if err := finish(); err != nil {
				return next, err
			}
		case message, ok := <-socket.messages:
			if !ok || message.err != nil {
				if native.available() {
					if err := reconnect(); err != nil {
						return next, err
					}
					continue
				}
				return next, providerInterrupted("Soniox disconnected")
			}
			finished, err := process(message.data)
			if err != nil {
				if errors.Is(err, errProviderInterrupted) && native.available() {
					if err := reconnect(); err != nil {
						return next, err
					}
					continue
				}
				return next, err
			}
			if finished {
				if renewable && audio != nil && next == nil {
					return next, providerInterrupted("Soniox stream ended before transcription renewal completed")
				}
				return next, nil
			}
			if len(cursor.pending) > 1000 {
				return next, errors.New("Titen transcript upload queue is full; transcript remains saved on this device")
			}
			if len(cursor.pending) >= 100 {
				if err := flush(ctx); err != nil && !errors.Is(err, errTranscriptSyncDeferred) {
					return next, err
				}
			}
		case <-ticker.C:
			if err := flush(ctx); err != nil && !errors.Is(err, errTranscriptSyncDeferred) {
				return next, err
			}
		case <-keepAlive.C:
			if native.available() {
				if err := native.ping(socket.conn, pingInterval); err != nil {
					if err := reconnect(); err != nil {
						return next, err
					}
				}
			} else if audio != nil {
				if err := send(websocket.TextMessage, []byte(`{"type":"keepalive"}`)); err != nil {
					return next, err
				}
			}
		case <-finalization:
			return next, providerInterrupted("Soniox transcription finalization timed out")
		case pcm, ok := <-audio:
			if !ok {
				if err := finish(); err != nil {
					return next, err
				}
				continue
			}
			if len(pcm) == 0 {
				continue
			}
			if len(pcm)%2 != 0 {
				return next, errors.New("Titen requires 16-bit mono PCM audio")
			}
			if err := send(websocket.BinaryMessage, pcm); err != nil {
				return next, err
			}
		}
	}
}
