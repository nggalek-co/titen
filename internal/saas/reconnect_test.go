package saas

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"titen/internal/transcription"
)

func TestNativeReconnectReplaysOnlyUnacknowledgedAudio(t *testing.T) {
	var connections, renewals atomic.Int32
	var mu sync.Mutex
	var synced []cloudSegment
	var coverage int64
	reconnected := make(chan struct{})
	session := directSession()
	session.Model = "stt-rt-v6"
	client := directTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer temporary-secret" {
			t.Error("temporary key changed")
		}
		number := connections.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var body map[string]any
		if err = conn.ReadJSON(&body); err != nil {
			t.Error(err)
			return
		}
		if number == 1 {
			if body["enable_reconnect"] != true {
				t.Error("reconnect not enabled")
			}
			_ = conn.WriteJSON(map[string]any{"type": "reconnect", "reconnect_token": "first", "reconnect_url": "wss://stt-rt.soniox.com/transcribe-websocket?reconnect=true&r=test"})
			_, first, err := conn.ReadMessage()
			if err != nil || len(first) != 3200 || first[0] != 1 {
				t.Errorf("first audio missing: %v", err)
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"seq":1,"tokens":[{"text":"first","is_final":true,"speaker":"1","start_ms":0,"end_ms":100}],"final_audio_proc_ms":100}`))
			_, second, err := conn.ReadMessage()
			if err != nil || len(second) != 3200 || second[0] != 2 {
				t.Errorf("second audio missing: %v", err)
			}
			// The network delivered the second frame to the socket, but the provider did not accept it.
			return
		}
		if body["type"] != "reconnect" || body["reconnect_token"] != "first" || body["last_seq"] != float64(1) {
			t.Errorf("bad reconnect handshake: %+v", body)
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "reconnected", "reconnect_token": "second", "last_request": 1})
		_, second, err := conn.ReadMessage()
		if err != nil || len(second) != 3200 || second[0] != 2 {
			t.Errorf("unconfirmed frame not replayed: %v", err)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"seq":2,"tokens":[{"text":"second","is_final":true,"speaker":"1","start_ms":100,"end_ms":200}],"final_audio_proc_ms":200}`))
		close(reconnected)
		_, third, err := conn.ReadMessage()
		if err != nil || len(third) != 3200 || third[0] != 3 {
			t.Errorf("third audio missing: %v", err)
			return
		}
		kind, end, err := conn.ReadMessage()
		if err != nil || kind != websocket.TextMessage || len(end) != 0 {
			t.Errorf("finalization missing: %v", err)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"seq":3,"tokens":[],"finished":true,"final_audio_proc_ms":200,"total_audio_proc_ms":300}`))
	}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/heartbeat":
			var body struct {
				Segments []cloudSegment `json:"segments"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			synced = append(synced, body.Segments...)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/transcription-sessions":
			renewals.Add(1)
			w.WriteHeader(503)
		case strings.HasSuffix(r.URL.Path, "/end"):
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	})
	client.FallbackToBatch = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	audio := make(chan []byte, 3)
	for i := byte(1); i <= 2; i++ {
		pcm := make([]byte, 3200)
		pcm[0] = i
		audio <- pcm
	}
	done := make(chan error, 1)
	go func() {
		done <- client.StreamMeeting(ctx, session, audio, func(u transcription.Update) {
			if u.ConfirmedAudioMS != nil {
				mu.Lock()
				coverage = *u.ConfirmedAudioMS
				mu.Unlock()
			}
		}, nil)
	}()
	select {
	case <-reconnected:
	case err := <-done:
		t.Fatalf("stream did not reconnect: %v", err)
	case <-ctx.Done():
		t.Fatal("reconnect timed out")
	}
	pcm := make([]byte, 3200)
	pcm[0] = 3
	audio <- pcm
	close(audio)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if connections.Load() != 2 || renewals.Load() != 0 || len(synced) != 2 || synced[0].Text != "first" || synced[1].Text != "second" || coverage != 300 {
		t.Fatalf("unexpected recovery: connections=%d renewals=%d transcript=%+v coverage=%d", connections.Load(), renewals.Load(), synced, coverage)
	}
}

func TestReconnectBufferAcknowledgesOnlyThroughMatchingPong(t *testing.T) {
	s := reconnectState{enabled: true}
	for i := 0; i < 3; i++ {
		if err := s.remember(providerFrame{kind: websocket.BinaryMessage, data: []byte{1, 0}}); err != nil {
			t.Fatal(err)
		}
	}
	s.pingID = 7
	s.pingThrough = 2
	s.pingAt = time.Now()
	wrong := int64(6)
	_, _ = s.control(reconnectEvent{Type: "pong", ID: &wrong})
	if s.acked != 0 {
		t.Fatal("unmatched pong acknowledged data")
	}
	right := int64(7)
	_, _ = s.control(reconnectEvent{Type: "pong", ID: &right})
	if s.acked != 2 || len(s.pending) != 1 || s.pendingBytes != 2 {
		t.Fatalf("buffer state %+v", s)
	}
	if validReconnectURL("wss://evil.example/transcribe-websocket?reconnect=true") || validReconnectURL("ws://stt-rt.soniox.com/transcribe-websocket?reconnect=true") {
		t.Fatal("accepted untrusted reconnect URL")
	}
}
