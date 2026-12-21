package audio

import (
	"testing"
	"time"

	"rpg-transcriber/internal/config"
)

func TestPaddingDoesNotOverflow(t *testing.T) {
	s, err := newSegmenter(config.Config{VADSpeechPadMS: int((1<<63 - 1) / time.Millisecond)}, func(r timeRange) error {
		if r != (timeRange{0, 3 * time.Second}) {
			t.Fatalf("range=%v", r)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s.start = time.Second
	if err := s.extend(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	s.start = -1
	if err := s.finish(3 * time.Second); err != nil {
		t.Fatal(err)
	}
}
