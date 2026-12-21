package audio

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

func SpeechChunks(ctx context.Context, cfg config.Config, t model.AudioTrack, dir string) ([]model.AudioChunk, error) {
	chunks := make([]model.AudioChunk, 0)
	err := StreamSpeechChunks(ctx, cfg, t, dir, func(chunk model.AudioChunk) error {
		chunks = append(chunks, chunk)
		return nil
	}, nil)
	if err != nil {
		return nil, err
	}
	return chunks, nil
}

// StreamSpeechChunks emits complete mono 16 kHz WAV
// files in source order, followed by any hybrid rescue clips. Emitted files
// remain valid if a later operation fails.
// Callbacks run synchronously; scanned reports source time, not wall time.
func StreamSpeechChunks(ctx context.Context, cfg config.Config, t model.AudioTrack, dir string, emit func(model.AudioChunk) error, scanned func(time.Duration)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if emit == nil || strings.ContainsAny(t.DiscordHandle, "/\\\x00") {
		return fmt.Errorf("invalid chunk callback or track handle")
	}
	if err := cfg.ValidateAudioPreprocess(); err != nil {
		return err
	}
	hybrid := cfg.VADProvider == "hybrid"
	preprocess := cfg.AudioPreprocess == "highpass-rms"
	cfg, err := primaryVADConfig(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	// ponytail: keep a track-private disk spool rather than a rolling PCM
	// buffer; memory stays bounded even for arbitrarily long speech/padding.
	spool, err := os.CreateTemp(dir, ".pcm-*")
	if err != nil {
		return err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	if preprocess {
		processed, err := preprocessPCM(ctx, cfg, t.Path, spool)
		if err != nil {
			return err
		}
		if processed != spool {
			defer os.Remove(processed.Name())
			defer processed.Close()
			spool = processed
		}
	}
	index := 0
	emitRange := func(r timeRange) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		index++
		path := filepath.Join(dir, fmt.Sprintf("%s-%04d.wav", t.DiscordHandle, index))
		if err := writeChunkWAV(spool, path, r); err != nil {
			return err
		}
		if err := emit(model.AudioChunk{Path: path, Index: index, Start: r.Start, Duration: r.End - r.Start}); err != nil {
			return err
		}
		return ctx.Err()
	}
	// Only interval metadata is retained; adjacent primary cuts share one range.
	var primary []timeRange
	collect := func(r timeRange) error {
		if err := emitRange(r); err != nil {
			return err
		}
		if hybrid {
			if n := len(primary); n > 0 && primary[n-1].End == r.Start {
				primary[n-1].End = r.End
			} else {
				primary = append(primary, r)
			}
		}
		return nil
	}
	var lastScan time.Duration
	progress := func(start, end time.Duration) {
		// Hybrid and preprocessing report completion after all chunks finish.
		scanPos := end
		if hybrid || preprocess {
			scanPos = start
		}
		if scanned != nil && scanPos-lastScan >= 15*time.Second {
			scanned(scanPos)
			lastScan = scanPos
		}
	}
	s, size, process, err := newChunkScan(cfg, collect)
	if err != nil {
		return err
	}
	var pos time.Duration
	scan := func(pcm io.Reader) error {
		var err error
		pos, err = scanPCM(ctx, pcm, size, process, func(prob float64, start, end time.Duration) error {
			progress(start, end)
			return s.frame(prob, start, end)
		})
		return err
	}
	if preprocess {
		info, err := spool.Stat()
		if err != nil {
			return err
		}
		if err := scan(bufio.NewReader(io.NewSectionReader(spool, 0, info.Size()))); err != nil {
			return err
		}
		if int64(pos/sampleDuration)*2 != info.Size() {
			return io.ErrUnexpectedEOF
		}
	} else {
		err = decodePCM(ctx, cfg, t.Path, func(pcm io.Reader) error {
			return scan(io.TeeReader(bufio.NewReader(pcm), spool))
		})
	}
	if err != nil {
		return err
	}
	if !hybrid && !preprocess && scanned != nil {
		scanned(pos)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.finish(pos); err != nil {
		return err
	}
	if hybrid {
		if err := scanRescues(ctx, spool, int64(pos/sampleDuration)*2, cfg.WebRTCMode, [][]timeRange{primary}, func(_ int, r timeRange) error {
			return emitRange(r)
		}); err != nil {
			return err
		}
	}
	if (hybrid || preprocess) && scanned != nil {
		scanned(pos)
	}
	return ctx.Err()
}

// Both preprocessing and final chunking use the same detector and capped cuts.
func newChunkScan(cfg config.Config, emit func(timeRange) error) (*segmenter, int, func([]byte) (float64, error), error) {
	size, process, err := newVAD(cfg)
	if err != nil {
		return nil, 0, nil, err
	}
	s, err := newSegmenter(cfg, emit)
	if err != nil {
		return nil, 0, nil, err
	}
	s.limit = config.LocalASRMaxAudioSeconds * time.Second
	s.frameDuration = time.Duration(size) * sampleDuration
	return s, size, process, nil
}

func writeChunkWAV(pcm io.ReaderAt, path string, r timeRange) error {
	n := int((r.End - r.Start) / sampleDuration * 2)
	// A canonical PCM RIFF header; the bounded clip is read from the spool
	// without changing the decoder's write offset.
	wav := make([]byte, 44+n)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(36+n))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], 16000)
	binary.LittleEndian.PutUint32(wav[28:], 32000)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(n))
	if _, err := pcm.ReadAt(wav[44:], int64(r.Start/sampleDuration)*2); err != nil {
		return err
	}
	return cache.AtomicWrite(path, wav)
}

func SpeechRanges(ctx context.Context, cfg config.Config, t model.AudioTrack) ([]timeRange, error) {
	var ranges []timeRange
	err := decodePCM(ctx, cfg, t.Path, func(pcm io.Reader) error {
		var err error
		ranges, err = DetectPCM(ctx, cfg, bufio.NewReader(pcm))
		return err
	})
	if err != nil {
		return nil, err
	}
	return ranges, nil
}
