package audio

import (
	"testing"
	"time"

	"rpg-transcriber/internal/model"
)

func TestVerifyZeroStartsRejectsNonZero(t *testing.T) {
	tracks := []model.AudioTrack{{OriginalName: "a.flac", StartTime: 0}, {OriginalName: "b.flac", StartTime: 2 * time.Second}}
	if err := VerifyZeroStarts(tracks, 1); err == nil {
		t.Fatalf("expected timestamp error")
	}
}

func TestVerifyZeroStartsHonorsTolerance(t *testing.T) {
	tracks := []model.AudioTrack{{OriginalName: "a.flac", StartTime: 0}, {OriginalName: "b.flac", StartTime: time.Millisecond}}
	if err := VerifyZeroStarts(tracks, 1); err != nil {
		t.Fatalf("expected pass: %v", err)
	}
}
