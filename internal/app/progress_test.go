package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
	"rpg-transcriber/internal/transcribe"
)

// Capture the startup URL without concurrently reading the CLI's output buffer.
type progressOutput struct {
	*bytes.Buffer
	URL chan string
}

func (w progressOutput) Write(p []byte) (int, error) {
	if line, ok := strings.CutPrefix(string(p), "Live progress: "); ok {
		url, _, _ := strings.Cut(line, "\n")
		w.URL <- url
	}
	return w.Buffer.Write(p)
}

func TestProgressRejectsUnsafeAddress(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "[::]:0", "[::1]:0", "localhost:0", ":0", "127.0.0.2:0", "127.0.0.1:http", "127.0.0.1:65536"} {
		if _, srv, err := startProgress(addr, newProgress(time.Now())); err == nil {
			closeProgress(srv)
			t.Fatalf("accepted %q", addr)
		}
	}
}

func TestProgressNamedDashboard(t *testing.T) {
	live := newProgress(time.Now())
	person := speakerProgress{ID: 1, Discord: "synthetic-discord", CastName: "GM <img src=x onerror=alert(1)>", ScannedSeconds: 12.5, DurationSeconds: 60, VADStatus: "detecting speech"}
	unmatched := speakerProgress{ID: 2, VADStatus: "queued speech detection", DurationSeconds: 60}
	eta := int64(120)
	live.update(func(s *progressSnapshot) {
		s.Speakers = []speakerProgress{person, unmatched}
		s.EmptyChunks = 2
		s.GlossaryEchoes = 3
		s.SkippedChunks = 1
		s.VADPending = 2
		s.VADRunning = 1
		s.ETASeconds = &eta
	})
	url, server, err := startProgress("127.0.0.1:0", live)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProgress(server)
	client := &http.Client{Timeout: 5 * time.Second}
	page, err := client.Get(url + "/")
	if err != nil {
		t.Fatal(err)
	}
	html, err := io.ReadAll(page.Body)
	page.Body.Close()
	if err != nil || page.StatusCode != http.StatusOK {
		t.Fatalf("dashboard: %d, %v", page.StatusCode, err)
	}
	for _, label := range []string{
		"Clips processed", "Clips left", "Waiting", "Workers busy", "Retries", "Attempt errors", "Failed clips",
		"No text returned", "Glossary echoes filtered", "Transcript lines", "Character", "Discord", "No match",
		"short section of one audio track sent for transcription", "silence or a missed line", "repeated instead of dialogue",
		"leaving gaps in the transcript", "original audio is untouched", "aria-describedby", "role','tooltip'", "text-decoration:underline dotted",
		"focusout", "Escape", "content.textContent=value",
	} {
		if !bytes.Contains(html, []byte(label)) {
			t.Errorf("dashboard missing %q", label)
		}
	}
	for _, obsolete := range []string{"Chunks processed", "Remaining chunks", "Queued chunks", "Failed attempts", "(VAD)", "CLI", "JSON receipt", "content.title", "replaceChildren", "innerHTML"} {
		if bytes.Contains(html, []byte(obsolete)) {
			t.Errorf("dashboard contains obsolete wording or rendering: %q", obsolete)
		}
	}
	for _, path := range []string{"/", "/api/progress", "/events"} {
		for _, headers := range []map[string]string{
			{"Origin": "https://untrusted.example"},
			{"Origin": "null"},
			{"Origin": "http://127.0.0.1:1"},
			{"Sec-Fetch-Site": "cross-site"},
			{"Sec-Fetch-Site": "same-site"},
		} {
			req, _ := http.NewRequest(http.MethodGet, url+path, nil)
			for key, value := range headers {
				req.Header.Set(key, value)
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusForbidden || res.Header.Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("%s with %v: %d", path, headers, res.StatusCode)
			}
		}
	}
	for _, path := range []string{"/", "/api/progress", "/events"} {
		req, _ := http.NewRequest(http.MethodGet, url+path, nil)
		if path == "/" {
			req.Header.Set("Sec-Fetch-Site", "none")
		} else {
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set("Origin", url)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK || res.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" || res.Header.Get("Cache-Control") != "no-store" {
			res.Body.Close()
			t.Fatalf("same-origin %s: %d", path, res.StatusCode)
		}
		if path == "/" {
			res.Body.Close()
			continue
		}
		var s progressSnapshot
		if path == "/events" {
			line, readErr := bufio.NewReader(res.Body).ReadString('\n')
			if readErr != nil {
				res.Body.Close()
				t.Fatal(readErr)
			}
			if strings.Contains(line, "<img") {
				res.Body.Close()
				t.Fatal("unescaped character name in event stream")
			}
			err = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &s)
		} else {
			err = json.NewDecoder(res.Body).Decode(&s)
		}
		res.Body.Close()
		if err != nil || len(s.Speakers) != 2 || s.Speakers[0] != person || s.Speakers[1] != unmatched || s.EmptyChunks != 2 || s.GlossaryEchoes != 3 || s.SkippedChunks != 1 || s.VADPending != 2 || s.VADRunning != 1 || s.TotalsKnown || s.ETASeconds == nil || *s.ETASeconds != eta {
			t.Fatalf("%s: %+v, %v", path, s, err)
		}
	}
}

func TestLiveProgress(t *testing.T) {
	for _, outcome := range []string{"completed", "failed", "stopped"} {
		t.Run(outcome, func(t *testing.T) {
			start := time.Now()
			live := newProgress(start)
			url, server, err := startProgress("127.0.0.1:0", live)
			if err != nil {
				t.Fatal(err)
			}
			defer closeProgress(server)
			client := &http.Client{Timeout: 5 * time.Second}
			for _, path := range []string{"/", "/api/progress", "/events"} {
				for _, method := range []string{http.MethodPost, http.MethodGet} {
					req, _ := http.NewRequest(method, url+path, nil)
					want := http.StatusMethodNotAllowed
					if method == http.MethodGet {
						req.Host = "untrusted.example"
						want = http.StatusForbidden
					}
					res, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					res.Body.Close()
					if res.StatusCode != want {
						t.Fatalf("%s %s returned %d, want %d", method, path, res.StatusCode, want)
					}
				}
			}
			res, err := client.Get(url + "/")
			if err != nil {
				t.Fatal(err)
			}
			html, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || !bytes.Contains(html, []byte("Transcription progress")) || !bytes.Contains(html, []byte("EventSource('/events')")) {
				t.Fatalf("dashboard not served: %v", err)
			}
			stream, err := client.Get(url + "/events")
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Body.Close()
			scanner := bufio.NewScanner(stream.Body)
			next := func() progressSnapshot {
				t.Helper()
				for scanner.Scan() {
					if data, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
						var s progressSnapshot
						if err := json.Unmarshal([]byte(data), &s); err != nil {
							t.Fatal(err)
						}
						for _, secret := range []string{"SECRET", "private.example", "<script>", "private.wav"} {
							if strings.Contains(data, secret) {
								t.Fatalf("private data in stream: %s", data)
							}
						}
						return s
					}
				}
				t.Fatalf("stream ended before snapshot: %v", scanner.Err())
				return progressSnapshot{}
			}
			if s := next(); s.Phase != "preparing" || s.FinishedAt != nil {
				t.Fatalf("initial: %+v", s)
			}
			old := speechChunks
			t.Cleanup(func() { speechChunks = old })
			speechChunks = func(context.Context, config.Config, model.AudioTrack, string) ([]model.AudioChunk, error) {
				return []model.AudioChunk{{Index: 1, Path: "private.wav", Duration: time.Second}}, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			worker := transcriptionWorker{Endpoint: "https://private.example/SECRET", Client: transcriberFunc(func(ctx context.Context, _ transcribe.AudioInput, _ transcribe.Options) ([]model.Segment, error) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
				}
				if outcome == "failed" {
					return nil, errors.New("SECRET private.wav")
				}
				return []model.Segment{{Text: "SECRET"}}, nil
			})}
			done := make(chan error, 1)
			go func() {
				_, err := transcribeTracksLive(ctx, config.Config{WorkDir: t.TempDir(), VADConcurrency: 1, TranscriptionMaxChunkFailures: 1}, []transcriptionWorker{worker}, "run", []model.AudioTrack{{SpeakerName: "Synthetic Character", DiscordHandle: "synthetic-discord"}}, live, "", nil, start, nil)
				done <- err
			}()
			for {
				s := next()
				if s.BusyWorkers == 1 && s.TotalsKnown {
					if s.Workers[0].Status != "busy" || s.KnownChunks != 1 || s.CompletedChunks != 0 {
						t.Fatalf("live: %+v", s)
					}
					break
				}
			}
			var readers sync.WaitGroup
			for i := 0; i < 8; i++ {
				readers.Add(1)
				go func() {
					defer readers.Done()
					for j := 0; j < 8; j++ {
						res, err := client.Get(url + "/api/progress")
						if err != nil {
							t.Error(err)
							return
						}
						var s progressSnapshot
						err = json.NewDecoder(res.Body).Decode(&s)
						res.Body.Close()
						if err != nil || s.KnownChunks != 1 || s.CompletedChunks > s.KnownChunks {
							t.Errorf("invalid concurrent snapshot: %+v %v", s, err)
						}
					}
				}()
			}
			if outcome == "stopped" {
				cancel()
			} else {
				close(release)
			}
			err = <-done
			code := 0
			reason := ""
			if outcome == "failed" {
				if err == nil {
					t.Fatal("expected failure")
				}
				code = ExitDependency
			} else if outcome == "stopped" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation: %v", err)
				}
				code = ExitStopped
				reason = "cancelled"
			} else if err != nil {
				t.Fatal(err)
			}
			final := live.finalSnapshot(code, reason, code == 0)
			readers.Wait()
			live.update(func(s *progressSnapshot) { *s = final })
			shutdownDone := make(chan struct{})
			go func() { closeProgress(server); close(shutdownDone) }()
			defer func() { <-shutdownDone }()
			for {
				s := next()
				if s.FinishedAt != nil {
					if s.Phase != outcome || s.ExitCode == nil || *s.ExitCode != code || s.OutputsWritten != (code == 0) {
						t.Fatalf("terminal: %+v", s)
					}
					if outcome == "completed" && s.CompletedChunks != 1 || outcome == "failed" && s.Failures != 1 {
						t.Fatalf("terminal counts: %+v", s)
					}
					break
				}
			}
			if scanner.Scan() && scanner.Text() != "" {
				t.Fatalf("unexpected stream data after terminal: %s", scanner.Text())
			}
			if scanner.Scan() || scanner.Err() != nil {
				t.Fatalf("stream didn't end cleanly: %v", scanner.Err())
			}
		})
	}
}

func TestGenerateProgressReceiptOnStartupFailure(t *testing.T) {
	dir := t.TempDir()
	opt := GenerateOptions{ConfigPath: filepath.Join(dir, "missing.env"), OutSRT: filepath.Join(dir, "out.srt")}
	var out bytes.Buffer
	if code := Generate(context.Background(), &out, opt); code != ExitInput {
		t.Fatalf("exit %d: %s", code, &out)
	}
	if !strings.HasPrefix(out.String(), "Live progress: http://127.0.0.1:") {
		t.Fatalf("URL not printed first: %s", &out)
	}
	s, ok, err := cache.ReadJSON[progressSnapshot](filepath.Join(dir, "transcription-progress.json"))
	if err != nil || !ok || s.Phase != "failed" || s.FinishedAt == nil || s.ExitCode == nil || *s.ExitCode != ExitInput || s.OutputsWritten {
		t.Fatalf("receipt: %+v %v", s, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "transcription-progress.md")); !os.IsNotExist(err) {
		t.Fatalf("legacy progress file: %v", err)
	}
}
