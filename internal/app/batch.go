package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"titen/internal/saas"
	"titen/internal/storage"
	"titen/internal/transcript"
	"titen/internal/transcription"
)

func batchDeviceFingerprint(client *saas.Client) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(client.Token)))
}

// activateBatch is called before stream shutdown completes, while the capture
// writer may still be running. The recorder lock makes the state transition
// atomic with sealing a chunk; all earlier audio stays available for recovery.
func (s *Service) activateBatch(ctx context.Context, client *saas.Client, meetingID string, acknowledgedMS int64) error {
	s.recorderMu.Lock()
	defer s.recorderMu.Unlock()
	if ctx.Err() != nil || s.Snapshot().MeetingID != meetingID || s.recorder == nil {
		return context.Canceled
	}
	if err := s.Store.BeginBatchRecovery(ctx, meetingID, client.BaseURL, batchDeviceFingerprint(client), acknowledgedMS); err != nil {
		return err
	}
	s.batch.Store(true)
	s.mu.Lock()
	s.state.TranscriptionStatus = transcription.ConnectionBatch
	s.state.Partial = ""
	if !s.incomplete {
		s.state.Error = ""
	}
	s.mu.Unlock()
	s.startBatchWorker(ctx, client, meetingID)
	return nil
}

func (s *Service) startBatchWorker(ctx context.Context, client *saas.Client, meetingID string) {
	s.mu.Lock()
	if s.batchWorkers == nil {
		s.batchWorkers = make(map[string]bool)
	}
	if s.batchWorkers[meetingID] {
		s.mu.Unlock()
		return
	}
	s.batchWorkers[meetingID] = true
	s.mu.Unlock()
	go func() {
		defer func() { s.mu.Lock(); delete(s.batchWorkers, meetingID); s.mu.Unlock() }()
		delay := 3 * time.Second
		for ctx.Err() == nil {
			switch s.syncBatch(ctx, client, meetingID) {
			case batchComplete:
				return
			case batchRetry:
				delay = min(delay*2, time.Minute)
			case batchWaiting:
				delay = 3 * time.Second
			}
			timer := time.NewTimer(delay + time.Duration(rand.Int64N(int64(delay/4))))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// Recover a last open WAV using its persisted start offset and actual byte count.
// Sealed chunks already have SQLite metadata and are never re-registered here.
func (s *Service) recoverBatchFiles(ctx context.Context, meetingID string) error {
	paths, err := filepath.Glob(filepath.Join(s.RecordingsDir, meetingID, "*.wav.start"))
	if err != nil {
		return err
	}
	chunks, err := s.Store.AudioChunks(ctx, meetingID)
	if err != nil {
		return err
	}
	registered := map[string]bool{}
	for _, chunk := range chunks {
		registered[chunk.Path] = true
	}
	for _, journal := range paths {
		path := strings.TrimSuffix(journal, ".start")
		if registered[path] {
			_ = os.Remove(journal)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(data) <= 44 {
			_ = os.Remove(journal)
			continue
		}
		offset, err := os.ReadFile(journal)
		if err != nil {
			return err
		}
		startMS, err := strconv.ParseInt(string(offset), 10, 64)
		if err != nil {
			return err
		}
		index, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), meetingID+"-"), ".wav"))
		if err != nil || index < 1 {
			return fmt.Errorf("invalid batch recording filename")
		}
		pcm := (len(data) - 44) &^ 1
		data = data[:44+pcm]
		header := transcription.WavHeader(uint32(pcm))
		copy(data, header[:])
		// Repair the last header without replacing or truncating the original file
		// until the entire recovered PCM is durable.
		file, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		_, err = file.WriteAt(header[:], 0)
		if err == nil {
			err = file.Truncate(int64(len(data)))
		}
		if err == nil {
			err = file.Sync()
		}
		_ = file.Close()
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		if err = s.Store.AddAudioChunk(ctx, storage.AudioChunk{ID: storage.NewID(), MeetingID: meetingID, Index: index - 1, StartMS: startMS, DurationMS: int64(pcm / 32), Checksum: hex.EncodeToString(sum[:]), Path: path, SizeBytes: int64(len(data)), State: "local_ready"}); err != nil {
			return err
		}
		_ = os.Remove(journal)
	}
	return nil
}

type batchSyncResult int

const (
	batchComplete batchSyncResult = iota
	batchWaiting
	batchRetry
)

func (s *Service) syncBatch(ctx context.Context, client *saas.Client, meetingID string) batchSyncResult {
	meeting, err := s.Store.Meeting(ctx, meetingID)
	if err != nil {
		return batchRetry
	}
	if meeting.BatchDeviceFingerprint != batchDeviceFingerprint(client) {
		return batchComplete
	}
	if !meeting.BatchPending {
		return batchComplete
	}
	cloudID := meeting.CloudMeetingID
	if !meeting.BatchCloudStarted {
		if cloudID == "" {
			cloudID, err = client.CreateBatchMeeting(ctx, meetingID, meeting.Title)
		} else {
			_, err = client.EnsureBatchMeeting(ctx, cloudID, meeting.Title)
		}
		if err != nil {
			return batchRetry
		}
		if err = s.Store.SetBatchCloudStarted(ctx, meetingID, client.BaseURL, cloudID); err != nil {
			return batchRetry
		}
	}

	// Capture may have stopped even while recovery uploads are failing.
	// Publish that lifecycle change independently of the remaining audio.
	if meeting.EndedAt != nil || meeting.InterruptedAt != nil {
		if err := client.EndBatchMeeting(ctx, cloudID, true); err != nil {
			slog.Warn("batch meeting stop sync pending", "meeting_id", meetingID, "error", err)
		}
	}
	chunks, err := s.Store.AudioChunks(ctx, meetingID)
	if err != nil {
		return batchRetry
	}
	uploadPending := false
	for _, chunk := range chunks {
		if chunk.State == "stored" || chunk.State == "archived" {
			continue
		}
		if chunk.State != "local_ready" && chunk.State != "failed" {
			uploadPending = true
			continue
		}
		if err := s.uploadChunk(ctx, client, cloudID, chunk); err != nil {
			uploadPending = true
			slog.Warn("batch audio upload pending", "meeting_id", meetingID, "error", err)
			break // keep upload order for overlapping timestamps
		}
	}
	result, err := client.BatchTranscript(ctx, cloudID)
	if err != nil {
		s.mu.Lock()
		if s.state.MeetingID == meetingID && s.state.State != Idle {
			s.state.TranscriptionStatus = transcription.ConnectionReconnecting
		}
		s.mu.Unlock()
		return batchRetry
	}
	batchSegments := make([]transcript.Segment, 0, len(result.Segments))
	for _, seg := range result.Segments {
		if seg.Source == "realtime" {
			continue
		}
		seg.MeetingID = meetingID
		batchSegments = append(batchSegments, seg)
	}
	if err = s.Store.MergeBatchSegments(ctx, meetingID, batchSegments, result.CompletedRanges); err != nil {
		return batchRetry
	}
	segments, err := s.Store.Segments(ctx, meetingID)
	if err != nil {
		return batchRetry
	}

	s.mu.Lock()
	if s.state.MeetingID == meetingID && s.state.State != Idle {
		s.state.TranscriptionStatus = transcription.ConnectionBatch
		if result.Failed > 0 {
			s.state.Error = "Some audio chunks could not be transcribed; the local recording is preserved"
		}
		s.state.Segments = segments

	}
	s.mu.Unlock()
	// Re-read after uploads: Stop may have sealed another chunk while we were polling.
	meeting, err = s.Store.Meeting(ctx, meetingID)
	if err != nil || uploadPending {
		return batchRetry
	}
	if meeting.EndedAt == nil && meeting.InterruptedAt == nil {
		return batchWaiting
	}
	chunks, err = s.Store.AudioChunks(ctx, meetingID)
	if err != nil {
		return batchRetry
	}
	for _, chunk := range chunks {
		if chunk.State != "stored" && chunk.State != "archived" {
			return batchRetry
		}
	}
	if result.Pending > 0 {
		return batchWaiting
	}
	if err := client.EndBatchMeeting(ctx, cloudID, false); err != nil {
		return batchRetry
	}
	covered := meeting.ConfirmedAudioMS
	for _, interval := range result.CompletedRanges {
		if interval.StartMS <= covered {
			covered = max(covered, interval.EndMS)
		}
	}
	// All requested chunks must be covered, not just reported as uploaded.
	if err := s.Store.ConfirmAudioThrough(ctx, meetingID, min(covered, meeting.RecordedAudioMS)); err != nil {
		return batchRetry
	}
	missing := result.Failed > 0 || (meeting.RecoveryEnabled && covered < meeting.RecordedAudioMS)
	if missing {
		_ = s.Store.MarkMeetingInterrupted(ctx, meetingID)
	}
	if err := s.Store.FinishBatchRecovery(ctx, meetingID, missing); err != nil {
		return batchRetry
	}
	return batchComplete
}
