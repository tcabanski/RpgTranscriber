package audio

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rpg-transcriber/internal/model"
)

func writeTrackZip(t *testing.T, names ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tracks.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	for _, name := range names {
		entry, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestUnzipFLACStrict(t *testing.T) {
	chars := []model.Character{
		{PCName: "Aster", Discord: "Example.Handle"},
		{PCName: "Birch", Discord: "hyphen-handle", Player: "example"},
		{PCName: "Cedar", Discord: "cedar", Player: "handle"},
		{PCName: "Missing", Discord: "missing", Player: "hyphen-handle"},
	}
	for _, names := range [][]string{
		{"nested/3-EXAMPLE_HANDLE.flac", "1-hyphen-handle.FLAC", "cedar.flac"},
		{"1-Example.Handle.flac", "5-hyphen-handle.flac", "3-cedar.flac"},
		{"example_handle.flac", "hyphen-handle.flac", "12-CEDAR.flac"},
	} {
		tracks, warnings, err := UnzipFLACStrict(writeTrackZip(t, names...), t.TempDir(), chars)
		if err != nil || len(tracks) != len(names) || len(warnings) != 1 || !strings.Contains(warnings[0], "missing") {
			t.Fatalf("tracks=%+v warnings=%v err=%v", tracks, warnings, err)
		}
		for i, track := range tracks {
			if !track.CastMatched || track.DiscordHandle != chars[i].Discord || track.SpeakerName != chars[i].PCName || track.OriginalName != names[i] {
				t.Fatalf("wrong track: %+v", track)
			}
			if b, err := os.ReadFile(track.Path); err != nil || string(b) != names[i] {
				t.Fatalf("extracted file %q: %q, %v", track.Path, b, err)
			}
		}
	}
}

func TestUnzipFLACStrictRejects(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chars []model.Character
		files []string
		want  string
	}{
		{"unknown", nil, []string{"3-other.flac"}, "no matching"},
		{"player", nil, []string{"3-player.flac"}, "no matching"},
		{"substring", nil, []string{"3-pre-example_handle.flac"}, "no matching"},
		{"nonnumeric prefix", nil, []string{"track-example_handle.flac"}, "no matching"},
		{"duplicate track", nil, []string{"3-example_handle.flac", "3-example_handle.flac"}, "duplicate"},
		{"duplicate handle", nil, []string{"1-example.handle.flac", "2-EXAMPLE_HANDLE.flac"}, "duplicate"},
		{"duplicate speaker", []model.Character{{PCName: "ASTER", Discord: "other"}}, []string{"1-example_handle.flac", "2-other.flac"}, "duplicate"},
		{"case collision", []model.Character{{PCName: "Birch", Discord: "EXAMPLE.HANDLE"}}, []string{"3-example.handle.flac"}, "colliding"},
		{"underscore collision", []model.Character{{PCName: "Birch", Discord: "example_handle"}}, []string{"3-example.handle.flac"}, "colliding"},
		{"normalized collision", []model.Character{{PCName: "Birch", Discord: "example.handle_2"}, {PCName: "Cedar", Discord: "example_handle.2"}}, []string{"3-example_handle.2.flac"}, "colliding"},
		{"traversal", nil, []string{"../3-example_handle.flac"}, "zip-slip"},
		{"absolute", nil, []string{"/3-example_handle.flac"}, "zip-slip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chars := append([]model.Character{{PCName: "Aster", Discord: "example.handle", Player: "player"}}, tc.chars...)
			zipPath := writeTrackZip(t, tc.files...)
			if tracks, _, err := UnzipFLACStrict(zipPath, t.TempDir(), chars); err == nil || !strings.Contains(err.Error(), tc.want) || tracks != nil {
				t.Fatalf("tracks=%+v err=%v, want %q", tracks, err, tc.want)
			}
			tracks, _, err := UnzipFLACForProgress(zipPath, t.TempDir(), chars)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("progress tracks=%+v err=%v, want %q", tracks, err, tc.want)
			}
			if tc.want == "no matching" {
				if len(tracks) != 1 || tracks[0].CastMatched || tracks[0].SpeakerName != "" {
					t.Fatalf("unexpected progress mapping: %+v", tracks)
				}
			} else if tracks != nil {
				t.Fatalf("unsafe progress mapping: %+v", tracks)
			}
		})
	}
}

func TestUnzipFLACForProgressMissingCast(t *testing.T) {
	chars := []model.Character{{PCName: "same", Discord: "same"}, {PCName: "Absent", Discord: "absent"}}
	zipPath := writeTrackZip(t, "private/path/12-stranger.FLAC", "2-SAME.flac", "3-other.flac")
	tracks, warnings, err := UnzipFLACForProgress(zipPath, t.TempDir(), chars)
	if err == nil || !strings.Contains(err.Error(), "no matching") || len(tracks) != 3 || len(warnings) != 1 || !strings.Contains(warnings[0], "absent") {
		t.Fatalf("tracks=%+v warnings=%v err=%v", tracks, warnings, err)
	}
	for i, handle := range []string{"stranger", "same", "other"} {
		track := tracks[i]
		speaker := ""
		if i == 1 {
			speaker = "same"
		}
		if track.DiscordHandle != handle || track.SpeakerName != speaker || track.CastMatched != (i == 1) {
			t.Fatalf("wrong track: %+v", track)
		}
	}
	if tracks, _, err := UnzipFLACStrict(zipPath, t.TempDir(), chars); err == nil || tracks != nil {
		t.Fatalf("strict returned tracks=%+v err=%v", tracks, err)
	}
}

func TestUnzipFLACForProgressRejectsUnsafe(t *testing.T) {
	chars := []model.Character{{PCName: "Aster", Discord: "aster"}}
	for _, name := range []string{
		"../3-stranger.flac", "nested/../3-stranger.flac", "/3-stranger.flac",
		`..\3-stranger.flac`, `C:\3-stranger.flac`, "3-<script>.flac", "3-secret metadata.flac",
		"3-stranger\n.flac", "3-..flac", "3-" + strings.Repeat("x", 33) + ".flac",
	} {
		t.Run(name, func(t *testing.T) {
			tracks, _, err := UnzipFLACForProgress(writeTrackZip(t, "1-aster.flac", name), t.TempDir(), chars)
			if err == nil || tracks != nil {
				t.Fatalf("tracks=%+v err=%v", tracks, err)
			}
		})
	}
}

func TestUnzipFLACForProgressRejectsSymlinkEscape(t *testing.T) {
	dest, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dest, "nested")); err != nil {
		t.Fatal(err)
	}
	tracks, _, err := UnzipFLACForProgress(writeTrackZip(t, "nested/3-stranger.flac"), dest, nil)
	if err == nil || tracks != nil {
		t.Fatalf("tracks=%+v err=%v", tracks, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "3-stranger.flac")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file outside destination: %v", err)
	}
}

func TestUnzipFLACForProgressRejectsCollisionsAfterMissingCast(t *testing.T) {
	chars := []model.Character{{PCName: "Aster", Discord: "aster"}}
	for _, files := range [][]string{
		{"3-stranger.flac", "1-aster.flac", "2-ASTER.flac"},
		{"3-stranger.flac", "4-STRANGER.flac"},
	} {
		tracks, _, err := UnzipFLACForProgress(writeTrackZip(t, files...), t.TempDir(), chars)
		if err == nil || !strings.Contains(err.Error(), "duplicate") || tracks != nil {
			t.Fatalf("tracks=%+v err=%v", tracks, err)
		}
	}
}

func TestUnzipFLACUnmatchedHasNoFabricatedSpeaker(t *testing.T) {
	tracks, warnings, err := UnzipFLACForProgress(writeTrackZip(t, "2-stranger.flac"), t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "no matching") || len(warnings) != 0 || len(tracks) != 1 || tracks[0].CastMatched || tracks[0].SpeakerName != "" || tracks[0].DiscordHandle != "stranger" {
		t.Fatalf("tracks=%+v warnings=%v err=%v", tracks, warnings, err)
	}
}

func TestUnzipFLACSameNameMatch(t *testing.T) {
	chars := []model.Character{{PCName: "same", Discord: "same"}}
	for _, unzip := range []func(string, string, []model.Character) ([]model.AudioTrack, []string, error){UnzipFLACStrict, UnzipFLACForProgress} {
		tracks, _, err := unzip(writeTrackZip(t, "2-same.flac"), t.TempDir(), chars)
		if err != nil || len(tracks) != 1 || !tracks[0].CastMatched || tracks[0].SpeakerName != "same" || tracks[0].DiscordHandle != "same" {
			t.Fatalf("tracks=%+v err=%v", tracks, err)
		}
	}
}

func TestUnzipFLACRejectsPlayerAlias(t *testing.T) {
	chars := []model.Character{{Discord: "actual", Player: "alias", PCName: "PC"}}
	tracks, _, err := UnzipFLACForProgress(writeTrackZip(t, "5-Alias.flac"), t.TempDir(), chars)
	if err == nil || !strings.Contains(err.Error(), "no matching") || len(tracks) != 1 || tracks[0].DiscordHandle != "Alias" || tracks[0].SpeakerName != "" || tracks[0].CastMatched {
		t.Fatalf("tracks=%+v err=%v", tracks, err)
	}
}

func TestUnzipFLACIgnoresPlayerSubstring(t *testing.T) {
	chars := []model.Character{{Discord: "example3", Player: "example", PCName: "PC"}}
	tracks, _, err := UnzipFLACStrict(writeTrackZip(t, "4-example3.flac"), t.TempDir(), chars)
	if err != nil || len(tracks) != 1 || tracks[0].DiscordHandle != "example3" || tracks[0].SpeakerName != "PC" || !tracks[0].CastMatched {
		t.Fatalf("tracks=%+v err=%v", tracks, err)
	}
}
