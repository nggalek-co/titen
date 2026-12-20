package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"titen/internal/saas"
	"titen/internal/storage"
	"titen/internal/transcription"
)

func TestBatchSyncUploadsAndPersistsTranscript(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	meeting, err := store.CreateMeeting(ctx, "batch")
	if err != nil {
		t.Fatal(err)
	}
	var cloudID string
	var uploaded, ended bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/meetings":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			cloudID = body["meetingId"]
			_ = json.NewEncoder(w).Encode(map[string]string{"meetingId": cloudID})
		case r.Method == "POST" && r.URL.Path == "/api/audio-chunks":
			_ = json.NewEncoder(w).Encode(map[string]string{"chunkId": "chunk", "uploadUrl": server.URL + "/upload"})
		case r.Method == "PUT" && r.URL.Path == "/upload":
			uploaded = true
			w.WriteHeader(200)
		case r.Method == "POST" && r.URL.Path == "/api/audio-chunks/chunk/uploaded":
			_, _ = w.Write([]byte(`{"stored":true}`))
		case r.Method == "GET" && r.URL.Path == "/api/meetings":
			if !uploaded {
				t.Error("transcript fetched before upload")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"recording": !ended, "pending": 0, "chunkMs": 20000, "segments": []map[string]any{{"text": "hello", "speaker": "1.1", "startMs": 0, "endMs": 100}}})
		case r.Method == "PATCH" && r.URL.Path == "/api/meetings":
			ended = true
			_, _ = w.Write([]byte(`{"ended":true}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := &saas.Client{BaseURL: server.URL, Token: "device", HTTP: server.Client()}
	if err = store.SetBatchPending(ctx, meeting.ID, client.BaseURL, batchDeviceFingerprint(client), true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "chunk.wav")
	header := transcription.WavHeader(3200)
	if err = os.WriteFile(path, append(header[:], make([]byte, 3200)...), 0600); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	checksum := sha256.Sum256(data)
	if err = store.AddAudioChunk(ctx, storage.AudioChunk{ID: "chunk", MeetingID: meeting.ID, Index: 0, DurationMS: 100, Checksum: hex.EncodeToString(checksum[:]), Path: path, SizeBytes: 3244, State: "local_ready"}); err != nil {
		t.Fatal(err)
	}
	if err = store.FinishMeeting(ctx, meeting.ID); err != nil {
		t.Fatal(err)
	}
	s := NewService(store)
	if !s.syncBatch(ctx, client, meeting.ID) {
		t.Fatal("batch did not finish")
	}
	got, err := store.Segments(ctx, meeting.ID)
	if err != nil || len(got) != 1 || got[0].Text != "hello" || !ended {
		t.Fatalf("transcript not persisted: %+v %v", got, err)
	}
	if !s.syncBatch(ctx, client, meeting.ID) {
		t.Fatal("completed batch should be idempotent")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("local recording was lost")
	}
}
