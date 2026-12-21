package app

import (
	"context"
	"encoding/json"
	"errors"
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

type transcriberFunc func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error)

func (f transcriberFunc) Transcribe(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
	return f(ctx, input, opts)
}

func TestEndpointCooldownDurationProgressionCapsAtTwoMinutes(t *testing.T) {
	want := []time.Duration{
		time.Second,
		3 * time.Second,
		5 * time.Second,
		10 * time.Second,
		15 * time.Second,
		30 * time.Second,
		time.Minute,
		90 * time.Second,
		2 * time.Minute,
		2 * time.Minute,
	}
	for step, wantDuration := range want {
		if got := endpointCooldownDuration(step); got != wantDuration {
			t.Fatalf("endpointCooldownDuration(%d)=%s, want %s", step, got, wantDuration)
		}
	}
}

func TestEndpointCooldownIgnoresFailuresDispatchedBeforeCooldownExpiry(t *testing.T) {
	start := time.Unix(100, 0)
	cooldown := &endpointCooldown{}
	cooled, _ := cooldown.recordFailure(start, start.Add(-2*time.Second), 2)
	if cooled {
		t.Fatal("first failure started cooldown")
	}
	cooled, duration := cooldown.recordFailure(start.Add(10*time.Millisecond), start.Add(-time.Second), 2)
	if !cooled || duration != time.Second {
		t.Fatalf("cooldown start=(%v, %s), want (true, 1s)", cooled, duration)
	}
	firstUntil := cooldown.until

	cooled, _ = cooldown.recordFailure(firstUntil.Add(100*time.Millisecond), firstUntil.Add(-100*time.Millisecond), 2)
	if cooled {
		t.Fatal("old in-flight failure started next cooldown")
	}
	if cooldown.consecutiveFailures != 0 {
		t.Fatalf("consecutiveFailures=%d, want 0", cooldown.consecutiveFailures)
	}

	cooled, _ = cooldown.recordFailure(firstUntil.Add(200*time.Millisecond), firstUntil.Add(50*time.Millisecond), 2)
	if cooled {
		t.Fatal("first post-cooldown failure started cooldown")
	}
	cooled, duration = cooldown.recordFailure(firstUntil.Add(300*time.Millisecond), firstUntil.Add(250*time.Millisecond), 2)
	if !cooled || duration != 3*time.Second {
		t.Fatalf("second cooldown start=(%v, %s), want (true, 3s)", cooled, duration)
	}
}

func TestEndpointCooldownFailureThresholdUsesEndpointWorkerCount(t *testing.T) {
	workers := []transcriptionWorker{
		{Endpoint: "local"},
		{Endpoint: "second"},
		{Endpoint: "second"},
		{Endpoint: "second"},
	}
	if got, want := endpointCooldownFailureThreshold(transcriptionWorkerEndpointKey(workers[1]), workers), 6; got != want {
		t.Fatalf("second threshold=%d, want %d", got, want)
	}
	if got, want := endpointCooldownFailureThreshold("missing", nil), 2; got != want {
		t.Fatalf("missing-endpoint threshold=%d, want %d", got, want)
	}
}

func TestTranscriptionWorkers(t *testing.T) {
	cfg := config.Config{LocalASRURLs: []string{"http://127.0.0.1:8080", "http://127.0.0.1:8081"}}
	workers := transcriptionWorkers(cfg, "Aster")
	if len(workers) != 2 {
		t.Fatal(workers)
	}
	for i, w := range workers {
		q, ok := w.Client.(transcribe.LocalASR)
		if !ok || q.Endpoint != cfg.LocalASRURLs[i] || q.Context != "Aster" || w.Endpoint != q.Endpoint {
			t.Fatal(w)
		}
	}
}

func TestTranscribeTracksStartsVADForAllSpeakersBeforeASR(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	tracks := []model.AudioTrack{
		{DiscordHandle: "one", SpeakerName: "One"},
		{DiscordHandle: "two", SpeakerName: "Two"},
		{DiscordHandle: "three", SpeakerName: "Three"},
	}
	var vadStarted int32
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		atomic.AddInt32(&vadStarted, 1)
		time.Sleep(25 * time.Millisecond)
		p := filepath.Join(dir, tr.DiscordHandle+".wav")
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			return nil, err
		}
		return []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}, nil
	}

	var asrStarted int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.StoreInt32(&asrStarted, atomic.LoadInt32(&vadStarted))
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer server.Close()

	live := newProgress(time.Now())
	cfg := config.Config{TranscriptionRetryAttempts: 1, TranscriptionMaxChunkFailures: 3, VADConcurrency: len(tracks), WorkDir: dir}
	workers := transcriptionWorkers(config.Config{LocalASRURLs: []string{server.URL}}, "")
	segs, err := transcribeTracksLive(context.Background(), cfg, workers, "run", tracks, live, "", nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != len(tracks) {
		t.Fatalf("segments=%d, want %d", len(segs), len(tracks))
	}
	if atomic.LoadInt32(&asrStarted) != int32(len(tracks)) {
		t.Fatalf("asr started after %d VAD starts, want %d", asrStarted, len(tracks))
	}
	snapshot, _ := live.snapshot()
	if len(snapshot.Workers) != 1 || snapshot.CompletedChunks != len(tracks) || !snapshot.TotalsKnown {
		t.Fatalf("invalid final scheduler snapshot: %+v", snapshot)
	}
	for _, worker := range snapshot.Workers {
		if worker.Provider != config.QwenProvider || worker.Status != "idle" || worker.Retries != 0 || worker.Failures != 0 {
			t.Fatalf("invalid worker: %+v", worker)
		}
	}
}

func TestTranscribeTracksReportsVADReadyWhileASRRuns(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() {
		speechChunks = oldSpeechChunks
	})

	dir := t.TempDir()
	tracks := []model.AudioTrack{
		{DiscordHandle: "one", SpeakerName: "One"},
		{DiscordHandle: "two", SpeakerName: "Two"},
		{DiscordHandle: "three", SpeakerName: "Three"},
	}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		time.Sleep(10 * time.Millisecond)
		p := filepath.Join(dir, tr.DiscordHandle+".wav")
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			return nil, err
		}
		return []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}, nil
	}

	asrStarted := make(chan struct{})
	unblockASR := make(chan struct{})
	unblockClosed := false
	defer func() {
		if !unblockClosed {
			close(unblockASR)
		}
	}()
	var closedStarted int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.CompareAndSwapInt32(&closedStarted, 0, 1) {
			close(asrStarted)
		}
		<-unblockASR
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer server.Close()

	live := newProgress(time.Now())
	cfg := config.Config{TranscriptionRetryAttempts: 1, TranscriptionMaxChunkFailures: 3, VADConcurrency: len(tracks), WorkDir: dir}
	workers := transcriptionWorkers(config.Config{LocalASRURLs: []string{server.URL}}, "")
	done := make(chan error, 1)
	go func() {
		_, err := transcribeTracksLive(context.Background(), cfg, workers, "run", tracks, live, "", nil, time.Now(), nil)
		done <- err
	}()

	select {
	case <-asrStarted:
	case <-time.After(time.Second):
		t.Fatal("asr did not start")
	}
	deadline := time.Now().Add(time.Second)
	for {
		snapshot, _ := live.snapshot()
		if snapshot.BusyWorkers == 1 && len(snapshot.Workers) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("progress did not report busy workers while asr was blocked: %+v", snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(unblockASR)
	unblockClosed = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTranscribeTracksReportsEstimatedRemainingAfterVADComplete(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() {
		speechChunks = oldSpeechChunks
	})

	dir := t.TempDir()
	for i := 1; i <= 2; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("chunk-%d.wav", i)), []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		return []model.AudioChunk{
			{Path: filepath.Join(dir, "chunk-1.wav"), Index: 1, Duration: time.Second},
			{Path: filepath.Join(dir, "chunk-2.wav"), Index: 2, Duration: time.Second},
		}, nil
	}

	secondStarted := make(chan struct{})
	unblockSecond := make(chan struct{})
	unblockClosed := false
	defer func() {
		if !unblockClosed {
			close(unblockSecond)
		}
	}()
	var hits int32
	workers := []transcriptionWorker{{Endpoint: "worker", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
		hit := atomic.AddInt32(&hits, 1)
		if hit == 2 {
			close(secondStarted)
			<-unblockSecond
		}
		return []model.Segment{{Text: "ok"}}, nil
	})}}
	live := newProgress(time.Now())
	done := make(chan error, 1)
	go func() {
		_, err := transcribeTracksLive(context.Background(), config.Config{VADConcurrency: 1, WorkDir: dir, TranscriptionMaxChunkFailures: 3}, workers, "run", []model.AudioTrack{{DiscordHandle: "speaker", SpeakerName: "Speaker"}}, live, "", nil, time.Now(), nil)
		done <- err
	}()

	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second chunk did not start")
	}
	deadline := time.Now().Add(time.Second)
	for {
		snapshot, _ := live.snapshot()
		if snapshot.TotalsKnown && snapshot.ETASeconds != nil && snapshot.ETAStatus == "estimated" && snapshot.CompletedChunks == 1 && snapshot.KnownChunks == 2 {
			break
		}
		if time.Now().After(deadline) {
			close(unblockSecond)
			unblockClosed = true
			t.Fatalf("progress did not report estimated remaining after VAD completed: %+v", snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(unblockSecond)
	unblockClosed = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTranscribeTracksStopFileDrainsActiveWorker(t *testing.T) {
	oldSpeechChunks := speechChunks
	oldStopPoll := stopPollInterval
	t.Cleanup(func() {
		speechChunks = oldSpeechChunks
		stopPollInterval = oldStopPoll
	})
	stopPollInterval = 10 * time.Millisecond

	dir := t.TempDir()
	for i := 1; i <= 2; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("chunk-%d.wav", i)), []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		return []model.AudioChunk{
			{Path: filepath.Join(dir, "chunk-1.wav"), Index: 1, Duration: time.Second},
			{Path: filepath.Join(dir, "chunk-2.wav"), Index: 2, Duration: time.Second},
		}, nil
	}

	started := make(chan struct{})
	unblock := make(chan struct{})
	var hits int32
	workers := []transcriptionWorker{{Endpoint: "worker", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
		hit := atomic.AddInt32(&hits, 1)
		if hit == 1 {
			close(started)
			<-unblock
		}
		return []model.Segment{{Text: "ok"}}, nil
	})}}
	live := newProgress(time.Now())
	progressPath := filepath.Join(dir, "progress.json")
	done := make(chan error, 1)
	go func() {
		_, err := transcribeTracksLive(context.Background(), config.Config{VADConcurrency: 1, WorkDir: dir, TranscriptionMaxChunkFailures: 3}, workers, "run", []model.AudioTrack{{DiscordHandle: "speaker", SpeakerName: "Speaker"}}, live, StopPath(progressPath), nil, time.Now(), nil)
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first chunk did not start")
	}
	if _, err := RequestStop(progressPath); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("transcription stopped before active worker drained: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(unblock)
	err := <-done
	var stopped stoppedError
	if !errors.As(err, &stopped) || stopped.reason != "stop file" {
		t.Fatalf("err=%T %v, want stop file stoppedError", err, err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("worker hits=%d, want only active chunk drained", got)
	}
	snapshot, _ := live.snapshot()
	if snapshot.Phase != "draining" || snapshot.CompletedChunks != 1 || snapshot.KnownChunks != 2 || snapshot.BusyWorkers != 0 || snapshot.StopReason != "stop file" {
		t.Fatalf("drained snapshot: %+v", snapshot)
	}
}

func TestTranscribeTracksReportsQueuedAndRunningVAD(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() {
		speechChunks = oldSpeechChunks
	})

	dir := t.TempDir()
	tracks := []model.AudioTrack{
		{DiscordHandle: "one", SpeakerName: "One"},
		{DiscordHandle: "two", SpeakerName: "Two"},
	}
	unblockVAD := make(chan struct{})
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		<-unblockVAD
		p := filepath.Join(dir, tr.DiscordHandle+".wav")
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			return nil, err
		}
		return []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}, nil
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer server.Close()

	live := newProgress(time.Now())
	cfg := config.Config{VADConcurrency: 1, TranscriptionRetryAttempts: 1, TranscriptionMaxChunkFailures: 3, WorkDir: dir}
	workers := transcriptionWorkers(config.Config{LocalASRURLs: []string{server.URL}}, "")
	done := make(chan error, 1)
	go func() {
		_, err := transcribeTracksLive(context.Background(), cfg, workers, "run", tracks, live, "", nil, time.Now(), nil)
		done <- err
	}()

	deadline := time.Now().Add(time.Second)
	for {
		snapshot, _ := live.snapshot()
		if snapshot.VADRunning == 1 && snapshot.VADPending == 2 && !snapshot.TotalsKnown && snapshot.ETASeconds == nil && snapshot.ETAStatus == "waiting for VAD" {
			break
		}
		if time.Now().After(deadline) {
			close(unblockVAD)
			t.Fatalf("progress did not show queued and running VAD: %+v", snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(unblockVAD)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTranscribeTracksWritesSchedulerTraceWhenEnabled(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	live := newProgress(time.Now())
	track := model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}
	for i := 1; i <= 2; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("chunk-%d.wav", i)), []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		return []model.AudioChunk{
			{Path: filepath.Join(dir, "chunk-1.wav"), Index: 1, Duration: time.Second},
			{Path: filepath.Join(dir, "chunk-2.wav"), Index: 2, Duration: 2 * time.Second},
		}, nil
	}
	workers := []transcriptionWorker{{Endpoint: "worker", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
		return []model.Segment{{Text: input.Duration.String()}}, nil
	})}}
	segs, err := transcribeTracksLive(context.Background(), config.Config{TranscriptionTrace: true, VADConcurrency: 1, WorkDir: dir, TranscriptionMaxChunkFailures: 3}, workers, "run", []model.AudioTrack{track}, live, "", nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 {
		t.Fatalf("segments=%d, want 2", len(segs))
	}
	traceData, err := os.ReadFile(filepath.Join(dir, "run", "scheduler-trace.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	traceText := string(traceData)
	for _, want := range []string{"elapsed_ms\tevent", "\tstart\t", "\tvad_start\t", "\tvad_done\t", "\tenqueue_track\t", "\tdispatch\t", "\tcomplete\t", "\tfinish\t"} {
		if !strings.Contains(traceText, want) {
			t.Fatalf("trace missing %q:\n%s", want, traceText)
		}
	}
}

func TestTranscribeTracksStartsASRBeforeAllVADFinishes(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	tracks := []model.AudioTrack{
		{DiscordHandle: "fast", SpeakerName: "Fast"},
		{DiscordHandle: "slow", SpeakerName: "Slow"},
	}
	unblockSlowVAD := make(chan struct{})
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		if tr.DiscordHandle == "slow" {
			<-unblockSlowVAD
		}
		p := filepath.Join(dir, tr.DiscordHandle+".wav")
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			return nil, err
		}
		return []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}, nil
	}

	asrStarted := make(chan struct{})
	var closedStarted int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.CompareAndSwapInt32(&closedStarted, 0, 1) {
			close(asrStarted)
		}
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer server.Close()

	live := newProgress(time.Now())
	cfg := config.Config{TranscriptionRetryAttempts: 1, TranscriptionMaxChunkFailures: 3, VADConcurrency: len(tracks), WorkDir: dir}
	workers := transcriptionWorkers(config.Config{LocalASRURLs: []string{server.URL}}, "")
	done := make(chan error, 1)
	go func() {
		_, err := transcribeTracksLive(context.Background(), cfg, workers, "run", tracks, live, "", nil, time.Now(), nil)
		done <- err
	}()

	select {
	case <-asrStarted:
	case <-time.After(time.Second):
		close(unblockSlowVAD)
		t.Fatal("asr did not start before slow VAD finished")
	}
	close(unblockSlowVAD)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTranscribeTracksDispatchesReadySpeakersWhileAnotherSpeakerRuns(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	live := newProgress(time.Now())
	tracks := []model.AudioTrack{
		{DiscordHandle: "a", SpeakerName: "A"},
		{DiscordHandle: "b", SpeakerName: "B"},
	}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		p := filepath.Join(dir, tr.DiscordHandle+".wav")
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			return nil, err
		}
		return []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}, nil
	}

	aStarted := make(chan struct{})
	bStarted := make(chan struct{})
	unblockA := make(chan struct{})
	var closedA, closedB int32
	workers := []transcriptionWorker{
		{Endpoint: "worker-a", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
			if input.Speaker == "A" && atomic.CompareAndSwapInt32(&closedA, 0, 1) {
				close(aStarted)
				<-unblockA
			}
			if input.Speaker == "B" && atomic.CompareAndSwapInt32(&closedB, 0, 1) {
				close(bStarted)
			}
			return []model.Segment{{Text: input.Speaker}}, nil
		})},
		{Endpoint: "worker-b", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
			if input.Speaker == "A" && atomic.CompareAndSwapInt32(&closedA, 0, 1) {
				close(aStarted)
				<-unblockA
			}
			if input.Speaker == "B" && atomic.CompareAndSwapInt32(&closedB, 0, 1) {
				close(bStarted)
			}
			return []model.Segment{{Text: input.Speaker}}, nil
		})},
	}

	done := make(chan error, 1)
	go func() {
		_, err := transcribeTracksLive(context.Background(), config.Config{VADConcurrency: len(tracks), WorkDir: dir, TranscriptionMaxChunkFailures: 3}, workers, "run", tracks, live, "", nil, time.Now(), nil)
		done <- err
	}()
	select {
	case <-aStarted:
	case <-time.After(time.Second):
		close(unblockA)
		t.Fatal("speaker A did not start")
	}
	select {
	case <-bStarted:
	case <-time.After(time.Second):
		close(unblockA)
		t.Fatal("speaker B did not start while speaker A was still running")
	}
	close(unblockA)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTranscribeTracksCoolsDownSecondEndpointAfterRepeated429s(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	live := newProgress(time.Now())
	track := model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}
	var chunks []model.AudioChunk
	for i := 1; i <= 12; i++ {
		p := filepath.Join(dir, fmt.Sprintf("chunk-%d.wav", i))
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, model.AudioChunk{Path: p, Index: i, Duration: time.Second})
	}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		return chunks, nil
	}
	var secondHits int32
	workers := []transcriptionWorker{{Endpoint: "local", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
		time.Sleep(10 * time.Millisecond)
		return []model.Segment{{Text: "local"}}, nil
	})}}
	secondWorker := transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
		atomic.AddInt32(&secondHits, 1)
		return nil, transcribe.HTTPStatusError{Provider: config.QwenProvider, Speaker: "Speaker", StatusCode: 429, Body: `{"detail":"Model busy, retry later"}`}
	})
	const secondWorkers = 2
	for i := 0; i < secondWorkers; i++ {
		workers = append(workers, transcriptionWorker{Endpoint: "second", Client: secondWorker})
	}
	if got, want := endpointCooldownFailureThreshold(transcriptionWorkerEndpointKey(workers[1]), workers), secondWorkers*endpointCooldownTriggerMultiplier; got != want {
		t.Fatalf("cooldown threshold=%d, want %d", got, want)
	}
	cfg := config.Config{TranscriptionTrace: true, VADConcurrency: 1, WorkDir: dir, TranscriptionRetryAttempts: 0, TranscriptionMaxChunkFailures: 100}
	segs, err := transcribeTracksLive(context.Background(), cfg, workers, "run", []model.AudioTrack{track}, live, "", nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != len(chunks) {
		t.Fatalf("segments=%d, want %d", len(segs), len(chunks))
	}
	if got := atomic.LoadInt32(&secondHits); got >= int32(len(chunks)) {
		t.Fatalf("second hits=%d, cooldown did not stop second from consuming queue", got)
	}
	traceData, err := os.ReadFile(filepath.Join(dir, "run", "scheduler-trace.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	traceText := string(traceData)
	if !strings.Contains(traceText, "\tendpoint_cooldown_start\t") {
		t.Fatalf("trace missing endpoint cooldown start:\n%s", traceData)
	}
	if got := strings.Count(traceText, "\tendpoint_cooldown_start\t"); got != 1 {
		t.Fatalf("cooldown starts=%d, want 1:\n%s", got, traceText)
	}
	snapshot, _ := live.snapshot()
	for _, worker := range snapshot.Workers[1:] {
		if worker.Provider != "qwen3-asr" || worker.Status != "cooldown" || worker.CooldownSeconds <= 0 {
			t.Fatalf("missing cooldown: %+v", worker)
		}
	}
}

func TestTranscribeTracksDoesNotDisableSharedEndpointWorker(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	live := newProgress(time.Now())
	track := model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}
	var chunks []model.AudioChunk
	for i := 1; i <= 3; i++ {
		p := filepath.Join(dir, fmt.Sprintf("chunk-%d.wav", i))
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, model.AudioChunk{Path: p, Index: i, Duration: time.Second})
	}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		return chunks, nil
	}

	var badHits, goodHits int32
	workers := []transcriptionWorker{
		{Endpoint: "http://127.0.0.1:8000", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
			atomic.AddInt32(&badHits, 1)
			return nil, errors.New("backend bad")
		})},
		{Endpoint: "http://127.0.0.1:8000", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
			atomic.AddInt32(&goodHits, 1)
			return []model.Segment{{Text: "ok"}}, nil
		})},
	}
	cfg := config.Config{TranscriptionTrace: true, VADConcurrency: 1, WorkDir: dir, TranscriptionRetryAttempts: 0, TranscriptionMaxChunkFailures: 1}
	segs, err := transcribeTracksLive(context.Background(), cfg, workers, "run", []model.AudioTrack{track}, live, "", nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != len(chunks) {
		t.Fatalf("segments=%d, want %d", len(segs), len(chunks))
	}
	if atomic.LoadInt32(&badHits) == 0 || atomic.LoadInt32(&goodHits) != int32(len(chunks)) {
		t.Fatalf("badHits=%d goodHits=%d, want bad>0 good=%d", badHits, goodHits, len(chunks))
	}
	logData, err := os.ReadFile(transcriptionErrorLogPath(cfg, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logData), "\tdisabled\t") {
		t.Fatalf("shared endpoint worker was disabled:\n%s", logData)
	}
	if !strings.Contains(string(logData), "\tdegraded\t") {
		t.Fatalf("error log missing degraded status:\n%s", logData)
	}
}

func TestTranscribeTracksSkipsRepeatedTextChunkAfterEndpointsRejectIt(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	live := newProgress(time.Now())
	badPath := filepath.Join(dir, "bad.wav")
	goodPath := filepath.Join(dir, "good.wav")
	if err := os.WriteFile(badPath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodPath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	chunks := []model.AudioChunk{{Path: badPath, Index: 1, Duration: time.Second}, {Path: goodPath, Index: 2, Duration: time.Second}}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		return chunks, nil
	}

	repeatedErr := transcribe.RepeatedTextError{Source: "test response", Word: "blah", Count: 8}
	var localBadHits, secondBadHits int32
	workers := []transcriptionWorker{
		{Endpoint: "http://127.0.0.1:8001", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
			if input.Path == badPath {
				atomic.AddInt32(&localBadHits, 1)
				return nil, repeatedErr
			}
			return []model.Segment{{Text: "local good"}}, nil
		})},
		{Endpoint: "http://127.0.0.1:8002", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
			if input.Path == badPath {
				atomic.AddInt32(&secondBadHits, 1)
				return nil, repeatedErr
			}
			return []model.Segment{{Text: "second good"}}, nil
		})},
	}

	cfg := config.Config{TranscriptionTrace: true, VADConcurrency: 1, WorkDir: dir, TranscriptionRetryAttempts: 0, TranscriptionMaxChunkFailures: 1}
	segs, err := transcribeTracksLive(context.Background(), cfg, workers, "run", []model.AudioTrack{{DiscordHandle: "speaker", SpeakerName: "Speaker"}}, live, "", nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || !strings.Contains(segs[0].Text, "good") {
		t.Fatalf("segments=%+v, want one good segment", segs)
	}
	if atomic.LoadInt32(&localBadHits) != 1 || atomic.LoadInt32(&secondBadHits) != 1 {
		t.Fatalf("localBadHits=%d secondBadHits=%d, want 1/1", localBadHits, secondBadHits)
	}
	logData, err := os.ReadFile(transcriptionErrorLogPath(cfg, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "content-rejected") || !strings.Contains(string(logData), "skipped-content") {
		t.Fatalf("error log missing content skip details:\n%s", logData)
	}
	snapshot, _ := live.snapshot()
	if snapshot.SkippedChunks != 1 || snapshot.Speakers[0].Skipped != 1 {
		t.Fatalf("progress missing skipped chunk count: %+v", snapshot)
	}
	traceData, err := os.ReadFile(filepath.Join(dir, "run", "scheduler-trace.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(traceData), "\tskip_content\t") {
		t.Fatalf("trace missing skip_content:\n%s", traceData)
	}
}

func TestTranscribeTracksSkipsNoTranscriptionChunk(t *testing.T) {
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	live := newProgress(time.Now())
	badPath := filepath.Join(dir, "empty.wav")
	goodPath := filepath.Join(dir, "good.wav")
	if err := os.WriteFile(badPath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodPath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	chunks := []model.AudioChunk{{Path: badPath, Index: 41, Duration: time.Second}, {Path: goodPath, Index: 42, Duration: time.Second}}
	speechChunks = func(ctx context.Context, cfg config.Config, tr model.AudioTrack, outDir string) ([]model.AudioChunk, error) {
		return chunks, nil
	}

	var emptyHits int32
	workers := []transcriptionWorker{{Endpoint: "http://127.0.0.1:8001", Client: transcriberFunc(func(ctx context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
		if input.Path == badPath {
			atomic.AddInt32(&emptyHits, 1)
			return nil, transcribe.NoTranscriptionError{Source: "test response", Reason: "had no text or segments"}
		}
		return []model.Segment{{Text: "after empty"}}, nil
	})}}

	cfg := config.Config{TranscriptionTrace: true, VADConcurrency: 1, WorkDir: dir, TranscriptionRetryAttempts: 0, TranscriptionMaxChunkFailures: 1}
	var turns []contextualTurn
	segs, err := transcribeTracksLive(context.Background(), cfg, workers, "run", []model.AudioTrack{{DiscordHandle: "speaker", SpeakerName: "Speaker"}}, live, "", nil, time.Now(), &turns)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 || !turns[0].Skipped || turns[0].ChunkIndex != 41 || turns[1].Skipped || turns[1].ChunkIndex != 42 || turns[1].Primary != "after empty" {
		t.Fatalf("review turns: %+v", turns)
	}
	if len(segs) != 1 || segs[0].Text != "after empty" {
		t.Fatalf("segments=%+v, want one good segment", segs)
	}
	if atomic.LoadInt32(&emptyHits) != 1 {
		t.Fatalf("empty hits=%d, want 1", emptyHits)
	}
	logData, err := os.ReadFile(transcriptionErrorLogPath(cfg, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "skipped-content") || !strings.Contains(string(logData), "had no text or segments") {
		t.Fatalf("error log missing no-transcription skip details:\n%s", logData)
	}
	snapshot, _ := live.snapshot()
	if snapshot.SkippedChunks != 1 || snapshot.Speakers[0].Skipped != 1 {
		t.Fatalf("progress missing skipped chunk count: %+v", snapshot)
	}
}

func TestTranscribeTracksCompletesSuccessfulEmptyChunk(t *testing.T) {
	for _, reviewEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("review=%t", reviewEnabled), func(t *testing.T) {
			testTranscribeTracksEmptyAndEcho(t, reviewEnabled)
		})
	}
}

func testTranscribeTracksEmptyAndEcho(t *testing.T, reviewEnabled bool) {
	t.Helper()
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })

	dir := t.TempDir()
	live := newProgress(time.Now())
	chunks := []model.AudioChunk{
		{Path: filepath.Join(dir, "empty.wav"), Index: 1, Duration: time.Second},
		{Path: filepath.Join(dir, "speech.wav"), Index: 2, Start: time.Second, Duration: time.Second},
		{Path: filepath.Join(dir, "echo.wav"), Index: 3, Start: 2 * time.Second, Duration: time.Second},
		{Path: filepath.Join(dir, "error.wav"), Index: 4, Start: 3 * time.Second, Duration: time.Second},
	}
	speechChunks = func(context.Context, config.Config, model.AudioTrack, string) ([]model.AudioChunk, error) {
		return chunks, nil
	}
	workers := []transcriptionWorker{{Endpoint: "http://127.0.0.1:8001", Client: transcriberFunc(func(_ context.Context, input transcribe.AudioInput, opts transcribe.Options) ([]model.Segment, error) {
		if opts.Review == nil {
			return nil, errors.New("missing review evidence")
		}
		switch input.Path {
		case chunks[0].Path:
			opts.Review.ReviewReason = "empty_speech"
			return nil, nil
		case chunks[1].Path:
			return []model.Segment{{Text: "ordinary speech"}}, nil
		case chunks[2].Path:
			opts.Review.Primary = "private glossary text"
			opts.Review.ReviewReason = "glossary_echo"
			return nil, nil
		default:
			return nil, transcribe.NoTranscriptionError{Source: "test response", Reason: "had no text or segments"}
		}
	})}}
	cfg := config.Config{TranscriptionTrace: true, VADConcurrency: 1, WorkDir: dir, TranscriptionMaxChunkFailures: 1}
	var turns []contextualTurn
	var review *[]contextualTurn
	if reviewEnabled {
		review = &turns
	}
	segs, err := transcribeTracksLive(context.Background(), cfg, workers, "run", []model.AudioTrack{{DiscordHandle: "speaker", SpeakerName: "Speaker"}}, live, "", nil, time.Now(), review)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].Text != "ordinary speech" || segs[0].Start != time.Second {
		t.Fatalf("segments: %+v", segs)
	}
	if reviewEnabled && (len(turns) != 4 || turns[0].ChunkIndex != 1 || !turns[0].Skipped || turns[0].ReviewReason != "empty_speech" || turns[1].Skipped || !turns[2].Skipped || turns[2].ReviewReason != "glossary_echo" || !turns[3].Skipped) {
		t.Fatalf("review turns: %+v", turns)
	}
	snapshot := live.finalSnapshot(0, "", true)
	if snapshot.Phase != "completed" || snapshot.CompletedChunks != 4 || snapshot.SkippedChunks != 1 || snapshot.EmptyChunks != 1 || snapshot.GlossaryEchoes != 1 || snapshot.BusyWorkers != 0 || snapshot.Failures != 1 {
		t.Errorf("final progress: %+v", snapshot)
	}
	if p := snapshot.Speakers[0]; p.Current != 4 || p.Skipped != 1 || p.Segments != 1 || p.Status != "done" {
		t.Errorf("speaker progress: %+v", p)
	}
	if w := snapshot.Workers[0]; w.Completed != 3 || w.Skipped != 1 || w.Failures != 1 || w.Status != "idle" {
		t.Errorf("worker progress: %+v", w)
	}
	traceData, err := os.ReadFile(filepath.Join(dir, "run", "scheduler-trace.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	trace := string(traceData)
	if !strings.Contains(trace, "\tcomplete\tSpeaker\t1\t") || !strings.Contains(trace, "\tsegments=0\n") || strings.Contains(trace, "\tskip_content\tSpeaker\t1\t") || strings.Contains(trace, "\tskip_content\tSpeaker\t3\t") || !strings.Contains(trace, "\tskip_content\tSpeaker\t4\t") {
		t.Errorf("unexpected trace:\n%s", trace)
	}
}

func TestTranscribeChunksUsesOneWorkerPerEndpoint(t *testing.T) {
	var inFlight, maxInFlight, hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&hits, 1)
		current := atomic.AddInt32(&inFlight, 1)
		for {
			max := atomic.LoadInt32(&maxInFlight)
			if current <= max || atomic.CompareAndSwapInt32(&maxInFlight, max, current) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer server.Close()
	second := httptest.NewServer(server.Config.Handler)
	defer second.Close()

	dir := t.TempDir()
	var chunks []model.AudioChunk
	for i := 1; i <= 4; i++ {
		p := filepath.Join(dir, "chunk.wav")
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, model.AudioChunk{Path: p, Index: i, Start: time.Duration(i) * time.Second, Duration: time.Second})
	}
	cfg := config.Config{WorkDir: dir}
	workers := transcriptionWorkers(config.Config{LocalASRURLs: []string{server.URL, second.URL}}, "")
	segs, err := transcribeChunks(context.Background(), cfg, workers, "run", model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}, chunks, "", func(int, int) error { return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != len(chunks) {
		t.Fatalf("segments=%d, want %d", len(segs), len(chunks))
	}
	if atomic.LoadInt32(&hits) != int32(len(chunks)) {
		t.Fatalf("hits=%d, want %d", hits, len(chunks))
	}
	if atomic.LoadInt32(&maxInFlight) != 2 {
		t.Fatalf("max in-flight=%d, want 2", maxInFlight)
	}
}

func TestTranscribeChunksRetriesFailedChunk(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		if atomic.AddInt32(&hits, 1) == 1 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer server.Close()

	dir := t.TempDir()
	p := filepath.Join(dir, "chunk.wav")
	if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	chunks := []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}
	cfg := config.Config{TranscriptionRetryAttempts: 1, TranscriptionMaxChunkFailures: 3, WorkDir: dir}
	workers := transcriptionWorkers(config.Config{LocalASRURLs: []string{server.URL}}, "")
	var retries int
	segs, err := transcribeChunks(context.Background(), cfg, workers, "run", model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}, chunks, "", func(int, int) error { return nil }, func(server int, status string, retryDelta, failures int) error {
		retries += retryDelta
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 {
		t.Fatalf("segments=%d, want 1", len(segs))
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("hits=%d, want 2", hits)
	}
	if retries != 1 {
		t.Fatalf("retries=%d, want 1", retries)
	}
}

func TestTranscribeChunksRetriesGoofyQwenResponse(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{"text": strings.Repeat("what ", 12), "segments": nil})
			return
		}
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer server.Close()

	dir := t.TempDir()
	p := filepath.Join(dir, "chunk.wav")
	if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	chunks := []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}
	cfg := config.Config{TranscriptionRetryAttempts: 1, TranscriptionMaxChunkFailures: 3, WorkDir: dir}
	workers := transcriptionWorkers(config.Config{LocalASRURLs: []string{server.URL}}, "")
	var retries int
	segs, err := transcribeChunks(context.Background(), cfg, workers, "run", model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}, chunks, "", func(int, int) error { return nil }, func(server int, status string, retryDelta, failures int) error {
		retries += retryDelta
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].Text != "ok" {
		t.Fatalf("segments=%+v", segs)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("hits=%d, want 2", hits)
	}
	if retries != 1 {
		t.Fatalf("retries=%d, want 1", retries)
	}
	logPath := transcriptionErrorLogPath(cfg, "run")
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "invalid local-asr text response") || !strings.Contains(string(logData), "retrying") {
		t.Fatalf("error log missing retry details:\n%s", logData)
	}
	rawSnapshots, err := filepath.Glob(filepath.Join(dir, "run", "transcription", "speaker", "chunk-0001", "error-worker-*-attempt-*-qwen-asr-response.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rawSnapshots) != 1 {
		t.Fatalf("raw snapshots=%v, want 1", rawSnapshots)
	}
	rawData, err := os.ReadFile(rawSnapshots[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawData), "what what") {
		t.Fatalf("snapshot did not preserve goofy response: %s", rawData)
	}
}

func TestTranscribeChunksFallsBackFromLocalToSecondEndpoint(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "chunk.wav")
	if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	chunks := []model.AudioChunk{{Path: p, Index: 1, Duration: time.Second}}
	cfg := config.Config{TranscriptionRetryAttempts: 2, TranscriptionMaxChunkFailures: 3, WorkDir: dir}
	var localHits, secondHits int32
	workers := []transcriptionWorker{
		{Endpoint: "http://127.0.0.1:8001", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
			atomic.AddInt32(&localHits, 1)
			return nil, errors.New("local bad")
		})},
		{Endpoint: "http://127.0.0.1:8002", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
			atomic.AddInt32(&secondHits, 1)
			return []model.Segment{{Text: "ok"}}, nil
		})},
	}
	segs, err := transcribeChunks(context.Background(), cfg, workers, "run", model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}, chunks, "", func(int, int) error { return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].Text != "ok" {
		t.Fatalf("segments=%+v", segs)
	}
	if atomic.LoadInt32(&localHits) != 1 || atomic.LoadInt32(&secondHits) != 1 {
		t.Fatalf("localHits=%d secondHits=%d, want 1/1", localHits, secondHits)
	}
	logData, err := os.ReadFile(transcriptionErrorLogPath(cfg, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "fallback") || !strings.Contains(string(logData), "\tqwen3-asr\thttp://127.0.0.1:8002\t") {
		t.Fatalf("error log missing local-to-second fallback:\n%s", logData)
	}
}

func TestTranscribeChunksFallsBackFromSecondEndpointToLocalWithoutBlockingOtherChunks(t *testing.T) {
	dir := t.TempDir()
	var chunks []model.AudioChunk
	for i := 1; i <= 3; i++ {
		p := filepath.Join(dir, fmt.Sprintf("chunk-%d.wav", i))
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, model.AudioChunk{Path: p, Index: i, Duration: time.Second})
	}
	cfg := config.Config{TranscriptionRetryAttempts: 2, TranscriptionMaxChunkFailures: 3, WorkDir: dir}
	localStarted := make(chan struct{})
	unblockLocal := make(chan struct{})
	secondFailed := make(chan struct{})
	secondProcessedOther := make(chan struct{})
	var localHits, secondHits int32
	workers := []transcriptionWorker{
		{Endpoint: "http://127.0.0.1:8001", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
			hit := atomic.AddInt32(&localHits, 1)
			if hit == 1 {
				close(localStarted)
				<-unblockLocal
			}
			return []model.Segment{{Text: fmt.Sprintf("local-%d", hit)}}, nil
		})},
		{Endpoint: "http://127.0.0.1:8002", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
			hit := atomic.AddInt32(&secondHits, 1)
			if hit == 1 {
				<-localStarted
				close(secondFailed)
				return nil, errors.New("second bad")
			}
			close(secondProcessedOther)
			return []model.Segment{{Text: "second-other"}}, nil
		})},
	}
	done := make(chan error, 1)
	var segs []model.Segment
	go func() {
		var err error
		segs, err = transcribeChunks(context.Background(), cfg, workers, "run", model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}, chunks, "", func(int, int) error { return nil }, nil)
		done <- err
	}()
	select {
	case <-secondFailed:
	case <-time.After(time.Second):
		close(unblockLocal)
		t.Fatal("second did not fail")
	}
	select {
	case <-secondProcessedOther:
	case <-time.After(time.Second):
		close(unblockLocal)
		t.Fatal("second did not process another chunk while fallback waited for local")
	}
	close(unblockLocal)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(segs) != 3 {
		t.Fatalf("segments=%+v", segs)
	}
	if atomic.LoadInt32(&localHits) != 2 || atomic.LoadInt32(&secondHits) != 2 {
		t.Fatalf("localHits=%d secondHits=%d, want 2/2", localHits, secondHits)
	}
	logData, err := os.ReadFile(transcriptionErrorLogPath(cfg, "run"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "fallback") || !strings.Contains(string(logData), "\tqwen3-asr\thttp://127.0.0.1:8001\t") {
		t.Fatalf("error log missing second-to-local fallback:\n%s", logData)
	}
}

func TestPreserveTranscriptionErrorResponse(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "qwen-asr-response.json"), []byte("bad response"), 0600); err != nil {
		t.Fatal(err)
	}
	path := preserveTranscriptionErrorResponse(dir, 2, 1)
	if b, err := os.ReadFile(path); err != nil || string(b) != "bad response" {
		t.Fatalf("snapshot: %s %v", b, err)
	}
}

func TestTranscribeChunksDisablesServerAfterUniqueChunkFailures(t *testing.T) {
	var failingHits, healthyHits int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&failingHits, 1)
		http.Error(w, "bad server", http.StatusInternalServerError)
	}))
	defer failing.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&healthyHits, 1)
		time.Sleep(50 * time.Millisecond)
		_ = r.ParseMultipartForm(1 << 20)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "ok"})
	}))
	defer healthy.Close()

	dir := t.TempDir()
	var chunks []model.AudioChunk
	for i := 1; i <= 4; i++ {
		p := filepath.Join(dir, "chunk.wav")
		if err := os.WriteFile(p, []byte("fake"), 0o644); err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, model.AudioChunk{Path: p, Index: i, Duration: time.Second})
	}
	cfg := config.Config{TranscriptionRetryAttempts: 0, TranscriptionMaxChunkFailures: 3, WorkDir: dir}
	workers := []transcriptionWorker{{Endpoint: failing.URL, Client: transcribe.LocalASR{Endpoint: failing.URL}}, {Endpoint: healthy.URL, Client: transcribe.LocalASR{Endpoint: healthy.URL}}}
	var failures int
	var disabled bool
	segs, err := transcribeChunks(context.Background(), cfg, workers, "run", model.AudioTrack{DiscordHandle: "speaker", SpeakerName: "Speaker"}, chunks, "", func(int, int) error { return nil }, func(server int, status string, retries, failureDelta int) error {
		failures += failureDelta
		if server == 0 && status == "disabled" {
			disabled = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != len(chunks) {
		t.Fatalf("segments=%d, want %d", len(segs), len(chunks))
	}
	if atomic.LoadInt32(&failingHits) != 3 {
		t.Fatalf("failing hits=%d, want 3", failingHits)
	}
	if atomic.LoadInt32(&healthyHits) != int32(len(chunks)) {
		t.Fatalf("healthy hits=%d, want %d", healthyHits, len(chunks))
	}
	if failures != 3 {
		t.Fatalf("failures=%d, want 3", failures)
	}
	if !disabled {
		t.Fatal("failing server was not reported disabled")
	}
}

func TestTranscribeChunksErrorNamesPendingChunk(t *testing.T) {
	dir := t.TempDir()
	chunkPath := filepath.Join(dir, "stuck.wav")
	if err := os.WriteFile(chunkPath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{TranscriptionRetryAttempts: 0, TranscriptionMaxChunkFailures: 3, WorkDir: dir}
	workers := []transcriptionWorker{{Endpoint: "http://127.0.0.1:8001", Client: transcriberFunc(func(context.Context, transcribe.AudioInput, transcribe.Options) ([]model.Segment, error) {
		return nil, errors.New("transport failed")
	})}}

	_, err := transcribeChunks(context.Background(), cfg, workers, "run", model.AudioTrack{DiscordHandle: "handle", SpeakerName: "Speaker"}, []model.AudioChunk{{Path: chunkPath, Index: 7, Duration: time.Second}}, "", func(int, int) error { return nil }, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{"Speaker", "handle", "chunk=7", chunkPath, "transport failed"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q missing %q", msg, want)
		}
	}
}

func transcribeChunks(ctx context.Context, cfg config.Config, workers []transcriptionWorker, run string, tr model.AudioTrack, chunks []model.AudioChunk, prompt string, progress func(int, int) error, serverProgress func(int, string, int, int) error) ([]model.Segment, error) {
	old := speechChunks
	speechChunks = func(context.Context, config.Config, model.AudioTrack, string) ([]model.AudioChunk, error) {
		return chunks, nil
	}
	defer func() { speechChunks = old }()
	live := newProgress(time.Now())
	segs, err := transcribeTracksLive(ctx, cfg, workers, run, []model.AudioTrack{tr}, live, "", nil, time.Now(), nil)
	if err != nil {
		return nil, err
	}
	snapshot, _ := live.snapshot()
	if serverProgress != nil {
		for i, w := range snapshot.Workers {
			if err := serverProgress(i, w.Status, w.Retries, w.Failures); err != nil {
				return nil, err
			}
		}
	}
	return segs, progress(snapshot.CompletedChunks, len(segs))
}
