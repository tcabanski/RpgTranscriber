package audio

import (
	"fmt"
	"strings"
	"time"

	"rpg-transcriber/internal/model"
)

func VerifyZeroStarts(tracks []model.AudioTrack, toleranceMS int) error {
	if len(tracks) == 0 {
		return fmt.Errorf("no audio tracks")
	}
	tol := time.Duration(toleranceMS) * time.Millisecond
	first := tracks[0].StartTime
	var bad bool
	var b strings.Builder
	for _, t := range tracks {
		if abs(t.StartTime) > tol || abs(t.StartTime-first) > tol {
			bad = true
		}
		b.WriteString(fmt.Sprintf("%s start_time=%dms\n", t.OriginalName, t.StartTime.Milliseconds()))
	}
	if bad {
		return fmt.Errorf("FLAC tracks do not share the same zero timestamp; refusing to continue.\n%sFix the recording/export alignment and rerun.", b.String())
	}
	return nil
}
func abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
