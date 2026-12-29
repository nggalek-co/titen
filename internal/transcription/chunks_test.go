package transcription

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestRecordingIsReadableBeforeClose(t *testing.T) {
	dir := t.TempDir()
	r, err := NewRecorder(dir, "meeting", 0, func(ChunkMeta) {}, func(err error) { t.Error(err) }, func() string { return "chunk" })
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.Write(make([]byte, 32000))
	data, err := os.ReadFile(filepath.Join(dir, "meeting-001.wav"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data[:4]) != "RIFF" || binary.LittleEndian.Uint32(data[40:44]) != 32000 {
		t.Fatal("invalid live WAV header")
	}
}

func TestMicroBatchSilenceBoundaryAndFinalTail(t *testing.T) {
	var chunks []ChunkMeta
	r, err := NewRecorder(t.TempDir(), "meeting", 0, func(meta ChunkMeta) { chunks = append(chunks, meta) }, func(err error) { t.Fatal(err) }, func() string { return "chunk" })
	if err != nil {
		t.Fatal(err)
	}
	if err = r.EnableBatch(); err != nil {
		t.Fatal(err)
	}
	r.Write(make([]byte, 61*1000*pcmBytesPerMS))
	if len(chunks) != 1 || chunks[0].DurationMS < 60000 || chunks[0].DurationMS > 60100 {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	r.Close()
	if len(chunks) != 2 || chunks[1].StartMS != chunks[0].DurationMS || chunks[1].StartMS+chunks[1].DurationMS != 61000 {
		t.Fatalf("audio timeline has a gap or overlap: %+v", chunks)
	}
}

func TestBatchMaximumPreservesTwoSecondOverlap(t *testing.T) {
	var chunks []ChunkMeta
	r, err := NewRecorder(t.TempDir(), "meeting", 0, func(c ChunkMeta) { chunks = append(chunks, c) }, func(err error) { t.Fatal(err) }, func() string { return "chunk" })
	if err != nil {
		t.Fatal(err)
	}
	if err = r.EnableBatch(); err != nil {
		t.Fatal(err)
	}
	r.detectSpeech = func([]float32) float32 { return 1 }
	r.Write(make([]byte, 69*1000*pcmBytesPerMS))
	if len(chunks) != 0 {
		t.Fatalf("speech split before grace window ended: %+v", chunks)
	}
	r.Write(make([]byte, 2*1000*pcmBytesPerMS))
	if len(chunks) != 1 || chunks[0].DurationMS < 70000 || chunks[0].DurationMS > 70032 {
		t.Fatalf("unexpected forced split: %+v", chunks)
	}
	r.Close()
	if len(chunks) != 2 || chunks[1].StartMS != chunks[0].DurationMS-2000 || chunks[1].StartMS+chunks[1].DurationMS != 71000 {
		t.Fatalf("incorrect overlap or tail: %+v", chunks)
	}
}

func TestBatchWaitsForNaturalPauseWithinGraceWindow(t *testing.T) {
	var chunks []ChunkMeta
	r, err := NewRecorder(t.TempDir(), "meeting", 0, func(c ChunkMeta) { chunks = append(chunks, c) }, func(err error) { t.Fatal(err) }, func() string { return "chunk" })
	if err != nil {
		t.Fatal(err)
	}
	if err = r.EnableBatch(); err != nil {
		t.Fatal(err)
	}
	r.detectSpeech = func([]float32) float32 { return 1 }
	r.Write(make([]byte, 64*1000*pcmBytesPerMS))
	if len(chunks) != 0 {
		t.Fatal("speech split before a natural pause")
	}
	r.detectSpeech = func([]float32) float32 { return 0 }
	r.Write(make([]byte, 1000*pcmBytesPerMS))
	if len(chunks) != 1 || chunks[0].DurationMS < 64600 || chunks[0].DurationMS > 64700 {
		t.Fatalf("unexpected pause split: %+v", chunks)
	}
	r.Close()
	if len(chunks) != 2 || chunks[1].StartMS != chunks[0].DurationMS || chunks[1].StartMS+chunks[1].DurationMS != 65000 {
		t.Fatalf("unexpected final tail: %+v", chunks)
	}
}

func TestBatchLookbackMovesAlreadyRecordedTailToNextChunk(t *testing.T) {
	var chunks []ChunkMeta
	r, err := NewRecorder(t.TempDir(), "meeting", 0, func(c ChunkMeta) { chunks = append(chunks, c) }, func(err error) { t.Fatal(err) }, func() string { return "chunk" })
	if err != nil {
		t.Fatal(err)
	}
	if err = r.EnableBatch(); err != nil {
		t.Fatal(err)
	}
	r.detectSpeech = func([]float32) float32 { return 1 }
	r.Write(make([]byte, 57*1000*pcmBytesPerMS))
	r.detectSpeech = func([]float32) float32 { return 0 }
	r.Write(make([]byte, 1000*pcmBytesPerMS))
	r.detectSpeech = func([]float32) float32 { return 1 }
	r.Write(make([]byte, 3*1000*pcmBytesPerMS))
	if len(chunks) != 1 || chunks[0].DurationMS < 57900 || chunks[0].DurationMS > 58050 {
		t.Fatalf("earlier pause not selected: %+v", chunks)
	}
	r.Close()
	if len(chunks) != 2 || chunks[1].StartMS != chunks[0].DurationMS || chunks[1].StartMS+chunks[1].DurationMS != 61000 {
		t.Fatalf("lookback lost recorded tail: %+v", chunks)
	}
}

func TestDiskLimitKeepsLastSealedChunk(t *testing.T) {
	var chunks []ChunkMeta
	var failure error
	r, err := NewRecorder(t.TempDir(), "meeting", 30*32000, func(m ChunkMeta) { chunks = append(chunks, m) }, func(e error) { failure = e }, func() string { return "chunk" })
	if err != nil {
		t.Fatal(err)
	}
	r.Write(make([]byte, 60*32000))
	r.Close()
	if failure == nil || len(chunks) != 1 || chunks[0].DurationMS != 60000 {
		t.Fatalf("limit=%v registered chunks=%d", failure, len(chunks))
	}
}
