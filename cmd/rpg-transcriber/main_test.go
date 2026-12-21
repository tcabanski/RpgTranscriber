package main

import (
	"os"
	"path/filepath"
	"testing"

	"rpg-transcriber/internal/app"
)

func TestRunStopCreatesStopFile(t *testing.T) {
	dir := t.TempDir()
	progressPath := filepath.Join(dir, "transcription-progress.json")
	if code := run([]string{"stop", "--progress", progressPath}); code != 0 {
		t.Fatalf("exit code=%d, want 0", code)
	}
	if _, err := os.Stat(app.StopPath(progressPath)); err != nil {
		t.Fatalf("stop file not created: %v", err)
	}
}
