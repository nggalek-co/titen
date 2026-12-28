package app

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
	"titen/internal/saas"
	"titen/internal/storage"
	"titen/internal/transcription"
)

func TestDriveRecordingTimeline(t *testing.T) {
	var chunks []storage.AudioChunk
	for i := range 2 {
		path := filepath.Join(t.TempDir(), "chunk.wav")
		h := transcription.WavHeader(64)
		data := append(h[:], bytes.Repeat([]byte{byte(i + 1)}, 64)...)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, storage.AudioChunk{Path: path, StartMS: int64(i), DurationMS: 2, Checksum: fmt.Sprintf("%x", sha256.Sum256(data))})
	}
	var buf bytes.Buffer
	if err := writeRecording(t.Context(), &buf, chunks, 3); err != nil {
		t.Fatal(err)
	}
	header := transcription.WavHeader(96)
	want := append(append(header[:], bytes.Repeat([]byte{1}, 64)...), bytes.Repeat([]byte{2}, 32)...)
	if !bytes.Equal(want, buf.Bytes()) {
		t.Fatal("overlap or header mismatch")
	}
	chunks[1].StartMS = 3
	if writeRecording(t.Context(), &buf, chunks, 5) == nil {
		t.Fatal("accepted a gap")
	}
	chunks[1].StartMS = 1
	chunks[0].Checksum = "bad"
	if writeRecording(t.Context(), &buf, chunks, 3) == nil {
		t.Fatal("accepted corrupt audio")
	}
}

func TestDriveCleanupRequiresFreshVerification(t *testing.T) {
	ctx := t.Context()
	store, err := storage.Open(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := NewService(store)
	svc.RecordingsDir = t.TempDir()
	m, err := store.CreateMeeting(ctx, "Test")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(svc.RecordingsDir, m.ID)
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "001.wav")
	data := []byte("local")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = store.AddAudioChunk(ctx, storage.AudioChunk{ID: "one", MeetingID: m.ID, Path: path, State: "archived", Checksum: fmt.Sprintf("%x", sha256.Sum256(data))}); err != nil {
		t.Fatal(err)
	}
	verified := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"verified":%t}`, verified) }))
	defer server.Close()
	client := &saas.Client{BaseURL: server.URL, Token: "test"}
	now := time.Now()
	m.DriveVerifiedAt = &now
	m.TranscriptComplete = true
	m.DriveChecksum = fmt.Sprintf("%x", sha256.Sum256(data))
	if svc.syncRecording(ctx, client, m) == nil {
		t.Fatal("expired too early")
	}
	now = now.Add(-8 * 24 * time.Hour)
	if svc.syncRecording(ctx, client, m) == nil {
		t.Fatal("removed without verification")
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	verified = true
	if err = svc.syncRecording(ctx, client, m); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("expired copy retained")
	}
}
