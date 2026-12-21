package audio

import (
	"archive/zip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"rpg-transcriber/internal/model"
)

type castMatch struct{ Handle, Speaker string }

var discordHandlePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)

func validDiscordHandle(handle string) bool {
	return discordHandlePattern.MatchString(handle) && handle != "." && !strings.Contains(handle, "..")
}

func trackStem(file string) string {
	stem := strings.TrimSuffix(file, filepath.Ext(file))
	if prefix, rest, ok := strings.Cut(stem, "-"); ok && prefix != "" && strings.Trim(prefix, "0123456789") == "" {
		return rest
	}
	return stem
}

func extractFLAC(zipPath, dest string) ([]model.AudioTrack, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var tracks []model.AudioTrack
	for _, f := range r.File {
		if f.FileInfo().IsDir() || strings.ToLower(filepath.Ext(f.Name)) != ".flac" {
			continue
		}
		if !fs.ValidPath(f.Name) || strings.ContainsAny(f.Name, "\\:") || strings.ContainsFunc(f.Name, unicode.IsControl) || !f.Mode().IsRegular() {
			return nil, fmt.Errorf("zip-slip or invalid FLAC path rejected")
		}
		handle := trackStem(filepath.Base(f.Name))
		if !validDiscordHandle(handle) {
			return nil, fmt.Errorf("invalid FLAC Discord handle")
		}
		clean := filepath.FromSlash(f.Name)
		out := filepath.Join(dest, clean)
		if err := root.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
			return nil, err
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		w, err := root.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
		if err != nil {
			rc.Close()
			return nil, err
		}
		_, err = io.Copy(w, rc)
		rc.Close()
		cerr := w.Close()
		if err != nil {
			return nil, err
		}
		if cerr != nil {
			return nil, cerr
		}
		tracks = append(tracks, model.AudioTrack{Path: out, OriginalName: f.Name, DiscordHandle: handle})
	}
	if len(tracks) == 0 {
		return nil, fmt.Errorf("ZIP contains no FLAC files")
	}
	return tracks, nil
}

// UnzipFLACStrict binds tracks only to unambiguous Cast Discord handles.
func UnzipFLACStrict(zipPath, dest string, chars []model.Character) ([]model.AudioTrack, []string, error) {
	tracks, warnings, err := UnzipFLACForProgress(zipPath, dest, chars)
	if err != nil {
		return nil, nil, err
	}
	return tracks, warnings, nil
}

// UnzipFLACForProgress returns validated mappings even if some tracks have no Cast match.
// A nonnil error always precludes using the tracks for transcription.
func UnzipFLACForProgress(zipPath, dest string, chars []model.Character) ([]model.AudioTrack, []string, error) {
	known := map[string]castMatch{}
	for _, ch := range chars {
		if ch.Discord == "" {
			continue
		}
		if !validDiscordHandle(ch.Discord) {
			return nil, nil, fmt.Errorf("invalid Cast Discord handle")
		}
		handle := strings.ToLower(ch.Discord)
		alias := strings.ReplaceAll(handle, ".", "_")
		if _, ok := known[handle]; ok {
			return nil, nil, fmt.Errorf("colliding Cast Discord handle: %s", ch.Discord)
		}
		if _, ok := known[alias]; ok {
			return nil, nil, fmt.Errorf("colliding Cast Discord handle: %s", ch.Discord)
		}
		match := castMatch{Handle: ch.Discord, Speaker: ch.PCName}
		known[handle], known[alias] = match, match
	}

	tracks, err := extractFLAC(zipPath, dest)
	if err != nil {
		return nil, nil, err
	}
	seenHandles, seenSpeakers := map[string]bool{}, map[string]bool{}
	var missingErr error
	for i, track := range tracks {
		match, ok := known[strings.ToLower(track.DiscordHandle)]
		if !ok {
			handle := strings.ToLower(track.DiscordHandle)
			if seenHandles[handle] {
				return nil, nil, fmt.Errorf("duplicate FLAC Discord handle: %s", track.DiscordHandle)
			}
			seenHandles[handle] = true
			if missingErr == nil {
				missingErr = fmt.Errorf("FLAC has no matching Cast Discord handle: %s", track.DiscordHandle)
			}
			continue
		}
		speaker := strings.ToLower(match.Speaker)
		if seenSpeakers[speaker] {
			return nil, nil, fmt.Errorf("duplicate FLAC speaker %s: %s", match.Speaker, track.OriginalName)
		}
		seenSpeakers[speaker] = true
		seenHandles[strings.ToLower(match.Handle)] = true
		tracks[i].DiscordHandle, tracks[i].SpeakerName, tracks[i].CastMatched = match.Handle, match.Speaker, true
	}
	var warnings []string
	for _, ch := range chars {
		if ch.Discord != "" && !seenHandles[strings.ToLower(ch.Discord)] {
			warnings = append(warnings, "no FLAC found for Discord handle "+ch.Discord)
		}
	}
	return tracks, warnings, missingErr
}
