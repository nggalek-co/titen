package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"titen/internal/saas"
	"titen/internal/storage"
)

// retainOrUpload preserves local audio and uploads only consented recovery audio.
func (s *Service) retainOrUpload(ctx context.Context, meetingID string, needsRecovery bool) {
	chunks, err := s.Store.AudioChunks(ctx, meetingID)
	if err != nil || len(chunks) == 0 {
		return
	}
	if !needsRecovery {
		for _, chunk := range chunks {
			_ = s.Store.SetAudioChunkState(ctx, chunk.ID, "archived")
		}
		return
	}
	go s.uploadMeetingAudio(context.WithoutCancel(ctx), s.client, meetingID)
}

// uploadMeetingAudio registers each finished chunk, PUTs it to the
// presigned object URL, preserving the local backup. Transient failures retry
// in place; exhausted uploads retry on the next app start via ResumeAudioUploads.
func (s *Service) uploadMeetingAudio(ctx context.Context, client *saas.Client, meetingID string) {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	if client == nil {
		return
	}
	chunks, err := s.Store.AudioChunks(ctx, meetingID)
	if err != nil || len(chunks) == 0 {
		return
	}
	meeting, err := s.Store.Meeting(ctx, meetingID)
	if err != nil {
		return
	}
	cloudID := meeting.CloudMeetingID
	if cloudID == "" {
		cloudID, err = client.CreateBatchMeeting(ctx, meetingID, meeting.Title)
		if err != nil {
			slog.Warn("audio recovery upload could not create meeting", "meeting_id", meetingID, "error", err)
			return
		}
		if err = s.Store.SetCloudMeeting(ctx, meetingID, client.BaseURL, cloudID); err != nil {
			return
		}
	}
	for _, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return
		}
		if chunk.State != "local_ready" && chunk.State != "failed" {
			continue
		}
		if err := retryAudioUpload(ctx, time.Second, func() error {
			return s.uploadChunk(ctx, client, cloudID, chunk)
		}); err != nil {
			slog.Warn("audio chunk upload failed", "meeting_id", meetingID, "chunk", chunk.Index, "error", err)
			_ = s.Store.SetAudioChunkState(ctx, chunk.ID, "failed")
		}
	}
}

func retryAudioUpload(ctx context.Context, delay time.Duration, upload func() error) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := upload()
		if err == nil || attempt >= 3 {
			return err
		}
		var apiErr *saas.APIError
		transient := errors.Is(err, saas.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded)
		if errors.As(err, &apiErr) {
			transient = apiErr.Status == 408 || apiErr.Status == 429 || apiErr.Status >= 500
		}
		if !transient {
			return err
		}
		wait := delay * (1 << attempt)
		if apiErr != nil && apiErr.RetryAfter > wait {
			wait = apiErr.RetryAfter
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (s *Service) uploadChunk(ctx context.Context, client *saas.Client, cloudMeetingID string, chunk storage.AudioChunk) error {
	registration, err := client.RegisterChunk(ctx, struct {
		MeetingID  string `json:"meetingId"`
		ChunkIndex int    `json:"chunkIndex"`
		StartMS    int64  `json:"startMs"`
		DurationMS int64  `json:"durationMs"`
		Format     string `json:"format"`
		Checksum   string `json:"checksum"`
		SizeBytes  int64  `json:"sizeBytes"`
		Consent    bool   `json:"consent"`
	}{cloudMeetingID, chunk.Index, chunk.StartMS, chunk.DurationMS, "wav", chunk.Checksum, chunk.SizeBytes, true})
	if err != nil {
		return err
	}
	if registration.Stored {
		return s.completeUpload(ctx, chunk)
	}
	data, err := os.ReadFile(chunk.Path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != chunk.SizeBytes || hex.EncodeToString(sum[:]) != chunk.Checksum {
		return fmt.Errorf("local audio chunk failed integrity check")
	}
	if err := client.UploadAudio(ctx, registration.UploadURL, data); err != nil {
		return err
	}
	if err := client.MarkChunkUploaded(ctx, registration.ChunkID); err != nil {
		return err
	}
	return s.completeUpload(ctx, chunk)
}

// completeUpload records remote success while preserving the local backup.
func (s *Service) completeUpload(ctx context.Context, chunk storage.AudioChunk) error {
	if err := s.Store.SetAudioChunkState(ctx, chunk.ID, "stored"); err != nil {
		return err
	}
	return nil
}

// ResumeAudioUploads settles crash-interrupted chunk state and restarts
// pending uploads, grouped per meeting so each runs once.
func (s *Service) ResumeAudioUploads(ctx context.Context, client *saas.Client) {
	if client == nil || client.Token == "" {
		return
	}
	s.client = client
	_ = s.Store.RecoverAudioChunks(ctx)
	meetings, err := s.Store.Meetings(ctx, "")
	if err != nil {
		return
	}
	batchIDs := map[string]bool{}
	for _, meeting := range meetings {
		if meeting.BatchAccountEndpoint != "" {
			batchIDs[meeting.ID] = true
		}
		sameDevice := meeting.BatchAccountEndpoint == client.BaseURL && meeting.BatchDeviceFingerprint == batchDeviceFingerprint(client)
		if meeting.RecoveryEnabled && !meeting.BatchPending && !meeting.TranscriptComplete && meeting.InterruptedAt != nil && sameDevice {
			if err := s.recoverBatchFiles(ctx, meeting.ID); err != nil {
				slog.Warn("interrupted recording recovery failed", "meeting_id", meeting.ID, "error", err)
				continue
			}
			recovered, err := s.Store.ReconcileRecording(ctx, meeting.ID)
			if err != nil {
				continue
			}
			if recovered.RecordedAudioMS > recovered.ConfirmedAudioMS {
				if err = s.Store.BeginBatchRecovery(ctx, meeting.ID, client.BaseURL, batchDeviceFingerprint(client), recovered.ConfirmedAudioMS); err != nil {
					continue
				}
				meeting.BatchPending = true
			}
		}
		if meeting.BatchPending && sameDevice {
			if err := s.recoverBatchFiles(ctx, meeting.ID); err != nil {
				slog.Warn("batch file recovery failed", "meeting_id", meeting.ID, "error", err)
				continue
			}
			if _, err := s.Store.ReconcileRecording(ctx, meeting.ID); err != nil {
				continue
			}
			s.startBatchWorker(ctx, client, meeting.ID)
		}
	}
	pending, err := s.Store.PendingAudioUploads(ctx)
	if err != nil || len(pending) == 0 {
		return
	}
	seen := map[string]bool{}
	for _, chunk := range pending {
		if seen[chunk.MeetingID] || batchIDs[chunk.MeetingID] {
			continue
		}
		seen[chunk.MeetingID] = true
		meetingID := chunk.MeetingID
		go func() {
			if err := ctx.Err(); err == nil {
				s.uploadMeetingAudio(ctx, client, meetingID)
			}
		}()
	}
}
