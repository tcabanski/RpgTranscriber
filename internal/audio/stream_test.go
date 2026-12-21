package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

func checkWAV(t *testing.T, chunk model.AudioChunk, pcm []byte) {
	t.Helper()
	data, err := os.ReadFile(chunk.Path)
	if err != nil {
		t.Fatal(err)
	}
	start := int(chunk.Start / sampleDuration * 2)
	end := start + int(chunk.Duration/sampleDuration*2)
	if len(data) != 44+end-start || string(data[:4]) != "RIFF" || string(data[8:16]) != "WAVEfmt " || string(data[36:40]) != "data" ||
		binary.LittleEndian.Uint32(data[4:]) != uint32(len(data)-8) || binary.LittleEndian.Uint32(data[16:]) != 16 ||
		binary.LittleEndian.Uint16(data[20:]) != 1 || binary.LittleEndian.Uint16(data[22:]) != 1 ||
		binary.LittleEndian.Uint32(data[24:]) != 16000 || binary.LittleEndian.Uint32(data[28:]) != 32000 ||
		binary.LittleEndian.Uint16(data[32:]) != 2 || binary.LittleEndian.Uint16(data[34:]) != 16 ||
		binary.LittleEndian.Uint32(data[40:]) != uint32(end-start) || !bytes.Equal(data[44:], pcm[start:end]) {
		t.Fatalf("invalid WAV or PCM for %+v", chunk)
	}
}

func fakeDecoder(t *testing.T, pcm []byte, hold bool) (config.Config, model.AudioTrack, string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "input.pcm")
	if err := os.WriteFile(path, pcm, 0600); err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(dir, "pid")
	// The fake decoder writes only synthetic PCM and waits for a callback's
	// permission to finish, making pre-EOF dispatch observable without races.
	script := fmt.Sprintf("#!/bin/sh\necho $$ >> '%s'\ncat '%s'\n", pidPath, path)
	if hold {
		script += fmt.Sprintf("while [ ! -f '%s' ]; do sleep .01; done\n", filepath.Join(dir, "release"))
	}
	decoder := filepath.Join(dir, "decoder")
	if err := os.WriteFile(decoder, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return config.Config{FFmpegPath: decoder, VADProvider: "silero", SileroVADThreshold: .5, VADMinSpeechMS: 64, VADMinSilenceMS: 500, VADSpeechPadMS: 200}, model.AudioTrack{Path: path, DiscordHandle: "speaker"}, filepath.Join(dir, "chunks"), pidPath
}

func checkDecoderReaped(t *testing.T, dir, pidPath string) {
	t.Helper()
	b, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("expected exactly one decoder invocation: %q", b)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("decoder not reaped: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestStreamDispatchAndCancellation(t *testing.T) {
	pcm := append(make([]byte, 32000), voicedPCM(32000)...)
	pcm = append(pcm, make([]byte, 3*32000)...)
	for _, action := range []string{"release", "fail", "cancel"} {
		t.Run(action, func(t *testing.T) {
			cfg, track, dir, pidPath := fakeDecoder(t, pcm, true)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			failure := errors.New("emit failed")
			var chunks int
			err := StreamSpeechChunks(ctx, cfg, track, dir, func(chunk model.AudioChunk) error {
				checkWAV(t, chunk, pcm)
				chunks++
				switch action {
				case "fail":
					return failure
				case "cancel":
					cancel()
					return nil
				default:
					return os.WriteFile(filepath.Join(filepath.Dir(dir), "release"), nil, 0600)
				}
			}, nil)
			want := map[string]error{"fail": failure, "cancel": context.Canceled}[action]
			if !errors.Is(err, want) || chunks != 1 {
				t.Fatalf("chunks=%d err=%v", chunks, err)
			}
			checkDecoderReaped(t, dir, pidPath)
		})
	}
}

func TestStreamCapBeforeEOF(t *testing.T) {
	limit := config.LocalASRMaxAudioSeconds * time.Second
	pcm := make([]byte, int(limit/sampleDuration)*2+1024)
	cfg, track, dir, pidPath := fakeDecoder(t, pcm, true)
	cfg.SileroVADThreshold = 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []time.Duration
	err := StreamSpeechChunks(ctx, cfg, track, dir, func(chunk model.AudioChunk) error {
		checkWAV(t, chunk, pcm)
		got = append(got, chunk.Duration)
		if len(got) == 1 {
			return os.WriteFile(filepath.Join(filepath.Dir(dir), "release"), nil, 0600)
		}
		return nil
	}, nil)
	if err != nil || !reflect.DeepEqual(got, []time.Duration{limit, 512 * sampleDuration}) {
		t.Fatalf("got %v err %v", got, err)
	}
	checkDecoderReaped(t, dir, pidPath)
}

func TestStreamEquivalence(t *testing.T) {
	pcm := append(make([]byte, 32000), voicedPCM(32000)...)
	pcm = append(pcm, make([]byte, 2*32000)...)
	pcm = append(pcm, voicedPCM(16000)...)
	pcm = append(pcm, make([]byte, 32000+14)...)
	for _, provider := range []string{"silero", "webrtc"} {
		t.Run(provider, func(t *testing.T) {
			cfg, track, dir, pidPath := fakeDecoder(t, pcm, false)
			cfg.VADProvider, cfg.WebRTCMode = provider, 2
			want, err := DetectPCM(context.Background(), cfg, bytes.NewReader(pcm))
			if err != nil || len(want) == 0 {
				t.Fatalf("ranges %v: %v", want, err)
			}
			var got []timeRange
			var progress []time.Duration
			err = StreamSpeechChunks(context.Background(), cfg, track, dir, func(chunk model.AudioChunk) error {
				checkWAV(t, chunk, pcm)
				if chunk.Index != len(got)+1 {
					t.Fatalf("index %d", chunk.Index)
				}
				got = append(got, timeRange{chunk.Start, chunk.Start + chunk.Duration})
				return nil
			}, func(pos time.Duration) { progress = append(progress, pos) })
			if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(progress, []time.Duration{time.Duration(len(pcm)/2) * sampleDuration}) {
				t.Fatalf("got %v want %v progress %v err %v", got, want, progress, err)
			}
			checkDecoderReaped(t, dir, pidPath)
		})
	}
}

func TestSegmenterPaddingMergeAndFrameCap(t *testing.T) {
	// A 32ms detector frame with padding deliberately not frame aligned.
	// Short rejected speech must not enlarge the merged range.
	cfg := config.Config{SileroVADThreshold: .5, VADMinSpeechMS: 64, VADMinSilenceMS: 32, VADSpeechPadMS: 50}
	var got []timeRange
	s, err := newSegmenter(cfg, func(r timeRange) error { got = append(got, r); return nil })
	if err != nil {
		t.Fatal(err)
	}
	s.limit, s.frameDuration = 160*time.Millisecond, 32*time.Millisecond
	probs := []float64{0, 0, 0, 1, 1, 0, 1, 1, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0}
	for i, p := range probs {
		if err := s.frame(p, time.Duration(i)*s.frameDuration, time.Duration(i+1)*s.frameDuration); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.finish(time.Duration(len(probs)) * s.frameDuration); err != nil {
		t.Fatal(err)
	}
	want := []timeRange{{46 * time.Millisecond, 192 * time.Millisecond}, {192 * time.Millisecond, 338 * time.Millisecond}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestDetectPCMVariantsEquivalent(t *testing.T) {
	pcm := append(make([]byte, 32000), voicedPCM(32000)...)
	pcm = append(pcm, make([]byte, 32000+14)...)
	configs := []config.Config{{SileroVADThreshold: .5, VADMinSpeechMS: 100, VADMinSilenceMS: 500, VADSpeechPadMS: 200}}
	for _, threshold := range []float64{.5, .4, .35, .3} {
		configs = append(configs, config.Config{SileroVADThreshold: threshold, VADMinSpeechMS: 64, VADMinSilenceMS: 500, VADSpeechPadMS: 200})
	}
	got, err := DetectPCMVariants(context.Background(), bytes.NewReader(pcm), configs)
	if err != nil {
		t.Fatal(err)
	}
	for i, cfg := range configs {
		want, err := DetectPCM(context.Background(), cfg, bytes.NewReader(pcm))
		if err != nil || !reflect.DeepEqual(got[i], want) {
			t.Fatalf("variant %d got %v want %v err %v", i, got[i], want, err)
		}
	}
}
