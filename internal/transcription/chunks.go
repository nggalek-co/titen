package transcription

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/zserge/govad"
)

// Recorder writes the local full-meeting recording: bounded WAV
// files rotated every ChunkMaxMS with a short overlap so speech is not
// cut between files. Each finished file gets a checksum and emits a
// ChunkMeta for the caller to persist. The temporary reconnect spool is
// not the archive; this is.
const (
	ChunkMaxMS     = 60 * 60 * 1000 // 60 minutes, under Soniox's 300-minute cap
	chunkOverlapMS = 2_000
	pcmBytesPerMS  = 32 // 16 kHz mono s16le
	chunkWavHeader = 44
)

type ChunkMeta struct {
	ID         string
	MeetingID  string
	Index      int
	StartMS    int64
	DurationMS int64
	Checksum   string
	Path       string
	SizeBytes  int64
}

type Recorder struct {
	dir       string
	meetingID string
	limit     int64
	onChunk   func(ChunkMeta)
	failed    func(error)
	newID     func() string

	file       *os.File
	name       string
	index      int
	startMS    int64
	written    int64  // PCM bytes in the open file
	tail       []byte // trailing audio replayed at the next chunk's start
	total      int64  // bytes on disk for this meeting
	synced     int64
	done       bool
	vad        *govad.VAD
	vadFrame   []float32
	silenceMS  int
	targetMS   func() int
	overlapMS  int
	freshBytes int64
}

// NewRecorder starts a chunk writer in dir for one meeting. onChunk fires
// for every sealed file; failed reports a write or capacity problem once.
func NewRecorder(dir, meetingID string, limitBytes int64, onChunk func(ChunkMeta), failed func(error), newID func() string) (*Recorder, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	r := &Recorder{overlapMS: chunkOverlapMS, dir: dir, meetingID: meetingID, limit: limitBytes, onChunk: onChunk, failed: failed, newID: newID}
	if err := r.open(0); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Recorder) writeHeader() error {
	var header [chunkWavHeader]byte
	copy(header[0:], "RIFF")
	binary.LittleEndian.PutUint32(header[4:], 36+uint32(r.written))
	copy(header[8:], "WAVE")
	copy(header[12:], "fmt ")
	binary.LittleEndian.PutUint32(header[16:], 16)
	binary.LittleEndian.PutUint16(header[20:], 1) // PCM
	binary.LittleEndian.PutUint16(header[22:], 1) // mono
	binary.LittleEndian.PutUint32(header[24:], 16000)
	binary.LittleEndian.PutUint32(header[28:], 16000*2)
	binary.LittleEndian.PutUint16(header[32:], 2)
	binary.LittleEndian.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	binary.LittleEndian.PutUint32(header[40:], uint32(r.written))
	_, err := r.file.WriteAt(header[:], 0)
	return err
}

func (r *Recorder) open(startMS int64) error {
	r.index++
	name := fmt.Sprintf("%s-%03d.wav", r.meetingID, r.index)
	path := filepath.Join(r.dir, name)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	r.file, r.name, r.startMS, r.written = file, path, startMS, 0
	r.synced = 0
	r.freshBytes = 0
	if _, err = r.file.Write(make([]byte, chunkWavHeader)); err != nil {
		return err
	}
	// Overlap: the previous chunk's tail opens this one so no speech is
	// lost at the boundary. It is duplicated audio, deduplicated later by
	// the merge on absolute offsets.
	if startMS > 0 && len(r.tail) > 0 {
		if _, err = r.file.Write(r.tail); err != nil {
			return err
		}
		r.written = int64(len(r.tail))
	}
	if err := r.writeHeader(); err != nil {
		return err
	}
	if r.vad != nil {
		return r.checkpointStart()
	}
	return nil
}

func (r *Recorder) checkpointStart() error {
	return os.WriteFile(r.name+".start", []byte(strconv.FormatInt(r.startMS, 10)), 0600)
}

func (r *Recorder) fail(err error) {
	if r.failed != nil {
		r.failed(err)
	}
	r.done = true
}

// Write appends one PCM buffer. The audio path calls it per pipeline
// chunk; files stay small and writes are sequential.
// EnableMicroBatch uses Silero VAD with the original 16 kHz PCM; target can
// change while recording in response to queued uploads.
func (r *Recorder) EnableMicroBatch(target func() int) error {
	detector, err := govad.New()
	if err != nil {
		return err
	}
	r.vad = detector
	r.targetMS = target
	r.overlapMS = 1000
	return r.checkpointStart()
}

func (r *Recorder) Write(pcm []byte) {
	if r.done || len(pcm) == 0 {
		return
	}
	if r.vad != nil {
		r.writeMicroBatch(pcm)
		return
	}
	maxBytes := int64(ChunkMaxMS * pcmBytesPerMS)
	if r.written+int64(len(pcm)) > maxBytes {
		// Seal at the boundary, then continue into the next file.
		cut := maxBytes - r.written
		r.append(pcm[:cut])
		r.rotate()
		r.Write(pcm[cut:])
		return
	}
	r.append(pcm)
}

func (r *Recorder) writeMicroBatch(pcm []byte) {
	for len(pcm) > 0 && !r.done {
		n := min(len(pcm), (govad.SamplesPerFrame-len(r.vadFrame))*2)
		for i := 0; i+1 < n; i += 2 {
			r.vadFrame = append(r.vadFrame, float32(int16(binary.LittleEndian.Uint16(pcm[i:])))/32768)
		}
		r.append(pcm[:n])
		pcm = pcm[n:]
		if len(r.vadFrame) != govad.SamplesPerFrame {
			continue
		}
		if r.vad.Process(r.vadFrame) < 0.5 {
			r.silenceMS += 32
		} else {
			r.silenceMS = 0
		}
		r.vadFrame = r.vadFrame[:0]
		elapsed := r.freshBytes / pcmBytesPerMS
		target := int64(max(10000, min(60000, r.targetMS())))
		if elapsed >= target && (r.silenceMS >= 640 || elapsed >= max(30000, target)) {
			// Preserve extra context only when we have to split continuous speech.
			if r.silenceMS >= 640 {
				r.overlapMS = 0
			} else {
				r.overlapMS = 1000
			}
			r.rotate()
		}
	}
}

func (r *Recorder) append(pcm []byte) {
	if _, err := r.file.Write(pcm); err != nil {
		r.fail(fmt.Errorf("audio chunk write failed: %w", err))
		return
	}
	r.written += int64(len(pcm))
	r.freshBytes += int64(len(pcm))
	if r.written-r.synced >= 16000*2 {
		if err := r.writeHeader(); err != nil {
			r.fail(fmt.Errorf("audio header checkpoint failed: %w", err))
			return
		}
		if err := r.file.Sync(); err != nil {
			r.fail(fmt.Errorf("audio sync failed: %w", err))
			return
		}
		r.synced = r.written
	}
}

func (r *Recorder) rotate() {
	overlap := int64(r.overlapMS * pcmBytesPerMS)
	if overlap > 0 && r.written > overlap {
		r.tail = make([]byte, overlap)
		_, _ = r.file.ReadAt(r.tail, chunkWavHeader+r.written-overlap)
	} else {
		r.tail = nil
	}
	next := r.startMS + (r.written-int64(len(r.tail)))/pcmBytesPerMS
	r.seal()
	r.file = nil
	if r.done {
		return
	}
	if err := r.open(next); err != nil {
		r.fail(fmt.Errorf("audio chunk rotation failed: %w", err))
	}
}

func (r *Recorder) seal() {
	if err := r.writeHeader(); err != nil {
		r.fail(err)
	}
	if err := r.file.Sync(); err != nil {
		r.fail(err)
	}
	_ = r.file.Close()
	data, err := os.ReadFile(r.name)
	if err != nil {
		r.fail(fmt.Errorf("audio chunk checksum failed: %w", err))
		return
	}
	sum := sha256.Sum256(data)
	r.total += int64(len(data))
	if r.limit > 0 && r.total > r.limit {
		r.fail(fmt.Errorf("audio recording reached its %d MiB disk limit; stop and start a new meeting", r.limit>>20))
		return
	}
	r.onChunk(ChunkMeta{
		ID:         r.newID(),
		MeetingID:  r.meetingID,
		Index:      r.index - 1,
		StartMS:    r.startMS,
		DurationMS: r.written / pcmBytesPerMS,
		Checksum:   hex.EncodeToString(sum[:]),
		Path:       r.name,
		SizeBytes:  int64(len(data)),
	})
}

// Close seals the open chunk. The last file may be short — that is fine.
func (r *Recorder) Close() {
	if r.done && r.file == nil {
		return
	}
	r.done = true
	if r.file != nil {
		if r.freshBytes == 0 {
			_ = r.file.Close()
			_ = os.Remove(r.name)
			_ = os.Remove(r.name + ".start")
		} else {
			r.seal()
		}
		r.file = nil
	}
}

// WavHeader renders a 44-byte header for tests and readers.
func WavHeader(pcmBytes uint32) [chunkWavHeader]byte {
	var header [chunkWavHeader]byte
	copy(header[0:], "RIFF")
	binary.LittleEndian.PutUint32(header[4:], 36+pcmBytes)
	copy(header[8:], "WAVE")
	copy(header[12:], "fmt ")
	binary.LittleEndian.PutUint32(header[16:], 16)
	binary.LittleEndian.PutUint16(header[20:], 1)
	binary.LittleEndian.PutUint16(header[22:], 1)
	binary.LittleEndian.PutUint32(header[24:], 16000)
	binary.LittleEndian.PutUint32(header[28:], 32000)
	binary.LittleEndian.PutUint16(header[32:], 2)
	binary.LittleEndian.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	binary.LittleEndian.PutUint32(header[40:], pcmBytes)
	return header
}
