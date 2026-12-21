package transcribe

import (
	"context"
	"time"

	"rpg-transcriber/internal/model"
)

type AudioInput struct {
	Path     string
	Speaker  string
	Duration time.Duration
	Start    time.Duration
	Level    *model.AudioLevel
}
type Options struct {
	OutputDir string
	Review    *ReviewEvidence // optional, fresh for each transcription attempt
}

// ReviewEvidence records original speech and provider review evidence.
// It deliberately excludes provider errors and raw response bodies.
type ReviewEvidence struct {
	Primary, Alternate string
	ReviewReason       string // Qwen advisory
}
type Transcriber interface {
	Transcribe(ctx context.Context, input AudioInput, opts Options) ([]model.Segment, error)
}
