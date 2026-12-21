package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

func TestPreprocessGain(t *testing.T) {
	const second = 32000
	pcm := make([]byte, 10*second)
	for i, amplitude := range []int16{0, 0, 4096, 4096, 1024, 1024, 32767, 32767, 32767, 32767} {
		for j := i * second; j < (i+1)*second; j += 2 {
			binary.LittleEndian.PutUint16(pcm[j:], uint16(amplitude))
		}
	}
	span := func(a, b int) timeRange {
		return timeRange{time.Duration(a) * time.Second, time.Duration(b) * time.Second}
	}
	for _, tc := range []struct {
		name   string
		ranges []timeRange
		want   float64
	}{
		{"none", nil, 0}, {"silent", []timeRange{span(0, 2)}, 0},
		{"short", []timeRange{span(4, 5)}, 0}, {"loud", []timeRange{span(6, 8)}, 0},
		{"clamped", []timeRange{span(4, 6)}, 12},
		{"even in dB", []timeRange{span(0, 2), span(2, 4), span(4, 6)}, -16 + 20*math.Log10(16)},
		{"odd", []timeRange{span(2, 4), span(4, 6), span(6, 8)}, -16 + 20*math.Log10(8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := preprocessGain(context.Background(), bytes.NewReader(pcm), tc.ranges)
			if err != nil || math.Abs(got-tc.want) > 1e-10 {
				t.Fatalf("gain %v want %v: %v", got, tc.want, err)
			}
		})
	}
	if _, err := preprocessGain(context.Background(), bytes.NewReader(pcm), []timeRange{span(9, 11)}); err == nil {
		t.Fatal("accepted truncated PCM")
	}
}

func TestHighpassRMSStream(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ctx := context.Background()
	root := t.TempDir()
	track := model.AudioTrack{Path: filepath.Join(root, "synthetic.flac"), DiscordHandle: "speaker"}
	pcm := append(make([]byte, 32000), voicedPCM(64000)...)
	pcm = append(pcm, make([]byte, 32000+14)...)
	// Include DC and use a different source rate to exercise filter ordering.
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(binary.LittleEndian.Uint16(pcm[i:]))/2+2000))
	}
	run := func(input []byte, args ...string) []byte {
		t.Helper()
		cmd := exec.Command(ffmpeg, append([]string{"-nostdin", "-v", "error", "-xerror"}, args...)...)
		cmd.Stdin = bytes.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ffmpeg %v: %v", args, err)
		}
		return out
	}
	run(pcm, "-f", "s16le", "-ar", "16000", "-ac", "1", "-i", "-", "-ar", "48000", track.Path)
	cfg := config.Config{FFmpegPath: ffmpeg, VADProvider: "silero", SileroVADThreshold: .35, VADMinSpeechMS: 64, VADMinSilenceMS: 500, VADSpeechPadMS: 600}
	original, err := SpeechChunks(ctx, cfg, track, filepath.Join(root, "original"))
	if err != nil {
		t.Fatal(err)
	}
	var ranges []timeRange
	for _, ch := range original {
		ranges = append(ranges, timeRange{ch.Start, ch.Start + ch.Duration})
	}
	filtered := run(nil, "-i", track.Path, "-map", "0:a:0", "-af", "highpass=f=80", "-f", "s16le", "-c:a", "pcm_s16le", "-ac", "1", "-ar", "16000", "-")
	gain, err := preprocessGain(ctx, bytes.NewReader(filtered), ranges)
	if err != nil || gain <= 0 {
		t.Fatalf("fixture requires positive gain, got %v: %v; ranges %v", gain, err, ranges)
	}
	wantPCM := run(filtered, "-f", "s16le", "-ac", "1", "-ar", "16000", "-i", "-", "-map", "0:a:0", "-af", fmt.Sprintf("volume=%.17gdB:precision=double,alimiter=limit=0.891250938:level=0:latency=1", gain), "-f", "s16le", "-c:a", "pcm_s16le", "-ac", "1", "-ar", "16000", "-")
	if len(wantPCM) != len(pcm) {
		t.Fatalf("reference length %d want %d", len(wantPCM), len(pcm))
	}
	want, err := DetectPCM(ctx, cfg, bytes.NewReader(wantPCM))
	if err != nil || len(want) == 0 {
		t.Fatalf("reference ranges %v: %v", want, err)
	}
	cfg.AudioPreprocess = "highpass-rms"
	for _, action := range []string{"success", "callback failure", "cancel"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			dir := filepath.Join(root, action)
			var got []timeRange
			var progress []time.Duration
			failure := errors.New("callback failed")
			err := StreamSpeechChunks(ctx, cfg, track, dir, func(ch model.AudioChunk) error {
				checkWAV(t, ch, wantPCM)
				got = append(got, timeRange{ch.Start, ch.Start + ch.Duration})
				if action == "callback failure" {
					return failure
				}
				if action == "cancel" {
					cancel()
				}
				return nil
			}, func(pos time.Duration) { progress = append(progress, pos) })
			if action == "success" {
				if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(progress, []time.Duration{time.Duration(len(pcm)/2) * sampleDuration}) {
					t.Fatalf("got %v want %v progress %v err %v", got, want, progress, err)
				}
			} else if len(got) != 1 || !errors.Is(err, map[string]error{"callback failure": failure, "cancel": context.Canceled}[action]) {
				t.Fatalf("got %v err %v", got, err)
			}
			checkPreprocessCleanup(t, dir)
		})
	}
}

func checkPreprocessCleanup(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("temporary file left: %s", e.Name())
		}
	}
}

func TestPreprocessCappedWindows(t *testing.T) {
	// A short quiet tail must not influence the gain of the 60s first cut.
	limit := config.LocalASRMaxAudioSeconds * time.Second
	pcm := make([]byte, int((limit+time.Second)/sampleDuration)*2)
	for i := 0; i < int(limit/sampleDuration)*2; i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 4096)
	}
	for i := int(limit/sampleDuration) * 2; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 128)
	}
	cfg, track, dir, _ := fakeDecoder(t, pcm, false)
	cfg.AudioPreprocess, cfg.SileroVADThreshold = "highpass-rms", 0
	// Both decodes return the same test data; verify the exact third-pass
	// filter and that neither preliminary pass emitted anything.
	filter := fmt.Sprintf("volume=%.17gdB:precision=double,alimiter=limit=0.891250938:level=0:latency=1", -16-10*math.Log10(4096.0*4096/(32768.0*32768)))
	marker := filepath.Join(filepath.Dir(dir), "boosted")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *volume*) case \"$*\" in *'%s'*) touch '%s';; *) exit 1;; esac;; esac\ncat '%s'\n", filter, marker, track.Path)
	if err := os.WriteFile(cfg.FFmpegPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var got []timeRange
	var progress []time.Duration
	err := StreamSpeechChunks(context.Background(), cfg, track, dir, func(ch model.AudioChunk) error {
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("callback before gain pass", err)
		}
		checkWAV(t, ch, pcm)
		got = append(got, timeRange{ch.Start, ch.Start + ch.Duration})
		return nil
	}, func(pos time.Duration) { progress = append(progress, pos) })
	if err != nil || !reflect.DeepEqual(got, []timeRange{{0, limit}, {limit, limit + time.Second}}) {
		t.Fatalf("ranges %v: %v", got, err)
	}
	if len(progress) < 4 || progress[len(progress)-1] != limit+time.Second {
		t.Fatalf("progress %v", progress)
	}
	for i := 1; i < len(progress); i++ {
		if progress[i] <= progress[i-1] {
			t.Fatalf("progress %v", progress)
		}
	}
	checkPreprocessCleanup(t, dir)
}

func TestPreprocessSilence(t *testing.T) {
	pcm := make([]byte, 2*32000+14)
	cfg, track, dir, pidPath := fakeDecoder(t, pcm, false)
	cfg.AudioPreprocess = "highpass-rms"
	var progress []time.Duration
	err := StreamSpeechChunks(context.Background(), cfg, track, dir, func(model.AudioChunk) error { t.Fatal("silent audio emitted"); return nil }, func(pos time.Duration) { progress = append(progress, pos) })
	if err != nil || !reflect.DeepEqual(progress, []time.Duration{2*time.Second + 7*sampleDuration}) {
		t.Fatalf("progress %v err %v", progress, err)
	}
	pids, err := os.ReadFile(pidPath)
	if err != nil || len(strings.Fields(string(pids))) != 2 {
		t.Fatalf("expected only two decodes, got %q: %v", pids, err)
	}
	checkPreprocessCleanup(t, dir)
}

func TestPreprocessDecodeFailure(t *testing.T) {
	for _, output := range []string{"exit 1", "printf x", "printf xx"} {
		t.Run(output, func(t *testing.T) {
			cfg, track, dir, _ := fakeDecoder(t, make([]byte, 32000), false)
			// The first decode succeeds; the highpass decode fails or changes length.
			script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *highpass*) %s;; *) cat '%s';; esac\n", output, track.Path)
			if err := os.WriteFile(cfg.FFmpegPath, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cfg.AudioPreprocess = "highpass-rms"
			if err := StreamSpeechChunks(context.Background(), cfg, track, dir, func(model.AudioChunk) error { t.Fatal("unexpected callback"); return nil }, nil); err == nil {
				t.Fatal("expected decode failure")
			}
			checkPreprocessCleanup(t, dir)
		})
	}
}
