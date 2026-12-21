package audio

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	"rpg-transcriber/internal/model"
)

type probeOut struct {
	Format struct {
		StartTime string `json:"start_time"`
		Duration  string `json:"duration"`
	} `json:"format"`
	Streams []struct {
		CodecType string `json:"codec_type"`
		StartTime string `json:"start_time"`
		Duration  string `json:"duration"`
	} `json:"streams"`
}

func Probe(ctx context.Context, ffprobe string, track *model.AudioTrack) error {
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "format=start_time,duration:stream=index,codec_type,codec_name,start_time,duration", "-of", "json", track.Path)
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	var p probeOut
	if err := json.Unmarshal(out, &p); err != nil {
		return err
	}
	start := parseSec(p.Format.StartTime)
	dur := parseSec(p.Format.Duration)
	for _, s := range p.Streams {
		if s.CodecType == "audio" {
			if s.StartTime != "" {
				start = parseSec(s.StartTime)
			}
			if s.Duration != "" {
				dur = parseSec(s.Duration)
			}
			break
		}
	}
	track.StartTime = start
	track.Duration = dur
	return nil
}
func parseSec(s string) time.Duration {
	if s == "" {
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return time.Duration(f * float64(time.Second))
}
func ProbeAll(ctx context.Context, ffprobe string, tracks []model.AudioTrack) ([]model.AudioTrack, error) {
	for i := range tracks {
		if err := Probe(ctx, ffprobe, &tracks[i]); err != nil {
			return tracks, fmt.Errorf("ffprobe %s: %w", tracks[i].OriginalName, err)
		}
	}
	return tracks, nil
}
