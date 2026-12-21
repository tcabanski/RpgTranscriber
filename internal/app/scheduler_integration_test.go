package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
	"rpg-transcriber/internal/transcribe"
)

type namedStatusOutput func([]byte) (int, error)

func (f namedStatusOutput) Write(p []byte) (int, error) { return f(p) }

func TestGenerateNamedStatusStrictMismatch(t *testing.T) {
	dir := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const name = "Aster <img src=x onerror=alert(1)>"
	camp := filepath.Join(dir, "campaigns", "1 Monday - Synthetic")
	write(filepath.Join(camp, "Cast.md"), "# "+name+"\nDiscord: Aster.One\n")
	write(filepath.Join(camp, "Glossary.md"), "# Glossary\nMoon Gate\n")
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	for _, path := range []string{"private-folder/01-aster_one.flac", "private-folder/02-stranger.flac"} {
		entry, err := zw.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, "synthetic"); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(dir, "audio.zip")
	write(zipPath, zipped.String())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected transcription", http.StatusBadRequest)
	}))
	defer server.Close()
	cfgPath := filepath.Join(dir, "fixture.env")
	write(cfgPath, fmt.Sprintf("OBSIDIAN_VAULT_PATH=%s\nCAMPAIGNS_DIR=campaigns\nWORK_DIR=work\nQWEN_ASR_URLS=%s\nFFPROBE_PATH=/nonexistent-probe\n", dir, server.URL))
	oldSpeech := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeech })
	speechChunks = func(context.Context, config.Config, model.AudioTrack, string) ([]model.AudioChunk, error) {
		t.Error("speech detection started despite unmatched identity")
		return nil, errors.New("unexpected speech detection")
	}
	assertNames := func(s progressSnapshot) {
		t.Helper()
		if len(s.Speakers) != 2 || s.Speakers[0].Discord != "Aster.One" || s.Speakers[0].CastName != name || s.Speakers[1].Discord != "stranger" || s.Speakers[1].CastName != "" || s.KnownChunks != 0 || s.CompletedChunks != 0 || s.OutputsWritten {
			t.Fatalf("unexpected named status: %+v", s)
		}
	}
	var url string
	var out bytes.Buffer
	var checkedLive bool
	client := &http.Client{Timeout: 3 * time.Second}
	writer := namedStatusOutput(func(p []byte) (int, error) {
		if line, ok := strings.CutPrefix(string(p), "Live progress: "); ok {
			url, _, _ = strings.Cut(line, "\n")
		}
		if strings.Contains(string(p), "FLAC has no matching Cast Discord handle") {
			for _, path := range []string{"/api/progress", "/"} {
				resp, err := client.Get(url + path)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("%s: %s (%v)", path, body, err)
				}
				if path == "/" {
					for _, text := range []string{"'No match'", "name(p.cast_name)", "content.textContent=value"} {
						if !bytes.Contains(body, []byte(text)) {
							t.Fatalf("dashboard missing safe name rendering: %s", text)
						}
					}
					continue
				}
				if bytes.Contains(body, []byte("<img")) || bytes.Contains(body, []byte("private-folder")) || bytes.Contains(body, []byte(".flac")) {
					t.Fatalf("unsafe named status: %s", body)
				}
				var s progressSnapshot
				if err := json.Unmarshal(body, &s); err != nil {
					t.Fatal(err)
				}
				assertNames(s)
			}
			checkedLive = true
		}
		return out.Write(p)
	})
	opt := GenerateOptions{ConfigPath: cfgPath, Campaign: "1 Synthetic", AudioZip: zipPath, OutSRT: filepath.Join(dir, "out.srt"), Session: 2}
	if code := Generate(context.Background(), writer, opt); code != ExitInput || !checkedLive || requests.Load() != 0 {
		t.Fatalf("generate: %d, live checked: %v, requests: %d: %s", code, checkedLive, requests.Load(), &out)
	}
	s, ok, err := cache.ReadJSON[progressSnapshot](filepath.Join(dir, "transcription-progress.json"))
	if err != nil || !ok || s.Phase != "failed" || s.ExitCode == nil || *s.ExitCode != ExitInput {
		t.Fatalf("final receipt: %+v, %v", s, err)
	}
	assertNames(s)
	if _, err := os.Stat(opt.OutSRT); !os.IsNotExist(err) {
		t.Fatalf("unexpected SRT: %v", err)
	}
}

func TestStreamingSchedulerIntegration(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%v", cancelEarly), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			oldSpeech, oldStream := speechChunks, streamSpeechChunks
			t.Cleanup(func() { speechChunks, streamSpeechChunks = oldSpeech, oldStream })
			speechChunks = nil
			tracks := []model.AudioTrack{
				{DiscordHandle: "one", SpeakerName: "One", Duration: 100 * time.Second},
				{DiscordHandle: "two", SpeakerName: "Two", Duration: 100 * time.Second},
				{DiscordHandle: "three", SpeakerName: "Three", Duration: 100 * time.Second},
			}
			lateClips, eof := make(chan struct{}), make(chan struct{})
			producerStarted := make(chan struct{}, 3)
			var activeProducers, activeConsumers, producerEOF atomic.Int32
			streamSpeechChunks = func(ctx context.Context, _ config.Config, tr model.AudioTrack, _ string, emit func(model.AudioChunk) error, scanned func(time.Duration)) error {
				activeProducers.Add(1)
				defer activeProducers.Add(-1)
				producerStarted <- struct{}{}
				scanned(40 * time.Second)
				starts := []int{10, 20, 30}
				if tr.DiscordHandle != "one" {
					select {
					case <-lateClips:
					case <-ctx.Done():
						return ctx.Err()
					}
					starts = []int{1, 2, 3, 4}
					if tr.DiscordHandle == "three" {
						starts = []int{5}
					}
				}
				for i, start := range starts {
					if err := emit(model.AudioChunk{Index: i + 1, Start: time.Duration(start) * time.Second, Duration: 500 * time.Millisecond}); err != nil {
						return err
					}
				}
				select {
				case <-eof:
					producerEOF.Add(1)
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			started := make(chan int, 8)
			release := make(chan struct{}, 2)
			workers := make([]transcriptionWorker, 3)
			for i := range workers {
				workers[i] = transcriptionWorker{Endpoint: fmt.Sprint(i), Client: transcriberFunc(func(ctx context.Context, in transcribe.AudioInput, _ transcribe.Options) ([]model.Segment, error) {
					activeConsumers.Add(1)
					defer activeConsumers.Add(-1)
					started <- i
					select {
					case <-release:
						return []model.Segment{{Speaker: in.Speaker, Text: "speech", End: in.Duration}}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})}
			}
			live := newProgress(time.Now())
			cfg := config.Config{WorkDir: t.TempDir(), VADConcurrency: 3, TranscriptionTrace: true}
			done := make(chan struct{})
			var segs []model.Segment
			var err error
			go func() {
				defer close(done)
				segs, err = transcribeTracksLive(ctx, cfg, workers, "run", tracks, live, "", nil, time.Now(), nil)
			}()
			defer func() { cancel(); <-done }()
			var previous progressSnapshot
			wait := func(predicate func(progressSnapshot) bool) progressSnapshot {
				t.Helper()
				for {
					s, changed := live.snapshot()
					if s.CompletedChunks < previous.CompletedChunks || s.KnownChunks < previous.KnownChunks || s.CompletedChunks > s.KnownChunks || previous.TotalsKnown && (!s.TotalsKnown || s.KnownChunks != previous.KnownChunks) {
						t.Fatalf("unstable totals: %+v -> %+v", previous, s)
					}
					previous = s
					if predicate(s) {
						return s
					}
					select {
					case <-changed:
					case <-done:
						t.Fatalf("scheduler exited early: %v, %+v", err, s)
					case <-ctx.Done():
						t.Fatalf("waiting for scheduler state: %+v", s)
					}
				}
			}
			for range tracks {
				select {
				case <-producerStarted:
				case <-ctx.Done():
					t.Fatal("producer did not start")
				}
			}
			seen := map[int]bool{}
			for range workers {
				select {
				case worker := <-started:
					seen[worker] = true
					if producerEOF.Load() != 0 {
						t.Fatal("dispatch after producer EOF")
					}
				case <-ctx.Done():
					t.Fatal("idle worker not filled before EOF")
				}
			}
			wait(func(s progressSnapshot) bool {
				return s.BusyWorkers == 3 && s.KnownChunks == 3 && s.VADRunning == 3 && !s.TotalsKnown
			})
			if len(seen) != 3 || activeConsumers.Load() != 3 {
				t.Fatalf("not all workers active: %v", seen)
			}
			if cancelEarly {
				cancel()
				<-done
				if !errors.Is(err, context.Canceled) || activeProducers.Load() != 0 || activeConsumers.Load() != 0 {
					t.Fatalf("cancel did not join producers and consumers: %v, %d, %d", err, activeProducers.Load(), activeConsumers.Load())
				}
				return
			}
			release <- struct{}{}
			release <- struct{}{}
			wait(func(s progressSnapshot) bool {
				return s.CompletedChunks == 2 && !s.TotalsKnown && s.ETAStatus == "provisional" && s.ETASeconds != nil && *s.ETASeconds > 0
			})
			close(lateClips)
			wait(func(s progressSnapshot) bool {
				return s.KnownChunks == 8 && s.CompletedChunks == 2 && s.BusyWorkers == 3 && !s.TotalsKnown
			})
			close(eof)
			wait(func(s progressSnapshot) bool {
				return s.TotalsKnown && s.KnownChunks == 8 && s.CompletedChunks == 2 && s.ETAStatus == "estimated" && s.ETASeconds != nil
			})
			close(release)
			<-done
			if err != nil || len(segs) != 8 || activeProducers.Load() != 0 || activeConsumers.Load() != 0 {
				t.Fatalf("scheduler result: %v, %+v", err, segs)
			}
			for i, start := range []int{1, 2, 3, 4, 5, 10, 20, 30} {
				if segs[i].Start != time.Duration(start)*time.Second || segs[i].End != segs[i].Start+500*time.Millisecond {
					t.Fatalf("incorrect positional timing: %+v", segs)
				}
			}
			s, _ := live.snapshot()
			if !s.TotalsKnown || s.KnownChunks != 8 || s.CompletedChunks != 8 || s.QueuedChunks != 0 || s.BusyWorkers != 0 || s.VADPending != 0 || s.ETAStatus != "not available" || s.ETASeconds != nil {
				t.Fatalf("final totals: %+v", s)
			}
			for i, p := range s.Speakers {
				want := []int{3, 4, 1}[i]
				if p.Total != want || p.Current != want || p.Status != "done" || p.VADStatus != "done" || p.Queued != 0 || p.InFlight != 0 {
					t.Fatalf("final speaker: %+v", p)
				}
			}
		})
	}
}
