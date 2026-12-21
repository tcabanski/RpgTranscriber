package app

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
	"rpg-transcriber/internal/transcribe"
)

func TestQwenSessionReviewEvidence(t *testing.T) {
	const primary = "Aster summoned Sable through the Moon Gate and destroyed the kingdom."
	const alternate = "No, wait."
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		text := primary
		if r.FormValue("prompt") == "" {
			text = alternate
		}
		json.NewEncoder(w).Encode(map[string]string{"text": text})
	}))
	defer server.Close()
	runDir := t.TempDir()
	path := filepath.Join(runDir, "synthetic.wav")
	pcm := []byte("RIFF\x26\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x02\x00\x00\x00")
	pcm = binary.LittleEndian.AppendUint16(pcm, 50)
	if err := os.WriteFile(path, pcm, 0600); err != nil {
		t.Fatal(err)
	}
	q := transcribe.LocalASR{Endpoint: server.URL, Context: "Aster, Sable, Moon Gate"}
	in := transcribe.AudioInput{Path: path, Duration: 900 * time.Millisecond, Speaker: "PC", Start: 2 * time.Second}
	var evidence transcribe.ReviewEvidence
	out, err := q.Transcribe(context.Background(), in, transcribe.Options{OutputDir: filepath.Join(runDir, "transcription", "pc", "chunk-0001"), Review: &evidence})
	if err != nil || calls.Load() != 2 || len(out) != 1 || out[0].Text != "[unclear]" {
		t.Fatalf("segments=%+v calls=%d err=%v", out, calls.Load(), err)
	}
	if err := writeSessionReview(runDir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(runDir, "transcription-review.json"))
	var entries []struct {
		Speaker, Primary, Alternate, Decision string
		Reason                                string   `json:"review_reason"`
		Start                                 int64    `json:"clip_start_ms"`
		Attempted                             bool     `json:"unprompted_attempted"`
		RMS                                   *float64 `json:"wav_rms"`
	}
	if err != nil || json.Unmarshal(data, &entries) != nil || len(entries) != 1 {
		t.Fatalf("session review: %s (%v)", data, err)
	}
	e := entries[0]
	if e.Primary != primary || e.Alternate != alternate || e.Decision != "quarantine" || e.Reason != evidence.ReviewReason || e.Reason == "" || e.Speaker != "PC" || e.Start != 2000 || !e.Attempted || e.RMS == nil || *e.RMS != 50 {
		t.Fatalf("incorrect session evidence: %s", data)
	}
}

func TestQwenSessionReviewAfterRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected ASR request")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer r.MultipartForm.RemoveAll()
		if r.FormValue("prompt") != "Aster, Birch, Cedar" {
			t.Error("missing session vocabulary")
		}
		switch calls.Add(1) {
		case 1:
			http.Error(w, "private diagnostic", 503)
		case 2:
			fmt.Fprint(w, `{"text":"Aster, Birch, Cedar"}`)
		case 3:
			fmt.Fprint(w, `{"text":"Roll initiative 漢"}`)
		default:
			fmt.Fprint(w, `{"text":""}`)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.wav")
	if err := os.WriteFile(clip, []byte("synthetic audio"), 0600); err != nil {
		t.Fatal(err)
	}
	old := speechChunks
	t.Cleanup(func() { speechChunks = old })
	speechChunks = func(context.Context, config.Config, model.AudioTrack, string) ([]model.AudioChunk, error) {
		return []model.AudioChunk{{Path: clip, Index: 1, Duration: time.Second}, {Path: clip, Index: 2, Start: time.Second, Duration: time.Second}, {Path: clip, Index: 3, Start: 2 * time.Second, Duration: time.Second}}, nil
	}
	cfg := config.Config{WorkDir: dir, LocalASRURLs: []string{server.URL}, TranscriptionRetryAttempts: 1, TranscriptionMaxChunkFailures: 3}
	live := newProgress(time.Now())
	var turns []contextualTurn
	segs, err := transcribeTracksLive(context.Background(), cfg, transcriptionWorkers(cfg, "Aster, Birch, Cedar"), "run", []model.AudioTrack{{DiscordHandle: "a", SpeakerName: "Aster"}}, live, "", nil, time.Now(), &turns)
	if err != nil || calls.Load() != 4 || len(segs) != 1 || segs[0].Text != "Roll initiative 漢" || segs[0].Start != time.Second {
		t.Fatalf("segments=%+v calls=%d err=%v", segs, calls.Load(), err)
	}
	if len(turns) != 3 || !turns[0].Skipped || turns[0].ReviewReason != "glossary_echo" || turns[1].Skipped || turns[1].ReviewReason != "unexpected_script" || !turns[2].Skipped || turns[2].ReviewReason != "empty_speech" {
		t.Fatalf("turns=%+v", turns)
	}
	snapshot, _ := live.snapshot()
	if snapshot.CompletedChunks != 3 || snapshot.SkippedChunks != 0 || snapshot.EmptyChunks != 1 || snapshot.GlossaryEchoes != 1 || snapshot.Failures != 1 || snapshot.Workers[0].Retries != 1 || snapshot.VADConcurrency != 1 {
		t.Fatalf("progress=%+v", snapshot)
	}
	runDir := filepath.Join(dir, "run")
	if err := writeSessionReview(runDir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(runDir, "transcription-review.json")
	b, err := os.ReadFile(path)
	var entries []struct{ Primary, Decision string }
	if err != nil || json.Unmarshal(b, &entries) != nil || len(entries) != 3 || entries[0].Decision != "suppress" || entries[1].Primary != segs[0].Text || strings.Contains(string(b), "private diagnostic") {
		t.Fatalf("review=%s err=%v", b, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("review not private: %v %v", info, err)
	}
}
