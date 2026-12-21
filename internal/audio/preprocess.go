package audio

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"rpg-transcriber/internal/config"
)

// preprocessPCM leaves the filtered PCM in spool and returns the PCM to scan.
// When gain is applied, ownership of the second spool passes to the caller.
func preprocessPCM(ctx context.Context, cfg config.Config, path string, spool *os.File) (*os.File, error) {
	var ranges []timeRange
	s, size, process, err := newChunkScan(cfg, func(r timeRange) error {
		if r.End-r.Start >= 1500*time.Millisecond {
			ranges = append(ranges, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var pos time.Duration
	if err := decodePCM(ctx, cfg, path, func(pcm io.Reader) error {
		var err error
		pos, err = scanPCM(ctx, bufio.NewReader(pcm), size, process, s.frame)
		return err
	}); err != nil {
		return nil, err
	}
	if err := s.finish(pos); err != nil {
		return nil, err
	}
	expected := int64(pos/sampleDuration) * 2
	copyPCM := func(dst *os.File) func(io.Reader) error {
		return func(pcm io.Reader) error {
			n, err := io.Copy(dst, io.LimitReader(pcm, expected+1))
			if err != nil {
				return err
			}
			if n != expected {
				return fmt.Errorf("preprocessing PCM length %d, expected %d", n, expected)
			}
			return nil
		}
	}
	if err := decodeFilteredPCM(ctx, cfg, path, nil, "highpass=f=80", copyPCM(spool)); err != nil {
		return nil, err
	}
	gain, err := preprocessGain(ctx, spool, ranges)
	if err != nil {
		return nil, err
	}
	if gain == 0 {
		return spool, nil
	}
	boosted, err := os.CreateTemp(filepath.Dir(spool.Name()), ".pcm-*")
	if err != nil {
		return nil, err
	}
	filter := fmt.Sprintf("volume=%.17gdB:precision=double,alimiter=limit=0.891250938:level=0:latency=1", gain)
	if err := decodeFilteredPCM(ctx, cfg, spool.Name(), []string{"-f", "s16le", "-ac", "1", "-ar", "16000"}, filter, copyPCM(boosted)); err != nil {
		boosted.Close()
		os.Remove(boosted.Name())
		return nil, err
	}
	return boosted, nil
}

func preprocessGain(ctx context.Context, pcm io.ReaderAt, ranges []timeRange) (float64, error) {
	var levels []float64
	buf := make([]byte, 32*1024)
	for _, r := range ranges {
		if r.End-r.Start < 1500*time.Millisecond {
			continue
		}
		n := int64((r.End-r.Start)/sampleDuration) * 2
		window := io.NewSectionReader(pcm, int64(r.Start/sampleDuration)*2, n)
		var sum float64
		for left := n; left > 0; {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			length := min(left, int64(len(buf)))
			if _, err := io.ReadFull(window, buf[:length]); err != nil {
				return 0, err
			}
			for i := int64(0); i < length; i += 2 {
				x := float64(int16(binary.LittleEndian.Uint16(buf[i:])))
				sum += x * x
			}
			left -= length
		}
		if sum > 0 {
			levels = append(levels, 10*math.Log10(sum/float64(n/2)/(32768.0*32768.0)))
		}
	}
	if len(levels) == 0 {
		return 0, ctx.Err()
	}
	sort.Float64s(levels)
	median := (levels[(len(levels)-1)/2] + levels[len(levels)/2]) / 2
	return min(12, max(0, -16-median)), ctx.Err()
}
