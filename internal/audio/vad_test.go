package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

// Synthetic voiced vowel with pitch variation and formants; no recorded speech.
func voicedPCM(samples int) []byte {
	pcm := make([]byte, samples*2)
	var phase float64
	for i := 0; i < samples; i++ {
		t := float64(i) / 16000
		pitch := 125 + 25*math.Sin(2*math.Pi*3*t)
		phase += 2 * math.Pi * pitch / 16000
		var value float64
		for h := 1; h <= 30; h++ {
			f := float64(h) * pitch
			weight := 0.7*math.Exp(-math.Pow((f-700)/100, 2)) + 0.4*math.Exp(-math.Pow((f-1200)/160, 2)) + 0.1*math.Exp(-math.Pow((f-2500)/200, 2))
			value += weight * math.Sin(float64(h)*phase)
		}
		value *= 7000 * (0.6 + 0.4*math.Sin(2*math.Pi*4*t))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(value)))
	}
	return pcm
}

func TestNativeVAD(t *testing.T) {
	pcm := append(make([]byte, 32000), voicedPCM(32000)...)
	pcm = append(pcm, make([]byte, 32000+14)...)
	for _, provider := range []string{"silero", "webrtc"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{VADProvider: provider, WebRTCMode: 2, SileroVADThreshold: 0.5, VADMinSilenceMS: 200, VADMinSpeechMS: 100}
			if err := CheckSileroVAD(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
			got, err := DetectPCM(context.Background(), cfg, bytes.NewReader(pcm))
			if err != nil || len(got) == 0 {
				t.Fatalf("voiced spans=%v err=%v", got, err)
			}
			for _, r := range got {
				if r.Start < 900*time.Millisecond || r.End > 3500*time.Millisecond || r.End <= r.Start {
					t.Fatalf("unexpected span %v", r)
				}
			}
			again, err := DetectPCM(context.Background(), cfg, bytes.NewReader(pcm))
			if err != nil || !reflect.DeepEqual(got, again) {
				t.Fatalf("state leaked: %v %v %v", got, again, err)
			}
			silent, err := DetectPCM(context.Background(), cfg, bytes.NewReader(make([]byte, 32000+14)))
			if err != nil || len(silent) != 0 {
				t.Fatalf("silence: %v %v", silent, err)
			}
		})
	}
}

func TestSegmentationBoundaries(t *testing.T) {
	// 20ms frames: mid-band values cannot start speech, but do not end it.
	// Short speech is discarded before padding; recovered silence is bridged.
	cfg := config.Config{VADMinSilenceMS: 40, VADMinSpeechMS: 40, VADSpeechPadMS: 10}
	probs := []float64{.4, .9, .1, .1, .9, .4, .1, .9, .1, .1, .9, .9, .9}
	pcm := make([]byte, 12*640+14)
	got, err := segmentPCM(context.Background(), bytes.NewReader(pcm), 320, func(frame []byte) (float64, error) {
		p := probs[0]
		probs = probs[1:]
		return p, nil
	}, .5, .35, cfg)
	want := []timeRange{{70 * time.Millisecond, 170 * time.Millisecond}, {190 * time.Millisecond, 240*time.Millisecond + 7*sampleDuration}}
	if err != nil || !reflect.DeepEqual(got, want) || len(probs) != 0 {
		t.Fatalf("got %v want %v err %v", got, want, err)
	}
}

func TestPCMFailures(t *testing.T) {
	for _, provider := range []string{"silero", "webrtc"} {
		cfg := config.Config{VADProvider: provider, WebRTCMode: 2, SileroVADThreshold: .5}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := DetectPCM(ctx, cfg, bytes.NewReader(nil)); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s canceled: %v", provider, err)
		}
		if _, err := DetectPCM(context.Background(), cfg, bytes.NewReader([]byte{1})); err == nil {
			t.Fatalf("%s accepted incomplete sample", provider)
		}
		if _, err := DetectPCM(context.Background(), cfg, errorPCM{}); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("%s read: %v", provider, err)
		}
	}
}

type errorPCM struct{}

func (errorPCM) Read([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestNativeFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "track.wav")
	// Stereo/48k source exercises native detector resampling.
	cmd := exec.Command(ffmpeg, "-v", "error", "-f", "s16le", "-ar", "16000", "-ac", "1", "-i", "-", "-ar", "48000", "-ac", "2", path)
	pcm := voicedPCM(32000 + 7)
	cmd.Stdin = bytes.NewReader(pcm)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	for _, provider := range []string{"silero", "webrtc"} {
		cfg := config.Config{VADProvider: provider, WebRTCMode: 2, SileroVADThreshold: .5, VADMinSpeechMS: 100, VADSpeechPadMS: 200, FFmpegPath: ffmpeg}
		ranges, err := SpeechRanges(context.Background(), cfg, model.AudioTrack{Path: path, Duration: time.Second})
		if err != nil || len(ranges) == 0 || ranges[len(ranges)-1].End != time.Duration(len(pcm)/2)*sampleDuration {
			t.Fatalf("%s ranges=%v err=%v", provider, ranges, err)
		}
		if _, err := SpeechRanges(context.Background(), cfg, model.AudioTrack{Path: filepath.Join(dir, "missing")}); err == nil {
			t.Fatal("accepted failed decoder")
		}
	}
}

func TestNativeDecodeCancellation(t *testing.T) {
	// A decoder blocked before its first sample must be killed by cancellation.
	path := filepath.Join(t.TempDir(), "decoder")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"silero", "webrtc"} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := SpeechRanges(ctx, config.Config{VADProvider: provider, FFmpegPath: path}, model.AudioTrack{})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s decode cancellation: %v", provider, err)
		}
	}
}
