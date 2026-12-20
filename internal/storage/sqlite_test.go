package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
	"titen/internal/transcript"
)

func TestDurableTranscriptAndOutbox(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meetings.sqlite")
	s, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	m, e := s.CreateMeeting(ctx, "Standup")
	if e != nil {
		t.Fatal(e)
	}
	seg := transcript.Segment{MeetingID: m.ID, Speaker: "1", Text: "Hello", StartMS: 10, EndMS: 100}
	if e = s.AddSegments(ctx, []transcript.Segment{seg, seg}); e != nil {
		t.Fatal(e)
	}
	if e = s.SetDocument(ctx, m.ID, "doc"); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s, e = Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	segs, e := s.Segments(ctx, m.ID)
	if e != nil || len(segs) != 1 {
		t.Fatalf("segments=%v error=%v", segs, e)
	}
	ops, e := s.Pending(ctx)
	if e != nil || len(ops) != 1 || ops[0].DocumentID != "doc" {
		t.Fatalf("outbox=%v error=%v", ops, e)
	}
	if e = s.Ack(ctx, ops[0].ID); e != nil {
		t.Fatal(e)
	}
	ops, e = s.Pending(ctx)
	if e != nil || len(ops) != 0 {
		t.Fatalf("ack failed %v %v", ops, e)
	}
	meetings, e := s.Meetings(ctx, "Hello")
	if e != nil || len(meetings) != 1 {
		t.Fatalf("search %v %v", meetings, e)
	}
}

func TestInterruptedMeetingRecoveryPreservesTranscript(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meetings.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	interrupted, err := s.CreateMeeting(ctx, "Interrupted")
	if err != nil {
		t.Fatal(err)
	}
	completed, err := s.CreateMeeting(ctx, "Completed")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddSegments(ctx, []transcript.Segment{{MeetingID: interrupted.ID, Text: "saved words", EndMS: 1200}}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMeeting(ctx, completed.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RecoverInterruptedMeetings(ctx); err != nil {
		t.Fatal(err)
	}
	meetings, err := s.Meetings(ctx, "")
	if err != nil || len(meetings) != 2 {
		t.Fatalf("meetings=%v error=%v", meetings, err)
	}
	var firstInterruptedAt time.Time
	for _, m := range meetings {
		if m.ID == interrupted.ID {
			if m.InterruptedAt == nil || m.EndedAt != nil {
				t.Fatalf("interrupted meeting marked complete: %+v", m)
			}
			firstInterruptedAt = *m.InterruptedAt
		} else if m.InterruptedAt != nil || m.EndedAt == nil {
			t.Fatalf("completed meeting changed: %+v", m)
		}
	}
	if err := s.RecoverInterruptedMeetings(ctx); err != nil {
		t.Fatal(err)
	}
	meetings, err = s.Meetings(ctx, "Interrupted")
	if err != nil || len(meetings) != 1 || meetings[0].InterruptedAt == nil || !meetings[0].InterruptedAt.Equal(firstInterruptedAt) {
		t.Fatalf("repeat recovery changed state: %+v %v", meetings, err)
	}
	segments, err := s.Segments(ctx, interrupted.ID)
	if err != nil || len(segments) != 1 || segments[0].Text != "saved words" {
		t.Fatalf("saved transcript changed: %+v %v", segments, err)
	}
}

func TestFailedFinalizationStaysIncompleteAfterMeetingEnds(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := s.CreateMeeting(ctx, "Finalization failed")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkMeetingInterrupted(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMeeting(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	meetings, err := s.Meetings(ctx, "")
	if err != nil || len(meetings) != 1 || meetings[0].EndedAt == nil || meetings[0].InterruptedAt == nil {
		t.Fatalf("failed finalization looks complete: %+v %v", meetings, err)
	}
}

func TestRecoveryTracksProviderCoverageAndFailedBatch(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := s.CreateMeeting(ctx, "Recover recording")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.PrepareRecordingRecovery(ctx, m.ID, "https://titen.test", "device"); err != nil {
		t.Fatal(err)
	}
	if err = s.AddAudioChunk(ctx, AudioChunk{ID: "chunk-1", MeetingID: m.ID, DurationMS: 60_000, Path: "audio.wav", State: "archived"}); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfirmAudioThrough(ctx, m.ID, 40_000); err != nil {
		t.Fatal(err)
	}
	reconciled, err := s.ReconcileRecording(ctx, m.ID)
	if err != nil || reconciled.RecordedAudioMS != 60_000 || reconciled.ConfirmedAudioMS != 40_000 || reconciled.TranscriptComplete {
		t.Fatalf("incorrect partial coverage: %+v %v", reconciled, err)
	}
	if err = s.BeginBatchRecovery(ctx, m.ID, "https://titen.test", "device", reconciled.ConfirmedAudioMS); err != nil {
		t.Fatal(err)
	}
	if err = s.FinishBatchRecovery(ctx, m.ID, true); err != nil {
		t.Fatal(err)
	}
	failed, err := s.Meeting(ctx, m.ID)
	if err != nil || !failed.RecoveryFailed || failed.TranscriptComplete {
		t.Fatalf("failed recovery state not retained: %+v %v", failed, err)
	}
	if err = s.BeginBatchRecovery(ctx, m.ID, "https://titen.test", "device", failed.ConfirmedAudioMS); err != nil {
		t.Fatal(err)
	}
	retrying, err := s.Meeting(ctx, m.ID)
	if err != nil || !retrying.BatchPending || retrying.RecoveryFailed {
		t.Fatalf("retry did not clear failure state: %+v %v", retrying, err)
	}
}
func TestRetryPreservesOrderAndMeetingIdentity(t *testing.T) {
	ctx := context.Background()
	s, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	a, _ := s.CreateMeeting(ctx, "A")
	b, _ := s.CreateMeeting(ctx, "B")
	s.SetDocument(ctx, a.ID, "doc-a")
	s.SetDocument(ctx, b.ID, "doc-b")
	first := transcript.Segment{MeetingID: a.ID, Text: "hello", EndMS: 10}
	if e = s.AddSegments(ctx, []transcript.Segment{first, {MeetingID: a.ID, Text: " world", StartMS: 10, EndMS: 20}, {MeetingID: b.ID, Text: "hello", EndMS: 10}}); e != nil {
		t.Fatal(e)
	}
	ops, e := s.Pending(ctx)
	if e != nil || len(ops) != 3 {
		t.Fatalf("ops=%v err=%v", ops, e)
	}
	if e = s.Retry(ctx, first.Key(), 1, time.Now().Add(time.Minute)); e != nil {
		t.Fatal(e)
	}
	ops, e = s.Pending(ctx)
	if e != nil || len(ops) != 1 || ops[0].MeetingID != b.ID {
		t.Fatalf("later text overtook retry %v %v", ops, e)
	}
}
func TestSegmentBatchRollback(t *testing.T) {
	ctx := context.Background()
	s, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	m, _ := s.CreateMeeting(ctx, "test")
	e = s.AddSegments(ctx, []transcript.Segment{{MeetingID: m.ID, Text: "saved?"}, {Text: "invalid"}})
	if e == nil {
		t.Fatal("invalid segment accepted")
	}
	rows, e := s.Segments(ctx, m.ID)
	if e != nil || len(rows) != 0 {
		t.Fatalf("partial commit %v %v", rows, e)
	}
}

func TestBoundValuesRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	value := "'quoted'; DROP TABLE meetings;\x00日本語"
	if err := s.SetSetting(ctx, value, value); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSetting(ctx, value)
	if err != nil || got != value {
		t.Fatalf("setting=%q error=%v", got, err)
	}
	m, err := s.CreateMeeting(ctx, value)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDocument(ctx, m.ID, "doc"); err != nil {
		t.Fatal(err)
	}
	seg := transcript.Segment{MeetingID: m.ID, Text: value, StartMS: 9007199254740993, EndMS: 9007199254741000}
	if err := s.AddSegments(ctx, []transcript.Segment{seg}); err != nil {
		t.Fatal(err)
	}
	segments, err := s.Segments(ctx, m.ID)
	if err != nil || len(segments) != 1 || segments[0].Text != value || segments[0].StartMS != seg.StartMS {
		t.Fatalf("segments=%v error=%v", segments, err)
	}
	ops, err := s.Pending(ctx)
	if err != nil || len(ops) != 1 || ops[0].Text != value {
		t.Fatalf("outbox=%v error=%v", ops, err)
	}
}

func TestExistingNativeSQLiteDatabase(t *testing.T) {
	data, err := os.ReadFile("testdata/legacy.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "existing.sqlite")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	meetings, err := s.Meetings(ctx, "")
	if err != nil || len(meetings) != 1 || meetings[0].ID != "legacy-meeting" {
		t.Fatalf("meetings=%v error=%v", meetings, err)
	}
	segments, err := s.Segments(ctx, "legacy-meeting")
	if err != nil || len(segments) != 1 || segments[0].StartMS != 9007199254740993 {
		t.Fatalf("segments=%v error=%v", segments, err)
	}
	ops, err := s.Pending(ctx)
	if err != nil || len(ops) != 1 || ops[0].ID != "legacy-segment" || ops[0].Attempts != 3 || ops[0].DocumentID != "legacy-doc" {
		t.Fatalf("outbox=%v error=%v", ops, err)
	}
	device, err := s.GetSetting(ctx, "audio-device")
	if err != nil || device != "Existing microphone" {
		t.Fatalf("setting=%q error=%v", device, err)
	}
	if err := s.Ack(ctx, "legacy-segment"); err != nil {
		t.Fatal(err)
	}
}

func TestBatchRecoveryKeepsAcknowledgedAudioAndReplacesRecoveredText(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := s.CreateMeeting(ctx, "mixed")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err = s.AddAudioChunk(ctx, AudioChunk{ID: NewID(), MeetingID: m.ID, Index: i, StartMS: int64(i * 60000), DurationMS: 60000, State: "archived"}); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.BeginBatchRecovery(ctx, m.ID, "endpoint", "device", 65000); err != nil {
		t.Fatal(err)
	}
	chunks, err := s.AudioChunks(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if chunks[0].State != "archived" || chunks[1].State != "local_ready" || chunks[2].State != "local_ready" {
		t.Fatalf("unexpected recovery ranges %+v", chunks)
	}
	first := transcript.Segment{MeetingID: m.ID, Text: "acknowledged", StartMS: 1000, EndMS: 2000}
	old := transcript.Segment{MeetingID: m.ID, Text: "old", StartMS: 61000, EndMS: 62000}
	if err = s.AddSegments(ctx, []transcript.Segment{first, old}); err != nil {
		t.Fatal(err)
	}
	replacement := transcript.Segment{MeetingID: m.ID, Text: "replacement", StartMS: 61000, EndMS: 62000, Source: "batch"}
	for i := 0; i < 2; i++ {
		if err = s.MergeBatchSegments(ctx, m.ID, []transcript.Segment{replacement}, []transcript.TimeRange{{StartMS: 60000, EndMS: 120000}}); err != nil {
			t.Fatal(err)
		}
	}
	segments, err := s.Segments(ctx, m.ID)
	if err != nil || len(segments) != 2 || segments[0].Text != "acknowledged" || segments[1].Text != "replacement" {
		t.Fatalf("unexpected mixed transcript %+v %v", segments, err)
	}
}
