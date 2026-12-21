package audio

import (
	"context"
	"fmt"
	"io"
	"math"
	"time"

	"rpg-transcriber/internal/config"
)

type timeRange struct {
	Start time.Duration
	End   time.Duration
}

// segmenter retains only the active speech and the padded range that might
// still merge with future speech. A confirmed prefix can be cut at the ASR cap
// even while speech continues.
type segmenter struct {
	high, low             float64
	minSilence, minSpeech time.Duration
	pad                   time.Duration
	start, silence        time.Duration
	accepted              bool
	pending               timeRange
	hasPending            bool
	limit, frameDuration  time.Duration
	emit                  func(timeRange) error
}

func newSegmenter(cfg config.Config, emit func(timeRange) error) (*segmenter, error) {
	for _, ms := range []int{cfg.VADMinSilenceMS, cfg.VADMinSpeechMS, cfg.VADSpeechPadMS} {
		if ms < 0 || int64(ms) > math.MaxInt64/int64(time.Millisecond) {
			return nil, fmt.Errorf("VAD durations must be nonnegative and within duration range")
		}
	}
	high, low := cfg.SileroVADThreshold, max(0.01, cfg.SileroVADThreshold-0.15)
	if cfg.VADProvider == "webrtc" {
		high, low = 1, 0.5
	} else if math.IsNaN(high) || high < 0 || high > 1 {
		return nil, fmt.Errorf("SILERO_VAD_THRESHOLD must be between 0 and 1")
	}
	return &segmenter{
		high: high, low: low, start: -1, silence: -1,
		minSilence: time.Duration(cfg.VADMinSilenceMS) * time.Millisecond,
		minSpeech:  time.Duration(cfg.VADMinSpeechMS) * time.Millisecond,
		pad:        time.Duration(cfg.VADSpeechPadMS) * time.Millisecond, emit: emit,
	}, nil
}

func (s *segmenter) frame(prob float64, pos, end time.Duration) error {
	if prob >= s.high {
		if s.start < 0 {
			s.start = pos
		}
		s.silence = -1
	} else if s.start >= 0 && prob < s.low && s.silence < 0 {
		s.silence = pos
	}
	if s.start >= 0 {
		// Until low-confidence silence recovers, speech might end at its start.
		confirmed := end
		if s.silence >= 0 {
			confirmed = s.silence
		}
		if err := s.extend(confirmed); err != nil {
			return err
		}
		if prob < s.low && prob < s.high && s.silence >= 0 && end-s.silence >= s.minSilence {
			s.start, s.silence, s.accepted = -1, -1, false
		}
	}
	if !s.hasPending {
		return nil
	}
	// No future padded range can touch the pending range once its earliest
	// possible start is strictly beyond the pending end.
	earliest := end
	if s.start >= 0 {
		earliest = s.start
	}
	if !s.accepted && earliest-min(s.pad, earliest) > s.pending.End {
		return s.flush()
	}
	return s.cut(end)
}

func (s *segmenter) extend(end time.Duration) error {
	if end <= s.start || end-s.start < s.minSpeech {
		return nil
	}
	paddedEnd := end + min(s.pad, math.MaxInt64-end)
	if !s.accepted {
		start := s.start - min(s.pad, s.start)
		if s.hasPending && start > s.pending.End {
			if err := s.flush(); err != nil {
				return err
			}
		}
		if !s.hasPending {
			s.pending = timeRange{Start: start, End: paddedEnd}
			s.hasPending = true
		}
		s.accepted = true
	}
	s.pending.End = max(s.pending.End, paddedEnd)
	return nil
}

func (s *segmenter) cut(pos time.Duration) error {
	for s.limit > 0 && min(pos, s.pending.End)-s.pending.Start >= s.limit {
		end := s.pending.Start + s.limit
		end -= end % s.frameDuration // Internal cuts on detector frame boundaries.
		if err := s.emit(timeRange{s.pending.Start, end}); err != nil {
			return err
		}
		s.pending.Start = end
	}
	return nil
}

func (s *segmenter) flush() error {
	if err := s.cut(s.pending.End); err != nil {
		return err
	}
	s.hasPending = false
	if s.pending.Start < s.pending.End {
		return s.emit(s.pending)
	}
	return nil
}

func (s *segmenter) finish(pos time.Duration) error {
	if s.start >= 0 {
		if err := s.extend(pos); err != nil {
			return err
		}
	}
	if s.hasPending {
		s.pending.End = min(s.pending.End, pos)
		return s.flush()
	}
	return nil
}

// segmentPCM also permits injecting scalar probabilities in boundary tests.
func segmentPCM(ctx context.Context, pcm io.Reader, size int, process func([]byte) (float64, error), high, low float64, cfg config.Config) ([]timeRange, error) {
	var ranges []timeRange
	s, err := newSegmenter(cfg, func(r timeRange) error {
		ranges = append(ranges, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.high, s.low = high, low
	pos, err := scanPCM(ctx, pcm, size, process, s.frame)
	if err != nil {
		return nil, err
	}
	if err := s.finish(pos); err != nil {
		return nil, err
	}
	return ranges, nil
}
