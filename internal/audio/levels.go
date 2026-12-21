package audio

import (
	"encoding/binary"
	"io"
	"math"
	"os"
	"sort"

	"rpg-transcriber/internal/model"
)

// MeasureChunkLevels returns a track-local copy, ready to share read-only with workers.
func MeasureChunkLevels(chunks []model.AudioChunk) []model.AudioChunk {
	chunks = append([]model.AudioChunk(nil), chunks...)
	var levels []float64
	for i := range chunks {
		level := wavLevel(chunks[i].Path)
		chunks[i].Level = level
		if level != nil && level.DBFS != nil {
			levels = append(levels, *level.DBFS)
		}
	}
	var reference *float64
	if len(levels) >= 5 {
		sort.Float64s(levels)
		median := (levels[(len(levels)-1)/2] + levels[len(levels)/2]) / 2
		reference = &median
	}
	for _, ch := range chunks {
		if l := ch.Level; l != nil {
			l.ReferenceDBFS = reference
			if l.Silent || reference != nil {
				quiet := l.Silent || *reference-*l.DBFS >= 18
				l.Quiet = &quiet
			}
		}
	}
	return chunks
}

// Read mono PCM16 RIFF, skipping metadata and its word padding. Malformed or
// unsupported files provide no evidence, including partial sample data.
func wavLevel(path string) *model.AudioLevel {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	var header [12]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" {
		return nil
	}
	le := binary.LittleEndian
	end := int64(le.Uint32(header[4:8])) + 8
	if end < 12 || end != info.Size() {
		return nil
	}
	var haveFormat, haveData bool
	var sum float64
	var samples int64
	var buf [8192]byte
	for pos := int64(12); pos < end; {
		if end-pos < 8 {
			return nil
		}
		if _, err := io.ReadFull(f, header[:8]); err != nil {
			return nil
		}
		size := int64(le.Uint32(header[4:8]))
		padded := size + size%2
		pos += 8
		if padded > end-pos {
			return nil
		}
		switch string(header[:4]) {
		case "fmt ":
			if haveFormat || size < 16 {
				return nil
			}
			if _, err := io.ReadFull(f, buf[:16]); err != nil {
				return nil
			}
			rate := le.Uint32(buf[4:8])
			if le.Uint16(buf[:2]) != 1 || le.Uint16(buf[2:4]) != 1 || rate == 0 || uint64(le.Uint32(buf[8:12])) != 2*uint64(rate) || le.Uint16(buf[12:14]) != 2 || le.Uint16(buf[14:16]) != 16 {
				return nil
			}
			haveFormat = true
		case "data":
			if !haveFormat || haveData || size == 0 || size%2 != 0 {
				return nil
			}
			haveData = true
			samples = size / 2
			for left := size; left > 0; {
				n := min(left, int64(len(buf)))
				if _, err := io.ReadFull(f, buf[:n]); err != nil {
					return nil
				}
				for i := int64(0); i < n; i += 2 {
					x := float64(int16(le.Uint16(buf[i : i+2])))
					sum += x * x
				}
				left -= n
			}
		}
		pos += padded
		if _, err := f.Seek(pos, io.SeekStart); err != nil {
			return nil
		}
	}
	if !haveData {
		return nil
	}
	if sum == 0 {
		return &model.AudioLevel{Silent: true}
	}
	dbfs := 10 * math.Log10(sum/float64(samples)/(32768.0*32768.0))
	return &model.AudioLevel{DBFS: &dbfs}
}
