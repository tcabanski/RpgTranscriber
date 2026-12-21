package audio

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

func TestQwenSpeechChunksCapPaddedAudio(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "source.wav")
	// A cap-length + partial-frame recording; threshold 0 accepts all frames.
	pcm := make([]byte, config.LocalASRMaxAudioSeconds*32000+14)
	for i := range pcm {
		pcm[i] = byte(i*31 + i/256)
	}
	cmd := exec.Command(ffmpeg, "-v", "error", "-f", "s16le", "-ac", "1", "-ar", "16000", "-i", "-", path)
	cmd.Stdin = bytes.NewReader(pcm)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	cfg := config.Config{VADProvider: "silero", FFmpegPath: ffmpeg, VADSpeechPadMS: 200, VADMinSpeechMS: 100}
	var chunks []model.AudioChunk
	var progress []time.Duration
	err = StreamSpeechChunks(context.Background(), cfg, model.AudioTrack{Path: path, DiscordHandle: "speaker"}, dir, func(chunk model.AudioChunk) error {
		chunks = append(chunks, chunk)
		checkWAV(t, chunk, pcm)
		return nil
	}, func(pos time.Duration) { progress = append(progress, pos) })
	if err != nil || len(chunks) != 2 {
		t.Fatalf("chunks=%v err=%v", chunks, err)
	}
	limit := config.LocalASRMaxAudioSeconds * time.Second
	if len(progress) < 4 || progress[len(progress)-1] != limit+7*sampleDuration {
		t.Fatalf("progress=%v", progress)
	}
	for i, pos := range progress {
		if i > 0 && (pos < progress[i-1] || pos-progress[i-1] > 15*time.Second+32*time.Millisecond) {
			t.Fatalf("progress=%v", progress)
		}
	}
	for i, want := range []timeRange{{0, limit}, {limit, limit + 7*sampleDuration}} {
		got := chunks[i]
		if got.Index != i+1 || got.Start != want.Start || got.Duration != want.End-want.Start || filepath.Ext(got.Path) != ".wav" {
			t.Fatalf("chunk %d=%+v want %v", i, got, want)
		}
		// 44-byte canonical header is not guaranteed: inspect decoded PCM size.
		out, err := exec.Command(ffmpeg, "-v", "error", "-i", got.Path, "-f", "s16le", "-").Output()
		if err != nil || len(out) != int(got.Duration/sampleDuration)*2 {
			t.Fatalf("chunk %d has %d PCM bytes: %v", i, len(out), err)
		}
	}
}
