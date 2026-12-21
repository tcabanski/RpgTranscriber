package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
	"rpg-transcriber/internal/transcribe"
)

func TestProvisionalETA(t *testing.T) {
	for _, tc := range []struct {
		name             string
		scan, transcribe time.Duration
		scanned, total   float64
		known, completed int
		want             int64
	}{
		{"detection dominates", 20 * time.Second, 5 * time.Second, 50, 100, 4, 4, 20},
		{"transcription dominates", 20 * time.Second, 10 * time.Second, 50, 100, 8, 4, 30},
		{"insufficient scan", 20 * time.Second, 10 * time.Second, 1, 100, 8, 4, 0},
		{"insufficient completions", 20 * time.Second, 10 * time.Second, 50, 100, 8, 1, 0},
		{"insufficient elapsed", time.Second, time.Second, 50, 100, 8, 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := provisionalETA(tc.scan, tc.transcribe, tc.scanned, tc.total, tc.known, tc.completed)
			if tc.want == 0 {
				if got != nil {
					t.Fatalf("unexpected estimate: %d", *got)
				}
			} else if got == nil || *got != tc.want {
				t.Fatalf("estimate = %v, want %d", got, tc.want)
			}
		})
	}
}

func TestStreamingDispatchBeforeEOF(t *testing.T) {
	oldBatch, oldStream := speechChunks, streamSpeechChunks
	t.Cleanup(func() { speechChunks, streamSpeechChunks = oldBatch, oldStream })
	speechChunks = nil
	for _, outcome := range []string{"complete", "stop", "fail", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stop := make(chan struct{})
			releaseEOF := make(chan struct{})
			producerExited := make(chan struct{})
			vadErr := errors.New("VAD failed")
			streamSpeechChunks = func(ctx context.Context, _ config.Config, _ model.AudioTrack, _ string, emit func(model.AudioChunk) error, scanned func(time.Duration)) error {
				defer close(producerExited)
				scanned(30 * time.Second)
				scanned(time.Second) // Cannot move backwards.
				if err := emit(model.AudioChunk{Index: 1, Duration: time.Second}); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-releaseEOF:
				}
				if outcome == "fail" {
					return vadErr
				}
				scanned(100 * time.Second)
				return emit(model.AudioChunk{Index: 2, Start: 2 * time.Second, Duration: time.Second})
			}
			worker := transcriptionWorker{Endpoint: "test", Client: transcriberFunc(func(_ context.Context, in transcribe.AudioInput, _ transcribe.Options) ([]model.Segment, error) {
				return []model.Segment{{Text: "ok"}}, nil
			})}
			start := time.Now()
			live := newProgress(start)
			tracks := []model.AudioTrack{{DiscordHandle: "alice", SpeakerName: "alice", CastMatched: true, Duration: time.Minute}}
			done := make(chan error, 1)
			schedulerExited := make(chan struct{})
			cfg := config.Config{WorkDir: t.TempDir(), VADConcurrency: 1}
			go func() {
				defer close(schedulerExited)
				segs, err := transcribeTracksLive(ctx, cfg, []transcriptionWorker{worker}, "run", tracks, live, "", stop, start, nil)
				if err == nil && (len(segs) != 2 || segs[1].Start != 2*time.Second) {
					err = errors.New("unexpected ordered segments")
				}
				done <- err
			}()
			// On fatal assertions cancel the scheduler before restoring the seam.
			defer func() {
				cancel()
				select {
				case <-schedulerExited:
				case <-time.After(5 * time.Second):
					t.Error("scheduler did not exit after cancellation")
				}
			}()
			for {
				s, changed := live.snapshot()
				if s.CompletedChunks == 1 {
					p := s.Speakers[0]
					if s.TotalsKnown || s.KnownChunks != 1 || s.VADPending != 1 || p.Status == "done" || p.VADStatus != "detecting speech" || p.ScannedSeconds != 30 || p.DurationSeconds != 60 || p.CastName != "alice" || p.Discord != "alice" {
						t.Fatalf("incorrect pre-EOF progress: %+v", s)
					}
					break
				}
				select {
				case <-changed:
				case <-ctx.Done():
					t.Fatal("no completion before EOF")
				}
			}
			switch outcome {
			case "stop":
				close(stop)
			case "cancel":
				cancel()
			default:
				close(releaseEOF)
			}
			select {
			case err := <-done:
				var stopped stoppedError
				if (outcome == "complete" && err != nil) || (outcome == "stop" && !errors.As(err, &stopped)) || (outcome == "fail" && !errors.Is(err, vadErr)) || (outcome == "cancel" && !errors.Is(err, context.Canceled)) {
					t.Fatalf("%s: %v", outcome, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("scheduler did not return")
			}
			select {
			case <-producerExited:
			default:
				t.Fatal("producer not joined")
			}
			s, _ := live.snapshot()
			if s.ETASeconds != nil || (outcome != "cancel" && s.VADPending != 0) || (outcome == "complete" && (!s.TotalsKnown || s.CompletedChunks != 2 || s.Speakers[0].Status != "done" || s.Speakers[0].ScannedSeconds != 60)) {
				t.Fatalf("incorrect final progress: %+v", s)
			}
		})
	}
}

func TestTrackProgressIdentity(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"nested/001-alice.flac", "alice"},
		{`nested\alice-bob.flac`, "alice-bob"},
		{"nested/003-private.flac", ""},
	} {
		p := trackProgress(0, model.AudioTrack{OriginalName: tc.file, DiscordHandle: tc.want, SpeakerName: "not cast"})
		if p.Discord != tc.want || p.CastName != "" {
			t.Fatalf("unexpected speaker identity: %+v", p)
		}
	}
}
