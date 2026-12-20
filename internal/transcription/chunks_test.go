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
	if err = r.EnableMicroBatch(func() int { return 10000 }); err != nil {
		t.Fatal(err)
	}
	r.Write(make([]byte, 11*1000*pcmBytesPerMS))
	if len(chunks) != 1 || chunks[0].DurationMS < 10000 || chunks[0].DurationMS > 10100 {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	r.Close()
	if len(chunks) != 2 || chunks[1].StartMS != chunks[0].DurationMS || chunks[1].StartMS+chunks[1].DurationMS != 11000 {
		t.Fatalf("audio timeline has a gap or overlap: %+v", chunks)
	}
}
