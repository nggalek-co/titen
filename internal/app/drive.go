package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"titen/internal/saas"
	"titen/internal/storage"
	"titen/internal/transcription"
)

func (s *Service) ResumeDriveArchives(ctx context.Context, client *saas.Client) {
	meetings, err := s.Store.Meetings(ctx, "")
	if err != nil {
		return
	}
	for _, m := range meetings {
		if m.DriveArchive {
			s.startDriveArchive(ctx, client, m.ID)
		}
	}
}

func (s *Service) startDriveArchive(ctx context.Context, client *saas.Client, id string) {
	if client == nil || client.Token == "" || ctx == nil {
		return
	}
	if _, running := s.driveWorkers.LoadOrStore(id, true); running {
		return
	}
	go func() {
		defer s.driveWorkers.Delete(id)
		backoff := 10 * time.Second
		for ctx.Err() == nil {
			m, err := s.Store.Meeting(ctx, id)
			if err != nil || !m.DriveArchive || m.EndedAt == nil || m.BatchAccountEndpoint != client.BaseURL || m.BatchDeviceFingerprint != batchDeviceFingerprint(client) {
				return
			}
			delay := backoff
			if m.DriveVerifiedAt != nil && time.Since(*m.DriveVerifiedAt) < 7*24*time.Hour {
				delay = time.Until(m.DriveVerifiedAt.Add(7 * 24 * time.Hour))
			} else if m.CloudMeetingID != "" && m.CloudEndpoint == client.BaseURL {
				if err = s.syncRecording(ctx, client, m); err == nil {
					if m.DriveVerifiedAt != nil {
						return
					}
					continue
				}
				slog.Warn("Drive recording pending", "meeting_id", id)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			backoff = min(2*backoff, 30*time.Minute)
		}
	}()
}

func (s *Service) syncRecording(ctx context.Context, client *saas.Client, m storage.Meeting) error {
	chunks, err := s.Store.AudioChunks(ctx, m.ID)
	if err != nil {
		return err
	}
	if m.DriveVerifiedAt != nil && (m.BatchPending || !m.TranscriptComplete || m.RecoveryFailed) {
		return errors.New("recovery incomplete")
	}
	audio := saas.Recording{MeetingID: m.CloudMeetingID, DurationMS: m.RecordedAudioMS, Checksum: m.DriveChecksum}
	if m.DriveVerifiedAt != nil {
		// Recheck the remote checksum before removing any local audio.
		if time.Since(*m.DriveVerifiedAt) < 7*24*time.Hour || len(m.DriveChecksum) != 64 || s.RecordingsDir == "" {
			return errors.New("recording retention active")
		}
		audio.Verify = true
		if err = client.ArchiveRecording(ctx, audio, nil); err != nil {
			return err
		}
		for _, chunk := range chunks {
			if filepath.Dir(chunk.Path) != filepath.Join(s.RecordingsDir, m.ID) || filepath.Ext(chunk.Path) != ".wav" || (chunk.State != "stored" && chunk.State != "archived") {
				return errors.New("unsafe recording cleanup")
			}
		}
		for _, chunk := range chunks {
			data, readErr := os.ReadFile(chunk.Path)
			if os.IsNotExist(readErr) {
				continue
			}
			if readErr != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != chunk.Checksum {
				return errors.New("local audio changed")
			}
			if err = os.Remove(chunk.Path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return s.Store.FinishDriveCleanup(m.ID)
	}
	hash := sha256.New()
	if err = writeRecording(ctx, hash, chunks, m.RecordedAudioMS); err != nil {
		return err
	}
	audio.Checksum = fmt.Sprintf("%x", hash.Sum(nil))
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() { writer.CloseWithError(writeRecording(ctx, writer, chunks, m.RecordedAudioMS)) }()
	if err = client.ArchiveRecording(ctx, audio, reader); err != nil {
		return err
	}
	return s.Store.MarkDriveVerified(m.ID, audio.Checksum)
}

// Rebuild one seekable PCM WAV without duplicating overlapping capture windows.
func writeRecording(ctx context.Context, w io.Writer, chunks []storage.AudioChunk, duration int64) error {
	if duration <= 0 || duration > 134217726 {
		return errors.New("invalid recording length")
	}
	header := transcription.WavHeader(uint32(duration * 32))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	var end int64
	for _, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if chunk.StartMS < 0 || chunk.StartMS > end || chunk.DurationMS <= 0 || chunk.StartMS+chunk.DurationMS > duration {
			return errors.New("invalid recording timeline")
		}
		data, err := os.ReadFile(chunk.Path)
		if err != nil {
			return err
		}
		if int64(len(data)) != 44+32*chunk.DurationMS || fmt.Sprintf("%x", sha256.Sum256(data)) != chunk.Checksum {
			return errors.New("damaged recording")
		}
		if next := chunk.StartMS + chunk.DurationMS; next > end {
			if _, err = w.Write(data[44+(end-chunk.StartMS)*32:]); err != nil {
				return err
			}
			end = next
		}
	}
	if end != duration {
		return errors.New("incomplete recording")
	}
	return nil
}
