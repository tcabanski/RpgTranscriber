package app

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"rpg-transcriber/internal/cache"
)

// Keep review evidence alongside the private raw responses, not the transcript.
func writeSessionReview(runDir string) error {
	type entry struct {
		Speaker             string   `json:"speaker"`
		ClipStartMS         int64    `json:"clip_start_ms"`
		Primary             string   `json:"primary"`
		Alternate           string   `json:"alternate"`
		Decision            string   `json:"decision"`
		ReviewReason        string   `json:"review_reason"`
		UnpromptedAttempted bool     `json:"unprompted_attempted,omitempty"`
		WAVRMS              *float64 `json:"wav_rms,omitempty"`
	}
	entries := []entry{}
	root := filepath.Join(runDir, "transcription")
	if _, err := os.Stat(root); err == nil {
		if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || d.Name() != "qwen-review.json" {
				return nil
			}
			audit, _, err := cache.ReadJSON[struct {
				entry
				Review bool `json:"review"`
			}](path)
			if err != nil {
				return err
			}
			if audit.Review { // The raw error body is not review text.
				entries = append(entries, audit.entry)
			}
			return nil
		}); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].ClipStartMS < entries[j].ClipStartMS })
	return cache.WriteJSON(filepath.Join(runDir, "transcription-review.json"), entries)
}
