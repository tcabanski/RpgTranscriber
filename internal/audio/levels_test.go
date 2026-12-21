package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"rpg-transcriber/internal/model"
)

func testPCM(t *testing.T, sample int16) []byte {
	t.Helper()
	var body bytes.Buffer
	write := func(v any) {
		if err := binary.Write(&body, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	body.WriteString("WAVEfmt ")
	write(uint32(16))
	write(uint16(1))
	write(uint16(1))
	write(uint32(16000))
	write(uint32(32000))
	write(uint16(2))
	write(uint16(16))
	body.WriteString("LIST")
	write(uint32(3))
	body.Write([]byte{1, 2, 3, 0})
	body.WriteString("data")
	write(uint32(8))
	for _, s := range []int16{sample, -sample, sample, -sample} {
		write(s)
	}
	return append(append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(body.Len()))...), body.Bytes()...)
}

func TestMeasureChunkLevels(t *testing.T) {
	dir := t.TempDir()
	chunks := func(samples ...int16) []model.AudioChunk {
		var result []model.AudioChunk
		for i, s := range samples {
			f, err := os.CreateTemp(dir, "*.wav")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(testPCM(t, s)); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			result = append(result, model.AudioChunk{Path: f.Name(), Index: i + 1})
		}
		return result
	}
	loud := chunks(8192, 8192, 8192, 8192, 8192, 1024, 0)
	quiet := chunks(1024, 1024, 1024, 1024, 1024)
	insufficient := chunks(8192, 8192, 1024, 0)
	broken := testPCM(t, 8192)
	malformed := filepath.Join(dir, "bad.wav")
	if err := os.WriteFile(malformed, broken[:len(broken)-1], 0600); err != nil {
		t.Fatal(err)
	}
	loud = append(loud, model.AudioChunk{Path: malformed})
	loud = MeasureChunkLevels(loud)
	quiet = MeasureChunkLevels(quiet)
	insufficient = MeasureChunkLevels(insufficient)
	if l := loud[0].Level; l == nil || l.DBFS == nil || math.Abs(*l.DBFS+12.0412) > 0.001 || l.Quiet == nil || *l.Quiet {
		t.Fatalf("loud: %+v", l)
	}
	for _, l := range []*model.AudioLevel{loud[5].Level, loud[6].Level} {
		if l == nil || l.Quiet == nil || !*l.Quiet {
			t.Fatalf("quiet: %+v", l)
		}
	}
	if !loud[6].Level.Silent || loud[6].Level.DBFS != nil || loud[7].Level != nil {
		t.Fatal("silence/truncation mishandled")
	}
	if l := quiet[0].Level; l == nil || l.Quiet == nil || *l.Quiet || l.ReferenceDBFS == nil || math.Abs(*l.ReferenceDBFS+30.103) > 0.001 {
		t.Fatalf("quiet speaker: %+v", l)
	}
	if l := insufficient[2].Level; l == nil || l.DBFS == nil || l.ReferenceDBFS != nil || l.Quiet != nil {
		t.Fatalf("insufficient reference: %+v", l)
	}
	if l := insufficient[3].Level; l == nil || l.Quiet == nil || !*l.Quiet {
		t.Fatalf("silence without baseline: %+v", l)
	}
}

func TestWAVLevelRejectsMalformedInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"not RIFF", func(b []byte) []byte { b[0] = 'X'; return b }},
		{"stereo", func(b []byte) []byte { b[22] = 2; return b }},
		{"not PCM16", func(b []byte) []byte { b[34] = 8; return b }},
		{"odd data", func(b []byte) []byte { b[52] = 7; return b }},
		{"oversized metadata", func(b []byte) []byte { binary.LittleEndian.PutUint32(b[40:], 0xffffffff); return b }},
		{"truncated header", func(b []byte) []byte { return b[:11] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bad.wav")
			if err := os.WriteFile(path, tc.mutate(testPCM(t, 8192)), 0600); err != nil {
				t.Fatal(err)
			}
			if got := wavLevel(path); got != nil {
				t.Fatalf("malformed measurement: %+v", got)
			}
		})
	}
}
