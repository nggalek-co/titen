package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"titen/internal/transcript"

	_ "modernc.org/sqlite"
)

type Meeting struct {
	DriveChecksum          string `json:"driveChecksum,omitempty"`
	DriveArchive           bool       `json:"driveArchive,omitempty"`
	DriveVerifiedAt        *time.Time `json:"driveVerifiedAt,omitempty"`
	RecoveryEnabled        bool       `json:"recoveryEnabled,omitempty"`
	ConfirmedAudioMS       int64      `json:"confirmedAudioMs,omitempty"`
	RecordedAudioMS        int64      `json:"recordedAudioMs,omitempty"`
	TranscriptComplete     bool       `json:"transcriptComplete,omitempty"`
	RecoveryFailed         bool       `json:"recoveryFailed,omitempty"`
	BatchCloudStarted      bool       `json:"batchCloudStarted,omitempty"`
	BatchDeviceFingerprint string     `json:"batchDeviceFingerprint,omitempty"`
	BatchPending           bool       `json:"batchPending,omitempty"`
	BatchAccountEndpoint   string     `json:"batchAccountEndpoint,omitempty"`
	CloudEndpoint          string     `json:"cloudEndpoint,omitempty"`
	CloudMeetingID         string     `json:"cloudMeetingId,omitempty"`
	ID                     string     `json:"id"`
	Title                  string     `json:"title"`
	CreatedAt              time.Time  `json:"createdAt"`
	EndedAt                *time.Time `json:"endedAt,omitempty"`
	InterruptedAt          *time.Time `json:"interruptedAt,omitempty"`
	DocumentID             string     `json:"documentId"`
	NeedsDocument          bool       `json:"needsDocument"`
	DocumentAttempts       int        `json:"documentAttempts"`
	DocumentRetryAt        time.Time  `json:"documentRetryAt"`
}
type Operation struct {
	ID, MeetingID, DocumentID, Text string
	Attempts                        int
	NextAt                          time.Time
}
type Store struct {
	mu sync.Mutex
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		f.Close()
		if err = os.Chmod(path, 0600); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.exec(`PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; CREATE TABLE IF NOT EXISTS meetings(id TEXT PRIMARY KEY,data TEXT NOT NULL); CREATE TABLE IF NOT EXISTS segments(id TEXT PRIMARY KEY,meeting_id TEXT NOT NULL,data TEXT NOT NULL,start_ms INTEGER NOT NULL); CREATE TABLE IF NOT EXISTS outbox(id TEXT PRIMARY KEY,meeting_id TEXT NOT NULL,text TEXT NOT NULL,attempts INTEGER NOT NULL DEFAULT 0,next_at INTEGER NOT NULL DEFAULT 0); CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY,value TEXT NOT NULL); CREATE TABLE IF NOT EXISTS audio_chunks(id TEXT PRIMARY KEY,meeting_id TEXT NOT NULL,chunk_index INTEGER NOT NULL,start_ms INTEGER NOT NULL,duration_ms INTEGER NOT NULL,checksum TEXT NOT NULL,path TEXT NOT NULL,size_bytes INTEGER NOT NULL,state TEXT NOT NULL,created_at INTEGER NOT NULL DEFAULT 0); CREATE UNIQUE INDEX IF NOT EXISTS audio_chunks_meeting ON audio_chunks(meeting_id,chunk_index);`); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}
func (s *Store) exec(query string, args ...any) error {
	_, err := s.db.Exec(query, args...)
	return err
}
func (s *Store) rows(query string, args ...any) ([][]string, error) {
	result, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	columns, err := result.Columns()
	if err != nil {
		return nil, err
	}
	var rows [][]string
	for result.Next() {
		row := make([]string, len(columns))
		values := make([]any, len(columns))
		for i := range row {
			values[i] = &row[i]
		}
		if err := result.Scan(values...); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, result.Err()
}
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", b)
}
func (s *Store) CreateMeeting(ctx context.Context, title string) (Meeting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := Meeting{ID: NewID(), Title: title, CreatedAt: time.Now()}
	b, _ := json.Marshal(m)
	return m, s.exec("INSERT INTO meetings VALUES(?,?)", m.ID, string(b))
}
func (s *Store) meeting(id string) (Meeting, error) {
	r, e := s.rows("SELECT data FROM meetings WHERE id=?", id)
	if e != nil {
		return Meeting{}, e
	}
	if len(r) == 0 {
		return Meeting{}, fmt.Errorf("meeting not found")
	}
	var m Meeting
	e = json.Unmarshal([]byte(r[0][0]), &m)
	return m, e
}
func (s *Store) update(m Meeting) error {
	b, _ := json.Marshal(m)
	return s.exec("UPDATE meetings SET data=? WHERE id=?", string(b), m.ID)
}
func (s *Store) FinishMeeting(ctx context.Context, id string) error {
	return s.FinishRecording(id, false)
}
func (s *Store) FinishRecording(id string, archive bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, e := s.meeting(id)
	if e != nil {
		return e
	}
	now := time.Now()
	m.DriveArchive = archive
	m.EndedAt = &now
	return s.update(m)
}
func (s *Store) MarkMeetingInterrupted(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	if m.InterruptedAt != nil {
		return nil
	}
	now := time.Now()
	m.InterruptedAt = &now
	return s.update(m)
}
func (s *Store) RecoverInterruptedMeetings(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.rows("SELECT data FROM meetings WHERE json_extract(data,'$.endedAt') IS NULL AND json_extract(data,'$.interruptedAt') IS NULL")
	if err != nil {
		return err
	}
	now := time.Now()
	for _, row := range r {
		if err := ctx.Err(); err != nil {
			return err
		}
		var m Meeting
		if err := json.Unmarshal([]byte(row[0]), &m); err != nil {
			return err
		}
		m.InterruptedAt = &now
		if err := s.update(m); err != nil {
			return err
		}
	}
	return nil
}

// Prepare the durable recovery record before native capture begins.
func (s *Store) PrepareRecordingRecovery(ctx context.Context, id, endpoint, fingerprint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	m.RecoveryEnabled = true
	m.BatchAccountEndpoint = endpoint
	m.BatchDeviceFingerprint = fingerprint
	return s.update(m)
}

func (s *Store) ConfirmAudioThrough(ctx context.Context, id string, through int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	if through <= m.ConfirmedAudioMS {
		return nil
	}
	m.ConfirmedAudioMS = through
	return s.update(m)
}

// Reconcile the sealed local timeline with the confirmed provider prefix.
// Never infer audio coverage from the end timestamp of a spoken token.
func (s *Store) ReconcileRecording(ctx context.Context, id string) (Meeting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return m, err
	}
	rows, err := s.rows("SELECT COALESCE(MAX(start_ms+duration_ms),0) FROM audio_chunks WHERE meeting_id=?", id)
	if err != nil {
		return m, err
	}
	if len(rows) > 0 {
		fmt.Sscan(rows[0][0], &m.RecordedAudioMS)
	}
	m.TranscriptComplete = m.ConfirmedAudioMS >= m.RecordedAudioMS && !m.BatchPending
	return m, s.update(m)
}

func (s *Store) FinishBatchRecovery(ctx context.Context, id string, failed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	m.BatchPending = false
	m.RecoveryFailed = failed
	m.TranscriptComplete = !failed
	if !failed {
		m.ConfirmedAudioMS = max(m.ConfirmedAudioMS, m.RecordedAudioMS)
	}
	return s.update(m)
}

func (s *Store) BeginBatchRecovery(ctx context.Context, id, endpoint, fingerprint string, acknowledgedMS int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	if err = s.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer s.exec("ROLLBACK")
	m.BatchPending = true
	m.RecoveryFailed = false
	m.TranscriptComplete = false
	m.BatchCloudStarted = false
	m.BatchAccountEndpoint = endpoint
	m.BatchDeviceFingerprint = fingerprint
	if err = s.update(m); err != nil {
		return err
	}
	if err = s.exec("UPDATE audio_chunks SET state=CASE WHEN start_ms+duration_ms>? THEN 'local_ready' ELSE 'archived' END WHERE meeting_id=? AND state IN ('archived','local_ready')", acknowledgedMS, id); err != nil {
		return err
	}
	return s.exec("COMMIT")
}

func (s *Store) SetBatchPending(ctx context.Context, id, endpoint, fingerprint string, pending bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	m.BatchPending = pending
	m.BatchAccountEndpoint = endpoint
	m.BatchDeviceFingerprint = fingerprint
	return s.update(m)
}

func (s *Store) SetBatchCloudStarted(ctx context.Context, id, endpoint, remoteID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	m.CloudEndpoint, m.CloudMeetingID = endpoint, remoteID
	m.BatchCloudStarted = true
	return s.update(m)
}

func (s *Store) SetCloudMeeting(ctx context.Context, id, endpoint, remoteID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	m.CloudEndpoint, m.CloudMeetingID = endpoint, remoteID
	return s.update(m)
}
func (s *Store) SetDocument(ctx context.Context, id, doc string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, e := s.meeting(id)
	if e != nil {
		return e
	}
	if m.DocumentID != "" && m.DocumentID != doc {
		return fmt.Errorf("this meeting already has a Google document; changing it could lose sync checkpoints")
	}
	if doc == "" {
		return fmt.Errorf("document ID is required")
	}
	for _, r := range doc {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return fmt.Errorf("enter the document ID, not its full URL")
		}
	}
	m.DocumentID = doc
	m.NeedsDocument = false
	return s.update(m)
}
func (s *Store) Meetings(ctx context.Context, search string) ([]Meeting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.rows("SELECT DISTINCT m.data FROM meetings m LEFT JOIN segments s ON s.meeting_id=m.id WHERE m.data LIKE ? OR s.data LIKE ? ORDER BY m.rowid DESC", "%"+search+"%", "%"+search+"%")
	var out []Meeting
	for _, row := range r {
		var m Meeting
		if err := json.Unmarshal([]byte(row[0]), &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, e
}
func (s *Store) Segments(ctx context.Context, id string) ([]transcript.Segment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.rows("SELECT data FROM segments WHERE meeting_id=? ORDER BY start_ms,rowid", id)
	var out []transcript.Segment
	for _, row := range r {
		var seg transcript.Segment
		if err := json.Unmarshal([]byte(row[0]), &seg); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, e
}
func (s *Store) AddSegments(ctx context.Context, segs []transcript.Segment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer s.exec("ROLLBACK")
	if err := s.addSegmentsLocked(segs); err != nil {
		return err
	}
	return s.exec("COMMIT")
}

func (s *Store) addSegmentsLocked(segs []transcript.Segment) error {
	for _, v := range segs {
		if v.MeetingID == "" {
			return fmt.Errorf("missing meeting ID")
		}
		if _, err := s.meeting(v.MeetingID); err != nil {
			return err
		}
		if v.StartMS < 0 || v.EndMS < v.StartMS {
			return fmt.Errorf("invalid transcript timestamps")
		}
		v.ID = v.Key()
		b, _ := json.Marshal(v)
		result, err := s.db.Exec("INSERT OR IGNORE INTO segments VALUES(?,?,?,?)", v.ID, v.MeetingID, string(b), v.StartMS)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted > 0 {
			if err := s.exec("INSERT OR IGNORE INTO outbox(id,meeting_id,text) VALUES(?,?,?)", v.ID, v.MeetingID, v.Text); err != nil {
				return err
			}
		}
	}
	return nil
}

// MergeBatchSegments replaces only transcript intervals whose audio was
// successfully processed by the batch provider. Earlier realtime text remains
// available if a later job is still queued or fails.
func (s *Store) MergeBatchSegments(ctx context.Context, meetingID string, segs []transcript.Segment, ranges []transcript.TimeRange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer s.exec("ROLLBACK")
	incoming := make(map[string]bool, len(segs))
	for _, seg := range segs {
		incoming[seg.Key()] = true
	}
	rows, err := s.rows("SELECT data FROM segments WHERE meeting_id=?", meetingID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var seg transcript.Segment
		if err = json.Unmarshal([]byte(row[0]), &seg); err != nil {
			return err
		}
		if incoming[seg.Key()] {
			continue
		}
		for _, interval := range ranges {
			if seg.StartMS >= interval.StartMS && seg.EndMS <= interval.EndMS {
				if err = s.exec("DELETE FROM outbox WHERE id=? AND meeting_id=?", seg.ID, meetingID); err != nil {
					return err
				}
				if err = s.exec("DELETE FROM segments WHERE id=? AND meeting_id=?", seg.ID, meetingID); err != nil {
					return err
				}
				break
			}
		}
	}
	if err = s.addSegmentsLocked(segs); err != nil {
		return err
	}
	return s.exec("COMMIT")
}
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exec("INSERT INTO settings VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
}
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.rows("SELECT value FROM settings WHERE key=?", key)
	if e != nil || len(r) == 0 {
		return "", e
	}
	return r[0][0], nil
}
func (s *Store) Pending(ctx context.Context) ([]Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	r, e := s.rows(`SELECT o.id,o.meeting_id,o.text,o.attempts FROM outbox o JOIN meetings m ON m.id=o.meeting_id WHERE json_extract(m.data,'$.documentId')<>'' AND o.next_at<=? AND NOT EXISTS (SELECT 1 FROM outbox earlier WHERE earlier.meeting_id=o.meeting_id AND earlier.rowid<o.rowid AND earlier.next_at>?) ORDER BY o.rowid LIMIT 100`, now, now)
	var out []Operation
	for _, row := range r {
		m, err := s.meeting(row[1])
		if err != nil {
			return nil, err
		}
		if m.DocumentID == "" {
			continue
		}
		o := Operation{ID: row[0], MeetingID: row[1], DocumentID: m.DocumentID, Text: row[2]}
		fmt.Sscan(row[3], &o.Attempts)
		out = append(out, o)
	}
	return out, e
}
func (s *Store) Ack(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exec("DELETE FROM outbox WHERE id=?", id)
}
func (s *Store) Retry(ctx context.Context, id string, attempts int, next time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exec("UPDATE outbox SET attempts=?,next_at=? WHERE id=?", attempts, next.Unix(), id)
}

// AudioChunk mirrors one local WAV file's metadata. The file itself lives
// in the app's private recordings directory; only metadata is in SQLite.
type AudioChunk struct {
	ID, MeetingID, Checksum, Path, State string
	Index                                int
	StartMS, DurationMS, SizeBytes       int64
}

func (s *Store) AddAudioChunk(ctx context.Context, c AudioChunk) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exec("INSERT OR REPLACE INTO audio_chunks VALUES(?,?,?,?,?,?,?,?,?,?)", c.ID, c.MeetingID, c.Index, c.StartMS, c.DurationMS, c.Checksum, c.Path, c.SizeBytes, c.State, time.Now().Unix())
}
func (s *Store) AudioChunks(ctx context.Context, meetingID string) ([]AudioChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.rows("SELECT id,meeting_id,chunk_index,start_ms,duration_ms,checksum,path,size_bytes,state FROM audio_chunks WHERE meeting_id=? ORDER BY chunk_index", meetingID)
	if e != nil {
		return nil, e
	}
	return scanChunks(r), nil
}

// PendingAudioUploads returns chunks still waiting on a remote copy across
// every meeting, so an app restart resumes interrupted uploads.
func (s *Store) PendingAudioUploads(ctx context.Context) ([]AudioChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.rows("SELECT id,meeting_id,chunk_index,start_ms,duration_ms,checksum,path,size_bytes,state FROM audio_chunks WHERE state IN ('local_ready','uploading','failed') ORDER BY created_at")
	if e != nil {
		return nil, e
	}
	return scanChunks(r), nil
}
func (s *Store) SetAudioChunkState(ctx context.Context, id, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exec("UPDATE audio_chunks SET state=? WHERE id=?", state, id)
}

// RecoverAudioChunks settles rows left mid-write by a crash: 'capturing'
// means the file was sealed before the process stopped only when the next
// index exists — simpler and safer to treat every interrupted row as
// ready-to-upload, since the writer seals files before registering them.
func (s *Store) RecoverAudioChunks(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exec("UPDATE audio_chunks SET state='local_ready' WHERE state IN ('capturing','uploading')")
}
func (s *Store) Meeting(ctx context.Context, id string) (Meeting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meeting(id)
}
func scanChunks(r [][]string) []AudioChunk {
	var out []AudioChunk
	for _, row := range r {
		var c AudioChunk
		c.ID, c.MeetingID, c.Checksum, c.Path, c.State = row[0], row[1], row[5], row[6], row[8]
		fmt.Sscan(row[2], &c.Index)
		fmt.Sscan(row[3], &c.StartMS)
		fmt.Sscan(row[4], &c.DurationMS)
		fmt.Sscan(row[7], &c.SizeBytes)
		out = append(out, c)
	}
	return out
}
func (s *Store) RequestDocument(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	if m.DocumentID != "" {
		return nil
	}
	m.NeedsDocument = true
	return s.update(m)
}
func (s *Store) RetryDocument(ctx context.Context, id string, next time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	m.DocumentAttempts++
	m.DocumentRetryAt = next
	return s.update(m)
}
