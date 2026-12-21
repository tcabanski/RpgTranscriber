package srt

import (
	"strings"
	"testing"
	"time"

	"rpg-transcriber/internal/model"
)

func TestFormatSortsAndLabelsWithDiscordHandle(t *testing.T) {
	out := Format([]model.Segment{{Speaker: "b", Start: 2 * time.Second, End: 3 * time.Second, Text: " later "}, {Speaker: "notright9469", Start: 1200 * time.Millisecond, End: 1500 * time.Millisecond, Text: " hello   there "}})
	if !strings.Contains(out, "00:00:01,200 --> 00:00:01,500\nnotright9469: hello there") {
		t.Fatalf("bad srt:\n%s", out)
	}
	if !strings.HasPrefix(out, "1\n") || !strings.Contains(out, "\n2\n") {
		t.Fatalf("bad numbering:\n%s", out)
	}
}

func TestNotesTranscriptCompactsAdjacentSameSpeakerOnly(t *testing.T) {
	segs := []model.Segment{
		{Speaker: "GM", Start: 0, End: time.Second, Text: "Probably a little bit."},
		{Speaker: "GM", Start: time.Second, End: 2 * time.Second, Text: "Slowly but surely."},
		{Speaker: "Skaab", Start: 1500 * time.Millisecond, End: 2500 * time.Millisecond, Text: "Overlap."},
		{Speaker: "GM", Start: 2500 * time.Millisecond, End: 3 * time.Second, Text: "After overlap."},
		{Speaker: "GM", Start: 10 * time.Second, End: 11 * time.Second, Text: "Too much gap."},
	}
	out := NotesTranscript(segs)
	if !strings.Contains(out, "GM: Probably a little bit. Slowly but surely.") {
		t.Fatalf("did not compact adjacent GM segments:\n%s", out)
	}
	if strings.Contains(out, "Slowly but surely. After overlap.") {
		t.Fatalf("merged across intervening speaker:\n%s", out)
	}
	if strings.Contains(out, "After overlap. Too much gap.") {
		t.Fatalf("merged across large gap:\n%s", out)
	}
}
