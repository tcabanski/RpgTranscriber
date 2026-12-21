package srt

import (
	"fmt"
	"strings"
	"time"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/model"
)

func Format(segs []model.Segment) string {
	var b strings.Builder
	for i, s := range Merge(segs) {
		b.WriteString(fmt.Sprintf("%d\n%s --> %s\n%s: %s\n\n", i+1, ts(s.Start), ts(s.End), s.Speaker, s.Text))
	}
	return b.String()
}
func Write(path string, segs []model.Segment) error {
	return cache.AtomicWrite(path, []byte(Format(segs)))
}

func NotesTranscript(segs []model.Segment) string {
	var b strings.Builder
	for _, s := range CompactForNotes(segs, 2*time.Second) {
		b.WriteString(fmt.Sprintf("%s: %s\n\n", s.Speaker, s.Text))
	}
	return b.String()
}

func WriteNotesTranscript(path string, segs []model.Segment) error {
	return cache.AtomicWrite(path, []byte(NotesTranscript(segs)))
}

func CompactForNotes(segs []model.Segment, maxGap time.Duration) []model.Segment {
	merged := Merge(segs)
	out := make([]model.Segment, 0, len(merged))
	for _, s := range merged {
		if len(out) > 0 {
			prev := &out[len(out)-1]
			if prev.Speaker == s.Speaker && s.Start >= prev.End && s.Start-prev.End <= maxGap {
				prev.Text = strings.TrimSpace(prev.Text + " " + s.Text)
				if s.End > prev.End {
					prev.End = s.End
				}
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func ts(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	s := d / time.Second
	d -= s * time.Second
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, d/time.Millisecond)
}
