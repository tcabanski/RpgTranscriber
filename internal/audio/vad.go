package audio

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	webrtc "github.com/rolandhe/go-vad"
	"github.com/zserge/govad"

	"rpg-transcriber/internal/config"
)

const sampleDuration = time.Second / 16000

// Each detector owns its recurrent state and frame buffers for one track.
func newVAD(cfg config.Config) (int, func([]byte) (float64, error), error) {
	switch cfg.VADProvider {
	case "", "silero":
		if math.IsNaN(cfg.SileroVADThreshold) || cfg.SileroVADThreshold < 0 || cfg.SileroVADThreshold > 1 {
			return 0, nil, fmt.Errorf("SILERO_VAD_THRESHOLD must be between 0 and 1")
		}
		v, err := govad.New()
		if err != nil {
			return 0, nil, err
		}
		samples := make([]float32, govad.SamplesPerFrame)
		return len(samples), func(frame []byte) (float64, error) {
			for i := range samples {
				samples[i] = float32(int16(binary.LittleEndian.Uint16(frame[2*i:]))) / 32768
			}
			return float64(v.Process(samples)), nil
		}, nil
	case "webrtc":
		v := webrtc.New()
		if err := v.SetMode(webrtc.Mode(cfg.WebRTCMode)); err != nil {
			return 0, nil, err
		}
		if err := v.SetSampleRate(webrtc.SampleRate16k); err != nil {
			return 0, nil, err
		}
		samples := make([]int16, 320) // 20 ms at 16 kHz
		return len(samples), func(frame []byte) (float64, error) {
			for i := range samples {
				samples[i] = int16(binary.LittleEndian.Uint16(frame[2*i:]))
			}
			r, err := v.Process(samples)
			return float64(r), err
		}, nil
	default:
		return 0, nil, fmt.Errorf("native VAD provider must be silero or webrtc")
	}
}

// CheckSileroVAD retains the diagnose API and checks the selected native detector.
func CheckSileroVAD(ctx context.Context, cfg config.Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, err := primaryVADConfig(cfg)
	if err != nil {
		return err
	}
	_, _, err = newVAD(cfg)
	return err
}

// DetectPCM segments mono 16 kHz signed little-endian PCM. Set padding to zero
// for raw detected spans. Cancellation is checked between frames; the caller
// must arrange for a blocking reader to unblock on cancellation.
func DetectPCM(ctx context.Context, cfg config.Config, pcm io.Reader) ([]timeRange, error) {
	ranges, err := DetectPCMVariants(ctx, pcm, []config.Config{cfg})
	if err != nil {
		return nil, err
	}
	return ranges[0], nil
}

// DetectPCMVariants uses one recurrent detector pass for multiple segmentation
// settings. All variants must use the same detector provider and mode.
func DetectPCMVariants(ctx context.Context, pcm io.Reader, configs []config.Config) ([][]timeRange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(configs) == 0 {
		return nil, fmt.Errorf("at least one VAD setting is required")
	}
	primary, err := primaryVADConfig(configs[0])
	if err != nil {
		return nil, err
	}
	hybrid := configs[0].VADProvider == "hybrid"
	results := make([][]timeRange, len(configs))
	segments := make([]*segmenter, len(configs))
	for i, cfg := range configs {
		if cfg.VADProvider != configs[0].VADProvider || cfg.WebRTCMode != configs[0].WebRTCMode {
			return nil, fmt.Errorf("VAD variants must use the same detector")
		}
		cfg.VADProvider = primary.VADProvider
		s, err := newSegmenter(cfg, func(r timeRange) error {
			results[i] = append(results[i], r)
			return nil
		})
		if err != nil {
			return nil, err
		}
		segments[i] = s
	}
	size, process, err := newVAD(primary)
	if err != nil {
		return nil, err
	}
	var spool *os.File
	if hybrid {
		spool, err = os.CreateTemp("", ".vad-pcm-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(spool.Name())
		defer spool.Close()
		pcm = io.TeeReader(pcm, spool)
	}
	pos, err := scanPCM(ctx, pcm, size, process, func(prob float64, start, end time.Duration) error {
		for _, s := range segments {
			if err := s.frame(prob, start, end); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, s := range segments {
		if err := s.finish(pos); err != nil {
			return nil, err
		}
	}
	if hybrid {
		return RescuePCMVariants(ctx, spool, int64(pos/sampleDuration)*2, primary.WebRTCMode, results)
	}
	return results, ctx.Err()
}

func scanPCM(ctx context.Context, pcm io.Reader, size int, process func([]byte) (float64, error), frameReady func(float64, time.Duration, time.Duration) error) (time.Duration, error) {
	frame := make([]byte, size*2)
	var pos time.Duration
	for {
		if err := ctx.Err(); err != nil {
			return pos, err
		}
		n, err := io.ReadFull(pcm, frame)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return pos, err
		}
		if n%2 != 0 {
			return pos, fmt.Errorf("PCM ends with an incomplete sample")
		}
		if n == 0 {
			break
		}
		clear(frame[n:]) // Pad only inference, never extend timestamps.
		prob, detectErr := process(frame)
		if detectErr != nil {
			return pos, detectErr
		}
		end := pos + time.Duration(n/2)*sampleDuration
		if err := frameReady(prob, pos, end); err != nil {
			return pos, err
		}
		pos = end
		if err != nil {
			break
		}
	}
	return pos, ctx.Err()
}
