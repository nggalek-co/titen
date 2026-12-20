package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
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
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if s.syncBatch(ctx, client, meetingID) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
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

func (s *Service) syncBatch(ctx context.Context, client *saas.Client, meetingID string) bool {
	meeting, err := s.Store.Meeting(ctx, meetingID)
	if err != nil {
		return false
	}
	if meeting.BatchDeviceFingerprint != batchDeviceFingerprint(client) {
		return true
	}
	if !meeting.BatchPending {
		return true
	}
	cloudID := meeting.CloudMeetingID
	if cloudID == "" {
		cloudID, err = client.CreateBatchMeeting(ctx, meetingID, meeting.Title)
		if err != nil {
			return false
		}
		if err = s.Store.SetCloudMeeting(ctx, meetingID, client.BaseURL, cloudID); err != nil {
			return false
		}
	}
	chunks, err := s.Store.AudioChunks(ctx, meetingID)
	if err != nil {
		return false
	}
	uploadPending := false
	for _, chunk := range chunks {
		if chunk.State == "stored" {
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
			s.batchTarget.Store(min(60000, max(10000, s.batchTarget.Load()*2)))
			s.state.TranscriptionStatus = transcription.ConnectionReconnecting
		}
		s.mu.Unlock()
		return false
	}
	for i := range result.Segments {
		result.Segments[i].MeetingID = meetingID
	}
	if err = s.Store.AddSegments(ctx, result.Segments); err != nil {
		return false
	}
	s.mu.Lock()
	if s.state.MeetingID == meetingID && s.state.State != Idle {
		s.state.TranscriptionStatus = transcription.ConnectionBatch
		if result.Failed > 0 {
			s.state.Error = "Some audio chunks could not be transcribed; the local recording is preserved"
		}
		s.state.Segments = append([]transcript.Segment(nil), result.Segments[max(0, len(result.Segments)-500):]...)
		target := max(10000, min(60000, result.ChunkMS))
		if uploadPending {
			target = min(60000, max(target, int(s.batchTarget.Load())*2))
		}
		s.batchTarget.Store(int64(target))
	}
	s.mu.Unlock()
	// Re-read after uploads: Stop may have sealed another chunk while we were polling.
	meeting, err = s.Store.Meeting(ctx, meetingID)
	if err != nil || (meeting.EndedAt == nil && meeting.InterruptedAt == nil) || uploadPending {
		return false
	}
	chunks, err = s.Store.AudioChunks(ctx, meetingID)
	if err != nil {
		return false
	}
	for _, chunk := range chunks {
		if chunk.State != "stored" {
			return false
		}
	}
	if result.Recording {
		if err := client.EndBatchMeeting(ctx, cloudID); err != nil {
			return false
		}
	}
	if result.Pending > 0 {
		return false
	}
	if result.Failed > 0 {
		_ = s.Store.MarkMeetingInterrupted(ctx, meetingID)
	}
	return s.Store.SetBatchPending(ctx, meetingID, client.BaseURL, batchDeviceFingerprint(client), false) == nil
}
