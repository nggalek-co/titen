package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"titen/internal/saas"
	"titen/internal/storage"
	"titen/internal/transcription"
)

func TestRestoreInterruptedMinute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	db := filepath.Join(dir, "restore.db")
	const remote = "b61a2ef4-50e0-4c8c-a054-388e1f11c234"
	pcm := make([]byte, 60*32000)
	for i := range pcm {
		pcm[i] = byte(i*17 + i/7919)
	}
	var mu sync.Mutex
	var uploads, activations int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/meetings" || r.URL.Path == "/api/audio-chunks" {
			id := r.URL.Query().Get("meetingId")
			if r.Method != "GET" {
				var body struct {
					ID string `json:"meetingId"`
				}
				json.NewDecoder(r.Body).Decode(&body)
				id = body.ID
			}
			if id != remote {
				t.Errorf("unexpected meeting %q", id)
			}
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/meetings":
			activations++
			json.NewEncoder(w).Encode(map[string]string{"meetingId": remote})
		case "POST /api/audio-chunks":
			json.NewEncoder(w).Encode(map[string]string{"chunkId": "chunk", "uploadUrl": "http://" + r.Host + "/put"})
		case "PUT /put":
			data, err := io.ReadAll(r.Body)
			header := transcription.WavHeader(uint32(len(pcm)))
			if err != nil || !bytes.Equal(data, append(header[:], pcm...)) {
				t.Error("recovered WAV differs")
			}
			uploads++
		case "POST /api/audio-chunks/chunk/uploaded":
			io.WriteString(w, `{"stored":true}`)
		case "GET /api/meetings":
			io.WriteString(w, `{"completedRanges":[{"startMs":0,"endMs":60000}]}`)
		case "PATCH /api/meetings":
			io.WriteString(w, `{"ended":true}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := &saas.Client{BaseURL: server.URL, Token: "device", HTTP: server.Client()}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	s, err := storage.Open(db)
	check(err)
	m, err := s.CreateMeeting(ctx, "test")
	check(err)
	check(s.PrepareRecordingRecovery(ctx, m.ID, server.URL, batchDeviceFingerprint(client)))
	check(s.SetCloudMeeting(ctx, m.ID, server.URL, remote))
	check(s.ConfirmAudioThrough(ctx, m.ID, 30000))
	// Realtime stopped acknowledging at 30s. Crash before sealing the local file.
	path := filepath.Join(dir, m.ID, m.ID+"-001.wav")
	check(os.MkdirAll(filepath.Dir(path), 0700))
	stale := transcription.WavHeader(30 * 32000)
	check(os.WriteFile(path, append(stale[:], pcm...), 0600))
	check(os.WriteFile(path+".start", []byte("0"), 0600))
	check(s.Close())
	for range 2 {
		store, err := storage.Open(db)
		check(err)
		check(store.RecoverInterruptedMeetings(ctx))
		svc := NewService(store)
		svc.RecordingsDir = dir
		svc.ResumeAudioUploads(ctx, client)
		for {
			svc.mu.Lock()
			active := svc.batchWorkers[m.ID]
			svc.mu.Unlock()
			if !active {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("restore timed out")
			case <-time.After(5 * time.Millisecond):
			}
		}
		meetings, err := store.Meetings(ctx, "")
		check(err)
		if len(meetings) != 1 || meetings[0].CloudMeetingID != remote || !meetings[0].TranscriptComplete || meetings[0].ConfirmedAudioMS != 60000 || meetings[0].BatchPending {
			t.Fatalf("restore: %+v", meetings)
		}
		check(store.Close())
	}
	mu.Lock()
	defer mu.Unlock()
	if uploads != 1 || activations != 1 {
		t.Fatalf("uploads=%d activations=%d", uploads, activations)
	}
}

func TestRecoveryUploadRetriesSameMeetingAfterLostResponse(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m, err := store.CreateMeeting(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddAudioChunk(ctx, storage.AudioChunk{ID: "chunk", MeetingID: m.ID, State: "local_ready", DurationMS: 100, Path: "chunk.wav", SizeBytes: 3244, Checksum: "test"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var ids []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/audio-chunks" {
			io.WriteString(w, `{"chunkId":"chunk","uploadUrl":"http://localhost/put","stored":true}`)
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		id := body["meetingId"]
		if id == "" {
			id = storage.NewID()
		}
		ids = append(ids, id)
		if len(ids) == 1 {
			panic(http.ErrAbortHandler) // Drop the connection after committing the meeting.
		}
		json.NewEncoder(w).Encode(map[string]string{"meetingId": id})
	}))
	defer server.Close()
	client := &saas.Client{BaseURL: server.URL, Token: "device", HTTP: server.Client()}
	for range 2 {
		NewService(store).uploadMeetingAudio(ctx, client, m.ID)
	}
	mu.Lock()
	defer mu.Unlock()
	got, err := store.Meeting(ctx, m.ID)
	if err != nil || len(ids) != 2 || ids[0] != ids[1] || got.CloudMeetingID != ids[0] {
		t.Fatalf("server meeting IDs=%v stored=%q error=%v", ids, got.CloudMeetingID, err)
	}
}
