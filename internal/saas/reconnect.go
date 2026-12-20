package saas

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/gorilla/websocket"
)

const reconnectAttempt = 5 * time.Second
const reconnectBudget = 10 * time.Second
const maxUnconfirmedAudio = 4 << 20

// The start request and pings are excluded from Soniox's request counter.
type providerFrame struct {
	kind int
	data []byte
}
type providerMessage struct {
	data []byte
	err  error
}
type providerConnection struct {
	conn     *websocket.Conn
	messages chan providerMessage
	stop     chan struct{}
	done     chan struct{}
}

func startProviderConnection(conn *websocket.Conn) *providerConnection {
	p := &providerConnection{conn: conn, messages: make(chan providerMessage, 128), stop: make(chan struct{}), done: make(chan struct{})}
	conn.SetReadLimit(4 << 20)
	go func() {
		defer close(p.done)
		defer close(p.messages)
		for {
			_, raw, err := conn.ReadMessage()
			select {
			case p.messages <- providerMessage{data: raw, err: err}:
			case <-p.stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return p
}
func (p *providerConnection) close() { close(p.stop); _ = p.conn.Close(); <-p.done }

type reconnectEvent struct {
	Type         string `json:"type"`
	Token        string `json:"reconnect_token"`
	URL          string `json:"reconnect_url"`
	Seq          *int64 `json:"seq"`
	LastRequest  *int64 `json:"last_request"`
	ID           *int64 `json:"id"`
	ErrorCode    int    `json:"error_code"`
	FinalAudioMS *int64 `json:"final_audio_proc_ms"`
	TotalAudioMS *int64 `json:"total_audio_proc_ms"`
}

type reconnectState struct {
	enabled             bool
	token, url          string
	lastSeq             int64
	sent, acked         int64
	pending             []providerFrame
	pendingBytes        int
	pingID, pingThrough int64
	pingAt              time.Time
}

func validReconnectURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "wss" && u.Host == "stt-rt.soniox.com" && u.Path == "/transcribe-websocket" && u.User == nil && u.Fragment == "" && u.Query().Get("reconnect") == "true"
}
func (s *reconnectState) available() bool {
	return s.enabled && s.token != "" && validReconnectURL(s.url)
}
func (s *reconnectState) remember(frame providerFrame) error {
	if !s.enabled {
		return nil
	}
	if s.pendingBytes+len(frame.data) > maxUnconfirmedAudio || len(s.pending) >= 10000 {
		return errors.New("Soniox unconfirmed audio buffer exhausted")
	}
	s.sent++
	s.pending = append(s.pending, providerFrame{kind: frame.kind, data: append([]byte(nil), frame.data...)})
	s.pendingBytes += len(frame.data)
	return nil
}
func (s *reconnectState) acknowledge(n int64) bool {
	if n < s.acked || n > s.sent {
		return false
	}
	count := int(n - s.acked)
	for i := 0; i < count; i++ {
		s.pendingBytes -= len(s.pending[i].data)
		s.pending[i] = providerFrame{}
	}
	s.pending = s.pending[count:]
	s.acked = n
	return true
}
func (s *reconnectState) control(event reconnectEvent) (bool, error) {
	switch event.Type {
	case "reconnect":
		if !s.enabled || event.Token == "" || !validReconnectURL(event.URL) {
			return true, errors.New("invalid Soniox reconnect information")
		}
		s.token, s.url = event.Token, event.URL
		return true, nil
	case "pong":
		if event.ID != nil && *event.ID == s.pingID && !s.pingAt.IsZero() {
			s.acknowledge(s.pingThrough)
			s.pingAt = time.Time{}
		}
		return true, nil
	}
	if event.Seq != nil && s.available() {
		if *event.Seq <= s.lastSeq {
			return true, nil
		}
		if *event.Seq != s.lastSeq+1 {
			return false, providerInterrupted("Soniox response sequence gap")
		}
	}
	return false, nil
}
func (s *reconnectState) ping(conn *websocket.Conn, interval time.Duration) error {
	if !s.pingAt.IsZero() {
		if time.Since(s.pingAt) >= interval {
			return providerInterrupted("Soniox pong timed out")
		}
		return nil
	}
	s.pingID++
	s.pingThrough = s.sent
	s.pingAt = time.Now()
	_ = conn.SetWriteDeadline(time.Now().Add(interval))
	return conn.WriteJSON(map[string]any{"type": "ping", "id": s.pingID})
}

type providerDial func(context.Context, string, http.Header) (*websocket.Conn, *http.Response, error)

func (s *reconnectState) resume(ctx context.Context, dial providerDial, headers http.Header) (*providerConnection, error) {
	if !s.available() {
		return nil, providerInterrupted("Soniox reconnect token unavailable")
	}
	deadline, cancel := context.WithTimeout(ctx, reconnectBudget)
	defer cancel()
	for deadline.Err() == nil {
		attempt, stop := context.WithTimeout(deadline, reconnectAttempt)
		conn, resp, err := dial(attempt, s.url, headers)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			stop()
			select {
			case <-deadline.Done():
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}
		end, _ := attempt.Deadline()
		_ = conn.SetWriteDeadline(end)
		_ = conn.SetReadDeadline(end)
		conn.SetReadLimit(4 << 20)
		err = conn.WriteJSON(map[string]any{"type": "reconnect", "reconnect_token": s.token, "last_seq": s.lastSeq})
		var event reconnectEvent
		if err == nil {
			_, raw, readErr := conn.ReadMessage()
			err = readErr
			if err == nil {
				err = json.Unmarshal(raw, &event)
			}
		}
		stop()
		if err != nil {
			_ = conn.Close()
			continue
		}
		if event.Type != "reconnected" || event.Token == "" || event.LastRequest == nil || !s.acknowledge(*event.LastRequest) {
			_ = conn.Close()
			return nil, providerInterrupted("Soniox refused stream reconnect")
		}
		s.token = event.Token
		s.pingAt = time.Time{}
		_ = conn.SetReadDeadline(time.Time{})
		p := startProviderConnection(conn)
		replayDeadline, _ := deadline.Deadline()
		_ = conn.SetWriteDeadline(replayDeadline)
		for _, frame := range s.pending {
			if err = conn.WriteMessage(frame.kind, frame.data); err != nil {
				break
			}
		}
		if err == nil {
			return p, nil
		}
		p.close()
	}
	return nil, providerInterrupted("Soniox stream reconnect window expired")
}
