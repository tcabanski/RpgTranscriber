package audio

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"time"

	"rpg-transcriber/internal/config"
)

func primaryVADConfig(cfg config.Config) (config.Config, error) {
	if cfg.VADProvider == "hybrid" {
		if cfg.WebRTCMode < 0 || cfg.WebRTCMode > 3 {
			return cfg, fmt.Errorf("WEBRTC_MODE must be between 0 and 3")
		}
		cfg.VADProvider = "silero"
	}
	return cfg, nil
}

const maxReplyDuration = 2500 * time.Millisecond

// scanWebRTCSpans scans the original PCM once, with fixed rescue padding.
func scanWebRTCSpans(ctx context.Context, pcm io.ReaderAt, size int64, mode int, emit func(timeRange) error) error {
	cfg := config.Config{VADProvider: "webrtc", WebRTCMode: mode, VADMinSpeechMS: 100, VADMinSilenceMS: 500, VADSpeechPadMS: 200}
	frameSize, process, err := newVAD(cfg)
	if err != nil {
		return err
	}
	s, err := newSegmenter(cfg, emit)
	if err != nil {
		return err
	}
	pos, err := scanPCM(ctx, io.NewSectionReader(pcm, 0, size), frameSize, process, s.frame)
	if err != nil {
		return err
	}
	if pos != time.Duration(size/2)*sampleDuration {
		return io.ErrUnexpectedEOF
	}
	if err := s.finish(pos); err != nil {
		return err
	}
	return ctx.Err()
}

// Read bounded blocks even for arbitrarily long primary ranges. Optional
// frame mean squares cover complete 20 ms frames, while RMS covers every sample.
func rangeRMS(ctx context.Context, pcm io.ReaderAt, r timeRange, meanSquares []float64) (float64, error) {
	const frameBytes = 640
	buf := make([]byte, 50*frameBytes)
	var total float64
	for pos, end := int64(r.Start/sampleDuration)*2, int64(r.End/sampleDuration)*2; pos < end; {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		b := buf[:min(int64(len(buf)), end-pos)]
		if _, err := pcm.ReadAt(b, pos); err != nil {
			return 0, err
		}
		pos += int64(len(b))
		for len(b) > 0 {
			n := len(b)
			if meanSquares != nil {
				n = min(n, frameBytes)
			}
			var energy int64
			for i := 0; i < n; i += 2 {
				v := int64(int16(binary.LittleEndian.Uint16(b[i:])))
				energy += v * v
			}
			total += float64(energy)
			if meanSquares != nil && n == frameBytes {
				meanSquares[0] = float64(energy) / 320
				meanSquares = meanSquares[1:]
			}
			b = b[n:]
		}
	}
	return math.Sqrt(total / float64((r.End-r.Start)/sampleDuration)), ctx.Err()
}

func percentile(sorted []float64, p float64) float64 {
	i := p * float64(len(sorted)-1)
	lo, hi := int(i), int(math.Ceil(i))
	return sorted[lo] + (i-float64(lo))*(sorted[hi]-sorted[lo])
}

func quietReplyFloor(ctx context.Context, pcm io.ReaderAt, primary []timeRange) (float64, error) {
	if len(primary) < 20 {
		return 260, ctx.Err()
	}
	var levels []float64
	for _, r := range primary {
		rms, err := rangeRMS(ctx, pcm, r, nil)
		if err != nil {
			return 0, err
		}
		if rms > 0 {
			levels = append(levels, 20*math.Log10(rms/32768))
		}
	}
	if len(levels) < 20 {
		return 260, nil
	}
	slices.Sort(levels)
	return min(260, 32768*math.Pow(10, max(-50, percentile(levels, .5)-18)/20)), nil
}

func rescueSpan(ctx context.Context, pcm io.ReaderAt, primary []timeRange, r timeRange, floor float64, emit func(timeRange) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Only primary ranges strictly overlapping the padded WebRTC span matter.
	i := sort.Search(len(primary), func(i int) bool { return primary[i].End > r.Start })
	if r.End-r.Start <= maxReplyDuration {
		if i < len(primary) && primary[i].Start < r.End {
			return nil
		}
		if r.End-r.Start < 400*time.Millisecond {
			floor = 260
		}
		var frames []float64
		if floor < 260 {
			frames = make([]float64, (r.End-r.Start)/(20*time.Millisecond))
		}
		rms, err := rangeRMS(ctx, pcm, r, frames)
		if err != nil || rms < floor {
			return err
		}
		if rms >= 260 {
			return emit(r)
		}
		// Reject isolated impulses that qualify only at the adaptive floor.
		run := 0
		for _, meanSquare := range frames {
			if math.Sqrt(meanSquare) < 0.5*rms {
				run = 0
			} else {
				run++
				if run >= 4 {
					return emit(r)
				}
			}
		}
		return nil
	}
	// Subtract every padded primary range before testing whole remaining pieces.
	for ; i < len(primary) && primary[i].Start < r.End; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.Start < primary[i].Start {
			if err := rescueLongPiece(ctx, pcm, timeRange{r.Start, primary[i].Start}, emit); err != nil {
				return err
			}
		}
		r.Start = max(r.Start, primary[i].End)
	}
	return rescueLongPiece(ctx, pcm, r, emit)
}

func rescueLongPiece(ctx context.Context, pcm io.ReaderAt, r timeRange, emit func(timeRange) error) error {
	duration := r.End - r.Start
	if duration <= maxReplyDuration || duration > 10*time.Second {
		return ctx.Err()
	}
	frames := make([]float64, duration/(20*time.Millisecond))
	rms, err := rangeRMS(ctx, pcm, r, frames)
	if err != nil || rms < 260 {
		return err
	}
	for i, meanSquare := range frames {
		frames[i] = 10 * math.Log10((meanSquare+0.01)/(32768*32768))
	}
	sorted := slices.Clone(frames)
	slices.Sort(sorted)
	p90 := percentile(sorted, .9)
	if p90-percentile(sorted, .5) < 4 {
		return nil
	}
	run := 0
	for _, db := range frames {
		if db < p90-15 {
			run = 0
		} else {
			run++
			if run >= 8 {
				return emit(r)
			}
		}
	}
	return nil
}

// scanRescues shares a single WebRTC detector pass across primary variants.
func scanRescues(ctx context.Context, pcm io.ReaderAt, size int64, mode int, primary [][]timeRange, emit func(int, timeRange) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if size < 0 || size%2 != 0 || size/2 > math.MaxInt64/int64(sampleDuration) {
		return fmt.Errorf("invalid PCM size: %d", size)
	}
	floors := make([]float64, len(primary))
	for i, ranges := range primary {
		var end time.Duration
		for _, r := range ranges {
			if r.Start < end || r.End <= r.Start || r.End%sampleDuration != 0 || r.Start%sampleDuration != 0 || int64(r.End/sampleDuration) > size/2 {
				return fmt.Errorf("invalid primary range: %v", r)
			}
			end = r.End
		}
		floor, err := quietReplyFloor(ctx, pcm, ranges)
		if err != nil {
			return err
		}
		floors[i] = floor
	}
	return scanWebRTCSpans(ctx, pcm, size, mode, func(r timeRange) error {
		for i, ranges := range primary {
			if err := rescueSpan(ctx, pcm, ranges, r, floors[i], func(piece timeRange) error { return emit(i, piece) }); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}

// RescuePCMVariants appends eligible replies to each independent primary
// setting using one WebRTC pass over size bytes of mono 16 kHz S16LE PCM.
// Primary ranges must be in source order and are left unchanged.
func RescuePCMVariants(ctx context.Context, pcm io.ReaderAt, size int64, mode int, primary [][]timeRange) ([][]timeRange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make([][]timeRange, len(primary))
	for i, ranges := range primary {
		results[i] = slices.Clone(ranges)
	}
	if err := scanRescues(ctx, pcm, size, mode, primary, func(i int, r timeRange) error {
		results[i] = append(results[i], r)
		return nil
	}); err != nil {
		return nil, err
	}
	return results, nil
}
