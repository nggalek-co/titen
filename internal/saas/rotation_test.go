package saas

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func syntheticMinutePCM() []byte {
	const rate = 16000
	const half = 30 * rate * 2
	pcm := make([]byte, 2*half)
	for i := 0; i < len(pcm)/2; i++ {
		seconds := float64(i) / rate
		sample := int16(12000 * math.Sin(2*math.Pi*(220*seconds+3*seconds*seconds)))
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(sample))
	}
	return pcm
}
func TestOneMinutePCMThroughTwoThirtySecondGrants(t *testing.T) {
	pcm := syntheticMinutePCM()
	half := len(pcm) / 2
	initial := directSession()
	initial.MaxSessionDurationSeconds = 30
	// The renewal lead exceeds these short grants. Gate the response on
	// delivered PCM instead of making the test sleep for 30 seconds.
	boundary := make(chan struct{})
	finishing := make(chan struct{})
	var mu sync.Mutex
	var streams [2]bytes.Buffer
	var ended []string
	client := directTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		index := 0
		if r.Header.Get("Authorization") == "Bearer second-key" {
			index = 1
		}
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			if kind == websocket.BinaryMessage {
				mu.Lock()
				streams[index].Write(data)
				size := streams[index].Len()
				mu.Unlock()
				if index == 0 && size == half {
					close(boundary)
				}
			} else if len(data) == 0 {
				if index == 0 {
					close(finishing)
				}
				if err := conn.WriteJSON(map[string]bool{"finished": true}); err != nil {
					t.Error(err)
				}
				return
			}
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/transcription-sessions":
			var body struct {
				MeetingID string `json:"meetingId"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.MeetingID != initial.MeetingID {
				t.Errorf("renewal meeting=%q err=%v", body.MeetingID, err)
			}
			select {
			case <-r.Context().Done():
				return
			case <-boundary:
			}
			select {
			case <-finishing:
				<-r.Context().Done()
				return
			default:
			}
			next := initial
			next.SessionID = "s2"
			next.TemporaryAPIKey = "second-key"
			json.NewEncoder(w).Encode(next)
		case "/api/heartbeat":
			w.Write([]byte(`{"ok":true}`))
		case "/api/transcription-sessions/s/end", "/api/transcription-sessions/s2/end":
			mu.Lock()
			ended = append(ended, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	client.FallbackToBatch = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	audio := make(chan []byte, 32)
	go func() {
		defer close(audio)
		for i := 0; i < len(pcm); i += 640 {
			if i == half {
				select {
				case <-finishing:
				case <-ctx.Done():
					return
				}
			}
			select {
			case audio <- pcm[i : i+640]:
			case <-ctx.Done():
				return
			}
		}
	}()
	var ids []string
	err := client.StreamMeeting(ctx, initial, audio, nil, func(id string) {
		ids = append(ids, id)
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 || ids[0] != initial.SessionID || ids[1] != "s2" || len(ended) != 1 || ended[0] != "/api/transcription-sessions/s2/end" {
		t.Fatalf("sessions=%v ended=%v", ids, ended)
	}
	for i := range streams {
		if !bytes.Equal(streams[i].Bytes(), pcm[i*half:(i+1)*half]) {
			t.Fatalf("stream %d: PCM mismatch, got %d bytes", i, streams[i].Len())
		}
	}
	t.Logf("meeting=%s sessions=%v PCM bytes=%d + %d, exact match", initial.MeetingID, ids, streams[0].Len(), streams[1].Len())
}

func TestDisconnectAtThirtySecondsFallsBackToBatch(t *testing.T) {
	pcm := syntheticMinutePCM()
	client := directTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		received := 0
		for received < len(pcm)/2 {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			if kind == websocket.BinaryMessage {
				received += len(data)
			}
		}
		// Disconnect immediately after acknowledging the first half.
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"tokens":[{"text":"first","is_final":true,"start_ms":0,"end_ms":30000}],"final_audio_proc_ms":30000}`)); err != nil {
			t.Error(err)
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/heartbeat":
			w.Write([]byte(`{"ok":true}`))
		case "/api/transcription-sessions/s/end":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	client.FallbackToBatch = true
	audio := make(chan []byte, 30)
	for i := 0; i < len(pcm)/2; i += 32000 {
		audio <- pcm[i : i+32000]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := client.StreamMeeting(ctx, directSession(), audio, nil, nil)
	var fallback *BatchFallbackError
	if !errors.As(err, &fallback) || fallback.AcknowledgedMS != 30000 {
		t.Fatalf("fallback=%+v err=%v", fallback, err)
	}
}
